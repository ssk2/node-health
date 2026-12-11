package dash

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

// This file builds a small, realistic fleet in a memstore, for running the
// dashboard by itself (NODE_HEALTH_DASH_SEED=true with NODE_HEALTH_STORE=
// memory) and for the handler tests. It is the only code in the package that
// writes to a store, and it only ever writes to the memstore it creates.

// Names used by the seeded fleet.
const (
	SeedProfile       = "fake-h100-8"
	seedPolicyVersion = "seed-v1"
	seedSuite         = "fake-h100-v1"
)

// SeedOptions adjusts the seeded fleet.
type SeedOptions struct {
	// ControllerID is the controller state row to write. Default
	// config.DefaultControllerID.
	ControllerID string
	// Brake seeds the fleet brake as tripped.
	Brake bool
}

// SeededFleet names the machines NewSeededStore created.
type SeededFleet struct {
	Degraded    store.Machine // gpu-node-0: Xid 63 on gpu3, within its SLO
	Quarantined store.Machine // gpu-node-1: ladder ended in notify, over its SLO
	CSPRepair   store.Machine // gpu-node-2: Xid 79 twice, open CSP case
	Healthy     store.Machine // gpu-node-3: replacement hardware; failed its first preflight
	Retired     store.Machine // the hardware gpu-node-3 ran on before
}

// seedClock is the memstore's commit clock: a fixed time while the history
// is written, the wall clock afterwards.
type seedClock struct {
	mu    sync.Mutex
	fixed time.Time
	live  bool
}

func (c *seedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.live {
		return time.Now()
	}
	return c.fixed
}

func (c *seedClock) set(t time.Time) {
	c.mu.Lock()
	c.fixed = t
	c.mu.Unlock()
}

func (c *seedClock) goLive() {
	c.mu.Lock()
	c.live = true
	c.mu.Unlock()
}

type seeder struct {
	ctx   context.Context
	st    *memstore.Store
	now   time.Time
	steps []seedStep
	n     int
}

type seedStep struct {
	at time.Time
	do func(at time.Time) error
}

// at schedules a write for ago before now. Steps run oldest first, with the
// store's commit clock set to the step's time, so commit timestamps
// (transition times, state_since) land in the past where they belong.
func (s *seeder) at(ago time.Duration, do func(at time.Time) error) {
	s.steps = append(s.steps, seedStep{at: s.now.Add(-ago), do: do})
}

func (s *seeder) id(kind string) string {
	s.n++
	return fmt.Sprintf("seed-%s-%03d", kind, s.n)
}

func (s *seeder) register(into *store.Machine, node, uid, hw, zone string) func(time.Time) error {
	return func(at time.Time) error {
		r := store.Registration{
			AcceleratorProfile: SeedProfile,
			HostSerial:         "VMware-" + hw,
			CSP:                "mock",
			CSPInstanceID:      "inst-" + node,
			CSPPhysicalHost:    "ph-" + hw,
			Zone:               zone,
			TopologyGroupID:    "host-" + hw,
			NodeName:           node,
			NodeUID:            uid,
			SeenAt:             at,
		}
		for i := 0; i < 8; i++ {
			r.Devices = append(r.Devices, store.Device{
				DeviceID: fmt.Sprintf("gpu%d", i),
				Kind:     events.DeviceGPU,
				Serial:   fmt.Sprintf("165%s%04d", hw, 2100+i),
				UUID:     fmt.Sprintf("GPU-%s-%04d", hw, i),
				PCIBusID: fmt.Sprintf("0000:%02x:00.0", 0x10+i*8),
				Model:    "Fake H100",
				Firmware: "96.00.74.00.01",
			})
		}
		for i := 0; i < 2; i++ {
			r.Devices = append(r.Devices, store.Device{
				DeviceID: fmt.Sprintf("nic%d", i),
				Kind:     events.DeviceNIC,
				Serial:   fmt.Sprintf("MT%s%02d", hw, i),
				PCIBusID: fmt.Sprintf("0000:%02x:00.0", 0xa0+i*8),
				Model:    "Fake ConnectX-7",
				Firmware: "28.39.1002",
			})
		}
		m, err := s.st.RegisterMachine(s.ctx, r)
		*into = m
		return err
	}
}

func (s *seeder) event(m *store.Machine, id string, sig events.Signature, sev events.Severity, src events.Source, device string, burst int64, msg string) func(time.Time) error {
	return func(at time.Time) error {
		e := events.Event{
			MachineID:     m.ID,
			Time:          at,
			ID:            id,
			Source:        src,
			Signature:     sig,
			Severity:      sev,
			DeviceID:      device,
			BurstCount:    burst,
			Message:       msg,
			NodeName:      m.NodeName,
			DriverVersion: "550.127.05",
		}
		if xid, ok := sig.Xid(); ok {
			e.Xid = &xid
		}
		return s.st.AppendEvents(s.ctx, []events.Event{e})
	}
}

