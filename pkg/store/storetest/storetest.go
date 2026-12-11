// Package storetest is the conformance suite for store.Store. Every
// implementation runs it: memstore does today, and the Spanner store must
// (against the emulator) when it lands. A behaviour the controller relies on
// belongs here, not in one implementation's own tests.
package storetest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/store"
)

// Factory returns a new, empty store. The suite closes it.
type Factory func(t *testing.T) store.Store

// Run runs the whole suite against stores made by f.
func Run(t *testing.T, f Factory) {
	tests := []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"RegisterNewAndKnown", testRegister},
		{"HardwareReplacementKeepsInstanceID", testHardwareReplacement},
		{"RetirementLeavesReplacementAlone", testRetirement},
		{"StaleDetachDoesNotOrphan", testStaleDetach},
		{"NodeRejoinAfterDetach", testRejoin},
		{"HardwareMovesToAnotherNode", testMoveNode},
		{"Transition", testTransition},
		{"Events", testEvents},
		{"RepairActions", testRepairActions},
		{"PreflightAndCases", testPreflightAndCases},
		{"ControllerState", testControllerState},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := f(t)
			t.Cleanup(func() { s.Close() })
			tc.fn(t, s)
		})
	}
}

var (
	ctx = context.Background()
	t0  = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
)

// hardware describes one physical host: its GPU serials are derived from tag.
// node, uid and instance say where it is registering from.
func registration(tag, node, uid, instance string) store.Registration {
	r := store.Registration{
		AcceleratorProfile: "fake-h100-8",
		HostSerial:         "virtual", // the same on every cloud VM, so not identity
		CSP:                "mock",
		CSPInstanceID:      instance,
		CSPPhysicalHost:    "host-" + tag,
		Zone:               "zone-a",
		NodeName:           node,
		NodeUID:            uid,
		SeenAt:             t0,
	}
	for i := 0; i < 8; i++ {
		r.Devices = append(r.Devices, store.Device{
			DeviceID: fmt.Sprintf("gpu%d", i),
			Kind:     events.DeviceGPU,
			Serial:   fmt.Sprintf("%s-gpu-%d", tag, i),
		})
	}
	return r
}

func register(t *testing.T, s store.Store, tag, node, uid, instance string) store.Machine {
	t.Helper()
	m, err := s.RegisterMachine(ctx, registration(tag, node, uid, instance))
	if err != nil {
		t.Fatalf("RegisterMachine(%s on %s): %v", tag, node, err)
	}
	return m
}

// drive moves a machine along a path of legal transitions.
func drive(t *testing.T, s store.Store, machineID string, path ...fsm.State) store.Machine {
	t.Helper()
	m, err := s.GetMachine(ctx, machineID)
	if err != nil {
		t.Fatal(err)
	}
	for _, to := range path {
		m, err = s.Transition(ctx, store.TransitionRequest{
			MachineID: m.ID, ExpectedVersion: m.StateVersion, To: to, Actor: store.ActorController,
		})
		if err != nil {
			t.Fatalf("transition to %s: %v", to, err)
		}
	}
	return m
}

func mustAttached(t *testing.T, s store.Store, node, wantMachine, wantUID string) {
	t.Helper()
	a, err := s.GetAttachment(ctx, node)
	if err != nil {
		t.Fatalf("GetAttachment(%s): %v", node, err)
	}
	if err := a.Check(wantMachine, node, wantUID); err != nil {
		t.Fatalf("node %s should be attached to %s under %s: %v", node, wantMachine, wantUID, err)
	}
	m, err := s.GetMachineByNode(ctx, node)
	if err != nil || m.ID != wantMachine {
		t.Fatalf("GetMachineByNode(%s) = %s, %v; want %s", node, m.ID, err, wantMachine)
	}
}

