package controller

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/store"
)

// The decision engine. Everything in this file is a pure function of its
// arguments: no store, no cluster, no clock. The controller gathers the
// history, asks the engine what to do, and carries it out.

// unknownSignature stands in when the fault behind a state cannot be found
// (its event is gone and its rule was removed). RepairActions.signature is
// NOT NULL, so action rows need something.
const unknownSignature events.Signature = "controller:unknown"

// noRuleName is RepairActions.rule_name for an action taken on a fault no
// rule matches. The column is NOT NULL; StateTransitions.rule_name is
// nullable and stays empty.
const noRuleName = "severity-default"

// Signatures of the events the controller raises about preflight itself.
var (
	// sigPreflightRunError: preflight could not produce a result after the
	// allowed attempts.
	sigPreflightRunError = events.PreflightSignature("run_error")
	// sigPreflightFailed: a run finished FAIL but wrote no preflight:* event
	// to say which check failed.
	sigPreflightFailed = events.PreflightSignature("failed")
)

// Fault is the fault a machine is being handled for: the event that started
// it and the rule that applies.
type Fault struct {
	Signature events.Signature
	// Rule is the matching rule, or the zero Rule when HasRule is false.
	Rule    policy.Rule
	HasRule bool
	// EventID is the trigger event, recorded on every transition of the
	// repair cycle.
	EventID string
	// DeviceID is the device the trigger event hit, if any.
	DeviceID string
}

// RuleName is the rule's name, or empty when no rule matched.
func (f Fault) RuleName() string {
	if f.HasRule {
		return f.Rule.Name
	}
	return ""
}

func (f Fault) actionRuleName() string {
	if f.HasRule {
		return f.Rule.Name
	}
	return noRuleName
}

func (f Fault) actionSignature() events.Signature {
	if f.Signature == "" {
		return unknownSignature
	}
	return f.Signature
}

func faultOf(sel policy.Selection) Fault {
	return Fault{
		Signature: sel.Event.Signature,
		Rule:      sel.Rule,
		HasRule:   sel.HasRule,
		EventID:   sel.Event.ID,
		DeviceID:  sel.Event.DeviceID,
	}
}

// PlanKind says what the ladder calls for next.
type PlanKind int

const (
	// PlanRepair: run a local repair action (a rung with budget left).
	PlanRepair PlanKind = iota
	// PlanCSP: report the host to the CSP.
	PlanCSP
	// PlanNotify: nothing automatic is left; flag the machine for a human.
	PlanNotify
)

// Plan is the next ladder step for a fault.
type Plan struct {
	Kind PlanKind
	// Rung is the index of the rung in the rule's ladder. For a fault with
	// no rule it is 0.
	Rung   int
	Action policy.Action
	// Reason is the fault behavior to report, for PlanCSP.
	Reason csp.FaultBehavior
	// Why explains the choice in words, for the audit trail.
	Why string
}

// attemptsFor returns the earlier attempts that count against a fault's
// ladder: every action row for the same signature, whatever its outcome.
func attemptsFor(sig events.Signature, history []store.RepairAction) []policy.Attempt {
	var out []policy.Attempt
	for _, a := range history {
		if a.Signature != sig {
			continue
		}
		out = append(out, policy.Attempt{Action: a.Action, At: a.CreatedAt, SoakPassed: !a.SoakPassedAt.IsZero()})
	}
	return out
}

// planFor picks the next ladder step for a fault from the machine's repair
// history.
func planFor(f Fault, history []store.RepairAction, now time.Time) Plan {
	if !f.HasRule {
		return Plan{Kind: PlanNotify, Action: policy.ActionNotify,
			Why: fmt.Sprintf("no rule for %s, so there is no ladder to run: needs a human", f.actionSignature())}
	}
	attempts := attemptsFor(f.Signature, history)
	i, g, ok := f.Rule.NextRung(attempts, now)
	if !ok {
		return Plan{Kind: PlanNotify, Rung: len(f.Rule.Ladder), Action: policy.ActionNotify,
			Why: fmt.Sprintf("every rung of rule %s has spent its budget: needs a human", f.Rule.Name)}
	}
	p := Plan{Rung: i, Action: g.Action, Reason: g.Reason}
	var spent []string
	for _, prev := range f.Rule.Ladder[:i] {
		spent = append(spent, fmt.Sprintf("%s %d of %d in %s", prev.Action, f.Rule.Used(prev, attempts, now), prev.Max, prev.Window))
	}
	switch g.Action {
	case policy.ActionCSPReport:
		p.Kind = PlanCSP
		p.Why = "rule goes straight to the CSP"
		if len(spent) > 0 {
			p.Why = "budget spent (" + strings.Join(spent, ", ") + ")"
		}
	case policy.ActionNotify:
		p.Kind = PlanNotify
		p.Why = "ladder reached notify: needs a human"
		if len(spent) > 0 {
			p.Why = "budget spent (" + strings.Join(spent, ", ") + "): needs a human"
		}
	default:
		p.Kind = PlanRepair
		p.Why = fmt.Sprintf("rung %d %s", i, g.Action)
		if !g.Terminal() {
			p.Why += fmt.Sprintf(": %d of %d used in %s", f.Rule.Used(g, attempts, now), g.Max, g.Window)
		}
	}
	return p
}

