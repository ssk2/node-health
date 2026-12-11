package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/store"
)

// nodeView is the live Node a machine is attached to, read in this
// reconcile.
type nodeView struct {
	att    store.Attachment
	node   *corev1.Node
	target NodeTarget
	ready  bool
	// notReadySince is when the Node stopped being Ready.
	notReadySince time.Time
}

func hasTaint(n *corev1.Node, key string) bool {
	for _, t := range n.Spec.Taints {
		if t.Key == key {
			return true
		}
	}
	return false
}

// observe finds the machine's Node. It returns nil when the machine has no
// node now. A Node that is gone, being deleted or marked by the cluster
// autoscaler is not a fault: the machine is detached and keeps its state,
// with no event and nothing counted. The one exception is a Node the
// controller itself removed for a recreate, which is left attached so the
// action can finish.
func (c *Controller) observe(ctx context.Context, m store.Machine, recreating bool) (*nodeView, error) {
	if m.NodeName == "" {
		return nil, nil
	}
	att, err := c.Store.GetAttachment(ctx, m.NodeName)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if att.MachineID != m.ID {
		return nil, nil // displaced: the node belongs to other hardware now
	}
	// The attachment is read first and the Node after it. A Node missing
	// now, or present under another UID, therefore means the attached Node
	// object really is gone, and is not one the controller has yet to see.
	node, err := c.Kube.CoreV1().Nodes().Get(ctx, att.NodeName, metav1.GetOptions{})
	gone := apierrors.IsNotFound(err)
	if err != nil && !gone {
		return nil, err
	}
	why := "node object is gone"
	if !gone {
		switch {
		case string(node.UID) != att.NodeUID:
			gone, why = true, "node object was replaced by a new one"
		case node.DeletionTimestamp != nil:
			gone, why = true, "node is being deleted"
		case hasTaint(node, AutoscalerDeletionTaint):
			gone, why = true, "cluster autoscaler is removing the node"
		}
	}
	if gone {
		if recreating {
			return nil, nil
		}
		err := c.Store.DetachNode(ctx, m.ID, att.NodeUID)
		switch {
		case errors.Is(err, store.ErrNotAttached):
			// It already came back under a new Node. Carry on.
		case err != nil:
			return nil, err
		default:
			c.Log.Info("node deleted; machine detached and keeps its state", "machine", m.ID, "node", att.NodeName, "state", m.State, "why", why)
			if err := c.Executor.DeleteJobs(ctx, m.ID); err != nil {
				c.Log.Warn("could not delete jobs of a detached machine", "machine", m.ID, "err", err)
			}
		}
		return nil, nil
	}
	nv := &nodeView{att: att, node: node, target: NodeTarget{MachineID: m.ID, NodeName: node.Name, NodeUID: string(node.UID)}}
	nv.notReadySince = node.CreationTimestamp.Time
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			nv.ready = cond.Status == corev1.ConditionTrue
			nv.notReadySince = cond.LastTransitionTime.Time
		}
	}
	return nv, nil
}

