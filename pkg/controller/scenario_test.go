package controller

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/nodeaction"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/store"
)

// The four demo scenarios of docs/PLAN.md, end to end against memstore, the
// fake clientset, a fake CSP and a fake clock.

func env(c corev1.Container) map[string]string {
	out := map[string]string{}
	for _, e := range c.Env {
		out[e.Name] = e.Value
	}
	return out
}

func toleratesHealthTaints(pod corev1.PodSpec) bool {
	for _, key := range append(fsm.HealthTaintKeys(), corev1.TaintNodeUnschedulable) {
		ok := false
		for _, tol := range pod.Tolerations {
			ok = ok || (tol.Operator == corev1.TolerationOpExists && (tol.Key == key || tol.Key == "") && tol.Effect == "")
		}
		if !ok {
			return false
		}
	}
	return true
}

func mountsFakeDir(pod corev1.PodSpec) bool {
	for _, v := range pod.Volumes {
		if v.HostPath == nil || v.HostPath.Path != DefaultJobHostPath || *v.HostPath.Type != corev1.HostPathDirectoryOrCreate {
			continue
		}
		for _, m := range pod.Containers[0].VolumeMounts {
			if m.Name == v.Name && m.MountPath == DefaultJobHostPath && !m.ReadOnly {
				return true
			}
		}
	}
	return false
}

// Scenario 1: a new node boots UNTESTED, passes preflight and goes HEALTHY.
func TestScenarioNewNodePassesPreflight(t *testing.T) {
	h := newHarness(t)
	m := h.boot("gpu-0")
	h.settle()

	h.wantState(m.ID, fsm.Untested)
	h.wantNode("gpu-0", fsm.Untested)
	job := h.preflightJob(m.ID)
	pod := job.Spec.Template.Spec
	c := pod.Containers[0]
	e := env(c)
	runID := job.Labels[preflight.LabelRunID]
	switch {
	case job.Name != preflight.JobName(runID), job.Labels[preflight.LabelMachineID] != m.ID:
		t.Errorf("job name/labels = %s %v", job.Name, job.Labels)
	case c.Name != preflight.ContainerName, c.Image != h.cfg.PreflightImage:
		t.Errorf("container = %s %s", c.Name, c.Image)
	case e[preflight.EnvMachineID] != m.ID, e[preflight.EnvRunID] != runID, e[preflight.EnvTrigger] != string(store.TriggerNew),
		e[config.EnvProfile] != testProfile, e[config.EnvNodeName] != "gpu-0":
		t.Errorf("env = %v", e)
	case *job.Spec.BackoffLimit != 0, pod.RestartPolicy != corev1.RestartPolicyNever:
		t.Errorf("job must not retry in place: backoffLimit %d, restartPolicy %s", *job.Spec.BackoffLimit, pod.RestartPolicy)
	case !toleratesHealthTaints(pod), !mountsFakeDir(pod):
		t.Errorf("pod must tolerate the health taints and mount %s: %+v", DefaultJobHostPath, pod)
	case e[config.EnvStore] != "memory":
		t.Errorf("store env not passed through: %v", e)
	case pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields[0].Values[0] != "gpu-0":
		t.Errorf("job is not pinned to the node: %+v", pod.Affinity)
	}

	// Still running: nothing changes, and no second Job appears.
	h.settle()
	if n := len(h.jobs(m.ID)); n != 1 {
		t.Fatalf("%d preflight jobs, want 1", n)
	}

	h.finishPreflight(m.ID, store.PreflightPass)
	h.settle()
	h.wantState(m.ID, fsm.Healthy)
	h.wantPath(m.ID, fsm.Untested, fsm.Healthy)
	h.wantNode("gpu-0", fsm.Healthy)
	if n := len(h.jobs(m.ID)); n != 0 {
		t.Errorf("%d jobs left after preflight, want 0", n)
	}
	trs, _ := h.store.ListTransitions(ctx, m.ID, 1)
	if trs[0].Actor != store.ActorController || trs[0].PolicyVersion == "" || !strings.Contains(trs[0].Reason, "passed") {
		t.Errorf("transition = %+v", trs[0])
	}
}

