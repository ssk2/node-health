package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/store"
)

// conflictStore makes the controller lose a race once: just before its first
// move to QUARANTINED lands, someone else moves the machine.
type conflictStore struct {
	store.Store
	raced bool
}

func (s *conflictStore) Transition(ctx context.Context, req store.TransitionRequest) (store.Machine, error) {
	if !s.raced && req.To == fsm.Quarantined {
		s.raced = true
		if _, err := s.Store.Transition(ctx, store.TransitionRequest{
			MachineID: req.MachineID, ExpectedVersion: req.ExpectedVersion, To: fsm.Degraded,
			Actor: "ops@example.com", Reason: "manual",
		}); err != nil {
			return store.Machine{}, err
		}
	}
	return s.Store.Transition(ctx, req)
}

// On a version conflict the controller re-reads the machine and decides
// again: here it finds it DEGRADED and takes the escalation edge instead.
func TestVersionConflictDecidesAgain(t *testing.T) {
	h := newHarness(t)
	cs := &conflictStore{Store: h.mem}
	h.store = cs
	h.newController()
	m := h.healthy("gpu-0")

	h.inject(m, "xid:79", events.Hard)
	h.settle()
	if !cs.raced {
		t.Fatal("the race was never set up")
	}
	h.wantPath(m.ID, fsm.Untested, fsm.Healthy, fsm.Degraded, fsm.Quarantined, fsm.Repairing, fsm.Untested)
	trs, _ := h.store.ListTransitions(ctx, m.ID, 0)
	if esc := trs[2]; esc.From != fsm.Degraded || esc.To != fsm.Quarantined || esc.Actor != store.ActorController || !strings.HasPrefix(esc.Reason, "escalation") {
		t.Fatalf("transition after the conflict = %+v", esc)
	}
}

func clusterWrites(h *harness) int {
	n := 0
	for _, a := range h.kube.Actions() {
		switch a.GetVerb() {
		case "create", "update", "patch", "delete":
			n++
		}
	}
	return n
}

// Every write to a Node, and every Job pinned to one, is refused when the
// node is no longer attached to the machine it is made for.
func TestAttachmentCheckBlocksWrites(t *testing.T) {
	h := newHarness(t)
	old := h.healthy("gpu-0")
	oldUID := string(h.node("gpu-0").UID)
	// The hardware under gpu-0 is replaced: same Node, another machine.
	replacement := h.register("gpu-0", "serial-replacement")
	exec := NewKubeExecutor(h.kube, h.store, h.cfg)
	quarantine, _ := fsm.EffectOf(fsm.Quarantined)

	stale := NodeTarget{MachineID: old.ID, NodeName: "gpu-0", NodeUID: oldUID}
	tests := []struct {
		name string
		call func(NodeTarget) error
	}{
		{"label, taint and cordon", func(nt NodeTarget) error { return exec.ApplyState(ctx, nt, quarantine) }},
		{"drain", func(nt NodeTarget) error { _, err := exec.Drain(ctx, nt, true); return err }},
		{"preflight job", func(nt NodeTarget) error {
			return exec.StartPreflight(ctx, PreflightJob{Target: nt, RunID: "run-1", Attempt: 1, Profile: testProfile})
		}},
		{"node action job", func(nt NodeTarget) error {
			_, err := exec.RunNodeAction(ctx, NodeAction{Target: nt, ActionID: "action-1", Action: "gpu_reset", Profile: testProfile})
			return err
		}},
		{"reboot gate", func(nt NodeTarget) error { _, err := CheckAttachment(ctx, h.kube, h.store, nt); return err }},
	}
	before := clusterWrites(h)
	nodeBefore := h.node("gpu-0").DeepCopy()
	for _, tc := range tests {
		t.Run("replaced hardware/"+tc.name, func(t *testing.T) {
			if err := tc.call(stale); !errors.Is(err, store.ErrNotAttached) {
				t.Fatalf("err = %v, want ErrNotAttached", err)
			}
		})
	}
	// The same node name with a new Node object: the UID recorded in the
	// attachment is not the live one.
	recreated := NodeTarget{MachineID: replacement.ID, NodeName: "gpu-0"}
	n := h.node("gpu-0")
	n.UID = "uid-recreated"
	if _, err := h.kube.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	before++ // the test's own update
	for _, tc := range tests {
		t.Run("recreated node/"+tc.name, func(t *testing.T) {
			if err := tc.call(recreated); !errors.Is(err, store.ErrNotAttached) {
				t.Fatalf("err = %v, want ErrNotAttached", err)
			}
		})
	}
	if got := clusterWrites(h); got != before {
		t.Fatalf("%d writes reached the cluster past a failed attachment check", got-before)
	}
	after := h.node("gpu-0")
	if after.Labels[fsm.StateLabel] != nodeBefore.Labels[fsm.StateLabel] || len(after.Spec.Taints) != len(nodeBefore.Spec.Taints) || after.Spec.Unschedulable {
		t.Fatalf("node changed: %+v", after)
	}

	// And with the right machine and the live UID the same call goes through.
	n.UID = nodeBefore.UID
	if _, err := h.kube.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	good := NodeTarget{MachineID: replacement.ID, NodeName: "gpu-0", NodeUID: string(nodeBefore.UID)}
	if err := exec.ApplyState(ctx, good, quarantine); err != nil {
		t.Fatal(err)
	}
	h.wantNode("gpu-0", fsm.Quarantined)
}

