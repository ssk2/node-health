package reboot

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func options(t *testing.T) (Options, *int) {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "dockerenv")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	run := filepath.Join(dir, "run")
	if err := os.Mkdir(run, 0o755); err != nil {
		t.Fatal(err)
	}
	calls := 0
	return Options{
		ID: "a1", NodeName: "k3d-node-health-agent-0", Allow: AllowK3d,
		StateDir: filepath.Join(dir, "state"), VolatileDir: run, ContainerMarker: marker,
		Reboot: func() error { calls++; return nil },
		Sleep:  func(time.Duration) {},
	}, &calls
}

func TestGuardRefuses(t *testing.T) {
	cases := map[string]func(*Options){
		"not opted in":         func(o *Options) { o.Allow = "" },
		"opted in for another": func(o *Options) { o.Allow = "gke" },
		"not a k3d node":       func(o *Options) { o.NodeName = "gke-pool-1-abcd" },
		"not a container":      func(o *Options) { o.ContainerMarker = filepath.Join(o.StateDir, "missing") },
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			o, calls := options(t)
			breakIt(&o)
			if err := Run(o); !errors.Is(err, ErrRefused) {
				t.Fatalf("Run = %v, want ErrRefused", err)
			}
			if *calls != 0 {
				t.Fatal("the kernel was asked to reboot")
			}
			if _, err := os.Stat(o.StateDir); !errors.Is(err, os.ErrNotExist) {
				t.Error("a refused run left state behind")
			}
		})
	}
}

func TestBadID(t *testing.T) {
	for _, id := range []string{"", "../x", "a/b", ".hidden"} {
		o, calls := options(t)
		o.ID = id
		if err := Run(o); err == nil || *calls != 0 {
			t.Errorf("ID %q: err = %v, reboot calls = %d", id, err, *calls)
		}
	}
}

// The first run asks for the reboot; after the node's tmpfs is wiped, the
// second run reports success without asking again.
func TestRebootThenConfirm(t *testing.T) {
	o, calls := options(t)
	if err := Run(o); err == nil {
		t.Fatal("first run returned nil: it must only succeed after a restart")
	}
	if *calls != 1 {
		t.Fatalf("reboot calls = %d, want 1", *calls)
	}

	// The node restarts: tmpfs is emptied, the disk is not.
	entries, _ := os.ReadDir(o.VolatileDir)
	for _, e := range entries {
		os.Remove(filepath.Join(o.VolatileDir, e.Name()))
	}
	if err := Run(o); err != nil {
		t.Fatalf("second run after the restart = %v", err)
	}
	if *calls != 1 {
		t.Fatalf("reboot calls = %d after confirming, want 1", *calls)
	}
	if left, _ := os.ReadDir(o.StateDir); len(left) != 0 {
		t.Errorf("state left behind: %v", left)
	}
}

// If the node never went down, the pod restarting by itself must not count
// as a reboot: the next run asks again.
func TestNoRestartAsksAgain(t *testing.T) {
	o, calls := options(t)
	_ = Run(o)
	if err := Run(o); err == nil {
		t.Fatal("reported a reboot although tmpfs was never wiped")
	}
	if *calls != 2 {
		t.Fatalf("reboot calls = %d, want 2", *calls)
	}
}

func TestRebootError(t *testing.T) {
	o, _ := options(t)
	o.Reboot = func() error { return errors.New("operation not permitted") }
	if err := Run(o); err == nil {
		t.Fatal("want the kernel's error")
	}
}

func TestBeforeRebootFailureLeavesNoTrace(t *testing.T) {
	o, calls := options(t)
	o.BeforeReboot = func() error { return errors.New("node still there") }
	if err := Run(o); err == nil || *calls != 0 {
		t.Fatalf("err = %v, reboot calls = %d; want an error and no reboot", err, *calls)
	}
	if left, _ := os.ReadDir(o.StateDir); len(left) != 0 {
		t.Errorf("disk marker left: %v", left)
	}
	if left, _ := os.ReadDir(o.VolatileDir); len(left) != 0 {
		t.Errorf("tmpfs marker left: %v", left)
	}
}

func TestWaitNodeGone(t *testing.T) {
	type read struct {
		uid    string
		exists bool
		err    error
	}
	cases := map[string]struct {
		reads   []read
		wantErr bool
		polls   int
	}{
		"deleted":             {reads: []read{{"old", true, nil}, {"old", true, nil}, {"", false, nil}}, polls: 3},
		"replaced":            {reads: []read{{"old", true, nil}, {"new", true, nil}}, polls: 2},
		"already gone":        {reads: []read{{"", false, nil}}, polls: 1},
		"never deleted":       {reads: []read{{"old", true, nil}}, wantErr: true, polls: 4},
		"API errors, then ok": {reads: []read{{"", false, errors.New("x")}, {"", false, nil}}, polls: 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			n := 0
			uid := func() (string, bool, error) {
				r := tc.reads[min(n, len(tc.reads)-1)]
				n++
				return r.uid, r.exists, r.err
			}
			err := WaitNodeGone("old", uid, 3*time.Second, time.Second, func(time.Duration) {})()
			if (err != nil) != tc.wantErr || n != tc.polls {
				t.Fatalf("err = %v after %d polls; want error=%v after %d", err, n, tc.wantErr, tc.polls)
			}
		})
	}
}
