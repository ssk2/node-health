package monitor

import (
	"reflect"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// sig builds a raw signal as a detector emits it.
func sig(xid int64, device string, sev events.Severity, msg string) events.Event {
	return events.Event{
		MachineID:  "m1",
		Signature:  events.XidSignature(xid),
		Severity:   sev,
		DeviceID:   device,
		Xid:        &xid,
		BurstCount: 1,
		Message:    msg,
	}
}

// isXid45 is the follow-on rule the fake and NVIDIA profiles supply.
func isXid45(e events.Event) bool { return e.Xid != nil && *e.Xid == 45 }

func TestDedupe(t *testing.T) {
	const window = 30 * time.Second
	type arrival struct {
		at time.Duration // offset from t0, also the event time
		ev events.Event
	}
	type want struct {
		signature events.Signature
		device    string
		count     int64
		at        time.Duration // event time, offset from t0
		message   string
		severity  events.Severity
		followOn  map[string]any
	}
	tests := []struct {
		name     string
		arrivals []arrival
		// flushAt is when flush is called; everything is expected out by
		// then unless stillOpen says otherwise.
		flushAt   time.Duration
		want      []want
		stillOpen int
	}{
		{
			name:     "a single signal is one event with count 1",
			arrivals: []arrival{{0, sig(79, "gpu3", events.Hard, "fell off")}},
			flushAt:  window,
			want:     []want{{"xid:79", "gpu3", 1, 0, "fell off", events.Hard, nil}},
		},
		{
			name: "a burst on one GPU is one event with the raw count",
			arrivals: []arrival{
				{0, sig(79, "gpu3", events.Hard, "first")},
				{time.Second, sig(79, "gpu3", events.Hard, "second")},
				{2 * time.Second, sig(79, "gpu3", events.Hard, "third")},
				{29 * time.Second, sig(79, "gpu3", events.Hard, "fourth")},
			},
			flushAt: window,
			want:    []want{{"xid:79", "gpu3", 4, 0, "first", events.Hard, nil}},
		},
		{
			name: "nothing is released before the window closes",
			arrivals: []arrival{
				{0, sig(79, "gpu3", events.Hard, "first")},
				{time.Second, sig(79, "gpu3", events.Hard, "second")},
			},
			flushAt:   window - time.Nanosecond,
			stillOpen: 1,
		},
		{
			name: "the same Xid on two GPUs is two events",
			arrivals: []arrival{
				{0, sig(79, "gpu3", events.Hard, "a")},
				{time.Second, sig(79, "gpu4", events.Hard, "b")},
				{2 * time.Second, sig(79, "gpu3", events.Hard, "c")},
			},
			flushAt: window + time.Second,
			want: []want{
				{"xid:79", "gpu3", 2, 0, "a", events.Hard, nil},
				{"xid:79", "gpu4", 1, time.Second, "b", events.Hard, nil},
			},
		},
		{
			name: "two Xids on one GPU are two events",
			arrivals: []arrival{
				{0, sig(48, "gpu0", events.Hard, "dbe")},
				{time.Second, sig(63, "gpu0", events.Soft, "remap")},
				{2 * time.Second, sig(63, "gpu0", events.Soft, "remap again")},
			},
			flushAt: window + time.Second,
			want: []want{
				{"xid:48", "gpu0", 1, 0, "dbe", events.Hard, nil},
				{"xid:63", "gpu0", 2, time.Second, "remap", events.Soft, nil},
			},
		},
		{
			name: "a signal after the window closes starts a new event",
			arrivals: []arrival{
				{0, sig(79, "gpu3", events.Hard, "first")},
				{window, sig(79, "gpu3", events.Hard, "later")},
			},
			flushAt: 2 * window,
			want: []want{
				{"xid:79", "gpu3", 1, 0, "first", events.Hard, nil},
				{"xid:79", "gpu3", 1, window, "later", events.Hard, nil},
			},
		},
		{
			name: "the window runs from the first signal, not the latest",
			arrivals: []arrival{
				{0, sig(79, "gpu3", events.Hard, "first")},
				{20 * time.Second, sig(79, "gpu3", events.Hard, "second")},
				{40 * time.Second, sig(79, "gpu3", events.Hard, "third")},
			},
			flushAt: 40 * time.Second,
			want:    []want{{"xid:79", "gpu3", 2, 0, "first", events.Hard, nil}},
			// "third" opened a new window at 40s.
			stillOpen: 1,
		},
		{
			name: "Xid 45 folds into the event before it on the same GPU",
			arrivals: []arrival{
				{0, sig(13, "gpu7", events.Info, "engine exception")},
				{time.Second, sig(45, "gpu7", events.Info, "cleanup")},
				{2 * time.Second, sig(45, "gpu7", events.Info, "cleanup")},
			},
			flushAt: window,
			want: []want{{"xid:13", "gpu7", 1, 0, "engine exception", events.Info,
				map[string]any{"xid:45": int64(2)}}},
		},
		{
			name: "Xid 45 folds into the most recent of several events on the GPU",
			arrivals: []arrival{
				{0, sig(13, "gpu7", events.Info, "engine exception")},
				{time.Second, sig(31, "gpu7", events.Info, "page fault")},
				{2 * time.Second, sig(45, "gpu7", events.Info, "cleanup")},
			},
			flushAt: window + time.Second,
			want: []want{
				{"xid:13", "gpu7", 1, 0, "engine exception", events.Info, nil},
				{"xid:31", "gpu7", 1, time.Second, "page fault", events.Info, map[string]any{"xid:45": int64(1)}},
			},
		},
		{
			name: "Xid 45 does not fold into another GPU's event",
			arrivals: []arrival{
				{0, sig(13, "gpu6", events.Info, "engine exception")},
				{time.Second, sig(45, "gpu7", events.Info, "cleanup")},
				{2 * time.Second, sig(45, "gpu7", events.Info, "cleanup")},
			},
			flushAt: window + time.Second,
			want: []want{
				{"xid:13", "gpu6", 1, 0, "engine exception", events.Info, nil},
				{"xid:45", "gpu7", 2, time.Second, "cleanup", events.Info, nil},
			},
		},
		{
			name: "Xid 45 with nothing before it in the window stands alone",
			arrivals: []arrival{
				{0, sig(13, "gpu7", events.Info, "engine exception")},
				{window + time.Second, sig(45, "gpu7", events.Info, "cleanup")},
			},
			flushAt: 3 * window,
			want: []want{
				{"xid:13", "gpu7", 1, 0, "engine exception", events.Info, nil},
				{"xid:45", "gpu7", 1, window + time.Second, "cleanup", events.Info, nil},
			},
		},
		{
			name: "the highest severity in a burst wins",
			arrivals: []arrival{
				{0, sig(154, "gpu1", events.Info, "none")},
				{time.Second, sig(154, "gpu1", events.Hard, "reboot required")},
				{2 * time.Second, sig(154, "gpu1", events.Soft, "drain")},
			},
			flushAt: window,
			want:    []want{{"xid:154", "gpu1", 3, 0, "none", events.Hard, nil}},
		},
		{
			name: "node-level signals with no device merge together",
			arrivals: []arrival{
				{0, events.Event{MachineID: "m1", Signature: "host:mce_uncorrected", Severity: events.Hard, BurstCount: 1, Message: "mce"}},
				{time.Second, events.Event{MachineID: "m1", Signature: "host:mce_uncorrected", Severity: events.Hard, Message: "mce"}},
			},
			flushAt: window,
			want:    []want{{"host:mce_uncorrected", "", 2, 0, "mce", events.Hard, nil}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := newDeduper(window, isXid45)
			var got []events.Event
			for _, a := range tc.arrivals {
				now := t0.Add(a.at)
				// The engine flushes on every tick; do the same so closed
				// windows are released in order.
				if a.at < tc.flushAt {
					got = append(got, d.flush(now)...)
				}
				a.ev.Time = now
				d.add(a.ev, now)
			}
			got = append(got, d.flush(t0.Add(tc.flushAt))...)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d events, want %d: %+v", len(got), len(tc.want), got)
			}
			for i, w := range tc.want {
				g := got[i]
				if g.Signature != w.signature || g.DeviceID != w.device || g.BurstCount != w.count ||
					!g.Time.Equal(t0.Add(w.at)) || g.Message != w.message || g.Severity != w.severity {
					t.Errorf("event %d = %+v, want %+v", i, g, w)
				}
				var fo map[string]any
				if g.Attributes != nil {
					fo, _ = g.Attributes[AttrFollowOn].(map[string]any)
				}
				if !reflect.DeepEqual(fo, w.followOn) {
					t.Errorf("event %d: follow-ons = %v, want %v", i, fo, w.followOn)
				}
			}
			if d.pending() != tc.stillOpen {
				t.Errorf("%d events still open, want %d", d.pending(), tc.stillOpen)
			}
			rest := d.flushAll()
			if len(rest) != tc.stillOpen || d.pending() != 0 {
				t.Errorf("flushAll returned %d, left %d open", len(rest), d.pending())
			}
		})
	}
}

