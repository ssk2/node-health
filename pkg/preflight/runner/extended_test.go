package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/preflight/component"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/store"
)

// componentBinary stands in for node-component-preflight: every stressor
// passes, except that an injected fault makes its stressor report a
// miscompare.
type componentBinary struct{ calls [][]string }

func (b *componentBinary) Run(_ context.Context, args, _ []string) ([]byte, error) {
	b.calls = append(b.calls, args)
	var check, fault string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--checks":
			check = args[i+1]
		case "--inject-fault":
			fault = args[i+1]
		}
	}
	res := map[string]any{"check": check, "device": "*", "passed": fault == "", "details": map[string]any{}, "injected": fault != ""}
	injections := []string{}
	if fault != "" {
		res["failure"] = "memory_miscompare"
		injections = append(injections, fault)
	}
	return json.Marshal(map[string]any{
		"schema_version": 1, "tool": "node-component-preflight", "tool_version": "test", "seed": 1,
		"injected": fault != "", "injections": injections,
		"checks":  []map[string]any{{"name": check, "status": "completed", "message": "", "duration_ms": 1}},
		"results": []map[string]any{res},
	})
}

// faultyProfile passes its own suite and plants a component fault, as the
// fake profile does when one was injected.
type faultyProfile struct{ testProfile }

func (faultyProfile) ComponentFaults() ([]string, error) {
	return []string{"memory_pattern:*:bitflip"}, nil
}

const profileFaulty = "runner-test-component-fault"

func init() {
	profile.Register(faultyProfile{testProfile{profileFaulty, testSuite{testVersion, []profile.Check{
		returns("inventory", pass("")),
	}}}})
}

func TestMainSuiteSelection(t *testing.T) {
	tests := []struct {
		name    string
		profile string
		env     map[string]string
		code    int
		calls   int // runs of the component binary
		outcome store.PreflightOutcome
		suite   string
		event   string // signature of the one event, if any
	}{
		{name: "default is the profile's own suite", profile: profilePass,
			code: 0, outcome: store.PreflightPass, suite: testVersion},
		{name: "fast is the profile's own suite", profile: profilePass, env: map[string]string{preflight.EnvSuite: preflight.SuiteFast},
			code: 0, outcome: store.PreflightPass, suite: testVersion},
		{name: "extended adds the host stressors", profile: profilePass, env: map[string]string{preflight.EnvSuite: preflight.SuiteExtended},
			code: 0, calls: 3, outcome: store.PreflightPass, suite: testVersion + "+" + component.SuiteVersion},
		{name: "extended runs only the named stressors", profile: profilePass,
			env:  map[string]string{preflight.EnvSuite: preflight.SuiteExtended, component.EnvChecks: "cpu_compute"},
			code: 0, calls: 1, outcome: store.PreflightPass, suite: testVersion + "+" + component.SuiteVersion},
		{name: "a planted component fault fails the run", profile: profileFaulty, env: map[string]string{preflight.EnvSuite: preflight.SuiteExtended},
			code: 0, calls: 3, outcome: store.PreflightFail, suite: testVersion + "+" + component.SuiteVersion,
			event: "preflight:memory_miscompare"},
		{name: "a planted fault does nothing in the fast suite", profile: profileFaulty,
			code: 0, outcome: store.PreflightPass, suite: testVersion},
		{name: "unknown suite", profile: profilePass, env: map[string]string{preflight.EnvSuite: "thorough"}, code: ExitUsage},
		{name: "bad component size", profile: profilePass,
			env: map[string]string{preflight.EnvSuite: preflight.SuiteExtended, component.EnvMemoryBytes: "lots"}, code: ExitUsage},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, machineID := newStore(t)
			env := goodEnv(tc.profile, machineID)
			for k, v := range tc.env {
				env[k] = v
			}
			bin := &componentBinary{}
			var out bytes.Buffer
			code := Main(ctx, Options{
				Name: "node-preflight", Getenv: envMap(env), Component: bin,
				OpenStore: func(context.Context) (store.Store, error) { return s, nil },
				Stdout:    &out, Stderr: &out,
			})
			if code != tc.code || len(bin.calls) != tc.calls {
				t.Fatalf("exit %d after %d component runs, want %d after %d\n%s", code, len(bin.calls), tc.code, tc.calls, out.String())
			}
			runs, err := s.ListPreflightRuns(ctx, machineID, 0)
			if err != nil {
				t.Fatal(err)
			}
			if tc.outcome == "" {
				if len(runs) != 0 {
					t.Fatalf("unexpected runs: %+v", runs)
				}
				return
			}
			if len(runs) != 1 || runs[0].Result != tc.outcome || runs[0].SuiteVersion != tc.suite {
				t.Fatalf("runs = %+v, want one %s run of suite %s", runs, tc.outcome, tc.suite)
			}
			evs, err := s.ListEvents(ctx, store.EventFilter{MachineID: machineID})
			if err != nil {
				t.Fatal(err)
			}
			var sigs []string
			for _, e := range evs {
				sigs = append(sigs, string(e.Signature))
			}
			if got := strings.Join(sigs, ","); got != tc.event {
				t.Fatalf("events = %q, want %q", got, tc.event)
			}
			if tc.event != "" && !strings.Contains(fmt.Sprint(bin.calls), "--inject-fault memory_pattern:*:bitflip") {
				t.Errorf("the fault was not passed to the binary: %v", bin.calls)
			}
		})
	}
}
