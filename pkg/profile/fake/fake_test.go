package fake

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/store"
)

func testNode(t *testing.T) *Node {
	t.Helper()
	return Open(filepath.Join(t.TempDir(), "fake"))
}

func TestIdentity(t *testing.T) {
	n := testNode(t)
	if _, err := n.Identity(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Identity on a new node: want os.ErrNotExist, got %v", err)
	}
	id, err := n.EnsureIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if id.HostSerial == "" || len(id.GPUs) != GPUCount {
		t.Fatalf("identity = %+v", id)
	}
	seen := map[string]bool{}
	for i, g := range id.GPUs {
		if g.Index != i || !strings.HasPrefix(g.UUID, "GPU-") || len(g.Serial) != 13 || g.PCIBusID == "" {
			t.Errorf("GPU %d = %+v", i, g)
		}
		for _, v := range []string{g.Serial, g.UUID, g.PCIBusID} {
			if seen[v] {
				t.Errorf("GPU %d repeats %q", i, v)
			}
			seen[v] = true
		}
	}

	// Stable across restarts: another handle on the same directory.
	again, err := Open(n.Dir()).EnsureIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(id, again) {
		t.Errorf("identity changed on re-read:\n%+v\n%+v", id, again)
	}

	// Deleting the file and reading again yields different hardware.
	if err := n.DeleteIdentity(); err != nil {
		t.Fatal(err)
	}
	if err := n.DeleteIdentity(); err != nil {
		t.Errorf("deleting twice: %v", err)
	}
	fresh, err := n.EnsureIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if fresh.HostSerial == id.HostSerial || fresh.GPUs[0].Serial == id.GPUs[0].Serial {
		t.Errorf("identity after delete is the old one: %+v", fresh)
	}
}

func TestIdentityNotDerivedFromNodeName(t *testing.T) {
	a, b := testNode(t), testNode(t)
	ra, err := a.Inventory(context.Background(), "k3d-agent-0")
	if err != nil {
		t.Fatal(err)
	}
	rb, err := b.Inventory(context.Background(), "k3d-agent-0")
	if err != nil {
		t.Fatal(err)
	}
	if ra.HostSerial == rb.HostSerial {
		t.Error("two hosts with the same node name got the same serial")
	}
	if strings.Contains(ra.HostSerial, "k3d") {
		t.Errorf("host serial %q contains the node name", ra.HostSerial)
	}
}

func TestEnsureIdentityConcurrent(t *testing.T) {
	n := testNode(t)
	var wg sync.WaitGroup
	serials := make([]string, 16)
	for i := range serials {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := Open(n.Dir()).EnsureIdentity()
			if err != nil {
				t.Error(err)
				return
			}
			serials[i] = id.HostSerial
		}()
	}
	wg.Wait()
	for _, s := range serials {
		if s != serials[0] {
			t.Fatalf("concurrent starts wrote different identities: %v", serials)
		}
	}
}

