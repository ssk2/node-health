package component_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/preflight/component"
	"github.com/ssk2/node-health/pkg/preflight/runner"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// testProfile is a profile with nothing but a preflight suite.
type testProfile struct{ suite profile.PreflightSuite }

func (p testProfile) Name() string                           { return "component-test" }
func (p testProfile) Manifest() profile.Manifest             { return profile.Manifest{} }
func (p testProfile) Detectors() []profile.Detector          { return nil }
func (p testProfile) Preflight() profile.PreflightSuite      { return p.suite }
func (p testProfile) Actions() []profile.Action              { return nil }
func (p testProfile) DefaultPolicy() (*policy.Policy, error) { return nil, nil }

// canned answers with one document per check name, as the binary would.
type canned map[string]string

func (c canned) Run(_ context.Context, args, _ []string) ([]byte, error) {
	i := slices.Index(args, "--checks")
	if i < 0 || i+1 >= len(args) {
		return nil, fmt.Errorf("no --checks in %v", args)
	}
	doc, ok := c[args[i+1]]
	if !ok {
		return nil, fmt.Errorf("no canned document for %s", args[i+1])
	}
	return []byte(doc), nil
}

// document is a schema version 1 document for one check. results are the
// JSON objects of its results, less the "check" field.
func document(check, status, message string, results ...string) string {
	for i, r := range results {
		results[i] = fmt.Sprintf(`{"check": %q, %s}`, check, r)
	}
	return fmt.Sprintf(`{"schema_version": 1, "tool": "node-component-preflight", "tool_version": "0.1.0",
		"seed": 1, "injected": false, "injections": [],
		"checks": [{"name": %q, "status": %q, "message": %q, "duration_ms": 5}],
		"results": [%s]}`, check, status, message, strings.Join(results, ","))
}

func pass(device string) string {
	return fmt.Sprintf(`"device": %q, "passed": true, "value": 100, "unit": "iterations/s", "details": {}, "injected": false`, device)
}

func fail(device, failure string) string {
	return fmt.Sprintf(`"device": %q, "passed": false, "failure": %q, "value": 10, "threshold": 50,
		"unit": "iterations/s", "details": {"digest": "00ff"}, "injected": false`, device, failure)
}

// runSuite runs a suite through the preflight runner against a memstore and
// returns the report with what the store then holds.
func runSuite(t *testing.T, suite profile.PreflightSuite) (runner.Report, []store.PreflightResult, []events.Event) {
	t.Helper()
	ctx := context.Background()
	s := memstore.New()
	m, err := s.RegisterMachine(ctx, store.Registration{
		AcceleratorProfile: "component-test",
		HostSerial:         "host-serial-1",
		NodeName:           "k3d-agent-0",
		NodeUID:            "node-uid-1",
		SeenAt:             t0,
	})
	if err != nil {
		t.Fatalf("RegisterMachine: %v", err)
	}
	tick, id := 0, 0
	rep, err := runner.Run(ctx, runner.Config{
		MachineID:    m.ID,
		RunID:        "run-1",
		Trigger:      store.TriggerManual,
		NodeName:     "k3d-agent-0",
		CheckTimeout: time.Minute,
		Now: func() time.Time {
			tick++
			return t0.Add(time.Duration(tick) * time.Second)
		},
		NewID: func() string {
			id++
			return fmt.Sprintf("event-%d", id)
		},
	}, s, testProfile{suite})
	if err != nil {
		t.Fatalf("runner.Run: %v", err)
	}
	runs, err := s.ListPreflightRuns(ctx, m.ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListPreflightRuns = %v, %v, want one run", runs, err)
	}
	if runs[0].Result != rep.Outcome || runs[0].SuiteVersion != suite.Version() {
		t.Errorf("stored run = %+v, want result %s and suite %s", runs[0], rep.Outcome, suite.Version())
	}
	rows, err := s.ListPreflightResults(ctx, m.ID, "run-1")
	if err != nil {
		t.Fatalf("ListPreflightResults: %v", err)
	}
	evs, err := s.ListEvents(ctx, store.EventFilter{MachineID: m.ID})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	return rep, rows, evs
}

type eventKey struct {
	signature events.Signature
	device    string
	check     any
}

func keys(evs []events.Event) []eventKey {
	var out []eventKey
	for _, e := range evs {
		out = append(out, eventKey{e.Signature, e.DeviceID, e.Attributes[runner.AttrCheck]})
	}
	slices.SortFunc(out, func(a, b eventKey) int { return strings.Compare(string(a.signature), string(b.signature)) })
	return out
}