// A repair in flight is not run against a Node that now belongs to other
// hardware: the old machine is retired, and nothing is rebooted.
func TestReplacedMachineIsNotRepaired(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")
	// Park the machine in REPAIRING with a reboot not yet started, as if the
	// controller had stopped right after the transition.
	h.inject(m, "xid:79", events.Hard)
	cur := h.machine(m.ID)
	q, err := h.store.Transition(ctx, store.TransitionRequest{MachineID: m.ID, ExpectedVersion: cur.StateVersion, To: fsm.Quarantined, Actor: store.ActorController})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.store.Transition(ctx, store.TransitionRequest{MachineID: m.ID, ExpectedVersion: q.StateVersion, To: fsm.Repairing, Actor: store.ActorController,
		Action: &store.RepairAction{MachineID: m.ID, ActionID: stayActionID(m.ID, q.StateVersion+1), Signature: "xid:79", RuleName: "xid-79-fallen-off-bus",
			Action: policy.ActionReboot, Status: store.ActionPending, CreatedAt: h.clock.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	m2 := h.register("gpu-0", "serial-replacement")
	h.settle()

	h.wantState(m.ID, fsm.Retired)
	if recs := h.infra.Records(); len(recs) != 0 {
		t.Fatalf("rebooted a node that belongs to other hardware: %+v", recs)
	}
	if a := h.action(m.ID, policy.ActionReboot); a.Status != store.ActionFailed || !strings.Contains(a.Error, "retired") {
		t.Fatalf("reboot of the retired machine = %+v", a)
	}
	h.wantState(m2.ID, fsm.Untested)
	h.wantNode("gpu-0", fsm.Untested)
}

// A Node that is gone, being deleted, or marked by the cluster autoscaler is
// not a fault: the machine is detached and keeps its state, with no event,
// no ladder and nothing counted against the brake.
func TestDeletedNodeDetachesWithoutFault(t *testing.T) {
	now := metav1.NewTime(t0)
	tests := []struct {
		name   string
		remove func(h *harness)
	}{
		{"node object gone", func(h *harness) {
			if err := h.kube.CoreV1().Nodes().Delete(ctx, "gpu-0", metav1.DeleteOptions{}); err != nil {
				h.t.Fatal(err)
			}
		}},
		{"deletion timestamp", func(h *harness) {
			n := h.node("gpu-0")
			n.DeletionTimestamp = &now
			n.Finalizers = []string{"example.com/hold"}
			if _, err := h.kube.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{}); err != nil {
				h.t.Fatal(err)
			}
		}},
		{"cluster autoscaler taint", func(h *harness) {
			n := h.node("gpu-0")
			n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: AutoscalerDeletionTaint, Effect: corev1.TaintEffectNoSchedule})
			// Scale-down also makes the node NotReady for a long time.
			n.Status.Conditions[0].Status = corev1.ConditionFalse
			if _, err := h.kube.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{}); err != nil {
				h.t.Fatal(err)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			m := h.healthy("gpu-0")
			tc.remove(h)
			writes := h.nodeWrites()
			h.clock.Advance(time.Hour) // well past the NotReady grace period
			h.settle()

			got := h.wantState(m.ID, fsm.Healthy)
			if got.NodeName != "" {
				t.Errorf("node name = %q, want it cleared", got.NodeName)
			}
			if _, err := h.store.GetAttachment(ctx, "gpu-0"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("attachment still there: %v", err)
			}
			if evs, _ := h.store.ListEvents(ctx, store.EventFilter{MachineID: m.ID}); len(evs) != 0 {
				t.Errorf("events raised for a deleted node: %+v", evs)
			}
			h.wantPath(m.ID, fsm.Untested, fsm.Healthy)
			if len(h.actions(m.ID)) != 0 || h.controllerState().BrakeOn() {
				t.Error("a deleted node ran the ladder or tripped the brake")
			}
			if h.nodeWrites() != writes {
				t.Error("the controller wrote to a node that is going away")
			}
		})
	}
}