func TestCorruptIdentityIsNotReplaced(t *testing.T) {
	n := testNode(t)
	if _, err := n.EnsureIdentity(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.path(IdentityFile), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := n.EnsureIdentity(); err == nil {
		t.Fatal("a corrupt identity file must be an error, not a new identity")
	}
	b, _ := os.ReadFile(n.path(IdentityFile))
	if string(b) != "{not json" {
		t.Error("the corrupt file was overwritten")
	}
}

func TestInventory(t *testing.T) {
	n := testNode(t)
	r, err := n.Inventory(context.Background(), "node-a")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := n.Identity()
	if r.AcceleratorProfile != Name || r.CSP != "mock" || r.CSPInstanceID != "node-a" ||
		r.CSPPhysicalHost != id.HostSerial || r.HostSerial != id.HostSerial || r.NodeName != "node-a" {
		t.Errorf("registration = %+v", r)
	}
	if len(r.Devices) != GPUCount {
		t.Fatalf("%d devices", len(r.Devices))
	}
	for i, d := range r.Devices {
		g := id.GPUs[i]
		if d.DeviceID != DeviceID(i) || d.Kind != events.DeviceGPU || d.Serial != g.Serial || d.UUID != g.UUID || d.PCIBusID != g.PCIBusID {
			t.Errorf("device %d = %+v, want %+v", i, d, g)
		}
	}
	// It must be a registration the store accepts once node-monitor adds
	// the node UID and time.
	r.NodeUID, r.SeenAt = "uid-1", time.Now()
	if err := r.Validate(); err != nil {
		t.Error(err)
	}
	key1, _ := store.IdentityKey(r)
	if _, err := n.NewIdentity(); err != nil {
		t.Fatal(err)
	}
	r2, _ := n.Inventory(context.Background(), "node-a")
	if key2, _ := store.IdentityKey(r2); key1 == key2 {
		t.Error("NewIdentity did not change the identity key")
	}
}

func TestInjectionState(t *testing.T) {
	n := testNode(t)
	s, err := n.State()
	if err != nil || len(s.GPUs) != GPUCount || s.Faulty() {
		t.Fatalf("new node state = %+v, %v", s, err)
	}
	steps := []struct {
		name string
		do   func() error
		want func(State) bool
	}{
		{"xid 63 sets row remap pending", func() error { return n.InjectXid(2, 63) },
			func(s State) bool { return s.GPUs[2].RowRemapPending && s.GPUs[2].XidCounts["63"] == 1 }},
		{"xid 79 only counts", func() error { return n.InjectXid(3, 79) },
			func(s State) bool {
				return !s.GPUs[3].RowRemapPending && !s.GPUs[3].Missing && s.GPUs[3].XidCounts["79"] == 1
			}},
		{"xid 79 again", func() error { return n.InjectXid(3, 79) },
			func(s State) bool { return s.GPUs[3].XidCounts["79"] == 2 }},
		{"sdc", func() error { return n.SetSDC(5, true) },
			func(s State) bool { return s.GPUs[5].SDC && !s.GPUs[4].SDC }},
		{"missing", func() error { return n.SetMissing(7, true) },
			func(s State) bool { return s.GPUs[7].Missing }},
		{"sdc off", func() error { return n.SetSDC(5, false) },
			func(s State) bool { return !s.GPUs[5].SDC && s.GPUs[7].Missing && s.GPUs[2].RowRemapPending }},
		{"clear", n.Clear,
			func(s State) bool { return !s.Faulty() && s.GPUs[3].XidCounts == nil }},
	}
	for _, st := range steps {
		if err := st.do(); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		s, err := n.State()
		if err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if !st.want(s) {
			t.Errorf("%s: state = %+v", st.name, s)
		}
	}
	for _, bad := range []func() error{
		func() error { return n.InjectXid(8, 79) },
		func() error { return n.InjectXid(-1, 79) },
		func() error { return n.InjectXid(0, -5) },
		func() error { return n.SetSDC(8, true) },
		func() error { return n.SetMissing(-1, true) },
	} {
		if bad() == nil {
			t.Error("out-of-range injection succeeded")
		}
	}
}

func TestNewIdentityClearsFaults(t *testing.T) {
	n := testNode(t)
	old, _ := n.EnsureIdentity()
	if err := n.SetSDC(1, true); err != nil {
		t.Fatal(err)
	}
	id, err := n.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if id.HostSerial == old.HostSerial {
		t.Error("host serial did not change")
	}
	if s, _ := n.State(); s.Faulty() {
		t.Errorf("faults survived a host replacement: %+v", s)
	}
}

// collector gathers emitted events.
type collector struct {
	mu  sync.Mutex
	evs []events.Event
}

func (c *collector) emit(e events.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evs = append(c.evs, e)
}

func (c *collector) wait(t *testing.T, n int) []events.Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		got := append([]events.Event(nil), c.evs...)
		c.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %d events, want %d: %+v", len(got), n, got)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// startDetector runs the injector detector and returns a stop function that
// waits for it to return.
func startDetector(t *testing.T, n *Node) (*collector, func()) {
	t.Helper()
	d := NewInjector(n)
	d.Poll = 2 * time.Millisecond
	c := &collector{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx, c.emit) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("detector returned %v on cancel", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("detector did not stop on cancel")
			}
		})
	}
	t.Cleanup(stop)
	return c, stop
}

