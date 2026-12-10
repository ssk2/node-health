// Package fsm defines the machine states and the legal transitions between
// them, as agreed in docs/DESIGN.md ("Machine states"). It is pure data and
// has no dependencies, so every component can share it.
//
// Only the controller applies transitions. Every path back to HEALTHY goes
// through UNTESTED.
package fsm

import (
	"errors"
	"fmt"
)

// State is one of the seven machine states. The string value is what is
// stored in Machines.state and mirrored to the node label.
type State string

const (
	Untested    State = "UNTESTED"
	Healthy     State = "HEALTHY"
	Degraded    State = "DEGRADED"
	Quarantined State = "QUARANTINED"
	Repairing   State = "REPAIRING"
	CSPRepair   State = "CSP_REPAIR"
	Retired     State = "RETIRED"
)

// Initial is the state every new machine starts in.
const Initial = Untested

// States lists all states in display order.
func States() []State {
	return []State{Untested, Healthy, Degraded, Quarantined, Repairing, CSPRepair, Retired}
}

// Valid reports whether s is one of the seven states.
func (s State) Valid() bool {
	for _, k := range States() {
		if s == k {
			return true
		}
	}
	return false
}

// Terminal reports whether s has no exits.
func (s State) Terminal() bool { return s == Retired }

// Schedulable reports whether a machine in this state may take new work.
func (s State) Schedulable() bool { return s == Healthy }

func (s State) String() string { return string(s) }

// Parse converts a stored string to a State.
func Parse(v string) (State, error) {
	s := State(v)
	if !s.Valid() {
		return "", fmt.Errorf("fsm: unknown state %q", v)
	}
	return s, nil
}

// Trigger names the reason a transition is taken. Each legal (from, to) pair
// has exactly one trigger. NodeRejoined and IdentityChanged apply from several
// states; every other trigger names one edge.
type Trigger string

const (
	PreflightPass     Trigger = "preflight_pass"      // UNTESTED -> HEALTHY
	PreflightFail     Trigger = "preflight_fail"      // UNTESTED -> QUARANTINED
	SoftRule          Trigger = "soft_rule"           // HEALTHY -> DEGRADED
	HardRule          Trigger = "hard_rule"           // HEALTHY -> QUARANTINED
	DrainedOrDeadline Trigger = "drained_or_deadline" // DEGRADED -> REPAIRING
	Escalation        Trigger = "escalation"          // DEGRADED -> QUARANTINED
	BudgetLeft        Trigger = "budget_left"         // QUARANTINED -> REPAIRING
	BudgetSpent       Trigger = "budget_spent"        // QUARANTINED -> CSP_REPAIR (or the rule goes straight to the CSP)
	RepairFailed      Trigger = "repair_failed"       // REPAIRING -> QUARANTINED (failed or timed out)
	RepairDone        Trigger = "repair_done"         // REPAIRING -> UNTESTED (always re-test)
	HostReturned      Trigger = "host_returned"       // CSP_REPAIR -> UNTESTED (same identity came back)

	// NodeRejoined: a machine whose node was deleted without a fault (scale
	// down, Spot preemption) registered again with the same identity. It was
	// schedulable when it left, so it must pass preflight again.
	// HEALTHY or DEGRADED -> UNTESTED.
	NodeRejoined Trigger = "node_rejoined"

	// IdentityChanged: the node this machine was mapped to registered with a
	// different hardware identity, so this hardware is gone. It is the only
	// way to RETIRED, and applies from every other state. Absence alone never
	// retires a machine.
	IdentityChanged Trigger = "identity_changed"
)

// Transition is one legal edge of the state machine.
type Transition struct {
	From    State
	To      State
	Trigger Trigger
}

// transitions is the full edge list from the design's state diagram.
var transitions = []Transition{
	{Untested, Healthy, PreflightPass},
	{Untested, Quarantined, PreflightFail},
	{Untested, Retired, IdentityChanged},
	{Healthy, Degraded, SoftRule},
	{Healthy, Quarantined, HardRule},
	{Healthy, Untested, NodeRejoined},
	{Healthy, Retired, IdentityChanged},
	{Degraded, Repairing, DrainedOrDeadline},
	{Degraded, Quarantined, Escalation},
	{Degraded, Untested, NodeRejoined},
	{Degraded, Retired, IdentityChanged},
	{Quarantined, Repairing, BudgetLeft},
	{Quarantined, CSPRepair, BudgetSpent},
	{Quarantined, Retired, IdentityChanged},
	{Repairing, Quarantined, RepairFailed},
	{Repairing, Untested, RepairDone},
	{Repairing, Retired, IdentityChanged},
	{CSPRepair, Untested, HostReturned},
	{CSPRepair, Retired, IdentityChanged},
}

// Transitions returns a copy of every legal transition.
func Transitions() []Transition {
	out := make([]Transition, len(transitions))
	copy(out, transitions)
	return out
}

// ErrIllegalTransition is returned (wrapped) by Validate for an edge that is
// not in the state machine.
var ErrIllegalTransition = errors.New("illegal state transition")

// Lookup returns the transition for a (from, to) pair.
func Lookup(from, to State) (Transition, bool) {
	for _, t := range transitions {
		if t.From == from && t.To == to {
			return t, true
		}
	}
	return Transition{}, false
}

// CanTransition reports whether from -> to is a legal edge.
func CanTransition(from, to State) bool {
	_, ok := Lookup(from, to)
	return ok
}

// Validate returns nil if from -> to is legal, and an error wrapping
// ErrIllegalTransition otherwise.
func Validate(from, to State) error {
	if !from.Valid() {
		return fmt.Errorf("fsm: unknown state %q: %w", from, ErrIllegalTransition)
	}
	if !to.Valid() {
		return fmt.Errorf("fsm: unknown state %q: %w", to, ErrIllegalTransition)
	}
	if !CanTransition(from, to) {
		return fmt.Errorf("fsm: %s -> %s: %w", from, to, ErrIllegalTransition)
	}
	return nil
}

// Next returns the states reachable from s in one step.
func Next(s State) []State {
	var out []State
	for _, t := range transitions {
		if t.From == s {
			out = append(out, t.To)
		}
	}
	return out
}
