package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

const (
	testNode    = "k3d-agent-0"
	testRun     = "run-1"
	testVersion = "test-suite-v1"
)

// testProfile is a profile with nothing but a preflight suite.
type testProfile struct {
	name  string
	suite profile.PreflightSuite
}

func (p testProfile) Name() string                           { return p.name }
func (p testProfile) Manifest() profile.Manifest             { return profile.Manifest{GPUCount: 8} }
func (p testProfile) Detectors() []profile.Detector          { return nil }
func (p testProfile) Preflight() profile.PreflightSuite      { return p.suite }
func (p testProfile) Actions() []profile.Action              { return nil }
func (p testProfile) DefaultPolicy() (*policy.Policy, error) { return nil, nil }

type testSuite struct {
	version string
	checks  []profile.Check
}

func (s testSuite) Version() string         { return s.version }
func (s testSuite) Checks() []profile.Check { return s.checks }

// funcCheck is a check made from a function.
type funcCheck struct {
	name string
	run  func(context.Context) ([]profile.CheckResult, error)
}

func (c funcCheck) Name() string { return c.name }
func (c funcCheck) Run(ctx context.Context) ([]profile.CheckResult, error) {
	return c.run(ctx)
}

func returns(name string, results ...profile.CheckResult) profile.Check {
	return funcCheck{name, func(context.Context) ([]profile.CheckResult, error) { return results, nil }}
}

func fails(name string, err error) profile.Check {
	return funcCheck{name, func(context.Context) ([]profile.CheckResult, error) { return nil, err }}
}

func suiteOf(checks ...profile.Check) testProfile {
	return testProfile{name: "runner-test", suite: testSuite{testVersion, checks}}
}

func ptr(v float64) *float64 { return &v }

func pass(device string) profile.CheckResult {
	return profile.CheckResult{DeviceID: device, Passed: true}
}

func failed(device, failure string) profile.CheckResult {
	return profile.CheckResult{DeviceID: device, Failure: failure}
}

// newStore returns a memstore holding one registered machine.
func newStore(t *testing.T) (*memstore.Store, string) {
	t.Helper()
	s := memstore.New()
	m, err := s.RegisterMachine(context.Background(), store.Registration{
		AcceleratorProfile: "runner-test",
		HostSerial:         "host-serial-1",
		NodeName:           testNode,
		NodeUID:            "node-uid-1",
		SeenAt:             t0,
	})
	if err != nil {
		t.Fatalf("RegisterMachine: %v", err)
	}
	return s, m.ID
}

// testConfig has a clock that ticks one second per reading and event IDs
// that count up.
func testConfig(machineID string) Config {
	tick, id := 0, 0
	return Config{
		MachineID:    machineID,
		RunID:        testRun,
		Trigger:      store.TriggerPostRepair,
		NodeName:     testNode,
		CheckTimeout: 5 * time.Second,
		Now: func() time.Time {
			tick++
			return t0.Add(time.Duration(tick) * time.Second)
		},
		NewID: func() string {
			id++
			return fmt.Sprintf("event-%d", id)
		},
	}
}

// wantEvent is what a test expects of one failure event.
type wantEvent struct {
	signature events.Signature
	device    string
	check     string
}

// wantRow is a PreflightResults row, less the machine and run.
type wantRow struct {
	check, device string
	passed        bool
}

