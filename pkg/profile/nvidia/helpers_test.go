package nvidia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
)

func fixture(t testing.TB, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fakeSMI is the command runner of the tests. It answers each nvidia-smi
// query from a canned output in the query's full column layout, cut down to
// the fields asked for, and records every argv it is given.
type fakeSMI struct {
	mu sync.Mutex
	// out and err are keyed by query: inventory, health, driver, remap,
	// apps, version, table, reset.
	out map[string]string
	err map[string]error
	// invalid are --query-gpu fields this "driver" rejects.
	invalid map[string]bool
	calls   [][]string
}

func newFakeSMI(t testing.TB) *fakeSMI {
	return &fakeSMI{
		out: map[string]string{
			"inventory": fixture(t, "inventory_8.csv"),
			"health":    fixture(t, "health_8.csv"),
			"driver":    fixture(t, "driver_8.csv"),
			"remap":     fixture(t, "remapped_rows_8.csv"),
			"apps":      "",
			"version":   fixture(t, "version.txt"),
			"table":     fixture(t, "table_header.txt"),
			"reset":     "All done.\n",
		},
		err:     map[string]error{},
		invalid: map[string]bool{},
	}
}

func (f *fakeSMI) set(kind, out string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.out[kind] = out
}

func (f *fakeSMI) fail(kind string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.err, kind)
	} else {
		f.err[kind] = err
	}
}

// edit replaces text in a canned output, failing the test if it is not there.
func (f *fakeSMI) edit(t testing.TB, kind, old, new string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.Contains(f.out[kind], old) {
		t.Fatalf("%s output has no %q", kind, old)
	}
	f.out[kind] = strings.Replace(f.out[kind], old, new, 1)
}

func (f *fakeSMI) argvs() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.calls...)
}

// ran returns the calls whose arguments include arg.
func (f *fakeSMI) ran(arg string) int {
	n := 0
	for _, c := range f.argvs() {
		for _, a := range c[1:] {
			if a == arg {
				n++
			}
		}
	}
	return n
}

func (f *fakeSMI) Run(_ context.Context, argv []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string(nil), argv...))
	kind, full, asked := "table", []string(nil), []string(nil)
	if len(argv) > 1 {
		arg := argv[1]
		_, list, _ := strings.Cut(arg, "=")
		asked = strings.Split(list, ",")
		switch {
		case arg == "--gpu-reset":
			kind = "reset"
		case arg == "--version":
			kind = "version"
		case strings.HasPrefix(arg, "--query-remapped-rows="):
			kind, full = "remap", remapFields
		case strings.HasPrefix(arg, "--query-compute-apps="):
			kind, full = "apps", appFields
		case strings.HasPrefix(arg, "--query-gpu=index,uuid,serial"):
			kind, full = "inventory", inventoryFields
		case strings.HasPrefix(arg, "--query-gpu=index,uuid,pci.bus_id"):
			kind, full = "health", healthFields
		case strings.HasPrefix(arg, "--query-gpu=index,uuid,driver_version"):
			kind, full = "driver", driverFields
		default:
			return nil, fmt.Errorf("fakeSMI: unexpected command %v", argv)
		}
	}
	for _, a := range asked {
		if f.invalid[a] {
			msg := fmt.Sprintf("Field %q is not a valid field to query.\n\n", a)
			return []byte(msg), &CmdError{Argv: argv, ExitCode: 2, Err: errors.New("exit status 2")}
		}
	}
	out := f.out[kind]
	if full != nil && len(asked) != len(full) {
		out = project(out, full, asked)
	}
	return []byte(out), f.err[kind]
}

// project keeps the asked columns of rows laid out as full.
func project(out string, full, asked []string) string {
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		cells := strings.Split(line, ", ")
		if len(cells) != len(full) {
			lines = append(lines, line)
			continue
		}
		var keep []string
		for _, a := range asked {
			for i, f := range full {
				if f == a {
					keep = append(keep, cells[i])
				}
			}
		}
		lines = append(lines, strings.Join(keep, ", "))
	}
	return strings.Join(lines, "\n") + "\n"
}

// fakeKmsg is a kernel log: old holds what is in the ring buffer for a
// reader from the start, and feed adds records (or errors) for followers.
type fakeKmsg struct {
	mu      sync.Mutex
	old     []string
	live    []any // string or error
	openErr error
	opens   int
}

func (k *fakeKmsg) feed(items ...any) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.live = append(k.live, items...)
}

func (k *fakeKmsg) pending() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.live)
}

func (k *fakeKmsg) Open(fromStart bool) (KmsgReader, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.opens++
	if k.openErr != nil {
		return nil, k.openErr
	}
	if fromStart {
		r := &fakeKmsgReader{}
		for _, rec := range k.old {
			r.items = append(r.items, rec)
		}
		return r, nil
	}
	return &fakeKmsgReader{src: k}, nil
}

