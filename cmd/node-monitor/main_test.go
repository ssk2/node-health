package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/monitor"
	"github.com/ssk2/node-health/pkg/nodeaction"
	"github.com/ssk2/node-health/pkg/nodeaction/reboot"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/profile/fake"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

type result struct {
	code           int
	stdout, stderr string
	termination    string // contents of the termination message, "" if none
}

// runWith runs the command with a fake node directory and environment.
func runWith(t *testing.T, env map[string]string, args ...string) (result, *fake.Node) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "fake")
	t.Setenv(fake.EnvDir, dir)
	return runIn(t, dir, env, args...), fake.Open(dir)
}

func runIn(t *testing.T, dir string, env map[string]string, args ...string) result {
	t.Helper()
	t.Setenv(fake.EnvDir, dir)
	term := filepath.Join(t.TempDir(), "termination-log")
	var out, errOut bytes.Buffer
	code := run(context.Background(), args, deps{
		getenv:          func(k string) string { return env[k] },
		stdout:          &out,
		stderr:          &errOut,
		terminationPath: term,
		openStore:       func(context.Context) (store.Store, error) { return nil, errors.New("no store in this test") },
		newKube:         func() (monitor.Kube, error) { return nil, errors.New("no cluster in this test") },
	})
	b, _ := os.ReadFile(term)
	return result{code, out.String(), errOut.String(), string(b)}
}

func actionEnv(overrides map[string]string) map[string]string {
	env := map[string]string{
		config.EnvProfile:       fake.Name,
		config.EnvNodeName:      "k3d-agent-0",
		nodeaction.EnvAction:    "gpu_reset",
		nodeaction.EnvActionID:  "action-1",
		nodeaction.EnvMachineID: "machine-1",
		nodeaction.EnvDeviceID:  "gpu2",
		config.EnvDryRun:        "false", // as the controller sets it
	}
	for k, v := range overrides {
		if v == "" {
			delete(env, k)
		} else {
			env[k] = v
		}
	}
	return env
}

