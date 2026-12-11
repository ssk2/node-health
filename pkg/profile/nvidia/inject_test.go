package nvidia

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ssk2/node-health/pkg/events"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func appendTo(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

// startInject runs the detector on a file and returns once it has taken
// its starting position.
func startInject(t *testing.T, e *testEnv, path string) (*collector, func() error) {
	t.Helper()
	logs := &syncBuffer{}
	e.sys.Log = slog.New(slog.NewTextHandler(logs, nil))
	e.sys.XidInjectFile = path
	c := &collector{}
	stop := runDetector(t, &XidInjectDetector{sys: e.sys}, c)
	waitFor(t, "the detector to start", func() bool { return strings.Contains(logs.String(), "fault injection is enabled") })
	return c, stop
}

const injectedXid79 = "NVRM: Xid (PCI:0000:3b:00): 79, pid='<unknown>', name=<unknown>, GPU has fallen off the bus.\n"

// The detector only exists where the deployment names a file.
func TestXidInjectDetectorIsOptIn(t *testing.T) {
	e := newTestEnv(t)
	for _, d := range (Profile{Sys: e.sys}).Detectors() {
		if d.Name() == DetectorXidInject {
			t.Fatal("the injection detector is on with no file configured")
		}
	}
	e.sys.XidInjectFile = filepath.Join(t.TempDir(), "inject")
	found := false
	for _, d := range (Profile{Sys: e.sys}).Detectors() {
		found = found || d.Name() == DetectorXidInject
	}
	if !found {
		t.Fatal("no injection detector although a file is configured")
	}
	if s := FromEnv(func(string) string { return "" }); s.XidInjectFile != "" {
		t.Errorf("default injection file = %q, want none", s.XidInjectFile)
	}
	if s := FromEnv(func(k string) string { return map[string]string{EnvXidInjectFile: "/x/inject"}[k] }); s.XidInjectFile != "/x/inject" {
		t.Errorf("injection file from env = %q", s.XidInjectFile)
	}
}

// Appended Xid lines become events marked as injected; what was in the file
// before the detector started is not replayed, other lines are ignored, and
// a line is only read once it is complete.
func TestXidInjectDetector(t *testing.T) {
	e := newTestEnv(t)
	e.register(t)
	path := filepath.Join(t.TempDir(), "inject")
	appendTo(t, path, "NVRM: Xid (PCI:0000:18:00): 79, an old line from before the restart\n")
	c, stop := startInject(t, e, path)

	appendTo(t, path, "# a note, not an Xid\n"+injectedXid79+"NVRM: Xid (PCI:0000:86:00): 63, pid='<unknown>', name=<unknown>, Row Remapper: New row marked for remapping, reset gpu to activate.\n")
	waitFor(t, "two events", func() bool { return len(c.all()) == 2 })
	appendTo(t, path, "NVRM: Xid (PCI:0000:3b:00): 79, half a li")
	appendTo(t, path, "ne\n")
	waitFor(t, "the third event", func() bool { return len(c.all()) == 3 })
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := []struct {
		sig, dev string
		sev      events.Severity
	}{{"xid:79", "gpu2", events.Hard}, {"xid:63", "gpu4", events.Soft}, {"xid:79", "gpu2", events.Hard}}
	got := c.all()
	if len(got) != len(want) {
		t.Fatalf("%d events, want %d", len(got), len(want))
	}
	for i, w := range want {
		ev := got[i]
		if string(ev.Signature) != w.sig || ev.DeviceID != w.dev || ev.Severity != w.sev {
			t.Errorf("event %d = %s on %q (%s), want %s on %q (%s)", i, ev.Signature, ev.DeviceID, ev.Severity, w.sig, w.dev, w.sev)
		}
		if ev.Attributes[AttrKmsgOrigin] != KmsgOriginInjected {
			t.Errorf("event %d is not marked as injected: %v", i, ev.Attributes)
		}
	}
	if got[2].Message != "half a line" {
		t.Errorf("split line read as %q", got[2].Message)
	}
}

// The file need not exist when the detector starts, and may be emptied
// while it runs.
func TestXidInjectDetectorMissingAndTruncatedFile(t *testing.T) {
	e := newTestEnv(t)
	e.register(t)
	path := filepath.Join(t.TempDir(), "inject")
	c, stop := startInject(t, e, path)

	appendTo(t, path, injectedXid79)
	waitFor(t, "the first event", func() bool { return len(c.all()) == 1 })
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	// Shorter than what was read before, so the detector can tell.
	appendTo(t, path, "NVRM: Xid (PCI:0000:3b:00): 79, again\n")
	waitFor(t, "the event after the truncation", func() bool { return len(c.all()) == 2 })
	if err := stop(); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// The injection file is not the kernel log: xid_clean never sees it.
func TestInjectedXidIsNotInTheKernelLog(t *testing.T) {
	e := newTestEnv(t)
	e.register(t)
	path := filepath.Join(t.TempDir(), "inject")
	c, stop := startInject(t, e, path)
	appendTo(t, path, injectedXid79)
	waitFor(t, "the event", func() bool { return len(c.all()) == 1 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	log, err := e.sys.ReadXids(ctx)
	if err != nil || len(log.Xids) != 0 {
		t.Fatalf("kernel log Xids = %v, %v; want none", log.Xids, err)
	}
}