func setReady(h *harness, name string, ready bool) {
	h.t.Helper()
	n := h.node(name)
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status, LastTransitionTime: metav1.NewTime(h.clock.Now())}}
	if _, err := h.kube.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{}); err != nil {
		h.t.Fatal(err)
	}
}

// A Node that still exists but is NotReady past the grace period raises one
// synthetic event per outage, which then goes through the normal policy.
func TestNotReadyPastGraceRaisesOneEvent(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")
	unreachable := func() []events.Event {
		evs, err := h.store.ListEvents(ctx, store.EventFilter{MachineID: m.ID, Signature: events.SigHostNodeUnreachable})
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}

	setReady(h, "gpu-0", false)
	h.clock.Advance(9 * time.Minute)
	h.settle()
	if len(unreachable()) != 0 {
		t.Fatal("event raised inside the grace period")
	}
	h.wantState(m.ID, fsm.Healthy)

	h.clock.Advance(2 * time.Minute)
	h.settle()
	h.clock.Advance(time.Hour)
	h.settle()
	evs := unreachable()
	if len(evs) != 1 {
		t.Fatalf("%d events for one outage, want 1", len(evs))
	}
	if e := evs[0]; e.Source != events.SourceController || e.Severity != events.Hard || e.NodeName != "gpu-0" {
		t.Fatalf("event = %+v", e)
	}
	// Normal policy: rule node-unreachable, reboot first.
	h.wantPath(m.ID, fsm.Untested, fsm.Healthy, fsm.Quarantined, fsm.Repairing, fsm.Untested)
	if a := h.action(m.ID, policy.ActionReboot); a.RuleName != "node-unreachable" || a.Signature != events.SigHostNodeUnreachable {
		t.Fatalf("action = %+v", a)
	}
	trs, _ := h.store.ListTransitions(ctx, m.ID, 0)
	if trs[2].TriggerEventID != evs[0].ID {
		t.Fatalf("quarantine was not triggered by the synthetic event: %+v", trs[2])
	}
}