func TestDetector(t *testing.T) {
	n := testNode(t)
	// Started before the directory or the log exist.
	c, _ := startDetector(t, n)
	time.Sleep(10 * time.Millisecond)

	tests := []struct {
		gpu      int
		xid      int64
		severity events.Severity
		message  string
	}{
		{3, 79, events.Hard, "GPU has fallen off the bus."},
		{0, 63, events.Soft, "Row Remapper: New row marked for remapping"},
		{7, 13, events.Info, "Graphics SM Warp Exception"},
		{7, 45, events.Info, "Ch 00000013"},
		{1, 154, events.Hard, "GPU recovery action changed"},
		{4, 62, events.Info, ""}, // not in the catalog
	}
	before := time.Now().Add(-time.Second)
	for _, tc := range tests {
		if err := n.InjectXid(tc.gpu, tc.xid); err != nil {
			t.Fatal(err)
		}
	}
	id, _ := n.Identity()
	got := c.wait(t, len(tests))
	if len(got) != len(tests) {
		t.Fatalf("got %d events, want %d", len(got), len(tests))
	}
	for i, tc := range tests {
		e := got[i]
		if e.Signature != events.XidSignature(tc.xid) || e.Severity != tc.severity || e.DeviceID != DeviceID(tc.gpu) ||
			e.Xid == nil || *e.Xid != tc.xid || e.BurstCount != 1 {
			t.Errorf("event %d = %+v", i, e)
		}
		if e.Source != "" || e.MachineID != "" || e.ID != "" {
			t.Errorf("event %d: detector set fields that are node-monitor's: %+v", i, e)
		}
		if !strings.HasPrefix(e.Message, tc.message) || e.Message == "" {
			t.Errorf("event %d: message %q, want prefix %q", i, e.Message, tc.message)
		}
		if e.Time.Before(before) || e.Time.After(time.Now().Add(time.Second)) {
			t.Errorf("event %d: time %v is not now", i, e.Time)
		}
		if pci, _ := e.Attributes["pci_bus_id"].(string); pci+".0" != id.GPUs[tc.gpu].PCIBusID {
			t.Errorf("event %d: pci_bus_id attribute %q", i, pci)
		}
	}
	if got[2].Attributes["pid"] != int64(4242) || got[2].Attributes["process"] != "python3" {
		t.Errorf("app Xid attributes = %v", got[2].Attributes)
	}
	if got[4].Attributes["recovery_action"] != "Node Reboot Required" {
		t.Errorf("Xid 154 attributes = %v", got[4].Attributes)
	}
}

