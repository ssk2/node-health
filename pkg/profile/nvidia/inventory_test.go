package nvidia

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/monitor"
	"github.com/ssk2/node-health/pkg/store"
)

// The profile is node-monitor's inventory source and follow-on classifier,
// as the fake profile is.
var (
	_ monitor.InventorySource    = Profile{}
	_ monitor.FollowOnClassifier = Profile{}
)

func identity(t *testing.T, r store.Registration) string {
	t.Helper()
	key, err := store.IdentityKey(r)
	if err != nil {
		t.Fatalf("IdentityKey: %v", err)
	}
	return key
}

func TestInventoryOnGCE(t *testing.T) {
	e := newTestEnv(t)
	r, err := Profile{Sys: e.sys}.Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	if r.AcceleratorProfile != Name || r.NodeName != testNode || r.HostSerial != "GoogleCloud-0123456789ABCDEF" ||
		r.CSP != CSPGCE || r.CSPInstanceID != "4242424242424242" || r.Zone != "us-central1-a" ||
		r.CSPPhysicalHost != "/c1/r7/h42" || r.TopologyGroupID != "/c1/r7/h42" {
		t.Errorf("registration = %+v", r)
	}
	if len(r.Devices) != 8 {
		t.Fatalf("%d devices, want 8", len(r.Devices))
	}
	d := r.Devices[2]
	want := store.Device{DeviceID: "gpu2", Kind: events.DeviceGPU, Serial: "1654922006585", UUID: uuidOf(2), PCIBusID: "00000000:3B:00.0", Model: GPUModel}
	if d != want {
		t.Errorf("device 2 = %+v, want %+v", d, want)
	}
	key := identity(t, r)
	if !strings.HasPrefix(key, "gcp//c1/r7/h42/1654922006511,") {
		t.Errorf("identity key = %q", key)
	}
	// The registered inventory is on disk for the preflight and action Jobs.
	other := &System{StateDir: e.sys.StateDir}
	if reg := other.Registered(); reg == nil || len(reg.GPUs) != 8 || reg.GPUs[7].Serial != "1654922006770" {
		t.Errorf("inventory file = %+v", reg)
	}
}