// A machine that was HEALTHY when its node went away and registers again on
// a fresh Node goes back to UNTESTED and passes preflight again.
func TestRejoinGoesBackToUntested(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")
	if err := h.kube.CoreV1().Nodes().Delete(ctx, "gpu-0", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.wantState(m.ID, fsm.Healthy)

	h.clock.Advance(10 * time.Minute)
	h.addNode("gpu-0") // new Node object, new UID, pool's untested taint
	if again := h.register("gpu-0", "serial-gpu-0"); again.ID != m.ID {
		t.Fatal("same hardware registered as a different machine")
	}
	h.settle()
	h.wantState(m.ID, fsm.Untested)
	h.wantNode("gpu-0", fsm.Untested)
	trs, _ := h.store.ListTransitions(ctx, m.ID, 1)
	if tr, _ := fsm.Lookup(trs[0].From, trs[0].To); tr.Trigger != fsm.NodeRejoined {
		t.Fatalf("transition = %+v", trs[0])
	}
	h.finishPreflight(m.ID, store.PreflightPass)
	h.settle()
	h.wantState(m.ID, fsm.Healthy)
	h.wantNode("gpu-0", fsm.Healthy)
	h.wantPath(m.ID, fsm.Untested, fsm.Healthy, fsm.Untested, fsm.Healthy)
}

// insertingStore adds the method the store contract lacks, so the tests can
// show what the controller does once it exists.
type insertingStore struct {
	store.Store
	extra map[string]store.RepairAction
}

func (s *insertingStore) InsertRepairAction(_ context.Context, a store.RepairAction) error {
	s.extra[a.ActionID] = a
	return nil
}

func (s *insertingStore) ListRepairActions(ctx context.Context, f store.ActionFilter) ([]store.RepairAction, error) {
	out, err := s.Store.ListRepairActions(ctx, f)
	for _, a := range s.extra {
		if a.MachineID == f.MachineID && len(f.Statuses) == 0 {
			out = append([]store.RepairAction{a}, out...)
		}
	}
	return out, err
}

// No fault found: the CSP rejects the case. The machine stays in CSP_REPAIR
// with a notify for a human, and is never put back by itself.
func TestCSPNoFaultFoundStaysWithNotify(t *testing.T) {
	for _, withInsert := range []bool{true, false} {
		name := "store can insert an action"
		if !withInsert {
			name = "store contract as it is"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			if withInsert {
				h.store = &insertingStore{Store: h.mem, extra: map[string]store.RepairAction{}}
				h.newController()
			}
			m := h.healthy("gpu-0")
			h.inject(m, "xid:64", events.Hard) // the rule goes straight to the CSP
			h.settle()
			h.wantPath(m.ID, fsm.Untested, fsm.Healthy, fsm.Quarantined, fsm.CSPRepair)
			if len(h.infra.Records()) != 0 {
				t.Fatal("xid:64 ran a local repair first")
			}

			h.csp.finish("NO_FAULT_FOUND")
			h.settle()
			h.clock.Advance(24 * time.Hour)
			h.settle()

			h.wantState(m.ID, fsm.CSPRepair)
			h.wantNode("gpu-0", fsm.CSPRepair)
			cases, _ := h.store.ListCspCases(ctx, store.CaseFilter{MachineID: m.ID})
			if len(cases) != 1 || cases[0].Status != store.CaseRejected || !strings.Contains(cases[0].Resolution, "NO_FAULT_FOUND") || cases[0].ResolvedAt.IsZero() {
				t.Fatalf("cases = %+v", cases)
			}
			if h.csp.reports != 1 {
				t.Fatalf("reported %d times, want 1", h.csp.reports)
			}
			if a := h.action(m.ID, policy.ActionCSPReport); a.Status != store.ActionFailed || !strings.Contains(a.Error, "needs a human") {
				t.Fatalf("csp_report = %+v", a)
			}
			notifies := 0
			for _, a := range h.actions(m.ID) {
				if a.Action == policy.ActionNotify {
					notifies++
					if a.Signature != "xid:64" || a.RuleName != "row-remap-failure" {
						t.Errorf("notify = %+v", a)
					}
				}
			}
			if want := map[bool]int{true: 1, false: 0}[withInsert]; notifies != want {
				t.Fatalf("%d notify actions, want %d", notifies, want)
			}
		})
	}
}