func TestSuiteThroughRunner(t *testing.T) {
	clean := canned{
		component.CheckCPUCompute:     document(component.CheckCPUCompute, "completed", "", pass("*"), pass("cpu0"), pass("cpu1")),
		component.CheckMemoryPattern:  document(component.CheckMemoryPattern, "completed", "", pass("*")),
		component.CheckStorageScratch: document(component.CheckStorageScratch, "completed", "", pass("*")),
	}
	faulty := canned{
		component.CheckCPUCompute: document(component.CheckCPUCompute, "completed", "",
			pass("*"), pass("cpu0"), fail("cpu3", component.FailureCPUDigestMismatch)),
		component.CheckMemoryPattern:  document(component.CheckMemoryPattern, "completed", "", fail("*", component.FailureMemoryMiscompare)),
		component.CheckStorageScratch: clean[component.CheckStorageScratch],
	}
	withGPU := canned{
		component.CheckGPUHBMBandwidth: document(component.CheckGPUHBMBandwidth, "unavailable",
			"gpu_hbm_bandwidth is not available: cannot load libcuda.so.1, so there is no NVIDIA driver in this container"),
	}
	for k, v := range faulty {
		withGPU[k] = v
	}

	t.Run("pass", func(t *testing.T) {
		rep, rows, evs := runSuite(t, component.Suite(component.Config{Runner: clean}))
		if rep.Outcome != store.PreflightPass || len(evs) != 0 || len(rep.Errors) != 0 {
			t.Fatalf("outcome %s, events %v, errors %v; want PASS with none", rep.Outcome, evs, rep.Errors)
		}
		if len(rows) != 5 {
			t.Errorf("%d result rows, want 5", len(rows))
		}
		if rep.Run.SuiteVersion != component.SuiteVersion {
			t.Errorf("suite version = %q", rep.Run.SuiteVersion)
		}
	})

	t.Run("fail raises preflight events per device", func(t *testing.T) {
		rep, rows, evs := runSuite(t, component.Suite(component.Config{Runner: faulty}))
		if rep.Outcome != store.PreflightFail || len(rep.Errors) != 0 {
			t.Fatalf("outcome %s, errors %v; want FAIL", rep.Outcome, rep.Errors)
		}
		want := []eventKey{
			{"preflight:cpu_digest_mismatch", "cpu3", component.CheckCPUCompute},
			// A node-level result's event has an empty device.
			{"preflight:memory_miscompare", "", component.CheckMemoryPattern},
		}
		if got := keys(evs); !reflect.DeepEqual(got, want) {
			t.Errorf("events = %v, want %v", got, want)
		}
		for _, e := range evs {
			if e.Source != events.SourcePreflight || e.Severity != events.Hard {
				t.Errorf("event %s: source %s severity %v", e.Signature, e.Source, e.Severity)
			}
			if err := e.Signature.Validate(); err != nil {
				t.Errorf("event signature: %v", err)
			}
		}
		var failed []string
		for _, r := range rows {
			if !r.Passed {
				failed = append(failed, r.CheckName+"/"+r.DeviceID)
			}
		}
		slices.Sort(failed)
		if !reflect.DeepEqual(failed, []string{"cpu_compute/cpu3", "memory_pattern/*"}) || len(rows) != 5 {
			t.Errorf("failed rows = %v of %d", failed, len(rows))
		}
	})

	t.Run("an unavailable GPU stressor makes the run ERROR and keeps the failures", func(t *testing.T) {
		names := append(component.HostChecks(), component.CheckGPUHBMBandwidth)
		rep, _, evs := runSuite(t, component.Suite(component.Config{Runner: withGPU}, names...))
		if rep.Outcome != store.PreflightError {
			t.Fatalf("outcome %s, want ERROR", rep.Outcome)
		}
		if len(rep.Errors) != 1 || rep.Errors[0].Check != component.CheckGPUHBMBandwidth ||
			!strings.Contains(rep.Errors[0].Err.Error(), "the check is not available: gpu_hbm_bandwidth is not available") {
			t.Errorf("errors = %+v", rep.Errors)
		}
		if len(evs) != 2 {
			t.Errorf("%d events, want the 2 failures still raised", len(evs))
		}
	})

	t.Run("extending a profile's suite", func(t *testing.T) {
		base := component.Suite(component.Config{Runner: clean}, component.CheckStorageScratch)
		ext := component.Extend(base, component.Config{Runner: faulty}, component.CheckCPUCompute)
		rep, rows, evs := runSuite(t, ext)
		if rep.Outcome != store.PreflightFail || len(rows) != 4 || len(evs) != 1 {
			t.Fatalf("outcome %s, %d rows, %d events", rep.Outcome, len(rows), len(evs))
		}
		if evs[0].Signature != "preflight:cpu_digest_mismatch" || evs[0].DeviceID != "cpu3" {
			t.Errorf("event = %s on %q", evs[0].Signature, evs[0].DeviceID)
		}
	})
}

