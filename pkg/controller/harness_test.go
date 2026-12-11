package controller

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/nodeaction"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

const (
	testProfile   = "fake-h100-8"
	testNamespace = "node-health"
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
)

// fakeCSP is an in-memory csp.Client. Like csp-mock, a repeat report for an
// instance with an open operation returns that operation.
type fakeCSP struct {
	mu      sync.Mutex
	ops     map[string]*csp.Operation
	byInst  map[string]string
	reports int
	polls   int
	// failNext makes that many calls fail before one succeeds.
	failNext int
}

func newFakeCSP() *fakeCSP {
	return &fakeCSP{ops: map[string]*csp.Operation{}, byInst: map[string]string{}}
}

func (f *fakeCSP) Name() string { return "mock" }

func (f *fakeCSP) ReportHostAsFaulty(_ context.Context, ref csp.InstanceRef, req csp.ReportRequest) (csp.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ref.Validate(); err != nil {
		return csp.Operation{}, err
	}
	if err := req.Validate(); err != nil {
		return csp.Operation{}, err
	}
	if f.failNext > 0 {
		f.failNext--
		return csp.Operation{}, errors.New("503 service unavailable")
	}
	f.reports++
	if name, ok := f.byInst[ref.Instance]; ok && !f.ops[name].Done() {
		return *f.ops[name], nil
	}
	name := fmt.Sprintf("operation-%d", len(f.ops)+1)
	f.ops[name] = &csp.Operation{Name: name, Zone: ref.Zone, Status: csp.OperationPending}
	f.byInst[ref.Instance] = name
	return *f.ops[name], nil
}

func (f *fakeCSP) GetOperation(_ context.Context, ref csp.OperationRef) (csp.Operation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext > 0 {
		f.failNext--
		return csp.Operation{}, errors.New("503 service unavailable")
	}
	f.polls++
	op, ok := f.ops[ref.Operation]
	if !ok {
		return csp.Operation{}, csp.ErrNotFound
	}
	return *op, nil
}

// finish ends every open operation, with an error code if one is given.
func (f *fakeCSP) finish(errCode string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, op := range f.ops {
		if op.Done() {
			continue
		}
		op.Status = csp.OperationDone
		if errCode != "" {
			op.Error = &csp.OperationError{Errors: []csp.OperationErrorItem{{Code: errCode, Message: "no fault found on the host"}}}
		}
	}
}

// harness wires a controller to memstore, the fake clientset, a fake CSP and
// a fake clock. The test plays node-monitor and node-preflight by writing to
// the store.
type harness struct {
	t     *testing.T
	clock *FakeClock
	store store.Store
	mem   *memstore.Store
	kube  *fake.Clientset
	csp   *fakeCSP
	infra *DryRunInfra
	evid  *DryRunEvidence
	cfg   Config
	c     *Controller
	uids  int
	evs   int
}

func testConfig(t *testing.T) Config {
	t.Helper()
	seed, err := policy.Seed()
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		ControllerID:     "test",
		PodName:          "controller-0",
		Namespace:        testNamespace,
		Policies:         map[string]*policy.Policy{testProfile: seed.ForProfile(testProfile)},
		ProfileActions:   map[string][]policy.Action{testProfile: {"gpu_reset"}},
		PreflightImage:   "registry/node-preflight:dev",
		NodeMonitorImage: "registry/node-monitor:dev",
		JobEnv:           []corev1.EnvVar{{Name: "NODE_HEALTH_STORE", Value: "memory"}},
	}
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, clock: NewFakeClock(t0), kube: fake.NewClientset(), csp: newFakeCSP(), cfg: testConfig(t)}
	h.mem = memstore.NewWithClock(h.clock.Now)
	h.store = h.mem
	h.infra = NewDryRunInfra(nil)
	h.evid = NewDryRunEvidence(nil)
	h.newController()
	return h
}

// newController builds a fresh controller over the same store and cluster,
// as a restart would.
func (h *harness) newController() { h.t.Helper(); h.newControllerWith(h.infra) }

// newControllerWith builds the controller with a chosen Infra.
func (h *harness) newControllerWith(infra Infra) {
	h.t.Helper()
	c, err := New(h.cfg, Deps{
		Store: h.store, Kube: h.kube, CSP: h.csp, Clock: h.clock,
		Executor: NewKubeExecutor(h.kube, h.store, h.cfg), Infra: infra, Evidence: h.evid,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		h.t.Fatal(err)
	}
	h.c = c
}

// settle runs the controller until it has nothing more to do right now.
func (h *harness) settle() {
	h.t.Helper()
	for i := 0; i < 3; i++ {
		if err := h.c.Step(ctx); err != nil {
			h.t.Fatal(err)
		}
		if err := h.c.Resync(ctx); err != nil {
			h.t.Fatal(err)
		}
	}
}

// addNode creates a Ready Node with the pool's untested taint, as a freshly
// registered kubelet would.
func (h *harness) addNode(name string) *corev1.Node {
	h.t.Helper()
	h.uids++
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(fmt.Sprintf("uid-%s-%d", name, h.uids))},
		Spec: corev1.NodeSpec{Taints: []corev1.Taint{
			{Key: fsm.TaintUntested, Value: fsm.TaintValue, Effect: corev1.TaintEffectNoSchedule},
		}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(h.clock.Now())},
		}},
	}
	if _, err := h.kube.CoreV1().Nodes().Create(ctx, n, metav1.CreateOptions{}); err != nil {
		h.t.Fatal(err)
	}
	return n
}