func TestActionExitBehaviour(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		// prepare injects faults before the action runs.
		prepare  func(*fake.Node) error
		wantCode int
		// wantReason must appear in the termination message; on success
		// there must be none.
		wantReason string
		// wantPending is whether gpu2 still has a row remap pending after.
		wantPending bool
	}{
		{
			name:    "gpu_reset clears the pending remap and exits 0",
			prepare: func(n *fake.Node) error { return n.InjectXid(2, 63) },
		},
		{
			name: "with nothing to fix it still succeeds",
		},
		{
			name:    "no device means the whole node",
			env:     map[string]string{nodeaction.EnvDeviceID: ""},
			prepare: func(n *fake.Node) error { return n.InjectXid(2, 63) },
		},
		{
			name:       "precheck failure: target GPU is missing",
			prepare:    func(n *fake.Node) error { return errors.Join(n.InjectXid(2, 63), n.SetMissing(2, true)) },
			wantCode:   1,
			wantReason: "gpu_reset precheck: fake: gpu_reset: gpu2 is missing",
			// Nothing was executed.
			wantPending: true,
		},
		{
			name:        "unknown action",
			env:         map[string]string{nodeaction.EnvAction: "reload_driver"},
			prepare:     func(n *fake.Node) error { return n.InjectXid(2, 63) },
			wantCode:    1,
			wantReason:  `has no action "reload_driver"`,
			wantPending: true,
		},
		{
			name:       "unknown profile",
			env:        map[string]string{config.EnvProfile: "tpu-v5"},
			wantCode:   1,
			wantReason: `"tpu-v5" is not registered`,
		},
		{
			name:       "no action named",
			env:        map[string]string{nodeaction.EnvAction: ""},
			wantCode:   1,
			wantReason: nodeaction.EnvAction + " is not set",
		},
		{
			name:       "no machine ID",
			env:        map[string]string{nodeaction.EnvMachineID: ""},
			wantCode:   1,
			wantReason: nodeaction.EnvMachineID + " is not set",
		},
		{
			name:       "bad device",
			env:        map[string]string{nodeaction.EnvDeviceID: "nic0"},
			wantCode:   1,
			wantReason: `device "nic0" is not one of gpu0..gpu7`,
		},
		{
			name:        "dry run does nothing and succeeds",
			env:         map[string]string{config.EnvDryRun: "true"},
			prepare:     func(n *fake.Node) error { return n.InjectXid(2, 63) },
			wantPending: true,
		},
		{
			name:        "no dry-run value is a dry run",
			env:         map[string]string{config.EnvDryRun: ""},
			prepare:     func(n *fake.Node) error { return n.InjectXid(2, 63) },
			wantPending: true,
		},
		{
			name:        "an unreadable dry-run value is a dry run",
			env:         map[string]string{config.EnvDryRun: "no"},
			prepare:     func(n *fake.Node) error { return n.InjectXid(2, 63) },
			wantPending: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "fake")
			node := fake.Open(dir)
			if tc.prepare != nil {
				if err := tc.prepare(node); err != nil {
					t.Fatal(err)
				}
			}
			res := runIn(t, dir, actionEnv(tc.env), nodeaction.Subcommand)
			if res.code != tc.wantCode {
				t.Errorf("exit code = %d, want %d\nstderr: %s", res.code, tc.wantCode, res.stderr)
			}
			if tc.wantReason == "" {
				if res.termination != "" {
					t.Errorf("termination message on success: %q", res.termination)
				}
			} else {
				if !strings.Contains(res.termination, tc.wantReason) {
					t.Errorf("termination message = %q, want it to contain %q", res.termination, tc.wantReason)
				}
				if !strings.Contains(res.stderr, tc.wantReason) {
					t.Errorf("stderr = %q, want the reason there too", res.stderr)
				}
			}
			s, err := node.State()
			if err != nil {
				t.Fatal(err)
			}
			if s.GPUs[2].RowRemapPending != tc.wantPending {
				t.Errorf("row remap pending on gpu2 = %v, want %v", s.GPUs[2].RowRemapPending, tc.wantPending)
			}
		})
	}
}

func TestActionSurvivesUnwritableTerminationPath(t *testing.T) {
	t.Setenv(fake.EnvDir, filepath.Join(t.TempDir(), "fake"))
	var errOut bytes.Buffer
	code := run(context.Background(), []string{"action"}, deps{
		getenv:          func(string) string { return "" },
		stdout:          io.Discard,
		stderr:          &errOut,
		terminationPath: filepath.Join(t.TempDir(), "no", "such", "dir", "log"),
	})
	if code != 1 || !strings.Contains(errOut.String(), "is not set") {
		t.Errorf("code = %d, stderr = %q", code, errOut.String())
	}
}