func (s *seeder) transition(m *store.Machine, to fsm.State, rule, eventID, reason string, action *store.RepairAction) func(time.Time) error {
	return func(at time.Time) error {
		cur, err := s.st.GetMachine(s.ctx, m.ID)
		if err != nil {
			return err
		}
		req := store.TransitionRequest{
			MachineID:       m.ID,
			ExpectedVersion: cur.StateVersion,
			To:              to,
			RuleName:        rule,
			PolicyVersion:   seedPolicyVersion,
			TriggerEventID:  eventID,
			Actor:           store.ActorController,
			Reason:          reason,
		}
		if action != nil {
			a := *action
			a.MachineID = m.ID
			a.CreatedAt = at
			a.PolicyVersion = seedPolicyVersion
			if a.Status.Finished() && a.FinishedAt.IsZero() {
				a.FinishedAt = at
			}
			req.Action = &a
			*action = a
		}
		_, err = s.st.Transition(s.ctx, req)
		return err
	}
}

func (s *seeder) finishAction(a *store.RepairAction, status store.ActionStatus, errText string) func(time.Time) error {
	return func(at time.Time) error {
		a.Status, a.FinishedAt, a.Error = status, at, errText
		return s.st.UpdateRepairAction(s.ctx, *a)
	}
}

// preflight schedules a run that starts ago before now and takes took.
func (s *seeder) preflight(m *store.Machine, ago, took time.Duration, trigger store.PreflightTrigger, failed ...store.PreflightResult) {
	run := &store.PreflightRun{RunID: s.id("run"), Trigger: trigger, SuiteVersion: seedSuite}
	s.at(ago, func(at time.Time) error {
		run.MachineID, run.StartedAt = m.ID, at
		return s.st.StartPreflightRun(s.ctx, *run)
	})
	s.at(ago-took, func(at time.Time) error {
		run.FinishedAt, run.Result = at, store.PreflightPass
		results := []store.PreflightResult{
			{CheckName: "inventory", DeviceID: events.NodeLevelDevice, Passed: true},
			{CheckName: "row_remap_ecc", DeviceID: events.NodeLevelDevice, Passed: true},
		}
		if len(failed) > 0 {
			run.Result = store.PreflightFail
			results = append(results, failed...)
		} else {
			results = append(results, store.PreflightResult{CheckName: "matmul_checksum", DeviceID: events.NodeLevelDevice, Passed: true})
		}
		return s.st.FinishPreflightRun(s.ctx, *run, results)
	})
}

// newHealthy schedules a machine's first registration, its passing first
// preflight and the move to HEALTHY.
func (s *seeder) newHealthy(m *store.Machine, ago time.Duration, node, uid, hw, zone string) {
	s.at(ago, s.register(m, node, uid, hw, zone))
	s.preflight(m, ago-time.Minute, 9*time.Minute, store.TriggerNew)
	s.at(ago-10*time.Minute-5*time.Second, s.transition(m, fsm.Healthy, "", "", "preflight passed", nil))
}

