package nvidia

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/monitor"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/profile"
)

func resetAction(t *testing.T, s *System) profile.Action {
	t.Helper()
	for _, a := range (Profile{Sys: s}).Actions() {
		if a.Name() == ActionGPUReset {
			return a
		}
	}
	t.Fatal("no gpu_reset action")
	return nil
}

func target() profile.Target {
	return profile.Target{MachineID: "m-1", NodeName: testNode, DeviceID: "gpu4"}
}

// armed is a registered node where real repairs are enabled.
func armed(t *testing.T) *testEnv {
	e := newTestEnv(t)
	e.register(t)
	e.sys.AllowRepair = true
	return e
}

func TestGPUResetPrecheck(t *testing.T) {
	tests := []struct {
		name    string
		target  func(*profile.Target)
		setup   func(*testing.T, *testEnv)
		wantErr string // empty: allowed
	}{
		{name: "idle node"},
		{name: "whole node, no device", target: func(tg *profile.Target) { tg.DeviceID = "" }},
		{name: "no target node", target: func(tg *profile.Target) { tg.NodeName = "" }, wantErr: "without a target node"},
		{name: "another node", target: func(tg *profile.Target) { tg.NodeName = "gke-a3-pool-other" }, wantErr: "but this is " + testNode},
		{name: "a device that is not a GPU", target: func(tg *profile.Target) { tg.DeviceID = "nic0" }, wantErr: "not a registered GPU"},
		{name: "a GPU this node does not have", target: func(tg *profile.Target) { tg.DeviceID = "gpu8" }, wantErr: "not a registered GPU"},
		{name: "compute processes on the GPUs", wantErr: "3 compute processes are using the GPUs: /usr/bin/trainer (pid 4410), python3 (pid 88123)",
			setup: func(t *testing.T, e *testEnv) { e.smi.set("apps", fixture(t, "compute_apps.csv")) }},
		{name: "the process list cannot be read", wantErr: "cannot list compute processes",
			setup: func(t *testing.T, e *testEnv) { e.smi.fail("apps", exit(255)) }},
	}
	for _, tc := range tests {
		for _, dry := range []bool{false, true} {
			name := tc.name
			if dry {
				name += " (dry run)"
			}
			t.Run(name, func(t *testing.T) {
				e := armed(t)
				if tc.setup != nil {
					tc.setup(t, e)
				}
				tg := target()
				tg.DryRun = dry
				if tc.target != nil {
					tc.target(&tg)
				}
				err := resetAction(t, e.sys).Precheck(ctx, tg)
				switch {
				case tc.wantErr == "" && err != nil:
					t.Errorf("Precheck: %v", err)
				case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
					t.Errorf("Precheck: %v, want %q", err, tc.wantErr)
				}
				if e.smi.ran("--gpu-reset") != 0 {
					t.Error("Precheck ran the reset")
				}
			})
		}
	}
}

func TestGPUResetExecute(t *testing.T) {
	e := armed(t)
	a := resetAction(t, e.sys)
	before := len(e.smi.argvs())
	if err := a.Execute(ctx, target()); err != nil {
		t.Fatal(err)
	}
	calls := e.smi.argvs()[before:]
	// One command, for all GPUs: no -i, whatever the target device.
	want := [][]string{{"/usr/local/nvidia/bin/nvidia-smi", "--gpu-reset"}}
	if !reflect.DeepEqual(calls, want) {
		t.Errorf("executed %q, want %q", calls, want)
	}
	// The reset time is recorded for xid_clean.
	if got := e.sys.lastReset(); !got.Equal(testNow) {
		t.Errorf("last reset = %v, want %v", got, testNow)
	}
	// Repeating it is harmless.
	if err := a.Execute(ctx, target()); err != nil {
		t.Errorf("second Execute: %v", err)
	}

	// A failed reset is an error carrying what nvidia-smi said.
	e.smi.set("reset", "GPU 00000000:86:00.0 could not be reset because it is in use by another client.\n")
	e.smi.fail("reset", exit(255))
	if err := a.Execute(ctx, target()); err == nil || !strings.Contains(err.Error(), "in use by another client") {
		t.Errorf("Execute: %v", err)
	}
	// A wrong target is refused before anything runs.
	n := e.smi.ran("--gpu-reset")
	for _, tg := range []profile.Target{{}, {NodeName: "elsewhere"}, {NodeName: testNode, DeviceID: "nic0"}} {
		if err := a.Execute(ctx, tg); err == nil {
			t.Errorf("Execute(%+v) should be refused", tg)
		}
	}
	if e.smi.ran("--gpu-reset") != n {
		t.Error("a refused target still ran the reset")
	}
}