// Repaired in place: the operation finishes without error and the same
// machine is on a Ready node, so it goes to UNTESTED.
func TestCSPRepairedInPlace(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")
	h.inject(m, "xid:64", events.Hard)
	h.settle()
	h.wantState(m.ID, fsm.CSPRepair)

	setReady(h, "gpu-0", false) // the host is being worked on
	h.csp.finish("")
	h.settle()
	h.wantState(m.ID, fsm.CSPRepair) // done, but not back yet
	setReady(h, "gpu-0", true)
	h.settle()
	h.wantState(m.ID, fsm.Untested)
	trs, _ := h.store.ListTransitions(ctx, m.ID, 1)
	if tr, _ := fsm.Lookup(trs[0].From, trs[0].To); tr.Trigger != fsm.HostReturned {
		t.Fatalf("transition = %+v", trs[0])
	}
	cases, _ := h.store.ListCspCases(ctx, store.CaseFilter{MachineID: m.ID})
	if cases[0].Status != store.CaseResolved {
		t.Fatalf("case = %+v", cases[0])
	}
	if a := h.action(m.ID, policy.ActionCSPReport); a.Status != store.ActionSucceeded {
		t.Fatalf("csp_report = %+v", a)
	}
}

// API errors and timeouts: the report is retried with backoff, and however
// many tries it takes there is one case for the machine.
func TestCSPReportRetriesWithBackoff(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")
	h.csp.failNext = 2
	h.inject(m, "xid:64", events.Hard)
	h.settle() // first try fails; the passes after it are inside the backoff
	h.wantState(m.ID, fsm.Quarantined)
	if h.csp.failNext != 1 {
		t.Fatalf("the report was retried without backoff (%d failures left)", h.csp.failNext)
	}
	cases, _ := h.store.ListCspCases(ctx, store.CaseFilter{MachineID: m.ID})
	if len(cases) != 1 || cases[0].CSPCaseRef != "" || cases[0].Status != store.CaseOpen {
		t.Fatalf("cases after a failed report = %+v", cases)
	}

	h.clock.Advance(6 * time.Second) // first backoff is 5s
	h.settle()
	h.wantState(m.ID, fsm.Quarantined)
	h.clock.Advance(6 * time.Second) // second is 10s: not yet
	h.settle()
	h.wantState(m.ID, fsm.Quarantined)
	h.clock.Advance(5 * time.Second)
	h.settle()
	h.wantState(m.ID, fsm.CSPRepair)

	cases, _ = h.store.ListCspCases(ctx, store.CaseFilter{MachineID: m.ID})
	if len(cases) != 1 || cases[0].CSPCaseRef != "operation-1" {
		t.Fatalf("cases = %+v", cases)
	}
	if h.csp.reports != 1 || len(h.csp.ops) != 1 {
		t.Fatalf("%d successful reports and %d operations, want 1 and 1", h.csp.reports, len(h.csp.ops))
	}

	// Polling errors are retried the same way.
	h.csp.failNext = 1
	h.csp.finish("")
	h.clock.Advance(time.Minute)
	h.settle()
	h.wantState(m.ID, fsm.CSPRepair)
	h.clock.Advance(time.Minute)
	h.settle()
	h.wantState(m.ID, fsm.Untested)
}