// Op is what the controller should do for a machine.
type Op int

const (
	// OpNone: nothing to do now.
	OpNone Op = iota
	// OpTransition: move the machine to Decision.To, inserting
	// Decision.Action in the same commit when it is set.
	OpTransition
	// OpOpenCSP: open (or find) the CSP case, then move to CSP_REPAIR.
	OpOpenCSP
	// OpRecordNotify: record Decision.Action, a notify row, without changing
	// state.
	OpRecordNotify
	// OpRunAction: drive Decision.Action, the repair in flight.
	OpRunAction
	// OpTimeoutAction: mark Decision.Action timed out.
	OpTimeoutAction
)

// Decision is the engine's answer for one machine.
type Decision struct {
	Op     Op
	To     fsm.State
	Fault  Fault
	Plan   Plan
	Action *store.RepairAction
	// Reason is the human-readable reason stored on the transition.
	Reason string
}

// Input is everything a decision depends on.
type Input struct {
	Now     time.Time
	Machine store.Machine
	// Policy is the rule set for the machine's profile.
	Policy *policy.Policy
	// Events are the machine's events of the current cycle: those ingested
	// since it last entered UNTESTED. Deciding from this history, and not
	// from a one-shot feed, means a move the fleet brake held or a version
	// conflict lost is simply decided again on the next pass.
	Events []events.Event
	// Actions is the machine's whole repair history.
	Actions []store.RepairAction
	// Last is the most recent transition, or nil for a machine that has
	// never moved.
	Last *store.Transition
	// Idle says the machine's node runs no workload pods (DEGRADED only).
	Idle bool
	// ActionTimeout is how long the repair in flight may take (REPAIRING
	// only).
	ActionTimeout time.Duration
}

func (in Input) policy() *policy.Policy {
	if in.Policy == nil {
		return &policy.Policy{}
	}
	return in.Policy
}