// The safety rule: in a dry run nothing that changes state is executed.
func TestDryRunExecutesNothing(t *testing.T) {
	e := armed(t)
	// Even with a remap pending and processes gone, i.e. when a real run
	// would reset.
	e.smi.edit(t, "remap", "00000000:86:00.0, 0, 0, No, No", "00000000:86:00.0, 1, 0, Yes, No")
	tg := target()
	tg.DryRun = true
	a := resetAction(t, e.sys)
	for name, step := range map[string]func(context.Context, profile.Target) error{
		"Precheck": a.Precheck, "Execute": a.Execute, "Verify": a.Verify,
	} {
		if err := step(ctx, tg); err != nil {
			t.Errorf("%s in a dry run: %v", name, err)
		}
	}
	// The whole action as `node-monitor action` runs it.
	if err := monitor.RunProfileAction(ctx, Profile{Sys: e.sys}, monitor.ActionRequest{Profile: Name, Action: ActionGPUReset, Target: tg}); err != nil {
		t.Errorf("RunProfileAction in a dry run: %v", err)
	}
	for _, c := range e.smi.argvs() {
		if !readOnly(c[1:]) {
			t.Errorf("a dry run executed %q", c)
		}
	}
	if !e.sys.lastReset().IsZero() {
		t.Error("a dry run recorded a reset")
	}
	if _, err := os.Stat(filepath.Join(e.sys.StateDir, ResetFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("reset file: %v", err)
	}
	// What would have run is available without running it.
	if plan := (gpuReset{e.sys}).Plan(tg); !reflect.DeepEqual(plan, [][]string{{"--gpu-reset"}}) {
		t.Errorf("plan = %q", plan)
	}
}

// mutate is the one choke point: a recording runner sees no command at all
// in a dry run, and none when repairs are not armed.
func TestMutateChokePoint(t *testing.T) {
	tests := []struct {
		name    string
		dryRun  bool
		armed   bool
		ran     bool
		wantErr error
	}{
		{name: "dry run, armed", dryRun: true, armed: true},
		{name: "dry run, not armed", dryRun: true},
		{name: "real run, not armed: refused", wantErr: ErrRepairDisabled},
		{name: "real run, armed", armed: true, ran: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.sys.AllowRepair = tc.armed
			ran, err := e.sys.mutate(ctx, profile.Target{NodeName: testNode, DryRun: tc.dryRun}, "--gpu-reset")
			if ran != tc.ran || !errors.Is(err, tc.wantErr) {
				t.Errorf("mutate = %v, %v; want %v, %v", ran, err, tc.ran, tc.wantErr)
			}
			want := 0
			if tc.ran {
				want = 1
			}
			if n := len(e.smi.argvs()); n != want {
				t.Errorf("%d commands ran, want %d: %q", n, want, e.smi.argvs())
			}
		})
	}

	// Arming takes the exact word, and is off by default.
	for v, want := range map[string]bool{"": false, "false": false, "1": false, "yes": false, "TRUE": false, "true": true} {
		s := FromEnv(func(k string) string { return map[string]string{EnvAllowRepair: v}[k] })
		if s.AllowRepair != want {
			t.Errorf("%s=%q: AllowRepair = %v, want %v", EnvAllowRepair, v, s.AllowRepair, want)
		}
	}
	// An unarmed real run fails the action; it does not report success.
	e := newTestEnv(t)
	e.register(t)
	err := resetAction(t, e.sys).Execute(ctx, target())
	if !errors.Is(err, ErrRepairDisabled) || e.smi.ran("--gpu-reset") != 0 {
		t.Errorf("unarmed Execute: %v, %d resets", err, e.smi.ran("--gpu-reset"))
	}
}

