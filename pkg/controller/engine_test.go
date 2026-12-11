package controller

import (
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/store"
)

const day = 24 * time.Hour

func seedPolicy(t *testing.T) *policy.Policy {
	t.Helper()
	p, err := policy.Seed()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func testEvent(id string, sig events.Signature, sev events.Severity) events.Event {
	return events.Event{MachineID: "m1", ID: id, Signature: sig, Severity: sev, Time: t0, IngestedAt: t0,
		Source: events.SourceNodeMonitor, BurstCount: 1}
}

func past(sig events.Signature, a policy.Action, age time.Duration) store.RepairAction {
	return store.RepairAction{MachineID: "m1", ActionID: fmt.Sprintf("old-%s-%s", a, age), Signature: sig, Action: a,
		Status: store.ActionSucceeded, CreatedAt: t0.Add(-age), FinishedAt: t0.Add(-age)}
}

// TestDecideLadder drives a QUARANTINED (or idle DEGRADED) machine through
// every rung of every seeded rule: what the engine does with no history,
// with each budget spent, and with attempts outside the window.
func TestDecideLadder(t *testing.T) {
	pol := seedPolicy(t)
	type want struct {
		op     Op
		to     fsm.State
		action policy.Action
		rung   int64
		reason csp.FaultBehavior
	}
	repair := func(a policy.Action, rung int64) want {
		return want{op: OpTransition, to: fsm.Repairing, action: a, rung: rung}
	}
	toCSP := func(r csp.FaultBehavior) want { return want{op: OpOpenCSP, to: fsm.CSPRepair, reason: r} }
	notify := func(rung int64) want { return want{op: OpRecordNotify, action: policy.ActionNotify, rung: rung} }
	tests := []struct {
		name    string
		sig     events.Signature
		history []store.RepairAction
		want    want
	}{
		{"xid79: reboot", "xid:79", nil, repair(policy.ActionReboot, 0)},
		{"xid79: rebooted this week -> csp", "xid:79", []store.RepairAction{past("xid:79", policy.ActionReboot, 2*day)}, toCSP(csp.BehaviorUnrecoverableGPU)},
		{"xid79: reboot was for another signature", "xid:79", []store.RepairAction{past("xid:74", policy.ActionReboot, 2*day)}, repair(policy.ActionReboot, 0)},
		{"xid79: reboot 40 days ago -> reboot", "xid:79", []store.RepairAction{past("xid:79", policy.ActionReboot, 40*day)}, repair(policy.ActionReboot, 0)},
		{"xid79: failed reboot still counts", "xid:79", []store.RepairAction{
			func() store.RepairAction {
				a := past("xid:79", policy.ActionReboot, time.Hour)
				a.Status = store.ActionFailed
				return a
			}()}, toCSP(csp.BehaviorUnrecoverableGPU)},
		{"xid64: straight to the csp", "xid:64", nil, toCSP(csp.BehaviorChipError)},
		{"preflight sdc: reboot", events.SigPreflightSDC, nil, repair(policy.ActionReboot, 0)},
		{"preflight sdc: rebooted -> csp", events.SigPreflightSDC, []store.RepairAction{past(events.SigPreflightSDC, policy.ActionReboot, day)}, toCSP(csp.BehaviorSilentDataCorruption)},
		{"kubelet: reboot", events.SigHostKubeletUnhealthy, nil, repair(policy.ActionReboot, 0)},
		{"kubelet: rebooted today -> recreate", events.SigHostKubeletUnhealthy,
			[]store.RepairAction{past(events.SigHostKubeletUnhealthy, policy.ActionReboot, time.Hour)}, repair(policy.ActionRecreate, 1)},
		{"kubelet: rebooted and recreated -> notify", events.SigHostKubeletUnhealthy, []store.RepairAction{
			past(events.SigHostKubeletUnhealthy, policy.ActionReboot, time.Hour), past(events.SigHostKubeletUnhealthy, policy.ActionRecreate, 3*day)}, notify(2)},
		{"config drift: recreate", events.SigHostConfigDrift, nil, repair(policy.ActionRecreate, 0)},
		{"config drift: recreated -> notify", events.SigHostConfigDrift,
			[]store.RepairAction{past(events.SigHostConfigDrift, policy.ActionRecreate, day)}, notify(1)},
		{"unreachable: reboot", events.SigHostNodeUnreachable, nil, repair(policy.ActionReboot, 0)},
		{"unreachable: rebooted -> csp", events.SigHostNodeUnreachable,
			[]store.RepairAction{past(events.SigHostNodeUnreachable, policy.ActionReboot, day)}, toCSP(csp.BehaviorPerformance)},
		{"no rule -> notify", "xid:95", nil, notify(0)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ev := testEvent("e1", tc.sig, events.Hard)
			rule, _ := pol.RuleFor(tc.sig)
			in := Input{
				Now:     t0,
				Machine: store.Machine{ID: "m1", State: fsm.Quarantined, StateVersion: 7, StateSince: t0},
				Policy:  pol, Events: []events.Event{ev}, Actions: tc.history,
				Last: &store.Transition{To: fsm.Quarantined, RuleName: rule.Name, TriggerEventID: "e1"},
			}
			d := Decide(in)
			if d.Op != tc.want.op || d.To != tc.want.to {
				t.Fatalf("Decide = op %d to %q (%s), want op %d to %q", d.Op, d.To, d.Reason, tc.want.op, tc.want.to)
			}
			if d.Fault.Signature != tc.sig || d.Fault.EventID != "e1" {
				t.Errorf("fault = %+v", d.Fault)
			}
			if tc.want.op == OpOpenCSP {
				if d.Plan.Reason != tc.want.reason {
					t.Errorf("csp reason = %s, want %s", d.Plan.Reason, tc.want.reason)
				}
				return
			}
			a := d.Action
			if a == nil || a.Action != tc.want.action || a.Rung != tc.want.rung || a.Signature != tc.sig || a.RuleName == "" || a.PolicyVersion != pol.Version {
				t.Fatalf("action = %+v, want %s rung %d", a, tc.want.action, tc.want.rung)
			}
			if tc.want.op == OpTransition && (a.Status != store.ActionPending || a.ActionID != stayActionID("m1", 8)) {
				t.Errorf("repair row = %+v", a)
			}
			if d.Reason == "" {
				t.Error("no reason")
			}
		})
	}
}