func TestRun(t *testing.T) {
	slow := funcCheck{"nccl_allreduce", func(ctx context.Context) ([]profile.CheckResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	// stuck ignores its context, as a wedged NVML call would.
	stuck := funcCheck{"dcgm_diag_r2", func(context.Context) ([]profile.CheckResult, error) {
		select {}
	}}
	panics := funcCheck{"inventory", func(context.Context) ([]profile.CheckResult, error) {
		var m map[string]int
		m["boom"] = 1
		return nil, nil
	}}
	allGPUs := func(bad ...int) []profile.CheckResult {
		var out []profile.CheckResult
		for i := range 8 {
			r := pass(fmt.Sprintf("gpu%d", i))
			for _, b := range bad {
				if b == i {
					r = failed(r.DeviceID, "matmul_checksum_mismatch")
				}
			}
			out = append(out, r)
		}
		return out
	}
	gpuRows := func(check string, bad ...int) []wantRow {
		var out []wantRow
		for i := range 8 {
			ok := true
			for _, b := range bad {
				ok = ok && b != i
			}
			out = append(out, wantRow{check, fmt.Sprintf("gpu%d", i), ok})
		}
		return out
	}

	tests := []struct {
		name    string
		checks  []profile.Check
		timeout time.Duration
		outcome store.PreflightOutcome
		rows    []wantRow
		events  []wantEvent
		// errors are the checks that could not run, in order.
		errors []string
	}{
		{
			name: "all pass",
			checks: []profile.Check{
				returns("inventory", pass(events.NodeLevelDevice)),
				returns("matmul_checksum", allGPUs()...),
			},
			outcome: store.PreflightPass,
			rows:    append([]wantRow{{"inventory", "*", true}}, gpuRows("matmul_checksum")...),
		},
		{
			name: "one device fails",
			checks: []profile.Check{
				returns("inventory", pass(events.NodeLevelDevice)),
				returns("matmul_checksum", allGPUs(3)...),
			},
			outcome: store.PreflightFail,
			rows:    append([]wantRow{{"inventory", "*", true}}, gpuRows("matmul_checksum", 3)...),
			events:  []wantEvent{{events.SigPreflightSDC, "gpu3", "matmul_checksum"}},
		},
		{
			name: "several failures give one event each, ungrouped",
			checks: []profile.Check{
				returns("matmul_checksum", allGPUs(1, 6)...),
				returns("row_remap_ecc", pass("gpu0"), failed("gpu1", "row_remap_pending")),
				returns("inventory", failed(events.NodeLevelDevice, "inventory_mismatch")),
			},
			outcome: store.PreflightFail,
			rows: append(gpuRows("matmul_checksum", 1, 6),
				wantRow{"row_remap_ecc", "gpu0", true}, wantRow{"row_remap_ecc", "gpu1", false},
				wantRow{"inventory", "*", false}),
			events: []wantEvent{
				{"preflight:matmul_checksum_mismatch", "gpu1", "matmul_checksum"},
				{"preflight:matmul_checksum_mismatch", "gpu6", "matmul_checksum"},
				{"preflight:row_remap_pending", "gpu1", "row_remap_ecc"},
				// A node-level failure: "*" on the row, no device on the event.
				{"preflight:inventory_mismatch", "", "inventory"},
			},
		},
		{
			name: "a failure with no name is named after its check",
			checks: []profile.Check{
				returns("nccl_allreduce", failed("gpu2", "")),
				returns("GPU-NIC Bandwidth", failed("nic0", "")),
				returns("inventory", failed("", "Wrong-VBIOS")),
			},
			outcome: store.PreflightFail,
			rows:    []wantRow{{"nccl_allreduce", "gpu2", false}, {"GPU-NIC Bandwidth", "nic0", false}, {"inventory", "*", false}},
			events: []wantEvent{
				{"preflight:nccl_allreduce_failed", "gpu2", "nccl_allreduce"},
				{"preflight:gpu_nic_bandwidth_failed", "nic0", "GPU-NIC Bandwidth"},
				{"preflight:wrong_vbios", "", "inventory"},
			},
		},
		{
			name: "a check errors",
			checks: []profile.Check{
				returns("inventory", pass("")),
				fails("dcgm_diag_r2", errors.New("dcgmi: host engine is not running")),
				returns("matmul_checksum", pass("gpu0")),
			},
			outcome: store.PreflightError,
			// The checks around the broken one still run and are recorded.
			rows:   []wantRow{{"inventory", "*", true}, {"matmul_checksum", "gpu0", true}},
			errors: []string{"dcgm_diag_r2"},
		},
		{
			name: "an error wins over a failure, and the failure still raises its event",
			checks: []profile.Check{
				returns("matmul_checksum", failed("gpu5", "matmul_checksum_mismatch")),
				fails("nccl_allreduce", profile.ErrNotImplemented),
			},
			outcome: store.PreflightError,
			rows:    []wantRow{{"matmul_checksum", "gpu5", false}},
			events:  []wantEvent{{events.SigPreflightSDC, "gpu5", "matmul_checksum"}},
			errors:  []string{"nccl_allreduce"},
		},
		{
			name:    "a check times out",
			checks:  []profile.Check{returns("inventory", pass("")), slow},
			timeout: 20 * time.Millisecond,
			outcome: store.PreflightError,
			rows:    []wantRow{{"inventory", "*", true}},
			errors:  []string{"nccl_allreduce"},
		},
		{
			name:    "a check that ignores its context times out",
			checks:  []profile.Check{stuck, returns("inventory", pass(""))},
			timeout: 20 * time.Millisecond,
			outcome: store.PreflightError,
			rows:    []wantRow{{"inventory", "*", true}},
			errors:  []string{"dcgm_diag_r2"},
		},
		{
			name:    "a check panics",
			checks:  []profile.Check{panics, returns("matmul_checksum", pass("gpu0"))},
			outcome: store.PreflightError,
			rows:    []wantRow{{"matmul_checksum", "gpu0", true}},
			errors:  []string{"inventory"},
		},
		{
			name:    "empty suite",
			outcome: store.PreflightError,
			errors:  []string{""},
		},
		{
			name:    "a check returns no results",
			checks:  []profile.Check{returns("inventory", pass("")), returns("matmul_checksum")},
			outcome: store.PreflightError,
			rows:    []wantRow{{"inventory", "*", true}},
			errors:  []string{"matmul_checksum"},
		},
		{
			name: "results with an error are dropped",
			checks: []profile.Check{funcCheck{"matmul_checksum", func(context.Context) ([]profile.CheckResult, error) {
				return []profile.CheckResult{failed("gpu0", "matmul_checksum_mismatch")}, errors.New("cuda: out of memory")
			}}},
			outcome: store.PreflightError,
			errors:  []string{"matmul_checksum"},
		},
		{
			name: "two results for one device cannot both be stored",
			checks: []profile.Check{
				returns("row_remap_ecc", pass("gpu0"), failed("gpu0", "row_remap_pending")),
				returns("row_remap_ecc", pass("gpu1")), // a second check with the same name is fine for another device
			},
			outcome: store.PreflightError,
			rows:    []wantRow{{"row_remap_ecc", "gpu0", true}, {"row_remap_ecc", "gpu1", true}},
			errors:  []string{"row_remap_ecc"},
		},
		{
			name:    "a nil check and a nameless check",
			checks:  []profile.Check{nil, returns("", pass("gpu0")), returns("inventory", pass(""))},
			outcome: store.PreflightError,
			rows:    []wantRow{{"inventory", "*", true}},
			errors:  []string{"", ""},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, machineID := newStore(t)
			cfg := testConfig(machineID)
			if tc.timeout != 0 {
				cfg.CheckTimeout = tc.timeout
			}
			before, err := s.GetMachine(ctx, machineID)
			if err != nil {
				t.Fatal(err)
			}

			rep, err := Run(ctx, cfg, s, suiteOf(tc.checks...))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if rep.Outcome != tc.outcome {
				t.Errorf("outcome = %s, want %s (errors: %v)", rep.Outcome, tc.outcome, rep.Errors)
			}
			var gotErrors []string
			for _, e := range rep.Errors {
				if e.Err == nil {
					t.Errorf("check error for %q has no error", e.Check)
				}
				gotErrors = append(gotErrors, e.Check)
			}
			if !reflect.DeepEqual(gotErrors, tc.errors) {
				t.Errorf("checks that could not run = %q, want %q (%v)", gotErrors, tc.errors, rep.Errors)
			}

			// The stored run.
			runs, err := s.ListPreflightRuns(ctx, machineID, 0)
			if err != nil || len(runs) != 1 {
				t.Fatalf("ListPreflightRuns = %+v, %v; want one run", runs, err)
			}
			wantRun := store.PreflightRun{
				MachineID: machineID, RunID: testRun, Trigger: store.TriggerPostRepair, SuiteVersion: testVersion,
				StartedAt: t0.Add(1 * time.Second), FinishedAt: t0.Add(2 * time.Second), Result: tc.outcome,
			}
			if runs[0] != wantRun {
				t.Errorf("stored run = %+v\nwant         %+v", runs[0], wantRun)
			}
			if rep.Run != wantRun {
				t.Errorf("reported run = %+v\nwant           %+v", rep.Run, wantRun)
			}

			// The stored results.
			stored, err := s.ListPreflightResults(ctx, machineID, testRun)
			if err != nil {
				t.Fatal(err)
			}
			var gotRows []wantRow
			errorRows := map[string]bool{}
			for _, r := range stored {
				if r.MachineID != machineID || r.RunID != testRun {
					t.Errorf("result %+v is for the wrong machine or run", r)
				}
				// A check that could not run leaves a row saying why: not
				// passed, node-level, and no event (checked below).
				if msg, ok := r.Details[DetailError]; ok {
					if r.Passed || r.DeviceID != events.NodeLevelDevice || msg == "" {
						t.Errorf("error row = %+v", r)
					}
					errorRows[r.CheckName] = true
					continue
				}
				gotRows = append(gotRows, wantRow{r.CheckName, r.DeviceID, r.Passed})
			}
			wantErrorRows := map[string]bool{}
			for _, name := range tc.errors {
				if name != "" {
					wantErrorRows[name] = true
				}
			}
			if !reflect.DeepEqual(errorRows, wantErrorRows) {
				t.Errorf("rows for checks that could not run = %v, want %v", errorRows, wantErrorRows)
			}
			wantRows := append([]wantRow(nil), tc.rows...)
			sortRows(gotRows)
			sortRows(wantRows)
			if !reflect.DeepEqual(gotRows, wantRows) {
				t.Errorf("stored results = %+v\nwant             %+v", gotRows, wantRows)
			}
			if len(rep.Results) != len(stored) {
				t.Errorf("report has %d results, store has %d", len(rep.Results), len(stored))
			}

			// The stored events.
			evs, err := s.ListEvents(ctx, store.EventFilter{MachineID: machineID})
			if err != nil {
				t.Fatal(err)
			}
			if len(evs) != len(tc.events) || len(rep.Events) != len(tc.events) {
				t.Fatalf("stored %d events, reported %d, want %d: %+v", len(evs), len(rep.Events), len(tc.events), evs)
			}
			byID := map[string]events.Event{}
			for _, e := range evs {
				byID[e.ID] = e
			}
			for i, want := range tc.events {
				id := fmt.Sprintf("event-%d", i+1)
				e, ok := byID[id]
				if !ok {
					t.Fatalf("no stored event %s: %+v", id, evs)
				}
				if err := e.Validate(); err != nil {
					t.Errorf("event %s does not validate: %v", id, err)
				}
				if e.Signature != want.signature || e.DeviceID != want.device {
					t.Errorf("event %s = %s on %q, want %s on %q", id, e.Signature, e.DeviceID, want.signature, want.device)
				}
				if e.Signature.Domain() != events.DomainPreflight {
					t.Errorf("event %s: signature %s is not a preflight signature", id, e.Signature)
				}
				if e.Source != events.SourcePreflight || e.Severity != events.Hard || e.BurstCount != 1 ||
					e.MachineID != machineID || e.NodeName != testNode || !e.Time.Equal(t0.Add(2*time.Second)) {
					t.Errorf("event %s has wrong fixed fields: %+v", id, e)
				}
				if e.Attributes[AttrRunID] != testRun || e.Attributes[AttrCheck] != want.check ||
					e.Attributes[AttrTrigger] != string(store.TriggerPostRepair) || e.Attributes[AttrSuiteVersion] != testVersion {
					t.Errorf("event %s attributes = %v", id, e.Attributes)
				}
				if !strings.Contains(e.Message, want.check) {
					t.Errorf("event %s message %q does not name the check %q", id, e.Message, want.check)
				}
			}

			// Preflight never changes the machine.
			after, err := s.GetMachine(ctx, machineID)
			if err != nil {
				t.Fatal(err)
			}
			if after != before || after.State != fsm.Initial {
				t.Errorf("the machine changed:\nbefore %+v\nafter  %+v", before, after)
			}
			if trs, _ := s.ListTransitions(ctx, machineID, 0); len(trs) != 0 {
				t.Errorf("preflight wrote transitions: %+v", trs)
			}
		})
	}
}

func sortRows(rows []wantRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].check != rows[j].check {
			return rows[i].check < rows[j].check
		}
		return rows[i].device < rows[j].device
	})
}

