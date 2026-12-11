package runner

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/profile"
	_ "github.com/ssk2/node-health/pkg/profile/all"
	"github.com/ssk2/node-health/pkg/profile/nvidia"
	"github.com/ssk2/node-health/pkg/store"
)

// Profiles for the Main tests, registered once under names no built-in
// profile uses.
const (
	profilePass  = "runner-test-pass"
	profileFail  = "runner-test-fail"
	profileError = "runner-test-error"
)

func init() {
	profile.Register(testProfile{profilePass, testSuite{testVersion, []profile.Check{
		returns("inventory", pass("")),
	}}})
	profile.Register(testProfile{profileFail, testSuite{testVersion, []profile.Check{
		returns("matmul_checksum", pass("gpu0"), failed("gpu3", "matmul_checksum_mismatch")),
	}}})
	profile.Register(testProfile{profileError, testSuite{testVersion, []profile.Check{
		fails("dcgm_diag_r2", errors.New("dcgmi: host engine is not running")),
	}}})
}

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func goodEnv(profileName, machineID string) map[string]string {
	return map[string]string{
		config.EnvProfile:      profileName,
		config.EnvNodeName:     testNode,
		preflight.EnvMachineID: machineID,
		preflight.EnvRunID:     testRun,
		preflight.EnvTrigger:   "NEW",
	}
}

func TestParseEnv(t *testing.T) {
	env, err := ParseEnv(envMap(goodEnv("fake-h100-8", "m-1")))
	want := Env{Profile: "fake-h100-8", NodeName: testNode, MachineID: "m-1", RunID: testRun, Trigger: store.TriggerNew}
	if err != nil || env != want {
		t.Fatalf("ParseEnv = %+v, %v; want %+v", env, err, want)
	}
	for _, tr := range []string{"NEW", "POST_REPAIR", "PERIODIC", "MANUAL"} {
		m := goodEnv("p", "m")
		m[preflight.EnvTrigger] = tr
		if env, err := ParseEnv(envMap(m)); err != nil || string(env.Trigger) != tr {
			t.Errorf("trigger %s: %+v, %v", tr, env, err)
		}
	}

	// Each required variable, missing by itself, is named in the error.
	for name := range goodEnv("p", "m") {
		m := goodEnv("p", "m")
		delete(m, name)
		_, err := ParseEnv(envMap(m))
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("without %s: error %v does not name it", name, err)
		}
	}
	// All missing: all named.
	_, err = ParseEnv(envMap(nil))
	for name := range goodEnv("p", "m") {
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("empty environment: error %v does not name %s", err, name)
		}
	}
	for _, bad := range []string{"new", "REPAIR", "POST-REPAIR", " NEW"} {
		m := goodEnv("p", "m")
		m[preflight.EnvTrigger] = bad
		_, err := ParseEnv(envMap(m))
		if err == nil || !strings.Contains(err.Error(), preflight.EnvTrigger) || !strings.Contains(err.Error(), "POST_REPAIR") {
			t.Errorf("trigger %q: error %v should name the variable and the valid values", bad, err)
		}
	}
}

func TestExitCode(t *testing.T) {
	tests := []struct {
		outcome store.PreflightOutcome
		err     error
		want    int
	}{
		{store.PreflightPass, nil, 0},
		{store.PreflightFail, nil, 0},
		{store.PreflightError, nil, 1},
		{"", nil, 1},
		{"SKIPPED", nil, 1},
		// The result is not in the store, whatever the checks said.
		{store.PreflightPass, errors.New("store down"), 1},
		{store.PreflightFail, errors.New("store down"), 1},
		{store.PreflightError, errors.New("store down"), 1},
	}
	for _, tc := range tests {
		if got := ExitCode(tc.outcome, tc.err); got != tc.want {
			t.Errorf("ExitCode(%q, %v) = %d, want %d", tc.outcome, tc.err, got, tc.want)
		}
	}
}

// closeTracker is a store that records being closed.
type closeTracker struct {
	store.Store
	closed bool
}

func (c *closeTracker) Close() error {
	c.closed = true
	return c.Store.Close()
}

