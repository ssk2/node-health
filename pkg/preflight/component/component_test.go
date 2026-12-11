package component

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
)

// call is one invocation of the binary seen by a fake runner.
type call struct {
	args, env []string
}

// fakeRunner answers with a canned document per check name.
type fakeRunner struct {
	// docs maps the value of --checks to what the binary prints.
	docs map[string]string
	// err, when set, is returned in place of any document.
	err error
	// block makes Run wait for the context to end, as a hung binary would.
	block bool
	calls []call
}

func (f *fakeRunner) Run(ctx context.Context, args, env []string) ([]byte, error) {
	f.calls = append(f.calls, call{args, env})
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.err != nil {
		return nil, f.err
	}
	name := flagValue(args, "--checks")
	doc, ok := f.docs[name]
	if !ok {
		return nil, fmt.Errorf("fake runner: no document for %q", name)
	}
	return []byte(doc), nil
}

func flagValue(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// doc builds a schema version 1 document for one check.
func doc(check, status, message string, injections []string, results ...map[string]any) string {
	if injections == nil {
		injections = []string{}
	}
	if results == nil {
		results = []map[string]any{}
	}
	for _, r := range results {
		r["check"] = check
	}
	b, err := json.Marshal(map[string]any{
		"schema_version": 1,
		"tool":           "node-component-preflight",
		"tool_version":   "0.1.0",
		"seed":           1,
		"injected":       len(injections) > 0,
		"injections":     injections,
		"checks": []map[string]any{
			{"name": check, "status": status, "message": message, "duration_ms": 12},
		},
		"results": results,
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func passed(device string, value float64, unit string) map[string]any {
	return map[string]any{"device": device, "passed": true, "value": value, "unit": unit,
		"details": map[string]any{"pinned": true}, "injected": false}
}

func failedResult(device, failure string, injected bool) map[string]any {
	return map[string]any{"device": device, "passed": false, "failure": failure,
		"value": 10.0, "threshold": 50.0, "unit": "iterations/s",
		"details": map[string]any{"digest": "00ff"}, "injected": injected}
}

func runOne(t *testing.T, cfg Config, name string) ([]profile.CheckResult, error) {
	t.Helper()
	checks := Checks(cfg, name)
	if len(checks) != 1 || checks[0].Name() != name {
		t.Fatalf("Checks(%q) = %v", name, checks)
	}
	return checks[0].Run(context.Background())
}

func TestCheckPass(t *testing.T) {
	f := &fakeRunner{docs: map[string]string{
		CheckCPUCompute: doc(CheckCPUCompute, "completed", "", nil,
			passed("*", 9000, "iterations/s"), passed("cpu0", 9100, "iterations/s"), passed("cpu1", 8900, "iterations/s")),
	}}
	got, err := runOne(t, Config{Runner: f}, CheckCPUCompute)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d results, want 3", len(got))
	}
	for i, want := range []string{events.NodeLevelDevice, "cpu0", "cpu1"} {
		r := got[i]
		if r.DeviceID != want || !r.Passed || r.Failure != "" {
			t.Errorf("result %d = %+v, want a pass on %s", i, r, want)
		}
		if r.Value == nil || r.Unit != "iterations/s" || r.Threshold != nil {
			t.Errorf("result %d: value %v threshold %v unit %q", i, r.Value, r.Threshold, r.Unit)
		}
		if r.Details["pinned"] != true {
			t.Errorf("result %d: details %v", i, r.Details)
		}
		if _, ok := r.Details[DetailInjected]; ok {
			t.Errorf("result %d is marked injected", i)
		}
	}
	if *got[1].Value != 9100 {
		t.Errorf("cpu0 value = %v", *got[1].Value)
	}
}

func TestCheckFailPerDevice(t *testing.T) {
	f := &fakeRunner{docs: map[string]string{
		CheckCPUCompute: doc(CheckCPUCompute, "completed", "", nil,
			passed("*", 9000, "iterations/s"), passed("cpu0", 9100, "iterations/s"),
			failedResult("cpu3", FailureCPUDigestMismatch, false),
			failedResult("cpu5", FailureCPUCoreSlow, false)),
	}}
	got, err := runOne(t, Config{Runner: f}, CheckCPUCompute)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		device, failure string
		passed          bool
	}
	var rows []row
	for _, r := range got {
		rows = append(rows, row{r.DeviceID, r.Failure, r.Passed})
	}
	want := []row{{"*", "", true}, {"cpu0", "", true},
		{"cpu3", FailureCPUDigestMismatch, false}, {"cpu5", FailureCPUCoreSlow, false}}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
	bad := got[2]
	if *bad.Value != 10 || *bad.Threshold != 50 || bad.Details["digest"] != "00ff" {
		t.Errorf("cpu3 = %+v", bad)
	}
}

func TestCheckInjected(t *testing.T) {
	spec := "cpu_compute:cpu3:bitflip:0"
	d := doc(CheckCPUCompute, "completed", "", []string{spec},
		passed("*", 9000, "iterations/s"), failedResult("cpu3", FailureCPUDigestMismatch, true))

	// Asked for: the fault goes to the binary with the switch that allows
	// it, and the result is marked.
	f := &fakeRunner{docs: map[string]string{CheckCPUCompute: d, CheckMemoryPattern: doc(CheckMemoryPattern, "completed", "", nil, passed("*", 5, "GB/s"))}}
	cfg := Config{Runner: f, InjectFaults: []string{"cpu_compute:cpu3"}}
	got, err := runOne(t, cfg, CheckCPUCompute)
	if err != nil {
		t.Fatal(err)
	}
	if got[1].Failure != FailureCPUDigestMismatch || got[1].Details[DetailInjected] != true {
		t.Errorf("cpu3 = %+v, want an injected failure", got[1])
	}
	if _, ok := got[0].Details[DetailInjected]; ok {
		t.Errorf("the node result is marked injected: %+v", got[0])
	}
	c := f.calls[0]
	if flagValue(c.args, "--inject-fault") != "cpu_compute:cpu3" {
		t.Errorf("args = %v, want --inject-fault", c.args)
	}
	if !slices.Contains(c.env, EnvAllowInjection+"=1") {
		t.Errorf("env = %v, want %s=1", c.env, EnvAllowInjection)
	}

	// A check the fault does not name runs clean: no flag, no switch.
	if _, err := runOne(t, cfg, CheckMemoryPattern); err != nil {
		t.Fatal(err)
	}
	c = f.calls[1]
	if slices.Contains(c.args, "--inject-fault") || len(c.env) != 0 {
		t.Errorf("memory_pattern got injection: args %v env %v", c.args, c.env)
	}

	// Not asked for: a document that says "injected" is refused, so a faked
	// fault can never be recorded as a real one.
	_, err = runOne(t, Config{Runner: &fakeRunner{docs: map[string]string{CheckCPUCompute: d}}}, CheckCPUCompute)
	if err == nil || !strings.Contains(err.Error(), "injected") {
		t.Errorf("err = %v, want a refusal of the injected document", err)
	}
}

func TestCheckErrors(t *testing.T) {
	good := doc(CheckMemoryPattern, "completed", "", nil, passed("*", 5, "GB/s"))
	mutate := func(edit func(m map[string]any)) string {
		var m map[string]any
		if err := json.Unmarshal([]byte(good), &m); err != nil {
			panic(err)
		}
		edit(m)
		b, _ := json.Marshal(m)
		return string(b)
	}
	first := func(m map[string]any) map[string]any { return m["results"].([]any)[0].(map[string]any) }

	tests := []struct {
		name string
		// check defaults to memory_pattern.
		check string
		doc   string
		err   error
		want  string
	}{
		{name: "unavailable GPU stressor", check: CheckGPUHBMBandwidth,
			doc:  doc(CheckGPUHBMBandwidth, "unavailable", "gpu_hbm_bandwidth is not available: cannot load libcuda.so.1", nil),
			want: "cannot load libcuda.so.1"},
		{name: "malformed output", doc: `{"schema_version": 1, "tool": `, want: "not the JSON document"},
		{name: "not JSON at all", doc: "Segmentation fault", want: "not the JSON document"},
		{name: "empty output", doc: " \n", want: "printed nothing"},
		{name: "unknown schema version", doc: mutate(func(m map[string]any) { m["schema_version"] = 2 }),
			want: "schema version 2 is not supported"},
		{name: "unknown schema version with unknown fields",
			doc: `{"schema_version": 7, "verdict": "fine"}`, want: "schema version 7 is not supported"},
		{name: "no schema version", doc: `{"results": []}`, want: "no schema_version"},
		{name: "unknown field", doc: mutate(func(m map[string]any) { m["extra"] = true }), want: "unknown field"},
		{name: "unknown result field", doc: mutate(func(m map[string]any) { first(m)["verdict"] = "ok" }), want: "unknown field"},
		{name: "wrong type", doc: mutate(func(m map[string]any) { first(m)["passed"] = "yes" }), want: "does not match schema"},
		{name: "trailing data", doc: good + `{"more": 1}`, want: "not the JSON document"},
		{name: "non-zero exit", err: errors.New("node-component-preflight exited with status 2: unknown argument"),
			want: "exited with status 2"},
		{name: "another check's document", doc: doc(CheckCPUCompute, "completed", "", nil, passed("*", 1, "")),
			want: "want only memory_pattern"},
		{name: "a result for another check", doc: mutate(func(m map[string]any) { first(m)["check"] = "cpu_compute" }),
			want: `a result for check "cpu_compute"`},
		{name: "completed with no results", doc: doc(CheckMemoryPattern, "completed", "", nil), want: "no results"},
		{name: "timed out with no results", doc: doc(CheckMemoryPattern, "timed_out", "2 of 6 passes", nil), want: "ran out of time: 2 of 6 passes"},
		{name: "cancelled", doc: doc(CheckMemoryPattern, "cancelled", "SIGTERM", nil), want: "cancelled"},
		{name: "could not run", doc: doc(CheckMemoryPattern, "error", "could not allocate 1099511627776 bytes", nil),
			want: "could not run: could not allocate"},
		{name: "unknown status", doc: doc(CheckMemoryPattern, "skipped", "", nil), want: `unknown check status "skipped"`},
		{name: "failed with no failure name", doc: mutate(func(m map[string]any) { first(m)["passed"] = false }),
			want: "no failure name"},
		{name: "passed with a failure name", doc: mutate(func(m map[string]any) { first(m)["failure"] = "memory_miscompare" }),
			want: "passed but has failure"},
		{name: "failure name that cannot be a signature", doc: mutate(func(m map[string]any) {
			first(m)["passed"] = false
			first(m)["failure"] = "Memory-Miscompare"
		}), want: "cannot be a signature"},
		{name: "failure name too long", doc: mutate(func(m map[string]any) {
			first(m)["passed"] = false
			first(m)["failure"] = strings.Repeat("a", 55)
		}), want: "cannot be a signature"},
		{name: "two results for one device", doc: doc(CheckMemoryPattern, "completed", "", nil,
			passed("*", 5, "GB/s"), passed("*", 6, "GB/s")), want: "two results for device *"},
		{name: "no device", doc: mutate(func(m map[string]any) { first(m)["device"] = "" }), want: "no device"},
		{name: "a pass in a timed-out check", doc: doc(CheckMemoryPattern, "timed_out", "late", nil, passed("*", 5, "GB/s")),
			want: "passed in a check that ran out of time"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			check := tc.check
			if check == "" {
				check = CheckMemoryPattern
			}
			f := &fakeRunner{docs: map[string]string{check: tc.doc}, err: tc.err}
			got, err := runOne(t, Config{Runner: f}, check)
			if err == nil {
				t.Fatalf("got results %+v, want an error containing %q", got, tc.want)
			}
			if got != nil {
				t.Errorf("results %+v returned with an error", got)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), check) {
				t.Errorf("err = %v, want it to name %s and contain %q", err, check, tc.want)
			}
		})
	}
}