func TestRunStoresMeasurements(t *testing.T) {
	ctx := context.Background()
	s, machineID := newStore(t)
	check := returns("nccl_allreduce",
		profile.CheckResult{DeviceID: "gpu0", Passed: true, Value: ptr(480), Threshold: ptr(450), Unit: "GB/s",
			Details: map[string]any{"size": "8G"}},
		profile.CheckResult{DeviceID: "gpu1", Value: ptr(210.5), Threshold: ptr(450), Unit: "GB/s",
			Details: map[string]any{"size": "8G", "links_down": 2}, Failure: "nccl_bandwidth_low"},
	)
	rep, err := Run(ctx, testConfig(machineID), s, suiteOf(check))
	if err != nil || rep.Outcome != store.PreflightFail {
		t.Fatalf("Run = %s, %v", rep.Outcome, err)
	}
	rows, err := s.ListPreflightResults(ctx, machineID, testRun)
	if err != nil || len(rows) != 2 {
		t.Fatalf("results = %+v, %v", rows, err)
	}
	want := []store.PreflightResult{
		{MachineID: machineID, RunID: testRun, CheckName: "nccl_allreduce", DeviceID: "gpu0", Passed: true,
			Value: ptr(480), Threshold: ptr(450), Unit: "GB/s", Details: map[string]any{"size": "8G"}},
		{MachineID: machineID, RunID: testRun, CheckName: "nccl_allreduce", DeviceID: "gpu1", Passed: false,
			Value: ptr(210.5), Threshold: ptr(450), Unit: "GB/s", Details: map[string]any{"size": "8G", "links_down": 2}},
	}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("stored results = %+v\nwant             %+v", rows, want)
	}
	e := rep.Events[0]
	if e.Signature != "preflight:nccl_bandwidth_low" || e.Attributes[AttrValue] != 210.5 ||
		e.Attributes[AttrThreshold] != 450.0 || e.Attributes[AttrUnit] != "GB/s" {
		t.Errorf("event = %+v", e)
	}
}