func TestInventoryOffCloud(t *testing.T) {
	e := newTestEnv(t)
	e.meta.ok = false
	if err := os.WriteFile(filepath.Join(e.sys.DMIDir, "product_name"), []byte("HGX H100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.sys.DMIDir, "sys_vendor"), []byte("Supermicro\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.sys.DMIDir, "product_serial"), []byte("S123456X\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := e.sys.Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	if r.CSP != "" || r.CSPInstanceID != "" || identity(t, r) != "host/S123456X" {
		t.Errorf("registration = %+v, key %q", r, identity(t, r))
	}

	// With neither a host serial nor a cloud there is no identity.
	e2 := newTestEnv(t)
	e2.meta.ok = false
	e2.sys.DMIDir = t.TempDir()
	if _, err := e2.sys.Inventory(ctx, testNode); err == nil || !strings.Contains(err.Error(), "no host serial") {
		t.Errorf("err = %v, want no host serial", err)
	}
}

// A GCE VM whose metadata server does not answer must not be registered by
// its virtual DMI serial.
func TestInventoryGCEWithoutMetadata(t *testing.T) {
	e := newTestEnv(t)
	e.meta.ok = false
	if _, err := e.sys.Inventory(ctx, testNode); err == nil || !strings.Contains(err.Error(), "metadata server") {
		t.Fatalf("err = %v, want a metadata error", err)
	}
	// Once registered, a metadata outage changes nothing.
	e.meta.ok = true
	r1, err := e.sys.Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	e.meta.ok = false
	r2, err := e.sys.Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	if identity(t, r1) != identity(t, r2) || r2.CSPInstanceID != r1.CSPInstanceID {
		t.Errorf("identity changed during a metadata outage: %q -> %q", identity(t, r1), identity(t, r2))
	}
}

// A GPU that goes missing, or nvidia-smi failing outright, keeps the
// registered identity and device IDs: also across a restart.
func TestInventoryKeepsIdentityWhenAGPUIsLost(t *testing.T) {
	e := newTestEnv(t)
	r1, err := e.sys.Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	key := identity(t, r1)

	e.smi.set("inventory", fixture(t, "inventory_lost.csv"))
	e.smi.fail("inventory", exit(15))
	r2, err := e.sys.Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	if identity(t, r2) != key || len(r2.Devices) != 8 {
		t.Errorf("identity with a lost GPU = %q (%d devices), want the registered one", identity(t, r2), len(r2.Devices))
	}

	// node-monitor restarts: a new System on the same state directory.
	r3, err := e.restarted().Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	if identity(t, r3) != key || r3.Devices[3].UUID != uuidOf(3) || r3.Devices[3].DeviceID != "gpu3" {
		t.Errorf("after a restart: key %q, device 3 %+v", identity(t, r3), r3.Devices[3])
	}

	for name, fail := range map[string]func(){
		"no devices":    func() { e.smi.set("inventory", "No devices were found\n"); e.smi.fail("inventory", exit(6)) },
		"driver down":   func() { e.smi.set("inventory", ""); e.smi.fail("inventory", exit(9)) },
		"smi not found": func() { e.smi.fail("inventory", ErrSMINotFound) },
	} {
		fail()
		r, err := e.sys.Inventory(ctx, testNode)
		if err != nil || identity(t, r) != key {
			t.Errorf("%s: key %q, err %v; want the registered identity", name, identity(t, r), err)
		}
	}
}

func TestInventoryFailsBeforeFirstRegistration(t *testing.T) {
	for name, set := range map[string]func(*testEnv){
		"smi not found": func(e *testEnv) { e.smi.fail("inventory", ErrSMINotFound) },
		"driver down":   func(e *testEnv) { e.smi.set("inventory", ""); e.smi.fail("inventory", exit(9)) },
		"no devices":    func(e *testEnv) { e.smi.set("inventory", "No devices were found\n") },
	} {
		e := newTestEnv(t)
		set(e)
		if _, err := e.sys.Inventory(ctx, testNode); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// New serials, or a new physical host, are new hardware.
func TestInventoryDetectsNewHardware(t *testing.T) {
	e := newTestEnv(t)
	r1, _ := e.sys.Inventory(ctx, testNode)

	e.smi.edit(t, "inventory", "1654922006622", "1700000000001")
	r2, err := e.sys.Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	if identity(t, r1) == identity(t, r2) {
		t.Error("a new GPU serial should change the identity")
	}
	if reg := (&System{StateDir: e.sys.StateDir}).Registered(); reg == nil || reg.GPUs[3].Serial != "1700000000001" {
		t.Errorf("the inventory file was not replaced: %+v", reg)
	}

	e.meta.inst.PhysicalHost = "/c1/r7/h99"
	r3, err := e.sys.Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	if identity(t, r3) == identity(t, r2) || r3.CSPPhysicalHost != "/c1/r7/h99" {
		t.Errorf("a new physical host should change the identity: %q", identity(t, r3))
	}
}

func TestInventorySerialFallsBackToUUID(t *testing.T) {
	e := newTestEnv(t)
	e.smi.set("inventory", "0, "+uuidOf(0)+", [N/A], 00000000:00:04.0, NVIDIA H100 80GB HBM3\n")
	r, err := e.sys.Inventory(ctx, testNode)
	if err != nil {
		t.Fatal(err)
	}
	if r.Devices[0].Serial != uuidOf(0) {
		t.Errorf("serial = %q, want the UUID", r.Devices[0].Serial)
	}
	identity(t, r)
}

// node-monitor asks every few seconds; nvidia-smi and the metadata server
// are asked once per TTL.
func TestInventoryIsCached(t *testing.T) {
	e := newTestEnv(t)
	e.sys.InventoryTTL = time.Minute
	for i := 0; i < 5; i++ {
		e.register(t)
	}
	if n := len(e.smi.argvs()); n != 1 || e.meta.calls != 1 {
		t.Errorf("%d nvidia-smi calls and %d metadata calls, want 1 and 1", n, e.meta.calls)
	}
	*e.now = e.now.Add(61 * time.Second)
	e.register(t)
	if n := len(e.smi.argvs()); n != 2 {
		t.Errorf("%d nvidia-smi calls after the TTL, want 2", n)
	}
}

func TestGCEMetadata(t *testing.T) {
	values := map[string]string{
		"/computeMetadata/v1/instance/id":                       "4242424242424242",
		"/computeMetadata/v1/instance/zone":                     "projects/123456789/zones/us-central1-a",
		"/computeMetadata/v1/instance/attributes/physical_host": "/c1/r7/h42",
	}
	var flavor = "Google"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing header", http.StatusForbidden)
			return
		}
		if flavor != "" {
			w.Header().Set("Metadata-Flavor", flavor)
		}
		v, ok := values[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(v + "\n"))
	}))
	defer srv.Close()
	m := NewGCEMetadata(strings.TrimPrefix(srv.URL, "http://"))

	inst, ok, err := m.Instance(ctx)
	want := CloudInstance{CSP: CSPGCE, InstanceID: "4242424242424242", Zone: "us-central1-a", PhysicalHost: "/c1/r7/h42"}
	if err != nil || !ok || inst != want {
		t.Errorf("Instance = %+v, %v, %v; want %+v", inst, ok, err, want)
	}

	// The physical host is not exposed to every VM.
	delete(values, "/computeMetadata/v1/instance/attributes/physical_host")
	inst, ok, err = m.Instance(ctx)
	if err != nil || !ok || inst.PhysicalHost != "" || inst.InstanceID == "" {
		t.Errorf("without physical_host: %+v, %v, %v", inst, ok, err)
	}

	// Something else answering at the address is not a metadata server.
	flavor = ""
	if _, ok, err := m.Instance(ctx); ok || err != nil {
		t.Errorf("not a metadata server: ok %v, err %v; want absent without error", ok, err)
	}

	// Nothing listening: absent, without error, within the timeout.
	srv.Close()
	m.Timeout = 200 * time.Millisecond
	start := time.Now()
	if _, ok, err := m.Instance(ctx); ok || err != nil {
		t.Errorf("unreachable: ok %v, err %v; want absent without error", ok, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("the lookup did not give up quickly")
	}
}

func TestInventoryMetadataError(t *testing.T) {
	e := newTestEnv(t)
	e.meta.ok, e.meta.err = false, errors.New("metadata: 503")
	if _, err := e.sys.Inventory(context.Background(), testNode); err == nil {
		t.Error("want an error")
	}
}