// A fault found before the time budget ran out is reported, not lost in an
// error.
func TestCheckTimedOutWithAFault(t *testing.T) {
	f := &fakeRunner{docs: map[string]string{
		CheckMemoryPattern: doc(CheckMemoryPattern, "timed_out", "stopped after 3 of 6 passes", nil,
			failedResult("*", FailureMemoryMiscompare, false)),
	}}
	got, err := runOne(t, Config{Runner: f}, CheckMemoryPattern)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Failure != FailureMemoryMiscompare || got[0].Details[DetailStatus] != "timed_out" {
		t.Errorf("got %+v", got)
	}
}

func TestCheckTimeout(t *testing.T) {
	f := &fakeRunner{block: true}
	cfg := Config{Runner: f, TimeBudget: 20 * time.Millisecond, Grace: 20 * time.Millisecond}
	start := time.Now()
	_, err := runOne(t, cfg, CheckStorageScratch)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "did not finish within 40ms") {
		t.Fatalf("err = %v, want a timeout after 40ms", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %s", took)
	}

	// The caller's cancellation is passed through and is not called a timeout.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = Checks(Config{Runner: &fakeRunner{block: true}}, CheckStorageScratch)[0].Run(ctx)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "did not finish") {
		t.Errorf("err = %v, want the cancellation", err)
	}
}

