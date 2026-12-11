package monitor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/profile/fake"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

const testNodeName = "k3d-agent-0"

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// flakyStore is a NodeWriter that fails on demand and records calls.
type flakyStore struct {
	store.NodeWriter
	mu             sync.Mutex
	failAppends    int // fail this many AppendEvents calls
	failAfterWrite bool
	failRegisters  int
	failHeartbeats int
	appendCalls    int
	batches        []int
	heartbeats     []time.Time
}

var errStoreDown = errors.New("store is down")

func (s *flakyStore) AppendEvents(ctx context.Context, evs []events.Event) error {
	s.mu.Lock()
	s.appendCalls++
	fail := s.failAppends > 0
	if fail {
		s.failAppends--
	}
	afterWrite := s.failAfterWrite
	s.mu.Unlock()
	if fail && !afterWrite {
		return errStoreDown
	}
	if err := s.NodeWriter.AppendEvents(ctx, evs); err != nil {
		return err
	}
	if fail {
		return errStoreDown // committed, but the caller never heard
	}
	s.mu.Lock()
	s.batches = append(s.batches, len(evs))
	s.mu.Unlock()
	return nil
}

func (s *flakyStore) RegisterMachine(ctx context.Context, r store.Registration) (store.Machine, error) {
	s.mu.Lock()
	fail := s.failRegisters > 0
	if fail {
		s.failRegisters--
	}
	s.mu.Unlock()
	if fail {
		return store.Machine{}, errStoreDown
	}
	return s.NodeWriter.RegisterMachine(ctx, r)
}

func (s *flakyStore) Heartbeat(ctx context.Context, id string, at time.Time) error {
	s.mu.Lock()
	fail := s.failHeartbeats > 0
	if fail {
		s.failHeartbeats--
	} else {
		s.heartbeats = append(s.heartbeats, at)
	}
	s.mu.Unlock()
	if fail {
		return errStoreDown
	}
	return s.NodeWriter.Heartbeat(ctx, id, at)
}

func (s *flakyStore) calls() (appends int, batches []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendCalls, append([]int(nil), s.batches...)
}

// harness is an engine on the fake profile with a memstore, a fake cluster
// and a clock the test moves by hand.
type harness struct {
	t     *testing.T
	clock *fakeClock
	mem   *memstore.Store
	store *flakyStore
	kube  *FakeKube
	node  *fake.Node
	eng   *Engine
}

func newHarness(t *testing.T, tweak func(*Options)) *harness {
	t.Helper()
	h := &harness{t: t, clock: &fakeClock{t: t0}, kube: NewFakeKube()}
	h.mem = memstore.NewWithClock(h.clock.Now)
	h.store = &flakyStore{NodeWriter: h.mem}
	h.node = fake.Open(filepath.Join(t.TempDir(), "fake"))
	h.kube.SetNode(testNodeName, "node-uid-1", map[string]string{
		profile.NodeLabel: fake.Name,
		ZoneLabel:         "k3d-zone-a",
	})
	o := Options{
		Profile:  fake.Profile{Node: h.node},
		NodeName: testNodeName,
		Store:    h.store,
		Kube:     h.kube,
		Now:      h.clock.Now,
		RetryMin: time.Second,
		RetryMax: 8 * time.Second,
	}
	if tweak != nil {
		tweak(&o)
	}
	eng, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	h.eng = eng
	return h
}

func (h *harness) register() string {
	h.t.Helper()
	if err := h.eng.Register(context.Background()); err != nil {
		h.t.Fatal(err)
	}
	return h.eng.MachineID()
}

// step moves the clock and ticks.
func (h *harness) step(d time.Duration) {
	h.clock.Advance(d)
	h.eng.Tick(context.Background())
}

// observe hands the engine a raw Xid signal the way the detector would.
func (h *harness) observe(xid int64, gpu int, sev events.Severity) {
	h.eng.Observe(context.Background(), events.Event{
		Time:       h.clock.Now(),
		Signature:  events.XidSignature(xid),
		Severity:   sev,
		DeviceID:   fake.DeviceID(gpu),
		Xid:        &xid,
		BurstCount: 1,
		Message:    fmt.Sprintf("xid %d", xid),
	})
}

