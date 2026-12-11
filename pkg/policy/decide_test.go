package policy

import (
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
)

var decideNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) time.Time { return decideNow.Add(-d) }

func seed(t *testing.T) *Policy {
	t.Helper()
	p, err := Seed()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestNextRungSeedLadders walks every rung of every seeded rule: the rung
// reached with no history, after each earlier rung has used its budget, and
// once an attempt has aged out of the window.
func TestNextRungSeedLadders(t *testing.T) {
	p := seed(t)
	att := func(a Action, age time.Duration) Attempt {
		// SoakPassed is set so only the window decides; soak has its own test.
		return Attempt{Action: a, At: ago(age), SoakPassed: true}
	}
	tests := []struct {
		name     string
		sig      events.Signature
		attempts []Attempt
		wantRung int
		want     Action
	}{
		{"xid79 first time: reboot", "xid:79", nil, 0, ActionReboot},
		{"xid79 after a reboot this week: csp", "xid:79", []Attempt{att(ActionReboot, day)}, 1, ActionCSPReport},
		{"xid79 reboot just inside the window: csp", "xid:79", []Attempt{att(ActionReboot, 168*time.Hour)}, 1, ActionCSPReport},
		{"xid79 reboot outside the window: reboot again", "xid:79", []Attempt{att(ActionReboot, 169*time.Hour)}, 0, ActionReboot},
		{"xid79 other actions do not count", "xid:79", []Attempt{att("gpu_reset", day)}, 0, ActionReboot},

		{"xid63 first time: gpu_reset", "xid:63", nil, 0, "gpu_reset"},
		{"xid63 one reset: gpu_reset again", "xid:63", []Attempt{att("gpu_reset", day)}, 0, "gpu_reset"},
		{"xid63 two resets in 30 days: csp", "xid:63", []Attempt{att("gpu_reset", day), att("gpu_reset", 29*day)}, 1, ActionCSPReport},
		{"xid63 one of two resets aged out: gpu_reset", "xid:63", []Attempt{att("gpu_reset", day), att("gpu_reset", 31*day)}, 0, "gpu_reset"},

		{"xid64 goes straight to the csp", "xid:64", nil, 0, ActionCSPReport},
		{"xid64 csp again whatever the history", "xid:64", []Attempt{att(ActionCSPReport, day)}, 0, ActionCSPReport},

		{"preflight sdc first time: reboot", "preflight:matmul_checksum_mismatch", nil, 0, ActionReboot},
		{"preflight sdc after a reboot: csp", "preflight:matmul_checksum_mismatch", []Attempt{att(ActionReboot, 2*day)}, 1, ActionCSPReport},

		{"kubelet first time: reboot", "host:kubelet_unhealthy", nil, 0, ActionReboot},
		{"kubelet after a reboot today: recreate", "host:kubelet_unhealthy", []Attempt{att(ActionReboot, time.Hour)}, 1, ActionRecreate},
		{"kubelet reboot yesterday is outside 24h: reboot", "host:kubelet_unhealthy", []Attempt{att(ActionReboot, 25*time.Hour)}, 0, ActionReboot},
		{"kubelet after reboot and recreate: notify", "host:kubelet_unhealthy",
			[]Attempt{att(ActionReboot, time.Hour), att(ActionRecreate, 2*day)}, 2, ActionNotify},
		{"kubelet recreate aged out: recreate", "host:kubelet_unhealthy",
			[]Attempt{att(ActionReboot, time.Hour), att(ActionRecreate, 8*day)}, 1, ActionRecreate},

		{"config drift first time: recreate", "host:config_drift", nil, 0, ActionRecreate},
		{"config drift after a recreate: notify", "host:config_drift", []Attempt{att(ActionRecreate, day)}, 1, ActionNotify},

		{"unreachable first time: reboot", "host:node_unreachable", nil, 0, ActionReboot},
		{"unreachable after a reboot: csp", "host:node_unreachable", []Attempt{att(ActionReboot, 3*day)}, 1, ActionCSPReport},
	}
	// The component preflight rules: wrong answers go straight to the
	// provider, a slow component gets one reboot first.
	for _, sig := range []events.Signature{"preflight:cpu_digest_mismatch", "preflight:cpu_known_answer_mismatch",
		"preflight:cpu_digest_disagreement", "preflight:memory_miscompare", "preflight:storage_miscompare", "preflight:storage_io_error"} {
		tests = append(tests, struct {
			name     string
			sig      events.Signature
			attempts []Attempt
			wantRung int
			want     Action
		}{string(sig) + " goes straight to the csp", sig, nil, 0, ActionCSPReport})
	}
	for _, sig := range []events.Signature{"preflight:cpu_core_slow", "preflight:memory_bandwidth_low", "preflight:storage_throughput_low"} {
		tests = append(tests,
			struct {
				name     string
				sig      events.Signature
				attempts []Attempt
				wantRung int
				want     Action
			}{string(sig) + " first time: reboot", sig, nil, 0, ActionReboot},
			struct {
				name     string
				sig      events.Signature
				attempts []Attempt
				wantRung int
				want     Action
			}{string(sig) + " after a reboot: csp", sig, []Attempt{att(ActionReboot, day)}, 1, ActionCSPReport})
	}
	covered := map[string]map[int]bool{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, ok := p.RuleFor(tc.sig)
			if !ok {
				t.Fatalf("no rule for %s", tc.sig)
			}
			i, g, ok := r.NextRung(tc.attempts, decideNow)
			if !ok || i != tc.wantRung || g.Action != tc.want {
				t.Fatalf("NextRung = %d %s %v, want %d %s", i, g.Action, ok, tc.wantRung, tc.want)
			}
			if covered[r.Name] == nil {
				covered[r.Name] = map[int]bool{}
			}
			covered[r.Name][i] = true
		})
	}
	for _, r := range p.Rules {
		for i, g := range r.Ladder {
			if !covered[r.Name][i] {
				t.Errorf("rule %s rung %d (%s) has no case", r.Name, i, g.Action)
			}
		}
	}
}