// register plays node-monitor's startup: the hardware named by serial
// registers from the node.
func (h *harness) register(nodeName, serial string) store.Machine {
	h.t.Helper()
	n := h.node(nodeName)
	m, err := h.store.RegisterMachine(ctx, store.Registration{
		AcceleratorProfile: testProfile, HostSerial: serial, Zone: "zone-a",
		NodeName: n.Name, NodeUID: string(n.UID), SeenAt: h.clock.Now(),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return m
}

// boot adds a node and registers new hardware on it.
func (h *harness) boot(nodeName string) store.Machine {
	h.t.Helper()
	h.addNode(nodeName)
	return h.register(nodeName, "serial-"+nodeName)
}

func (h *harness) node(name string) *corev1.Node {
	h.t.Helper()
	n, err := h.kube.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *harness) machine(id string) store.Machine {
	h.t.Helper()
	m, err := h.store.GetMachine(ctx, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return m
}

func (h *harness) wantState(id string, want fsm.State) store.Machine {
	h.t.Helper()
	m := h.machine(id)
	if m.State != want {
		h.t.Fatalf("machine %s (node %q) is %s, want %s\ntransitions (newest first):\n%s", id, m.NodeName, m.State, want, h.trail(id))
	}
	return m
}

func (h *harness) trail(id string) string {
	trs, _ := h.store.ListTransitions(ctx, id, 0)
	s := ""
	for _, tr := range trs {
		s += fmt.Sprintf("  %s -> %s rule=%q event=%q: %s\n", tr.From, tr.To, tr.RuleName, tr.TriggerEventID, tr.Reason)
	}
	return s
}

// path returns the states the machine has been through, oldest first,
// starting from UNTESTED.
func (h *harness) path(id string) []fsm.State {
	h.t.Helper()
	trs, err := h.store.ListTransitions(ctx, id, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	out := []fsm.State{fsm.Untested}
	for i := len(trs) - 1; i >= 0; i-- {
		out = append(out, trs[i].To)
	}
	return out
}

func (h *harness) wantPath(id string, want ...fsm.State) {
	h.t.Helper()
	got := h.path(id)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		h.t.Fatalf("machine %s path:\n got  %v\n want %v\n%s", id, got, want, h.trail(id))
	}
}

// inject plays node-monitor writing an event.
func (h *harness) inject(m store.Machine, sig events.Signature, sev events.Severity) events.Event {
	h.t.Helper()
	h.evs++
	e := events.Event{
		MachineID: m.ID, Time: h.clock.Now(), ID: fmt.Sprintf("ev-%d", h.evs), Source: events.SourceNodeMonitor,
		Signature: sig, Severity: sev, DeviceID: "gpu3", BurstCount: 1, NodeName: m.NodeName,
	}
	if err := h.store.AppendEvents(ctx, []events.Event{e}); err != nil {
		h.t.Fatal(err)
	}
	return e
}

func (h *harness) jobs(machineID string) []batchv1.Job {
	h.t.Helper()
	list, err := h.kube.BatchV1().Jobs(testNamespace).List(ctx, metav1.ListOptions{LabelSelector: preflight.LabelMachineID + "=" + machineID})
	if err != nil {
		h.t.Fatal(err)
	}
	return list.Items
}

// preflightJob returns the newest preflight Job of a machine.
func (h *harness) preflightJob(machineID string) batchv1.Job {
	h.t.Helper()
	var best *batchv1.Job
	jobs := h.jobs(machineID)
	for i := range jobs {
		j := &jobs[i]
		if _, ok := j.Labels[preflight.LabelRunID]; !ok {
			continue
		}
		if best == nil || j.Labels[labelAttempt] > best.Labels[labelAttempt] {
			best = j
		}
	}
	if best == nil {
		h.t.Fatalf("machine %s has no preflight job", machineID)
	}
	return *best
}

// finishPreflight plays node-preflight: it reads the run ID from the Job the
// controller made and writes the run with the given result. For FAIL it
// first writes the events naming the failed checks, as node-preflight does.
func (h *harness) finishPreflight(machineID string, result store.PreflightOutcome, failures ...string) {
	h.t.Helper()
	job := h.preflightJob(machineID)
	run := store.PreflightRun{
		MachineID: machineID, RunID: job.Labels[preflight.LabelRunID], Trigger: store.TriggerNew,
		SuiteVersion: "fake-h100-v1", StartedAt: h.clock.Now(),
	}
	if err := h.store.StartPreflightRun(ctx, run); err != nil {
		h.t.Fatal(err)
	}
	for _, f := range failures {
		h.evs++
		e := events.Event{
			MachineID: machineID, Time: h.clock.Now(), ID: fmt.Sprintf("pf-%d", h.evs), Source: events.SourcePreflight,
			Signature: preflight.FailureSignature(f), Severity: events.Hard, BurstCount: 1,
		}
		if err := h.store.AppendEvents(ctx, []events.Event{e}); err != nil {
			h.t.Fatal(err)
		}
	}
	run.Result, run.FinishedAt = result, h.clock.Now()
	if err := h.store.FinishPreflightRun(ctx, run, nil); err != nil {
		h.t.Fatal(err)
	}
}

// pass runs the controller, passes the pending preflight, and runs it again.
func (h *harness) pass(machineID string) {
	h.t.Helper()
	h.settle()
	h.finishPreflight(machineID, store.PreflightPass)
	h.settle()
}

// healthy boots a node and takes its machine to HEALTHY.
func (h *harness) healthy(nodeName string) store.Machine {
	h.t.Helper()
	m := h.boot(nodeName)
	h.pass(m.ID)
	return h.wantState(m.ID, fsm.Healthy)
}

// finishActionJob plays the node finishing the action Job for a machine.
func (h *harness) finishActionJob(machineID string, ok bool) batchv1.Job {
	h.t.Helper()
	for _, j := range h.jobs(machineID) {
		if _, isAction := j.Labels[nodeaction.LabelActionID]; !isAction {
			continue
		}
		cond := batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}
		if !ok {
			cond = batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "nvidia-smi -r failed"}
		}
		j.Status.Conditions = append(j.Status.Conditions, cond)
		if _, err := h.kube.BatchV1().Jobs(testNamespace).UpdateStatus(ctx, &j, metav1.UpdateOptions{}); err != nil {
			h.t.Fatal(err)
		}
		return j
	}
	h.t.Fatalf("machine %s has no action job", machineID)
	return batchv1.Job{}
}

func (h *harness) actions(machineID string) []store.RepairAction {
	h.t.Helper()
	as, err := h.store.ListRepairActions(ctx, store.ActionFilter{MachineID: machineID})
	if err != nil {
		h.t.Fatal(err)
	}
	return as
}

// action returns the machine's newest row for an action name.
func (h *harness) action(machineID string, name policy.Action) store.RepairAction {
	h.t.Helper()
	for _, a := range h.actions(machineID) {
		if a.Action == name {
			return a
		}
	}
	h.t.Fatalf("machine %s has no %s action; has %+v", machineID, name, h.actions(machineID))
	return store.RepairAction{}
}

func (h *harness) hasAction(machineID string, name policy.Action) bool {
	for _, a := range h.actions(machineID) {
		if a.Action == name {
			return true
		}
	}
	return false
}

func (h *harness) controllerState() store.ControllerState {
	h.t.Helper()
	st, err := h.store.GetControllerState(ctx, h.cfg.ControllerID)
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

// wantNode checks the Node mirrors a state: label, exactly that state's
// health taint, and the cordon.
func (h *harness) wantNode(name string, s fsm.State) {
	h.t.Helper()
	n := h.node(name)
	e, _ := fsm.EffectOf(s)
	if got := n.Labels[fsm.StateLabel]; got != e.Label {
		h.t.Errorf("node %s label = %q, want %q", name, got, e.Label)
	}
	var health []string
	for _, tt := range n.Spec.Taints {
		for _, key := range fsm.HealthTaintKeys() {
			if tt.Key == key {
				health = append(health, tt.Key+":"+string(tt.Effect))
			}
		}
	}
	var want []string
	if e.Taint != nil {
		want = []string{e.Taint.Key + ":" + string(e.Taint.Effect)}
	}
	if fmt.Sprint(health) != fmt.Sprint(want) {
		h.t.Errorf("node %s health taints = %v, want %v", name, health, want)
	}
	if n.Spec.Unschedulable != e.Cordon {
		h.t.Errorf("node %s unschedulable = %v, want %v", name, n.Spec.Unschedulable, e.Cordon)
	}
}

// nodeWrites counts the writes made to Node objects so far.
func (h *harness) nodeWrites() int {
	n := 0
	for _, a := range h.kube.Actions() {
		if a.GetResource().Resource == "nodes" && (a.GetVerb() == "update" || a.GetVerb() == "patch" || a.GetVerb() == "delete") {
			n++
		}
	}
	return n
}
