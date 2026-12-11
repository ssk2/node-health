package controller

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/store"
)

// NodeTarget names the Node a write is meant for and the machine it is made
// on behalf of. Every Executor method that writes to a Node, or creates a
// Job pinned to one, must first check that the node is still attached to
// that machine (store.Attachment.Check) and skip the write, returning an
// error wrapping store.ErrNotAttached, if it is not.
type NodeTarget struct {
	MachineID string
	NodeName  string
	// NodeUID is the UID of the live Node the controller read in this
	// reconcile.
	NodeUID string
}

// Phase is the progress of something that runs for a while.
type Phase string

const (
	PhaseRunning   Phase = "Running"
	PhaseSucceeded Phase = "Succeeded"
	PhaseFailed    Phase = "Failed"
)

// Outcome is the state of an action.
type Outcome struct {
	Phase Phase
	// Message is the failure reason.
	Message string
}

// PreflightJob describes the Job for one preflight attempt.
type PreflightJob struct {
	Target NodeTarget
	RunID  string
	// Attempt counts from 1 within one stay in UNTESTED; StateVersion names
	// the stay.
	Attempt      int
	StateVersion int64
	Profile      string
	Trigger      store.PreflightTrigger
	CreatedAt    time.Time
}

// PreflightJobStatus is what the controller needs to know about a preflight
// Job it created.
type PreflightJobStatus struct {
	RunID        string
	Attempt      int
	StateVersion int64
	CreatedAt    time.Time
	Phase        Phase
}

// NodeAction is a profile action to run on the node (pkg/nodeaction).
type NodeAction struct {
	Target   NodeTarget
	ActionID string
	Action   policy.Action
	Profile  string
	DeviceID string
}

// Executor carries out the core actions. KubeExecutor does them against the
// cluster; DryRunExecutor records what it would do.
type Executor interface {
	// ApplyState makes the Node mirror a machine state: the state label,
	// exactly the state's health taint, and the cordon.
	ApplyState(ctx context.Context, t NodeTarget, e fsm.Effect) error
	// Drain evicts the node's workload pods, respecting PodDisruptionBudgets
	// unless force is set, and returns how many are still there.
	Drain(ctx context.Context, t NodeTarget, force bool) (remaining int, err error)
	// StartPreflight creates the preflight Job. Creating it twice is fine.
	StartPreflight(ctx context.Context, j PreflightJob) error
	// PreflightJobs lists the preflight Jobs that exist for a machine.
	PreflightJobs(ctx context.Context, machineID string) ([]PreflightJobStatus, error)
	// RunNodeAction starts the action's Job if it does not exist and reports
	// how far it has got. It is called until the outcome is not Running.
	RunNodeAction(ctx context.Context, a NodeAction) (Outcome, error)
	// DeleteJobs removes the preflight and action Jobs of a machine.
	DeleteJobs(ctx context.Context, machineID string) error
}

// InfraTarget is what a reboot or recreate acts on.
type InfraTarget struct {
	NodeTarget
	Zone       string
	InstanceID string
	// ActionID is the RepairActions row. Implementations key their work on
	// it so a repeated call continues and does not start again.
	ActionID string
}

// Infra reaches below Kubernetes to restart or replace a machine. How
// depends on the environment (k3d containers, GCE), so it sits behind this
// interface. The controller checks the node attachment before each call and
// calls until done is true.
type Infra interface {
	Reboot(ctx context.Context, t InfraTarget) (done bool, err error)
	Recreate(ctx context.Context, t InfraTarget) (done bool, err error)
}

// EvidenceRequest says what to snapshot.
type EvidenceRequest struct {
	MachineID string
	NodeName  string
	// Ref names the bundle: the action or case it is collected for.
	Ref string
}

// EvidenceCollector snapshots logs and diagnostics before anything
// destructive and returns where the bundle is.
type EvidenceCollector interface {
	Collect(ctx context.Context, r EvidenceRequest) (uri string, err error)
}

// DryRunRecord is one thing a dry-run implementation would have done.
type DryRunRecord struct {
	Op     string
	Target NodeTarget
	Detail string
}

type recorder struct {
	log *slog.Logger
	mu  sync.Mutex
	rec []DryRunRecord
}

func (r *recorder) record(op string, t NodeTarget, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.rec) >= 1000 {
		r.rec = r.rec[1:]
	}
	r.rec = append(r.rec, DryRunRecord{Op: op, Target: t, Detail: detail})
	if r.log != nil {
		r.log.Info("dry-run: would run", "op", op, "machine", t.MachineID, "node", t.NodeName, "detail", detail)
	}
}