func TestArgs(t *testing.T) {
	full := Config{
		TimeBudget: 90 * time.Second, Threads: 16, Seed: 7,
		CPUIterations: 64, CPUSlowFraction: 0.25,
		MemoryBytes: 8 << 30, MemoryMinGBps: 12.5,
		ScratchDir: "/scratch", StorageBytes: 1 << 30, StorageMinMBps: 400,
		GPUMemoryFraction: 0.5, GPUMemoryMinGBps: 1000,
		GPUMatrixSize: 2048, GPURounds: 8, GPUCycles: 2, GPUSlowFraction: 0.25, GPUMinRate: 100,
		GPUSoakTime: 90 * time.Second, GPUSoakMatrixSize: 4096, GPUSoakRounds: 4, GPUMaxTempC: 85,
		GPUNVLinkBytes: 1 << 28, GPUNVLinkMinGBps: 20,
		DCGMLevel: 3, DCGMHost: "engine:5555", DCGMI: "/usr/bin/dcgmi",
		InjectFaults: []string{"cpu_compute:cpu3", "storage_scratch:*:bitflip:2", "cpu_compute:cpu1:slow",
			"gpu_tensor_core:gpu1", "gpu_power_thermal_soak:gpu0:slow"},
	}
	tests := []struct {
		name  string
		cfg   Config
		check string
		want  string
	}{
		{"defaults", Config{}, CheckCPUCompute, "--checks cpu_compute --time-budget 60000ms"},
		{"cpu", full, CheckCPUCompute, "--checks cpu_compute --time-budget 90000ms --threads 16 --seed 7 " +
			"--cpu-iterations 64 --cpu-slow-fraction 0.25 --inject-fault cpu_compute:cpu3 --inject-fault cpu_compute:cpu1:slow"},
		{"memory", full, CheckMemoryPattern, "--checks memory_pattern --time-budget 90000ms --threads 16 --seed 7 " +
			"--memory-bytes 8589934592 --memory-min-gbps 12.5"},
		{"storage", full, CheckStorageScratch, "--checks storage_scratch --time-budget 90000ms --threads 16 --seed 7 " +
			"--scratch-dir /scratch --storage-bytes 1073741824 --storage-min-mbps 400 --inject-fault storage_scratch:*:bitflip:2"},
		{"gpu defaults", Config{}, CheckGPUPowerThermalSoak, "--checks gpu_power_thermal_soak --time-budget 60000ms"},
		{"gpu memory", full, CheckGPUHBMBandwidth, "--checks gpu_hbm_bandwidth --time-budget 90000ms --threads 16 --seed 7 " +
			"--gpu-memory-fraction 0.5 --gpu-memory-min-gbps 1000"},
		{"gpu tensor", full, CheckGPUTensorCore, "--checks gpu_tensor_core --time-budget 90000ms --threads 16 --seed 7 " +
			"--gpu-matrix-size 2048 --gpu-rounds 8 --gpu-cycles 2 --gpu-slow-fraction 0.25 --gpu-min-rate 100 " +
			"--inject-fault gpu_tensor_core:gpu1"},
		{"gpu soak", full, CheckGPUPowerThermalSoak, "--checks gpu_power_thermal_soak --time-budget 90000ms --threads 16 --seed 7 " +
			"--gpu-soak-time 90000ms --gpu-soak-matrix-size 4096 --gpu-soak-rounds 4 --gpu-slow-fraction 0.25 --gpu-max-temp 85 " +
			"--inject-fault gpu_power_thermal_soak:gpu0:slow"},
		{"gpu nvlink", full, CheckGPUNVLinkBandwidth, "--checks gpu_nvlink_bandwidth --time-budget 90000ms --threads 16 --seed 7 " +
			"--gpu-nvlink-bytes 268435456 --gpu-nvlink-min-gbps 20 --gpu-slow-fraction 0.25"},
		{"gpu dcgm", full, CheckGPUDCGMDiag, "--checks gpu_dcgm_diag --time-budget 90000ms --threads 16 --seed 7 " +
			"--dcgm-level 3 --dcgm-host engine:5555 --dcgmi /usr/bin/dcgmi"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(tc.cfg.args(tc.check), " "); got != tc.want {
				t.Errorf("args =\n  %s\nwant\n  %s", got, tc.want)
			}
		})
	}
}

