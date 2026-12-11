package monitor

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/store"
)

// InventorySource is how a profile tells node-monitor what hardware it is
// running on. It is separate from profile.Profile, which the controller and
// dashboard also use and which says nothing about a particular node.
//
// Inventory returns a Registration with the identity filled in: host serial,
// CSP fields and devices. node-monitor sets the profile name, node name,
// node UID and time, and the zone from the node's labels if it is empty.
// It is called again on a timer; a result with a different
// store.IdentityKey means the hardware under the node has changed.
type InventorySource interface {
	Inventory(ctx context.Context, nodeName string) (store.Registration, error)
}

// FollowOnClassifier is an optional profile interface. FollowOn reports
// whether an event only ever trails another error on the same device (Xid
// 45); such an event is folded into the one before it.
type FollowOnClassifier interface {
	FollowOn(events.Event) bool
}

// Defaults for Options.
const (
	DefaultDedupeWindow      = 30 * time.Second
	DefaultWriteInterval     = 3 * time.Second
	DefaultHeartbeatInterval = 30 * time.Second
	DefaultIdentityInterval  = 5 * time.Second
	DefaultWorkloadTTL       = 10 * time.Second
	DefaultRetryMin          = time.Second
	DefaultRetryMax          = 30 * time.Second
	DefaultTickInterval      = 500 * time.Millisecond
	DefaultMaxBatch          = 500
	DefaultMaxQueue          = 50000
	DefaultDetectorRestart   = 5 * time.Second
	DefaultOpTimeout         = 15 * time.Second
)

// Options configures an Engine. Profile, NodeName, Store and Kube are
// required.
type Options struct {
	Profile  profile.Profile
	NodeName string
	// Store is the node-side write interface: it has no way to change a
	// machine's state.
	Store store.NodeWriter
	Kube  Kube
	// Inventory defaults to Profile, which must then implement
	// InventorySource.
	Inventory InventorySource

	// Now is the clock. Every deadline in the engine is measured with it.
	Now func() time.Time
	// NewID makes event IDs. The default is a random UUID.
	NewID func() string
	Log   *slog.Logger

	// DedupeWindow is how long an event stays open for merging.
	DedupeWindow time.Duration
	// WriteInterval is the time between batched writes.
	WriteInterval time.Duration
	// HeartbeatInterval is the time between heartbeats.
	HeartbeatInterval time.Duration
	// IdentityInterval is how often the inventory is read again to notice
	// a change of hardware.
	IdentityInterval time.Duration
	// WorkloadTTL is how long the list of pods on the node is reused.
	WorkloadTTL time.Duration
	// RetryMin and RetryMax bound the backoff after a failed write or
	// registration.
	RetryMin, RetryMax time.Duration
	// TickInterval is how often Run calls Tick.
	TickInterval time.Duration
	// MaxBatch is the most events in one AppendEvents call.
	MaxBatch int
	// MaxQueue bounds the events held while the store is down. Past it the
	// oldest are dropped and counted.
	MaxQueue int
	// DetectorRestart is the pause before a failed detector is run again.
	DetectorRestart time.Duration
	// OpTimeout bounds the store and Kubernetes calls of one Register,
	// Observe or Tick, so a hung API cannot stall the loop for good.
	OpTimeout time.Duration
}

