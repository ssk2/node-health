// Package controller is node-health-controller: it drives each machine
// through the state machine in pkg/fsm, runs the escalation ladder from
// pkg/policy, holds the fleet brake, executes repair actions and reports bad
// hosts to the CSP. It is the only component that changes machine state,
// taints, labels or cordons (docs/DESIGN.md).
//
// The shape: engine.go decides (pure functions of the stored history), this
// file and machine.go gather that history and carry the decisions out, and
// every side effect goes through an interface: store.Store, the Kubernetes
// client, Executor, Infra, EvidenceCollector, csp.Client and Clock.
//
// Reconciling is level-triggered. The event tail only says which machines to
// look at now; what to do is always worked out again from what is stored.
// That is what makes a restart, a version conflict and a move held by the
// fleet brake all safe: the next pass simply decides again.
package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/store"
)

// Deps are the controller's collaborators. All are required except Clock
// and Log.
type Deps struct {
	Store    store.Store
	Kube     kubernetes.Interface
	Executor Executor
	Infra    Infra
	Evidence EvidenceCollector
	CSP      csp.Client
	Clock    Clock
	Log      *slog.Logger
}

// Controller reconciles machines. Create it with New, then call Run, or
// Start followed by Step and Resync to drive it by hand.
type Controller struct {
	cfg Config
	Deps

	// mu serialises reconciling: one pass at a time.
	mu     sync.Mutex
	cursor store.EventCursor
	ready  atomic.Bool

	// Fleet brake: the moves it is holding now, by machine, and since when.
	held           map[string]string
	heldNow        bool
	brakeTrippedAt time.Time
	// brakeViews caches the brake's count per profile for one pass.
	brakeViews map[string]*BrakeView

	// cspRetry spaces out retries of failed CSP calls, by machine.
	cspRetry map[string]*backoff
	warned   map[string]bool
}

type backoff struct {
	delay time.Duration
	next  time.Time
}

// New returns a controller. It does nothing until Start or Run.
func New(cfg Config, d Deps) (*Controller, error) {
	switch {
	case d.Store == nil, d.Kube == nil, d.Executor == nil, d.Infra == nil, d.Evidence == nil, d.CSP == nil:
		return nil, errors.New("controller: store, kube client, executor, infra, evidence collector and CSP client are all required")
	}
	if d.Clock == nil {
		d.Clock = SystemClock{}
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	return &Controller{
		cfg:        cfg.withDefaults(),
		Deps:       d,
		held:       map[string]string{},
		brakeViews: map[string]*BrakeView{},
		cspRetry:   map[string]*backoff{},
		warned:     map[string]bool{},
	}, nil
}

// Ready reports whether Start has loaded the saved state.
func (c *Controller) Ready() bool { return c.ready.Load() }

// Cursor returns the position in the event stream handled so far.
func (c *Controller) Cursor() store.EventCursor {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cursor
}

// Start loads the saved cursor and brake, so a restarted controller carries
// on where the last one stopped.
func (c *Controller) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, err := c.Store.GetControllerState(ctx, c.cfg.ControllerID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		c.Log.Info("no saved controller state; starting from the beginning of the event stream")
	case err != nil:
		return err
	default:
		c.cursor = st.Cursor
		c.brakeTrippedAt = st.BrakeTrippedAt
		c.Log.Info("resuming", "cursor", st.Cursor.IngestedAt, "brake_on", st.BrakeOn(), "last_leader", st.Leader)
	}
	c.ready.Store(true)
	return nil
}

// Run starts the controller and reconciles until ctx is cancelled.
func (c *Controller) Run(ctx context.Context) error {
	if err := c.Start(ctx); err != nil {
		return err
	}
	if err := c.Resync(ctx); err != nil {
		c.Log.Error("resync failed", "err", err)
	}
	poll := time.NewTicker(c.cfg.PollInterval)
	defer poll.Stop()
	resync := time.NewTicker(c.cfg.ResyncInterval)
	defer resync.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-poll.C:
			if err := c.Step(ctx); err != nil {
				c.Log.Error("step failed", "err", err)
			}
		case <-resync.C:
			if err := c.Resync(ctx); err != nil {
				c.Log.Error("resync failed", "err", err)
			}
		}
	}
}

const tailBatch = 500

// Step reads the events ingested since the cursor, reconciles the machines
// they are about, and saves the controller state.
func (c *Controller) Step(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.brakeViews = map[string]*BrakeView{}
	var touched []string
	seen := map[string]bool{}
	for {
		evs, next, err := c.Store.TailEvents(ctx, c.cursor, tailBatch)
		if err != nil {
			return err
		}
		for _, e := range evs {
			if !seen[e.MachineID] {
				seen[e.MachineID] = true
				touched = append(touched, e.MachineID)
			}
		}
		c.cursor = next
		if len(evs) < tailBatch {
			break
		}
	}
	for _, id := range touched {
		if err := c.reconcileMachine(ctx, id); err != nil {
			c.Log.Error("reconcile failed", "machine", id, "err", err)
		}
	}
	return c.saveState(ctx)
}

