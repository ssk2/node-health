package nvidia

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
)

func TestParseRecord(t *testing.T) {
	tests := []struct {
		rec  string
		want Record
		ok   bool
	}{
		{"4,1532,1205433481293,-;NVRM: Xid (PCI:0000:3b:00): 79, GPU has fallen off the bus.\n SUBSYSTEM=pci\n DEVICE=+pci:0000:3b:00.0\n",
			Record{4, 1532, 1205433481293 * time.Microsecond, "NVRM: Xid (PCI:0000:3b:00): 79, GPU has fallen off the bus."}, true},
		{"6,0,0,-;Linux version 6.6.56+\n", Record{6, 0, 0, "Linux version 6.6.56+"}, true},
		// Newer kernels add fields before the semicolon.
		{"6,339,5140900,-,caller=T1;a; b\n", Record{6, 339, 5140900 * time.Microsecond, "a; b"}, true},
		{"no header here\n", Record{}, false},
		{"x,y,z,-;text\n", Record{}, false},
		{"", Record{}, false},
	}
	for _, tc := range tests {
		got, ok := ParseRecord(tc.rec)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseRecord(%q) = %+v, %v; want %+v, %v", tc.rec, got, ok, tc.want, tc.ok)
		}
	}
}

// runDetector runs a detector in the background until stop is called.
func runDetector(t *testing.T, d profile.Detector, c *collector) (stop func() error) {
	t.Helper()
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- d.Run(cctx, c.emit) }()
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("the detector did not stop")
			return nil
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestKmsgDetector(t *testing.T) {
	e := newTestEnv(t)
	e.register(t)
	// What is already in the log when the detector starts is not replayed.
	e.kmsg.old = []string{"4,7,100,-;NVRM: Xid (PCI:0000:18:00): 79, GPU has fallen off the bus.\n"}
	p := Profile{Sys: e.sys}
	d := p.Detectors()[0]
	if d.Name() != DetectorKmsg {
		t.Fatalf("first detector is %s", d.Name())
	}
	c := &collector{}
	stop := runDetector(t, d, c)
	waitFor(t, "the detector to open the log", func() bool { e.kmsg.mu.Lock(); defer e.kmsg.mu.Unlock(); return e.kmsg.opens == 1 })

	recs := kmsgFixture(t)
	for i, r := range recs {
		e.kmsg.feed(r)
		if i == 9 {
			// The reader fell behind: the kernel says so, and reading goes on.
			e.kmsg.feed(ErrKmsgOverrun)
		}
	}
	waitFor(t, "the records to be read", func() bool { return e.kmsg.pending() == 0 })
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}

	type want struct {
		sig, dev string
		sev      events.Severity
		xid      int64
	}
	wants := []want{
		{"xid:79", "gpu2", events.Hard, 79},
		{"xid:63", "gpu4", events.Soft, 63},
		{"xid:31", "gpu3", events.Info, 31},
		{"xid:45", "gpu3", events.Info, 45},
		{"xid:154", "gpu2", events.Hard, 154}, // Node Reboot Required
		{"xid:79", "", events.Hard, 79},       // not a registered GPU
	}
	got := c.all()
	if len(got) != len(wants) {
		t.Fatalf("%d events, want %d: %v", len(got), len(wants), c.take())
	}
	for i, w := range wants {
		ev := got[i]
		if string(ev.Signature) != w.sig || ev.DeviceID != w.dev || ev.Severity != w.sev || ev.Xid == nil || *ev.Xid != w.xid {
			t.Errorf("event %d = %s on %q %s, want %+v", i, ev.Signature, ev.DeviceID, ev.Severity, w)
		}
		if ev.BurstCount != 1 || !ev.Time.Equal(testNow) || ev.Message == "" || ev.Attributes["pci_bus_id"] == "" {
			t.Errorf("event %d is incomplete: %+v", i, ev)
		}
		// node-monitor fills in the rest; with that it must validate.
		ev.MachineID, ev.ID, ev.Source = "m", "e", events.SourceNodeMonitor
		if err := ev.Validate(); err != nil {
			t.Errorf("event %d: %v", i, err)
		}
	}
	first := got[0]
	if first.Message != "GPU has fallen off the bus." || first.Attributes["kmsg_seq"] != int64(1532) || first.Attributes["pid"] != nil {
		t.Errorf("first event = %+v", first)
	}
	if got[2].Attributes["pid"] != int64(2345) || got[2].Attributes["process"] != "python3" {
		t.Errorf("xid 31 attributes = %v", got[2].Attributes)
	}
	if got[4].Attributes["recovery_action"] != "Node Reboot Required" {
		t.Errorf("xid 154 attributes = %v", got[4].Attributes)
	}
	// Xid 45 is a follow-on; nothing else is.
	if !p.FollowOn(got[3]) || p.FollowOn(got[0]) || p.FollowOn(events.Event{}) {
		t.Error("FollowOn should be true for Xid 45 only")
	}
}