// stored returns a machine's events in the order they were written.
func (h *harness) stored(machineID string) []events.Event {
	h.t.Helper()
	evs, err := h.mem.ListEvents(context.Background(), store.EventFilter{MachineID: machineID})
	if err != nil {
		h.t.Fatal(err)
	}
	sort.Slice(evs, func(i, j int) bool { return evs[i].IngestedAt.Before(evs[j].IngestedAt) })
	return evs
}

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func TestNewValidatesOptions(t *testing.T) {
	good := Options{Profile: fake.Profile{}, NodeName: "n", Store: memstore.New(), Kube: NewFakeKube()}
	if _, err := New(good); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		break_ func(*Options)
	}{
		{"no profile", func(o *Options) { o.Profile = nil }},
		{"no node name", func(o *Options) { o.NodeName = "" }},
		{"no store", func(o *Options) { o.Store = nil }},
		{"no kube", func(o *Options) { o.Kube = nil }},
		{"profile without inventory", func(o *Options) { o.Profile = noInventoryProfile{} }},
	}
	for _, tc := range tests {
		o := good
		tc.break_(&o)
		if _, err := New(o); err == nil {
			t.Errorf("%s: New succeeded", tc.name)
		}
	}
}

// noInventoryProfile is a profile that is still a stub on the node side.
type noInventoryProfile struct{ fake.Profile }

func (noInventoryProfile) Inventory() {}

