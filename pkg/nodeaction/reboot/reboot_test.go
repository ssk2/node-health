package reboot

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/profile"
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

// hostOptions is a host-mode run that every guard lets through: a GKE-style
// node that is not a container, the pod on the node it was asked to reboot,
// and a Node object in REPAIRING with the profile label.
func hostOptions(t *testing.T) (Options, *int) {
	t.Helper()
	o, calls := options(t)
	o.Allow = AllowHost
	o.NodeName, o.PodNode = "gke-pool-gpu-abcd", "gke-pool-gpu-abcd"
	o.ContainerMarker = filepath.Join(filepath.Dir(o.StateDir), "no-dockerenv")
	o.NodeLabels = func() (map[string]string, error) {
		return map[string]string{profile.NodeLabel: "nvidia-h100-sxm-8", fsm.StateLabel: string(fsm.Repairing)}, nil
	}
	return o, calls
}

func TestHostGuardRefuses(t *testing.T) {
	labels := func(l map[string]string, err error) func(*Options) {
		return func(o *Options) { o.NodeLabels = func() (map[string]string, error) { return l, err } }
	}
	cases := map[string]struct {
		breakIt func(*Options)
		want    string
	}{
		"no node named":            {func(o *Options) { o.NodeName, o.PodNode = "", "" }, "no node named"},
		"pod on another node":      {func(o *Options) { o.PodNode = "gke-pool-gpu-other" }, "this pod runs on"},
		"pod node unknown":         {func(o *Options) { o.PodNode = "" }, "this pod runs on"},
		"a k3d node":               {func(o *Options) { o.NodeName, o.PodNode = "k3d-x-agent-0", "k3d-x-agent-0" }, "k3d node"},
		"a Docker container":       {func(o *Options) { os.WriteFile(o.ContainerMarker, nil, 0o600) }, "Docker container"},
		"no way to read the node":  {func(o *Options) { o.NodeLabels = nil }, "no way to read"},
		"node cannot be read":      {labels(nil, errors.New("forbidden")), "cannot read node"},
		"no profile label":         {labels(map[string]string{fsm.StateLabel: string(fsm.Repairing)}, nil), "label"},
		"node has no state":        {labels(map[string]string{profile.NodeLabel: "p"}, nil), "want REPAIRING"},
		"node is HEALTHY":          {labels(map[string]string{profile.NodeLabel: "p", fsm.StateLabel: string(fsm.Healthy)}, nil), "want REPAIRING"},
		"node is only QUARANTINED": {labels(map[string]string{profile.NodeLabel: "p", fsm.StateLabel: string(fsm.Quarantined)}, nil), "want REPAIRING"},
		"k3d value on a host":      {func(o *Options) { o.Allow = AllowK3d }, "not a k3d node"},
		"true is not a mode":       {func(o *Options) { o.Allow = "true" }, EnvAllow},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			o, calls := hostOptions(t)
			c.breakIt(&o)
			err := Run(o)
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Run = %v, want ErrRefused mentioning %q", err, c.want)
			}
			if *calls != 0 {
				t.Fatal("the host was asked to reboot")
			}
			if _, err := os.Stat(o.StateDir); !errors.Is(err, os.ErrNotExist) {
				t.Error("a refused run left a disk marker behind")
			}
			if left, _ := os.ReadDir(o.VolatileDir); len(left) != 0 {
				t.Errorf("a refused run left a tmpfs marker behind: %v", left)
			}
		})
	}
}

// The k3d guards do not loosen because host mode exists: a real host name
// or a missing container marker is refused under AllowK3d, and AllowHost
// does not pass a k3d node.
func TestModesDoNotCross(t *testing.T) {
	o, calls := options(t) // a valid k3d run
	o.Allow = AllowHost
	o.PodNode = o.NodeName
	o.NodeLabels = func() (map[string]string, error) {
		return map[string]string{profile.NodeLabel: "p", fsm.StateLabel: string(fsm.Repairing)}, nil
	}
	if err := Run(o); !errors.Is(err, ErrRefused) || *calls != 0 {
		t.Fatalf("host mode on a k3d node: err = %v, reboot calls = %d", err, *calls)
	}
}

// Host mode asks once, and after the restart confirms without asking the
// API server again: the node may not be reachable yet, and by then the
// reboot has happened whatever the labels say.
func TestHostRebootThenConfirm(t *testing.T) {
	o, calls := hostOptions(t)
	if err := Run(o); err == nil {
		t.Fatal("first run returned nil: it must only succeed after a restart")
	}
	if *calls != 1 {
		t.Fatalf("reboot calls = %d, want 1", *calls)
	}
	entries, _ := os.ReadDir(o.VolatileDir)
	for _, e := range entries {
		os.Remove(filepath.Join(o.VolatileDir, e.Name()))
	}
	o.NodeLabels = func() (map[string]string, error) { return nil, errors.New("API server not reachable yet") }
	if err := Run(o); err != nil {
		t.Fatalf("second run after the restart = %v", err)
	}
	if *calls != 1 {
		t.Fatalf("reboot calls = %d after confirming, want 1", *calls)
	}
}

// If the host never went down and the repair has ended meanwhile, the pod
// restarting must not reboot a node that is no longer being repaired.
func TestHostNoRestartChecksAgain(t *testing.T) {
	o, calls := hostOptions(t)
	_ = Run(o)
	o.NodeLabels = func() (map[string]string, error) {
		return map[string]string{profile.NodeLabel: "p", fsm.StateLabel: string(fsm.Untested)}, nil
	}
	if err := Run(o); !errors.Is(err, ErrRefused) || *calls != 1 {
		t.Fatalf("err = %v, reboot calls = %d; want a refusal and no second reboot", err, *calls)
	}
}

func TestFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	k := FromEnv(env(map[string]string{EnvID: "a1", EnvAllow: AllowK3d}), "k3d-a")
	if k.Allow != AllowK3d || k.Wait != waitK3d || k.ID != "a1" || k.NodeName != "k3d-a" {
		t.Errorf("k3d options = %+v", k)
	}
	h := FromEnv(env(map[string]string{EnvID: "a2", EnvAllow: AllowHost, EnvPodNode: "gke-a"}), "gke-a")
	if h.Allow != AllowHost || h.Wait != waitHost || h.PodNode != "gke-a" {
		t.Errorf("host options = %+v", h)
	}
	// Unset means refused, whatever else is set.
	if err := Guard(FromEnv(env(nil), "gke-a")); !errors.Is(err, ErrRefused) {
		t.Errorf("no %s: Guard = %v", EnvAllow, err)
	}
}