type fakeKmsgReader struct {
	src   *fakeKmsg
	items []any
}

func (r *fakeKmsgReader) ReadRecord() (string, error) {
	q := &r.items
	if r.src != nil {
		r.src.mu.Lock()
		defer r.src.mu.Unlock()
		q = &r.src.live
	}
	if len(*q) == 0 {
		return "", ErrKmsgEmpty
	}
	item := (*q)[0]
	*q = (*q)[1:]
	if err, ok := item.(error); ok {
		return "", err
	}
	return item.(string), nil
}

func (r *fakeKmsgReader) Close() error { return nil }

// kmsgFixture loads testdata/kmsg_records.txt as records.
func kmsgFixture(t testing.TB) []string {
	t.Helper()
	var recs []string
	for _, line := range strings.Split(strings.TrimRight(fixture(t, "kmsg_records.txt"), "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, " ") && len(recs) > 0:
			recs[len(recs)-1] += line + "\n"
		default:
			recs = append(recs, line+"\n")
		}
	}
	return recs
}

// fakeMetadata is a canned metadata server.
type fakeMetadata struct {
	inst  CloudInstance
	ok    bool
	err   error
	calls int
}

func (m *fakeMetadata) Instance(context.Context) (CloudInstance, bool, error) {
	m.calls++
	return m.inst, m.ok, m.err
}

const testNode = "gke-a3-pool-x7k2"

var testNow = time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)

type testEnv struct {
	sys  *System
	smi  *fakeSMI
	kmsg *fakeKmsg
	meta *fakeMetadata
	now  *time.Time
}

// newTestEnv is a healthy 8-GPU GCE node.
func newTestEnv(t testing.TB) *testEnv {
	t.Helper()
	dmi := t.TempDir()
	for name, v := range map[string]string{
		"product_serial": "GoogleCloud-0123456789ABCDEF\n",
		"product_name":   "Google Compute Engine\n",
		"sys_vendor":     "Google\n",
	} {
		if err := os.WriteFile(filepath.Join(dmi, name), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	now := testNow
	e := &testEnv{
		smi:  newFakeSMI(t),
		kmsg: &fakeKmsg{},
		meta: &fakeMetadata{ok: true, inst: CloudInstance{CSP: CSPGCE, InstanceID: "4242424242424242", Zone: "us-central1-a", PhysicalHost: "/c1/r7/h42"}},
		now:  &now,
	}
	e.sys = &System{
		Runner:       e.smi,
		SMI:          "/usr/local/nvidia/bin/nvidia-smi",
		Kmsg:         e.kmsg,
		Metadata:     e.meta,
		Now:          func() time.Time { return *e.now },
		Uptime:       func() (time.Duration, error) { return 336 * time.Hour, nil },
		DMIDir:       dmi,
		StateDir:     filepath.Join(t.TempDir(), "state"),
		NodeName:     testNode,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		InventoryTTL: -1,
		KmsgPoll:     time.Millisecond,
		PollInterval: time.Millisecond,
	}
	return e
}

// restarted is another process on the same node: the same hardware and
// state directory, nothing in memory.
func (e *testEnv) restarted() *System {
	s := e.sys
	return &System{
		Runner: s.Runner, SMI: s.SMI, Kmsg: s.Kmsg, Metadata: s.Metadata, Now: s.Now, Uptime: s.Uptime,
		DMIDir: s.DMIDir, StateDir: s.StateDir, NodeName: s.NodeName, Log: s.Log,
		InventoryTTL: s.InventoryTTL, KmsgPoll: s.KmsgPoll, PollInterval: s.PollInterval,
		ExpectedGPUs: s.ExpectedGPUs, Checks: s.Checks, AllowRepair: s.AllowRepair,
	}
}

// register makes node-monitor's first Inventory call.
func (e *testEnv) register(t testing.TB) {
	t.Helper()
	if _, err := e.sys.Inventory(context.Background(), testNode); err != nil {
		t.Fatal(err)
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

// take returns the events since the last take as "device signature" strings.
func (c *collector) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, e := range c.evs {
		dev := e.DeviceID
		if dev == "" {
			dev = "-"
		}
		out = append(out, dev+" "+string(e.Signature))
	}
	c.evs = nil
	return out
}

func (c *collector) all() []events.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]events.Event(nil), c.evs...)
}

func uuidOf(i int) string {
	return fmt.Sprintf("GPU-%08x-0c2f-4d8e-9a71-3f6b2c8d9e%02x", 0x5d1e4a30+i, 0x10+i)
}

func exit(code int) error {
	return &CmdError{Argv: []string{"nvidia-smi"}, ExitCode: code, Err: fmt.Errorf("exit status %d", code)}
}
