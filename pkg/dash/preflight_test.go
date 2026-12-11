package dash

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/preflight/runner"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

func f(v float64) *float64 { return &v }

func TestBuildRun(t *testing.T) {
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	run := store.PreflightRun{MachineID: "m1", RunID: "r1", Trigger: store.TriggerPostRepair, SuiteVersion: "s-v1",
		StartedAt: start, FinishedAt: start.Add(9 * time.Second), Result: store.PreflightError}
	v := buildRun(store.Machine{ID: "m1", NodeName: "gpu-0"}, run, []store.PreflightResult{
		{CheckName: "inventory", DeviceID: events.NodeLevelDevice, Passed: true, Value: f(8), Threshold: f(8), Unit: "gpus"},
		{CheckName: "memory_pattern", DeviceID: events.NodeLevelDevice, Passed: false, Value: f(3), Unit: "miscompares",
			Details: map[string]any{"first": []any{map[string]any{"offset": float64(64)}}, "bytes": float64(1024)}},
		{CheckName: "gpu_tensor_core", DeviceID: events.NodeLevelDevice, Details: map[string]any{runner.DetailError: "no GPU"}},
		{CheckName: "cpu_compute", DeviceID: "cpu3", Passed: true, Value: f(11538.5), Unit: "iterations/s"},
	})
	if v.Result != "ERROR" || v.Took != "9s" || v.Passed != 2 || v.Failed != 1 || v.Errors != 1 {
		t.Fatalf("view = %+v", v)
	}
	var order []string
	for _, r := range v.Results {
		order = append(order, r.Check+"/"+r.Outcome)
	}
	if got := strings.Join(order, " "); got != "gpu_tensor_core/ERROR memory_pattern/FAIL cpu_compute/PASS inventory/PASS" {
		t.Errorf("order = %s", got)
	}
	e, fail, cpu, inv := v.Results[0], v.Results[1], v.Results[2], v.Results[3]
	if e.Error != "no GPU" || len(e.Details) != 0 {
		t.Errorf("error row = %+v", e)
	}
	if fail.Value != "3 miscompares" || len(fail.Details) != 2 || fail.Details[0] != (DetailRow{"bytes", "1024"}) ||
		fail.Details[1] != (DetailRow{"first", `[{"offset":64}]`}) {
		t.Errorf("failed row = %+v", fail)
	}
	if cpu.Device != "cpu3" || cpu.Value != "11538.5 iterations/s" || cpu.Threshold != "" {
		t.Errorf("cpu row = %+v", cpu)
	}
	if inv.Device != "" || inv.Value != "8 gpus" || inv.Threshold != "8 gpus" {
		t.Errorf("inventory row = %+v", inv)
	}

	running := buildRun(store.Machine{ID: "m1"}, store.PreflightRun{RunID: "r2", StartedAt: start}, nil)
	if running.Result != "RUNNING" || running.Took != "" {
		t.Errorf("running view = %+v", running)
	}
}

func TestPreflightRunPage(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	m, err := s.RegisterMachine(ctx, store.Registration{
		AcceleratorProfile: "fake-h100-8", HostSerial: "H1", NodeName: "gpu-0", NodeUID: "u1", SeenAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	run := store.PreflightRun{MachineID: m.ID, RunID: "run-1", Trigger: store.TriggerNew, SuiteVersion: "s-v1", StartedAt: time.Now().Add(-time.Minute)}
	if err := s.StartPreflightRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	run.FinishedAt, run.Result = time.Now(), store.PreflightFail
	if err := s.FinishPreflightRun(ctx, run, []store.PreflightResult{
		{MachineID: m.ID, RunID: "run-1", CheckName: "inventory", DeviceID: events.NodeLevelDevice, Passed: true},
		{MachineID: m.ID, RunID: "run-1", CheckName: "memory_pattern", DeviceID: events.NodeLevelDevice, Value: f(3), Unit: "miscompares"},
	}); err != nil {
		t.Fatal(err)
	}
	h, err := New(s, Options{})
	if err != nil {
		t.Fatal(err)
	}

	code, body := get(t, h, RunURL(m.ID, "run-1"))
	if code != 200 {
		t.Fatalf("status %d\n%s", code, body)
	}
	for _, want := range []string{"Preflight run", "memory_pattern", "3 miscompares", "inventory", "1 passed, 1 failed, 0 could not run", "/machines/" + m.ID} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if code, _ := get(t, h, "/fragments"+RunURL(m.ID, "run-1")); code != 200 {
		t.Errorf("fragment status %d", code)
	}
	if code, _ := get(t, h, RunURL(m.ID, "no-such-run")); code != 404 {
		t.Errorf("unknown run: status %d, want 404", code)
	}
	if code, _ := get(t, h, RunURL("no-such-machine", "run-1")); code != 404 {
		t.Errorf("unknown machine: status %d, want 404", code)
	}
	// The machine page links to the run.
	if _, body := get(t, h, "/machines/"+m.ID); !strings.Contains(body, RunURL(m.ID, "run-1")) {
		t.Error("the machine page does not link to the run")
	}
}