// TestDecideByState covers the engine's choice in each state it handles.
func TestDecideByState(t *testing.T) {
	pol := seedPolicy(t)
	xid63 := testEvent("soft", "xid:63", events.Soft)
	xid79 := testEvent("hard", "xid:79", events.Hard)
	info := testEvent("info", "xid:43", events.Info)
	degraded := store.Machine{ID: "m1", State: fsm.Degraded, StateVersion: 3, StateSince: t0.Add(-time.Hour)}
	lastSoft := &store.Transition{To: fsm.Degraded, RuleName: "row-remap-pending", TriggerEventID: "soft"}
	resets := []store.RepairAction{past("xid:63", "gpu_reset", day), past("xid:63", "gpu_reset", 2*day)}
	running := store.RepairAction{MachineID: "m1", ActionID: stayActionID("m1", 5), Signature: "xid:79",
		RuleName: "xid-79-fallen-off-bus", Action: policy.ActionReboot, Status: store.ActionRunning, CreatedAt: t0.Add(-10 * time.Minute)}
	with := func(s store.ActionStatus) []store.RepairAction {
		a := running
		a.Status = s
		return []store.RepairAction{a}
	}
	repairing := store.Machine{ID: "m1", State: fsm.Repairing, StateVersion: 5, StateSince: t0}
	lastHard := &store.Transition{To: fsm.Repairing, RuleName: "xid-79-fallen-off-bus", TriggerEventID: "hard"}

	tests := []struct {
		name   string
		in     Input
		op     Op
		to     fsm.State
		action policy.Action // on the row attached or driven
	}{
		{"healthy, nothing new", Input{Machine: store.Machine{State: fsm.Healthy}}, OpNone, "", ""},
		{"healthy, info only", Input{Machine: store.Machine{State: fsm.Healthy}, Events: []events.Event{info}}, OpNone, "", ""},
		{"healthy, soft rule", Input{Machine: store.Machine{State: fsm.Healthy}, Events: []events.Event{xid63}}, OpTransition, fsm.Degraded, ""},
		{"healthy, hard rule", Input{Machine: store.Machine{State: fsm.Healthy}, Events: []events.Event{xid79}}, OpTransition, fsm.Quarantined, ""},
		{"healthy, burst: hard wins", Input{Machine: store.Machine{State: fsm.Healthy}, Events: []events.Event{info, xid63, xid79}}, OpTransition, fsm.Quarantined, ""},
		{"healthy, hard without a rule: notify in the same commit", Input{Machine: store.Machine{State: fsm.Healthy},
			Events: []events.Event{testEvent("x", "xid:95", events.Hard)}}, OpTransition, fsm.Quarantined, policy.ActionNotify},
		{"healthy, preflight event from the stay in UNTESTED is not judged again",
			Input{Machine: store.Machine{State: fsm.Healthy, StateSince: t0.Add(time.Minute)}, Events: []events.Event{
				func() events.Event {
					e := testEvent("pf", events.SigPreflightSDC, events.Hard)
					e.Source = events.SourcePreflight
					return e
				}()}}, OpNone, "", ""},

		{"degraded, busy, before the deadline", Input{Machine: degraded, Events: []events.Event{xid63}, Last: lastSoft}, OpNone, "", ""},
		{"degraded, idle", Input{Machine: degraded, Events: []events.Event{xid63}, Last: lastSoft, Idle: true}, OpTransition, fsm.Repairing, "gpu_reset"},
		{"degraded, busy, deadline passed", Input{Machine: store.Machine{ID: "m1", State: fsm.Degraded, StateSince: t0.Add(-13 * time.Hour)},
			Events: []events.Event{xid63}, Last: lastSoft}, OpTransition, fsm.Repairing, "gpu_reset"},
		{"degraded, hard event: escalation", Input{Machine: degraded, Events: []events.Event{xid63, xid79}, Last: lastSoft}, OpTransition, fsm.Quarantined, ""},
		{"degraded, idle, budget spent: quarantine on the way to the csp",
			Input{Machine: degraded, Events: []events.Event{xid63}, Last: lastSoft, Idle: true, Actions: resets}, OpTransition, fsm.Quarantined, ""},
		{"degraded, busy, budget spent: keeps draining",
			Input{Machine: degraded, Events: []events.Event{xid63}, Last: lastSoft, Actions: resets}, OpNone, "", ""},

		{"repairing, action running", Input{Machine: repairing, Last: lastHard, Actions: with(store.ActionRunning), ActionTimeout: 30 * time.Minute}, OpRunAction, "", policy.ActionReboot},
		{"repairing, action pending", Input{Machine: repairing, Last: lastHard, Actions: with(store.ActionPending), ActionTimeout: 30 * time.Minute}, OpRunAction, "", policy.ActionReboot},
		{"repairing, action past its timeout", Input{Machine: repairing, Last: lastHard, Actions: with(store.ActionRunning), ActionTimeout: 5 * time.Minute}, OpTimeoutAction, "", policy.ActionReboot},
		{"repairing, succeeded: always re-test", Input{Machine: repairing, Last: lastHard, Actions: with(store.ActionSucceeded)}, OpTransition, fsm.Untested, ""},
		{"repairing, failed", Input{Machine: repairing, Last: lastHard, Actions: with(store.ActionFailed)}, OpTransition, fsm.Quarantined, ""},
		{"repairing, timed out", Input{Machine: repairing, Last: lastHard, Actions: with(store.ActionTimedOut)}, OpTransition, fsm.Quarantined, ""},
		{"repairing, no action row", Input{Machine: repairing, Last: lastHard}, OpTransition, fsm.Quarantined, ""},

		{"quarantined and flagged: waits for a human", Input{
			Machine: store.Machine{ID: "m1", State: fsm.Quarantined, StateVersion: 9},
			Last:    &store.Transition{To: fsm.Quarantined, RuleName: "xid-79-fallen-off-bus", TriggerEventID: "hard"}, Events: []events.Event{xid79},
			Actions: []store.RepairAction{{ActionID: stayActionID("m1", 9), Action: policy.ActionNotify}}}, OpNone, "", ""},
		{"retired: nothing", Input{Machine: store.Machine{State: fsm.Retired}, Events: []events.Event{xid79}}, OpNone, "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.Now, tc.in.Policy = t0, pol
			d := Decide(tc.in)
			if d.Op != tc.op || (tc.op == OpTransition && d.To != tc.to) {
				t.Fatalf("Decide = op %d to %q (%s), want op %d to %q", d.Op, d.To, d.Reason, tc.op, tc.to)
			}
			if d.Op == OpTransition {
				if err := fsm.Validate(tc.in.Machine.State, d.To); err != nil {
					t.Fatalf("engine chose an illegal transition: %v", err)
				}
			}
			var got policy.Action
			if d.Action != nil {
				got = d.Action.Action
			}
			if got != tc.action {
				t.Fatalf("action row = %q, want %q", got, tc.action)
			}
		})
	}
}