// A restarted controller resumes from the saved cursor.
func TestRestartResumesFromCursor(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")
	h.inject(m, "xid:43", events.Info)
	h.settle()
	saved := h.controllerState()
	if saved.Cursor.IngestedAt.IsZero() || saved.Leader != "controller-0" || !saved.LastHeartbeat.Equal(h.clock.Now()) {
		t.Fatalf("saved state = %+v", saved)
	}
	if h.c.Cursor() != saved.Cursor {
		t.Fatalf("cursor in memory %+v differs from saved %+v", h.c.Cursor(), saved.Cursor)
	}

	h.newController()
	if h.c.Cursor() != saved.Cursor {
		t.Fatalf("restarted at %+v, want the saved cursor %+v", h.c.Cursor(), saved.Cursor)
	}
	// Nothing before the cursor is read again; what comes after is handled.
	if evs, _, _ := h.store.TailEvents(ctx, h.c.Cursor(), 0); len(evs) != 0 {
		t.Fatalf("%d events after the saved cursor, want 0", len(evs))
	}
	h.clock.Advance(time.Minute)
	ev := h.inject(m, "xid:63", events.Soft)
	if err := h.c.Step(ctx); err != nil {
		t.Fatal(err)
	}
	h.wantState(m.ID, fsm.Repairing) // idle node: degraded, then straight to the reset
	if got := h.controllerState().Cursor; got.EventID != ev.ID || !got.IngestedAt.After(saved.Cursor.IngestedAt) {
		t.Fatalf("cursor after the step = %+v", got)
	}
}

// A restarted controller picks up a RUNNING action: it continues one whose
// Job finishes, and times out one that never does.
func TestRestartResumesRunningAction(t *testing.T) {
	setup := func(t *testing.T) (*harness, store.Machine, store.RepairAction) {
		h := newHarness(t)
		m := h.healthy("gpu-0")
		h.inject(m, "xid:63", events.Soft)
		h.settle()
		h.wantState(m.ID, fsm.Repairing)
		a := h.action(m.ID, "gpu_reset")
		if a.Status != store.ActionRunning {
			t.Fatalf("action = %+v", a)
		}
		h.newController() // restart with the action in flight
		return h, m, a
	}
	t.Run("continues", func(t *testing.T) {
		h, m, a := setup(t)
		h.settle()
		if n := len(h.jobs(m.ID)); n != 1 {
			t.Fatalf("%d action jobs after the restart, want the same 1", n)
		}
		h.finishActionJob(m.ID, true)
		h.settle()
		h.wantState(m.ID, fsm.Untested)
		if got := h.action(m.ID, "gpu_reset"); got.ActionID != a.ActionID || got.Status != store.ActionSucceeded {
			t.Fatalf("action = %+v", got)
		}
	})
	t.Run("times out", func(t *testing.T) {
		h, m, a := setup(t)
		h.clock.Advance(31 * time.Minute) // per-action timeout is 30m
		h.settle()
		var first store.RepairAction
		for _, x := range h.actions(m.ID) {
			if x.ActionID == a.ActionID {
				first = x
			}
		}
		if first.Status != store.ActionTimedOut || first.FinishedAt.IsZero() || first.Error == "" {
			t.Fatalf("action = %+v", first)
		}
		// Timed out -> QUARANTINED, and the rung still has budget (1 of 2).
		h.wantPath(m.ID, fsm.Untested, fsm.Healthy, fsm.Degraded, fsm.Repairing, fsm.Quarantined, fsm.Repairing)
	})
	t.Run("fails", func(t *testing.T) {
		h, m, a := setup(t)
		h.settle()
		h.finishActionJob(m.ID, false)
		if err := h.c.Resync(ctx); err != nil {
			t.Fatal(err)
		}
		var failed store.RepairAction
		for _, x := range h.actions(m.ID) {
			if x.ActionID == a.ActionID {
				failed = x
			}
		}
		if failed.Status != store.ActionFailed || failed.Error != "nvidia-smi -r failed" {
			t.Fatalf("action = %+v", failed)
		}
	})
}