// TestIntegrationRealBinary runs the real node-component-preflight through
// the adapter and the runner. It needs the binary at $EnvBinary or on PATH
// (`make component-integration` builds it and runs this in Docker), and
// skips otherwise, so `go test ./...` needs neither Rust nor Docker.
func TestIntegrationRealBinary(t *testing.T) {
	path, err := component.BinaryPath("")
	if err != nil {
		t.Skipf("%s not found: %v", component.DefaultBinary, err)
	}
	if out, err := exec.Command(path, "--version").Output(); err != nil ||
		!strings.HasPrefix(string(out), component.DefaultBinary+" ") {
		t.Skipf("%s is not a runnable %s here: %q, %v", path, component.DefaultBinary, out, err)
	}
	// Small and quick; the slow limit is loose because the machine running
	// the tests is busy with them.
	cfg := component.Config{
		Binary:          path,
		TimeBudget:      30 * time.Second,
		Threads:         2,
		CPUIterations:   64,
		CPUSlowFraction: 0.001,
		MemoryBytes:     4 << 20,
		ScratchDir:      t.TempDir(),
		StorageBytes:    2 << 20,
	}

	t.Run("pass", func(t *testing.T) {
		rep, rows, evs := runSuite(t, component.Suite(cfg))
		if rep.Outcome != store.PreflightPass || len(evs) != 0 {
			t.Fatalf("outcome %s, errors %+v, events %v; want PASS", rep.Outcome, rep.Errors, evs)
		}
		checks := map[string]int{}
		for _, r := range rows {
			checks[r.CheckName]++
			if r.Value == nil || r.Unit == "" {
				t.Errorf("%s/%s has no measurement", r.CheckName, r.DeviceID)
			}
		}
		if checks[component.CheckCPUCompute] < 2 || checks[component.CheckMemoryPattern] != 1 || checks[component.CheckStorageScratch] != 1 {
			t.Errorf("rows per check = %v", checks)
		}
	})

	t.Run("injected faults fail with preflight events", func(t *testing.T) {
		injected := cfg
		injected.InjectFaults = []string{"memory_pattern:*:bitflip:9", "storage_scratch:*"}
		rep, rows, evs := runSuite(t, component.Suite(injected))
		if rep.Outcome != store.PreflightFail {
			t.Fatalf("outcome %s, errors %+v; want FAIL", rep.Outcome, rep.Errors)
		}
		want := []eventKey{
			{"preflight:memory_miscompare", "", component.CheckMemoryPattern},
			{"preflight:storage_miscompare", "", component.CheckStorageScratch},
		}
		if got := keys(evs); !reflect.DeepEqual(got, want) {
			t.Errorf("events = %v, want %v", got, want)
		}
		for _, r := range rows {
			if r.Passed {
				continue
			}
			if r.Details[component.DetailInjected] != true {
				t.Errorf("%s/%s failed without the injected mark: %v", r.CheckName, r.DeviceID, r.Details)
			}
		}
		if left, _ := os.ReadDir(cfg.ScratchDir); len(left) != 0 {
			t.Errorf("scratch directory is not empty: %v", left)
		}
	})

	// There is no NVIDIA driver where this runs, and the binary `make
	// component-integration` builds is the static one, which could not
	// load it anyway.
	t.Run("a GPU stressor without a GPU is an error, not a pass", func(t *testing.T) {
		names := append([]string{component.CheckMemoryPattern}, component.GPUChecks()...)
		rep, rows, _ := runSuite(t, component.Suite(cfg, names...))
		if rep.Outcome != store.PreflightError || len(rep.Errors) != len(component.GPUChecks()) {
			t.Fatalf("outcome %s, errors %+v; want ERROR for each GPU check", rep.Outcome, rep.Errors)
		}
		for i, e := range rep.Errors {
			if e.Check != component.GPUChecks()[i] || !strings.Contains(e.Err.Error(), e.Check+" is not available: ") {
				t.Errorf("error %d = %+v", i, e)
			}
		}
		if len(rows) != 1 || rows[0].CheckName != component.CheckMemoryPattern {
			t.Errorf("rows = %+v, want only memory_pattern's", rows)
		}
	})

	t.Run("the time budget ends a check that is too long", func(t *testing.T) {
		long := cfg
		long.CPUIterations = 1 << 40
		long.TimeBudget = 300 * time.Millisecond
		rep, _, _ := runSuite(t, component.Suite(long, component.CheckCPUCompute))
		if rep.Outcome != store.PreflightError || len(rep.Errors) != 1 ||
			!strings.Contains(rep.Errors[0].Err.Error(), "ran out of time") {
			t.Fatalf("outcome %s, errors %+v; want ERROR for the timeout", rep.Outcome, rep.Errors)
		}
	})
}