func TestRegister(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	if h.eng.Ready() || h.eng.MachineID() != "" {
		t.Fatal("ready before registration")
	}
	id := h.register()
	if !h.eng.Ready() || id == "" {
		t.Fatal("not ready after registration")
	}

	m, err := h.mem.GetMachine(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	ident, _ := h.node.Identity()
	if m.State != fsm.Initial || m.AcceleratorProfile != fake.Name || m.NodeName != testNodeName ||
		m.CSP != "mock" || m.CSPInstanceID != testNodeName || m.CSPPhysicalHost != ident.HostSerial ||
		m.HostSerial != ident.HostSerial || m.Zone != "k3d-zone-a" || !m.FirstSeen.Equal(t0) {
		t.Errorf("machine = %+v", m)
	}
	if !m.LastHeartbeat.Equal(t0) {
		t.Errorf("last heartbeat = %v, want one at registration", m.LastHeartbeat)
	}
	att, err := h.mem.GetAttachment(ctx, testNodeName)
	if err != nil {
		t.Fatal(err)
	}
	if att.MachineID != id || att.NodeUID != "node-uid-1" {
		t.Errorf("attachment = %+v", att)
	}
	devs, err := h.mem.ListDevices(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 8 {
		t.Fatalf("%d devices, want 8", len(devs))
	}
	for i, d := range devs {
		g := ident.GPUs[i]
		if d.DeviceID != fake.DeviceID(i) || d.Kind != events.DeviceGPU || d.Serial != g.Serial || d.UUID != g.UUID || d.PCIBusID != g.PCIBusID {
			t.Errorf("device %d = %+v, want %+v", i, d, g)
		}
	}

	// A restart on the same hardware is the same machine, in the state it
	// was in.
	h2 := newHarness(t, func(o *Options) { o.Profile = fake.Profile{Node: h.node}; o.Store = h.store })
	h2.kube = h.kube
	if again := h2.register(); again != id {
		t.Errorf("re-registering the same hardware made machine %s, want %s", again, id)
	}
	if n := h.eng.Metrics.Registrations.Load(); n != 1 {
		t.Errorf("registrations metric = %d", n)
	}
}

func TestRegisterRetries(t *testing.T) {
	h := newHarness(t, nil)
	h.kube.SetError(errors.New("apiserver unreachable"))
	h.store.failRegisters = 1

	h.eng.Tick(context.Background()) // attempt 1: Kubernetes down
	if h.eng.Ready() {
		t.Fatal("ready with Kubernetes down")
	}
	h.kube.SetError(nil)
	h.step(500 * time.Millisecond) // inside the 1s backoff: no attempt
	if n, _ := h.kube.Calls(); n != 1 {
		t.Fatalf("%d Node calls, want 1: retried inside the backoff", n)
	}
	h.step(500 * time.Millisecond) // attempt 2: store down
	if h.eng.Ready() {
		t.Fatal("ready with the store down")
	}
	h.step(time.Second) // inside the 2s backoff
	if n, _ := h.kube.Calls(); n != 2 {
		t.Fatalf("%d Node calls, want 2", n)
	}
	h.step(time.Second) // attempt 3 succeeds
	if !h.eng.Ready() {
		t.Fatal("not ready after the store came back")
	}
	if n := h.eng.Metrics.RegisterErrors.Load(); n != 2 {
		t.Errorf("register errors = %d, want 2", n)
	}
}

func TestSignalBeforeRegistrationIsDropped(t *testing.T) {
	h := newHarness(t, nil)
	h.observe(79, 3, events.Hard)
	if n := h.eng.Metrics.EventsDropped.Load(); n != 1 {
		t.Errorf("dropped = %d, want 1", n)
	}
}

func TestEventIsStampedAndWritten(t *testing.T) {
	h := newHarness(t, nil)
	id := h.register()
	h.kube.SetWorkloads(testNodeName,
		events.Workload{Namespace: "training", Pod: "llm-0", Job: "llm"},
		events.Workload{Namespace: "training", Pod: "llm-1", Job: "llm"})

	h.clock.Advance(time.Second)
	at := h.clock.Now()
	h.observe(79, 3, events.Hard)

	h.step(DefaultDedupeWindow - time.Second)
	if got := h.stored(id); len(got) != 0 {
		t.Fatalf("event written before its window closed: %+v", got)
	}
	h.step(time.Second)          // the window closes and the event is queued
	h.step(DefaultWriteInterval) // the next batch write
	got := h.stored(id)
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	e := got[0]
	if e.MachineID != id || e.Source != events.SourceNodeMonitor || e.NodeName != testNodeName ||
		e.Signature != "xid:79" || e.Severity != events.Hard || e.DeviceID != "gpu3" || e.BurstCount != 1 ||
		e.Xid == nil || *e.Xid != 79 || !e.Time.Equal(at) || e.Message != "xid 79" {
		t.Errorf("event = %+v", e)
	}
	if !uuidRE.MatchString(e.ID) {
		t.Errorf("event ID %q is not a UUID", e.ID)
	}
	if len(e.Workloads) != 2 || e.Workloads[0].Pod != "llm-0" || e.Workloads[1].Job != "llm" {
		t.Errorf("workloads = %+v", e.Workloads)
	}
	m := &h.eng.Metrics
	if m.Signals.Load() != 1 || m.EventsEmitted.Load() != 1 || m.EventsWritten.Load() != 1 || m.Queued.Load() != 0 {
		t.Errorf("metrics: signals %d emitted %d written %d queued %d",
			m.Signals.Load(), m.EventsEmitted.Load(), m.EventsWritten.Load(), m.Queued.Load())
	}
}

func TestEventWithoutWorkloadsWhenKubernetesIsDown(t *testing.T) {
	h := newHarness(t, nil)
	id := h.register()
	h.kube.SetError(errors.New("apiserver unreachable"))
	h.observe(79, 0, events.Hard)
	h.step(DefaultDedupeWindow)
	got := h.stored(id)
	if len(got) != 1 || got[0].Workloads != nil {
		t.Fatalf("got %+v, want the event written without workloads", got)
	}
}

func TestWorkloadsAreCached(t *testing.T) {
	h := newHarness(t, nil)
	h.register()
	for i := 0; i < 50; i++ {
		h.observe(79, i%8, events.Hard)
	}
	if _, n := h.kube.Calls(); n != 1 {
		t.Errorf("%d pod lists for one burst, want 1", n)
	}
	h.clock.Advance(DefaultWorkloadTTL)
	h.observe(79, 0, events.Hard)
	if _, n := h.kube.Calls(); n != 2 {
		t.Errorf("%d pod lists after the cache expired, want 2", n)
	}
}

// TestBurstCounting drives raw signals through the whole engine and checks
// what lands in the store.
func TestBurstCounting(t *testing.T) {
	type signal struct {
		at  time.Duration
		xid int64
		gpu int
		sev events.Severity
	}
	type want struct {
		signature events.Signature
		device    string
		count     int64
		followOn  int64 // folded xid:45 count
	}
	tests := []struct {
		name    string
		signals []signal
		want    []want
	}{
		{"one signal", []signal{{0, 79, 3, events.Hard}}, []want{{"xid:79", "gpu3", 1, 0}}},
		{"xid 79 and dozens of repeats are one event", func() []signal {
			var s []signal
			for i := 0; i < 40; i++ {
				s = append(s, signal{time.Duration(i) * 100 * time.Millisecond, 79, 3, events.Hard})
			}
			return s
		}(), []want{{"xid:79", "gpu3", 40, 0}}},
		{"three GPUs at once are three events", []signal{
			{0, 79, 0, events.Hard}, {0, 79, 1, events.Hard}, {0, 79, 2, events.Hard}, {time.Second, 79, 1, events.Hard},
		}, []want{{"xid:79", "gpu0", 1, 0}, {"xid:79", "gpu1", 2, 0}, {"xid:79", "gpu2", 1, 0}}},
		{"a recurrence after the window is a second event", []signal{
			{0, 63, 5, events.Soft}, {10 * time.Second, 63, 5, events.Soft}, {45 * time.Second, 63, 5, events.Soft},
		}, []want{{"xid:63", "gpu5", 2, 0}, {"xid:63", "gpu5", 1, 0}}},
		{"xid 45 folds into the xid 13 before it", []signal{
			{0, 13, 7, events.Info}, {time.Second, 45, 7, events.Info}, {2 * time.Second, 13, 7, events.Info}, {3 * time.Second, 45, 7, events.Info},
		}, []want{{"xid:13", "gpu7", 2, 2}}},
		{"xid 45 alone is its own event", []signal{
			{0, 45, 7, events.Info}, {time.Second, 45, 7, events.Info},
		}, []want{{"xid:45", "gpu7", 2, 0}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil)
			id := h.register()
			var elapsed time.Duration
			for _, s := range tc.signals {
				// Tick once a second up to the signal, as Run would.
				for elapsed+time.Second <= s.at {
					h.step(time.Second)
					elapsed += time.Second
				}
				h.clock.Advance(s.at - elapsed)
				elapsed = s.at
				h.observe(s.xid, s.gpu, s.sev)
			}
			for i := 0; i < 40; i++ {
				h.step(time.Second)
			}
			got := h.stored(id)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d events, want %d: %+v", len(got), len(tc.want), got)
			}
			for i, w := range tc.want {
				g := got[i]
				var folded int64
				if fo, ok := g.Attributes[AttrFollowOn].(map[string]any); ok {
					folded, _ = fo["xid:45"].(int64)
				}
				if g.Signature != w.signature || g.DeviceID != w.device || g.BurstCount != w.count || folded != w.followOn {
					t.Errorf("event %d = %s on %s x%d (+%d follow-ons), want %+v", i, g.Signature, g.DeviceID, g.BurstCount, folded, w)
				}
			}
			if n := h.eng.Metrics.Signals.Load(); n != int64(len(tc.signals)) {
				t.Errorf("signals metric = %d, want %d", n, len(tc.signals))
			}
		})
	}
}

