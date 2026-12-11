package nvidia

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/preflight/runner"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

// The checks this profile implements: the default suite less the
// matmul_checksum slot.
var builtChecks = []string{CheckInventory, CheckRowRemapECC, CheckDriver, CheckXidClean}

func runCheck(t *testing.T, s *System, name string) ([]profile.CheckResult, error) {
	t.Helper()
	for _, c := range (suite{s}).Checks() {
		if c.Name() == name {
			return c.Run(ctx)
		}
	}
	t.Fatalf("no check %s", name)
	return nil, nil
}

// failures returns "device failure" for each failed result, sorted.
func failures(rs []profile.CheckResult) []string {
	var out []string
	for _, r := range rs {
		if !r.Passed {
			out = append(out, r.DeviceID+" "+r.Failure)
		}
	}
	sort.Strings(out)
	return out
}

func TestSuiteShape(t *testing.T) {
	e := newTestEnv(t)
	s := Profile{Sys: e.sys}.Preflight()
	if s.Version() != "nvidia-h100-v1" {
		t.Errorf("version %q", s.Version())
	}
	var names []string
	for _, c := range s.Checks() {
		names = append(names, c.Name())
	}
	if !reflect.DeepEqual(names, []string{"inventory", "row_remap_ecc", "driver", "xid_clean", "matmul_checksum"}) {
		t.Errorf("default checks = %v", names)
	}
	// The SDC check is a slot, not a check: it says so.
	if _, err := runCheck(t, e.sys, CheckMatmulChecksum); !errors.Is(err, profile.ErrNotImplemented) {
		t.Errorf("matmul_checksum: %v, want ErrNotImplemented", err)
	}
	// A deployment picks the checks by name; a name with nothing behind it
	// is not implemented rather than silently dropped.
	sys := FromEnv(func(k string) string {
		return map[string]string{EnvChecks: "inventory, driver ,nccl_allreduce"}[k]
	})
	checks := (suite{sys}).Checks()
	if len(checks) != 3 || checks[1].Name() != "driver" {
		t.Fatalf("checks = %v", checks)
	}
	if _, err := checks[2].Run(ctx); !errors.Is(err, profile.ErrNotImplemented) {
		t.Errorf("nccl_allreduce: %v, want ErrNotImplemented", err)
	}
}

