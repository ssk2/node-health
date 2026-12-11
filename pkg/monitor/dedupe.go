// Package monitor is the node-monitor engine: it registers the machine it
// runs on, runs the accelerator profile's detectors, merges bursts of raw
// signals into events and writes them to the store in batches, with a
// heartbeat alongside.
//
// It only observes and reports. It takes a store.NodeWriter, which cannot
// change the state of a machine, and it only ever reads from Kubernetes.
// Accelerator-specific knowledge stays in the profile: the engine never
// looks at an Xid number.
package monitor

import (
	"time"

	"github.com/ssk2/node-health/pkg/events"
)

// AttrFollowOn is the attribute on an event that holds the follow-on signals
// folded into it: a map of signature to count, e.g. {"xid:45": 2}.
const AttrFollowOn = "follow_on"

// burstKey identifies what gets merged: the same fault on the same device of
// the same machine.
type burstKey struct {
	machineID string
	signature events.Signature
	deviceID  string
}

// burst is an event still open for merging.
type burst struct {
	key    burstKey
	ev     events.Event
	opened time.Time // arrival of the first signal
	last   time.Time // arrival of the latest signal, folded ones included
}

// deduper merges a burst of raw signals into one event.
//
// The first signal for a (machine, signature, device) opens a window. Every
// further one that arrives inside it adds to the event's BurstCount instead
// of making a new event. A follow-on signal (Xid 45, as the profile defines
// it) is folded into the event that preceded it on the same device. The
// event is released when its window closes, carrying the earliest time, the
// first message and the highest severity seen.
//
// Windows are measured in arrival time, not event time, so a backlog read
// after a restart is still merged and still flushed.
type deduper struct {
	window   time.Duration
	followOn func(events.Event) bool
	open     []*burst // in order of opening
}

func newDeduper(window time.Duration, followOn func(events.Event) bool) *deduper {
	if followOn == nil {
		followOn = func(events.Event) bool { return false }
	}
	return &deduper{window: window, followOn: followOn}
}

func (d *deduper) closed(b *burst, now time.Time) bool {
	return !now.Before(b.opened.Add(d.window))
}

// add takes one raw signal that arrived at now.
func (d *deduper) add(ev events.Event, now time.Time) {
	n := ev.BurstCount
	if n < 1 {
		n = 1
	}
	if d.followOn(ev) && d.fold(ev, n, now) {
		return
	}
	key := burstKey{ev.MachineID, ev.Signature, ev.DeviceID}
	for _, b := range d.open {
		if b.key != key || d.closed(b, now) {
			continue
		}
		b.ev.BurstCount += n
		b.last = now
		if !ev.Time.IsZero() && ev.Time.Before(b.ev.Time) {
			b.ev.Time = ev.Time
		}
		if ev.Severity.Rank() > b.ev.Severity.Rank() {
			b.ev.Severity = ev.Severity
		}
		return
	}
	ev.BurstCount = n
	d.open = append(d.open, &burst{key: key, ev: ev, opened: now, last: now})
}

// fold attaches a follow-on signal to the most recent open event on the same
// device. It returns false if there is none, and the signal then stands as
// an event of its own.
func (d *deduper) fold(ev events.Event, n int64, now time.Time) bool {
	if ev.DeviceID == "" {
		return false
	}
	var parent *burst
	for _, b := range d.open {
		if b.key.machineID != ev.MachineID || b.key.deviceID != ev.DeviceID || d.closed(b, now) {
			continue
		}
		if b.key.signature == ev.Signature {
			continue // a burst of follow-ons is not its own parent
		}
		if parent == nil || !b.last.Before(parent.last) {
			parent = b
		}
	}
	if parent == nil {
		return false
	}
	// Copy the attributes: the map the detector handed over is not ours.
	attrs := make(map[string]any, len(parent.ev.Attributes)+1)
	for k, v := range parent.ev.Attributes {
		attrs[k] = v
	}
	folded := map[string]any{}
	if old, ok := attrs[AttrFollowOn].(map[string]any); ok {
		for k, v := range old {
			folded[k] = v
		}
	}
	prev, _ := folded[string(ev.Signature)].(int64)
	folded[string(ev.Signature)] = prev + n
	attrs[AttrFollowOn] = folded
	parent.ev.Attributes = attrs
	parent.last = now
	return true
}

// flush returns the events whose window has closed by now, oldest first.
func (d *deduper) flush(now time.Time) []events.Event {
	var out []events.Event
	keep := d.open[:0]
	for _, b := range d.open {
		if d.closed(b, now) {
			out = append(out, b.ev)
		} else {
			keep = append(keep, b)
		}
	}
	for i := len(keep); i < len(d.open); i++ {
		d.open[i] = nil
	}
	d.open = keep
	return out
}

// flushAll returns every open event, for shutdown or a change of machine.
func (d *deduper) flushAll() []events.Event {
	out := make([]events.Event, 0, len(d.open))
	for _, b := range d.open {
		out = append(out, b.ev)
	}
	d.open = nil
	return out
}

// pending is the number of events still open.
func (d *deduper) pending() int { return len(d.open) }