// reconcileOnce makes at most one step for a machine and reports whether it
// changed anything that calls for deciding again.
func (c *Controller) reconcileOnce(ctx context.Context, m store.Machine) (bool, error) {
	h, err := c.history(ctx, m)
	if err != nil {
		return false, err
	}
	in := c.input(m, h)
	recreating := false
	if a, ok := stayAction(in); ok && m.State == fsm.Repairing {
		recreating = a.Action == policy.ActionRecreate && !a.Status.Finished()
	}
	nv, err := c.observe(ctx, m, recreating)
	if err != nil {
		return false, err
	}
	// A machine with no node is absent, not broken: automation waits for it.
	// A machine at the CSP is expected to lose its node, and goes on.
	if nv == nil && m.State != fsm.CSPRepair && !recreating {
		return false, nil
	}

	if nv != nil {
		// Rejoin: a machine that was schedulable and is now on a freshly
		// registered Node (the pool's untested taint, on an attachment made
		// after the machine got its state) must pass preflight again.
		if (m.State == fsm.Healthy || m.State == fsm.Degraded) &&
			hasTaint(nv.node, fsm.TaintUntested) && nv.att.AttachedAt.After(m.StateSince) {
			return c.move(ctx, m, h, Decision{Op: OpTransition, To: fsm.Untested,
				Reason: fmt.Sprintf("hardware registered again on a new node %s (UID %s)", nv.node.Name, nv.node.UID)})
		}

		if effect, ok := fsm.EffectOf(m.State); ok {
			if err := c.Executor.ApplyState(ctx, nv.target, effect); err != nil {
				if errors.Is(err, store.ErrNotAttached) {
					c.Log.Info("skipped node write: attachment check failed", "machine", m.ID, "node", nv.target.NodeName, "err", err)
					return false, nil
				}
				// Stop here. Going on would let a repair start on a node that
				// may still be schedulable: the drain could find it idle while
				// the scheduler is free to place new pods on it.
				return false, fmt.Errorf("mirroring %s to node %s: %w", m.State, nv.target.NodeName, err)
			}
		}

		// Lost heartbeat: a Node that exists but has been NotReady past the
		// grace period is a fault, raised once per outage as an ordinary
		// event so it goes through the same policy as any other.
		if !nv.ready && (m.State == fsm.Healthy || m.State == fsm.Degraded) {
			due := nv.notReadySince.Add(c.cfg.NotReadyGrace)
			id := deterministicID("unreachable", m.ID, nv.node.UID, nv.notReadySince.UnixNano())
			if !c.Clock.Now().Before(due) && !hasEvent(h.events, id) {
				ev := syntheticEvent(in, id, events.SigHostNodeUnreachable,
					fmt.Sprintf("node %s has been NotReady since %s", nv.node.Name, nv.notReadySince.UTC().Format(time.RFC3339)))
				ev.Time = due
				if err := c.Store.AppendEvents(ctx, []events.Event{ev}); err != nil {
					return false, err
				}
				if h, err = c.history(ctx, m); err != nil {
					return false, err
				}
				in = c.input(m, h)
			}
		}
	}

	switch m.State {
	case fsm.Untested:
		return c.reconcileUntested(ctx, m, h, nv)
	case fsm.CSPRepair:
		return c.reconcileCSP(ctx, m, h, nv)
	}

	if m.State == fsm.Degraded && nv != nil {
		pods, err := workloadPods(ctx, c.Kube, nv.node.Name)
		if err != nil {
			return false, err
		}
		in.Idle = len(pods) == 0
	}
	if a, ok := stayAction(in); ok {
		in.ActionTimeout = c.cfg.actionTimeout(a.Action)
	}
	d := Decide(in)
	switch d.Op {
	case OpTransition:
		return c.move(ctx, m, h, d)
	case OpOpenCSP:
		return c.openCSP(ctx, m, h, d)
	case OpRecordNotify:
		return false, c.recordNotify(ctx, h, *d.Action, d.Reason)
	case OpRunAction:
		return c.runAction(ctx, m, d, nv)
	case OpTimeoutAction:
		a := *d.Action
		a.Status, a.FinishedAt, a.Error = store.ActionTimedOut, c.Clock.Now(), d.Reason
		c.Log.Warn("repair action timed out", "machine", m.ID, "action", a.Action, "action_id", a.ActionID)
		return true, c.Store.UpdateRepairAction(ctx, a)
	}
	return false, nil
}

// --- UNTESTED ---