// Preflight FAIL: the rule comes from the preflight:* event node-preflight
// wrote, and a second failure climbs the ladder.
func TestPreflightFailFollowsPolicy(t *testing.T) {
	h := newHarness(t)
	m := h.boot("gpu-0")
	h.settle()
	h.finishPreflight(m.ID, store.PreflightFail, "matmul_checksum_mismatch")
	h.settle()
	h.wantPath(m.ID, fsm.Untested, fsm.Quarantined, fsm.Repairing, fsm.Untested)
	trs, _ := h.store.ListTransitions(ctx, m.ID, 0)
	if q := trs[2]; q.RuleName != "preflight-sdc" || q.TriggerEventID == "" {
		t.Fatalf("quarantine = %+v", q)
	}
	if a := h.action(m.ID, policy.ActionReboot); a.Signature != events.SigPreflightSDC {
		t.Fatalf("action = %+v", a)
	}
	if job := h.preflightJob(m.ID); env(job.Spec.Template.Spec.Containers[0])[preflight.EnvTrigger] != string(store.TriggerPostRepair) {
		t.Fatal("re-test after a repair must be a POST_REPAIR run")
	}

	h.finishPreflight(m.ID, store.PreflightFail, "matmul_checksum_mismatch")
	h.settle()
	h.wantState(m.ID, fsm.CSPRepair)
	cases, _ := h.store.ListCspCases(ctx, store.CaseFilter{MachineID: m.ID})
	if len(cases) != 1 || cases[0].FaultReason != csp.BehaviorSilentDataCorruption {
		t.Fatalf("cases = %+v", cases)
	}
}