func TestBatching(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.DedupeWindow = time.Second
		o.WriteInterval = 5 * time.Second
		o.MaxBatch = 3
	})
	id := h.register()
	h.step(0) // first write tick: nothing queued, next write in 5s
	for gpu := 0; gpu < 7; gpu++ {
		h.observe(79, gpu, events.Hard)
	}
	h.step(time.Second) // windows close; the write is not due yet
	if n, _ := h.store.calls(); n != 0 {
		t.Fatalf("%d writes before the write interval", n)
	}
	if q := h.eng.Metrics.Queued.Load(); q != 7 {
		t.Fatalf("queued = %d, want 7", q)
	}
	h.step(3 * time.Second)
	if n, _ := h.store.calls(); n != 0 {
		t.Fatalf("%d writes before the write interval", n)
	}
	h.step(time.Second) // 5s: one flush, split by MaxBatch
	_, batches := h.store.calls()
	if fmt.Sprint(batches) != "[3 3 1]" {
		t.Errorf("batches = %v, want [3 3 1]", batches)
	}
	if got := h.stored(id); len(got) != 7 {
		t.Errorf("%d events stored, want 7", len(got))
	}
	// Nothing queued: no empty writes.
	h.step(5 * time.Second)
	if n, _ := h.store.calls(); n != 3 {
		t.Errorf("%d AppendEvents calls, want 3: an empty batch was written", n)
	}
}

