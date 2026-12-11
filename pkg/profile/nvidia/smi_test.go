package nvidia

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

var ctx = context.Background()

func TestParseValue(t *testing.T) {
	tests := []struct {
		raw   string
		known bool
		num   OptInt
		flag  OptBool
	}{
		{"0", true, OptInt{0, true}, OptBool{false, true}},
		{"  17 ", true, OptInt{17, true}, OptBool{}},
		{"45 C", true, OptInt{45, true}, OptBool{}},
		{"[N/A]", false, OptInt{}, OptBool{}},
		{"[Not Supported]", false, OptInt{}, OptBool{}},
		{"[Unknown Error]", false, OptInt{}, OptBool{}},
		{"[GPU is lost]", false, OptInt{}, OptBool{}},
		{"N/A", false, OptInt{}, OptBool{}},
		{"", false, OptInt{}, OptBool{}},
		{"Yes", true, OptInt{}, OptBool{true, true}},
		{"No", true, OptInt{}, OptBool{false, true}},
		{"Active", true, OptInt{}, OptBool{true, true}},
		{"Not Active", true, OptInt{}, OptBool{false, true}},
		{"Enabled", true, OptInt{}, OptBool{true, true}},
		{"Disabled", true, OptInt{}, OptBool{false, true}},
		{"maybe", true, OptInt{}, OptBool{}},
	}
	for _, tc := range tests {
		v := parseValue(tc.raw)
		if v.Known != tc.known || v.num() != tc.num || v.flag() != tc.flag {
			t.Errorf("parseValue(%q): known %v num %+v flag %+v; want %v %+v %+v",
				tc.raw, v.Known, v.num(), v.flag(), tc.known, tc.num, tc.flag)
		}
	}
}

func TestListGPUs(t *testing.T) {
	g0 := GPU{Index: 0, UUID: uuidOf(0), Serial: "1654922006511", PCIBusID: "00000000:0F:00.0", Model: GPUModel}
	tests := []struct {
		name    string
		out     string
		err     error
		visible int
		lost    int      // listed but unreadable
		lostPCI []string // named in an error line
		first   *GPU
		wantErr string
	}{
		{name: "eight GPUs", out: fixture(t, "inventory_8.csv"), visible: 8, first: &g0},
		{name: "one GPU", out: fixture(t, "inventory_1.csv"), visible: 1},
		{name: "extra whitespace and CRLF",
			out:     "  0,   " + uuidOf(0) + " ,1654922006511,  00000000:0F:00.0 ,  NVIDIA H100 80GB HBM3  \r\n\r\n",
			visible: 1, first: &g0},
		{name: "a GPU fell off the bus: partial output and a non-zero exit",
			out: fixture(t, "inventory_lost.csv"), err: exit(15), visible: 7, lostPCI: []string{"0000:3B:00.0"}},
		{name: "a GPU listed as lost",
			out:     strings.Replace(fixture(t, "inventory_8.csv"), uuidOf(2)+", 1654922006585", "[GPU is lost], [GPU is lost]", 1),
			visible: 7, lost: 1},
		{name: "serial not available", out: "0, " + uuidOf(0) + ", [N/A], 00000000:0F:00.0, NVIDIA H100 80GB HBM3\n",
			visible: 1, first: &GPU{Index: 0, UUID: uuidOf(0), PCIBusID: "00000000:0F:00.0", Model: GPUModel}},
		{name: "no devices", out: "No devices were found\n", err: exit(6), visible: 0},
		{name: "driver not loaded",
			out:     "NVIDIA-SMI has failed because it couldn't communicate with the NVIDIA driver. Make sure that the latest NVIDIA driver is installed and running.\n",
			err:     exit(9),
			wantErr: "couldn't communicate with the NVIDIA driver"},
		{name: "command failed with no output", err: exit(255), wantErr: "exit status 255"},
		{name: "nvidia-smi missing", err: ErrSMINotFound, wantErr: "nvidia-smi not found"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.smi.set("inventory", tc.out)
			e.smi.fail("inventory", tc.err)
			l, err := e.sys.ListGPUs(ctx)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := len(l.Visible()); got != tc.visible {
				t.Errorf("%d visible GPUs, want %d", got, tc.visible)
			}
			if got := len(l.GPUs) - len(l.Visible()); got != tc.lost {
				t.Errorf("%d lost GPUs, want %d", got, tc.lost)
			}
			if !reflect.DeepEqual(l.LostPCI, tc.lostPCI) {
				t.Errorf("LostPCI = %v, want %v", l.LostPCI, tc.lostPCI)
			}
			if tc.first != nil && !reflect.DeepEqual(l.GPUs[0], *tc.first) {
				t.Errorf("first GPU = %+v, want %+v", l.GPUs[0], *tc.first)
			}
		})
	}
	// The command is the one the design names.
	e := newTestEnv(t)
	if _, err := e.sys.ListGPUs(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{e.sys.SMI, "--query-gpu=index,uuid,serial,pci.bus_id,name", "--format=csv,noheader"}
	if got := e.smi.argvs()[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("argv = %q, want %q", got, want)
	}
}