func TestKmsgDetectorCannotStart(t *testing.T) {
	e := newTestEnv(t)
	e.kmsg.openErr = errors.New("open /dev/kmsg: operation not permitted")
	err := (&KmsgDetector{sys: e.sys}).Run(ctx, func(events.Event) {})
	if err == nil || !strings.Contains(err.Error(), "kmsg detector cannot start") || !strings.Contains(err.Error(), "not permitted") {
		t.Errorf("err = %v", err)
	}
	if errors.Is(err, profile.ErrNotImplemented) {
		t.Error("a detector that cannot start is not a stub")
	}
	// A read error ends the run with the error, so the engine restarts it.
	e2 := newTestEnv(t)
	e2.kmsg.feed(errors.New("read /dev/kmsg: input/output error"))
	if err := (&KmsgDetector{sys: e2.sys}).Run(ctx, func(events.Event) {}); err == nil || !strings.Contains(err.Error(), "input/output") {
		t.Errorf("err = %v", err)
	}
}

// An Xid line written to /dev/kmsg from userspace is what
// hack/gke-inject-xid.sh produces on a real node. The record below is one
// read back from the GKE H100 node after the script ran: the kernel filed it
// under facility user (priority 12 = 1*8 + 4), which the driver's own lines
// never have. The detector acts on it and marks the event.
func TestKmsgDetectorMarksUserspaceRecords(t *testing.T) {
	e := newTestEnv(t)
	e.register(t)
	c := &collector{}
	stop := runDetector(t, &KmsgDetector{sys: e.sys}, c)
	waitFor(t, "the detector to open the log", func() bool { e.kmsg.mu.Lock(); defer e.kmsg.mu.Unlock(); return e.kmsg.opens == 1 })
	e.kmsg.feed("12,1317,2718281828,-;NVRM: Xid (PCI:0000:3b:00): 79, pid='<unknown>', name=<unknown>, GPU has fallen off the bus.\n")
	e.kmsg.feed("4,1318,2718281900,-;NVRM: Xid (PCI:0000:3b:00): 79, pid='<unknown>', name=<unknown>, GPU has fallen off the bus.\n")
	waitFor(t, "the records to be read", func() bool { return e.kmsg.pending() == 0 })
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := c.all()
	if len(got) != 2 {
		t.Fatalf("%d events, want 2", len(got))
	}
	for _, ev := range got {
		if ev.Signature != "xid:79" || ev.Severity != events.Hard || ev.DeviceID != "gpu2" {
			t.Errorf("event = %+v", ev)
		}
	}
	if got[0].Attributes[AttrKmsgOrigin] != KmsgOriginUserspace {
		t.Errorf("the userspace record's event is not marked: %v", got[0].Attributes)
	}
	if _, marked := got[1].Attributes[AttrKmsgOrigin]; marked {
		t.Errorf("the kernel's own record is marked as userspace: %v", got[1].Attributes)
	}
}

func TestRecordFromKernel(t *testing.T) {
	for prio, want := range map[int]bool{0: true, 3: true, 4: true, 7: true, 8: false, 12: false, 14: false, 30: false} {
		if got := (Record{Priority: prio}).FromKernel(); got != want {
			t.Errorf("priority %d: FromKernel = %v, want %v", prio, got, want)
		}
	}
}