func TestGPUResetVerify(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*testing.T, *testEnv)
		wantErr string
	}{
		{name: "all GPUs back, nothing pending"},
		{name: "remap still pending", wantErr: "row remap still pending on gpu4",
			setup: func(t *testing.T, e *testEnv) {
				e.smi.edit(t, "remap", "00000000:86:00.0, 0, 0, No, No", "00000000:86:00.0, 1, 0, Yes, No")
			}},
		{name: "a GPU did not come back", wantErr: "not listed after the reset: gpu2",
			setup: func(t *testing.T, e *testEnv) {
				e.smi.set("inventory", fixture(t, "inventory_lost.csv"))
				e.smi.fail("inventory", exit(15))
			}},
		{name: "nvidia-smi is gone", wantErr: "nvidia-smi not found",
			setup: func(t *testing.T, e *testEnv) { e.smi.fail("inventory", ErrSMINotFound) }},
		{name: "pending state unknown is not a failure",
			setup: func(t *testing.T, e *testEnv) {
				e.smi.edit(t, "remap", "00000000:86:00.0, 0, 0, No, No", "00000000:86:00.0, 1, 0, [N/A], [N/A]")
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := armed(t)
			if tc.setup != nil {
				tc.setup(t, e)
			}
			// The action Job is another process than node-monitor.
			err := resetAction(t, e.restarted()).Verify(ctx, target())
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("Verify: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("Verify: %v, want %q", err, tc.wantErr)
			}
		})
	}
	t.Run("no registered inventory: the manifest count", func(t *testing.T) {
		e := newTestEnv(t)
		e.smi.set("inventory", fixture(t, "inventory_1.csv"))
		if err := resetAction(t, e.sys).Verify(ctx, target()); err == nil || !strings.Contains(err.Error(), "1 GPUs listed after the reset, want 8") {
			t.Errorf("Verify: %v", err)
		}
	})
}

// The whole action, armed, as `node-monitor action` runs it: precheck,
// execute, verify, in that order.
func TestGPUResetEndToEnd(t *testing.T) {
	e := armed(t)
	before := len(e.smi.argvs())
	req := monitor.ActionRequest{Profile: Name, Action: ActionGPUReset, ActionID: "a-1", Target: target()}
	if err := monitor.RunProfileAction(ctx, Profile{Sys: e.sys}, req); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, c := range e.smi.argvs()[before:] {
		kinds = append(kinds, strings.SplitN(c[1], "=", 2)[0])
	}
	want := []string{"--query-compute-apps", "--gpu-reset", "--query-gpu", "--query-remapped-rows"}
	if !reflect.DeepEqual(kinds, want) {
		t.Errorf("commands %v, want %v", kinds, want)
	}
	// A busy node stops at the precheck.
	e.smi.set("apps", fixture(t, "compute_apps.csv"))
	n := e.smi.ran("--gpu-reset")
	err := monitor.RunProfileAction(ctx, Profile{Sys: e.sys}, req)
	if err == nil || !strings.Contains(err.Error(), "gpu_reset precheck") || e.smi.ran("--gpu-reset") != n {
		t.Errorf("busy node: %v", err)
	}
}

// The actions the policy can name are either real or say they are stubs.
func TestActionsAndPolicy(t *testing.T) {
	e := newTestEnv(t)
	p := Profile{Sys: e.sys}
	if err := profile.Validate(p); err != nil {
		t.Fatal(err)
	}
	pol, err := p.DefaultPolicy()
	if err != nil || pol.Profile != Name {
		t.Fatalf("DefaultPolicy: %+v, %v", pol, err)
	}
	stubs := map[policy.Action]bool{ActionRestartFabricManager: true, ActionReloadDriver: true, ActionNvidiaBugReport: true, ActionDCGMDiag: true}
	for _, a := range p.Actions() {
		err := a.Execute(ctx, profile.Target{NodeName: testNode, DryRun: true})
		if stubs[a.Name()] != errors.Is(err, profile.ErrNotImplemented) {
			t.Errorf("action %s: %v", a.Name(), err)
		}
	}
	if len(p.Actions()) != 5 {
		t.Errorf("%d actions", len(p.Actions()))
	}
}

func TestExecRunner(t *testing.T) {
	r := ExecRunner{}
	out, err := r.Run(ctx, []string{"/bin/sh", "-c", "echo rows; echo complaint >&2; exit 3"})
	var ce *CmdError
	if string(out) != "rows\n" || !errors.As(err, &ce) || ce.ExitCode != 3 || !strings.Contains(err.Error(), "complaint") {
		t.Errorf("Run = %q, %v", out, err)
	}
	if out, err := r.Run(ctx, []string{"/bin/sh", "-c", "echo $LD_LIBRARY_PATH"}); err != nil || !strings.HasPrefix(string(out), "/lib64") {
		t.Errorf("LD_LIBRARY_PATH = %q, %v", out, err)
	}
	if _, err := r.Run(ctx, []string{filepath.Join(t.TempDir(), "nvidia-smi")}); !errors.Is(err, ErrSMINotFound) {
		t.Errorf("missing binary: %v", err)
	}
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := r.Run(cctx, []string{"/bin/sh", "-c", "sleep 30"}); err == nil || time.Since(start) > 10*time.Second {
		t.Errorf("a hung command: %v after %s", err, time.Since(start))
	}
}