func (o *Options) setDefaults() error {
	switch {
	case o.Profile == nil:
		return errors.New("monitor: a profile is required")
	case o.NodeName == "":
		return errors.New("monitor: the node name is required")
	case o.Store == nil:
		return errors.New("monitor: a store is required")
	case o.Kube == nil:
		return errors.New("monitor: a Kubernetes client is required")
	}
	if o.Inventory == nil {
		inv, ok := o.Profile.(InventorySource)
		if !ok {
			return fmt.Errorf("monitor: profile %s cannot report its inventory yet", o.Profile.Name())
		}
		o.Inventory = inv
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.NewID == nil {
		o.NewID = newUUID
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.DedupeWindow, DefaultDedupeWindow)
	def(&o.WriteInterval, DefaultWriteInterval)
	def(&o.HeartbeatInterval, DefaultHeartbeatInterval)
	def(&o.IdentityInterval, DefaultIdentityInterval)
	def(&o.WorkloadTTL, DefaultWorkloadTTL)
	def(&o.RetryMin, DefaultRetryMin)
	def(&o.RetryMax, DefaultRetryMax)
	def(&o.TickInterval, DefaultTickInterval)
	def(&o.DetectorRestart, DefaultDetectorRestart)
	def(&o.OpTimeout, DefaultOpTimeout)
	if o.RetryMax < o.RetryMin {
		o.RetryMax = o.RetryMin
	}
	if o.MaxBatch <= 0 {
		o.MaxBatch = DefaultMaxBatch
	}
	if o.MaxQueue <= 0 {
		o.MaxQueue = DefaultMaxQueue
	}
	return nil
}

// Metrics are the engine's counters, served on /metrics.
type Metrics struct {
	// Signals is the number of raw signals detectors emitted.
	Signals atomic.Int64
	// EventsEmitted is the number of events after dedupe.
	EventsEmitted atomic.Int64
	// EventsWritten is the number of events the store accepted.
	EventsWritten atomic.Int64
	// EventsDropped counts events that could not be kept: invalid, raised
	// before registration, or pushed out of a full queue.
	EventsDropped atomic.Int64
	// WriteErrors is the number of failed AppendEvents calls.
	WriteErrors atomic.Int64
	// Registrations is the number of successful RegisterMachine calls.
	Registrations  atomic.Int64
	RegisterErrors atomic.Int64
	Heartbeats     atomic.Int64
	// HeartbeatErrors is the number of failed Heartbeat calls.
	HeartbeatErrors atomic.Int64
	// LastHeartbeat is the time of the last successful heartbeat, in Unix
	// nanoseconds, or 0.
	LastHeartbeat  atomic.Int64
	DetectorErrors atomic.Int64
	// Queued is the number of events waiting to be written.
	Queued atomic.Int64
}

// Engine is the node-monitor engine. Run drives it; tests call Register,
// Observe, Tick and Shutdown themselves with their own clock.
type Engine struct {
	o       Options
	Metrics Metrics

	mu     sync.Mutex
	dedupe *deduper
	// machineID and identityKey are those of the last registration.
	machineID   string
	identityKey string
	nodeUID     string
	ready       atomic.Bool

	queue        []events.Event
	nextWrite    time.Time
	writeBackoff time.Duration

	nextRegister    time.Time
	registerBackoff time.Duration
	nextHeartbeat   time.Time
	nextIdentity    time.Time

	workloads   []events.Workload
	workloadsAt time.Time
	workloadsOK bool
}

// New checks the options and returns an engine that has not registered yet.
func New(o Options) (*Engine, error) {
	if err := o.setDefaults(); err != nil {
		return nil, err
	}
	var followOn func(events.Event) bool
	if c, ok := o.Profile.(FollowOnClassifier); ok {
		followOn = c.FollowOn
	}
	return &Engine{o: o, dedupe: newDeduper(o.DedupeWindow, followOn)}, nil
}

// Ready reports whether the machine is registered.
func (e *Engine) Ready() bool { return e.ready.Load() }

// MachineID returns the machine this node is registered as, or "".
func (e *Engine) MachineID() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.machineID
}

// Register reads the node's UID and the hardware inventory and registers
// the machine. Registering is the one write node-monitor makes to Machines:
// the store inserts an unseen identity in UNTESTED and never changes the
// state of one it knows.
func (e *Engine) Register(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, e.o.OpTimeout)
	defer cancel()
	return e.registerLocked(ctx, nil)
}

// registerLocked registers with the given inventory, or reads it if nil.
func (e *Engine) registerLocked(ctx context.Context, inv *store.Registration) error {
	err := e.doRegister(ctx, inv)
	now := e.o.Now()
	if err != nil {
		e.Metrics.RegisterErrors.Add(1)
		e.registerBackoff = nextBackoff(e.registerBackoff, e.o.RetryMin, e.o.RetryMax)
		e.nextRegister = now.Add(e.registerBackoff)
		return err
	}
	e.registerBackoff = 0
	e.nextIdentity = now.Add(e.o.IdentityInterval)
	return nil
}