func TestDecidePreflight(t *testing.T) {
	pol := seedPolicy(t)
	m := store.Machine{ID: "m1", State: fsm.Untested, StateVersion: 4}
	run1 := preflightRunID("m1", 4, 1)
	attempt := func(n int, age time.Duration, failed bool) PreflightAttempt {
		return PreflightAttempt{RunID: preflightRunID("m1", 4, n), Attempt: n, CreatedAt: t0.Add(-age), Failed: failed}
	}
	run := func(id string, r store.PreflightOutcome) store.PreflightRun {
		return store.PreflightRun{MachineID: "m1", RunID: id, Result: r, FinishedAt: t0.Add(-time.Minute)}
	}
	sdc := testEvent("pf", events.SigPreflightSDC, events.Hard)
	three := []PreflightAttempt{attempt(1, time.Hour, true), attempt(2, 50*time.Minute, true), attempt(3, 40*time.Minute, true)}
	runError := syntheticEvent(Input{Machine: m, Now: t0}, deterministicID("preflight-run-error", "m1", int64(4)), sigPreflightRunError, "")

	tests := []struct {
		name     string
		attempts []PreflightAttempt
		runs     []store.PreflightRun
		events   []events.Event
		op       PreflightOp
		to       fsm.State
		attempt  int
		rule     string
	}{
		{"no job yet: start", nil, nil, nil, PreflightStart, "", 1, ""},
		{"running: wait", []PreflightAttempt{attempt(1, time.Minute, false)}, nil, nil, PreflightWait, "", 0, ""},
		{"started, no result: wait", []PreflightAttempt{attempt(1, time.Minute, false)}, []store.PreflightRun{run(run1, "")}, nil, PreflightWait, "", 0, ""},
		{"pass", []PreflightAttempt{attempt(1, time.Minute, false)}, []store.PreflightRun{run(run1, store.PreflightPass)}, nil, PreflightMove, fsm.Healthy, 0, ""},
		{"a pass of another run does not count", []PreflightAttempt{attempt(1, time.Minute, false)}, []store.PreflightRun{run("other", store.PreflightPass)}, nil, PreflightWait, "", 0, ""},
		{"fail with its event", []PreflightAttempt{attempt(1, time.Minute, false)}, []store.PreflightRun{run(run1, store.PreflightFail)},
			[]events.Event{sdc}, PreflightMove, fsm.Quarantined, 0, "preflight-sdc"},
		{"fail, event not there yet: wait", []PreflightAttempt{attempt(1, time.Minute, false)},
			[]store.PreflightRun{{RunID: run1, Result: store.PreflightFail, FinishedAt: t0.Add(-time.Second)}}, nil, PreflightWait, "", 0, ""},
		{"fail, event never came: raise one", []PreflightAttempt{attempt(1, time.Minute, false)}, []store.PreflightRun{run(run1, store.PreflightFail)}, nil, PreflightAppend, "", 0, ""},
		{"error: retry", []PreflightAttempt{attempt(1, time.Minute, false)}, []store.PreflightRun{run(run1, store.PreflightError)}, nil, PreflightStart, "", 2, ""},
		{"job failed: retry", []PreflightAttempt{attempt(1, time.Minute, true)}, nil, nil, PreflightStart, "", 2, ""},
		{"timed out: retry", []PreflightAttempt{attempt(1, 31*time.Minute, false)}, nil, nil, PreflightStart, "", 2, ""},
		{"second attempt running: wait", []PreflightAttempt{attempt(2, time.Minute, false), attempt(1, time.Hour, true)}, nil, nil, PreflightWait, "", 0, ""},
		{"out of attempts: raise an event", three, nil, nil, PreflightAppend, "", 0, ""},
		{"out of attempts, event raised: quarantine", three, nil, []events.Event{runError}, PreflightMove, fsm.Quarantined, 0, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := DecidePreflight(PreflightInput{
				Input:    Input{Now: t0, Machine: m, Policy: pol, Events: tc.events},
				Attempts: tc.attempts, Runs: tc.runs, MaxAttempts: 3, Timeout: 30 * time.Minute, EventWait: 15 * time.Second,
			})
			if d.Op != tc.op {
				t.Fatalf("op = %d (%s), want %d", d.Op, d.Why, tc.op)
			}
			switch d.Op {
			case PreflightStart:
				if d.Attempt != tc.attempt || d.RunID != preflightRunID("m1", 4, tc.attempt) {
					t.Fatalf("start = attempt %d run %s", d.Attempt, d.RunID)
				}
			case PreflightMove:
				if d.Decision.To != tc.to || d.Decision.Fault.RuleName() != tc.rule {
					t.Fatalf("move to %s rule %q, want %s %q", d.Decision.To, d.Decision.Fault.RuleName(), tc.to, tc.rule)
				}
				if tc.to == fsm.Quarantined && tc.rule == "" && (d.Decision.Action == nil || d.Decision.Action.Action != policy.ActionNotify) {
					t.Fatal("quarantine with no ladder must carry a notify")
				}
			case PreflightAppend:
				if err := d.Event.Validate(); err != nil || d.Event.Source != events.SourceController || d.Event.Signature.Domain() != events.DomainPreflight {
					t.Fatalf("event = %+v, err %v", d.Event, err)
				}
			}
		})
	}
}