func TestWriteRetry(t *testing.T) {
	tests := []struct {
		name string
		// afterWrite: the store commits the batch and then reports an
		// error, so the retry sends rows that are already there.
		afterWrite bool
	}{
		{"store rejects the write", false},
		{"store commits but the reply is lost", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(o *Options) { o.DedupeWindow = time.Second })
			id := h.register()
			h.store.failAppends = 3
			h.store.failAfterWrite = tc.afterWrite
			h.observe(79, 1, events.Hard)
			h.observe(63, 2, events.Soft)

			h.step(time.Second) // attempt 1 fails; retry in 1s
			wantCalls := 1
			check := func(when string) {
				t.Helper()
				if n, _ := h.store.calls(); n != wantCalls {
					t.Fatalf("%s: %d write attempts, want %d", when, n, wantCalls)
				}
			}
			check("first attempt")
			if q := h.eng.Metrics.Queued.Load(); q != 2 {
				t.Fatalf("queued = %d after a failed write, want 2: events were lost", q)
			}
			// More events arrive while the store is down.
			h.observe(79, 5, events.Hard)

			h.step(500 * time.Millisecond)
			check("inside the 1s backoff")
			h.step(500 * time.Millisecond) // attempt 2 fails; retry in 2s
			wantCalls = 2
			check("second attempt")
			h.step(time.Second)
			check("inside the 2s backoff")
			h.step(time.Second) // attempt 3 fails; retry in 4s
			wantCalls = 3
			check("third attempt")
			h.step(3 * time.Second)
			check("inside the 4s backoff")
			h.step(time.Second) // attempt 4 succeeds
			wantCalls = 4
			check("fourth attempt")

			got := h.stored(id)
			if len(got) != 3 {
				t.Fatalf("%d events stored, want 3 with none lost or doubled: %+v", len(got), got)
			}
			seen := map[string]bool{}
			for _, e := range got {
				if seen[e.ID] {
					t.Errorf("event %s stored twice", e.ID)
				}
				seen[e.ID] = true
			}
			m := &h.eng.Metrics
			if m.WriteErrors.Load() != 3 || m.EventsWritten.Load() != 3 || m.Queued.Load() != 0 || m.EventsDropped.Load() != 0 {
				t.Errorf("metrics: write errors %d written %d queued %d dropped %d",
					m.WriteErrors.Load(), m.EventsWritten.Load(), m.Queued.Load(), m.EventsDropped.Load())
			}
			// The backoff is reset: the next write goes at the normal interval.
			h.observe(79, 6, events.Hard)
			h.step(DefaultWriteInterval)
			if got := h.stored(id); len(got) != 4 {
				t.Errorf("%d events stored after recovery, want 4", len(got))
			}
		})
	}
}

func TestQueueIsBounded(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.DedupeWindow = time.Second; o.MaxQueue = 3 })
	id := h.register()
	h.store.failAppends = 1
	for gpu := 0; gpu < 5; gpu++ {
		h.observe(79, gpu, events.Hard)
	}
	h.step(time.Second)
	if d := h.eng.Metrics.EventsDropped.Load(); d != 2 {
		t.Errorf("dropped = %d, want 2", d)
	}
	h.step(time.Second)
	got := h.stored(id)
	if len(got) != 3 || got[0].DeviceID != "gpu2" {
		t.Errorf("stored %+v, want the newest 3", got)
	}
}

func TestShutdownFlushesOpenEvents(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.RetryMin = time.Millisecond; o.RetryMax = 2 * time.Millisecond })
	id := h.register()
	h.observe(79, 1, events.Hard)
	h.observe(79, 1, events.Hard)
	h.store.failAppends = 2 // the store is down for the first two tries
	if err := h.eng.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := h.stored(id)
	if len(got) != 1 || got[0].BurstCount != 2 {
		t.Fatalf("stored %+v, want the open burst written on shutdown", got)
	}

	// If the store never comes back, Shutdown says what was lost.
	h.observe(63, 2, events.Soft)
	h.store.failAppends = 1 << 30
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := h.eng.Shutdown(ctx); err == nil || !strings.Contains(err.Error(), "1 events") {
		t.Errorf("Shutdown with the store down = %v", err)
	}
}