func testRegister(t *testing.T, s store.Store) {
	m := register(t, s, "a", "node-1", "uid-1", "inst-1")
	if m.ID == "" || m.State != fsm.Untested || m.NodeName != "node-1" || m.StateVersion < 1 {
		t.Fatalf("new machine = %+v", m)
	}
	devs, err := s.ListDevices(ctx, m.ID)
	if err != nil || len(devs) != 8 || devs[0].MachineID != m.ID || !devs[0].FirstSeen.Equal(t0) {
		t.Fatalf("devices = %d, %v", len(devs), err)
	}
	mustAttached(t, s, "node-1", m.ID, "uid-1")

	// The same hardware registering again is the same machine, and a
	// registration never changes its state.
	m = drive(t, s, m.ID, fsm.Healthy)
	r := registration("a", "node-1", "uid-1", "inst-1")
	r.SeenAt = t0.Add(time.Hour)
	again, err := s.RegisterMachine(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != m.ID || again.State != fsm.Healthy || again.StateVersion != m.StateVersion || !again.FirstSeen.Equal(t0) {
		t.Errorf("re-registration changed the machine: %+v", again)
	}
	devs, _ = s.ListDevices(ctx, m.ID)
	if len(devs) != 8 || !devs[0].FirstSeen.Equal(t0) || !devs[0].LastSeen.Equal(r.SeenAt) {
		t.Errorf("device first/last seen = %v / %v", devs[0].FirstSeen, devs[0].LastSeen)
	}
	if all, _ := s.ListMachines(ctx, store.MachineFilter{}); len(all) != 1 {
		t.Errorf("%d machines, want 1", len(all))
	}

	// Invalid registrations are rejected.
	for name, mutate := range map[string]func(*store.Registration){
		"no node UID":    func(r *store.Registration) { r.NodeUID = "" },
		"no node name":   func(r *store.Registration) { r.NodeName = "" },
		"no profile":     func(r *store.Registration) { r.AcceleratorProfile = "" },
		"no GPU serials": func(r *store.Registration) { r.Devices = nil },
	} {
		bad := registration("z", "node-9", "uid-9", "inst-9")
		mutate(&bad)
		if _, err := s.RegisterMachine(ctx, bad); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if _, err := s.GetMachine(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetMachine(missing) = %v, want ErrNotFound", err)
	}
	if _, err := s.GetMachineByNode(ctx, "node-9"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetMachineByNode(unattached) = %v, want ErrNotFound", err)
	}
}

// testHardwareReplacement is the GCE host-repair case: the VM keeps its
// instance ID and node name and comes back on different GPUs.
func testHardwareReplacement(t *testing.T, s store.Store) {
	old := register(t, s, "a", "node-1", "uid-1", "inst-1")
	old = drive(t, s, old.ID, fsm.Quarantined, fsm.CSPRepair)

	// Same node name and same instance ID, different hardware. This insert
	// must succeed: an instance outlives its hardware.
	repl := register(t, s, "b", "node-1", "uid-1", "inst-1")
	if repl.ID == old.ID {
		t.Fatal("different hardware resolved to the same machine")
	}
	if repl.State != fsm.Untested {
		t.Errorf("replacement starts in %s, want UNTESTED", repl.State)
	}
	if repl.CSPInstanceID != "inst-1" {
		t.Errorf("replacement instance = %q", repl.CSPInstanceID)
	}

	// The node now means the replacement.
	mustAttached(t, s, "node-1", repl.ID, "uid-1")

	// Registration did not touch the old machine: retiring it is the
	// controller's transition, not node-monitor's.
	got, _ := s.GetMachine(ctx, old.ID)
	if got.State != fsm.CSPRepair || got.StateVersion != old.StateVersion {
		t.Errorf("old machine changed to %s v%d", got.State, got.StateVersion)
	}

	// Both rows share the instance ID, and the controller can find the one
	// that was displaced.
	all, _ := s.ListMachines(ctx, store.MachineFilter{})
	if len(all) != 2 || all[0].CSPInstanceID != all[1].CSPInstanceID {
		t.Errorf("want two machines on one instance, got %+v", all)
	}
	displaced, err := s.ListDisplacedMachines(ctx)
	if err != nil || len(displaced) != 1 || displaced[0].ID != old.ID {
		t.Fatalf("displaced = %+v, %v; want the old machine", displaced, err)
	}

	// The old machine may no longer write to the node.
	a, _ := s.GetAttachment(ctx, "node-1")
	if err := a.Check(old.ID, "node-1", "uid-1"); !errors.Is(err, store.ErrNotAttached) {
		t.Errorf("old machine passes the attachment check: %v", err)
	}
}

// testRetirement checks that the controller can retire displaced hardware
// from every state it might be in, and that doing so never reaches the
// replacement or its node.
func testRetirement(t *testing.T, s store.Store) {
	paths := map[fsm.State][]fsm.State{
		fsm.Untested:    nil,
		fsm.Healthy:     {fsm.Healthy},
		fsm.Degraded:    {fsm.Healthy, fsm.Degraded},
		fsm.Quarantined: {fsm.Quarantined},
		fsm.Repairing:   {fsm.Quarantined, fsm.Repairing},
		fsm.CSPRepair:   {fsm.Quarantined, fsm.CSPRepair},
	}
	if len(paths) != len(fsm.States())-1 {
		t.Fatalf("paths cover %d states, want every state but RETIRED", len(paths))
	}
	i := 0
	for state, path := range paths {
		i++
		node, uid, inst := fmt.Sprintf("node-%d", i), fmt.Sprintf("uid-%d", i), fmt.Sprintf("inst-%d", i)
		t.Run(string(state), func(t *testing.T) {
			old := register(t, s, "old-"+node, node, uid, inst)
			old = drive(t, s, old.ID, path...)
			if old.State != state {
				t.Fatalf("setup reached %s, want %s", old.State, state)
			}
			repl := register(t, s, "new-"+node, node, uid, inst)

			retired, err := s.Transition(ctx, store.TransitionRequest{
				MachineID: old.ID, ExpectedVersion: old.StateVersion, To: fsm.Retired,
				Actor: store.ActorController, Reason: string(fsm.IdentityChanged),
			})
			if err != nil {
				t.Fatalf("retire from %s: %v", state, err)
			}
			if retired.State != fsm.Retired {
				t.Fatalf("state = %s", retired.State)
			}

			// Retirement has no node effect, and the old machine cannot
			// detach or pass the check for the node it used to have.
			if _, ok := fsm.EffectOf(fsm.Retired); ok {
				t.Error("RETIRED must have no node effect")
			}
			if err := s.DetachNode(ctx, old.ID, uid); !errors.Is(err, store.ErrNotAttached) {
				t.Errorf("DetachNode for the retired machine = %v, want ErrNotAttached", err)
			}

			// The replacement is exactly as it was.
			mustAttached(t, s, node, repl.ID, uid)
			got, _ := s.GetMachine(ctx, repl.ID)
			if got.State != fsm.Untested || got.StateVersion != repl.StateVersion || got.NodeName != node {
				t.Errorf("replacement changed: %+v", got)
			}

			// Nothing is left to reconcile, and RETIRED is terminal.
			if d, _ := s.ListDisplacedMachines(ctx); len(d) != 0 {
				t.Errorf("still displaced after retirement: %+v", d)
			}
			_, err = s.Transition(ctx, store.TransitionRequest{
				MachineID: old.ID, ExpectedVersion: retired.StateVersion, To: fsm.Untested, Actor: store.ActorController,
			})
			if !errors.Is(err, fsm.ErrIllegalTransition) {
				t.Errorf("leaving RETIRED = %v, want ErrIllegalTransition", err)
			}
		})
	}
}

// testStaleDetach is the scale-down then scale-up race: the controller saw a
// Node deleted, but the hardware registered again under a new Node before
// the detach ran.
func testStaleDetach(t *testing.T, s store.Store) {
	m := register(t, s, "a", "node-1", "uid-1", "inst-1")
	m = drive(t, s, m.ID, fsm.Healthy)

	// The controller observes Node uid-1 deleted. Before it acts, the same
	// hardware comes back as a new Node object with the same name.
	register(t, s, "a", "node-1", "uid-2", "inst-1")

	// The delayed detach names the Node it saw deleted, so it must not
	// clear the new attachment.
	if err := s.DetachNode(ctx, m.ID, "uid-1"); !errors.Is(err, store.ErrNotAttached) {
		t.Fatalf("stale DetachNode = %v, want ErrNotAttached", err)
	}
	mustAttached(t, s, "node-1", m.ID, "uid-2")
	if got, _ := s.GetMachine(ctx, m.ID); got.NodeName != "node-1" {
		t.Errorf("stale detach cleared the node name: %+v", got)
	}

	// An empty UID never matches.
	if err := s.DetachNode(ctx, m.ID, ""); !errors.Is(err, store.ErrNotAttached) {
		t.Errorf("DetachNode with no UID = %v, want ErrNotAttached", err)
	}

	// A detach that names the current Node works, and leaves the state and
	// its version alone.
	if err := s.DetachNode(ctx, m.ID, "uid-2"); err != nil {
		t.Fatalf("DetachNode: %v", err)
	}
	got, _ := s.GetMachine(ctx, m.ID)
	if got.NodeName != "" || got.State != fsm.Healthy || got.StateVersion != m.StateVersion {
		t.Errorf("after detach: %+v", got)
	}
	if _, err := s.GetAttachment(ctx, "node-1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("attachment still present: %v", err)
	}
	// Detaching twice is reported, not silently accepted.
	if err := s.DetachNode(ctx, m.ID, "uid-2"); !errors.Is(err, store.ErrNotAttached) {
		t.Errorf("second DetachNode = %v, want ErrNotAttached", err)
	}
	if err := s.DetachNode(ctx, "missing", "uid-2"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("DetachNode(missing) = %v, want ErrNotFound", err)
	}
}

// testRejoin covers a scaled-down machine: it is absent, not displaced and
// not retired, and comes back as the same machine.
func testRejoin(t *testing.T, s store.Store) {
	m := register(t, s, "a", "node-1", "uid-1", "inst-1")
	m = drive(t, s, m.ID, fsm.Healthy)
	if err := s.DetachNode(ctx, m.ID, "uid-1"); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.ListDisplacedMachines(ctx); len(d) != 0 {
		t.Errorf("a detached machine is not displaced: %+v", d)
	}

	// It returns under a new node name and instance. Same hardware, so the
	// same machine with its history; the store does not change its state.
	back := register(t, s, "a", "node-7", "uid-7", "inst-7")
	if back.ID != m.ID || back.State != fsm.Healthy || back.StateVersion != m.StateVersion {
		t.Fatalf("rejoined as %+v, want the same HEALTHY machine", back)
	}
	mustAttached(t, s, "node-7", m.ID, "uid-7")

	// The controller then sends it back through preflight.
	after := drive(t, s, m.ID, fsm.Untested)
	if after.State != fsm.Untested {
		t.Errorf("state = %s", after.State)
	}
	tr, _ := s.ListTransitions(ctx, m.ID, 1)
	if len(tr) != 1 || tr[0].From != fsm.Healthy || tr[0].To != fsm.Untested {
		t.Errorf("latest transition = %+v", tr)
	}
}

// testMoveNode: the same hardware registers under another node name while
// still attached under the old one. A machine has one attachment.
func testMoveNode(t *testing.T, s store.Store) {
	m := register(t, s, "a", "node-1", "uid-1", "inst-1")
	moved := register(t, s, "a", "node-2", "uid-2", "inst-2")
	if moved.ID != m.ID {
		t.Fatal("same hardware resolved to a different machine")
	}
	mustAttached(t, s, "node-2", m.ID, "uid-2")
	if _, err := s.GetAttachment(ctx, "node-1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("old attachment kept: %v", err)
	}
	if d, _ := s.ListDisplacedMachines(ctx); len(d) != 0 {
		t.Errorf("moving nodes displaced a machine: %+v", d)
	}
}

func testTransition(t *testing.T, s store.Store) {
	m := register(t, s, "a", "node-1", "uid-1", "inst-1")
	v := m.StateVersion
	action := &store.RepairAction{
		MachineID: m.ID, ActionID: "act-1", Signature: "xid:79", RuleName: "xid-79-fallen-off-bus",
		Action: policy.ActionReboot, Status: store.ActionPending, CreatedAt: t0, PolicyVersion: "v1",
	}

	// An illegal edge and a stale version both fail and change nothing,
	// including the action that rode along.
	_, err := s.Transition(ctx, store.TransitionRequest{MachineID: m.ID, ExpectedVersion: v, To: fsm.Repairing, Actor: "c", Action: action})
	if !errors.Is(err, fsm.ErrIllegalTransition) {
		t.Errorf("illegal edge = %v", err)
	}
	_, err = s.Transition(ctx, store.TransitionRequest{MachineID: m.ID, ExpectedVersion: v + 1, To: fsm.Healthy, Actor: "c", Action: action})
	if !errors.Is(err, store.ErrVersionConflict) {
		t.Errorf("stale version = %v", err)
	}
	if _, err := s.Transition(ctx, store.TransitionRequest{MachineID: "missing", To: fsm.Healthy, Actor: "c"}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing machine = %v", err)
	}
	if acts, _ := s.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID}); len(acts) != 0 {
		t.Errorf("failed transitions left actions behind: %+v", acts)
	}
	if tr, _ := s.ListTransitions(ctx, m.ID, 0); len(tr) != 0 {
		t.Errorf("failed transitions were recorded: %+v", tr)
	}

	// A legal one bumps the version by one and records the transition and
	// the action together.
	m2, err := s.Transition(ctx, store.TransitionRequest{
		MachineID: m.ID, ExpectedVersion: v, To: fsm.Quarantined, Actor: store.ActorController,
		RuleName: "preflight-sdc", PolicyVersion: "v1", TriggerEventID: "e-1", Reason: "checksum mismatch",
	})
	if err != nil {
		t.Fatal(err)
	}
	if m2.State != fsm.Quarantined || m2.StateVersion != v+1 {
		t.Errorf("after transition: %s v%d", m2.State, m2.StateVersion)
	}
	m3, err := s.Transition(ctx, store.TransitionRequest{MachineID: m.ID, ExpectedVersion: v + 1, To: fsm.Repairing, Actor: store.ActorController, Action: action})
	if err != nil || m3.StateVersion != v+2 {
		t.Fatalf("second transition: v%d, %v", m3.StateVersion, err)
	}

	// Two writers with the same view: exactly one wins.
	_, err = s.Transition(ctx, store.TransitionRequest{MachineID: m.ID, ExpectedVersion: v + 1, To: fsm.Repairing, Actor: "other-replica"})
	if !errors.Is(err, store.ErrVersionConflict) {
		t.Errorf("losing writer = %v, want ErrVersionConflict", err)
	}

	tr, _ := s.ListTransitions(ctx, m.ID, 0)
	if len(tr) != 2 || tr[0].To != fsm.Repairing || tr[1].To != fsm.Quarantined || tr[1].From != fsm.Untested {
		t.Fatalf("transitions (newest first) = %+v", tr)
	}
	if tr[1].RuleName != "preflight-sdc" || tr[1].TriggerEventID != "e-1" || tr[1].Actor != store.ActorController || tr[1].Time.IsZero() {
		t.Errorf("transition row = %+v", tr[1])
	}
	if !tr[0].Time.After(tr[1].Time) {
		t.Error("transition times must increase")
	}
	if one, _ := s.ListTransitions(ctx, m.ID, 1); len(one) != 1 || one[0].To != fsm.Repairing {
		t.Errorf("limit 1 = %+v", one)
	}
	acts, _ := s.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID})
	if len(acts) != 1 || acts[0].ActionID != "act-1" {
		t.Errorf("actions = %+v", acts)
	}
	byState, _ := s.ListMachines(ctx, store.MachineFilter{States: []fsm.State{fsm.Repairing}, Profile: "fake-h100-8"})
	if len(byState) != 1 {
		t.Errorf("ListMachines by state = %+v", byState)
	}
	if none, _ := s.ListMachines(ctx, store.MachineFilter{States: []fsm.State{fsm.Healthy}}); len(none) != 0 {
		t.Errorf("ListMachines(HEALTHY) = %+v", none)
	}
}