func (e *Engine) doRegister(ctx context.Context, inv *store.Registration) error {
	node, err := e.o.Kube.Node(ctx, e.o.NodeName)
	if err != nil {
		return fmt.Errorf("monitor: read node %s: %w", e.o.NodeName, err)
	}
	if node.UID == "" {
		return fmt.Errorf("monitor: node %s has no UID", e.o.NodeName)
	}
	var reg store.Registration
	if inv != nil {
		reg = *inv
	} else if reg, err = e.o.Inventory.Inventory(ctx, e.o.NodeName); err != nil {
		return fmt.Errorf("monitor: read inventory: %w", err)
	}
	reg.AcceleratorProfile = e.o.Profile.Name()
	reg.NodeName = e.o.NodeName
	reg.NodeUID = node.UID
	reg.SeenAt = e.o.Now()
	if reg.Zone == "" {
		reg.Zone = node.Labels[ZoneLabel]
	}
	key, err := store.IdentityKey(reg)
	if err != nil {
		return err
	}
	if want, ok := node.Labels[profile.NodeLabel]; ok && want != reg.AcceleratorProfile {
		e.o.Log.Warn("node is labelled for another profile", "label", want, "profile", reg.AcceleratorProfile)
	}
	if got, want := gpuCount(reg), e.o.Profile.Manifest().GPUCount; got != want {
		e.o.Log.Warn("inventory does not match the profile's manifest", "gpus", got, "want", want)
	}
	m, err := e.o.Store.RegisterMachine(ctx, reg)
	if err != nil {
		return fmt.Errorf("monitor: register machine: %w", err)
	}
	if e.machineID != "" && e.machineID != m.ID {
		e.o.Log.Warn("hardware identity changed; registered as a new machine",
			"old_machine", e.machineID, "machine", m.ID)
	}
	e.o.Log.Info("registered", "machine", m.ID, "state", m.State, "node", reg.NodeName,
		"node_uid", reg.NodeUID, "host_serial", reg.HostSerial, "devices", len(reg.Devices))
	e.machineID = m.ID
	e.identityKey = key
	e.nodeUID = reg.NodeUID
	e.ready.Store(true)
	e.Metrics.Registrations.Add(1)
	// Heartbeat straight away, so last_heartbeat is never older than the
	// registration.
	e.heartbeatLocked(ctx)
	return nil
}

func gpuCount(r store.Registration) int {
	n := 0
	for _, d := range r.Devices {
		if d.Kind == events.DeviceGPU {
			n++
		}
	}
	return n
}

// Observe takes one raw signal from a detector. It stamps it with the
// machine, the node and the pods on the node, and hands it to dedupe; the
// event is written after its window closes.
func (e *Engine) Observe(ctx context.Context, ev events.Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, e.o.OpTimeout)
	defer cancel()
	e.Metrics.Signals.Add(1)
	if e.machineID == "" {
		// Detectors start after registration, so this is a caller's bug.
		e.Metrics.EventsDropped.Add(1)
		e.o.Log.Error("signal before registration dropped", "signature", ev.Signature)
		return
	}
	now := e.o.Now()
	ev.MachineID = e.machineID
	ev.Source = events.SourceNodeMonitor
	ev.NodeName = e.o.NodeName
	if ev.Time.IsZero() {
		ev.Time = now
	}
	ev.Workloads = e.workloadsLocked(ctx, now)
	e.dedupe.add(ev, now)
}

// workloadsLocked returns the pods on the node, asking Kubernetes at most
// once per WorkloadTTL. If the API is down the event goes out without them:
// reporting the fault matters more.
func (e *Engine) workloadsLocked(ctx context.Context, now time.Time) []events.Workload {
	if e.workloadsOK && now.Sub(e.workloadsAt) < e.o.WorkloadTTL {
		return e.workloads
	}
	w, err := e.o.Kube.Workloads(ctx, e.o.NodeName)
	if err != nil {
		e.o.Log.Warn("could not list pods on the node", "err", err)
		return nil
	}
	e.workloads, e.workloadsAt, e.workloadsOK = w, now, true
	return w
}

