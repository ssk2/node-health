package fsm

import (
	"errors"
	"testing"
)

func TestStates(t *testing.T) {
	if got := len(States()); got != 7 {
		t.Fatalf("want 7 states, got %d", got)
	}
	for _, s := range States() {
		if !s.Valid() {
			t.Errorf("%s should be valid", s)
		}
		p, err := Parse(string(s))
		if err != nil || p != s {
			t.Errorf("Parse(%q) = %q, %v", s, p, err)
		}
	}
	if _, err := Parse("BROKEN"); err == nil {
		t.Error("Parse should reject an unknown state")
	}
	if Initial != Untested {
		t.Errorf("initial state = %s, want UNTESTED", Initial)
	}
}

// TestTransitionMatrix checks every (from, to) pair against the design's
// state diagram. Anything not listed here must be illegal.
func TestTransitionMatrix(t *testing.T) {
	legal := map[[2]State]Trigger{
		{Untested, Healthy}:      PreflightPass,
		{Untested, Quarantined}:  PreflightFail,
		{Untested, Retired}:      IdentityChanged,
		{Healthy, Degraded}:      SoftRule,
		{Healthy, Quarantined}:   HardRule,
		{Healthy, Untested}:      NodeRejoined,
		{Healthy, Retired}:       IdentityChanged,
		{Degraded, Repairing}:    DrainedOrDeadline,
		{Degraded, Quarantined}:  Escalation,
		{Degraded, Untested}:     NodeRejoined,
		{Degraded, Retired}:      IdentityChanged,
		{Quarantined, Repairing}: BudgetLeft,
		{Quarantined, CSPRepair}: BudgetSpent,
		{Quarantined, Retired}:   IdentityChanged,
		{Repairing, Quarantined}: RepairFailed,
		{Repairing, Untested}:    RepairDone,
		{Repairing, Retired}:     IdentityChanged,
		{CSPRepair, Untested}:    HostReturned,
		{CSPRepair, Retired}:     IdentityChanged,
	}
	if len(Transitions()) != len(legal) {
		t.Fatalf("Transitions() has %d edges, want %d", len(Transitions()), len(legal))
	}
	for _, from := range States() {
		for _, to := range States() {
			trigger, want := legal[[2]State{from, to}]
			name := string(from) + "->" + string(to)
			t.Run(name, func(t *testing.T) {
				if got := CanTransition(from, to); got != want {
					t.Fatalf("CanTransition = %v, want %v", got, want)
				}
				err := Validate(from, to)
				if want && err != nil {
					t.Fatalf("Validate: unexpected error %v", err)
				}
				if !want && !errors.Is(err, ErrIllegalTransition) {
					t.Fatalf("Validate: want ErrIllegalTransition, got %v", err)
				}
				tr, ok := Lookup(from, to)
				if ok != want {
					t.Fatalf("Lookup ok = %v, want %v", ok, want)
				}
				if want && tr.Trigger != trigger {
					t.Fatalf("trigger = %s, want %s", tr.Trigger, trigger)
				}
			})
		}
	}
}

func TestValidateUnknownState(t *testing.T) {
	for _, c := range [][2]State{{"NOPE", Healthy}, {Healthy, "NOPE"}, {"", ""}} {
		if err := Validate(c[0], c[1]); !errors.Is(err, ErrIllegalTransition) {
			t.Errorf("Validate(%q, %q) = %v, want ErrIllegalTransition", c[0], c[1], err)
		}
	}
}

func TestNext(t *testing.T) {
	cases := []struct {
		from State
		want []State
	}{
		{Untested, []State{Healthy, Quarantined, Retired}},
		{Healthy, []State{Degraded, Quarantined, Untested, Retired}},
		{Degraded, []State{Repairing, Quarantined, Untested, Retired}},
		{Quarantined, []State{Repairing, CSPRepair, Retired}},
		{Repairing, []State{Quarantined, Untested, Retired}},
		{CSPRepair, []State{Untested, Retired}},
		{Retired, nil},
	}
	for _, c := range cases {
		got := Next(c.from)
		if len(got) != len(c.want) {
			t.Errorf("Next(%s) = %v, want %v", c.from, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("Next(%s) = %v, want %v", c.from, got, c.want)
			}
		}
	}
}

