package dash

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/store"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

func TestFormatDuration(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{-5 * time.Second, "0s"},
		{0, "0s"},
		{999 * time.Millisecond, "0s"},
		{45 * time.Second, "45s"},
		{59*time.Second + 999*time.Millisecond, "59s"},
		{time.Minute, "1m"},
		{3*time.Minute + 59*time.Second, "3m"},
		{59 * time.Minute, "59m"},
		{time.Hour, "1h"},
		{2*time.Hour + 10*time.Minute, "2h 10m"},
		{2*time.Hour + 30*time.Second, "2h"},
		{23*time.Hour + 59*time.Minute, "23h 59m"},
		{day, "1d"},
		{5 * day, "5d"},
		{5*day + 3*time.Hour + 40*time.Minute, "5d 3h"},
		{400 * day, "400d"},
	}
	for _, c := range cases {
		if got := FormatDuration(c.d); got != c.want {
			t.Errorf("FormatDuration(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func TestShortID(t *testing.T) {
	for in, want := range map[string]string{
		"0b0e5c1e-7a0f-4c2e-9d57-0d1d2a3b4c5d": "0b0e5c1e",
		"short":                                "short",
		"":                                     "",
	} {
		if got := ShortID(in); got != want {
			t.Errorf("ShortID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOverSLO(t *testing.T) {
	cases := []struct {
		state fsm.State
		in    time.Duration
		want  bool
	}{
		{fsm.Untested, 30 * time.Minute, false},
		{fsm.Untested, 30*time.Minute + time.Second, true},
		{fsm.Degraded, 12 * time.Hour, false},
		{fsm.Degraded, 12*time.Hour + time.Second, true},
		{fsm.Quarantined, time.Hour, false},
		{fsm.Quarantined, time.Hour + time.Second, true},
		{fsm.Repairing, 2 * time.Hour, false},
		{fsm.Repairing, 2*time.Hour + time.Second, true},
		{fsm.CSPRepair, 7 * day, false},
		{fsm.CSPRepair, 7*day + time.Second, true},
		{fsm.Healthy, 1000 * day, false},
		{fsm.Retired, 1000 * day, false},
		{fsm.Quarantined, -time.Hour, false}, // state_since ahead of our clock
	}
	for _, c := range cases {
		if got := OverSLO(c.state, t0.Add(-c.in), t0); got != c.want {
			t.Errorf("OverSLO(%s, %v) = %v, want %v", c.state, c.in, got, c.want)
		}
	}
	// Every state either has an SLO or is one of the two that should not.
	for _, s := range fsm.States() {
		_, ok := SLO(s)
		if want := s != fsm.Healthy && s != fsm.Retired; ok != want {
			t.Errorf("SLO(%s) defined = %v, want %v", s, ok, want)
		}
	}
}

func TestNeedsHuman(t *testing.T) {
	act := func(id string, a policy.Action, ago time.Duration) store.RepairAction {
		return store.RepairAction{ActionID: id, Action: a, CreatedAt: t0.Add(-ago)}
	}
	cases := []struct {
		name    string
		state   fsm.State
		actions []store.RepairAction
		want    bool
	}{
		{"no actions", fsm.Quarantined, nil, false},
		{"only notify", fsm.Quarantined, []store.RepairAction{act("a", policy.ActionNotify, time.Hour)}, true},
		{"notify is latest", fsm.Quarantined, []store.RepairAction{
			act("a", policy.ActionNotify, time.Hour), act("b", policy.ActionReboot, 2*time.Hour)}, true},
		{"notify is latest, unsorted input", fsm.CSPRepair, []store.RepairAction{
			act("b", policy.ActionReboot, 2*time.Hour), act("a", policy.ActionNotify, time.Hour)}, true},
		{"a newer action clears it", fsm.Repairing, []store.RepairAction{
			act("b", policy.ActionReboot, time.Minute), act("a", policy.ActionNotify, time.Hour)}, false},
		{"never notified", fsm.Repairing, []store.RepairAction{act("b", policy.ActionReboot, time.Minute)}, false},
		{"retired is never flagged", fsm.Retired, []store.RepairAction{act("a", policy.ActionNotify, time.Hour)}, false},
	}
	for _, c := range cases {
		if got := NeedsHuman(store.Machine{State: c.state}, c.actions); got != c.want {
			t.Errorf("%s: NeedsHuman = %v, want %v", c.name, got, c.want)
		}
	}
}

func machine(id, node, profile, zone string, state fsm.State, inState, heartbeat time.Duration) store.Machine {
	m := store.Machine{ID: id, NodeName: node, AcceleratorProfile: profile, Zone: zone, State: state, StateSince: t0.Add(-inState)}
	if heartbeat >= 0 {
		m.LastHeartbeat = t0.Add(-heartbeat)
	}
	return m
}

func TestBuildFleetCounts(t *testing.T) {
	machines := []store.Machine{
		machine("m1", "n1", "h100", "a", fsm.Healthy, time.Hour, time.Second),
		machine("m2", "n2", "h100", "a", fsm.Healthy, time.Hour, time.Second),
		machine("m3", "n3", "h100", "a", fsm.Quarantined, 2*time.Hour, time.Second),
		machine("m4", "n4", "h100", "b", fsm.Degraded, time.Hour, time.Second),
		machine("m5", "n4", "h100", "b", fsm.Retired, 3*day, 3*day),
		machine("m6", "n6", "fake", "a", fsm.Untested, time.Minute, -1),
	}
	f := BuildFleet(machines, map[string]bool{"m3": true}, map[string]bool{"m4": true}, "", t0)

	wantOrder := fsm.States()
	check := func(name string, p PoolCounts, want map[fsm.State]int, live int) {
		t.Helper()
		if len(p.Counts) != len(wantOrder) {
			t.Fatalf("%s: %d state columns, want all %d", name, len(p.Counts), len(wantOrder))
		}
		for i, c := range p.Counts {
			if c.State != wantOrder[i] {
				t.Errorf("%s: column %d is %s, want %s", name, i, c.State, wantOrder[i])
			}
			if c.Count != want[c.State] {
				t.Errorf("%s: %s = %d, want %d", name, c.State, c.Count, want[c.State])
			}
		}
		if p.Live != live {
			t.Errorf("%s: live = %d, want %d", name, p.Live, live)
		}
	}
	check("total", f.Total, map[fsm.State]int{fsm.Healthy: 2, fsm.Quarantined: 1, fsm.Degraded: 1, fsm.Retired: 1, fsm.Untested: 1}, 5)
	if len(f.Pools) != 3 {
		t.Fatalf("pools = %d, want 3", len(f.Pools))
	}
	// Sorted by profile, then zone.
	check("fake/a", f.Pools[0], map[fsm.State]int{fsm.Untested: 1}, 1)
	check("h100/a", f.Pools[1], map[fsm.State]int{fsm.Healthy: 2, fsm.Quarantined: 1}, 3)
	check("h100/b", f.Pools[2], map[fsm.State]int{fsm.Degraded: 1, fsm.Retired: 1}, 1)
	if f.Pools[2].Profile != "h100" || f.Pools[2].Zone != "b" {
		t.Errorf("pool 2 = %s/%s", f.Pools[2].Profile, f.Pools[2].Zone)
	}

	if len(f.Live) != 5 || len(f.Retired) != 1 || f.Retired[0].ID != "m5" {
		t.Fatalf("live = %d, retired = %+v", len(f.Live), f.Retired)
	}
	// Default sort: state order, then node name.
	var ids []string
	for _, r := range f.Live {
		ids = append(ids, r.ID)
	}
	if want := []string{"m6", "m1", "m2", "m4", "m3"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("default order = %v, want %v", ids, want)
	}
	if f.OverSLO != 1 || f.NeedsHuman != 1 {
		t.Errorf("over SLO = %d, needs human = %d, want 1 and 1", f.OverSLO, f.NeedsHuman)
	}
	byID := map[string]MachineRow{}
	for _, r := range f.Live {
		byID[r.ID] = r
	}
	if r := byID["m3"]; !r.OverSLO || !r.NeedsHuman || r.SLO != "1h" || r.InState != "2h" {
		t.Errorf("m3 = %+v", r)
	}
	if r := byID["m4"]; r.OverSLO || !r.Displaced || r.NeedsHuman {
		t.Errorf("m4 = %+v", r)
	}
	if r := byID["m6"]; r.Heartbeat != "never" || r.ShortID != "m6" {
		t.Errorf("m6 = %+v", r)
	}
	if r := byID["m1"]; r.Heartbeat != "1s" || r.SLO != "" {
		t.Errorf("m1 = %+v", r)
	}
}

func TestBuildFleetEmpty(t *testing.T) {
	f := BuildFleet(nil, nil, nil, "", t0)
	if len(f.Total.Counts) != 7 || f.Total.Live != 0 || len(f.Pools) != 0 || len(f.Live) != 0 {
		t.Errorf("empty fleet = %+v", f)
	}
}

func TestBuildFleetSort(t *testing.T) {
	machines := []store.Machine{
		machine("m1", "c", "p", "z", fsm.Healthy, 3*time.Hour, 5*time.Second),
		machine("m2", "a", "p", "z", fsm.Quarantined, time.Hour, time.Minute),
		machine("m3", "b", "p", "z", fsm.Untested, 2*time.Hour, -1),
	}
	cases := []struct {
		key, wantKey string
		want         []string
	}{
		{"state", SortState, []string{"m3", "m1", "m2"}},
		{"", SortState, []string{"m3", "m1", "m2"}},
		{"bogus", SortState, []string{"m3", "m1", "m2"}},
		{"node", SortNode, []string{"m2", "m3", "m1"}},
		{"time", SortTime, []string{"m1", "m3", "m2"}},
		{"heartbeat", SortHeartbeat, []string{"m3", "m2", "m1"}},
	}
	for _, c := range cases {
		f := BuildFleet(machines, nil, nil, c.key, t0)
		var got []string
		for _, r := range f.Live {
			got = append(got, r.ID)
		}
		if f.Sort != c.wantKey || !reflect.DeepEqual(got, c.want) {
			t.Errorf("sort %q: key %q order %v, want key %q order %v", c.key, f.Sort, got, c.wantKey, c.want)
		}
	}
}

func TestBuildBanner(t *testing.T) {
	cases := []struct {
		name string
		cs   *store.ControllerState
		want Banner
	}{
		{"never run", nil, Banner{ControllerID: "c1", NeverRun: true}},
		{"fresh", &store.ControllerState{LastHeartbeat: t0.Add(-10 * time.Second), Leader: "pod-0"},
			Banner{ControllerID: "c1", HeartbeatAge: "10s", Leader: "pod-0"}},
		{"exactly at the limit is fresh", &store.ControllerState{LastHeartbeat: t0.Add(-2 * time.Minute)},
			Banner{ControllerID: "c1", HeartbeatAge: "2m"}},
		{"stale", &store.ControllerState{LastHeartbeat: t0.Add(-2*time.Minute - time.Second)},
			Banner{ControllerID: "c1", HeartbeatAge: "2m", Stale: true}},
		{"no heartbeat recorded", &store.ControllerState{},
			Banner{ControllerID: "c1", HeartbeatAge: "never", Stale: true}},
		{"brake on", &store.ControllerState{LastHeartbeat: t0.Add(-time.Second), BrakeTrippedAt: t0.Add(-12 * time.Minute), BrakeReason: "3 of 4 quarantined"},
			Banner{ControllerID: "c1", HeartbeatAge: "1s", BrakeOn: true, BrakeReason: "3 of 4 quarantined", BrakeSince: "2026-12-10 11:48:00Z", BrakeAge: "12m"}},
		{"brake on and stale", &store.ControllerState{LastHeartbeat: t0.Add(-time.Hour), BrakeTrippedAt: t0.Add(-2 * time.Hour)},
			Banner{ControllerID: "c1", HeartbeatAge: "1h", Stale: true, BrakeOn: true, BrakeSince: "2026-12-10 10:00:00Z", BrakeAge: "2h"}},
	}
	for _, c := range cases {
		got := BuildBanner("c1", c.cs, t0)
		if got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, got, c.want)
		}
		if wantWarn := c.want.NeverRun || c.want.Stale; got.Warn() != wantWarn {
			t.Errorf("%s: Warn = %v, want %v", c.name, got.Warn(), wantWarn)
		}
	}
}

func TestBuildTimelineMergeOrder(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	d := TimelineData{
		Events: []events.Event{
			{ID: "e2", Time: t0.Add(-10 * time.Minute), Signature: "xid:79", Severity: events.Hard, DeviceID: "gpu3", BurstCount: 14, Source: events.SourceNodeMonitor, Message: "fell off the bus"},
			{ID: "e1", Time: t0.Add(-3 * time.Hour), Signature: "xid:94", Severity: events.Info, BurstCount: 1},
		},
		Transitions: []store.Transition{
			{Time: t0.Add(-9 * time.Minute), From: fsm.Quarantined, To: fsm.Repairing, RuleName: "xid-79", Actor: "controller", Reason: "rung 0"},
			{Time: t0.Add(-10 * time.Minute), From: fsm.Healthy, To: fsm.Quarantined, RuleName: "xid-79", Actor: "controller", Reason: "hard"},
		},
		Actions: []store.RepairAction{
			{ActionID: "a1", Action: policy.ActionReboot, Rung: 0, Status: store.ActionFailed, Signature: "xid:79", RuleName: "xid-79",
				CreatedAt: t0.Add(-9 * time.Minute), FinishedAt: t0.Add(-4 * time.Minute), EvidenceURI: "gs://b/e.tgz", Error: "node not Ready"},
		},
		Runs: []store.PreflightRun{
			{RunID: "r2", Trigger: store.TriggerPostRepair, StartedAt: t0.Add(-2 * time.Minute)},
			{RunID: "r1", Trigger: store.TriggerNew, SuiteVersion: "v1", StartedAt: t0.Add(-5 * day), FinishedAt: t0.Add(-5*day + 9*time.Minute), Result: store.PreflightFail},
		},
		Results: map[string][]store.PreflightResult{"r1": {
			{CheckName: "inventory", DeviceID: events.NodeLevelDevice, Passed: true},
			{CheckName: "nccl_allreduce", DeviceID: events.NodeLevelDevice, Passed: false, Value: f(310.5), Threshold: f(400), Unit: "GB/s"},
			{CheckName: "matmul_checksum", DeviceID: "gpu5", Passed: false, Details: map[string]any{"got": "ff", "expected": "fe"}},
		}},
	}
	rows := BuildTimeline(d, t0)

	type key struct{ kind, ago string }
	var got []key
	for _, r := range rows {
		got = append(got, key{r.Kind, r.Ago})
	}
	want := []key{
		{KindPreflight, "2m"},
		// Same instant: the action is listed above the transition that started it.
		{KindAction, "9m"},
		{KindTransition, "9m"},
		// Same instant: the transition is listed above the event that caused it.
		{KindTransition, "10m"},
		{KindEvent, "10m"},
		{KindEvent, "3h"},
		{KindPreflight, "5d"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order:\n got %v\nwant %v", got, want)
	}

	if r := rows[0]; r.Result != "RUNNING" || r.Trigger != "POST_REPAIR" || r.Took != "" || len(r.FailedChecks) != 0 {
		t.Errorf("running preflight row = %+v", r)
	}
	if r := rows[1]; r.Action != "reboot" || r.Status != "FAILED" || r.Rung != 0 || r.EvidenceURI != "gs://b/e.tgz" ||
		r.Error != "node not Ready" || r.Took != "5m" || r.Signature != "xid:79" || r.Rule != "xid-79" {
		t.Errorf("action row = %+v", r)
	}
	if r := rows[2]; r.From != fsm.Quarantined || r.To != fsm.Repairing || r.Rule != "xid-79" || r.Reason != "rung 0" || r.Actor != "controller" {
		t.Errorf("transition row = %+v", r)
	}
	if r := rows[4]; r.Signature != "xid:79" || r.Severity != "HARD" || r.Device != "gpu3" || r.Burst != 14 ||
		r.Message != "fell off the bus" || r.Time != "2026-12-10 11:50:00Z" {
		t.Errorf("event row = %+v", r)
	}
	wantChecks := []CheckRow{
		{Check: "nccl_allreduce", Detail: "measured 310.5 GB/s, threshold 400 GB/s"},
		{Check: "matmul_checksum", Device: "gpu5", Detail: "expected=fe, got=ff"},
	}
	if r := rows[6]; r.Result != "FAIL" || r.Took != "9m" || r.Suite != "v1" || !reflect.DeepEqual(r.FailedChecks, wantChecks) {
		t.Errorf("failed preflight row = %+v", r)
	}

	if got := BuildTimeline(TimelineData{}, t0); len(got) != 0 {
		t.Errorf("empty timeline = %v", got)
	}
}

func TestParseWindow(t *testing.T) {
	for in, want := range map[string]string{"1h": "1h", "24h": "24h", "7d": "7d", "": "24h", "90d": "24h"} {
		if got := ParseWindow(in).Key; got != want {
			t.Errorf("ParseWindow(%q) = %q, want %q", in, got, want)
		}
	}
	for _, w := range Windows() {
		if w.Span%w.Bucket != 0 {
			t.Errorf("window %s: %v is not a whole number of %v buckets", w.Key, w.Span, w.Bucket)
		}
	}
}

func TestBucketIndex(t *testing.T) {
	w := ParseWindow("24h") // 24 buckets of 1h
	cases := []struct {
		name string
		ago  time.Duration
		want int
		ok   bool
	}{
		{"now is in the last bucket", 0, 23, true},
		{"just inside the last bucket", time.Hour - time.Nanosecond, 23, true},
		{"a bucket boundary belongs to the later bucket", time.Hour, 23, true},
		{"just before that boundary", time.Hour + time.Nanosecond, 22, true},
		{"middle", 12*time.Hour + 30*time.Minute, 11, true},
		{"window start is in the first bucket", 24 * time.Hour, 0, true},
		{"before the window", 24*time.Hour + time.Nanosecond, 0, false},
		{"in the future", -time.Second, 0, false},
	}
	for _, c := range cases {
		got, ok := BucketIndex(w, t0.Add(-c.ago), t0)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: BucketIndex = %d, %v; want %d, %v", c.name, got, ok, c.want, c.ok)
		}
	}
	if got := ParseWindow("1h").Buckets(); got != 12 {
		t.Errorf("1h buckets = %d, want 12", got)
	}
	if got := ParseWindow("7d").Buckets(); got != 28 {
		t.Errorf("7d buckets = %d, want 28", got)
	}
}

func TestHeatLevel(t *testing.T) {
	cases := []struct{ count, max, want int }{
		{0, 0, 0}, {0, 10, 0}, {1, 1, 4}, {1, 100, 1}, {25, 100, 1}, {26, 100, 2},
		{50, 100, 2}, {51, 100, 3}, {76, 100, 4}, {100, 100, 4}, {1, 2, 2}, {2, 2, 4}, {3, 2, 4},
	}
	for _, c := range cases {
		if got := HeatLevel(c.count, c.max); got != c.want {
			t.Errorf("HeatLevel(%d, %d) = %d, want %d", c.count, c.max, got, c.want)
		}
	}
}

func ev(machine, sig, device string, ago time.Duration, burst int64) events.Event {
	return events.Event{MachineID: machine, Signature: events.Signature(sig), DeviceID: device, Time: t0.Add(-ago), BurstCount: burst}
}

func TestBuildSignals(t *testing.T) {
	evs := []events.Event{
		ev("m1", "xid:79", "gpu3", 30*time.Minute, 14),
		ev("m2", "xid:79", "gpu3", 40*time.Minute, 9),
		ev("m2", "xid:79", "gpu3", 5*time.Hour, 1),
		ev("m3", "xid:63", "gpu3", 2*time.Hour, 1),
		ev("m1", "xid:63", "gpu0", 90*time.Minute, 1),
		ev("m1", "host:config_drift", "", 3*time.Hour, 1),
		ev("m1", "nic:link_down", "nic0", 3*time.Hour, 2),
		ev("m4", "xid:31", "gpu11", 3*time.Hour, 1),
		ev("m9", "xid:79", "gpu3", 25*time.Hour, 1), // outside the window
	}
	hosts := []SignalHost{
		{Machine: store.Machine{ID: "m1", NodeName: "node-a", State: fsm.Quarantined}, GPUs: 8},
		{Machine: store.Machine{ID: "m2", NodeName: "node-b", State: fsm.Healthy}, GPUs: 8},
		{Machine: store.Machine{ID: "m3", State: fsm.Healthy}, GPUs: 1},                     // no node name; one GPU
		{Machine: store.Machine{ID: "m5", NodeName: "node-e", State: fsm.Healthy}, GPUs: 8}, // quiet
		{Machine: store.Machine{ID: "m9", NodeName: "node-z", State: fsm.Retired}, GPUs: 8}, // retired, nothing in the window
		{Machine: store.Machine{ID: "m4", NodeName: "node-d", State: fsm.Retired}, GPUs: 8}, // retired, with an event
	}
	s := BuildSignals(evs, hosts, ParseWindow("24h"), t0)

	if s.Events != 8 {
		t.Errorf("events = %d, want 8", s.Events)
	}
	wantTop := []SignatureCount{
		{Signature: "xid:79", Events: 3, RawSignals: 24, Machines: 2, LastAgo: "30m", Percent: 100},
		{Signature: "xid:63", Events: 2, RawSignals: 2, Machines: 2, LastAgo: "1h 30m", Percent: 66},
		{Signature: "host:config_drift", Events: 1, RawSignals: 1, Machines: 1, LastAgo: "3h", Percent: 33},
		{Signature: "nic:link_down", Events: 1, RawSignals: 2, Machines: 1, LastAgo: "3h", Percent: 33},
		{Signature: "xid:31", Events: 1, RawSignals: 1, Machines: 1, LastAgo: "3h", Percent: 33},
	}
	if !reflect.DeepEqual(s.Top, wantTop) {
		t.Errorf("top:\n got %+v\nwant %+v", s.Top, wantTop)
	}

	// Heatmap: one row per top signature, in the same order, 24 columns.
	if len(s.Heat) != len(wantTop) || len(s.Columns) != 24 {
		t.Fatalf("heat rows = %d, columns = %d", len(s.Heat), len(s.Columns))
	}
	xid79 := s.Heat[0]
	if xid79.Signature != "xid:79" || len(xid79.Cells) != 24 {
		t.Fatalf("heat row 0 = %+v", xid79)
	}
	for i, c := range xid79.Cells {
		want := map[int]int{23: 2, 19: 1}[i] // 30m and 40m ago; 5h ago
		if c.Count != want {
			t.Errorf("xid:79 bucket %d = %d, want %d", i, c.Count, want)
		}
	}
	if xid79.Cells[23].Level != HeatLevels || xid79.Cells[19].Level != 2 || xid79.Cells[0].Level != 0 {
		t.Errorf("xid:79 levels = %d, %d, %d", xid79.Cells[23].Level, xid79.Cells[19].Level, xid79.Cells[0].Level)
	}
	if got := xid79.Cells[23].Title; got != "xid:79: 2 between 1h and 0s ago" {
		t.Errorf("cell title = %q", got)
	}
	if s.Columns[0] != "1d" || s.Columns[1] != "" || s.Columns[4] != "20h" {
		t.Errorf("columns = %q", s.Columns)
	}

	// Hot spots: gpu0..gpu7 always, plus any higher index that saw events.
	wantSlots := []HotSpot{
		{Device: "gpu0", Events: 1, Machines: 1, Percent: 25},
		{Device: "gpu1"}, {Device: "gpu2"},
		{Device: "gpu3", Events: 4, Machines: 3, Hot: true, Percent: 100},
		{Device: "gpu4"}, {Device: "gpu5"}, {Device: "gpu6"}, {Device: "gpu7"},
		{Device: "gpu11", Events: 1, Machines: 1, Percent: 25},
	}
	if !reflect.DeepEqual(s.HotSpots, wantSlots) {
		t.Errorf("hot spots:\n got %+v\nwant %+v", s.HotSpots, wantSlots)
	}

	// The GPU grid: a row per host, most events first then by name; a
	// retired machine only when it has events; a cell per hot-spot column.
	var rows []string
	for _, h := range s.Hosts {
		line := fmt.Sprintf("%s %s %d:", h.Name, h.State, h.Events)
		if len(h.Cells) != len(wantSlots) {
			t.Fatalf("%s has %d cells, want %d", h.Name, len(h.Cells), len(wantSlots))
		}
		for _, c := range h.Cells {
			switch {
			case !c.Present:
				line += " -"
			default:
				line += fmt.Sprintf(" %d/%d", c.Count, c.Level)
			}
		}
		rows = append(rows, line)
	}
	wantRows := []string{
		"node-a QUARANTINED 2: 1/2 0/0 0/0 1/2 0/0 0/0 0/0 0/0 -",
		"node-b HEALTHY 2: 0/0 0/0 0/0 2/4 0/0 0/0 0/0 0/0 -",
		ShortID("m3") + " HEALTHY 1: 0/0 - - 1/2 - - - - -", // gpu3 has an event though one GPU is registered
		"node-d RETIRED 1: 0/0 0/0 0/0 0/0 0/0 0/0 0/0 0/0 1/2",
		"node-e HEALTHY 0: 0/0 0/0 0/0 0/0 0/0 0/0 0/0 0/0 -",
	}
	if !reflect.DeepEqual(rows, wantRows) {
		t.Errorf("gpu grid:\n got %q\nwant %q", rows, wantRows)
	}
	if got := s.Hosts[1].Cells[3].Title; got != "node-b gpu3: 2 events in the last 24h" {
		t.Errorf("cell title = %q", got)
	}
	if s.Hosts[0].URL != "/machines/m1" {
		t.Errorf("url = %q", s.Hosts[0].URL)
	}
}

func TestGPUCount(t *testing.T) {
	n := GPUCount([]store.Device{{DeviceID: "gpu0"}, {DeviceID: "gpu1"}, {DeviceID: "nic0"}, {DeviceID: "nvswitch0"}})
	if n != 2 {
		t.Errorf("GPUCount = %d, want 2", n)
	}
}

func TestBuildSignalsEmptyAndLimit(t *testing.T) {
	s := BuildSignals(nil, nil, ParseWindow("1h"), t0)
	if s.Events != 0 || len(s.Top) != 0 || len(s.Heat) != 0 || len(s.HotSpots) != GPUSlots || len(s.Columns) != 12 {
		t.Errorf("empty signals = %+v", s)
	}
	for _, h := range s.HotSpots {
		if h.Events != 0 || h.Hot {
			t.Errorf("empty hot spot = %+v", h)
		}
	}

	var evs []events.Event
	for i := 0; i < TopSignatures+3; i++ {
		evs = append(evs, ev("m1", "host:sig_"+string(rune('a'+i)), "", time.Minute, 1))
	}
	s = BuildSignals(evs, nil, ParseWindow("1h"), t0)
	if len(s.Top) != TopSignatures || len(s.Heat) != TopSignatures || s.Events != TopSignatures+3 {
		t.Errorf("top = %d, heat = %d, events = %d", len(s.Top), len(s.Heat), s.Events)
	}
	if s.Top[0].Signature != "host:sig_a" {
		t.Errorf("ties should sort by name; first = %s", s.Top[0].Signature)
	}
}

func TestBuildCases(t *testing.T) {
	machines := map[string]store.Machine{"m1": {ID: "m1", NodeName: "gpu-node-1"}}
	cases := []store.CspCase{
		{CaseID: "c-new", MachineID: "m1", CSP: "mock", CSPCaseRef: "op-2", FaultReason: "CHIP_ERROR", Status: store.CaseOpen,
			OpenedAt: t0.Add(-time.Hour), UpdatedAt: t0.Add(-time.Hour)},
		{CaseID: "c-old", MachineID: "m1", FaultReason: "UNRECOVERABLE_GPU_ERROR", Status: store.CaseInRepair,
			OpenedAt: t0.Add(-3 * day), UpdatedAt: t0.Add(-time.Minute), EvidenceURI: "gs://b/x"},
		{CaseID: "c-done", MachineID: "gone", FaultReason: "PERFORMANCE", Status: store.CaseResolved,
			OpenedAt: t0.Add(-10 * day), UpdatedAt: t0.Add(-8 * day), ResolvedAt: t0.Add(-8 * day), Resolution: "host replaced"},
		{CaseID: "c-rej", MachineID: "m1", FaultReason: "PERFORMANCE", Status: store.CaseRejected,
			OpenedAt: t0.Add(-2 * day), UpdatedAt: t0.Add(-2*day + 5*time.Hour)},
	}
	got := BuildCases(cases, machines, t0)
	if len(got.Open) != 2 || got.Open[0].CaseID != "c-old" || got.Open[1].CaseID != "c-new" {
		t.Fatalf("open = %+v", got.Open)
	}
	if r := got.Open[0]; r.Age != "3d" || !r.Open || r.NodeName != "gpu-node-1" || r.Status != "IN_REPAIR" ||
		r.Reason != "UNRECOVERABLE_GPU_ERROR" || r.UpdatedAgo != "1m" || r.EvidenceURI != "gs://b/x" {
		t.Errorf("oldest open case = %+v", r)
	}
	if len(got.Recent) != 2 || got.Recent[0].CaseID != "c-rej" || got.Recent[1].CaseID != "c-done" {
		t.Fatalf("recent = %+v", got.Recent)
	}
	// A closed case shows how long it took. With no resolved-at, the last
	// update stands in.
	if r := got.Recent[0]; r.Age != "5h" || r.Open {
		t.Errorf("rejected case = %+v", r)
	}
	if r := got.Recent[1]; r.Age != "2d" || r.NodeName != "" || r.MachineShort != "gone" || r.Resolution != "host replaced" {
		t.Errorf("resolved case = %+v", r)
	}

	var many []store.CspCase
	for i := 0; i < RecentCasesLimit+5; i++ {
		many = append(many, store.CspCase{CaseID: ShortID("c") + string(rune('A'+i)), Status: store.CaseResolved, OpenedAt: t0.Add(-time.Duration(i) * time.Hour)})
	}
	if got := BuildCases(many, nil, t0); len(got.Recent) != RecentCasesLimit || len(got.Open) != 0 {
		t.Errorf("recent = %d, want the limit %d", len(got.Recent), RecentCasesLimit)
	}
}

func TestBuildMachine(t *testing.T) {
	m := machine("0b0e5c1e-7a0f-4c2e-9d57-0d1d2a3b4c5d", "gpu-node-1", "h100", "a", fsm.Quarantined, 90*time.Minute, 5*time.Second)
	m.HostSerial, m.CSP, m.CSPInstanceID = "SER1", "mock", "inst-1"
	notify := []store.RepairAction{{ActionID: "a", Action: policy.ActionNotify, CreatedAt: t0.Add(-time.Hour)}}
	cases := []struct {
		name          string
		att           *store.Attachment
		displaced     bool
		wantAttached  bool
		wantDisplaced bool
	}{
		{"attached", &store.Attachment{NodeName: "gpu-node-1", MachineID: m.ID}, false, true, false},
		{"node has no attachment", nil, false, false, false},
		{"node now runs other hardware", &store.Attachment{NodeName: "gpu-node-1", MachineID: "other"}, true, false, true},
	}
	for _, c := range cases {
		v := BuildMachine(MachineData{
			Machine: m, Attachment: c.att, Displaced: c.displaced,
			Devices:  []store.Device{{DeviceID: "gpu0", Kind: events.DeviceGPU, Serial: "S0", LastSeen: t0.Add(-time.Minute)}},
			Timeline: TimelineData{Actions: notify},
			Cases:    []store.CspCase{{CaseID: "c1", MachineID: m.ID, Status: store.CaseOpen, OpenedAt: t0.Add(-time.Hour)}},
		}, t0)
		if v.Attached != c.wantAttached || v.Displaced != c.wantDisplaced {
			t.Errorf("%s: attached = %v, displaced = %v", c.name, v.Attached, v.Displaced)
		}
		if !v.NeedsHuman || !v.OverSLO || v.InState != "1h 30m" || v.ShortID != "0b0e5c1e" || v.HostSerial != "SER1" {
			t.Errorf("%s: view = %+v", c.name, v.MachineRow)
		}
		if len(v.Devices) != 1 || v.Devices[0].LastSeen != "1m" || len(v.Timeline) != 1 || len(v.Cases) != 1 || v.Cases[0].NodeName != "gpu-node-1" {
			t.Errorf("%s: devices %+v timeline %d cases %+v", c.name, v.Devices, len(v.Timeline), v.Cases)
		}
	}
}