func TestRunChecksInOrder(t *testing.T) {
	s, machineID := newStore(t)
	var order []string
	var checks []profile.Check
	for _, name := range []string{"inventory", "dcgm_diag_r2", "row_remap_ecc", "matmul_checksum"} {
		checks = append(checks, funcCheck{name, func(ctx context.Context) ([]profile.CheckResult, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Errorf("check %s ran without a deadline", name)
			}
			order = append(order, name)
			return []profile.CheckResult{pass("")}, nil
		}})
	}
	rep, err := Run(context.Background(), testConfig(machineID), s, suiteOf(checks...))
	if err != nil || rep.Outcome != store.PreflightPass {
		t.Fatalf("Run = %s, %v", rep.Outcome, err)
	}
	if got := strings.Join(order, ","); got != "inventory,dcgm_diag_r2,row_remap_ecc,matmul_checksum" {
		t.Errorf("checks ran as %s", got)
	}
}

func TestRunDefaults(t *testing.T) {
	// No clock, ID generator, logger or timeout: the defaults must work and
	// give a valid event.
	s, machineID := newStore(t)
	start := time.Now()
	rep, err := Run(context.Background(),
		Config{MachineID: machineID, RunID: testRun, Trigger: store.TriggerNew},
		s, suiteOf(returns("matmul_checksum", failed("gpu0", "matmul_checksum_mismatch"), failed("gpu1", "matmul_checksum_mismatch"))))
	if err != nil || rep.Outcome != store.PreflightFail || len(rep.Events) != 2 {
		t.Fatalf("Run = %+v, %v", rep, err)
	}
	if rep.Events[0].ID == rep.Events[1].ID || len(rep.Events[0].ID) != 36 {
		t.Errorf("event IDs are not fresh UUIDs: %q, %q", rep.Events[0].ID, rep.Events[1].ID)
	}
	for _, e := range rep.Events {
		if err := e.Validate(); err != nil {
			t.Errorf("event does not validate: %v", err)
		}
		if e.Time.Before(start) || e.Time.After(time.Now()) {
			t.Errorf("event time %s is not now", e.Time)
		}
	}
}