func TestDetectorTruncationAndPartialLines(t *testing.T) {
	n := testNode(t)
	if _, err := n.EnsureIdentity(); err != nil {
		t.Fatal(err)
	}
	c, _ := startDetector(t, n)
	for i := 0; i < 3; i++ {
		if err := n.InjectXid(i, 79); err != nil {
			t.Fatal(err)
		}
	}
	c.wait(t, 3)

	// Truncate, then write less than was there before.
	if err := os.Truncate(n.LogPath(), 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := n.InjectXid(5, 48); err != nil {
		t.Fatal(err)
	}
	got := c.wait(t, 4)
	if got[3].DeviceID != "gpu5" || got[3].Signature != "xid:48" {
		t.Errorf("event after truncation = %+v", got[3])
	}

	// A line written in two halves is one event, emitted when complete.
	f, err := os.OpenFile(n.LogPath(), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString("[  1.0] NVRM: Xid (PCI:0000:0f:00): 7")
	time.Sleep(10 * time.Millisecond)
	f.WriteString("9, GPU has fallen off the bus.\n[  2.0] usb 1-1: new high-speed USB device\n")
	got = c.wait(t, 5)
	time.Sleep(10 * time.Millisecond)
	if got = c.wait(t, 5); len(got) != 5 {
		t.Fatalf("got %d events, want 5: %+v", len(got), got)
	}
	if got[4].DeviceID != "gpu0" || got[4].Signature != "xid:79" {
		t.Errorf("event from a split line = %+v", got[4])
	}

	// A PCI address that is not one of ours still produces an event, with
	// no device.
	f.WriteString("NVRM: Xid (PCI:0000:ff:00): 79, GPU has fallen off the bus.\n")
	got = c.wait(t, 6)
	if got[5].DeviceID != "" || got[5].Attributes["pci_bus_id"] != "0000:ff:00" {
		t.Errorf("event for an unknown GPU = %+v", got[5])
	}
}

func TestDetectorResumesAfterRestart(t *testing.T) {
	n := testNode(t)
	// Lines that predate the first start are history, not news.
	if err := n.InjectXid(0, 79); err != nil {
		t.Fatal(err)
	}
	c, stop := startDetector(t, n)
	time.Sleep(10 * time.Millisecond)
	if err := n.InjectXid(1, 79); err != nil {
		t.Fatal(err)
	}
	got := c.wait(t, 1)
	if got[0].DeviceID != "gpu1" {
		t.Fatalf("first event = %+v, want the one injected after the start", got[0])
	}
	stop()

	// Injected while the detector is down: reported once it is back, with
	// the time it happened, and nothing is repeated.
	if err := n.InjectXid(2, 63); err != nil {
		t.Fatal(err)
	}
	injected := time.Now()
	time.Sleep(20 * time.Millisecond)
	c2, _ := startDetector(t, n)
	got = c2.wait(t, 1)
	time.Sleep(10 * time.Millisecond)
	if got = c2.wait(t, 1); len(got) != 1 || got[0].DeviceID != "gpu2" {
		t.Fatalf("after restart got %+v, want only the gpu2 event", got)
	}
	if d := got[0].Time.Sub(injected); d > 5*time.Millisecond || d < -time.Second {
		t.Errorf("event time is %v from the injection, want the line's own timestamp", d)
	}
}

func TestPreflight(t *testing.T) {
	type fail struct{ check, device, failure string }
	tests := []struct {
		name   string
		inject func(*Node) error
		fails  []fail
		// results is the number of results per check, in suite order.
		results [3]int
	}{
		{"clean", func(*Node) error { return nil }, nil, [3]int{1, 8, 8}},
		{"sdc on gpu5", func(n *Node) error { return n.SetSDC(5, true) },
			[]fail{{CheckMatmulChecksum, "gpu5", "matmul_checksum_mismatch"}}, [3]int{1, 8, 8}},
		{"row remap on gpu2 from xid 63", func(n *Node) error { return n.InjectXid(2, 63) },
			[]fail{{CheckRowRemapECC, "gpu2", "row_remap_pending"}}, [3]int{1, 8, 8}},
		{"gpu7 missing", func(n *Node) error { return n.SetMissing(7, true) },
			[]fail{{CheckInventory, events.NodeLevelDevice, "inventory_mismatch"}}, [3]int{1, 7, 7}},
		{"xid 79 leaves no lasting state", func(n *Node) error { return n.InjectXid(0, 79) }, nil, [3]int{1, 8, 8}},
		{"several", func(n *Node) error {
			return errors.Join(n.SetSDC(0, true), n.SetSDC(1, true), n.SetRowRemapPending(1, true))
		}, []fail{
			{CheckRowRemapECC, "gpu1", "row_remap_pending"},
			{CheckMatmulChecksum, "gpu0", "matmul_checksum_mismatch"},
			{CheckMatmulChecksum, "gpu1", "matmul_checksum_mismatch"},
		}, [3]int{1, 8, 8}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n := testNode(t)
			if _, err := n.EnsureIdentity(); err != nil {
				t.Fatal(err)
			}
			if err := tc.inject(n); err != nil {
				t.Fatal(err)
			}
			s := Profile{Node: n}.Preflight()
			if s.Version() != SuiteVersion {
				t.Errorf("version = %q", s.Version())
			}
			var got []fail
			for i, c := range s.Checks() {
				res, err := c.Run(context.Background())
				if err != nil {
					t.Fatalf("%s: %v", c.Name(), err)
				}
				if len(res) != tc.results[i] {
					t.Errorf("%s: %d results, want %d", c.Name(), len(res), tc.results[i])
				}
				for _, r := range res {
					if r.DeviceID == "" || r.Value == nil || r.Threshold == nil {
						t.Errorf("%s: incomplete result %+v", c.Name(), r)
					}
					if r.Passed != (r.Failure == "") {
						t.Errorf("%s: passed=%v but failure=%q", c.Name(), r.Passed, r.Failure)
					}
					if !r.Passed {
						got = append(got, fail{c.Name(), r.DeviceID, r.Failure})
						if err := events.PreflightSignature(r.Failure).Validate(); err != nil {
							t.Error(err)
						}
					}
				}
			}
			if !reflect.DeepEqual(got, tc.fails) {
				t.Errorf("failures = %v, want %v", got, tc.fails)
			}
		})
	}
}

func TestPreflightSDCSignatureMatchesPolicy(t *testing.T) {
	if got := events.PreflightSignature(FailureChecksum); got != events.SigPreflightSDC {
		t.Errorf("SDC failure signature = %s, the seeded rule matches %s", got, events.SigPreflightSDC)
	}
	pol, err := Profile{}.DefaultPolicy()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range pol.Rules {
		if r.Match.Signature == events.SigPreflightSDC {
			found = true
		}
	}
	if !found {
		t.Errorf("the default policy has no rule for %s", events.SigPreflightSDC)
	}
}

func TestPreflightWithoutIdentityCannotRun(t *testing.T) {
	checks := Profile{Node: testNode(t)}.Preflight().Checks()
	if _, err := checks[0].Run(context.Background()); err == nil {
		t.Error("inventory check on a node with no identity should be an error, not a result")
	}
}

func gpuResetAction(t *testing.T, n *Node) profile.Action {
	t.Helper()
	for _, a := range (Profile{Node: n}).Actions() {
		if a.Name() == ActionGPUReset {
			return a
		}
	}
	t.Fatal("no gpu_reset action")
	return nil
}

func TestGPUReset(t *testing.T) {
	ctx := context.Background()
	n := testNode(t)
	a := gpuResetAction(t, n)
	// Pending remaps on two GPUs, plus faults a reset must not clear.
	for _, err := range []error{n.InjectXid(2, 63), n.InjectXid(6, 63), n.SetSDC(4, true), n.SetMissing(7, true)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	target := profile.Target{MachineID: "m1", NodeName: "node-a", DeviceID: "gpu2"}

	if err := a.Verify(ctx, target); err == nil || !strings.Contains(err.Error(), "gpu2, gpu6") {
		t.Errorf("Verify before the reset = %v, want it to name gpu2 and gpu6", err)
	}

	// Dry run: all three succeed and nothing changes.
	dry := target
	dry.DryRun = true
	for _, step := range []func(context.Context, profile.Target) error{a.Precheck, a.Execute, a.Verify} {
		if err := step(ctx, dry); err != nil {
			t.Errorf("dry run: %v", err)
		}
	}
	if s, _ := n.State(); !s.GPUs[2].RowRemapPending || !s.GPUs[6].RowRemapPending || s.Resets != 0 {
		t.Fatalf("dry run changed state: %+v", s)
	}

	if err := a.Precheck(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := a.Execute(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := a.Verify(ctx, target); err != nil {
		t.Fatal(err)
	}
	s, _ := n.State()
	// The reset covers every GPU of the node, not only the target.
	if s.GPUs[2].RowRemapPending || s.GPUs[6].RowRemapPending {
		t.Errorf("row remap still pending: %+v", s)
	}
	if !s.GPUs[4].SDC || !s.GPUs[7].Missing {
		t.Errorf("a GPU reset cleared SDC or a missing GPU: %+v", s)
	}
	if s.Resets != 1 || s.GPUs[2].XidCounts != nil {
		t.Errorf("resets = %d, counters = %v", s.Resets, s.GPUs[2].XidCounts)
	}
	// Safe to repeat.
	if err := a.Execute(ctx, target); err != nil {
		t.Errorf("second Execute: %v", err)
	}
}

func TestGPUResetTargets(t *testing.T) {
	ctx := context.Background()
	n := testNode(t)
	a := gpuResetAction(t, n)
	if err := n.SetMissing(3, true); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		target profile.Target
		ok     bool
	}{
		{"whole node", profile.Target{NodeName: "n"}, true},
		{"one gpu", profile.Target{NodeName: "n", DeviceID: "gpu0"}, true},
		{"missing gpu", profile.Target{NodeName: "n", DeviceID: "gpu3"}, false},
		{"not a gpu", profile.Target{NodeName: "n", DeviceID: "nic0"}, false},
		{"gpu out of range", profile.Target{NodeName: "n", DeviceID: "gpu8"}, false},
		{"malformed", profile.Target{NodeName: "n", DeviceID: "gpu01"}, false},
		{"empty target", profile.Target{}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := a.Precheck(ctx, tc.target); (err == nil) != tc.ok {
				t.Errorf("Precheck = %v, want ok=%v", err, tc.ok)
			}
		})
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := a.Execute(cancelled, profile.Target{NodeName: "n"}); !errors.Is(err, context.Canceled) {
		t.Errorf("Execute with a cancelled context = %v", err)
	}
}

func TestParseInject(t *testing.T) {
	tests := []struct {
		args []string
		want InjectRequest
		ok   bool
	}{
		{[]string{"xid", "79", "--gpu", "3"}, InjectRequest{Op: OpXid, Xid: 79, GPU: 3}, true},
		{[]string{"--gpu", "3", "xid", "79"}, InjectRequest{Op: OpXid, Xid: 79, GPU: 3}, true},
		{[]string{"xid", "--gpu=0", "63"}, InjectRequest{Op: OpXid, Xid: 63, GPU: 0}, true},
		{[]string{"sdc", "--gpu", "5"}, InjectRequest{Op: OpSDC, GPU: 5}, true},
		{[]string{"sdc", "--gpu", "5", "--unset"}, InjectRequest{Op: OpSDC, GPU: 5, Unset: true}, true},
		{[]string{"missing", "--gpu", "7"}, InjectRequest{Op: OpMissing, GPU: 7}, true},
		{[]string{"component", "memory_pattern:*"}, InjectRequest{Op: OpComponent, Fault: "memory_pattern:*"}, true},
		{[]string{"component", "cpu_compute:cpu3:slow", "--unset"}, InjectRequest{Op: OpComponent, Fault: "cpu_compute:cpu3:slow", Unset: true}, true},
		{[]string{"component"}, InjectRequest{}, false},
		{[]string{"component", "not a fault"}, InjectRequest{}, false},
		{[]string{"clear"}, InjectRequest{Op: OpClear}, true},
		{[]string{"new-identity"}, InjectRequest{Op: OpNewIdentity}, true},
		{[]string{"status"}, InjectRequest{Op: OpStatus}, true},
		{nil, InjectRequest{}, false},
		{[]string{"xid", "79"}, InjectRequest{}, false},         // no --gpu
		{[]string{"xid", "--gpu", "3"}, InjectRequest{}, false}, // no number
		{[]string{"xid", "seventy", "--gpu", "3"}, InjectRequest{}, false},
		{[]string{"xid", "79", "--gpu", "8"}, InjectRequest{}, false},
		{[]string{"xid", "79", "80", "--gpu", "1"}, InjectRequest{}, false},
		{[]string{"sdc"}, InjectRequest{}, false},
		{[]string{"clear", "--unset"}, InjectRequest{}, false},
		{[]string{"clear", "extra"}, InjectRequest{}, false},
		{[]string{"explode"}, InjectRequest{}, false},
		{[]string{"xid", "79", "--bogus"}, InjectRequest{}, false},
	}
	for _, tc := range tests {
		got, err := ParseInject(tc.args)
		if (err == nil) != tc.ok {
			t.Errorf("ParseInject(%v) error = %v, want ok=%v", tc.args, err, tc.ok)
			continue
		}
		if !tc.ok {
			continue
		}
		if got != tc.want {
			t.Errorf("ParseInject(%v) = %+v, want %+v", tc.args, got, tc.want)
		}
		// Args is the inverse of ParseInject.
		back, err := ParseInject(got.Args())
		if err != nil || back != got {
			t.Errorf("ParseInject(%v.Args() = %v) = %+v, %v", got, got.Args(), back, err)
		}
	}
}

func TestApply(t *testing.T) {
	n := testNode(t)
	old, _ := n.EnsureIdentity()
	var out bytes.Buffer
	for _, args := range [][]string{
		{"xid", "63", "--gpu", "1"},
		{"sdc", "--gpu", "2"},
		{"missing", "--gpu", "3"},
	} {
		r, err := ParseInject(args)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Apply(r, &out); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := n.State()
	if !s.GPUs[1].RowRemapPending || !s.GPUs[2].SDC || !s.GPUs[3].Missing {
		t.Errorf("state after Apply = %+v", s)
	}
	out.Reset()
	if err := n.Apply(InjectRequest{Op: OpStatus}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), old.HostSerial) || !strings.Contains(out.String(), `"sdc": true`) {
		t.Errorf("status output:\n%s", out.String())
	}
	if err := n.Apply(InjectRequest{Op: OpSDC, GPU: 2, Unset: true}, &out); err != nil {
		t.Fatal(err)
	}
	if s, _ := n.State(); s.GPUs[2].SDC {
		t.Error("--unset did not remove the SDC flag")
	}
	if err := n.Apply(InjectRequest{Op: OpClear}, &out); err != nil {
		t.Fatal(err)
	}
	if s, _ := n.State(); s.Faulty() {
		t.Errorf("state after clear = %+v", s)
	}
	if err := n.Apply(InjectRequest{Op: OpNewIdentity}, &out); err != nil {
		t.Fatal(err)
	}
	if id, _ := n.Identity(); id.HostSerial == old.HostSerial {
		t.Error("new-identity kept the host serial")
	}
	if err := n.Apply(InjectRequest{Op: "explode"}, &out); err == nil {
		t.Error("unknown op succeeded")
	}
}

func TestProfileUsesEnvDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "from-env")
	t.Setenv(EnvDir, dir)
	p, err := profile.Get(Name)
	if err != nil {
		t.Fatal(err)
	}
	inv, ok := p.(interface {
		Inventory(context.Context, string) (store.Registration, error)
	})
	if !ok {
		t.Fatal("the registered profile has no Inventory method")
	}
	if _, err := inv.Inventory(context.Background(), "node-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, IdentityFile)); err != nil {
		t.Errorf("identity was not written under %s: %v", EnvDir, err)
	}
	t.Setenv(EnvDir, "")
	if DirFromEnv() != DefaultDir {
		t.Errorf("default dir = %q", DirFromEnv())
	}
	if err := profile.Validate(p); err != nil {
		t.Error(err)
	}
	if len(p.Detectors()) != 1 || p.Detectors()[0].Name() != DetectorInjector {
		t.Errorf("detectors = %v", p.Detectors())
	}
}

func TestFollowOn(t *testing.T) {
	x := func(n int64) events.Event { return events.Event{Xid: &n} }
	p := Profile{}
	if !p.FollowOn(x(45)) || p.FollowOn(x(79)) || p.FollowOn(events.Event{}) {
		t.Error("only Xid 45 is a follow-on")
	}
}

func TestComponentFaults(t *testing.T) {
	n := Open(t.TempDir())
	p := Profile{Node: n}
	apply := func(args ...string) {
		t.Helper()
		r, err := ParseInject(args)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Apply(r, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(faults ...string) {
		t.Helper()
		got, err := p.ComponentFaults()
		if err != nil || strings.Join(got, ",") != strings.Join(faults, ",") {
			t.Fatalf("faults = %v, %v; want %v", got, err, faults)
		}
	}
	want()
	apply("component", "memory_pattern:*")
	apply("component", "cpu_compute:cpu3:slow")
	apply("component", "memory_pattern:*") // planting twice is one fault
	want("cpu_compute:cpu3:slow", "memory_pattern:*")
	apply("component", "cpu_compute:cpu3:slow", "--unset")
	want("memory_pattern:*")
	apply("clear")
	want()
}