func TestQueryHealth(t *testing.T) {
	row := func(cells string) string { return "3, " + uuidOf(3) + ", 00000000:5E:00.0, " + cells + "\n" }
	n := func(v int64) OptInt { return OptInt{v, true} }
	off, on := OptBool{false, true}, OptBool{true, true}
	base := Health{Index: 3, UUID: uuidOf(3), PCIBusID: "00000000:5E:00.0"}
	with := func(f func(*Health)) Health { h := base; f(&h); return h }
	tests := []struct {
		name string
		out  string
		err  error
		want []Health
	}{
		{name: "healthy", out: row("44, 0, 0, 0, 0, Not Active, Not Active, Not Active"),
			want: []Health{with(func(h *Health) {
				h.Temp, h.CorrectedVolatile, h.CorrectedAggregate, h.UncorrectedVolatile, h.UncorrectedAggregate = n(44), n(0), n(0), n(0), n(0)
				h.HWSlowdown, h.HWThermal, h.HWPowerBrake = off, off, off
			})}},
		{name: "errors and throttling", out: row("93, 12, 4031, 1, 2, Active, Active, Not Active"),
			want: []Health{with(func(h *Health) {
				h.Temp, h.CorrectedVolatile, h.CorrectedAggregate, h.UncorrectedVolatile, h.UncorrectedAggregate = n(93), n(12), n(4031), n(1), n(2)
				h.HWSlowdown, h.HWThermal, h.HWPowerBrake = on, on, off
			})}},
		{name: "unknown fields are unknown, not zero",
			out: row("[N/A], [N/A], [Not Supported], [N/A], 0, [Not Supported], N/A, Not Active"),
			want: []Health{with(func(h *Health) {
				h.UncorrectedAggregate, h.HWPowerBrake = n(0), off
			})}},
		{name: "extra whitespace", out: "  3 ,  " + uuidOf(3) + " ,00000000:5E:00.0,44,0,0,0,0,Not Active,Not Active,   Not Active  \n",
			want: []Health{with(func(h *Health) {
				h.Temp, h.CorrectedVolatile, h.CorrectedAggregate, h.UncorrectedVolatile, h.UncorrectedAggregate = n(44), n(0), n(0), n(0), n(0)
				h.HWSlowdown, h.HWThermal, h.HWPowerBrake = off, off, off
			})}},
		{name: "a lost GPU has no row", out: "3, [Unknown Error], 00000000:5E:00.0, [Unknown Error], [Unknown Error], [Unknown Error], [Unknown Error], [Unknown Error], [Unknown Error], [Unknown Error], [Unknown Error]\n", err: exit(15)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.smi.set("health", tc.out)
			e.smi.fail("health", tc.err)
			got, _, err := e.sys.QueryHealth(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}

	t.Run("fixture", func(t *testing.T) {
		e := newTestEnv(t)
		got, lost, err := e.sys.QueryHealth(ctx)
		if err != nil || len(got) != 8 || len(lost) != 0 || got[5].Temp != n(45) || got[7].PCIBusID != "00000000:D8:00.0" {
			t.Errorf("health = %+v, lost %v, err %v", got, lost, err)
		}
	})
	t.Run("a failed command is an error", func(t *testing.T) {
		e := newTestEnv(t)
		e.smi.set("health", "")
		e.smi.fail("health", exit(255))
		if _, _, err := e.sys.QueryHealth(ctx); err == nil {
			t.Error("want an error")
		}
	})
	t.Run("a hang is ErrSMITimeout", func(t *testing.T) {
		e := newTestEnv(t)
		e.sys.SMITimeout = 5_000_000 // 5ms
		e.sys.Runner = hangingRunner{}
		if _, _, err := e.sys.QueryHealth(ctx); !errors.Is(err, ErrSMITimeout) {
			t.Errorf("err = %v, want ErrSMITimeout", err)
		}
	})
}

type hangingRunner struct{}

func (hangingRunner) Run(ctx context.Context, _ []string) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A field the driver does not know is dropped and the query run again; the
// column is then unknown, and the field is not asked for a second time.
func TestQueryDropsUnknownField(t *testing.T) {
	e := newTestEnv(t)
	e.smi.invalid["clocks_throttle_reasons.hw_thermal_slowdown"] = true
	e.smi.invalid["temperature.gpu"] = true
	got, _, err := e.sys.QueryHealth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 8 {
		t.Fatalf("%d rows, want 8", len(got))
	}
	h := got[0]
	if h.Temp.OK || h.HWThermal.OK {
		t.Errorf("dropped fields should be unknown: %+v", h)
	}
	if !h.HWSlowdown.OK || !h.HWPowerBrake.OK || !h.UncorrectedVolatile.OK {
		t.Errorf("the other fields should still be read: %+v", h)
	}
	if n := len(e.smi.argvs()); n != 3 {
		t.Errorf("%d calls for the first query, want 3 (two rejected, one good)", n)
	}
	if _, _, err := e.sys.QueryHealth(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(e.smi.argvs()); n != 4 {
		t.Errorf("%d calls after the second query, want 4: rejected fields are remembered", n)
	}
}

func TestQueryRemappedRows(t *testing.T) {
	n := func(v int64) OptInt { return OptInt{v, true} }
	u, pci := uuidOf(4), "00000000:86:00.0"
	tests := []struct {
		name string
		out  string
		err  error
		want []Remap
		fail bool
	}{
		{name: "clean", out: u + ", " + pci + ", 0, 0, No, No\n",
			want: []Remap{{UUID: u, PCIBusID: pci, Correctable: n(0), Uncorrectable: n(0), Pending: OptBool{false, true}, Failure: OptBool{false, true}}}},
		{name: "pending", out: u + ", " + pci + ", 2, 1, Yes, No\n",
			want: []Remap{{UUID: u, PCIBusID: pci, Correctable: n(2), Uncorrectable: n(1), Pending: OptBool{true, true}, Failure: OptBool{false, true}}}},
		{name: "failure, numeric flags", out: u + ", " + pci + ", 8, 8, 0, 1\n",
			want: []Remap{{UUID: u, PCIBusID: pci, Correctable: n(8), Uncorrectable: n(8), Pending: OptBool{false, true}, Failure: OptBool{true, true}}}},
		{name: "not available", out: u + ", " + pci + ", [N/A], [N/A], [N/A], [N/A]\n",
			want: []Remap{{UUID: u, PCIBusID: pci}}},
		{name: "extra whitespace", out: "   " + u + " ,   " + pci + ",0,0,  No ,No\n\n",
			want: []Remap{{UUID: u, PCIBusID: pci, Correctable: n(0), Uncorrectable: n(0), Pending: OptBool{false, true}, Failure: OptBool{false, true}}}},
		{name: "a GPU model with no row remapping has no rows", out: ""},
		{name: "failed command", err: exit(255), fail: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.smi.set("remap", tc.out)
			e.smi.fail("remap", tc.err)
			got, err := e.sys.QueryRemappedRows(ctx)
			if (err != nil) != tc.fail {
				t.Fatalf("err = %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
	e := newTestEnv(t)
	if got, err := e.sys.QueryRemappedRows(ctx); err != nil || len(got) != 8 {
		t.Errorf("fixture: %d rows, err %v", len(got), err)
	}
}

func TestQueryDriver(t *testing.T) {
	tests := []struct {
		name string
		out  string
		err  error
		want []DriverInfo
		fail bool
	}{
		{name: "one GPU", out: "0, " + uuidOf(0) + ", 550.90.07, 96.00.99.00.01, Enabled, Default, Enabled\n",
			want: []DriverInfo{{0, uuidOf(0), "550.90.07", "96.00.99.00.01", "Enabled", "Default", "Enabled"}}},
		{name: "modes not reported", out: "0, " + uuidOf(0) + ", 550.90.07, [N/A], [Not Supported], Exclusive_Process, [N/A]\n",
			want: []DriverInfo{{Index: 0, UUID: uuidOf(0), Driver: "550.90.07", ComputeMode: "Exclusive_Process"}}},
		{name: "extra whitespace", out: " 0 ," + uuidOf(0) + ",  550.90.07 ,96.00.99.00.01,Disabled,Default,Enabled  \n",
			want: []DriverInfo{{0, uuidOf(0), "550.90.07", "96.00.99.00.01", "Disabled", "Default", "Enabled"}}},
		{name: "failed command", err: exit(255), fail: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.smi.set("driver", tc.out)
			e.smi.fail("driver", tc.err)
			got, err := e.sys.QueryDriver(ctx)
			if (err != nil) != tc.fail {
				t.Fatalf("err = %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestQueryComputeApps(t *testing.T) {
	tests := []struct {
		name string
		out  string
		err  error
		want []App
		fail bool
	}{
		{name: "none", out: ""},
		{name: "fixture", out: fixture(t, "compute_apps.csv"), want: []App{
			{uuidOf(3), 88123, "python3"}, {uuidOf(4), 88123, "python3"}, {uuidOf(4), 4410, "/usr/bin/trainer"}}},
		{name: "pid not visible", out: uuidOf(1) + ", [N/A], [Not Found]\n", want: []App{{GPUUUID: uuidOf(1)}}},
		{name: "a name with a comma still counts", out: uuidOf(1) + ", 77, python, the sequel\n", want: []App{{Name: uuidOf(1) + ", 77, python, the sequel"}}},
		{name: "failed command", err: exit(255), fail: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.smi.set("apps", tc.out)
			e.smi.fail("apps", tc.err)
			got, err := e.sys.QueryComputeApps(ctx)
			if (err != nil) != tc.fail {
				t.Fatalf("err = %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestCUDAVersion(t *testing.T) {
	tests := []struct {
		name           string
		version, table string
		versionErr     error
		want           string
		fail           bool
	}{
		{name: "--version", version: fixture(t, "version.txt"), want: "12.4"},
		{name: "older driver: falls back to the table header", version: "Invalid combination of input arguments.\n", versionErr: exit(1),
			table: fixture(t, "table_header.txt"), want: "12.4"},
		{name: "not reported at all", version: "NVIDIA-SMI version : 550.90.07\n", table: "No devices were found\n", fail: true},
		{name: "nvidia-smi missing", versionErr: ErrSMINotFound, fail: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.smi.set("version", tc.version)
			e.smi.fail("version", tc.versionErr)
			e.smi.set("table", tc.table)
			got, err := e.sys.CUDAVersion(ctx)
			if (err != nil) != tc.fail || got != tc.want {
				t.Errorf("CUDAVersion = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// The read path refuses anything that is not a query, so a state-changing
// command cannot be run through it.
func TestReadPathRefusesMutations(t *testing.T) {
	e := newTestEnv(t)
	for _, args := range [][]string{
		{"--gpu-reset"}, {"-r"}, {"--query-gpu=index", "--gpu-reset"}, {"-pm", "1"}, {"--compute-mode=0"}, {"-i", "0", "--query-gpu=index"},
	} {
		if _, err := e.sys.smi(ctx, args...); err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Errorf("smi(%q) = %v, want a refusal", args, err)
		}
	}
	if n := len(e.smi.argvs()); n != 0 {
		t.Errorf("%d commands ran, want none", n)
	}
}

func TestSMIPathNotFound(t *testing.T) {
	e := newTestEnv(t)
	e.sys.SMI = ""
	e.sys.HostRoot = t.TempDir() // nothing under it
	_, err := e.sys.ListGPUs(ctx)
	if !errors.Is(err, ErrSMINotFound) || !strings.Contains(err.Error(), "/home/kubernetes/bin/nvidia/bin") {
		t.Errorf("err = %v, want ErrSMINotFound naming where it looked", err)
	}
}