// Scenario 2: Xid 63 on one GPU: DEGRADED, drain on idle, gpu_reset,
// re-preflight, HEALTHY.
func TestScenarioXid63DegradedResetHealthy(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")

	// A training pod is running on the node.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "train-0", Namespace: "default"},
		Spec:       corev1.PodSpec{NodeName: "gpu-0"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if _, err := h.kube.CoreV1().Pods("default").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	ev := h.inject(m, "xid:63", events.Soft)
	h.settle()
	h.wantState(m.ID, fsm.Degraded) // the job finishes; no repair yet
	h.wantNode("gpu-0", fsm.Degraded)
	if len(h.actions(m.ID)) != 0 {
		t.Fatalf("repair started while the node is busy: %+v", h.actions(m.ID))
	}

	// The job ends: the node is idle, so the deferred repair runs.
	if err := h.kube.CoreV1().Pods("default").Delete(ctx, "train-0", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.wantState(m.ID, fsm.Repairing)
	h.wantNode("gpu-0", fsm.Repairing)
	a := h.action(m.ID, "gpu_reset")
	if a.Status != store.ActionRunning || a.Signature != "xid:63" || a.RuleName != "row-remap-pending" || a.Rung != 0 || a.PolicyVersion == "" {
		t.Fatalf("action = %+v", a)
	}

	// gpu_reset is a profile action: a Job on the node, per pkg/nodeaction.
	job := h.finishActionJob(m.ID, true)
	c := job.Spec.Template.Spec.Containers[0]
	e := env(c)
	switch {
	case job.Name != nodeaction.JobName(a.ActionID), job.Labels[nodeaction.LabelActionID] != a.ActionID:
		t.Errorf("job = %s %v", job.Name, job.Labels)
	case c.Name != nodeaction.ContainerName, c.Image != h.cfg.NodeMonitorImage, strings.Join(c.Command, " ") != "node-monitor action":
		t.Errorf("container = %+v", c)
	case !toleratesHealthTaints(job.Spec.Template.Spec), !mountsFakeDir(job.Spec.Template.Spec), e[config.EnvStore] != "memory":
		t.Errorf("action pod must tolerate the health taints, mount %s and get the store env: %+v", DefaultJobHostPath, job.Spec.Template.Spec)
	case *job.Spec.BackoffLimit != 0, job.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever:
		t.Errorf("action job must not retry in place")
	case e[config.EnvDryRun] != "false": // explicit: a missing value is a dry run on the node
		t.Fatalf("action job env = %v, want %s=false", e, config.EnvDryRun)
	case e[nodeaction.EnvAction] != "gpu_reset", e[nodeaction.EnvActionID] != a.ActionID, e[nodeaction.EnvMachineID] != m.ID,
		e[nodeaction.EnvDeviceID] != "gpu3", e[config.EnvNodeName] != "gpu-0", e[config.EnvProfile] != testProfile:
		t.Errorf("env = %v", e)
	}

	h.settle()
	h.wantState(m.ID, fsm.Untested) // always re-test
	h.wantNode("gpu-0", fsm.Untested)
	if a := h.action(m.ID, "gpu_reset"); a.Status != store.ActionSucceeded || a.FinishedAt.IsZero() {
		t.Fatalf("action = %+v", a)
	}

	h.finishPreflight(m.ID, store.PreflightPass)
	h.settle()
	h.wantState(m.ID, fsm.Healthy)
	h.wantNode("gpu-0", fsm.Healthy)
	h.wantPath(m.ID, fsm.Untested, fsm.Healthy, fsm.Degraded, fsm.Repairing, fsm.Untested, fsm.Healthy)

	// Every transition of the cycle names the rule and the trigger event.
	trs, _ := h.store.ListTransitions(ctx, m.ID, 0)
	for _, tr := range trs[1:4] { // -> UNTESTED, -> REPAIRING, -> DEGRADED
		if tr.RuleName != "row-remap-pending" || tr.TriggerEventID != ev.ID || tr.Actor != store.ActorController || tr.Reason == "" {
			t.Errorf("transition %s -> %s = %+v", tr.From, tr.To, tr)
		}
	}

	// Soak: clean for the rule's 168h after the preflight pass makes it a fix.
	h.clock.Advance(167 * time.Hour)
	h.settle()
	if a := h.action(m.ID, "gpu_reset"); !a.SoakPassedAt.IsZero() {
		t.Fatal("soak passed early")
	}
	h.clock.Advance(2 * time.Hour)
	h.settle()
	if a := h.action(m.ID, "gpu_reset"); a.SoakPassedAt.IsZero() {
		t.Fatal("soak did not pass after 168h clean")
	}
	h.wantState(m.ID, fsm.Healthy)
}

// A DEGRADED machine whose node never goes idle is repaired anyway once the
// rule's drain deadline passes, and its pods are evicted first.
func TestDegradedDrainDeadline(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "train-0", Namespace: "default"},
		Spec:       corev1.PodSpec{NodeName: "gpu-0"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if _, err := h.kube.CoreV1().Pods("default").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.inject(m, "xid:63", events.Soft)
	h.settle()
	h.clock.Advance(11 * time.Hour)
	h.settle()
	h.wantState(m.ID, fsm.Degraded)

	h.clock.Advance(2 * time.Hour) // past drainDeadline: 12h
	h.settle()
	h.wantState(m.ID, fsm.Repairing)
	evictions := 0
	for _, a := range h.kube.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "pods" && a.GetSubresource() == "eviction" {
			evictions++
		}
	}
	if evictions == 0 {
		t.Fatal("the busy node was not drained with evictions")
	}
	// The fake API does not act on an eviction, so the pod is still there
	// and the action must not have started.
	for _, j := range h.jobs(m.ID) {
		t.Fatalf("action job %s created before the node was empty", j.Name)
	}
}

// Scenario 3: Xid 79 twice in a week: QUARANTINED, reboot, recurrence inside
// the soak, csp_report, the host is replaced, the old machine is RETIRED and
// the new one starts UNTESTED.
func TestScenarioXid79RebootRecurrenceCSPReplace(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")

	ev1 := h.inject(m, "xid:79", events.Hard)
	h.settle()
	// Reboot is dry-run, so the machine is already back in UNTESTED.
	h.wantPath(m.ID, fsm.Untested, fsm.Healthy, fsm.Quarantined, fsm.Repairing, fsm.Untested)
	reboot := h.action(m.ID, policy.ActionReboot)
	if reboot.Status != store.ActionSucceeded || reboot.Signature != "xid:79" || reboot.RuleName != "xid-79-fallen-off-bus" {
		t.Fatalf("reboot = %+v", reboot)
	}
	if !strings.HasPrefix(reboot.EvidenceURI, "dryrun://evidence/") {
		t.Fatalf("evidence must be collected before a reboot; URI = %q", reboot.EvidenceURI)
	}
	recs := h.infra.Records()
	if len(recs) != 1 || recs[0].Op != "reboot" || recs[0].Target.NodeName != "gpu-0" {
		t.Fatalf("dry-run infra records = %+v", recs)
	}
	trs, _ := h.store.ListTransitions(ctx, m.ID, 0)
	if q := trs[2]; q.To != fsm.Quarantined || q.RuleName != "xid-79-fallen-off-bus" || q.TriggerEventID != ev1.ID {
		t.Fatalf("quarantine transition = %+v", q)
	}

	h.finishPreflight(m.ID, store.PreflightPass)
	h.settle()
	h.wantState(m.ID, fsm.Healthy)

	// Two days later, well inside the 720h soak, it falls off the bus again.
	h.clock.Advance(48 * time.Hour)
	h.inject(m, "xid:79", events.Hard)
	h.settle()
	h.wantState(m.ID, fsm.CSPRepair)
	h.wantNode("gpu-0", fsm.CSPRepair)
	if n := len(h.infra.Records()); n != 1 {
		t.Fatalf("rebooted again: %d infra records", n)
	}
	report := h.action(m.ID, policy.ActionCSPReport)
	if report.Status != store.ActionRunning || report.Rung != 1 || report.EvidenceURI == "" {
		t.Fatalf("csp_report = %+v", report)
	}
	cases, _ := h.store.ListCspCases(ctx, store.CaseFilter{MachineID: m.ID})
	if len(cases) != 1 {
		t.Fatalf("%d cases, want 1", len(cases))
	}
	cs := cases[0]
	if cs.CSPCaseRef != "operation-1" || cs.FaultReason != csp.BehaviorUnrecoverableGPU || cs.Status != store.CaseOpen || cs.CSP != "mock" || cs.EvidenceURI == "" {
		t.Fatalf("case = %+v", cs)
	}

	// More passes while the case is open never open a second one.
	h.settle()
	if h.csp.reports != 1 {
		t.Fatalf("reported %d times, want 1", h.csp.reports)
	}

	// The provider replaces the host: the operation is DONE, and node-monitor
	// on the same node registers a different hardware identity.
	h.csp.finish("")
	m2 := h.register("gpu-0", "serial-replacement")
	if m2.ID == m.ID {
		t.Fatal("replacement registered as the same machine")
	}
	if err := h.c.Resync(ctx); err != nil {
		t.Fatal(err)
	}
	h.wantState(m.ID, fsm.Retired)
	h.wantState(m2.ID, fsm.Untested)
	h.wantNode("gpu-0", fsm.Untested) // the Node mirrors the new machine
	old, _ := h.store.ListTransitions(ctx, m.ID, 1)
	if old[0].From != fsm.CSPRepair || !strings.Contains(old[0].Reason, m2.ID) {
		t.Fatalf("retire transition = %+v", old[0])
	}
	if cs, _ := h.store.GetCspCase(ctx, cs.CaseID); cs.Status != store.CaseResolved {
		t.Fatalf("case after replacement = %+v", cs)
	}
	if a := h.action(m.ID, policy.ActionCSPReport); a.Status != store.ActionSucceeded {
		t.Fatalf("csp_report after replacement = %+v", a)
	}
	// The reboot never held: it must not have passed soak.
	if a := h.action(m.ID, policy.ActionReboot); !a.SoakPassedAt.IsZero() {
		t.Fatal("a reboot that was followed by a recurrence passed soak")
	}

	// The new machine is tested like any other.
	h.pass(m2.ID)
	h.wantState(m2.ID, fsm.Healthy)
	h.wantState(m.ID, fsm.Retired)
}

// Scenario 4: Xid 79 on 3 of 4 nodes at once: the fleet brake trips and
// holds, instead of draining the cluster.
func TestScenarioFleetBrakeTripsAndHolds(t *testing.T) {
	h := newHarness(t)
	var ms []store.Machine
	for _, n := range []string{"gpu-0", "gpu-1", "gpu-2", "gpu-3"} {
		ms = append(ms, h.boot(n))
	}
	h.settle()
	for _, m := range ms {
		h.finishPreflight(m.ID, store.PreflightPass)
	}
	h.settle()
	if st := h.controllerState(); st.BrakeOn() {
		t.Fatalf("brake on before any fault: %+v", st)
	}

	for _, m := range ms[:3] {
		h.inject(m, "xid:79", events.Hard)
	}
	h.settle()

	// 5% of 4 machines rounds down to 0, so the limit is 1: exactly one
	// machine is repaired and the other two are held where they are.
	moved, heldCount := 0, 0
	for _, m := range ms[:3] {
		switch h.machine(m.ID).State {
		case fsm.Untested: // quarantined, rebooted (dry-run), back for preflight
			moved++
		case fsm.Healthy:
			heldCount++
			h.wantNode(m.NodeName, fsm.Healthy) // untouched
		default:
			t.Fatalf("machine %s is %s\n%s", m.ID, h.machine(m.ID).State, h.trail(m.ID))
		}
	}
	if moved != 1 || heldCount != 2 {
		t.Fatalf("moved %d, held %d; want 1 and 2", moved, heldCount)
	}
	h.wantState(ms[3].ID, fsm.Healthy)
	st := h.controllerState()
	if !st.BrakeOn() || !strings.Contains(st.BrakeReason, "limit 1") || !strings.Contains(st.BrakeReason, testProfile) {
		t.Fatalf("brake state = %+v", st)
	}
	trippedAt := st.BrakeTrippedAt
	if len(h.c.BrakeHeld()) != 2 {
		t.Fatalf("held = %v", h.c.BrakeHeld())
	}

	// It holds: half an hour later nothing more has moved.
	h.clock.Advance(30 * time.Minute)
	h.settle()
	if st := h.controllerState(); !st.BrakeOn() || !st.BrakeTrippedAt.Equal(trippedAt) {
		t.Fatalf("brake did not hold: %+v", st)
	}
	stillHealthy := 0
	for _, m := range ms[:3] {
		if h.machine(m.ID).State == fsm.Healthy {
			stillHealthy++
		}
	}
	if stillHealthy != 2 {
		t.Fatalf("%d held machines left, want 2", stillHealthy)
	}

	// Transitions the brake does not limit still happen while it is on: the
	// repaired machine passes preflight and returns to HEALTHY.
	for _, m := range ms[:3] {
		if h.machine(m.ID).State == fsm.Untested {
			h.finishPreflight(m.ID, store.PreflightPass)
		}
	}
	h.settle()

	// It releases by itself as the window empties: one more machine per hour.
	h.clock.Advance(31 * time.Minute)
	h.settle()
	if got := len(h.c.BrakeHeld()); got != 1 {
		t.Fatalf("after the window: %d held, want 1", got)
	}
	if st := h.controllerState(); !st.BrakeOn() {
		t.Fatal("brake released while a move is still held")
	}
	h.clock.Advance(61 * time.Minute)
	h.settle()
	if st := h.controllerState(); st.BrakeOn() || st.BrakeReason != "" {
		t.Fatalf("brake still on with nothing left to hold: %+v", st)
	}
}