func TestDedupeKeepsEarliestEventTime(t *testing.T) {
	d := newDeduper(30*time.Second, nil)
	late := sig(79, "gpu0", events.Hard, "read first")
	late.Time = t0.Add(5 * time.Second)
	early := sig(79, "gpu0", events.Hard, "read second, happened first")
	early.Time = t0
	d.add(late, t0.Add(10*time.Second))
	d.add(early, t0.Add(11*time.Second))
	got := d.flushAll()
	if len(got) != 1 || !got[0].Time.Equal(t0) || got[0].Message != "read first" || got[0].BurstCount != 2 {
		t.Errorf("got %+v, want one event at the earliest time with the first message", got)
	}
}

func TestDedupeSeparatesMachines(t *testing.T) {
	d := newDeduper(30*time.Second, isXid45)
	a := sig(79, "gpu0", events.Hard, "old hardware")
	b := sig(79, "gpu0", events.Hard, "new hardware")
	b.MachineID = "m2"
	c := sig(45, "gpu0", events.Info, "cleanup")
	c.MachineID = "m2"
	d.add(a, t0)
	d.add(b, t0)
	d.add(c, t0)
	got := d.flushAll()
	if len(got) != 2 || got[0].MachineID != "m1" || got[1].MachineID != "m2" {
		t.Fatalf("got %+v, want one event per machine", got)
	}
	if got[0].Attributes[AttrFollowOn] != nil || got[1].Attributes[AttrFollowOn] == nil {
		t.Errorf("the follow-on was folded into the wrong machine's event: %+v", got)
	}
}

func TestDedupeDoesNotChangeTheDetectorsMap(t *testing.T) {
	d := newDeduper(30*time.Second, isXid45)
	parent := sig(13, "gpu0", events.Info, "x")
	attrs := map[string]any{"pid": int64(1)}
	parent.Attributes = attrs
	d.add(parent, t0)
	d.add(sig(45, "gpu0", events.Info, "cleanup"), t0)
	if len(attrs) != 1 {
		t.Errorf("the detector's attribute map was modified: %v", attrs)
	}
	if got := d.flushAll(); got[0].Attributes["pid"] != int64(1) {
		t.Errorf("attributes lost: %v", got[0].Attributes)
	}
}