// Resync retires displaced machines, reconciles every machine against its
// Node, and marks repairs that have passed soak.
func (c *Controller) Resync(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.brakeViews = map[string]*BrakeView{}
	if err := c.retireDisplaced(ctx); err != nil {
		c.Log.Error("retiring displaced machines failed", "err", err)
	}
	machines, err := c.Store.ListMachines(ctx, store.MachineFilter{})
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, m := range machines {
		if m.State == fsm.Retired {
			continue
		}
		live[m.ID] = true
		if err := c.reconcileMachine(ctx, m.ID); err != nil {
			c.Log.Error("reconcile failed", "machine", m.ID, "node", m.NodeName, "err", err)
		}
		if err := c.markSoak(ctx, m); err != nil {
			c.Log.Error("soak check failed", "machine", m.ID, "err", err)
		}
	}
	for id := range c.held {
		if !live[id] {
			delete(c.held, id)
		}
	}
	return c.saveState(ctx)
}

func (c *Controller) saveState(ctx context.Context) error {
	st := store.ControllerState{
		ControllerID:  c.cfg.ControllerID,
		Cursor:        c.cursor,
		Leader:        c.cfg.PodName,
		LastHeartbeat: c.Clock.Now(),
	}
	// The brake is on for as long as it is holding at least one move, and
	// releases by itself once the window lets every held machine through.
	if len(c.held) == 0 {
		c.brakeTrippedAt = time.Time{}
	} else {
		if c.brakeTrippedAt.IsZero() {
			c.brakeTrippedAt = c.Clock.Now()
		}
		st.BrakeTrippedAt = c.brakeTrippedAt
		st.BrakeReason = c.brakeReason()
	}
	return c.Store.SaveControllerState(ctx, st)
}

func (c *Controller) brakeReason() string {
	var first string
	for id, r := range c.held {
		if first == "" || id < first {
			first = id
		}
		_ = r
	}
	if len(c.held) == 1 {
		return c.held[first]
	}
	return fmt.Sprintf("%s (and %d more held)", c.held[first], len(c.held)-1)
}

// BrakeHeld returns the machines whose moves the fleet brake is holding.
func (c *Controller) BrakeHeld() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]string{}
	for k, v := range c.held {
		out[k] = v
	}
	return out
}

// maxSteps bounds how many transitions one machine makes in one pass.
const maxSteps = 12

// reconcileMachine takes a machine as far as it can go now. After every
// transition, and after a version conflict, it reads the machine again and
// decides again from scratch.
func (c *Controller) reconcileMachine(ctx context.Context, id string) error {
	c.heldNow = false
	defer func() {
		if !c.heldNow {
			delete(c.held, id)
		}
	}()
	for i := 0; i < maxSteps; i++ {
		m, err := c.Store.GetMachine(ctx, id)
		if err != nil {
			return err
		}
		if m.State == fsm.Retired {
			return nil
		}
		progressed, err := c.reconcileOnce(ctx, m)
		if errors.Is(err, store.ErrVersionConflict) {
			c.Log.Info("state version moved under the controller; deciding again", "machine", id)
			continue
		}
		if err != nil {
			return err
		}
		if !progressed {
			return nil
		}
	}
	return nil
}

// history is what is stored about a machine that decisions depend on.
type history struct {
	pol        *policy.Policy
	last       *store.Transition
	cycleStart time.Time
	events     []events.Event
	actions    []store.RepairAction
}

func (c *Controller) history(ctx context.Context, m store.Machine) (history, error) {
	h := history{pol: c.cfg.Policies[m.AcceleratorProfile]}
	trs, err := c.Store.ListTransitions(ctx, m.ID, 0)
	if err != nil {
		return h, err
	}
	if len(trs) > 0 {
		h.last = &trs[0]
	}
	for _, t := range trs { // newest first
		if t.To == fsm.Untested {
			h.cycleStart = t.Time
			break
		}
	}
	f := store.EventFilter{MachineID: m.ID}
	if !h.cycleStart.IsZero() {
		// Event time is the node's clock and can sit a little before the
		// ingest time the cycle is cut on.
		f.Since = h.cycleStart.Add(-24 * time.Hour)
	}
	evs, err := c.Store.ListEvents(ctx, f)
	if err != nil {
		return h, err
	}
	for _, e := range evs {
		if ingested(e).After(h.cycleStart) {
			h.events = append(h.events, e)
		}
	}
	h.actions, err = c.Store.ListRepairActions(ctx, store.ActionFilter{MachineID: m.ID})
	return h, err
}