func TestChecksAndSuites(t *testing.T) {
	names := func(checks []profile.Check) []string {
		var out []string
		for _, c := range checks {
			out = append(out, c.Name())
		}
		return out
	}
	if got := names(Checks(Config{})); !reflect.DeepEqual(got, HostChecks()) {
		t.Errorf("Checks() = %v, want the host checks %v", got, HostChecks())
	}
	all := append(HostChecks(), GPUChecks()...)
	if got := names(Checks(Config{}, all...)); !reflect.DeepEqual(got, all) {
		t.Errorf("Checks(all) = %v", got)
	}
	if len(all) != 8 {
		t.Errorf("%d check names, want 8", len(all))
	}

	s := Suite(Config{})
	if s.Version() != SuiteVersion || len(s.Checks()) != 3 {
		t.Errorf("Suite = %s with %d checks", s.Version(), len(s.Checks()))
	}
	base := suite{"fake-h100-v1", Checks(Config{}, "inventory")}
	ext := Extend(base, Config{}, CheckCPUCompute)
	if ext.Version() != "fake-h100-v1+component-v1" {
		t.Errorf("extended version = %q", ext.Version())
	}
	if got := names(ext.Checks()); !reflect.DeepEqual(got, []string{"inventory", CheckCPUCompute}) {
		t.Errorf("extended checks = %v", got)
	}
	if len(base.Checks()) != 1 {
		t.Errorf("Extend changed the base suite")
	}
}

// Every name this package can put in a signature fits in one.
func TestFailureNamesAreValidSignatures(t *testing.T) {
	seen := map[string]bool{}
	for _, f := range Failures() {
		if err := events.PreflightSignature(f).Validate(); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		if seen[f] {
			t.Errorf("%s is listed twice", f)
		}
		seen[f] = true
	}
	if len(seen) != 25 {
		t.Errorf("%d failure names, want the 25 of preflight-rs/src/checks.rs", len(seen))
	}
}