func TestRunWithStubSuiteIsError(t *testing.T) {
	// The check contract's placeholder (profile.StubSuite, which the built-in
	// profiles use until their checks land) returns ErrNotImplemented from
	// every check, so a run ends in ERROR with nothing recorded as failed.
	ctx := context.Background()
	s, machineID := newStore(t)
	p := testProfile{name: "runner-test", suite: profile.StubSuite("stub-v1", "inventory", "row_remap_ecc", "matmul_checksum")}
	rep, err := Run(ctx, testConfig(machineID), s, p)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Outcome != store.PreflightError || len(rep.Errors) != 3 || len(rep.Results) != 3 || len(rep.Events) != 0 {
		t.Fatalf("report = %+v, want ERROR from three checks", rep)
	}
	for _, e := range rep.Errors {
		if !errors.Is(e.Err, profile.ErrNotImplemented) {
			t.Errorf("check %s: %v, want ErrNotImplemented", e.Check, e.Err)
		}
	}
	runs, _ := s.ListPreflightRuns(ctx, machineID, 0)
	if len(runs) != 1 || runs[0].Result != store.PreflightError || runs[0].SuiteVersion != "stub-v1" {
		t.Errorf("stored runs = %+v", runs)
	}
	if code := ExitCode(rep.Outcome, err); code != ExitError {
		t.Errorf("exit code %d, want %d", code, ExitError)
	}
}