func event(machineID, id string, at time.Time, sig events.Signature) events.Event {
	return events.Event{
		MachineID: machineID, ID: id, Time: at, Source: events.SourceNodeMonitor,
		Signature: sig, Severity: events.Hard, BurstCount: 1, DeviceID: "gpu3",
	}
}

func testEvents(t *testing.T, s store.Store) {
	m := register(t, s, "a", "node-1", "uid-1", "inst-1")
	e1 := event(m.ID, "e-1", t0, "xid:79")
	e2 := event(m.ID, "e-2", t0.Add(time.Minute), "xid:63")
	e3 := event(m.ID, "e-3", t0.Add(2*time.Minute), "xid:79")

	if err := s.AppendEvents(ctx, []events.Event{e1, e2}); err != nil {
		t.Fatal(err)
	}
	// A retried batch is not an error and does not duplicate.
	if err := s.AppendEvents(ctx, []events.Event{e1, e2}); err != nil {
		t.Fatalf("retry: %v", err)
	}
	// One bad event rejects the whole batch.
	bad := event(m.ID, "e-bad", t0, "not a signature")
	if err := s.AppendEvents(ctx, []events.Event{e3, bad}); err == nil {
		t.Error("batch with an invalid event should fail")
	}
	if err := s.AppendEvents(ctx, []events.Event{event("missing", "e-x", t0, "xid:79")}); err == nil {
		t.Error("event for an unknown machine should fail")
	}

	all, err := s.ListEvents(ctx, store.EventFilter{MachineID: m.ID})
	if err != nil || len(all) != 2 || all[0].ID != "e-2" || all[1].ID != "e-1" {
		t.Fatalf("ListEvents (newest first) = %+v, %v", all, err)
	}
	if all[0].IngestedAt.IsZero() {
		t.Error("ingested_at not set")
	}
	if _, err := s.ListEvents(ctx, store.EventFilter{}); err == nil {
		t.Error("ListEvents with an empty filter should fail")
	}

	// Tail from the start, oldest first, then resume from the cursor.
	first, cur, err := s.TailEvents(ctx, store.EventCursor{}, 1)
	if err != nil || len(first) != 1 || first[0].ID != "e-1" {
		t.Fatalf("TailEvents page 1 = %+v, %v", first, err)
	}
	if err := s.AppendEvents(ctx, []events.Event{e3}); err != nil {
		t.Fatal(err)
	}
	rest, cur2, _ := s.TailEvents(ctx, cur, 10)
	if len(rest) != 2 || rest[0].ID != "e-2" || rest[1].ID != "e-3" {
		t.Fatalf("TailEvents page 2 = %+v", rest)
	}
	if none, cur3, _ := s.TailEvents(ctx, cur2, 10); len(none) != 0 || cur3 != cur2 {
		t.Errorf("tail past the end = %+v, cursor moved: %v", none, cur3 != cur2)
	}

	bySig, _ := s.ListEvents(ctx, store.EventFilter{Signature: "xid:79", Since: t0.Add(time.Minute)})
	if len(bySig) != 1 || bySig[0].ID != "e-3" {
		t.Errorf("by signature since = %+v", bySig)
	}
	if lim, _ := s.ListEvents(ctx, store.EventFilter{MachineID: m.ID, Limit: 1}); len(lim) != 1 || lim[0].ID != "e-3" {
		t.Errorf("limit 1 = %+v", lim)
	}

	if err := s.Heartbeat(ctx, m.ID, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetMachine(ctx, m.ID); !got.LastHeartbeat.Equal(t0.Add(time.Hour)) {
		t.Errorf("heartbeat = %v", got.LastHeartbeat)
	}
	if err := s.Heartbeat(ctx, "missing", t0); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Heartbeat(missing) = %v", err)
	}
}

