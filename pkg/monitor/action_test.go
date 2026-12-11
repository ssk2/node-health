package monitor

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/nodeaction"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/profile/fake"
)

// recordingAction notes the steps run and fails at one of them.
type recordingAction struct {
	failAt string
	steps  []string
	target profile.Target
}

func (a *recordingAction) Name() policy.Action { return "test_action" }

func (a *recordingAction) step(name string, t profile.Target) error {
	a.steps = append(a.steps, name)
	a.target = t
	if a.failAt == name {
		return errors.New(name + " went wrong")
	}
	return nil
}

func (a *recordingAction) Precheck(_ context.Context, t profile.Target) error {
	return a.step("precheck", t)
}
func (a *recordingAction) Execute(_ context.Context, t profile.Target) error {
	return a.step("execute", t)
}
func (a *recordingAction) Verify(_ context.Context, t profile.Target) error {
	return a.step("verify", t)
}

type actionsProfile struct {
	fake.Profile
	actions []profile.Action
}

func (p actionsProfile) Actions() []profile.Action { return p.actions }

func TestRunProfileAction(t *testing.T) {
	tests := []struct {
		name      string
		action    policy.Action
		failAt    string
		wantSteps string
		wantErr   string
	}{
		{"all three steps pass", "test_action", "", "precheck execute verify", ""},
		{"precheck fails: nothing is executed", "test_action", "precheck", "precheck", "test_action precheck: precheck went wrong"},
		{"execute fails: no verify", "test_action", "execute", "precheck execute", "test_action execute: execute went wrong"},
		{"verify fails", "test_action", "verify", "precheck execute verify", "test_action verify: verify went wrong"},
		{"unknown action", "reload_driver", "", "", `has no action "reload_driver"`},
		{"core action is the controller's, not the node's", policy.ActionReboot, "", "", `has no action "reboot"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &recordingAction{failAt: tc.failAt}
			p := actionsProfile{actions: []profile.Action{a}}
			target := profile.Target{MachineID: "m1", NodeName: "n1", DeviceID: "gpu3"}
			err := RunProfileAction(context.Background(), p, ActionRequest{Action: tc.action, Target: target})
			if got := strings.Join(a.steps, " "); got != tc.wantSteps {
				t.Errorf("steps = %q, want %q", got, tc.wantSteps)
			}
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("error = %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("error = %v, want it to contain %q", err, tc.wantErr)
			}
			if len(a.steps) > 0 && a.target != target {
				t.Errorf("target = %+v, want %+v", a.target, target)
			}
		})
	}
}

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestActionRequestFromEnv(t *testing.T) {
	full := map[string]string{
		config.EnvProfile:       fake.Name,
		config.EnvNodeName:      "k3d-agent-0",
		nodeaction.EnvAction:    "gpu_reset",
		nodeaction.EnvActionID:  "a-1",
		nodeaction.EnvMachineID: "m-1",
		nodeaction.EnvDeviceID:  "gpu3",
		config.EnvDryRun:        "false",
	}
	r, err := ActionRequestFromEnv(env(full))
	if err != nil {
		t.Fatal(err)
	}
	want := ActionRequest{Profile: fake.Name, Action: "gpu_reset", ActionID: "a-1",
		Target: profile.Target{MachineID: "m-1", NodeName: "k3d-agent-0", DeviceID: "gpu3"}}
	if r != want {
		t.Errorf("request = %+v, want %+v", r, want)
	}

	for _, required := range []string{config.EnvProfile, config.EnvNodeName, nodeaction.EnvAction, nodeaction.EnvMachineID} {
		m := map[string]string{}
		for k, v := range full {
			m[k] = v
		}
		delete(m, required)
		if _, err := ActionRequestFromEnv(env(m)); err == nil || !strings.Contains(err.Error(), required) {
			t.Errorf("without %s: error = %v", required, err)
		}
	}

	// The device is optional.
	delete(full, nodeaction.EnvDeviceID)
	if r, err = ActionRequestFromEnv(env(full)); err != nil || r.Target.DeviceID != "" {
		t.Errorf("request = %+v, %v", r, err)
	}
	// Only a value that reads as false makes the action real. Missing,
	// empty or unreadable is a dry run.
	for value, wantDry := range map[string]bool{
		"false": false, "0": false, "FALSE": false,
		"true": true, "1": true, "": true, "no": true, "off": true, "flase": true,
	} {
		full[config.EnvDryRun] = value
		if r, err = ActionRequestFromEnv(env(full)); err != nil || r.Target.DryRun != wantDry {
			t.Errorf("%s=%q: DryRun = %v, %v; want %v", config.EnvDryRun, value, r.Target.DryRun, err, wantDry)
		}
	}
	delete(full, config.EnvDryRun)
	if r, err = ActionRequestFromEnv(env(full)); err != nil || !r.Target.DryRun {
		t.Errorf("no %s: DryRun = %v, %v; want a dry run", config.EnvDryRun, r.Target.DryRun, err)
	}
}

// TestRunActionFakeGPUReset runs the registered fake profile's gpu_reset the
// way the action Job does.
func TestRunActionFakeGPUReset(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "fake")
	t.Setenv(fake.EnvDir, dir)
	node := fake.Open(dir)
	if err := node.InjectXid(2, 63); err != nil {
		t.Fatal(err)
	}
	req := ActionRequest{Profile: fake.Name, Action: fake.ActionGPUReset,
		Target: profile.Target{MachineID: "m-1", NodeName: "k3d-agent-0", DeviceID: "gpu2"}}
	if err := RunAction(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if s, _ := node.State(); s.GPUs[2].RowRemapPending || s.Resets != 1 {
		t.Errorf("state after gpu_reset = %+v", s)
	}
	req.Profile = "tpu-v5"
	if err := RunAction(context.Background(), req); err == nil {
		t.Error("an unregistered profile should be an error")
	}
}