// failingWriter fails the named NodeWriter method.
type failingWriter struct {
	store.NodeWriter
	fail string
	// calls records the preflight writes that were attempted.
	calls []string
}

var errStoreDown = errors.New("spanner: unavailable")

func (f *failingWriter) StartPreflightRun(ctx context.Context, run store.PreflightRun) error {
	f.calls = append(f.calls, "start")
	if f.fail == "start" {
		return errStoreDown
	}
	return f.NodeWriter.StartPreflightRun(ctx, run)
}

func (f *failingWriter) AppendEvents(ctx context.Context, evs []events.Event) error {
	f.calls = append(f.calls, "events")
	if f.fail == "events" {
		return errStoreDown
	}
	return f.NodeWriter.AppendEvents(ctx, evs)
}

func (f *failingWriter) FinishPreflightRun(ctx context.Context, run store.PreflightRun, results []store.PreflightResult) error {
	f.calls = append(f.calls, "finish")
	if f.fail == "finish" {
		return errStoreDown
	}
	return f.NodeWriter.FinishPreflightRun(ctx, run, results)
}

func TestRunStoreFailure(t *testing.T) {
	failing := suiteOf(returns("matmul_checksum", failed("gpu3", "matmul_checksum_mismatch")))
	passing := suiteOf(returns("matmul_checksum", pass("gpu3")))
	tests := []struct {
		name     string
		fail     string
		p        testProfile
		calls    string
		ran      bool // whether the checks ran
		finished bool // whether the run got a result
		events   int
	}{
		{"start fails", "start", failing, "start", false, false, 0},
		// Events go first: if they cannot be written the run stays unfinished.
		{"append events fails", "events", failing, "start,events", true, false, 0},
		{"finish fails after a failure", "finish", failing, "start,events,finish", true, false, 1},
		{"finish fails after a pass", "finish", passing, "start,finish", true, false, 0},
		{"nothing fails", "", failing, "start,events,finish", true, true, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, machineID := newStore(t)
			ran := false
			p := tc.p
			inner := p.suite.Checks()[0]
			p.suite = testSuite{testVersion, []profile.Check{funcCheck{inner.Name(), func(ctx context.Context) ([]profile.CheckResult, error) {
				ran = true
				return inner.Run(ctx)
			}}}}
			w := &failingWriter{NodeWriter: s, fail: tc.fail}

			rep, err := Run(ctx, testConfig(machineID), w, p)
			if tc.fail == "" {
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
			} else {
				if !errors.Is(err, errStoreDown) {
					t.Fatalf("Run error = %v, want the store's error", err)
				}
				if code := ExitCode(rep.Outcome, err); code != ExitError {
					t.Errorf("exit code %d for a store failure, want %d", code, ExitError)
				}
			}
			if got := strings.Join(w.calls, ","); got != tc.calls {
				t.Errorf("store calls = %s, want %s", got, tc.calls)
			}
			if ran != tc.ran {
				t.Errorf("checks ran = %v, want %v", ran, tc.ran)
			}
			runs, _ := s.ListPreflightRuns(ctx, machineID, 0)
			if finished := len(runs) == 1 && runs[0].Result != ""; finished != tc.finished {
				t.Errorf("stored runs = %+v, want finished=%v", runs, tc.finished)
			}
			evs, _ := s.ListEvents(ctx, store.EventFilter{MachineID: machineID})
			if len(evs) != tc.events {
				t.Errorf("stored %d events, want %d", len(evs), tc.events)
			}
		})
	}
}