func TestHeartbeat(t *testing.T) {
	h := newHarness(t, nil)
	id := h.register()
	for i := 0; i < 95; i++ {
		h.step(time.Second)
	}
	h.store.mu.Lock()
	beats := append([]time.Time(nil), h.store.heartbeats...)
	h.store.mu.Unlock()
	want := []time.Duration{0, 30 * time.Second, 60 * time.Second, 90 * time.Second}
	if len(beats) != len(want) {
		t.Fatalf("%d heartbeats in 95s, want %d: %v", len(beats), len(want), beats)
	}
	for i, w := range want {
		if !beats[i].Equal(t0.Add(w)) {
			t.Errorf("heartbeat %d at %v, want t0+%v", i, beats[i], w)
		}
	}
	m, _ := h.mem.GetMachine(context.Background(), id)
	if !m.LastHeartbeat.Equal(t0.Add(90 * time.Second)) {
		t.Errorf("stored last heartbeat = %v", m.LastHeartbeat)
	}
	if got := h.eng.Metrics.LastHeartbeat.Load(); got != t0.Add(90*time.Second).UnixNano() {
		t.Errorf("last heartbeat metric = %d", got)
	}

	// A failed heartbeat is counted and the next one still goes out.
	h.store.failHeartbeats = 1
	for i := 0; i < 60; i++ {
		h.step(time.Second)
	}
	if n := h.eng.Metrics.HeartbeatErrors.Load(); n != 1 {
		t.Errorf("heartbeat errors = %d, want 1", n)
	}
	m, _ = h.mem.GetMachine(context.Background(), id)
	if !m.LastHeartbeat.Equal(t0.Add(150 * time.Second)) {
		t.Errorf("last heartbeat after a failure = %v, want t0+150s", m.LastHeartbeat)
	}
	if m.State != fsm.Initial || m.StateVersion != 1 {
		t.Errorf("node-monitor changed the machine's state: %+v", m)
	}
}