func (c *Controller) reconcileUntested(ctx context.Context, m store.Machine, h history, nv *nodeView) (bool, error) {
	jobs, err := c.Executor.PreflightJobs(ctx, m.ID)
	if err != nil {
		return false, err
	}
	in := PreflightInput{
		Input:       c.input(m, h),
		MaxAttempts: c.cfg.MaxPreflightAttempts,
		Timeout:     c.cfg.PreflightTimeout,
		EventWait:   c.cfg.PreflightEventWait,
	}
	for _, j := range jobs {
		if j.StateVersion != m.StateVersion {
			continue // left over from an earlier stay
		}
		in.Attempts = append(in.Attempts, PreflightAttempt{RunID: j.RunID, Attempt: j.Attempt, CreatedAt: j.CreatedAt, Failed: j.Phase == PhaseFailed})
	}
	if in.Runs, err = c.Store.ListPreflightRuns(ctx, m.ID, 0); err != nil {
		return false, err
	}
	d := DecidePreflight(in)
	switch d.Op {
	case PreflightStart:
		trigger := store.TriggerPostRepair
		if h.last == nil {
			trigger = store.TriggerNew
		}
		err := c.Executor.StartPreflight(ctx, PreflightJob{
			Target: nv.target, RunID: d.RunID, Attempt: d.Attempt, StateVersion: m.StateVersion,
			Profile: m.AcceleratorProfile, Trigger: trigger, CreatedAt: c.Clock.Now(),
		})
		if errors.Is(err, store.ErrNotAttached) {
			c.Log.Info("skipped preflight job: attachment check failed", "machine", m.ID, "node", nv.target.NodeName, "err", err)
			return false, nil
		}
		if err != nil {
			return false, err
		}
		c.Log.Info("preflight started", "machine", m.ID, "node", nv.target.NodeName, "run", d.RunID, "attempt", d.Attempt, "why", d.Why)
		return false, nil
	case PreflightAppend:
		c.Log.Warn("raising a preflight event", "machine", m.ID, "signature", d.Event.Signature, "why", d.Why)
		return true, c.Store.AppendEvents(ctx, []events.Event{d.Event})
	case PreflightMove:
		return c.move(ctx, m, h, d.Decision)
	}
	return false, nil
}

// --- REPAIRING ---