func TestRunUnknownMachineAndRepeatedRun(t *testing.T) {
	ctx := context.Background()
	s, machineID := newStore(t)
	p := suiteOf(returns("inventory", pass("")))

	if _, err := Run(ctx, testConfig("no-such-machine"), s, p); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown machine: %v, want ErrNotFound", err)
	}
	if _, err := Run(ctx, testConfig(machineID), s, p); err != nil {
		t.Fatalf("first run: %v", err)
	}
	// The same run ID again (a restarted pod) is refused by the store and
	// leaves the first result alone.
	failing := suiteOf(returns("inventory", failed("", "inventory_mismatch")))
	if _, err := Run(ctx, testConfig(machineID), s, failing); err == nil {
		t.Error("a second run with the same ID was accepted")
	}
	runs, _ := s.ListPreflightRuns(ctx, machineID, 0)
	if len(runs) != 1 || runs[0].Result != store.PreflightPass {
		t.Errorf("stored runs = %+v", runs)
	}
	if evs, _ := s.ListEvents(ctx, store.EventFilter{MachineID: machineID}); len(evs) != 0 {
		t.Errorf("the refused run wrote events: %+v", evs)
	}
}

func TestRunCancelled(t *testing.T) {
	s, machineID := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	blocked := funcCheck{"dcgm_diag_r2", func(ctx context.Context) ([]profile.CheckResult, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	go func() {
		<-started
		cancel()
	}()
	rep, err := Run(ctx, testConfig(machineID), s, suiteOf(blocked, returns("inventory", pass(""))))
	if err != nil {
		t.Fatalf("Run: %v", err) // memstore ignores the context, so the ERROR is recorded
	}
	if rep.Outcome != store.PreflightError || len(rep.Errors) != 2 {
		t.Errorf("report = %+v, want ERROR for both checks", rep)
	}
}

func TestRunRejectsBadConfig(t *testing.T) {
	s, machineID := newStore(t)
	p := suiteOf(returns("inventory", pass("")))
	good := testConfig(machineID)
	mutate := map[string]func(*Config){
		"no machine":       func(c *Config) { c.MachineID = "" },
		"no run":           func(c *Config) { c.RunID = "" },
		"no trigger":       func(c *Config) { c.Trigger = "" },
		"unknown trigger":  func(c *Config) { c.Trigger = "WHENEVER" },
		"lower-case":       func(c *Config) { c.Trigger = "new" },
		"negative timeout": func(c *Config) { c.CheckTimeout = -time.Second },
	}
	for name, m := range mutate {
		c := good
		m(&c)
		if _, err := Run(context.Background(), c, s, p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Run(context.Background(), good, nil, p); err == nil {
		t.Error("nil store accepted")
	}
	if _, err := Run(context.Background(), good, s, nil); err == nil {
		t.Error("nil profile accepted")
	}
	if _, err := Run(context.Background(), good, s, testProfile{name: "no-suite"}); err == nil {
		t.Error("profile without a suite accepted")
	}
	if runs, _ := s.ListPreflightRuns(context.Background(), machineID, 0); len(runs) != 0 {
		t.Errorf("rejected configs started runs: %+v", runs)
	}
	for _, tr := range []store.PreflightTrigger{store.TriggerNew, store.TriggerPostRepair, store.TriggerPeriodic, store.TriggerManual} {
		if !ValidTrigger(tr) {
			t.Errorf("%s should be valid", tr)
		}
	}
}

func TestFailureName(t *testing.T) {
	long := strings.Repeat("x", 80)
	tests := []struct {
		check, failure, want string
	}{
		{"matmul_checksum", "matmul_checksum_mismatch", "matmul_checksum_mismatch"},
		{"matmul_checksum", "", "matmul_checksum_failed"},
		{"dcgm_diag_r2", "", "dcgm_diag_r2_failed"},
		{"NCCL all-reduce", "", "nccl_all_reduce_failed"},
		{"inventory", "Wrong VBIOS: 96.00.5E", "wrong_vbios__96_00_5e"},
		{"inventory", "preflight:nested", "preflight_nested"},
		{"inventory", "über", "_ber"},
		{"inventory", "---", "check_failed"},
		{"", "", "_failed"},
		{"inventory", long, strings.Repeat("x", 54)},
		{long, "", strings.Repeat("x", 54)},
	}
	for _, tc := range tests {
		got := FailureName(tc.check, tc.failure)
		if got != tc.want {
			t.Errorf("FailureName(%q, %q) = %q, want %q", tc.check, tc.failure, got, tc.want)
		}
		sig := preflight.FailureSignature(got)
		if err := sig.Validate(); err != nil {
			t.Errorf("FailureName(%q, %q) gives an invalid signature: %v", tc.check, tc.failure, err)
		}
		if again := FailureName(tc.check, tc.failure); again != got {
			t.Errorf("FailureName(%q, %q) is not stable", tc.check, tc.failure)
		}
	}
}

func TestRunLogsPerCheckResults(t *testing.T) {
	s, machineID := newStore(t)
	var buf bytes.Buffer
	cfg := testConfig(machineID)
	cfg.Logger = slog.New(slog.NewJSONHandler(&buf, nil))
	_, err := Run(context.Background(), cfg, s, suiteOf(
		returns("matmul_checksum", pass("gpu0"), failed("gpu1", "matmul_checksum_mismatch")),
		fails("dcgm_diag_r2", errors.New("dcgmi: host engine is not running")),
	))
	if err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		`"msg":"preflight started"`, `"run":"run-1"`, `"node":"k3d-agent-0"`,
		`"msg":"check result","machine":"` + machineID + `","run":"run-1","node":"k3d-agent-0","check":"matmul_checksum","device":"gpu0","passed":true`,
		`"device":"gpu1","passed":false,"failure":"matmul_checksum_mismatch"`,
		`"msg":"check could not run"`, `host engine is not running`,
		`"msg":"preflight finished"`, `"result":"ERROR"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s:\n%s", want, out)
		}
	}
}