func TestFakeInject(t *testing.T) {
	res, node := runWith(t, nil, "fake-inject", "xid", "63", "--gpu", "4")
	if res.code != 0 || !strings.Contains(res.stdout, "injected Xid 63 on gpu4") {
		t.Fatalf("result = %+v", res)
	}
	s, _ := node.State()
	if !s.GPUs[4].RowRemapPending {
		t.Errorf("state = %+v", s)
	}
	log, err := os.ReadFile(node.LogPath())
	if err != nil || !strings.Contains(string(log), "NVRM: Xid (PCI:0000:86:00): 63,") {
		t.Errorf("kernel log = %q, %v", log, err)
	}

	steps := []struct {
		args  []string
		code  int
		check func(fake.State) bool
	}{
		{[]string{"sdc", "--gpu", "1"}, 0, func(s fake.State) bool { return s.GPUs[1].SDC }},
		{[]string{"missing", "--gpu", "7"}, 0, func(s fake.State) bool { return s.GPUs[7].Missing }},
		{[]string{"sdc", "--gpu", "1", "--unset"}, 0, func(s fake.State) bool { return !s.GPUs[1].SDC }},
		{[]string{"status"}, 0, func(s fake.State) bool { return s.GPUs[7].Missing }},
		{[]string{"clear"}, 0, func(s fake.State) bool { return !s.Faulty() }},
		{[]string{"xid", "79"}, 2, nil},
		{[]string{"xid", "79", "--gpu", "9"}, 2, nil},
		{[]string{"explode"}, 2, nil},
		{nil, 2, nil},
	}
	for _, st := range steps {
		res := runIn(t, node.Dir(), nil, append([]string{"fake-inject"}, st.args...)...)
		if res.code != st.code {
			t.Errorf("fake-inject %v: exit %d, want %d (%s)", st.args, res.code, st.code, res.stderr)
		}
		if st.code != 0 && res.stderr == "" {
			t.Errorf("fake-inject %v: failed without saying why", st.args)
		}
		if st.check != nil {
			if s, _ := node.State(); !st.check(s) {
				t.Errorf("fake-inject %v: state = %+v", st.args, s)
			}
		}
	}

	old, _ := node.Identity()
	if res := runIn(t, node.Dir(), nil, "fake-inject", "new-identity"); res.code != 0 {
		t.Fatalf("new-identity: %+v", res)
	}
	if id, _ := node.Identity(); id.HostSerial == old.HostSerial {
		t.Error("new-identity kept the host serial")
	}
}

func TestVersionAndUsage(t *testing.T) {
	if res, _ := runWith(t, nil, "--version"); res.code != 0 || !strings.HasPrefix(res.stdout, "node-monitor ") {
		t.Errorf("--version: %+v", res)
	}
	if res, _ := runWith(t, nil, "frobnicate"); res.code != 2 || !strings.Contains(res.stderr, "unknown command") {
		t.Errorf("unknown command: %+v", res)
	}
	if res, _ := runWith(t, nil, "--no-such-flag"); res.code != 2 {
		t.Errorf("bad flag: exit %d", res.code)
	}
}

func TestServeFailsFastOnBadConfig(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"no environment", nil, "NODE_HEALTH_PROFILE and NODE_NAME must both be set"},
		{"unknown profile", map[string]string{config.EnvProfile: "tpu-v5", config.EnvNodeName: "n"}, "is not registered"},
		{"store cannot be opened", map[string]string{config.EnvProfile: fake.Name, config.EnvNodeName: "n"}, "no store in this test"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, _ := runWith(t, tc.env)
			if res.code != 1 || !strings.Contains(res.stderr, tc.want) {
				t.Errorf("code = %d, stderr = %q, want %q", res.code, res.stderr, tc.want)
			}
		})
	}
}