func TestIdentityChangeRegistersAgain(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	old := h.register()
	h.step(DefaultIdentityInterval)
	if h.eng.MachineID() != old || h.eng.Metrics.Registrations.Load() != 1 {
		t.Fatal("registered again although the identity did not change")
	}

	// An event is open on the old hardware when the host is replaced.
	h.observe(79, 3, events.Hard)
	if _, err := h.node.NewIdentity(); err != nil {
		t.Fatal(err)
	}
	h.step(DefaultIdentityInterval)
	fresh := h.eng.MachineID()
	if fresh == old {
		t.Fatal("still the old machine after the identity file changed")
	}
	if n := h.eng.Metrics.Registrations.Load(); n != 2 {
		t.Errorf("registrations = %d, want 2", n)
	}

	// The new hardware is a new machine in UNTESTED, attached to the node.
	m, err := h.mem.GetMachine(ctx, fresh)
	if err != nil {
		t.Fatal(err)
	}
	ident, _ := h.node.Identity()
	if m.State != fsm.Initial || m.HostSerial != ident.HostSerial {
		t.Errorf("new machine = %+v", m)
	}
	if att, _ := h.mem.GetAttachment(ctx, testNodeName); att.MachineID != fresh {
		t.Errorf("node is attached to %s, want the new machine", att.MachineID)
	}
	// The old machine is displaced, not retired: that transition is the
	// controller's.
	displaced, err := h.mem.ListDisplacedMachines(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(displaced) != 1 || displaced[0].ID != old || displaced[0].State != fsm.Initial {
		t.Errorf("displaced = %+v, want the old machine untouched", displaced)
	}

	// New signals belong to the new machine; the open one stays with the old.
	h.observe(63, 0, events.Soft)
	h.step(DefaultDedupeWindow)
	if got := h.stored(old); len(got) != 1 || got[0].Signature != "xid:79" {
		t.Errorf("old machine's events = %+v", got)
	}
	if got := h.stored(fresh); len(got) != 1 || got[0].Signature != "xid:63" {
		t.Errorf("new machine's events = %+v", got)
	}
	// Heartbeats now go to the new machine only.
	oldM, _ := h.mem.GetMachine(ctx, old)
	newM, _ := h.mem.GetMachine(ctx, fresh)
	if !newM.LastHeartbeat.After(oldM.LastHeartbeat) {
		t.Errorf("heartbeats: old %v, new %v", oldM.LastHeartbeat, newM.LastHeartbeat)
	}
}

func TestIdentityChangeRetriesRegistration(t *testing.T) {
	h := newHarness(t, nil)
	old := h.register()
	if err := h.node.DeleteIdentity(); err != nil { // deleted, not replaced: re-reading writes a new one
		t.Fatal(err)
	}
	h.store.failRegisters = 1
	h.step(DefaultIdentityInterval)
	if h.eng.MachineID() != old || !h.eng.Ready() {
		t.Fatal("a failed re-registration should leave the engine on the old machine")
	}
	h.step(DefaultIdentityInterval)
	if h.eng.MachineID() == old {
		t.Fatal("re-registration was not retried")
	}
}

func TestHandler(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.DedupeWindow = time.Second })
	srv := httptest.NewServer(h.eng.Handler())
	defer srv.Close()
	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := get("/healthz"); code != 200 {
		t.Errorf("/healthz = %d", code)
	}
	if code, _ := get("/readyz"); code != 503 {
		t.Errorf("/readyz before registration = %d, want 503", code)
	}
	h.register()
	if code, _ := get("/readyz"); code != 200 {
		t.Errorf("/readyz after registration = %d", code)
	}
	h.observe(79, 1, events.Hard)
	h.observe(79, 1, events.Hard)
	h.store.failAppends = 1
	h.step(time.Second)
	h.step(time.Second)
	code, body := get("/metrics")
	if code != 200 {
		t.Fatalf("/metrics = %d", code)
	}
	for _, line := range []string{
		"node_monitor_signals_total 2",
		"node_monitor_events_emitted_total 1",
		"node_monitor_events_written_total 1",
		"node_monitor_write_errors_total 1",
		"node_monitor_registrations_total 1",
		"node_monitor_events_queued 0",
		"node_monitor_ready 1",
		fmt.Sprintf("node_monitor_last_heartbeat_timestamp_seconds %d.000", t0.Unix()),
	} {
		if !strings.Contains(body, line+"\n") {
			t.Errorf("/metrics is missing %q:\n%s", line, body)
		}
	}
}