// actionable returns the cycle's events that can still change the machine's
// state. Events written by a preflight run belong to the stay in UNTESTED
// that ran it and were judged there, so those ingested before the current
// state began are left out.
func (in Input) actionable() []events.Event {
	var out []events.Event
	for _, e := range in.Events {
		if e.Source == events.SourcePreflight && !ingested(e).After(in.Machine.StateSince) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// ingested is when the store received an event, falling back to the event's
// own time for a store that does not report it.
func ingested(e events.Event) time.Time {
	if e.IngestedAt.IsZero() {
		return e.Time
	}
	return e.IngestedAt
}

func describe(sel policy.Selection) string {
	s := fmt.Sprintf("%s (%s)", sel.Event.Signature, sel.Event.Severity)
	if sel.Event.DeviceID != "" {
		s += " on " + sel.Event.DeviceID
	}
	if sel.HasRule {
		return fmt.Sprintf("%s: rule %s says %s", s, sel.Rule.Name, sel.State)
	}
	return fmt.Sprintf("%s: no rule, severity default is %s", s, sel.State)
}

// notifyRow builds the notify action that flags a machine for a human. The
// row existing is the flag, so it is born SUCCEEDED.
func notifyRow(in Input, id string, f Fault, rung int) store.RepairAction {
	return store.RepairAction{
		MachineID:     in.Machine.ID,
		ActionID:      id,
		Signature:     f.actionSignature(),
		RuleName:      f.actionRuleName(),
		Rung:          int64(rung),
		Action:        policy.ActionNotify,
		Status:        store.ActionSucceeded,
		CreatedAt:     in.Now,
		FinishedAt:    in.Now,
		PolicyVersion: in.policy().Version,
	}
}

// enter builds the move into DEGRADED or QUARANTINED for a fault. If the
// ladder already has nothing automatic left, the notify row goes into the
// same commit, so a machine is never parked without its needs-human flag.
func enter(in Input, to fsm.State, f Fault, reason string) Decision {
	d := Decision{Op: OpTransition, To: to, Fault: f, Reason: reason}
	d.Plan = planFor(f, in.Actions, in.Now)
	if d.Plan.Kind == PlanNotify {
		row := notifyRow(in, stayActionID(in.Machine.ID, in.Machine.StateVersion+1), f, d.Plan.Rung)
		d.Action = &row
		d.Reason += "; " + d.Plan.Why
	}
	return d
}

// stayAction returns the action row inserted by the transition into the
// machine's current state, if there is one.
func stayAction(in Input) (store.RepairAction, bool) {
	id := stayActionID(in.Machine.ID, in.Machine.StateVersion)
	for _, a := range in.Actions {
		if a.ActionID == id {
			return a, true
		}
	}
	return store.RepairAction{}, false
}

// flagged reports whether the machine's current stay already carries a
// notify row. A flagged machine waits for a human: the ladder does not
// resume by itself when a budget window slides.
func flagged(in Input) bool {
	if a, ok := stayAction(in); ok && a.Action == policy.ActionNotify {
		return true
	}
	id := stayNotifyID(in.Machine.ID, in.Machine.StateVersion)
	for _, a := range in.Actions {
		if a.ActionID == id {
			return true
		}
	}
	return false
}

// currentFault works out which fault the machine's current state is about,
// from the transition that put it there. The current policy is applied to
// it, so a rule edit takes effect on machines already in the ladder.
func currentFault(in Input) Fault {
	var f Fault
	if in.Last == nil {
		return f
	}
	f.EventID = in.Last.TriggerEventID
	if f.EventID != "" {
		for _, e := range in.Events {
			if e.ID == f.EventID {
				f.Signature, f.DeviceID = e.Signature, e.DeviceID
				break
			}
		}
	}
	if f.Signature == "" && in.Last.RuleName != "" {
		for _, r := range in.policy().Rules {
			if r.Name == in.Last.RuleName {
				f.Signature = r.Match.Signature
			}
		}
	}
	if f.Signature != "" {
		f.Rule, f.HasRule = in.policy().RuleFor(f.Signature)
	}
	return f
}

// Decide returns what to do for a machine in HEALTHY, DEGRADED, QUARANTINED
// or REPAIRING. UNTESTED and CSP_REPAIR depend on things outside the event
// history (a preflight run, a CSP operation) and have their own functions.
func Decide(in Input) Decision {
	switch in.Machine.State {
	case fsm.Healthy:
		sel, ok := in.policy().Select(in.actionable())
		if !ok {
			return Decision{}
		}
		return enter(in, sel.State, faultOf(sel), describe(sel))

	case fsm.Degraded:
		// A fault that calls for quarantine overrides the deferred repair.
		if sel, ok := in.policy().Select(in.actionable()); ok && sel.State == fsm.Quarantined {
			return enter(in, fsm.Quarantined, faultOf(sel), "escalation: "+describe(sel))
		}
		if flagged(in) {
			return Decision{}
		}
		f := currentFault(in)
		plan := planFor(f, in.Actions, in.Now)
		if plan.Kind == PlanNotify {
			row := notifyRow(in, stayNotifyID(in.Machine.ID, in.Machine.StateVersion), f, plan.Rung)
			return Decision{Op: OpRecordNotify, Fault: f, Plan: plan, Action: &row, Reason: plan.Why}
		}
		why := "node is idle"
		if !in.Idle {
			deadline := f.Rule.DrainDeadline.D()
			if deadline == 0 || in.Now.Sub(in.Machine.StateSince) < deadline {
				return Decision{Fault: f, Plan: plan} // still draining
			}
			why = fmt.Sprintf("drain deadline of %s passed", deadline)
		}
		if plan.Kind == PlanCSP {
			// Only QUARANTINED leads to the CSP.
			d := enter(in, fsm.Quarantined, f, fmt.Sprintf("escalation: %s, %s for %s", why, plan.Why, f.Signature))
			return d
		}
		return repair(in, f, plan, why)

	case fsm.Quarantined:
		if flagged(in) {
			return Decision{}
		}
		f := currentFault(in)
		plan := planFor(f, in.Actions, in.Now)
		switch plan.Kind {
		case PlanNotify:
			row := notifyRow(in, stayNotifyID(in.Machine.ID, in.Machine.StateVersion), f, plan.Rung)
			return Decision{Op: OpRecordNotify, Fault: f, Plan: plan, Action: &row, Reason: plan.Why}
		case PlanCSP:
			return Decision{Op: OpOpenCSP, To: fsm.CSPRepair, Fault: f, Plan: plan,
				Reason: fmt.Sprintf("%s for %s", plan.Why, f.Signature)}
		}
		return repair(in, f, plan, "budget left")

	case fsm.Repairing:
		f := currentFault(in)
		a, ok := stayAction(in)
		if !ok {
			return enter(in, fsm.Quarantined, f, "repair failed: no action row for this repair")
		}
		if f.Signature == "" {
			f.Signature = a.Signature
			f.Rule, f.HasRule = in.policy().RuleFor(a.Signature)
		}
		switch a.Status {
		case store.ActionSucceeded:
			return Decision{Op: OpTransition, To: fsm.Untested, Fault: f, Action: nil,
				Reason: fmt.Sprintf("%s done; re-testing", a.Action)}
		case store.ActionFailed, store.ActionTimedOut:
			reason := fmt.Sprintf("%s %s", a.Action, strings.ToLower(string(a.Status)))
			if a.Error != "" {
				reason += ": " + a.Error
			}
			// The failed attempt is in the history, so the plan made here is
			// already the next rung.
			return enter(in, fsm.Quarantined, f, reason)
		}
		if in.ActionTimeout > 0 && in.Now.Sub(a.CreatedAt) > in.ActionTimeout {
			return Decision{Op: OpTimeoutAction, Fault: f, Action: &a,
				Reason: fmt.Sprintf("no result after %s", in.ActionTimeout)}
		}
		return Decision{Op: OpRunAction, Fault: f, Action: &a}
	}
	return Decision{}
}

// repair builds the move into REPAIRING with the action row for the rung.
func repair(in Input, f Fault, plan Plan, why string) Decision {
	row := store.RepairAction{
		MachineID:     in.Machine.ID,
		ActionID:      stayActionID(in.Machine.ID, in.Machine.StateVersion+1),
		Signature:     f.actionSignature(),
		RuleName:      f.actionRuleName(),
		Rung:          int64(plan.Rung),
		Action:        plan.Action,
		Status:        store.ActionPending,
		CreatedAt:     in.Now,
		PolicyVersion: in.policy().Version,
	}
	return Decision{Op: OpTransition, To: fsm.Repairing, Fault: f, Plan: plan, Action: &row,
		Reason: fmt.Sprintf("%s: %s for %s", why, plan.Why, f.actionSignature())}
}

// --- UNTESTED ---

// PreflightAttempt is one preflight Job of the machine's current stay in
// UNTESTED.
type PreflightAttempt struct {
	RunID     string
	Attempt   int
	CreatedAt time.Time
	// Failed says the Job itself failed (the pod exited non-zero or was
	// lost), which is an ERROR whatever the run row says.
	Failed bool
}

// PreflightInput is what the UNTESTED decision depends on.
type PreflightInput struct {
	Input
	Attempts []PreflightAttempt
	Runs     []store.PreflightRun
	// MaxAttempts bounds the retries after ERROR or a lost Job.
	MaxAttempts int
	// Timeout is how long one run may go without a result.
	Timeout time.Duration
	// EventWait is how long to wait, after a FAIL, for the preflight:*
	// event that names the failed check.
	EventWait time.Duration
}

// PreflightOp is what to do for a machine in UNTESTED.
type PreflightOp int

const (
	// PreflightWait: a run is in flight.
	PreflightWait PreflightOp = iota
	// PreflightStart: create the Job for attempt Attempt with run ID RunID.
	PreflightStart
	// PreflightAppend: append Event, then decide again.
	PreflightAppend
	// PreflightMove: apply Decision (to HEALTHY or QUARANTINED).
	PreflightMove
)

// PreflightDecision is the engine's answer for a machine in UNTESTED.
type PreflightDecision struct {
	Op       PreflightOp
	Attempt  int
	RunID    string
	Event    events.Event
	Decision Decision
	// Why explains a retry or a wait.
	Why string
}

func preflightEvents(evs []events.Event) []events.Event {
	var out []events.Event
	for _, e := range evs {
		if e.Signature.Domain() == events.DomainPreflight {
			out = append(out, e)
		}
	}
	return out
}

func syntheticEvent(in Input, id string, sig events.Signature, msg string) events.Event {
	return events.Event{
		MachineID:  in.Machine.ID,
		Time:       in.Now,
		ID:         id,
		Source:     events.SourceController,
		Signature:  sig,
		Severity:   events.Hard,
		DeviceID:   events.NodeLevelDevice,
		BurstCount: 1,
		Message:    msg,
		NodeName:   in.Machine.NodeName,
	}
}

func hasEvent(evs []events.Event, id string) bool {
	for _, e := range evs {
		if e.ID == id {
			return true
		}
	}
	return false
}

// DecidePreflight returns what to do for a machine in UNTESTED. Preflight
// always runs: there is no path to HEALTHY that does not go through a PASS.
func DecidePreflight(in PreflightInput) PreflightDecision {
	m := in.Machine
	start := func(n int, why string) PreflightDecision {
		return PreflightDecision{Op: PreflightStart, Attempt: n, RunID: preflightRunID(m.ID, m.StateVersion, n), Why: why}
	}
	if len(in.Attempts) == 0 {
		return start(1, "entered UNTESTED")
	}
	cur := in.Attempts[0]
	for _, a := range in.Attempts[1:] {
		if a.Attempt > cur.Attempt {
			cur = a
		}
	}
	var run store.PreflightRun
	for _, r := range in.Runs {
		if r.RunID == cur.RunID {
			run = r
		}
	}

	quarantine := func(reason string) PreflightDecision {
		sel, ok := in.policy().Select(preflightEvents(in.Events))
		if !ok {
			return PreflightDecision{Op: PreflightWait, Why: "preflight failed but no preflight event calls for a state change"}
		}
		return PreflightDecision{Op: PreflightMove,
			Decision: enter(in.Input, fsm.Quarantined, faultOf(sel), reason+": "+describe(sel))}
	}
	retry := func(why string) PreflightDecision {
		if len(in.Attempts) < in.MaxAttempts {
			return start(cur.Attempt+1, why)
		}
		// Out of attempts. Raise it as an event so it goes through the
		// policy like any other fault: by default that is QUARANTINED with a
		// notify, and a rule for the signature can do better.
		id := deterministicID("preflight-run-error", m.ID, m.StateVersion)
		if !hasEvent(in.Events, id) {
			return PreflightDecision{Op: PreflightAppend, Why: why,
				Event: syntheticEvent(in.Input, id, sigPreflightRunError,
					fmt.Sprintf("preflight gave no result in %d attempts; last: %s", len(in.Attempts), why))}
		}
		return quarantine(fmt.Sprintf("preflight gave no result in %d attempts", len(in.Attempts)))
	}

	switch {
	case run.Result == store.PreflightPass:
		return PreflightDecision{Op: PreflightMove, Decision: Decision{Op: OpTransition, To: fsm.Healthy,
			Reason: fmt.Sprintf("preflight run %s passed", run.RunID)}}
	case run.Result == store.PreflightFail:
		if len(preflightEvents(in.Events)) == 0 {
			if in.Now.Sub(run.FinishedAt) < in.EventWait {
				return PreflightDecision{Op: PreflightWait, Why: "waiting for the event that names the failed check"}
			}
			return PreflightDecision{Op: PreflightAppend, Why: "run failed without an event",
				Event: syntheticEvent(in.Input, deterministicID("preflight-failed", m.ID, run.RunID), sigPreflightFailed,
					fmt.Sprintf("preflight run %s failed but wrote no event naming the check", run.RunID))}
		}
		return quarantine(fmt.Sprintf("preflight run %s failed", run.RunID))
	case run.Result == store.PreflightError:
		return retry(fmt.Sprintf("run %s ended in ERROR", cur.RunID))
	case cur.Failed:
		return retry(fmt.Sprintf("the Job for run %s failed", cur.RunID))
	case in.Timeout > 0 && in.Now.Sub(cur.CreatedAt) > in.Timeout:
		return retry(fmt.Sprintf("run %s had no result after %s", cur.RunID, in.Timeout))
	}
	return PreflightDecision{Op: PreflightWait, Why: fmt.Sprintf("run %s is in flight", cur.RunID)}
}

// --- soak ---

// SoakPassed reports whether a repair now counts as a fix: the action
// succeeded, the machine passed a preflight run that finished after it, no
// event with the action's signature has been seen since the repair, and the
// soak period has gone by since that preflight pass.
//
// evs must hold the machine's events with the action's signature.
func SoakPassed(a store.RepairAction, soak time.Duration, runs []store.PreflightRun, evs []events.Event, now time.Time) bool {
	if a.Status != store.ActionSucceeded || a.FinishedAt.IsZero() || !a.SoakPassedAt.IsZero() {
		return false
	}
	var passed time.Time
	for _, r := range runs {
		if r.Result != store.PreflightPass || r.FinishedAt.Before(a.FinishedAt) {
			continue
		}
		if passed.IsZero() || r.FinishedAt.Before(passed) {
			passed = r.FinishedAt
		}
	}
	if passed.IsZero() {
		return false
	}
	for _, e := range evs {
		if e.Signature == a.Signature && e.Time.After(a.FinishedAt) {
			return false // came back: this repair is not a fix
		}
	}
	return !now.Before(passed.Add(soak))
}

// soakFor returns the soak period that applies to an action row: its rule's
// if the rule still exists, else the rule now matching its signature, else
// the default.
func soakFor(p *policy.Policy, a store.RepairAction) time.Duration {
	if p != nil {
		for _, r := range p.Rules {
			if r.Name == a.RuleName {
				return r.SoakPeriod()
			}
		}
		if r, ok := p.RuleFor(a.Signature); ok {
			return r.SoakPeriod()
		}
	}
	return policy.DefaultSoak
}

// --- fleet brake ---

// BrakeView is the fleet brake's picture of one accelerator profile.
type BrakeView struct {
	Profile string
	// PoolSize is the number of machines of the profile that are not
	// RETIRED.
	PoolSize int
	// Entered holds the machines that entered QUARANTINED or REPAIRING
	// inside the window, each once.
	Entered map[string]bool
	Allowed int
	Window  time.Duration
}

// Braked reports whether a state is one the fleet brake limits moves into.
func Braked(s fsm.State) bool { return s == fsm.Quarantined || s == fsm.Repairing }

// Allows reports whether a machine may move into QUARANTINED or REPAIRING.
// A machine already counted in the window is not counted twice, so a
// quarantined machine can go on to its repair.
func (v BrakeView) Allows(machineID string) bool {
	if v.Entered[machineID] {
		return true
	}
	return len(v.Entered)+1 <= v.Allowed
}

// Reason describes a hold for the dashboard.
func (v BrakeView) Reason(m store.Machine, to fsm.State) string {
	return fmt.Sprintf("profile %s: %d of %d machines entered QUARANTINED or REPAIRING in the last %s (limit %d); holding %s -> %s for machine %s (node %q)",
		v.Profile, len(v.Entered), v.PoolSize, v.Window, v.Allowed, m.State, to, m.ID, m.NodeName)
}

// enteredInWindow reports whether a machine's transitions (any order) show
// it entering QUARANTINED or REPAIRING at or after since.
func enteredInWindow(trs []store.Transition, since time.Time) bool {
	for _, t := range trs {
		if Braked(t.To) && !t.Time.Before(since) {
			return true
		}
	}
	return false
}

// --- CSP ---

// applyOperation folds a polled CSP operation into a case row. DONE without
// an error means the provider acted; DONE with an error means it rejected
// the case (no fault found).
func applyOperation(c store.CspCase, op csp.Operation, now time.Time) store.CspCase {
	prev := c.Status
	switch {
	case op.Failed():
		c.Status = store.CaseRejected
		var msgs []string
		for _, e := range op.Error.Errors {
			msgs = append(msgs, strings.TrimSpace(e.Code+" "+e.Message))
		}
		sort.Strings(msgs)
		c.Resolution = "rejected by the provider: " + strings.Join(msgs, "; ")
	case op.Done():
		c.Status = store.CaseResolved
		c.Resolution = "the provider finished the repair operation"
	case op.Status == csp.OperationRunning:
		c.Status = store.CaseInRepair
	default:
		if c.Status == "" {
			c.Status = store.CaseOpen
		}
	}
	if c.Status != prev {
		c.UpdatedAt = now
		if c.Status.Terminal() {
			c.ResolvedAt = now
		}
	}
	return c
}