// Tick does whatever is due at the current time: register if that has not
// succeeded yet, notice a change of hardware, release events whose dedupe
// window has closed, write the queue, and heartbeat.
func (e *Engine) Tick(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, e.o.OpTimeout)
	defer cancel()
	now := e.o.Now()

	if e.machineID == "" {
		if !now.Before(e.nextRegister) {
			if err := e.registerLocked(ctx, nil); err != nil {
				e.o.Log.Error("registration failed; will retry", "err", err, "in", e.registerBackoff)
			}
		}
		if e.machineID == "" {
			return
		}
	}

	if !now.Before(e.nextIdentity) && !now.Before(e.nextRegister) {
		e.checkIdentityLocked(ctx, now)
	}

	e.enqueueLocked(e.dedupe.flush(now))
	if !now.Before(e.nextWrite) {
		e.writeLocked(ctx, now)
	}
	if !now.Before(e.nextHeartbeat) {
		e.heartbeatLocked(ctx)
	}
}

// checkIdentityLocked reads the inventory again. If it now names different
// hardware (in the test bed: the identity file was replaced, simulating a
// host replacement), the machine is registered again. Events still open
// were stamped with the old machine when they arrived and stay with it.
func (e *Engine) checkIdentityLocked(ctx context.Context, now time.Time) {
	e.nextIdentity = now.Add(e.o.IdentityInterval)
	inv, err := e.o.Inventory.Inventory(ctx, e.o.NodeName)
	if err != nil {
		e.o.Log.Warn("could not read inventory", "err", err)
		return
	}
	key, err := store.IdentityKey(inv)
	if err != nil {
		e.o.Log.Warn("inventory has no usable identity", "err", err)
		return
	}
	// The Node object can be replaced under a running node-monitor (deleted
	// and registered again by the kubelet) with the hardware unchanged. The
	// attachment carries the old Node's UID, so the controller would detach
	// the machine and never see it come back. A read error here is not a
	// change: the hardware check below still stands.
	nodeChanged := false
	if node, err := e.o.Kube.Node(ctx, e.o.NodeName); err != nil {
		e.o.Log.Warn("could not read the node", "err", err)
	} else if node.UID != "" && node.UID != e.nodeUID {
		e.o.Log.Warn("the Node object was replaced; registering again", "old_uid", e.nodeUID, "uid", node.UID)
		nodeChanged = true
	}
	if key == e.identityKey && !nodeChanged {
		return
	}
	if err := e.registerLocked(ctx, &inv); err != nil {
		e.o.Log.Error("registration after an identity change failed; will retry", "err", err, "in", e.registerBackoff)
	}
}

// enqueueLocked gives released events an ID and puts them on the write
// queue. The ID is fixed here, so a retried batch is the same rows.
func (e *Engine) enqueueLocked(evs []events.Event) {
	for _, ev := range evs {
		ev.ID = e.o.NewID()
		if err := ev.Validate(); err != nil {
			// One bad event must not block the batch behind it forever.
			e.Metrics.EventsDropped.Add(1)
			e.o.Log.Error("invalid event dropped", "err", err, "signature", ev.Signature)
			continue
		}
		e.Metrics.EventsEmitted.Add(1)
		e.queue = append(e.queue, ev)
	}
	if over := len(e.queue) - e.o.MaxQueue; over > 0 {
		e.Metrics.EventsDropped.Add(int64(over))
		e.o.Log.Error("write queue full; oldest events dropped", "dropped", over)
		e.queue = append(e.queue[:0], e.queue[over:]...)
	}
	e.Metrics.Queued.Store(int64(len(e.queue)))
}