// testRepairActions checks the query the escalation ladder is built on: how
// many attempts of one rung for one (machine, signature) in a window.
func testRepairActions(t *testing.T, s store.Store) {
	m := register(t, s, "a", "node-1", "uid-1", "inst-1")
	add := func(id string, sig events.Signature, act policy.Action, at time.Time, to fsm.State) {
		t.Helper()
		cur, _ := s.GetMachine(ctx, m.ID)
		_, err := s.Transition(ctx, store.TransitionRequest{
			MachineID: m.ID, ExpectedVersion: cur.StateVersion, To: to, Actor: store.ActorController,
			Action: &store.RepairAction{
				MachineID: m.ID, ActionID: id, Signature: sig, RuleName: "r", Action: act,
				Status: store.ActionRunning, CreatedAt: at, PolicyVersion: "v1",
			},
		})
		if err != nil {
			t.Fatalf("add %s: %v", id, err)
		}
	}
	drive(t, s, m.ID, fsm.Quarantined)
	add("a1", "xid:79", policy.ActionReboot, t0, fsm.Repairing)
	drive(t, s, m.ID, fsm.Quarantined)
	add("a2", "xid:79", policy.ActionReboot, t0.Add(10*24*time.Hour), fsm.Repairing)
	drive(t, s, m.ID, fsm.Quarantined)
	add("a3", "xid:74", "gpu_reset", t0.Add(10*24*time.Hour), fsm.Repairing)

	week := store.ActionFilter{MachineID: m.ID, Signature: "xid:79", Action: policy.ActionReboot, Since: t0.Add(4 * 24 * time.Hour)}
	if got, _ := s.ListRepairActions(ctx, week); len(got) != 1 || got[0].ActionID != "a2" {
		t.Errorf("reboots for xid:79 in the window = %+v", got)
	}
	if got, _ := s.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID, Signature: "xid:79"}); len(got) != 2 || got[0].ActionID != "a2" {
		t.Errorf("all xid:79 actions, newest first = %+v", got)
	}
	if _, err := s.ListRepairActions(ctx, store.ActionFilter{}); err == nil {
		t.Error("ListRepairActions needs a machine ID")
	}

	done := store.RepairAction{
		MachineID: m.ID, ActionID: "a2", Status: store.ActionSucceeded,
		FinishedAt: t0.Add(11 * 24 * time.Hour), EvidenceURI: "gs://evidence/a2",
		// Fields that say what the attempt was must not be rewritable.
		Signature: "xid:1", Action: "something_else",
	}
	if err := s.UpdateRepairAction(ctx, done); err != nil {
		t.Fatal(err)
	}
	got, _ := s.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID, Statuses: []store.ActionStatus{store.ActionSucceeded}})
	if len(got) != 1 || got[0].EvidenceURI != "gs://evidence/a2" || got[0].Signature != "xid:79" || got[0].Action != policy.ActionReboot {
		t.Errorf("after update = %+v", got)
	}
	if err := s.UpdateRepairAction(ctx, store.RepairAction{MachineID: m.ID, ActionID: "nope"}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("update missing action = %v", err)
	}

	// An action with no state change: a notify for a machine that stays put.
	before, _ := s.GetMachine(ctx, m.ID)
	note := store.RepairAction{
		MachineID: m.ID, ActionID: "n1", Signature: "xid:79", RuleName: "r", Rung: 1, Action: policy.ActionNotify,
		Status: store.ActionSucceeded, CreatedAt: t0.Add(12 * 24 * time.Hour), PolicyVersion: "v1",
	}
	if err := s.InsertRepairAction(ctx, note); err != nil {
		t.Fatalf("InsertRepairAction: %v", err)
	}
	all, _ := s.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID})
	if len(all) != 4 || all[0].ActionID != "n1" || all[0].Action != policy.ActionNotify {
		t.Errorf("after insert, newest first = %+v", all)
	}
	if after, _ := s.GetMachine(ctx, m.ID); after.State != before.State || after.StateVersion != before.StateVersion {
		t.Errorf("InsertRepairAction moved the machine: %s v%d -> %s v%d", before.State, before.StateVersion, after.State, after.StateVersion)
	}
	// The same ID again is a no-op, not an error and not an overwrite.
	again := note
	again.Error = "overwritten"
	if err := s.InsertRepairAction(ctx, again); err != nil {
		t.Errorf("repeat InsertRepairAction = %v", err)
	}
	if all, _ = s.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID}); len(all) != 4 || all[0].Error != "" {
		t.Errorf("repeat insert changed the row: %+v", all)
	}
	if err := s.InsertRepairAction(ctx, store.RepairAction{MachineID: "no-such-machine", ActionID: "n2"}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("insert for a missing machine = %v", err)
	}
}