// runAction drives the repair in flight one step. The RepairActions row is
// the progress record (PENDING, RUNNING, then a final status), and every
// step can be repeated, so a restarted controller picks the action up where
// the row says it is.
func (c *Controller) runAction(ctx context.Context, m store.Machine, d Decision, nv *nodeView) (bool, error) {
	a := *d.Action
	var target NodeTarget
	if nv != nil {
		target = nv.target
	} else {
		target = NodeTarget{MachineID: m.ID}
	}
	if a.Status == store.ActionPending {
		if a.Action.NeedsEvidence() && a.EvidenceURI == "" {
			uri, err := c.Evidence.Collect(ctx, EvidenceRequest{MachineID: m.ID, NodeName: target.NodeName, Ref: a.ActionID})
			if err != nil {
				return false, fmt.Errorf("collect evidence before %s: %w", a.Action, err)
			}
			a.EvidenceURI = uri
		}
		a.Status = store.ActionRunning
		if err := c.Store.UpdateRepairAction(ctx, a); err != nil {
			return false, err
		}
		c.Log.Info("repair action started", "machine", m.ID, "node", target.NodeName, "action", a.Action, "action_id", a.ActionID, "evidence", a.EvidenceURI)
	}

	out, err := c.execute(ctx, m, &a, d.Fault, target)
	if errors.Is(err, store.ErrNotAttached) {
		c.Log.Info("skipped repair step: attachment check failed", "machine", m.ID, "node", target.NodeName, "action", a.Action, "err", err)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch out.Phase {
	case PhaseSucceeded:
		a.Status = store.ActionSucceeded
	case PhaseFailed:
		a.Status, a.Error = store.ActionFailed, out.Message
	default:
		return false, nil
	}
	a.FinishedAt = c.Clock.Now()
	c.Log.Info("repair action finished", "machine", m.ID, "action", a.Action, "action_id", a.ActionID, "status", a.Status, "error", a.Error)
	return true, c.Store.UpdateRepairAction(ctx, a)
}

func (c *Controller) execute(ctx context.Context, m store.Machine, a *store.RepairAction, f Fault, t NodeTarget) (Outcome, error) {
	// Whatever the repair is, the node is emptied first: evictions that
	// respect PodDisruptionBudgets, and after the drain timeout a plain
	// delete.
	drain := func() (bool, error) {
		force := c.Clock.Now().Sub(a.CreatedAt) > c.cfg.DrainTimeout
		left, err := c.Executor.Drain(ctx, t, force)
		return left == 0, err
	}
	infra := InfraTarget{NodeTarget: t, Zone: m.Zone, InstanceID: m.CSPInstanceID, ActionID: a.ActionID}
	viaInfra := func(run func(context.Context, InfraTarget) (bool, error)) (Outcome, error) {
		if empty, err := drain(); err != nil || !empty {
			return Outcome{Phase: PhaseRunning}, err
		}
		if _, err := CheckAttachment(ctx, c.Kube, c.Store, t); err != nil {
			return Outcome{}, err
		}
		done, err := run(ctx, infra)
		if err != nil {
			return Outcome{Phase: PhaseFailed, Message: err.Error()}, nil
		}
		if !done {
			return Outcome{Phase: PhaseRunning}, nil
		}
		return Outcome{Phase: PhaseSucceeded}, nil
	}

	switch {
	case c.cfg.isProfileAction(m.AcceleratorProfile, a.Action):
		if empty, err := drain(); err != nil || !empty {
			return Outcome{Phase: PhaseRunning}, err
		}
		device := f.DeviceID
		if device == events.NodeLevelDevice {
			device = ""
		}
		return c.Executor.RunNodeAction(ctx, NodeAction{
			Target: t, ActionID: a.ActionID, Action: a.Action, Profile: m.AcceleratorProfile, DeviceID: device,
		})
	case a.Action == policy.ActionReboot:
		return viaInfra(c.Infra.Reboot)
	case a.Action == policy.ActionRecreate:
		if t.NodeName == "" {
			// The Node is gone because this recreate deleted it: there is
			// nothing to drain and no attachment to check until the new
			// Node registers. Keep driving the action by the node's name.
			infra.NodeName = m.NodeName
			done, err := c.Infra.Recreate(ctx, infra)
			switch {
			case err != nil:
				return Outcome{Phase: PhaseFailed, Message: err.Error()}, nil
			case !done:
				return Outcome{Phase: PhaseRunning}, nil
			}
			return Outcome{Phase: PhaseSucceeded}, nil
		}
		return viaInfra(c.Infra.Recreate)
	case a.Action == policy.ActionDrain:
		empty, err := drain()
		if err != nil || !empty {
			return Outcome{Phase: PhaseRunning}, err
		}
		return Outcome{Phase: PhaseSucceeded}, nil
	case a.Action == policy.ActionCollectEvidence:
		uri, err := c.Evidence.Collect(ctx, EvidenceRequest{MachineID: m.ID, NodeName: t.NodeName, Ref: a.ActionID})
		if err != nil {
			return Outcome{Phase: PhaseFailed, Message: err.Error()}, nil
		}
		a.EvidenceURI = uri
		return Outcome{Phase: PhaseSucceeded}, nil
	case a.Action == policy.ActionCordon, a.Action == policy.ActionTaint, a.Action == policy.ActionRunPreflight:
		// REPAIRING already cordons and taints the node, and preflight
		// always follows a repair.
		return Outcome{Phase: PhaseSucceeded}, nil
	}
	return Outcome{Phase: PhaseFailed, Message: fmt.Sprintf("action %q cannot run as a ladder rung", a.Action)}, nil
}

// --- CSP ---

func (c *Controller) instanceRef(m store.Machine) csp.InstanceRef {
	ref := csp.InstanceRef{Project: c.cfg.CSPProject, Zone: m.Zone, Instance: m.CSPInstanceID}
	if ref.Zone == "" {
		ref.Zone = c.cfg.CSPZone
	}
	if ref.Instance == "" {
		ref.Instance = m.NodeName
	}
	if ref.Instance == "" {
		ref.Instance = m.ID
	}
	return ref
}

// cspDue reports whether a CSP call for the machine may be made now, and
// cspFailed pushes the next try out with exponential backoff.
func (c *Controller) cspDue(machineID string) bool {
	b := c.cspRetry[machineID]
	return b == nil || !c.Clock.Now().Before(b.next)
}

func (c *Controller) cspFailed(machineID, call string, err error) {
	b := c.cspRetry[machineID]
	if b == nil {
		b = &backoff{}
		c.cspRetry[machineID] = b
	}
	b.delay = min(max(2*b.delay, c.cfg.CSPBackoffMin), c.cfg.CSPBackoffMax)
	b.next = c.Clock.Now().Add(b.delay)
	c.Log.Warn("CSP call failed; will retry", "machine", machineID, "call", call, "retry_in", b.delay, "err", err)
}

var openCaseStatuses = []store.CaseStatus{store.CaseOpen, store.CaseAcknowledged, store.CaseInRepair}

// report makes sure the case has been reported to the CSP, and returns false
// if it has not been yet. The case row is written before the call and the
// operation name after it, so however the call ends there is one row per
// machine, and a retry after a timeout reuses it.
func (c *Controller) report(ctx context.Context, m store.Machine, cs *store.CspCase, description string) (bool, error) {
	if cs.CSPCaseRef != "" {
		return true, nil
	}
	if !c.cspDue(m.ID) {
		return false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, c.cfg.CSPTimeout)
	defer cancel()
	op, err := c.CSP.ReportHostAsFaulty(cctx, c.instanceRef(m), csp.ReportRequest{
		DisruptionSchedule: csp.DisruptImmediate,
		FaultReasons:       []csp.FaultReason{{Behavior: cs.FaultReason, Description: description}},
	})
	if err != nil {
		c.cspFailed(m.ID, "reportHostAsFaulty", err)
		return false, nil
	}
	delete(c.cspRetry, m.ID)
	cs.CSPCaseRef = op.Name
	*cs = applyOperation(*cs, op, c.Clock.Now())
	cs.UpdatedAt = c.Clock.Now()
	c.Log.Info("host reported to the CSP", "machine", m.ID, "case", cs.CaseID, "operation", op.Name, "reason", cs.FaultReason)
	return true, c.Store.UpsertCspCase(ctx, *cs)
}

// openCSP opens the CSP case for a quarantined machine whose budget is
// spent, then moves it to CSP_REPAIR. There is one open case per machine: if
// one exists it is used, never a second opened.
func (c *Controller) openCSP(ctx context.Context, m store.Machine, h history, d Decision) (bool, error) {
	open, err := c.Store.ListCspCases(ctx, store.CaseFilter{MachineID: m.ID, Statuses: openCaseStatuses})
	if err != nil {
		return false, err
	}
	var cs store.CspCase
	if len(open) > 0 {
		cs = open[0]
	} else {
		now := c.Clock.Now()
		cs = store.CspCase{
			CaseID: cspCaseID(m.ID, m.StateVersion), MachineID: m.ID, CSP: c.CSP.Name(),
			FaultReason: d.Plan.Reason, Status: store.CaseOpen, OpenedAt: now, UpdatedAt: now,
		}
		// Evidence first, so the case carries logs from the failure.
		if cs.EvidenceURI, err = c.Evidence.Collect(ctx, EvidenceRequest{MachineID: m.ID, NodeName: m.NodeName, Ref: cs.CaseID}); err != nil {
			return false, fmt.Errorf("collect evidence before csp_report: %w", err)
		}
		if err := c.Store.UpsertCspCase(ctx, cs); err != nil {
			return false, err
		}
	}
	desc := fmt.Sprintf("%s on machine %s: %s", d.Fault.actionSignature(), m.ID, d.Plan.Why)
	if ok, err := c.report(ctx, m, &cs, desc); err != nil || !ok {
		return false, err
	}
	now := c.Clock.Now()
	d.To = fsm.CSPRepair
	d.Reason = fmt.Sprintf("%s; reported to %s as %s (operation %s)", d.Reason, cs.CSP, cs.FaultReason, cs.CSPCaseRef)
	d.Action = &store.RepairAction{
		MachineID: m.ID, ActionID: stayActionID(m.ID, m.StateVersion+1),
		Signature: d.Fault.actionSignature(), RuleName: d.Fault.actionRuleName(), Rung: int64(d.Plan.Rung),
		Action: policy.ActionCSPReport, Status: store.ActionRunning, CreatedAt: now,
		EvidenceURI: cs.EvidenceURI, PolicyVersion: policyVersion(h.pol),
	}
	return c.move(ctx, m, h, d)
}

// reconcileCSP follows the machine's case: poll the operation, keep the case
// row current, and act on how it ends.
func (c *Controller) reconcileCSP(ctx context.Context, m store.Machine, h history, nv *nodeView) (bool, error) {
	cases, err := c.Store.ListCspCases(ctx, store.CaseFilter{MachineID: m.ID})
	if err != nil {
		return false, err
	}
	if len(cases) == 0 {
		c.Log.Warn("machine is in CSP_REPAIR with no case", "machine", m.ID)
		return false, nil
	}
	cs := cases[0] // newest
	in := c.input(m, h)
	act, hasAct := stayAction(in)
	finish := func(status store.ActionStatus, errText string) error {
		if !hasAct || act.Status.Finished() {
			return nil
		}
		act.Status, act.FinishedAt, act.Error = status, c.Clock.Now(), errText
		return c.Store.UpdateRepairAction(ctx, act)
	}

	if !cs.Status.Terminal() {
		if ok, err := c.report(ctx, m, &cs, fmt.Sprintf("machine %s", m.ID)); err != nil || !ok {
			return false, err
		}
		if !c.cspDue(m.ID) {
			return false, nil
		}
		ref := c.instanceRef(m)
		cctx, cancel := context.WithTimeout(ctx, c.cfg.CSPTimeout)
		op, err := c.CSP.GetOperation(cctx, csp.OperationRef{Project: ref.Project, Zone: ref.Zone, Operation: cs.CSPCaseRef})
		cancel()
		if err != nil {
			c.cspFailed(m.ID, "getOperation", err)
			return false, nil
		}
		delete(c.cspRetry, m.ID)
		updated := applyOperation(cs, op, c.Clock.Now())
		if updated.Status == cs.Status {
			return false, nil
		}
		cs = updated
		if err := c.Store.UpsertCspCase(ctx, cs); err != nil {
			return false, err
		}
		c.Log.Info("CSP case changed", "machine", m.ID, "case", cs.CaseID, "status", cs.Status, "resolution", cs.Resolution)
	}

	switch cs.Status {
	case store.CaseRejected:
		// No fault found. The machine stays here with a flag for a human:
		// putting it back by itself is how a bad host bounces forever.
		if err := finish(store.ActionFailed, cs.Resolution+": needs a human"); err != nil {
			return false, err
		}
		f := currentFault(in)
		if hasAct {
			f.Signature = act.Signature
		}
		row := notifyRow(in, stayNotifyID(m.ID, m.StateVersion), f, int(act.Rung))
		if hasAct {
			row.RuleName = act.RuleName
		}
		return false, c.recordNotify(ctx, h, row, cs.Resolution)
	case store.CaseResolved:
		if err := finish(store.ActionSucceeded, ""); err != nil {
			return false, err
		}
		// The provider acted. If the same hardware is attached to a Ready
		// node it has been returned: test it. If different hardware came
		// back instead, the machine is displaced and gets retired.
		if nv == nil || !nv.ready {
			return false, nil
		}
		return c.move(ctx, m, h, Decision{Op: OpTransition, To: fsm.Untested, Fault: currentFault(in),
			Reason: fmt.Sprintf("CSP case %s resolved and the machine is attached to Ready node %s", cs.CaseID, nv.node.Name)})
	}
	return false, nil
}

// --- RETIRED ---

// retireDisplaced closes out every machine whose node is now attached to
// different hardware. This is the only way to RETIRED. It never touches a
// Node object: that Node belongs to the replacement.
func (c *Controller) retireDisplaced(ctx context.Context) error {
	displaced, err := c.Store.ListDisplacedMachines(ctx)
	if err != nil {
		return err
	}
	for _, m := range displaced {
		reason := fmt.Sprintf("node %s registered with a different hardware identity", m.NodeName)
		if att, err := c.Store.GetAttachment(ctx, m.NodeName); err == nil {
			reason = fmt.Sprintf("node %s is now attached to machine %s: the hardware changed", m.NodeName, att.MachineID)
		}
		_, err := c.Store.Transition(ctx, store.TransitionRequest{
			MachineID: m.ID, ExpectedVersion: m.StateVersion, To: fsm.Retired,
			PolicyVersion: policyVersion(c.cfg.Policies[m.AcceleratorProfile]),
			Actor:         store.ActorController, Reason: reason,
		})
		if err != nil {
			// A version conflict means something else moved it; the next
			// resync lists it again.
			c.Log.Warn("could not retire displaced machine", "machine", m.ID, "err", err)
			continue
		}
		c.Log.Info("transition", "machine", m.ID, "node", m.NodeName, "from", m.State, "to", fsm.Retired, "reason", reason)
		delete(c.held, m.ID)
		c.closeOut(ctx, m)
	}
	return nil
}

// closeOut ends what was in flight for a retired machine: its actions, its
// open CSP case and its Jobs. The Node is left alone.
func (c *Controller) closeOut(ctx context.Context, m store.Machine) {
	now := c.Clock.Now()
	actions, err := c.Store.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID, Statuses: []store.ActionStatus{store.ActionPending, store.ActionRunning}})
	if err != nil {
		c.Log.Warn("close out: list actions", "machine", m.ID, "err", err)
	}
	for _, a := range actions {
		a.FinishedAt = now
		if a.Action == policy.ActionCSPReport {
			a.Status = store.ActionSucceeded // the provider replaced the host
		} else {
			a.Status, a.Error = store.ActionFailed, "machine retired: the hardware was replaced"
		}
		if err := c.Store.UpdateRepairAction(ctx, a); err != nil {
			c.Log.Warn("close out: update action", "machine", m.ID, "err", err)
		}
	}
	cases, err := c.Store.ListCspCases(ctx, store.CaseFilter{MachineID: m.ID, Statuses: openCaseStatuses})
	if err != nil {
		c.Log.Warn("close out: list cases", "machine", m.ID, "err", err)
	}
	for _, cs := range cases {
		cs.Status, cs.UpdatedAt, cs.ResolvedAt = store.CaseResolved, now, now
		cs.Resolution = "host replaced: the node came back as different hardware"
		if err := c.Store.UpsertCspCase(ctx, cs); err != nil {
			c.Log.Warn("close out: update case", "machine", m.ID, "err", err)
		}
	}
	if err := c.Executor.DeleteJobs(ctx, m.ID); err != nil {
		c.Log.Warn("close out: delete jobs", "machine", m.ID, "err", err)
	}
}