// Preflight ERROR or a lost Job is retried under a new run ID, a bounded
// number of times, and then flagged for a human.
func TestPreflightErrorRetriesThenNotify(t *testing.T) {
	h := newHarness(t)
	m := h.boot("gpu-0")
	h.settle()
	first := h.preflightJob(m.ID).Labels[preflight.LabelRunID]

	h.finishPreflight(m.ID, store.PreflightError)
	h.settle()
	second := h.preflightJob(m.ID).Labels[preflight.LabelRunID]
	if second == first {
		t.Fatal("retry reused the run ID")
	}
	h.wantState(m.ID, fsm.Untested)

	// The second Job is lost: it fails without writing a result.
	job := h.preflightJob(m.ID)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	if _, err := h.kube.BatchV1().Jobs(testNamespace).UpdateStatus(ctx, &job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	third := h.preflightJob(m.ID).Labels[preflight.LabelRunID]
	if third == second || third == first {
		t.Fatal("retry reused a run ID")
	}

	// The third never reports: it times out. That was the last attempt.
	h.clock.Advance(31 * time.Minute)
	h.settle()
	h.wantState(m.ID, fsm.Quarantined)
	h.wantPath(m.ID, fsm.Untested, fsm.Quarantined)
	n := h.action(m.ID, policy.ActionNotify)
	if n.Signature != sigPreflightRunError || n.Status != store.ActionSucceeded {
		t.Fatalf("notify = %+v", n)
	}
	h.clock.Advance(48 * time.Hour)
	h.settle()
	h.wantState(m.ID, fsm.Quarantined) // waits for a human
	if len(h.actions(m.ID)) != 1 || len(h.infra.Records()) != 0 {
		t.Fatalf("automation carried on past a notify: %+v", h.actions(m.ID))
	}
}

// Events no rule matches follow the severity default. A HARD one quarantines
// and, with no ladder to run, flags the machine; INFO is recorded only.
func TestNoRuleDefaults(t *testing.T) {
	tests := []struct {
		sig        events.Signature
		sev        events.Severity
		want       fsm.State
		wantNotify bool
	}{
		{"xid:43", events.Info, fsm.Healthy, false},
		{"xid:92", events.Soft, fsm.Degraded, true},
		{"xid:95", events.Hard, fsm.Quarantined, true},
	}
	for _, tc := range tests {
		t.Run(string(tc.sig), func(t *testing.T) {
			h := newHarness(t)
			m := h.healthy("gpu-0")
			ev := h.inject(m, tc.sig, tc.sev)
			h.settle()
			h.clock.Advance(72 * time.Hour)
			h.settle()
			h.wantState(m.ID, tc.want)
			h.wantNode("gpu-0", tc.want)
			if got := h.hasAction(m.ID, policy.ActionNotify); got != tc.wantNotify {
				t.Fatalf("notify recorded = %v, want %v", got, tc.wantNotify)
			}
			if !tc.wantNotify {
				return
			}
			if n := len(h.actions(m.ID)); n != 1 {
				t.Fatalf("%d actions, want only the notify", n)
			}
			trs, _ := h.store.ListTransitions(ctx, m.ID, 1)
			if trs[0].RuleName != "" || trs[0].TriggerEventID != ev.ID || !strings.Contains(trs[0].Reason, "no rule") {
				t.Fatalf("transition = %+v", trs[0])
			}
		})
	}
}

// The ladder with a notify at the end: kubelet unhealthy is rebooted, then
// recreated, then left QUARANTINED with the flag.
func TestLadderEndsInNotify(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")
	for i, want := range []policy.Action{policy.ActionReboot, policy.ActionRecreate} {
		h.inject(m, events.SigHostKubeletUnhealthy, events.Hard)
		h.settle()
		h.wantState(m.ID, fsm.Untested)
		if a := h.actions(m.ID)[0]; a.Action != want || a.Rung != int64(i) || a.EvidenceURI == "" {
			t.Fatalf("attempt %d ran %+v, want %s", i, a, want)
		}
		h.finishPreflight(m.ID, store.PreflightPass)
		h.settle()
		h.clock.Advance(time.Hour)
	}
	h.inject(m, events.SigHostKubeletUnhealthy, events.Hard)
	h.settle()
	h.wantState(m.ID, fsm.Quarantined)
	n := h.action(m.ID, policy.ActionNotify)
	if n.Rung != 2 || n.RuleName != "node-software-unhealthy" {
		t.Fatalf("notify = %+v", n)
	}
	// The reboot budget (1 in 24h) comes back; a flagged machine still waits.
	h.clock.Advance(48 * time.Hour)
	h.settle()
	h.wantState(m.ID, fsm.Quarantined)
	if len(h.infra.Records()) != 2 {
		t.Fatalf("infra records = %+v", h.infra.Records())
	}
}

// Dry-run with nothing behind it records every action and touches nothing.
func TestDryRunExecutorTouchesNothing(t *testing.T) {
	h := newHarness(t)
	dry := NewDryRunExecutor(nil, nil)
	c, err := New(h.cfg, Deps{Store: h.store, Kube: h.kube, CSP: h.csp, Clock: h.clock, Executor: dry, Infra: h.infra, Evidence: h.evid})
	if err != nil {
		t.Fatal(err)
	}
	h.c = c
	m := h.boot("gpu-0")
	before := clusterWrites(h)
	h.settle()
	// The test stands in for preflight, using the run ID the dry run chose.
	jobs, _ := dry.PreflightJobs(ctx, m.ID)
	if len(jobs) != 1 {
		t.Fatalf("dry-run preflight jobs = %+v", jobs)
	}
	run := store.PreflightRun{MachineID: m.ID, RunID: jobs[0].RunID, Trigger: store.TriggerNew, SuiteVersion: "v", StartedAt: h.clock.Now()}
	if err := h.store.StartPreflightRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	run.Result, run.FinishedAt = store.PreflightPass, h.clock.Now()
	if err := h.store.FinishPreflightRun(ctx, run, nil); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.wantState(m.ID, fsm.Healthy)
	h.inject(m, "xid:63", events.Soft)
	h.settle()
	h.wantState(m.ID, fsm.Untested) // gpu_reset recorded as done

	if got := clusterWrites(h); got != before {
		t.Fatalf("dry run made %d writes to the cluster", got-before)
	}
	ops := map[string]int{}
	for _, r := range dry.Records() {
		ops[r.Op]++
	}
	if ops["gpu_reset"] != 1 || ops["drain"] == 0 || ops["apply_state"] == 0 || ops["run_preflight"] != 2 {
		t.Fatalf("records = %v", ops)
	}
}