// TestServe runs the DaemonSet path end to end against a memstore and a
// fake cluster: register, become ready, report an injected fault, stop.
func TestServe(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "fake")
	t.Setenv(fake.EnvDir, dir)
	node := fake.Open(dir)
	mem := memstore.New()
	kube := monitor.NewFakeKube()
	kube.SetNode("k3d-agent-0", "node-uid-1", nil)
	env := map[string]string{config.EnvProfile: fake.Name, config.EnvNodeName: "k3d-agent-0"}

	addrc := make(chan net.Addr, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var errOut bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"--listen", "127.0.0.1:0", "--dedupe-window", "20ms", "--write-interval", "10ms"}, deps{
			getenv:    func(k string) string { return env[k] },
			stdout:    io.Discard,
			stderr:    &errOut,
			openStore: func(context.Context) (store.Store, error) { return mem, nil },
			newKube:   func() (monitor.Kube, error) { return kube, nil },
			listening: func(a net.Addr) { addrc <- a },
		})
	}()
	var base string
	select {
	case a := <-addrc:
		base = "http://" + a.String()
	case code := <-done:
		t.Fatalf("exited %d before listening: %s", code, errOut.String())
	case <-time.After(5 * time.Second):
		t.Fatal("did not start listening")
	}
	get := func(path string) (int, string) {
		resp, err := http.Get(base + path)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if code, _ := get("/healthz"); code != 200 {
		t.Errorf("/healthz = %d", code)
	}
	waitFor("/readyz", func() bool { code, _ := get("/readyz"); return code == 200 })

	m, err := mem.GetMachineByNode(context.Background(), "k3d-agent-0")
	if err != nil {
		t.Fatal(err)
	}
	if m.State != fsm.Initial || m.AcceleratorProfile != fake.Name {
		t.Errorf("machine = %+v", m)
	}

	// The detector polls every 500ms in the real binary; give it time to
	// take its starting position, then inject.
	time.Sleep(600 * time.Millisecond)
	if err := node.InjectXid(3, 79); err != nil {
		t.Fatal(err)
	}
	waitFor("the event", func() bool {
		evs, _ := mem.ListEvents(context.Background(), store.EventFilter{MachineID: m.ID})
		return len(evs) == 1 && evs[0].Signature == "xid:79" && evs[0].DeviceID == "gpu3"
	})
	if _, body := get("/metrics"); !strings.Contains(body, "node_monitor_events_written_total 1\n") {
		t.Errorf("/metrics:\n%s", body)
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit code = %d: %s", code, errOut.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("did not stop")
	}
	// The state of the machine is still what the store set at registration.
	if m, _ := mem.GetMachine(context.Background(), m.ID); m.State != fsm.Initial || m.StateVersion != 1 {
		t.Errorf("machine after the run = %+v", m)
	}
}

// host-reboot in host mode reads the Node object through the cluster client
// and reboots only a node the controller has put in REPAIRING.
func TestHostRebootReadsTheNodeLabels(t *testing.T) {
	cases := map[string]struct {
		labels  map[string]string
		allow   string
		reboots int
		want    string
	}{
		"repairing":          {map[string]string{profile.NodeLabel: "nvidia-h100-sxm-8", fsm.StateLabel: "REPAIRING"}, reboot.AllowHost, 1, "still running"},
		"healthy":            {map[string]string{profile.NodeLabel: "nvidia-h100-sxm-8", fsm.StateLabel: "HEALTHY"}, reboot.AllowHost, 0, "want REPAIRING"},
		"not a managed node": {map[string]string{fsm.StateLabel: "REPAIRING"}, reboot.AllowHost, 0, profile.NodeLabel},
		"not opted in":       {map[string]string{profile.NodeLabel: "nvidia-h100-sxm-8", fsm.StateLabel: "REPAIRING"}, "", 0, reboot.EnvAllow},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "run"), 0o755); err != nil {
				t.Fatal(err)
			}
			kube := monitor.NewFakeKube()
			kube.SetNode("gke-gpu-1", "uid-1", c.labels)
			env := map[string]string{
				config.EnvNodeName: "gke-gpu-1", reboot.EnvPodNode: "gke-gpu-1",
				reboot.EnvID: "act-1", reboot.EnvAllow: c.allow,
			}
			reboots := 0
			var errOut bytes.Buffer
			term := filepath.Join(dir, "termination-log")
			code := run(context.Background(), []string{reboot.Subcommand}, deps{
				getenv:          func(k string) string { return env[k] },
				stdout:          io.Discard,
				stderr:          &errOut,
				terminationPath: term,
				newKube:         func() (monitor.Kube, error) { return kube, nil },
				rebootOptions: func(o reboot.Options) reboot.Options {
					o.StateDir, o.VolatileDir = filepath.Join(dir, "state"), filepath.Join(dir, "run")
					o.ContainerMarker = filepath.Join(dir, "no-dockerenv")
					o.Reboot = func() error { reboots++; return nil }
					o.Sleep = func(time.Duration) {}
					return o
				},
			})
			msg, _ := os.ReadFile(term)
			if code != 1 || reboots != c.reboots || !strings.Contains(string(msg), c.want) {
				t.Fatalf("code = %d, reboots = %d, termination message = %q; want 1, %d and %q", code, reboots, msg, c.reboots, c.want)
			}
		})
	}
}
