package nvidia

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// gkeDir holds what the first real node printed: a GKE a3-highgpu-1g (one
// H100) on Container-Optimized OS with the GKE-managed 580.178.04 driver.
// See testdata/README.md.
const gkeDir = "gke-a3-highgpu-1g"

func gkeFixture(t testing.TB, name string) string {
	return fixture(t, filepath.Join(gkeDir, name))
}

// gkeKmsg loads the captured /dev/kmsg records.
func gkeKmsg(t testing.TB) []string {
	t.Helper()
	var recs []string
	for _, line := range strings.Split(strings.TrimRight(gkeFixture(t, "kmsg_boot.txt"), "\n"), "\n") {
		if strings.HasPrefix(line, " ") && len(recs) > 0 {
			recs[len(recs)-1] += line + "\n"
			continue
		}
		recs = append(recs, line+"\n")
	}
	return recs
}

// newGKEEnv is the integration node as captured, configured the way
// deploy/helm/node-health/values-gke.yaml configures it.
func newGKEEnv(t testing.TB) *testEnv {
	t.Helper()
	e := newTestEnv(t)
	e.smi.set("inventory", gkeFixture(t, "inventory.csv"))
	e.smi.set("health", gkeFixture(t, "health.csv"))
	e.smi.set("remap", gkeFixture(t, "remapped_rows.csv"))
	e.smi.set("driver", gkeFixture(t, "driver.csv"))
	e.smi.set("version", gkeFixture(t, "version.txt"))
	e.smi.set("table", gkeFixture(t, "table.txt"))
	e.kmsg.old = gkeKmsg(t)
	// GKE's metadata server gives a Workload Identity pod no physical host.
	e.meta.inst.PhysicalHost = ""
	e.sys.Uptime = func() (time.Duration, error) { return 10 * time.Minute, nil }
	e.sys.ExpectedGPUs = 1
	e.sys.PersistenceMode = anyValue
	e.sys.Checks = builtChecks
	return e
}

// Every query parses the output a real driver printed.
func TestGKECaptureParses(t *testing.T) {
	e := newGKEEnv(t)
	const uuid, pci = "GPU-75bf06de-15cc-fcf3-f401-d49904e3a230", "00000000:04:00.0"

	l, err := e.sys.ListGPUs(ctx)
	want := []GPU{{Index: 0, UUID: uuid, Serial: "1654423012175", PCIBusID: pci, Model: GPUModel}}
	if err != nil || !reflect.DeepEqual(l.Visible(), want) {
		t.Errorf("ListGPUs = %+v, %v; want %+v", l.Visible(), err, want)
	}

	hs, dropped, err := e.sys.QueryHealth(ctx)
	if err != nil || len(dropped) != 0 || len(hs) != 1 {
		t.Fatalf("QueryHealth = %+v, dropped %v, %v", hs, dropped, err)
	}
	h := hs[0]
	if h.UUID != uuid || h.PCIBusID != pci || h.Temp != (OptInt{41, true}) ||
		h.UncorrectedVolatile != (OptInt{0, true}) || h.UncorrectedAggregate != (OptInt{0, true}) ||
		h.HWSlowdown != (OptBool{false, true}) || h.HWThermal != (OptBool{false, true}) || h.HWPowerBrake != (OptBool{false, true}) {
		t.Errorf("health = %+v", h)
	}

	rs, err := e.sys.QueryRemappedRows(ctx)
	wantRemap := []Remap{{UUID: uuid, PCIBusID: pci, Correctable: OptInt{0, true}, Uncorrectable: OptInt{0, true},
		Pending: OptBool{false, true}, Failure: OptBool{false, true}}}
	if err != nil || !reflect.DeepEqual(rs, wantRemap) {
		t.Errorf("QueryRemappedRows = %+v, %v; want %+v", rs, err, wantRemap)
	}

	ds, err := e.sys.QueryDriver(ctx)
	wantDriver := []DriverInfo{{Index: 0, UUID: uuid, Driver: "580.178.04", VBIOS: "96.00.DB.00.02",
		PersistenceMode: "Disabled", ComputeMode: "Default", ECCMode: "Enabled"}}
	if err != nil || !reflect.DeepEqual(ds, wantDriver) {
		t.Errorf("QueryDriver = %+v, %v; want %+v", ds, err, wantDriver)
	}

	// An idle node prints nothing at all for the compute-apps query.
	if apps, err := e.sys.QueryComputeApps(ctx); err != nil || len(apps) != 0 {
		t.Errorf("QueryComputeApps = %+v, %v", apps, err)
	}

	if v, err := e.sys.CUDAVersion(ctx); err != nil || v != "13.0" {
		t.Errorf("CUDAVersion from --version = %q, %v", v, err)
	}
	e.smi.set("version", "Invalid combination of input arguments.\n")
	e.smi.fail("version", exit(1))
	if v, err := e.sys.CUDAVersion(ctx); err != nil || v != "13.0" {
		t.Errorf("CUDAVersion from the table = %q, %v", v, err)
	}
}

// The captured kernel log has the driver's load lines, a record flagged as a
// continuation ("c") and records with KEY=value lines, and no Xid.
func TestGKECaptureKmsg(t *testing.T) {
	recs := gkeKmsg(t)
	nvrm := 0
	for _, rec := range recs {
		r, ok := ParseRecord(rec)
		if !ok {
			t.Errorf("record does not parse: %q", rec)
			continue
		}
		if strings.Contains(r.Message, "\n") || strings.Contains(r.Message, "SUBSYSTEM=") {
			t.Errorf("continuation lines kept in %q", r.Message)
		}
		if strings.HasPrefix(r.Message, "NVRM:") {
			nvrm++
		}
	}
	if nvrm != 2 {
		t.Errorf("NVRM records = %d, want 2", nvrm)
	}
	e := newGKEEnv(t)
	log, err := e.sys.ReadXids(ctx)
	if err != nil || len(log.Xids) != 0 || log.Truncated {
		t.Errorf("ReadXids = %+v, %v; want no Xid and a complete log", log, err)
	}
}

// The suite the GKE values select passes on the captured node, as it did on
// the node itself.
func TestGKECapturePassesPreflight(t *testing.T) {
	e := newGKEEnv(t)
	e.register(t)
	for _, name := range builtChecks {
		rs, err := runCheck(t, e.sys, name)
		if err != nil || len(rs) == 0 || len(failures(rs)) != 0 {
			t.Errorf("%s: results %+v, err %v", name, rs, err)
		}
	}
	// GKE does not run nvidia-persistenced, so the default expectation
	// (persistence mode Enabled) fails the driver check there.
	e.sys.PersistenceMode = ""
	if rs, err := runCheck(t, e.sys, CheckDriver); err != nil || len(failures(rs)) == 0 {
		t.Errorf("driver check with the default persistence mode: %+v, %v; want a failure", rs, err)
	}
}