// --- soak ---

// markSoak sets SoakPassedAt on the machine's repairs that have now held for
// their rule's soak period.
func (c *Controller) markSoak(ctx context.Context, m store.Machine) error {
	actions, err := c.Store.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID, Statuses: []store.ActionStatus{store.ActionSucceeded}})
	if err != nil {
		return err
	}
	var runs []store.PreflightRun
	for _, a := range actions {
		if !a.SoakPassedAt.IsZero() || a.Action == policy.ActionNotify {
			continue
		}
		if runs == nil {
			if runs, err = c.Store.ListPreflightRuns(ctx, m.ID, 0); err != nil {
				return err
			}
		}
		evs, err := c.Store.ListEvents(ctx, store.EventFilter{MachineID: m.ID, Signature: a.Signature, Since: a.FinishedAt})
		if err != nil {
			return err
		}
		now := c.Clock.Now()
		if !SoakPassed(a, soakFor(c.cfg.Policies[m.AcceleratorProfile], a), runs, evs, now) {
			continue
		}
		a.SoakPassedAt = now
		if err := c.Store.UpdateRepairAction(ctx, a); err != nil {
			return err
		}
		c.Log.Info("repair passed soak: it counts as a fix", "machine", m.ID, "action", a.Action, "action_id", a.ActionID, "signature", a.Signature)
	}
	return nil
}