func TestMainExitCodes(t *testing.T) {
	type result struct {
		outcome store.PreflightOutcome
		events  int
	}
	tests := []struct {
		name    string
		args    []string
		profile string
		// edit changes the otherwise good environment.
		edit    func(map[string]string)
		openErr error
		code    int
		output  string  // must appear on stdout or stderr
		stored  *result // nil: no run in the store
	}{
		{name: "pass exits 0", profile: profilePass, code: 0, output: `"result":"PASS"`,
			stored: &result{store.PreflightPass, 0}},
		{name: "fail exits 0 too", profile: profileFail, code: 0, output: `"result":"FAIL"`,
			stored: &result{store.PreflightFail, 1}},
		{name: "error exits 1", profile: profileError, code: 1, output: "host engine is not running",
			stored: &result{store.PreflightError, 0}},
		// Pinned until the real checks land: a built-in profile whose suite
		// is still profile.StubSuite cannot pass.
		{name: "a stub profile ends in ERROR", profile: nvidia.Name, code: 1, output: profile.ErrNotImplemented.Error(),
			stored: &result{store.PreflightError, 0}},
		{name: "check timeout flag", profile: profilePass, args: []string{"--check-timeout", "30s"}, code: 0,
			output: `"checkTimeout":30000000000`, stored: &result{store.PreflightPass, 0}},

		{name: "version", args: []string{"--version"}, profile: profilePass, code: 0, output: "node-preflight v1.2.3"},
		{name: "help", args: []string{"--help"}, profile: profilePass, code: 0, output: preflight.EnvRunID},
		{name: "unknown flag", args: []string{"--bogus"}, profile: profilePass, code: 2, output: "bogus"},
		{name: "stray argument", args: []string{"now"}, profile: profilePass, code: 2, output: "unexpected arguments"},
		{name: "zero timeout", args: []string{"--check-timeout", "0"}, profile: profilePass, code: 2, output: "check-timeout"},
		{name: "missing machine ID", profile: profilePass, edit: func(m map[string]string) { delete(m, preflight.EnvMachineID) },
			code: 2, output: preflight.EnvMachineID},
		{name: "missing node name", profile: profilePass, edit: func(m map[string]string) { delete(m, config.EnvNodeName) },
			code: 2, output: config.EnvNodeName},
		{name: "bad trigger", profile: profilePass, edit: func(m map[string]string) { m[preflight.EnvTrigger] = "SOMETIMES" },
			code: 2, output: "SOMETIMES"},
		{name: "unknown profile", profile: "tpu-v5", code: 2, output: "tpu-v5"},
		{name: "store will not open", profile: profilePass, openErr: errors.New("spanner: permission denied"),
			code: 1, output: "permission denied"},
		{name: "unknown machine", profile: profilePass, edit: func(m map[string]string) { m[preflight.EnvMachineID] = "not-registered" },
			code: 1, output: "could not be recorded"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, machineID := newStore(t)
			env := goodEnv(tc.profile, machineID)
			if tc.edit != nil {
				tc.edit(env)
			}
			tracker := &closeTracker{Store: s}
			opened := false
			var stdout, stderr bytes.Buffer
			code := Main(ctx, Options{
				Name: "node-preflight", Version: "v1.2.3", Args: tc.args, Getenv: envMap(env),
				OpenStore: func(context.Context) (store.Store, error) {
					opened = true
					if tc.openErr != nil {
						return nil, tc.openErr
					}
					return tracker, nil
				},
				Stdout: &stdout, Stderr: &stderr,
			})
			if code != tc.code {
				t.Errorf("exit %d, want %d\n%s", code, tc.code, stderr.String())
			}
			if all := stdout.String() + stderr.String(); !strings.Contains(all, tc.output) {
				t.Errorf("output lacks %q:\n%s", tc.output, all)
			}
			if opened && tc.openErr == nil && !tracker.closed {
				t.Error("the store was opened and not closed")
			}
			if code == ExitUsage && opened {
				t.Error("a usage error should not open the store")
			}

			runs, err := s.ListPreflightRuns(ctx, machineID, 0)
			if err != nil {
				t.Fatal(err)
			}
			if tc.stored == nil {
				if len(runs) != 0 {
					t.Errorf("unexpected stored runs: %+v", runs)
				}
				return
			}
			if len(runs) != 1 || runs[0].Result != tc.stored.outcome || runs[0].Trigger != store.TriggerNew ||
				runs[0].RunID != testRun || runs[0].FinishedAt.IsZero() {
				t.Fatalf("stored runs = %+v, want one %s run", runs, tc.stored.outcome)
			}
			evs, err := s.ListEvents(ctx, store.EventFilter{MachineID: machineID})
			if err != nil || len(evs) != tc.stored.events {
				t.Fatalf("stored events = %+v, %v; want %d", evs, err, tc.stored.events)
			}
			for _, e := range evs {
				if err := e.Validate(); err != nil {
					t.Errorf("event does not validate: %v", err)
				}
				if e.Signature != events.SigPreflightSDC || e.DeviceID != "gpu3" || e.NodeName != testNode {
					t.Errorf("event = %+v", e)
				}
			}
		})
	}
}