func TestInvariants(t *testing.T) {
	for _, s := range States() {
		if s.Terminal() != (len(Next(s)) == 0) {
			t.Errorf("%s: Terminal() disagrees with Next()", s)
		}
		if s.Schedulable() != (s == Healthy) {
			t.Errorf("%s: only HEALTHY is schedulable", s)
		}
	}
	// Every path back to HEALTHY goes through UNTESTED.
	for _, tr := range Transitions() {
		if tr.To == Healthy && tr.From != Untested {
			t.Errorf("%s -> HEALTHY bypasses UNTESTED", tr.From)
		}
	}
	// Identity change is the only way to RETIRED, and every other state has it.
	retirable := 0
	for _, tr := range Transitions() {
		if tr.To == Retired {
			retirable++
			if tr.Trigger != IdentityChanged {
				t.Errorf("%s -> RETIRED uses %s, want identity_changed", tr.From, tr.Trigger)
			}
		} else if tr.Trigger == IdentityChanged {
			t.Errorf("%s -> %s must not use identity_changed", tr.From, tr.To)
		}
	}
	if retirable != len(States())-1 {
		t.Errorf("%d states can reach RETIRED, want %d", retirable, len(States())-1)
	}
	// A rejoining node only resets machines that were schedulable or draining.
	for _, tr := range Transitions() {
		if tr.Trigger == NodeRejoined && (tr.To != Untested || (tr.From != Healthy && tr.From != Degraded)) {
			t.Errorf("node_rejoined on %s -> %s", tr.From, tr.To)
		}
	}
	// Apart from the two multi-state triggers, each trigger names one edge.
	seen := map[Trigger]bool{}
	for _, tr := range Transitions() {
		if tr.Trigger == IdentityChanged || tr.Trigger == NodeRejoined {
			continue
		}
		if seen[tr.Trigger] {
			t.Errorf("trigger %s used twice", tr.Trigger)
		}
		seen[tr.Trigger] = true
	}
}

func TestEffectOf(t *testing.T) {
	cases := []struct {
		state    State
		taintKey string
		effect   TaintEffect
		cordon   bool
	}{
		{Untested, TaintUntested, NoSchedule, false},
		{Healthy, "", "", false},
		{Degraded, TaintDegraded, NoSchedule, false},
		{Quarantined, TaintQuarantined, NoExecute, false},
		{Repairing, TaintQuarantined, NoExecute, true},
		{CSPRepair, "", "", true},
	}
	for _, c := range cases {
		t.Run(string(c.state), func(t *testing.T) {
			e, ok := EffectOf(c.state)
			if !ok {
				t.Fatal("state should have a node effect")
			}
			if e.Label != string(c.state) {
				t.Errorf("label = %q", e.Label)
			}
			if (e.Taint == nil) != (c.taintKey == "") {
				t.Fatalf("taint = %+v, want key %q", e.Taint, c.taintKey)
			}
			if e.Taint != nil && (e.Taint.Key != c.taintKey || e.Taint.Effect != c.effect || e.Taint.Value != TaintValue) {
				t.Errorf("taint = %+v, want %s:%s", *e.Taint, c.taintKey, c.effect)
			}
			if e.Cordon != c.cordon {
				t.Errorf("cordon = %v, want %v", e.Cordon, c.cordon)
			}
		})
	}
	if len(cases) != len(States())-1 {
		t.Errorf("%d states covered, want every state but RETIRED", len(cases))
	}
}

// TestRetiredHasNoNodeEffect guards against retiring old hardware reaching
// the Node object, which by then belongs to its replacement.
func TestRetiredHasNoNodeEffect(t *testing.T) {
	e, ok := EffectOf(Retired)
	if ok || e != (Effect{}) {
		t.Errorf("EffectOf(RETIRED) = %+v, %v; want no effect", e, ok)
	}
	if _, ok := EffectOf("NOPE"); ok {
		t.Error("an unknown state must have no node effect")
	}
}