func TestCheckInventory(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(*testing.T, *testEnv)
		passed bool
		value  float64
		detail string // a key that must be in the details
		err    bool
	}{
		{name: "eight registered GPUs", passed: true, value: 8},
		{name: "a GPU fell off the bus", value: 7, detail: "missing", setup: func(t *testing.T, e *testEnv) {
			e.smi.set("inventory", fixture(t, "inventory_lost.csv"))
			e.smi.fail("inventory", exit(15))
		}},
		{name: "a GPU listed as lost", value: 7, detail: "missing", setup: func(t *testing.T, e *testEnv) {
			e.smi.edit(t, "inventory", uuidOf(5)+", 1654922006696", "[GPU is lost], [GPU is lost]")
		}},
		{name: "a serial that was not registered", value: 8, detail: "unexpected", setup: func(t *testing.T, e *testEnv) {
			e.smi.edit(t, "inventory", "1654922006733", "1700000000009")
		}},
		{name: "wrong model", value: 8, detail: "wrong_model", setup: func(t *testing.T, e *testEnv) {
			e.smi.edit(t, "inventory", "7, "+uuidOf(7)+", 1654922006770, 00000000:D8:00.0, NVIDIA H100 80GB HBM3",
				"7, "+uuidOf(7)+", 1654922006770, 00000000:D8:00.0, NVIDIA A100-SXM4-80GB")
		}},
		{name: "no devices", value: 0, detail: "missing", setup: func(t *testing.T, e *testEnv) {
			e.smi.set("inventory", "No devices were found\n")
		}},
		{name: "nvidia-smi cannot run: the check errors, it does not fail", err: true, setup: func(t *testing.T, e *testEnv) {
			e.smi.fail("inventory", ErrSMINotFound)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.register(t)
			if tc.setup != nil {
				tc.setup(t, e)
			}
			// The preflight Job is another process: only the state
			// directory is shared with node-monitor.
			rs, err := runCheck(t, e.restarted(), CheckInventory)
			if tc.err {
				if err == nil {
					t.Fatal("want an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(rs) != 1 || rs[0].DeviceID != events.NodeLevelDevice {
				t.Fatalf("results = %+v", rs)
			}
			r := rs[0]
			if r.Passed != tc.passed || *r.Value != tc.value || *r.Threshold != 8 || r.Unit != "gpus" {
				t.Errorf("result = %+v (value %v)", r, *r.Value)
			}
			if !tc.passed && r.Failure != "inventory_mismatch" {
				t.Errorf("failure = %q", r.Failure)
			}
			if tc.detail != "" && r.Details[tc.detail] == nil {
				t.Errorf("details have no %q: %v", tc.detail, r.Details)
			}
		})
	}

	t.Run("one GPU on the integration node", func(t *testing.T) {
		e := newTestEnv(t)
		e.smi.set("inventory", fixture(t, "inventory_1.csv"))
		e.register(t)
		if rs, _ := runCheck(t, e.sys, CheckInventory); len(rs) != 1 || rs[0].Passed {
			t.Errorf("against the 8-GPU manifest it must fail: %+v", rs)
		}
		e.sys.ExpectedGPUs = 1
		if rs, _ := runCheck(t, e.sys, CheckInventory); len(rs) != 1 || !rs[0].Passed {
			t.Errorf("with the count overridden it must pass: %+v", rs)
		}
	})
	t.Run("no registered inventory: count and model only", func(t *testing.T) {
		e := newTestEnv(t)
		rs, err := runCheck(t, e.sys, CheckInventory)
		if err != nil || len(rs) != 1 || !rs[0].Passed || !strings.Contains(rs[0].Details["registered"].(string), "unknown") {
			t.Errorf("results = %+v, err %v", rs, err)
		}
	})
}

func TestCheckRowRemapECC(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T, *testEnv)
		want  []string
	}{
		{name: "clean"},
		{name: "pending on gpu4", want: []string{"gpu4 row_remap_pending"}, setup: func(t *testing.T, e *testEnv) {
			e.smi.edit(t, "remap", "00000000:86:00.0, 0, 0, No, No", "00000000:86:00.0, 1, 0, Yes, No")
		}},
		{name: "failure wins over pending", want: []string{"gpu5 row_remap_failure"}, setup: func(t *testing.T, e *testEnv) {
			e.smi.edit(t, "remap", "00000000:AF:00.0, 0, 0, No, No", "00000000:AF:00.0, 8, 8, Yes, Yes")
		}},
		{name: "uncorrected ECC on gpu1, pending on gpu7", want: []string{"gpu1 ecc_uncorrected", "gpu7 row_remap_pending"}, setup: func(t *testing.T, e *testEnv) {
			e.smi.edit(t, "health", "00000000:18:00.0, 43, 0, 0, 0, 0,", "00000000:18:00.0, 43, 0, 0, 2, 9,")
			e.smi.edit(t, "remap", "00000000:D8:00.0, 0, 0, No, No", "00000000:D8:00.0, 0, 1, Yes, No")
		}},
		{name: "only the aggregate count is non-zero: history, not a failure", setup: func(t *testing.T, e *testEnv) {
			e.smi.edit(t, "health", "00000000:18:00.0, 43, 0, 0, 0, 0,", "00000000:18:00.0, 43, 0, 0, 0, 9,")
		}},
		{name: "unknown values do not fail", setup: func(t *testing.T, e *testEnv) {
			e.smi.edit(t, "health", "00000000:18:00.0, 43, 0, 0, 0, 0,", "00000000:18:00.0, 43, [N/A], [N/A], [N/A], [N/A],")
			e.smi.edit(t, "remap", "00000000:86:00.0, 0, 0, No, No", "00000000:86:00.0, [N/A], [N/A], [N/A], [N/A]")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.register(t)
			if tc.setup != nil {
				tc.setup(t, e)
			}
			rs, err := runCheck(t, e.restarted(), CheckRowRemapECC)
			if err != nil {
				t.Fatal(err)
			}
			if len(rs) != 8 {
				t.Fatalf("%d results, want one per GPU", len(rs))
			}
			if got := failures(rs); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("failures %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("values and details", func(t *testing.T) {
		e := newTestEnv(t)
		e.register(t)
		e.smi.edit(t, "health", "00000000:18:00.0, 43, 0, 0, 0, 0,", "00000000:18:00.0, 43, 0, 0, 2, 9,")
		e.smi.edit(t, "remap", "00000000:86:00.0, 0, 0, No, No", "00000000:86:00.0, [N/A], [N/A], [N/A], [N/A]")
		e.sys.ECCUncorrectedMax = 1
		rs, _ := runCheck(t, e.sys, CheckRowRemapECC)
		ecc := rs[1]
		if ecc.Passed || *ecc.Value != 2 || *ecc.Threshold != 1 || ecc.Unit != "errors" || ecc.Details["ecc_uncorrected_aggregate"] != int64(9) {
			t.Errorf("gpu1 = %+v", ecc)
		}
		if u := rs[4].Details["unknown"]; !rs[4].Passed || !reflect.DeepEqual(u, []string{"remapped_correctable", "remapped_uncorrectable", "remap_pending", "remap_failure"}) {
			t.Errorf("gpu4 = %+v", rs[4])
		}
		e.sys.ECCUncorrectedMax = 2
		if rs, _ := runCheck(t, e.sys, CheckRowRemapECC); len(failures(rs)) != 0 {
			t.Errorf("within the threshold: %v", failures(rs))
		}
	})
	t.Run("a query that cannot run is an error", func(t *testing.T) {
		for _, kind := range []string{"health", "remap"} {
			e := newTestEnv(t)
			e.smi.set(kind, "")
			e.smi.fail(kind, exit(255))
			if _, err := runCheck(t, e.sys, CheckRowRemapECC); err == nil {
				t.Errorf("%s failing: want an error", kind)
			}
		}
	})
}

func TestCheckDriver(t *testing.T) {
	row := func(i int, cells string) (old, new string) {
		return uuidOf(i) + ", 550.90.07, 96.00.99.00.01, Enabled, Default, Enabled", uuidOf(i) + ", " + cells
	}
	tests := []struct {
		name  string
		setup func(*testing.T, *testEnv)
		want  []string
	}{
		{name: "golden"},
		{name: "one GPU on another driver", want: []string{"gpu3 driver_version_mismatch"}, setup: func(t *testing.T, e *testEnv) {
			o, n := row(3, "535.104.05, 96.00.99.00.01, Enabled, Default, Enabled")
			e.smi.edit(t, "driver", o, n)
		}},
		{name: "every GPU differs from the configured golden version", setup: func(t *testing.T, e *testEnv) { e.sys.DriverVersion = "560.35.03" },
			want: []string{"gpu0 driver_version_mismatch", "gpu1 driver_version_mismatch", "gpu2 driver_version_mismatch", "gpu3 driver_version_mismatch",
				"gpu4 driver_version_mismatch", "gpu5 driver_version_mismatch", "gpu6 driver_version_mismatch", "gpu7 driver_version_mismatch"}},
		{name: "driver version unreadable", want: []string{"gpu2 driver_version_unreadable"}, setup: func(t *testing.T, e *testEnv) {
			o, n := row(2, "[Unknown Error], 96.00.99.00.01, Enabled, Default, Enabled")
			e.smi.edit(t, "driver", o, n)
		}},
		{name: "modes drifted", want: []string{"gpu1 persistence_mode_unexpected", "gpu5 compute_mode_unexpected", "gpu6 ecc_disabled"}, setup: func(t *testing.T, e *testEnv) {
			o, n := row(1, "550.90.07, 96.00.99.00.01, Disabled, Default, Enabled")
			e.smi.edit(t, "driver", o, n)
			o, n = row(5, "550.90.07, 96.00.99.00.01, Enabled, Exclusive_Process, Enabled")
			e.smi.edit(t, "driver", o, n)
			o, n = row(6, "550.90.07, 96.00.99.00.01, Enabled, Default, Disabled")
			e.smi.edit(t, "driver", o, n)
		}},
		{name: "expected modes are configurable", setup: func(t *testing.T, e *testEnv) {
			o, n := row(1, "550.90.07, 96.00.99.00.01, Disabled, Exclusive_Process, Enabled")
			e.smi.edit(t, "driver", o, n)
			e.sys.PersistenceMode, e.sys.ComputeMode = "any", "any"
		}},
		{name: "modes not reported do not fail", setup: func(t *testing.T, e *testEnv) {
			o, n := row(1, "550.90.07, [N/A], [N/A], [N/A], [N/A]")
			e.smi.edit(t, "driver", o, n)
		}},
		{name: "CUDA version not reported", want: []string{"* cuda_version_unreadable"}, setup: func(t *testing.T, e *testEnv) {
			e.smi.set("version", "")
			e.smi.set("table", "")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.register(t)
			if tc.setup != nil {
				tc.setup(t, e)
			}
			rs, err := runCheck(t, e.sys, CheckDriver)
			if err != nil {
				t.Fatal(err)
			}
			if len(rs) != 9 || rs[8].DeviceID != events.NodeLevelDevice {
				t.Fatalf("%d results, want one per GPU and one for the node", len(rs))
			}
			if got := failures(rs); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("failures %v, want %v", got, tc.want)
			}
		})
	}
	e := newTestEnv(t)
	rs, _ := runCheck(t, e.sys, CheckDriver)
	if rs[8].Details["cuda_version"] != "12.4" || rs[0].Details["driver_version"] != "550.90.07" {
		t.Errorf("details: %v / %v", rs[8].Details, rs[0].Details)
	}
	e.smi.fail("driver", ErrSMINotFound)
	if _, err := runCheck(t, e.sys, CheckDriver); !errors.Is(err, ErrSMINotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestCheckXidClean(t *testing.T) {
	// The fixture's records are stamped 1205433 s (about 14 days) after
	// boot; the test node has been up 336 h, so they are about 1 h 10 min
	// old at testNow.
	boot := testNow.Add(-336 * time.Hour)
	xid79At := boot.Add(1205433481293 * time.Microsecond)

	t.Run("clean log", func(t *testing.T) {
		e := newTestEnv(t)
		e.register(t)
		e.kmsg.old = kmsgFixture(t)[:5]
		rs, err := runCheck(t, e.restarted(), CheckXidClean)
		if err != nil {
			t.Fatal(err)
		}
		if len(rs) != 8 || len(failures(rs)) != 0 || *rs[0].Threshold != 0 || rs[0].Unit != "xids" || rs[0].Details["log_truncated"] != false {
			t.Errorf("results = %+v", rs)
		}
	})
	t.Run("xids since boot", func(t *testing.T) {
		e := newTestEnv(t)
		e.register(t)
		e.kmsg.old = kmsgFixture(t)
		rs, err := runCheck(t, e.restarted(), CheckXidClean)
		if err != nil {
			t.Fatal(err)
		}
		// Xid 79 and 154 on gpu2, 63 on gpu4, 79 on an address that is no
		// registered GPU. Xid 31 and 45 on gpu3 are an application's.
		want := []string{"* xid_logged", "gpu2 xid_logged", "gpu4 xid_logged"}
		if got := failures(rs); !reflect.DeepEqual(got, want) || len(rs) != 9 {
			t.Fatalf("failures %v (of %d results), want %v", got, len(rs), want)
		}
		gpu2 := rs[2]
		found := gpu2.Details["xids"].([]map[string]any)
		if *gpu2.Value != 2 || len(found) != 2 || found[0]["xid"] != int64(79) || found[0]["time"] != xid79At.UTC().Format(time.RFC3339) {
			t.Errorf("gpu2 = %+v", gpu2)
		}
	})
	t.Run("since the last reset", func(t *testing.T) {
		e := newTestEnv(t)
		e.register(t)
		e.kmsg.old = kmsgFixture(t)
		// A reset after the Xid 63 but before the Xid 154.
		stamp := boot.Add(1205445 * time.Second).Format(time.RFC3339Nano)
		if err := os.WriteFile(filepath.Join(e.sys.StateDir, ResetFile), []byte(stamp+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		rs, _ := runCheck(t, e.sys, CheckXidClean)
		want := []string{"* xid_logged", "gpu2 xid_logged"}
		if got := failures(rs); !reflect.DeepEqual(got, want) || *rs[2].Value != 1 {
			t.Errorf("failures %v, want %v", got, want)
		}
		if rs[0].Details["since"] == nil {
			t.Errorf("details = %v", rs[0].Details)
		}
	})
	t.Run("truncated log and no boot time", func(t *testing.T) {
		e := newTestEnv(t)
		e.register(t)
		e.kmsg.old = kmsgFixture(t)[4:]
		e.sys.Uptime = func() (time.Duration, error) { return 0, errors.New("no /proc") }
		rs, _ := runCheck(t, e.sys, CheckXidClean)
		if rs[0].Details["log_truncated"] != true || len(failures(rs)) != 3 {
			t.Errorf("results = %+v", rs)
		}
		if _, dated := rs[2].Details["xids"].([]map[string]any)[0]["time"]; dated {
			t.Error("without a boot time the Xids cannot be dated")
		}
	})
	t.Run("no registered inventory: everything is on the node", func(t *testing.T) {
		e := newTestEnv(t)
		e.kmsg.old = kmsgFixture(t)
		rs, _ := runCheck(t, e.sys, CheckXidClean)
		if len(rs) != 1 || rs[0].DeviceID != events.NodeLevelDevice || *rs[0].Value != 4 {
			t.Errorf("results = %+v", rs)
		}
	})
	t.Run("the log cannot be read: an error", func(t *testing.T) {
		e := newTestEnv(t)
		e.kmsg.openErr = errors.New("open /dev/kmsg: no such file or directory")
		if _, err := runCheck(t, e.sys, CheckXidClean); err == nil || !strings.Contains(err.Error(), "kernel log") {
			t.Errorf("err = %v", err)
		}
	})
}

// registerMachine registers the test node in a memstore, as node-monitor
// does, and returns the machine ID.
func registerMachine(t *testing.T, e *testEnv, st *memstore.Store) string {
	t.Helper()
	reg, err := e.sys.Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	reg.NodeUID, reg.SeenAt = "uid-1", testNow
	m, err := st.RegisterMachine(ctx, reg)
	if err != nil {
		t.Fatal(err)
	}
	return m.ID
}

func TestSuiteThroughRunner(t *testing.T) {
	run := func(t *testing.T, e *testEnv, id string) (runner.Report, *memstore.Store, string) {
		t.Helper()
		st := memstore.New()
		machine := registerMachine(t, e, st)
		rep, err := runner.Run(ctx, runner.Config{MachineID: machine, RunID: id, Trigger: store.TriggerNew, NodeName: testNode},
			st, Profile{Sys: e.restarted()})
		if err != nil {
			t.Fatal(err)
		}
		return rep, st, machine
	}

	t.Run("pass", func(t *testing.T) {
		e := newTestEnv(t)
		e.sys.Checks = builtChecks
		e.kmsg.old = kmsgFixture(t)[:5]
		rep, st, machine := run(t, e, "run-pass")
		if rep.Outcome != store.PreflightPass || len(rep.Events) != 0 || len(rep.Errors) != 0 {
			t.Fatalf("report = %+v", rep)
		}
		// inventory 1, row_remap_ecc 8, driver 9, xid_clean 8.
		if len(rep.Results) != 26 {
			t.Errorf("%d results, want 26", len(rep.Results))
		}
		runs, _ := st.ListPreflightRuns(ctx, machine, 0)
		if len(runs) != 1 || runs[0].Result != store.PreflightPass || runs[0].SuiteVersion != SuiteVersion {
			t.Errorf("stored runs = %+v", runs)
		}
	})

	t.Run("fail", func(t *testing.T) {
		e := newTestEnv(t)
		e.sys.Checks = builtChecks
		e.kmsg.old = kmsgFixture(t)[:5]
		e.register(t)
		// After registration: gpu2 falls off the bus, gpu4 has a remap
		// pending (inventory_lost renumbers, so gpu4 is still found by UUID).
		e.smi.set("inventory", fixture(t, "inventory_lost.csv"))
		e.smi.fail("inventory", exit(15))
		e.smi.edit(t, "remap", "00000000:86:00.0, 0, 0, No, No", "00000000:86:00.0, 1, 0, Yes, No")
		rep, st, machine := run(t, e, "run-fail")
		if rep.Outcome != store.PreflightFail || len(rep.Errors) != 0 {
			t.Fatalf("outcome %s, errors %+v", rep.Outcome, rep.Errors)
		}
		var got []string
		for _, ev := range rep.Events {
			got = append(got, ev.DeviceID+" "+string(ev.Signature))
			if ev.Severity != events.Hard || ev.Source != events.SourcePreflight {
				t.Errorf("event = %+v", ev)
			}
		}
		sort.Strings(got)
		// The runner leaves the device of a node-level failure empty.
		want := []string{" preflight:inventory_mismatch", "gpu4 preflight:row_remap_pending"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("events %v, want %v", got, want)
		}
		stored, _ := st.ListEvents(ctx, store.EventFilter{MachineID: machine})
		if len(stored) != 2 {
			t.Errorf("%d events in the store, want 2", len(stored))
		}
		results, _ := st.ListPreflightResults(ctx, machine, "run-fail")
		failed := 0
		for _, r := range results {
			if !r.Passed {
				failed++
			}
		}
		if failed != 2 {
			t.Errorf("%d failed results stored, want 2", failed)
		}
	})

	t.Run("the default suite cannot pass while matmul_checksum is a slot", func(t *testing.T) {
		e := newTestEnv(t)
		e.kmsg.old = kmsgFixture(t)[:5]
		rep, _, _ := run(t, e, "run-default")
		if rep.Outcome != store.PreflightError || len(rep.Errors) != 1 || rep.Errors[0].Check != CheckMatmulChecksum ||
			!errors.Is(rep.Errors[0].Err, profile.ErrNotImplemented) || len(rep.Results) != 27 { // 26 results and the row for the check that could not run
			t.Errorf("report: outcome %s, errors %+v, %d results", rep.Outcome, rep.Errors, len(rep.Results))
		}
	})

	t.Run("no nvidia-smi: every check errors, nothing fails", func(t *testing.T) {
		e := newTestEnv(t)
		e.sys.Checks = builtChecks
		st := memstore.New()
		machine := registerMachine(t, e, st)
		s := e.restarted()
		s.SMI, s.HostRoot = "", t.TempDir()
		s.Kmsg = &fakeKmsg{openErr: errors.New("open /dev/kmsg: no such file or directory")}
		rep, err := runner.Run(ctx, runner.Config{MachineID: machine, RunID: "run-error", Trigger: store.TriggerNew}, st, Profile{Sys: s})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Outcome != store.PreflightError || len(rep.Errors) != 4 || len(rep.Events) != 0 {
			t.Errorf("report: outcome %s, errors %+v", rep.Outcome, rep.Errors)
		}
	})
}
