package policy

import (
	"math"
	"sort"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
)

// Pure decision helpers. They take plain values and return what the policy
// says, so the controller's choices can be tested and replayed without a
// store or a cluster.

// Selection is the event that wins a burst, and what the policy says to do
// about it.
type Selection struct {
	Event events.Event
	// Rule is the matching rule. It is the zero Rule when HasRule is false,
	// and the event then follows the severity default.
	Rule    Rule
	HasRule bool
	// State is where the machine should go: DEGRADED or QUARANTINED.
	State fsm.State
}

// Select picks the event that decides a burst. An event is a candidate if a
// rule matches its signature, or if its severity has a default state (HARD
// and SOFT; INFO without a rule is recorded only). Among the candidates the
// highest severity wins; ties go to the one that quarantines, then to the one
// with a rule, then to the earliest. It returns false when nothing in the
// burst calls for a state change.
func (p *Policy) Select(evs []events.Event) (Selection, bool) {
	var cands []Selection
	for _, e := range evs {
		if r, ok := p.RuleFor(e.Signature); ok {
			cands = append(cands, Selection{Event: e, Rule: r, HasRule: true, State: r.State})
			continue
		}
		if st, ok := DefaultState(e.Severity); ok {
			cands = append(cands, Selection{Event: e, State: st})
		}
	}
	if len(cands) == 0 {
		return Selection{}, false
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if ra, rb := a.Event.Severity.Rank(), b.Event.Severity.Rank(); ra != rb {
			return ra > rb
		}
		if qa, qb := a.State == fsm.Quarantined, b.State == fsm.Quarantined; qa != qb {
			return qa
		}
		if a.HasRule != b.HasRule {
			return a.HasRule
		}
		if !a.Event.Time.Equal(b.Event.Time) {
			return a.Event.Time.Before(b.Event.Time)
		}
		return a.Event.ID < b.Event.ID
	})
	return cands[0], true
}

// Attempt is one earlier run of a ladder action for the (machine, signature)
// the ladder is counting against. It is the part of a RepairActions row the
// budget needs.
type Attempt struct {
	Action Action
	// At is when the attempt was made.
	At time.Time
	// SoakPassed is true once the machine stayed clean for the rule's soak
	// period after the attempt, which makes it a fix.
	SoakPassed bool
}

// Counts reports whether an earlier attempt still uses up budget on rung g
// at time now. It does while it is inside the rung's window. Outside the
// window it still does while it is inside the rule's soak period and has not
// passed soak: the fault came back before the repair was proven, so the
// repair did not hold and the ladder climbs.
func (r Rule) Counts(g Rung, a Attempt, now time.Time) bool {
	if a.Action != g.Action {
		return false
	}
	age := now.Sub(a.At)
	if age <= g.Window.D() {
		return true
	}
	return !a.SoakPassed && age <= r.SoakPeriod()
}

// Used returns how many attempts count against rung g at time now.
func (r Rule) Used(g Rung, attempts []Attempt, now time.Time) int {
	n := 0
	for _, a := range attempts {
		if r.Counts(g, a, now) {
			n++
		}
	}
	return n
}

// NextRung returns the first rung with budget left, given the earlier
// attempts for this (machine, signature). A terminal rung (Max 0) always
// runs when reached. It returns false when every rung's budget is spent and
// the ladder has no terminal rung; the caller should ask for a human.
func (r Rule) NextRung(attempts []Attempt, now time.Time) (int, Rung, bool) {
	for i, g := range r.Ladder {
		if g.Terminal() || r.Used(g, attempts, now) < g.Max {
			return i, g, true
		}
	}
	return 0, Rung{}, false
}

// Allowed returns how many machines of a pool may enter QUARANTINED or
// REPAIRING within the brake window: the percentage of the pool rounded
// down, and never less than one, so a small pool can still repair a machine.
func (b FleetBrake) Allowed(poolSize int) int {
	pct, _ := b.Limits()
	n := int(math.Floor(float64(poolSize) * pct / 100))
	if n < 1 {
		n = 1
	}
	return n
}