func (c *Controller) input(m store.Machine, h history) Input {
	return Input{Now: c.Clock.Now(), Machine: m, Policy: h.pol, Events: h.events, Actions: h.actions, Last: h.last}
}

func policyVersion(p *policy.Policy) string {
	if p == nil {
		return ""
	}
	return p.Version
}

// brakeView returns the fleet brake's count for a profile, built from
// StateTransitions once per pass and kept up to date as this pass moves
// machines.
func (c *Controller) brakeView(ctx context.Context, profileName string, pol *policy.Policy) (*BrakeView, error) {
	if v, ok := c.brakeViews[profileName]; ok {
		return v, nil
	}
	var fb policy.FleetBrake
	if pol != nil {
		fb = pol.FleetBrake
	}
	_, window := fb.Limits()
	v := &BrakeView{Profile: profileName, Entered: map[string]bool{}, Window: window}
	machines, err := c.Store.ListMachines(ctx, store.MachineFilter{Profile: profileName})
	if err != nil {
		return nil, err
	}
	since := c.Clock.Now().Add(-window)
	for _, m := range machines {
		if m.State != fsm.Retired {
			v.PoolSize++
		}
		trs, err := c.Store.ListTransitions(ctx, m.ID, 0)
		if err != nil {
			return nil, err
		}
		if enteredInWindow(trs, since) {
			v.Entered[m.ID] = true
		}
	}
	v.Allowed = fb.Allowed(v.PoolSize)
	c.brakeViews[profileName] = v
	return v, nil
}

// move applies a transition decision. Moves into QUARANTINED and REPAIRING
// go through the fleet brake first; a held move is not an error, it is just
// not made, and is decided again on the next pass.
func (c *Controller) move(ctx context.Context, m store.Machine, h history, d Decision) (bool, error) {
	if err := fsm.Validate(m.State, d.To); err != nil {
		return false, err
	}
	var view *BrakeView
	if Braked(d.To) {
		var err error
		if view, err = c.brakeView(ctx, m.AcceleratorProfile, h.pol); err != nil {
			return false, err
		}
		if !view.Allows(m.ID) {
			reason := view.Reason(m, d.To)
			if c.held[m.ID] == "" {
				c.Log.Warn("fleet brake is holding a move", "machine", m.ID, "node", m.NodeName, "from", m.State, "to", d.To, "reason", reason)
			}
			c.held[m.ID] = reason
			c.heldNow = true
			return false, nil
		}
	}
	_, err := c.Store.Transition(ctx, store.TransitionRequest{
		MachineID:       m.ID,
		ExpectedVersion: m.StateVersion,
		To:              d.To,
		RuleName:        d.Fault.RuleName(),
		PolicyVersion:   policyVersion(h.pol),
		TriggerEventID:  d.Fault.EventID,
		Actor:           store.ActorController,
		Reason:          d.Reason,
		Action:          d.Action,
	})
	if err != nil {
		return false, err
	}
	if view != nil {
		view.Entered[m.ID] = true
	}
	c.Log.Info("transition", "machine", m.ID, "node", m.NodeName, "from", m.State, "to", d.To,
		"rule", d.Fault.RuleName(), "event", d.Fault.EventID, "reason", d.Reason)
	if m.State == fsm.Untested {
		// The stay in UNTESTED is over; its preflight Jobs are done with.
		if err := c.Executor.DeleteJobs(ctx, m.ID); err != nil {
			c.Log.Warn("could not delete preflight jobs", "machine", m.ID, "err", err)
		}
	}
	return true, nil
}

// actionInserter is the one thing the store contract lacks: inserting a
// RepairActions row without a transition. A notify raised while a machine
// stays where it is (a CSP case rejected in CSP_REPAIR) needs it. A store
// that has the method gets the row; with one that does not, the controller
// says so in its log and relies on what it can write (the case row and the
// csp_report action's error).
type actionInserter interface {
	InsertRepairAction(ctx context.Context, a store.RepairAction) error
}

// recordNotify flags a machine for a human without changing its state.
func (c *Controller) recordNotify(ctx context.Context, h history, row store.RepairAction, why string) error {
	for _, a := range h.actions {
		if a.ActionID == row.ActionID {
			return nil
		}
	}
	ins, ok := c.Store.(actionInserter)
	if !ok {
		if !c.warned[row.ActionID] {
			c.warned[row.ActionID] = true
			c.Log.Warn("machine needs a human, but the store cannot record a notify action without a transition",
				"machine", row.MachineID, "signature", row.Signature, "why", why)
		}
		return nil
	}
	c.Log.Warn("machine needs a human", "machine", row.MachineID, "signature", row.Signature, "why", why)
	return ins.InsertRepairAction(ctx, row)
}