func testPreflightAndCases(t *testing.T, s store.Store) {
	m := register(t, s, "a", "node-1", "uid-1", "inst-1")
	run := store.PreflightRun{MachineID: m.ID, RunID: "run-1", Trigger: store.TriggerNew, SuiteVersion: "fake-h100-v1", StartedAt: t0}
	if err := s.StartPreflightRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if runs, _ := s.ListPreflightRuns(ctx, m.ID, 0); len(runs) != 1 || runs[0].Result != "" {
		t.Fatalf("running run = %+v", runs)
	}
	run.Result, run.FinishedAt = store.PreflightFail, t0.Add(10*time.Minute)
	results := []store.PreflightResult{
		{CheckName: "matmul_checksum", DeviceID: "gpu3", Passed: false},
		{CheckName: "inventory", DeviceID: events.NodeLevelDevice, Passed: true},
	}
	if err := s.FinishPreflightRun(ctx, run, results); err != nil {
		t.Fatal(err)
	}
	runs, _ := s.ListPreflightRuns(ctx, m.ID, 0)
	if len(runs) != 1 || runs[0].Result != store.PreflightFail || !runs[0].FinishedAt.Equal(run.FinishedAt) {
		t.Errorf("finished run = %+v", runs)
	}
	got, _ := s.ListPreflightResults(ctx, m.ID, "run-1")
	if len(got) != 2 || got[0].CheckName != "inventory" || got[1].Passed || got[1].MachineID != m.ID {
		t.Errorf("results = %+v", got)
	}
	if err := s.FinishPreflightRun(ctx, store.PreflightRun{MachineID: m.ID, RunID: "nope", Result: store.PreflightPass, FinishedAt: t0}, nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("finish missing run = %v", err)
	}

	c := store.CspCase{
		CaseID: "case-1", MachineID: m.ID, CSP: "mock", CSPCaseRef: "op-1",
		FaultReason: csp.BehaviorUnrecoverableGPU, Status: store.CaseOpen, OpenedAt: t0, UpdatedAt: t0,
	}
	if err := s.UpsertCspCase(ctx, c); err != nil {
		t.Fatal(err)
	}
	c.Status, c.ResolvedAt, c.Resolution = store.CaseResolved, t0.Add(time.Hour), "host replaced"
	if err := s.UpsertCspCase(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetCspCase(ctx, "case-1"); err != nil || got.Status != store.CaseResolved || got.Resolution != "host replaced" {
		t.Errorf("case = %+v, %v", got, err)
	}
	if open, _ := s.ListCspCases(ctx, store.CaseFilter{MachineID: m.ID, Statuses: []store.CaseStatus{store.CaseOpen}}); len(open) != 0 {
		t.Errorf("open cases = %+v", open)
	}
	if all, _ := s.ListCspCases(ctx, store.CaseFilter{}); len(all) != 1 {
		t.Errorf("all cases = %+v", all)
	}
	if _, err := s.GetCspCase(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing case = %v", err)
	}
	if err := s.UpsertCspCase(ctx, store.CspCase{CaseID: "case-2", MachineID: "missing"}); err == nil {
		t.Error("case for an unknown machine should fail")
	}
}

// testControllerState: the cursor must round-trip exactly, since the
// controller resumes TailEvents from it after a restart.
func testControllerState(t *testing.T, s store.Store) {
	if _, err := s.GetControllerState(ctx, "cluster-a"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("before first save = %v, want ErrNotFound", err)
	}
	m := register(t, s, "a", "node-1", "uid-1", "inst-1")
	if err := s.AppendEvents(ctx, []events.Event{
		event(m.ID, "e-1", t0, "xid:79"),
		event(m.ID, "e-2", t0.Add(time.Minute), "xid:79"),
	}); err != nil {
		t.Fatal(err)
	}
	first, cur, _ := s.TailEvents(ctx, store.EventCursor{}, 1)
	if len(first) != 1 {
		t.Fatalf("tail = %+v", first)
	}

	want := store.ControllerState{ControllerID: "cluster-a", Cursor: cur, Leader: "controller-0", LastHeartbeat: t0}
	if err := s.SaveControllerState(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetControllerState(ctx, "cluster-a")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Cursor.IngestedAt.Equal(cur.IngestedAt) || got.Cursor.MachineID != cur.MachineID || got.Cursor.EventID != cur.EventID {
		t.Errorf("cursor = %+v, want %+v", got.Cursor, cur)
	}
	if got.Leader != "controller-0" || !got.LastHeartbeat.Equal(t0) || got.BrakeOn() || got.UpdatedAt.IsZero() {
		t.Errorf("state = %+v", got)
	}

	// A restarted controller resumes after the saved cursor: no event is
	// skipped and none is handled twice.
	rest, _, _ := s.TailEvents(ctx, got.Cursor, 10)
	if len(rest) != 1 || rest[0].ID != "e-2" {
		t.Errorf("resume from saved cursor = %+v, want only e-2", rest)
	}

	// Tripping and clearing the brake.
	got.BrakeTrippedAt, got.BrakeReason, got.LastHeartbeat = t0.Add(time.Hour), "3 of 4 machines quarantined in 1h", t0.Add(time.Hour)
	if err := s.SaveControllerState(ctx, got); err != nil {
		t.Fatal(err)
	}
	tripped, _ := s.GetControllerState(ctx, "cluster-a")
	if !tripped.BrakeOn() || tripped.BrakeReason == "" || !tripped.LastHeartbeat.Equal(t0.Add(time.Hour)) {
		t.Errorf("tripped = %+v", tripped)
	}
	tripped.BrakeTrippedAt, tripped.BrakeReason = time.Time{}, ""
	if err := s.SaveControllerState(ctx, tripped); err != nil {
		t.Fatal(err)
	}
	if cleared, _ := s.GetControllerState(ctx, "cluster-a"); cleared.BrakeOn() {
		t.Errorf("brake still on: %+v", cleared)
	}

	// Controllers are independent, and an ID is required.
	if _, err := s.GetControllerState(ctx, "cluster-b"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("other controller = %v, want ErrNotFound", err)
	}
	if err := s.SaveControllerState(ctx, store.ControllerState{}); err == nil {
		t.Error("saving without a controller ID should fail")
	}
}