// TestRun runs the real loop on the fake profile: an injected Xid goes
// through the log file, the detector, dedupe and the batch writer into the
// store, and a clean stop flushes what is still open.
func TestRun(t *testing.T) {
	mem := memstore.New()
	kube := NewFakeKube()
	kube.SetNode(testNodeName, "node-uid-1", nil)
	node := fake.Open(filepath.Join(t.TempDir(), "fake"))
	eng, err := New(Options{
		Profile:       fastProfile{fake.Profile{Node: node}},
		NodeName:      testNodeName,
		Store:         mem,
		Kube:          kube,
		DedupeWindow:  20 * time.Millisecond,
		WriteInterval: 5 * time.Millisecond,
		TickInterval:  2 * time.Millisecond,
		RetryMin:      time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				cancel()
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	waitFor("registration", eng.Ready)
	id := eng.MachineID()
	events_ := func() []events.Event {
		evs, _ := mem.ListEvents(context.Background(), store.EventFilter{MachineID: id})
		return evs
	}
	// Let the detector take its starting position before the first line.
	time.Sleep(20 * time.Millisecond)

	for i := 0; i < 3; i++ {
		if err := node.InjectXid(3, 79); err != nil {
			t.Fatal(err)
		}
	}
	waitFor("the burst to be written", func() bool { return len(events_()) == 1 })
	if e := events_()[0]; e.Signature != "xid:79" || e.DeviceID != "gpu3" || e.BurstCount != 3 || e.Severity != events.Hard {
		t.Errorf("event = %+v", e)
	}

	// Stop while an event is still open: it must be written on the way out.
	if err := node.InjectXid(0, 63); err != nil {
		t.Fatal(err)
	}
	waitFor("the detector to read the line", func() bool { return eng.Metrics.Signals.Load() == 4 })
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	if got := events_(); len(got) != 2 {
		t.Fatalf("%d events after shutdown, want 2: %+v", len(got), got)
	}
	m, _ := mem.GetMachine(context.Background(), id)
	if m.State != fsm.Initial || m.LastHeartbeat.IsZero() {
		t.Errorf("machine after the run = %+v", m)
	}
}

// fastProfile is the fake profile with a detector that polls quickly.
type fastProfile struct{ fake.Profile }

func (p fastProfile) Detectors() []profile.Detector {
	d := fake.NewInjector(p.Node)
	d.Poll = 2 * time.Millisecond
	return []profile.Detector{d}
}

// flappingDetector fails a few times before it settles.
type flappingDetector struct {
	mu    sync.Mutex
	runs  int
	fails int
}

func (d *flappingDetector) Name() string { return "flapping" }

func (d *flappingDetector) Run(ctx context.Context, emit profile.Emit) error {
	d.mu.Lock()
	d.runs++
	run := d.runs
	d.mu.Unlock()
	if run <= d.fails {
		return errors.New("source lost")
	}
	x := int64(79)
	emit(events.Event{Signature: "xid:79", Severity: events.Hard, DeviceID: "gpu0", Xid: &x, BurstCount: 1})
	<-ctx.Done()
	return nil
}

type detectorsProfile struct {
	fake.Profile
	detectors []profile.Detector
}

func (p detectorsProfile) Detectors() []profile.Detector { return p.detectors }

func TestRunRestartsFailedDetectorsAndSkipsStubs(t *testing.T) {
	mem := memstore.New()
	kube := NewFakeKube()
	kube.SetNode(testNodeName, "node-uid-1", nil)
	flap := &flappingDetector{fails: 2}
	eng, err := New(Options{
		Profile: detectorsProfile{
			Profile:   fake.Profile{Node: fake.Open(filepath.Join(t.TempDir(), "fake"))},
			detectors: []profile.Detector{flap, profile.StubDetector("dcgm")},
		},
		NodeName:        testNodeName,
		Store:           mem,
		Kube:            kube,
		TickInterval:    2 * time.Millisecond,
		DetectorRestart: time.Millisecond,
		RetryMin:        time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for eng.Metrics.Signals.Load() == 0 {
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("the detector was not restarted after failing")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := eng.Metrics.DetectorErrors.Load(); n != 2 {
		t.Errorf("detector errors = %d, want 2 (the stub is skipped, not an error)", n)
	}
	evs, _ := mem.ListEvents(context.Background(), store.EventFilter{MachineID: eng.MachineID()})
	if len(evs) != 1 || evs[0].Time.IsZero() {
		t.Errorf("events = %+v, want the one signal, given a time by the engine", evs)
	}
}

// The Node object is deleted and registered again while node-monitor keeps
// running on the same hardware: the attachment must follow the new Node.
func TestNodeReplacedRegistersAgain(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	id := h.register()

	h.kube.SetNode(testNodeName, "node-uid-2", map[string]string{ZoneLabel: "k3d-zone-a"})
	h.step(DefaultIdentityInterval)
	if got := h.eng.MachineID(); got != id {
		t.Fatalf("machine = %s, want the same machine %s: the hardware did not change", got, id)
	}
	if n := h.eng.Metrics.Registrations.Load(); n != 2 {
		t.Fatalf("registrations = %d, want 2", n)
	}
	att, err := h.mem.GetAttachment(ctx, testNodeName)
	if err != nil {
		t.Fatal(err)
	}
	if att.MachineID != id || att.NodeUID != "node-uid-2" {
		t.Errorf("attachment = %+v, want machine %s under node-uid-2", att, id)
	}

	// Nothing changed since: no further registration.
	h.step(DefaultIdentityInterval)
	if n := h.eng.Metrics.Registrations.Load(); n != 2 {
		t.Errorf("registrations = %d after a quiet interval, want 2", n)
	}
}