// NewSeededStore returns a memstore holding a small fleet with history, as
// of now: four nodes covering DEGRADED, QUARANTINED (needs a human, over its
// SLO), CSP_REPAIR (open case) and HEALTHY, plus the RETIRED hardware one
// node ran on before the CSP replaced its host. After it returns, the
// store's commit clock is the wall clock.
func NewSeededStore(ctx context.Context, now time.Time, o SeedOptions) (*memstore.Store, SeededFleet, error) {
	const (
		minute = time.Minute
		hour   = time.Hour
		day    = 24 * time.Hour
	)
	if o.ControllerID == "" {
		o.ControllerID = config.DefaultControllerID
	}
	clock := &seedClock{fixed: now.Add(-30 * day)}
	s := &seeder{ctx: ctx, st: memstore.NewWithClock(clock.now), now: now}
	var f SeededFleet
	evidence := func(m *store.Machine, what string) string {
		return fmt.Sprintf("gs://node-health-evidence/%s/%s.tar.gz", ShortID(m.ID), what)
	}

	// gpu-node-0: healthy for days, then Xid 63 (row remap pending) on gpu3
	// 25 minutes ago. DEGRADED, waiting to drain.
	a := &f.Degraded
	s.newHealthy(a, 6*day, "gpu-node-0", "uid-node-0", "a", "us-central1-a")
	s.at(3*hour+10*minute, s.event(a, s.id("evt"), events.XidSignature(94), events.Info, events.SourceNodeMonitor, "gpu1", 1,
		"NVRM: Xid (PCI:0000:18:00): 94, Contained ECC error"))
	aXid63 := s.id("evt")
	s.at(25*minute, s.event(a, aXid63, events.XidSignature(63), events.Soft, events.SourceNodeMonitor, "gpu3", 1,
		"NVRM: Xid (PCI:0000:28:00): 63, Row remapping event: pending"))
	s.at(25*minute-4*time.Second, s.transition(a, fsm.Degraded, "row-remap-pending", aXid63,
		"xid:63 on gpu3: GPU reset owed once the node is idle", nil))

	// gpu-node-1: config drift, recreate timed out, the ladder ended in
	// notify. QUARANTINED for almost 4 hours: over its SLO, needs a human.
	b := &f.Quarantined
	s.newHealthy(b, 6*day, "gpu-node-1", "uid-node-1", "b", "us-central1-a")
	bDrift := s.id("evt")
	s.at(5*hour, s.event(b, bDrift, events.SigHostConfigDrift, events.Hard, events.SourceNodeMonitor, "", 1,
		"driver version 550.90.07 differs from golden 550.127.05"))
	s.at(5*hour-4*time.Second, s.transition(b, fsm.Quarantined, "node-config-drift", bDrift, "host:config_drift is a hard fault", nil))
	bRecreate := &store.RepairAction{ActionID: s.id("act"), Signature: events.SigHostConfigDrift, RuleName: "node-config-drift",
		Rung: 0, Action: policy.ActionRecreate, Status: store.ActionRunning}
	s.at(5*hour-minute, func(at time.Time) error {
		bRecreate.EvidenceURI = evidence(b, "config-drift")
		return s.transition(b, fsm.Repairing, "node-config-drift", bDrift, "rung 0: recreate (0 of 1 used in 168h)", bRecreate)(at)
	})
	s.at(4*hour-minute, s.finishAction(bRecreate, store.ActionTimedOut, "replacement node did not register within 1h"))
	bNotify := &store.RepairAction{ActionID: s.id("act"), Signature: events.SigHostConfigDrift, RuleName: "node-config-drift",
		Rung: 1, Action: policy.ActionNotify, Status: store.ActionSucceeded}
	s.at(4*hour-minute-2*time.Second, s.transition(b, fsm.Quarantined, "node-config-drift", bDrift,
		"recreate timed out; ladder exhausted, a person must look at the image", bNotify))

	// gpu-node-2: Xid 79 on gpu3, rebooted, came back, then the same Xid
	// again inside the soak. Reported to the CSP; the case is in repair.
	c := &f.CSPRepair
	s.newHealthy(c, 6*day, "gpu-node-2", "uid-node-2", "c", "us-central1-b")
	cFirst := s.id("evt")
	s.at(2*day+2*hour, s.event(c, cFirst, events.XidSignature(79), events.Hard, events.SourceNodeMonitor, "gpu3", 14,
		"NVRM: Xid (PCI:0000:28:00): 79, GPU has fallen off the bus"))
	s.at(2*day+2*hour-4*time.Second, s.transition(c, fsm.Quarantined, "xid-79-fallen-off-bus", cFirst, "xid:79 is a hard fault", nil))
	cReboot := &store.RepairAction{ActionID: s.id("act"), Signature: events.XidSignature(79), RuleName: "xid-79-fallen-off-bus",
		Rung: 0, Action: policy.ActionReboot, Status: store.ActionRunning}
	s.at(2*day+2*hour-minute, func(at time.Time) error {
		cReboot.EvidenceURI = evidence(c, "xid79-first")
		return s.transition(c, fsm.Repairing, "xid-79-fallen-off-bus", cFirst, "rung 0: reboot (0 of 1 used in 168h)", cReboot)(at)
	})
	s.at(2*day+2*hour-7*minute, s.finishAction(cReboot, store.ActionSucceeded, ""))
	s.at(2*day+2*hour-7*minute-2*time.Second, s.transition(c, fsm.Untested, "xid-79-fallen-off-bus", "", "reboot done: boot ID changed, node Ready", nil))
	s.preflight(c, 2*day+2*hour-8*minute, 9*minute, store.TriggerPostRepair)
	s.at(2*day+2*hour-17*minute-5*time.Second, s.transition(c, fsm.Healthy, "", "", "preflight passed", nil))
	cSecond := s.id("evt")
	s.at(3*hour+30*minute, s.event(c, cSecond, events.XidSignature(79), events.Hard, events.SourceNodeMonitor, "gpu3", 9,
		"NVRM: Xid (PCI:0000:28:00): 79, GPU has fallen off the bus"))
	s.at(3*hour+30*minute-4*time.Second, s.transition(c, fsm.Quarantined, "xid-79-fallen-off-bus", cSecond,
		"xid:79 again inside the 720h soak", nil))
	cReport := &store.RepairAction{ActionID: s.id("act"), Signature: events.XidSignature(79), RuleName: "xid-79-fallen-off-bus",
		Rung: 1, Action: policy.ActionCSPReport, Status: store.ActionRunning}
	cCase := store.CspCase{CaseID: s.id("case"), CSP: "mock", CSPCaseRef: "operation-1765300000-79c2",
		FaultReason: csp.BehaviorUnrecoverableGPU, Status: store.CaseOpen}
	s.at(3*hour+29*minute, func(at time.Time) error {
		cReport.EvidenceURI = evidence(c, "xid79-second")
		if err := s.transition(c, fsm.CSPRepair, "xid-79-fallen-off-bus", cSecond,
			"rung 0 budget spent (1 of 1 reboots in 168h); rung 1: csp_report", cReport)(at); err != nil {
			return err
		}
		cCase.MachineID, cCase.OpenedAt, cCase.UpdatedAt, cCase.EvidenceURI = c.ID, at, at, cReport.EvidenceURI
		return s.st.UpsertCspCase(s.ctx, cCase)
	})
	s.at(3*hour, func(at time.Time) error {
		cCase.Status, cCase.UpdatedAt = store.CaseInRepair, at
		return s.st.UpsertCspCase(s.ctx, cCase)
	})

	// gpu-node-3, first hardware: Xid 64 (row remap failure) went straight to
	// the CSP, which replaced the host. The node came back as different
	// hardware, so this machine was displaced and then RETIRED.
	e := &f.Retired
	s.newHealthy(e, 6*day, "gpu-node-3", "uid-node-3-old", "e", "us-central1-b")
	eXid64 := s.id("evt")
	s.at(4*day, s.event(e, eXid64, events.XidSignature(64), events.Hard, events.SourceNodeMonitor, "gpu3", 2,
		"NVRM: Xid (PCI:0000:28:00): 64, Row remapping failure"))
	s.at(4*day-4*time.Second, s.transition(e, fsm.Quarantined, "row-remap-failure", eXid64, "xid:64 is a hard fault", nil))
	eReport := &store.RepairAction{ActionID: s.id("act"), Signature: events.XidSignature(64), RuleName: "row-remap-failure",
		Rung: 0, Action: policy.ActionCSPReport, Status: store.ActionRunning}
	eCase := store.CspCase{CaseID: s.id("case"), CSP: "mock", CSPCaseRef: "operation-1764950000-64e1",
		FaultReason: csp.BehaviorChipError, Status: store.CaseOpen}
	s.at(4*day-minute, func(at time.Time) error {
		eReport.EvidenceURI = evidence(e, "xid64")
		if err := s.transition(e, fsm.CSPRepair, "row-remap-failure", eXid64, "rung 0: csp_report", eReport)(at); err != nil {
			return err
		}
		eCase.MachineID, eCase.OpenedAt, eCase.UpdatedAt, eCase.EvidenceURI = e.ID, at, at, eReport.EvidenceURI
		return s.st.UpsertCspCase(s.ctx, eCase)
	})
	s.at(2*day+6*hour, func(at time.Time) error {
		eCase.Status, eCase.UpdatedAt, eCase.ResolvedAt, eCase.Resolution = store.CaseResolved, at, at, "host replaced"
		if err := s.st.UpsertCspCase(s.ctx, eCase); err != nil {
			return err
		}
		return s.finishAction(eReport, store.ActionSucceeded, "")(at)
	})

	// gpu-node-3, replacement hardware: failed its first preflight on the
	// matmul checksum (gpu5), was rebooted, passed, and is HEALTHY.
	d := &f.Healthy
	s.at(2*day+5*hour, s.register(d, "gpu-node-3", "uid-node-3-new", "d", "us-central1-b"))
	s.at(2*day+5*hour-10*time.Second, s.transition(e, fsm.Retired, "", "",
		"identity_changed: gpu-node-3 registered with different hardware", nil))
	s.preflight(d, 2*day+5*hour-minute, 9*minute, store.TriggerNew, store.PreflightResult{
		CheckName: "matmul_checksum", DeviceID: "gpu5", Passed: false,
		Details: map[string]any{"expected": "9f2c41d0", "got": "9f2c41d4"},
	})
	dSDC := s.id("evt")
	s.at(2*day+5*hour-10*minute, s.event(d, dSDC, events.SigPreflightSDC, events.Hard, events.SourcePreflight, "gpu5", 1,
		"matmul checksum mismatch on gpu5"))
	s.at(2*day+5*hour-10*minute-4*time.Second, s.transition(d, fsm.Quarantined, "preflight-sdc", dSDC, "preflight failed: matmul_checksum on gpu5", nil))
	dReboot := &store.RepairAction{ActionID: s.id("act"), Signature: events.SigPreflightSDC, RuleName: "preflight-sdc",
		Rung: 0, Action: policy.ActionReboot, Status: store.ActionRunning}
	s.at(2*day+5*hour-11*minute, func(at time.Time) error {
		dReboot.EvidenceURI = evidence(d, "preflight-sdc")
		return s.transition(d, fsm.Repairing, "preflight-sdc", dSDC, "rung 0: reboot (0 of 1 used in 168h)", dReboot)(at)
	})
	s.at(2*day+5*hour-17*minute, s.finishAction(dReboot, store.ActionSucceeded, ""))
	s.at(2*day+5*hour-17*minute-2*time.Second, s.transition(d, fsm.Untested, "preflight-sdc", "", "reboot done: boot ID changed, node Ready", nil))
	s.preflight(d, 2*day+5*hour-18*minute, 9*minute, store.TriggerPostRepair)
	s.at(2*day+5*hour-27*minute-5*time.Second, s.transition(d, fsm.Healthy, "", "", "preflight passed", nil))
	s.at(40*minute, s.event(d, s.id("evt"), events.XidSignature(31), events.Info, events.SourceNodeMonitor, "gpu6", 3,
		"NVRM: Xid (PCI:0000:40:00): 31, pid=48211, MMU Fault"))

	// Last heartbeats. The CSP_REPAIR machine went quiet when it was
	// reported; the retired hardware when its host was replaced.
	for _, hb := range []struct {
		m   *store.Machine
		ago time.Duration
	}{{a, 4 * time.Second}, {b, 7 * time.Second}, {d, 3 * time.Second}, {c, 3*hour + 29*minute}, {e, 4 * day}} {
		s.at(hb.ago, func(at time.Time) error { return s.st.Heartbeat(s.ctx, hb.m.ID, at) })
	}

	s.at(2*time.Second, func(at time.Time) error {
		cs := store.ControllerState{
			ControllerID:  o.ControllerID,
			Leader:        "node-health-controller-7c9d8b6f5-x2kqp",
			LastHeartbeat: at,
		}
		if o.Brake {
			cs.BrakeTrippedAt = now.Add(-12 * minute)
			cs.BrakeReason = "3 of 4 machines in fake-h100-8 would be QUARANTINED or REPAIRING within 1h (limit 5%)"
		}
		return s.st.SaveControllerState(s.ctx, cs)
	})

	// Run the script oldest first.
	sort.SliceStable(s.steps, func(i, j int) bool { return s.steps[i].at.Before(s.steps[j].at) })
	for _, step := range s.steps {
		clock.set(step.at)
		if err := step.do(step.at); err != nil {
			return nil, SeededFleet{}, fmt.Errorf("dash: seed step at %s: %w", step.at.Format(time.RFC3339), err)
		}
	}
	clock.goLive()

	// Hand back the machines as they ended up.
	for _, m := range []*store.Machine{a, b, c, d, e} {
		cur, err := s.st.GetMachine(ctx, m.ID)
		if err != nil {
			return nil, SeededFleet{}, err
		}
		*m = cur
	}
	return s.st, f, nil
}

// KeepAlive plays the parts of node-monitor and the controller that keep a
// seeded fleet looking alive: every interval it heartbeats the controller
// state row and the machines whose nodes are up, until ctx is done. Without
// it a seeded dashboard would show a stale controller after two minutes.
func KeepAlive(ctx context.Context, st store.Store, controllerID string, every time.Duration) {
	if controllerID == "" {
		controllerID = config.DefaultControllerID
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			if cs, err := st.GetControllerState(ctx, controllerID); err == nil {
				cs.LastHeartbeat = now
				_ = st.SaveControllerState(ctx, cs)
			}
			up := []fsm.State{fsm.Untested, fsm.Healthy, fsm.Degraded, fsm.Quarantined}
			machines, err := st.ListMachines(ctx, store.MachineFilter{States: up})
			if err != nil {
				continue
			}
			for _, m := range machines {
				_ = st.Heartbeat(ctx, m.ID, now)
			}
		}
	}
}