// Records returns what has been recorded so far.
func (r *recorder) Records() []DryRunRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]DryRunRecord(nil), r.rec...)
}

// DryRunExecutor records repairs and reports them done. It is what
// NODE_HEALTH_DRY_RUN selects, and what always runs on GKE.
//
// Mirroring state to the Node and running preflight are not repairs: they
// are how a bad node is kept out of the pool and how any node gets back in.
// With Base set those two pass through to it, and only drains and node
// actions are recorded. With Base nil nothing touches the cluster at all.
type DryRunExecutor struct {
	recorder
	Base Executor

	jobs map[string][]PreflightJobStatus
}

var _ Executor = (*DryRunExecutor)(nil)

// NewDryRunExecutor returns a dry-run executor. base may be nil.
func NewDryRunExecutor(base Executor, log *slog.Logger) *DryRunExecutor {
	return &DryRunExecutor{recorder: recorder{log: log}, Base: base, jobs: map[string][]PreflightJobStatus{}}
}

func (d *DryRunExecutor) ApplyState(ctx context.Context, t NodeTarget, e fsm.Effect) error {
	if d.Base != nil {
		return d.Base.ApplyState(ctx, t, e)
	}
	d.record("apply_state", t, e.Label)
	return nil
}

func (d *DryRunExecutor) Drain(_ context.Context, t NodeTarget, force bool) (int, error) {
	d.record("drain", t, fmt.Sprintf("force=%v", force))
	return 0, nil
}

func (d *DryRunExecutor) StartPreflight(ctx context.Context, j PreflightJob) error {
	if d.Base != nil {
		return d.Base.StartPreflight(ctx, j)
	}
	d.record("run_preflight", j.Target, j.RunID)
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, x := range d.jobs[j.Target.MachineID] {
		if x.RunID == j.RunID {
			return nil
		}
	}
	d.jobs[j.Target.MachineID] = append(d.jobs[j.Target.MachineID], PreflightJobStatus{
		RunID: j.RunID, Attempt: j.Attempt, StateVersion: j.StateVersion, CreatedAt: j.CreatedAt, Phase: PhaseRunning})
	return nil
}

func (d *DryRunExecutor) PreflightJobs(ctx context.Context, machineID string) ([]PreflightJobStatus, error) {
	if d.Base != nil {
		return d.Base.PreflightJobs(ctx, machineID)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]PreflightJobStatus(nil), d.jobs[machineID]...), nil
}

func (d *DryRunExecutor) RunNodeAction(_ context.Context, a NodeAction) (Outcome, error) {
	d.record(string(a.Action), a.Target, "action "+a.ActionID)
	return Outcome{Phase: PhaseSucceeded}, nil
}

func (d *DryRunExecutor) DeleteJobs(ctx context.Context, machineID string) error {
	if d.Base != nil {
		return d.Base.DeleteJobs(ctx, machineID)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.jobs, machineID)
	return nil
}

// DryRunInfra records reboots and recreates and reports them done. It is the
// only Infra until the k3d one lands in delivery step 4.
type DryRunInfra struct{ recorder }

var _ Infra = (*DryRunInfra)(nil)

// NewDryRunInfra returns a dry-run Infra.
func NewDryRunInfra(log *slog.Logger) *DryRunInfra { return &DryRunInfra{recorder{log: log}} }

func (d *DryRunInfra) Reboot(_ context.Context, t InfraTarget) (bool, error) {
	d.record("reboot", t.NodeTarget, "action "+t.ActionID)
	return true, nil
}

func (d *DryRunInfra) Recreate(_ context.Context, t InfraTarget) (bool, error) {
	d.record("recreate", t.NodeTarget, "action "+t.ActionID)
	return true, nil
}

// DryRunEvidence returns a placeholder URI and collects nothing.
type DryRunEvidence struct{ recorder }

var _ EvidenceCollector = (*DryRunEvidence)(nil)

// NewDryRunEvidence returns a dry-run EvidenceCollector.
func NewDryRunEvidence(log *slog.Logger) *DryRunEvidence { return &DryRunEvidence{recorder{log: log}} }

func (d *DryRunEvidence) Collect(_ context.Context, r EvidenceRequest) (string, error) {
	uri := fmt.Sprintf("dryrun://evidence/%s/%s", r.MachineID, r.Ref)
	d.record("collect_evidence", NodeTarget{MachineID: r.MachineID, NodeName: r.NodeName}, uri)
	return uri, nil
}