// TestSoakClimbsLadder: a repair that has not passed soak still counts while
// the fault recurs inside the soak period, even when the rung's own window
// is over. Once it has passed soak, only the window counts.
func TestSoakClimbsLadder(t *testing.T) {
	p := seed(t)
	xid79, _ := p.RuleFor("xid:79") // reboot max 1 in 168h, soak 720h
	tests := []struct {
		name string
		a    Attempt
		want Action
	}{
		{"recurrence inside window and soak", Attempt{ActionReboot, ago(2 * day), false}, ActionCSPReport},
		{"recurrence outside window, inside soak, not proven", Attempt{ActionReboot, ago(10 * day), false}, ActionCSPReport},
		{"recurrence outside window and soak", Attempt{ActionReboot, ago(31 * day), false}, ActionReboot},
		{"outside window with soak passed", Attempt{ActionReboot, ago(10 * day), true}, ActionReboot},
		{"inside window even with soak passed", Attempt{ActionReboot, ago(2 * day), true}, ActionCSPReport},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, g, ok := xid79.NextRung([]Attempt{tc.a}, decideNow)
			if !ok || g.Action != tc.want {
				t.Fatalf("NextRung = %s %v, want %s", g.Action, ok, tc.want)
			}
		})
	}
}

func TestNextRungExhaustedWithoutTerminal(t *testing.T) {
	r := Rule{Name: "r", Ladder: []Rung{{Action: ActionReboot, Max: 1, Window: Duration(time.Hour)}}}
	if _, _, ok := r.NextRung(nil, decideNow); !ok {
		t.Fatal("want the reboot rung with no history")
	}
	if _, _, ok := r.NextRung([]Attempt{{ActionReboot, ago(time.Minute), false}}, decideNow); ok {
		t.Fatal("want no rung once the only budget is spent")
	}
}

func TestSelect(t *testing.T) {
	p := seed(t)
	ev := func(id string, sig events.Signature, sev events.Severity, at time.Duration) events.Event {
		return events.Event{ID: id, Signature: sig, Severity: sev, Time: decideNow.Add(at)}
	}
	tests := []struct {
		name      string
		evs       []events.Event
		wantOK    bool
		wantID    string
		wantRule  string
		wantState fsm.State
	}{
		{"empty burst", nil, false, "", "", ""},
		{"info without a rule is recorded only", []events.Event{ev("a", "xid:43", events.Info, 0)}, false, "", "", ""},
		{"hard with a rule", []events.Event{ev("a", "xid:79", events.Hard, 0)}, true, "a", "xid-79-fallen-off-bus", fsm.Quarantined},
		{"soft with a rule", []events.Event{ev("a", "xid:63", events.Soft, 0)}, true, "a", "row-remap-pending", fsm.Degraded},
		{"hard without a rule defaults to quarantined", []events.Event{ev("a", "xid:95", events.Hard, 0)}, true, "a", "", fsm.Quarantined},
		{"soft without a rule defaults to degraded", []events.Event{ev("a", "xid:92", events.Soft, 0)}, true, "a", "", fsm.Degraded},
		{"hard beats soft whatever the order", []events.Event{
			ev("a", "xid:63", events.Soft, 0), ev("b", "xid:79", events.Hard, time.Second), ev("c", "xid:43", events.Info, 0),
		}, true, "b", "xid-79-fallen-off-bus", fsm.Quarantined},
		{"hard without a rule beats soft with one", []events.Event{
			ev("a", "xid:63", events.Soft, 0), ev("b", "xid:95", events.Hard, time.Second),
		}, true, "b", "", fsm.Quarantined},
		{"same severity: the rule wins over the default", []events.Event{
			ev("a", "xid:95", events.Hard, 0), ev("b", "xid:79", events.Hard, time.Second),
		}, true, "b", "xid-79-fallen-off-bus", fsm.Quarantined},
		{"same severity and both ruled: the earliest wins", []events.Event{
			ev("b", "xid:64", events.Hard, time.Second), ev("a", "xid:79", events.Hard, 0),
		}, true, "a", "xid-79-fallen-off-bus", fsm.Quarantined},
		{"a rule can act on an info event", []events.Event{ev("a", "xid:63", events.Info, 0)}, true, "a", "row-remap-pending", fsm.Degraded},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sel, ok := p.Select(tc.evs)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if sel.Event.ID != tc.wantID || sel.Rule.Name != tc.wantRule || sel.State != tc.wantState || sel.HasRule != (tc.wantRule != "") {
				t.Fatalf("Select = event %s rule %q state %s", sel.Event.ID, sel.Rule.Name, sel.State)
			}
		})
	}
}

func TestBrakeAllowed(t *testing.T) {
	tests := []struct {
		pct  float64
		pool int
		want int
	}{
		{0, 4, 1},     // default 5% of 4 rounds down to 0: still one
		{0, 100, 5},   // default 5%
		{0, 39, 1},    // floor(1.95)
		{0, 40, 2},    //
		{50, 4, 2},    //
		{100, 4, 4},   //
		{5, 0, 1},     // empty pool
		{2.5, 200, 5}, // fractional percent
	}
	for _, tc := range tests {
		if got := (FleetBrake{MaxPercent: tc.pct}).Allowed(tc.pool); got != tc.want {
			t.Errorf("Allowed(%v%%, pool %d) = %d, want %d", tc.pct, tc.pool, got, tc.want)
		}
	}
}