func TestSoakPassed(t *testing.T) {
	done := t0.Add(-10 * day)
	a := store.RepairAction{Signature: "xid:63", Action: "gpu_reset", Status: store.ActionSucceeded, FinishedAt: done}
	pass := store.PreflightRun{Result: store.PreflightPass, FinishedAt: done.Add(time.Hour)}
	at := func(d time.Duration) events.Event {
		return events.Event{Signature: "xid:63", Time: done.Add(d)}
	}
	tests := []struct {
		name string
		a    store.RepairAction
		soak time.Duration
		runs []store.PreflightRun
		evs  []events.Event
		want bool
	}{
		{"clean for the soak period", a, 7 * day, []store.PreflightRun{pass}, nil, true},
		{"soak not over yet", a, 30 * day, []store.PreflightRun{pass}, nil, false},
		{"never passed preflight", a, 7 * day, nil, nil, false},
		{"preflight pass was before the repair", a, 7 * day, []store.PreflightRun{{Result: store.PreflightPass, FinishedAt: done.Add(-time.Hour)}}, nil, false},
		{"preflight failed", a, 7 * day, []store.PreflightRun{{Result: store.PreflightFail, FinishedAt: done.Add(time.Hour)}}, nil, false},
		{"recurrence inside the soak", a, 7 * day, []store.PreflightRun{pass}, []events.Event{at(2 * day)}, false},
		{"the event that caused the repair does not count", a, 7 * day, []store.PreflightRun{pass}, []events.Event{at(-time.Minute), at(0)}, true},
		{"another signature does not count", a, 7 * day, []store.PreflightRun{pass}, []events.Event{{Signature: "xid:79", Time: done.Add(day)}}, true},
		{"failed action never soaks", func() store.RepairAction { b := a; b.Status = store.ActionFailed; return b }(), 7 * day, []store.PreflightRun{pass}, nil, false},
		{"already marked", func() store.RepairAction { b := a; b.SoakPassedAt = t0; return b }(), 7 * day, []store.PreflightRun{pass}, nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SoakPassed(tc.a, tc.soak, tc.runs, tc.evs, t0); got != tc.want {
				t.Fatalf("SoakPassed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBrakeView(t *testing.T) {
	v := BrakeView{Profile: testProfile, PoolSize: 40, Allowed: 2, Entered: map[string]bool{"a": true}}
	if !v.Allows("a") || !v.Allows("b") {
		t.Fatal("one of two used: a counted machine and one more may move")
	}
	v.Entered["b"] = true
	if !v.Allows("a") || !v.Allows("b") || v.Allows("c") {
		t.Fatal("limit reached: only machines already counted may move")
	}
	for _, s := range fsm.States() {
		if got, want := Braked(s), s == fsm.Quarantined || s == fsm.Repairing; got != want {
			t.Errorf("Braked(%s) = %v", s, got)
		}
	}
	since := t0.Add(-time.Hour)
	in := []store.Transition{{To: fsm.Healthy, Time: t0}, {To: fsm.Quarantined, Time: since}}
	out := []store.Transition{{To: fsm.Quarantined, Time: since.Add(-time.Second)}, {To: fsm.Degraded, Time: t0}, {To: fsm.CSPRepair, Time: t0}}
	if !enteredInWindow(in, since) || enteredInWindow(out, since) {
		t.Fatal("enteredInWindow counts only moves into QUARANTINED or REPAIRING inside the window")
	}
}

// TestApplyEffect: the Node mirrors each state with the label, exactly that
// state's health taint, and the cordon; taints and cordons that are not the
// controller's are left alone.
func TestApplyEffect(t *testing.T) {
	foreign := corev1.Taint{Key: "nvidia.com/gpu", Effect: corev1.TaintEffectNoSchedule}
	for _, from := range fsm.States() {
		for _, to := range fsm.States() {
			e, ok := fsm.EffectOf(to)
			if !ok {
				continue
			}
			n := &corev1.Node{Spec: corev1.NodeSpec{Taints: []corev1.Taint{foreign}}}
			if pe, ok := fsm.EffectOf(from); ok {
				applyEffect(n, pe)
			}
			applyEffect(n, e)
			if applyEffect(n, e) {
				t.Errorf("%s -> %s: applying the same effect twice reported a change", from, to)
			}
			var health []corev1.Taint
			keptForeign := false
			for _, tt := range n.Spec.Taints {
				if tt == foreign {
					keptForeign = true
				} else {
					health = append(health, tt)
				}
			}
			wantTaints := 0
			if e.Taint != nil {
				wantTaints = 1
			}
			if !keptForeign || len(health) != wantTaints || n.Labels[fsm.StateLabel] != string(to) || n.Spec.Unschedulable != e.Cordon {
				t.Errorf("%s -> %s: node = labels %v taints %v unschedulable %v", from, to, n.Labels, n.Spec.Taints, n.Spec.Unschedulable)
			}
			if e.Taint != nil && (health[0].Key != e.Taint.Key || string(health[0].Effect) != string(e.Taint.Effect)) {
				t.Errorf("%s -> %s: taint = %+v", from, to, health[0])
			}
		}
	}
	// An operator's cordon is not the controller's to lift.
	n := &corev1.Node{Spec: corev1.NodeSpec{Unschedulable: true}}
	healthy, _ := fsm.EffectOf(fsm.Healthy)
	applyEffect(n, healthy)
	if !n.Spec.Unschedulable {
		t.Fatal("lifted a cordon the controller did not place")
	}
}

// TestDrain: evictions go through the eviction API so PodDisruptionBudgets
// hold; only workload pods are evicted; force deletes what is left.
func TestDrain(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")
	mk := func(name, node string, mut func(*corev1.Pod)) {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: corev1.PodSpec{NodeName: node},
			Status: corev1.PodStatus{Phase: corev1.PodRunning}}
		if mut != nil {
			mut(p)
		}
		if _, err := h.kube.CoreV1().Pods("default").Create(ctx, p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	mk("train", "gpu-0", nil)
	mk("protected", "gpu-0", nil)
	mk("elsewhere", "gpu-1", nil)
	mk("daemon", "gpu-0", func(p *corev1.Pod) {
		p.OwnerReferences = []metav1.OwnerReference{{Kind: "DaemonSet", Name: "node-monitor"}}
	})
	mk("static", "gpu-0", func(p *corev1.Pod) { p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"} })
	mk("finished", "gpu-0", func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded })
	mk("preflight", "gpu-0", func(p *corev1.Pod) { p.Labels = map[string]string{preflight.LabelMachineID: m.ID} })

	// The fake API server: an eviction deletes the pod unless a PDB protects it.
	h.kube.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		ev := a.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		if ev.Name == "protected" {
			return true, nil, apierrors.NewTooManyRequests("disruption budget", 1)
		}
		return true, nil, h.kube.Tracker().Delete(schema.GroupVersionResource{Version: "v1", Resource: "pods"}, ev.Namespace, ev.Name)
	})
	exec := NewKubeExecutor(h.kube, h.store, h.cfg)
	target := NodeTarget{MachineID: m.ID, NodeName: "gpu-0", NodeUID: string(h.node("gpu-0").UID)}

	left, err := exec.Drain(ctx, target, false)
	if err != nil || left != 1 {
		t.Fatalf("Drain = %d, %v; want the PDB-protected pod left", left, err)
	}
	left, err = exec.Drain(ctx, target, true)
	if err != nil || left != 0 {
		t.Fatalf("forced Drain = %d, %v; want 0", left, err)
	}
	pods, _ := h.kube.CoreV1().Pods("default").List(ctx, metav1.ListOptions{})
	got := map[string]bool{}
	for _, p := range pods.Items {
		got[p.Name] = true
	}
	for _, keep := range []string{"elsewhere", "daemon", "static", "finished", "preflight"} {
		if !got[keep] {
			t.Errorf("drain removed %s", keep)
		}
	}
	if got["train"] || got["protected"] {
		t.Errorf("pods left: %v", got)
	}
}