// writeLocked writes the queue in batches. On an error the events stay
// queued and the next attempt is put off with exponential backoff.
// AppendEvents is idempotent on (machine, time, id), so a batch that failed
// after it was committed is safe to send again.
func (e *Engine) writeLocked(ctx context.Context, now time.Time) bool {
	for len(e.queue) > 0 {
		n := min(len(e.queue), e.o.MaxBatch)
		if err := e.o.Store.AppendEvents(ctx, e.queue[:n]); err != nil {
			e.Metrics.WriteErrors.Add(1)
			e.writeBackoff = nextBackoff(e.writeBackoff, e.o.RetryMin, e.o.RetryMax)
			e.nextWrite = now.Add(e.writeBackoff)
			e.o.Log.Error("event write failed; will retry", "err", err, "queued", len(e.queue), "in", e.writeBackoff)
			return false
		}
		e.Metrics.EventsWritten.Add(int64(n))
		e.queue = append(e.queue[:0], e.queue[n:]...)
		e.Metrics.Queued.Store(int64(len(e.queue)))
	}
	e.writeBackoff = 0
	e.nextWrite = now.Add(e.o.WriteInterval)
	return true
}

func (e *Engine) heartbeatLocked(ctx context.Context) {
	now := e.o.Now()
	e.nextHeartbeat = now.Add(e.o.HeartbeatInterval)
	if err := e.o.Store.Heartbeat(ctx, e.machineID, now); err != nil {
		e.Metrics.HeartbeatErrors.Add(1)
		e.o.Log.Warn("heartbeat failed", "err", err)
		return
	}
	e.Metrics.Heartbeats.Add(1)
	e.Metrics.LastHeartbeat.Store(now.UnixNano())
}

// Shutdown releases every open event without waiting for its window and
// writes the queue, retrying until ctx is done. It returns an error if
// events were left unwritten.
func (e *Engine) Shutdown(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.enqueueLocked(e.dedupe.flushAll())
	wait := e.o.RetryMin
	for {
		if e.writeLocked(ctx, e.o.Now()) {
			return nil
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("monitor: %d events were not written before shutdown", len(e.queue))
		case <-t.C:
		}
		wait = nextBackoff(wait, e.o.RetryMin, e.o.RetryMax)
	}
}

// Run registers the machine, retrying until it succeeds, then runs the
// profile's detectors and the tick loop until ctx is cancelled, and finally
// flushes what is left. It returns nil on a clean stop.
func (e *Engine) Run(ctx context.Context) error {
	tick := time.NewTicker(e.o.TickInterval)
	defer tick.Stop()
	for !e.Ready() {
		e.Tick(ctx)
		if e.Ready() {
			break
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}

	signals := make(chan events.Event, 256)
	var wg sync.WaitGroup
	for _, d := range e.o.Profile.Detectors() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.runDetector(ctx, d, signals)
		}()
	}
	stopped := make(chan struct{})
	go func() { wg.Wait(); close(stopped) }()

loop:
	for {
		select {
		case ev := <-signals:
			e.Observe(ctx, ev)
		case <-tick.C:
			e.Tick(ctx)
		case <-ctx.Done():
			break loop
		}
	}

	// Take what the detectors had already read, then flush.
	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
drain:
	for {
		select {
		case ev := <-signals:
			e.Observe(final, ev)
		case <-stopped:
			for {
				select {
				case ev := <-signals:
					e.Observe(final, ev)
					continue
				default:
				}
				break drain
			}
		case <-final.Done():
			break drain
		}
	}
	return e.Shutdown(final)
}

// runDetector runs one detector until ctx is cancelled, starting it again
// after a pause if it fails. A detector that is still a stub is left alone.
func (e *Engine) runDetector(ctx context.Context, d profile.Detector, out chan<- events.Event) {
	emit := func(ev events.Event) {
		// Deliver even while stopping: Run drains the channel until every
		// detector has returned.
		out <- ev
	}
	for {
		err := d.Run(ctx, emit)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, profile.ErrNotImplemented) {
			e.o.Log.Warn("detector is not implemented; skipped", "detector", d.Name())
			return
		}
		e.Metrics.DetectorErrors.Add(1)
		e.o.Log.Error("detector stopped; restarting", "detector", d.Name(), "err", err, "in", e.o.DetectorRestart)
		t := time.NewTimer(e.o.DetectorRestart)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func nextBackoff(cur, lo, hi time.Duration) time.Duration {
	if cur <= 0 {
		return lo
	}
	return min(cur*2, hi)
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
