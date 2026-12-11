package dash

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func newHandler(t *testing.T, r store.Reader) http.Handler {
	t.Helper()
	h, err := New(r, Options{Now: func() time.Time { return t0 }, Version: "test", Logger: quiet})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h
}

func seeded(t *testing.T, o SeedOptions) (http.Handler, SeededFleet) {
	t.Helper()
	st, fleet, err := NewSeededStore(context.Background(), t0, o)
	if err != nil {
		t.Fatalf("NewSeededStore: %v", err)
	}
	return newHandler(t, st), fleet
}

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

// expect fetches path and checks the status and that the body has every
// want and none of the wantNot strings.
func expect(t *testing.T, h http.Handler, path string, status int, want []string, wantNot ...string) string {
	t.Helper()
	code, body := get(t, h, path)
	if code != status {
		t.Errorf("GET %s = %d, want %d\n%s", path, code, status, body)
	}
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("GET %s: body lacks %q", path, w)
		}
	}
	for _, w := range wantNot {
		if strings.Contains(body, w) {
			t.Errorf("GET %s: body should not contain %q", path, w)
		}
	}
	return body
}

const (
	shell      = "<!DOCTYPE html>"
	okBanner   = "heartbeat 2s ago"
	errorAlert = "Cannot read the store."
)

func TestSeededFleet(t *testing.T) {
	_, f := seeded(t, SeedOptions{})
	for name, c := range map[string]struct {
		m     store.Machine
		state fsm.State
		node  string
	}{
		"degraded":    {f.Degraded, fsm.Degraded, "gpu-node-0"},
		"quarantined": {f.Quarantined, fsm.Quarantined, "gpu-node-1"},
		"csp repair":  {f.CSPRepair, fsm.CSPRepair, "gpu-node-2"},
		"healthy":     {f.Healthy, fsm.Healthy, "gpu-node-3"},
		"retired":     {f.Retired, fsm.Retired, "gpu-node-3"},
	} {
		if c.m.State != c.state || c.m.NodeName != c.node || c.m.ID == "" {
			t.Errorf("%s machine = %s on %q", name, c.m.State, c.m.NodeName)
		}
	}
	// Commit timestamps were written in the past, not at seeding time.
	if got := t0.Sub(f.Quarantined.StateSince); got < 3*time.Hour || got > 4*time.Hour {
		t.Errorf("quarantined machine has been in state for %v, want between 3h and 4h", got)
	}
}

func TestFleetPage(t *testing.T) {
	h, f := seeded(t, SeedOptions{})
	want := []string{
		"gpu-node-0", "gpu-node-1", "gpu-node-2", "gpu-node-3",
		"/machines/" + f.Degraded.ID, ShortID(f.Quarantined.ID),
		"4 live machines",
		"UNTESTED", "HEALTHY", "DEGRADED", "QUARANTINED", "REPAIRING", "CSP_REPAIR", "RETIRED",
		SeedProfile, "us-central1-a", "us-central1-b",
		"needs human", "over SLO (1h)", "1 need a human", "1 over SLO",
		"Retired machines (1)", "/machines/" + f.Retired.ID,
		"24m", // the degraded machine's time in state
	}
	body := expect(t, h, "/", 200, append(want, shell, okBanner, "fleet brake off",
		`hx-get="/fragments/fleet?sort=state"`, `hx-get="/fragments/banner"`, "/static/htmx.min.js"), "displaced")
	// All seven state tiles, in fsm order.
	last := -1
	for _, s := range fsm.States() {
		i := strings.Index(body, `<div class="tile-label">`+string(s)+`</div>`)
		if i < 0 || i < last {
			t.Errorf("state tile %s missing or out of order", s)
		}
		last = i
	}
	// Only the QUARANTINED machine's row is flagged.
	if n := strings.Count(body, `class="flagged"`); n != 1 {
		t.Errorf("%d flagged rows, want 1", n)
	}

	expect(t, h, "/fragments/fleet", 200, want, shell, "Controller")
	expect(t, h, "/?sort=node", 200, []string{`hx-get="/fragments/fleet?sort=node"`, `href="/?sort=node" class="sorted"`})
	expect(t, h, "/?sort=%22%3E%3Cscript%3E", 200, []string{`hx-get="/fragments/fleet?sort=state"`}, "<script>alert")
}

func TestMachinePage(t *testing.T) {
	h, f := seeded(t, SeedOptions{})

	// The quarantined machine: config drift, recreate timed out, notify.
	want := []string{
		"gpu-node-1", f.Quarantined.ID, SeedProfile, "VMware-b", "inst-gpu-node-1", "ph-b",
		"QUARANTINED", "Needs a human.", "over SLO (1h)",
		"host:config_drift", "HARD", "driver version 550.90.07 differs from golden 550.127.05",
		"node-config-drift", "controller", "recreate timed out; ladder exhausted",
		"recreate", "TIMED_OUT", "replacement node did not register within 1h", "gs://node-health-evidence/",
		"notify", "SUCCEEDED",
		"preflight", "PASS", "NEW",
		"gpu0", "gpu7", "nic1", "Fake H100", "165b2103",
	}
	path := "/machines/" + f.Quarantined.ID
	expect(t, h, path, 200, append(want, shell, okBanner, `hx-get="/fragments/machines/`+f.Quarantined.ID+`"`), "no node attached", "<h2>CSP cases</h2>")
	expect(t, h, "/fragments/machines/"+f.Quarantined.ID, 200, want, shell)

	// The machine at the CSP: both Xid 79 events, the reboot, the report and
	// its case.
	expect(t, h, "/machines/"+f.CSPRepair.ID, 200, []string{
		"CSP_REPAIR", "xid:79", "burst <b>14</b>", "burst <b>9</b>", "device <b>gpu3</b>",
		"reboot", "csp_report", "RUNNING", "rung <b>1</b>", "xid-79-fallen-off-bus", "POST_REPAIR",
		"<h2>CSP cases</h2>", "operation-1765300000-79c2", "UNRECOVERABLE_GPU_ERROR", "IN_REPAIR",
	}, "Needs a human.", "over SLO")

	// The replacement hardware: its failed first preflight lists the check.
	expect(t, h, "/machines/"+f.Healthy.ID, 200, []string{
		"HEALTHY", "FAIL", "matmul_checksum", "on <b>gpu5</b> failed", "expected=9f2c41d0, got=9f2c41d4",
		"preflight:matmul_checksum_mismatch", "preflight-sdc",
	}, "inventory</span>")

	// The retired hardware: no node maps to it any more.
	expect(t, h, "/machines/"+f.Retired.ID, 200, []string{
		"RETIRED", "no node attached", "last ran as gpu-node-3", "Machine " + ShortID(f.Retired.ID),
		"identity_changed", "xid:64", "CHIP_ERROR", "RESOLVED", "host replaced",
	}, "Needs a human.", "Displaced.")
}

func TestTimelineIsNewestFirst(t *testing.T) {
	h, f := seeded(t, SeedOptions{})
	_, body := get(t, h, "/fragments/machines/"+f.Quarantined.ID)
	order := []string{
		"recreate timed out; ladder exhausted", // transition back to QUARANTINED, with the notify
		"rung 0: recreate",                     // transition to REPAIRING
		"host:config_drift is a hard fault",    // transition to QUARANTINED
		"driver version 550.90.07",             // the event
		"preflight passed",                     // first transition to HEALTHY, 6 days ago
	}
	last := -1
	for _, s := range order {
		i := strings.Index(body, s)
		if i < 0 || i < last {
			t.Errorf("%q missing or out of order (at %d, previous at %d)", s, i, last)
		}
		last = i
	}
}

func TestSignalsPage(t *testing.T) {
	h, _ := seeded(t, SeedOptions{})
	want := []string{
		"5 events in the last 24h", "xid:79", "xid:63", "xid:94", "xid:31", "host:config_drift",
		"gpu0", "gpu3", "gpu7", "GPUs by host", `class="gpu heat-`, "has events on 2 hosts",
		`href="/signals?window=1h"`, `href="/signals?window=24h" class="active"`, `href="/signals?window=7d"`,
		`class="heat-4"`, "between 4h and 3h ago",
	}
	expect(t, h, "/signals", 200, append(want, shell, okBanner, `hx-get="/fragments/signals?window=24h"`, `every 15s`))
	expect(t, h, "/fragments/signals", 200, want, shell)
	expect(t, h, "/signals?window=7d", 200, []string{
		"8 events in the last 7d", "xid:64", "preflight:matmul_checksum_mismatch", "has events on 3 hosts",
		`hx-get="/fragments/signals?window=7d"`,
	})
	expect(t, h, "/fragments/signals?window=1h", 200, []string{"2 events in the last 1h", "xid:63", "xid:31"}, "xid:79", "hot spot:")
	expect(t, h, "/signals?window=bogus", 200, []string{"in the last 24h"})
}

func TestCasesPage(t *testing.T) {
	h, f := seeded(t, SeedOptions{})
	want := []string{
		"1 open",
		"operation-1765300000-79c2", "UNRECOVERABLE_GPU_ERROR", "IN_REPAIR", "/machines/" + f.CSPRepair.ID, "gpu-node-2", "3h 29m",
		"operation-1764950000-64e1", "CHIP_ERROR", "RESOLVED", "/machines/" + f.Retired.ID, "host replaced", "1d 17h",
	}
	expect(t, h, "/cases", 200, append(want, shell, okBanner, `hx-get="/fragments/cases"`))
	expect(t, h, "/fragments/cases", 200, want, shell)
}

func TestBannerFragment(t *testing.T) {
	h, _ := seeded(t, SeedOptions{})
	expect(t, h, "/fragments/banner", 200, []string{okBanner, "leader node-health-controller-7c9d8b6f5-x2kqp", "fleet brake off"},
		shell, "Fleet brake is ON", "stale", "never run")

	h, _ = seeded(t, SeedOptions{Brake: true})
	brake := []string{"Fleet brake is ON", "3 of 4 machines in fake-h100-8", "Tripped 12m ago", "2026-12-10 11:48:00Z", okBanner}
	expect(t, h, "/fragments/banner", 200, brake, "fleet brake off")
	for _, path := range []string{"/", "/signals", "/cases"} {
		expect(t, h, path, 200, brake)
	}

	// A controller that stopped: the seeded heartbeat is 2s before t0, so
	// look again 10 minutes later.
	st, _, err := NewSeededStore(context.Background(), t0, SeedOptions{ControllerID: "k3d"})
	if err != nil {
		t.Fatal(err)
	}
	later, err := New(st, Options{ControllerID: "k3d", Now: func() time.Time { return t0.Add(10 * time.Minute) }, Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	expect(t, later, "/fragments/banner", 200, []string{"Controller heartbeat is stale.", "Last heartbeat 10m ago"}, "never run")
	// The same store read under the default controller ID has no row.
	expect(t, newHandler(t, st), "/fragments/banner", 200, []string{"Controller has never run.", "default"}, "stale")
}

func TestEmptyStore(t *testing.T) {
	h := newHandler(t, memstore.New())
	never := "Controller has never run."
	expect(t, h, "/", 200, []string{shell, never, "0 live machines", "No machines have registered yet.", "HEALTHY", "RETIRED", "No pools yet."},
		"Retired machines", errorAlert)
	expect(t, h, "/fragments/fleet", 200, []string{"No machines have registered yet."}, shell)
	expect(t, h, "/signals", 200, []string{shell, never, "0 events in the last 24h", "No health events in the last 24h.", "Nothing to plot.", "No machines are registered."}, "has events on")
	expect(t, h, "/cases", 200, []string{shell, never, "0 open", "No open cases", "No closed cases yet."})
	expect(t, h, "/fragments/banner", 200, []string{never})
}

func TestBareMachine(t *testing.T) {
	// A machine that has only just registered: no events, no heartbeat.
	st := memstore.New()
	m, err := st.RegisterMachine(context.Background(), store.Registration{
		AcceleratorProfile: "fake-h100-8", HostSerial: "H1", NodeName: "n1", NodeUID: "u1", SeenAt: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	h := newHandler(t, st)
	expect(t, h, "/machines/"+m.ID, 200, []string{"n1", "UNTESTED", "Nothing has happened to this machine yet", "No device inventory recorded.", "never"},
		"<h2>CSP cases</h2>", "no node attached")
	expect(t, h, "/", 200, []string{"1 live machine<", "n1"})
}

func TestDisplacedMachine(t *testing.T) {
	// Two pieces of hardware register in turn under one node name; until the
	// controller retires the first, it is shown as displaced.
	ctx := context.Background()
	st := memstore.New()
	old, err := st.RegisterMachine(ctx, store.Registration{AcceleratorProfile: "p", HostSerial: "H1", NodeName: "n1", NodeUID: "u1", SeenAt: t0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RegisterMachine(ctx, store.Registration{AcceleratorProfile: "p", HostSerial: "H2", NodeName: "n1", NodeUID: "u2", SeenAt: t0}); err != nil {
		t.Fatal(err)
	}
	h := newHandler(t, st)
	expect(t, h, "/", 200, []string{"displaced", "2 live machines"})
	expect(t, h, "/machines/"+old.ID, 200, []string{"Displaced.", "no node attached", "last ran as n1"})
}

func TestNotFound(t *testing.T) {
	h, _ := seeded(t, SeedOptions{})
	expect(t, h, "/machines/nope", 404, []string{shell, "Not found", `There is no machine with ID &#34;nope&#34;`, okBanner}, errorAlert)
	expect(t, h, "/fragments/machines/nope", 404, []string{"There is no machine with ID"}, shell)
	expect(t, h, "/nope", 404, []string{shell, "There is no page at /nope."})
	expect(t, h, "/machines/", 404, []string{shell})
	expect(t, h, "/machines/%3Cscript%3Ealert(1)%3C%2Fscript%3E", 404, []string{"Not found"}, "<script>alert")
}

func TestOtherEndpoints(t *testing.T) {
	h, f := seeded(t, SeedOptions{})
	for _, path := range []string{"/healthz", "/readyz"} {
		if code, body := get(t, h, path); code != 200 || body != "ok\n" {
			t.Errorf("GET %s = %d %q", path, code, body)
		}
	}
	for path, want := range map[string]string{
		"/static/htmx.min.js": "htmx",
		"/static/app.js":      "responseHandling",
		"/static/style.css":   ".state-HEALTHY",
	} {
		expect(t, h, path, 200, []string{want})
	}
	if code, _ := get(t, h, "/static/README.md"); code != 404 {
		t.Errorf("GET /static/README.md = %d, want 404", code)
	}
	// Read-only: nothing accepts a write.
	for _, path := range []string{"/", "/machines/" + f.Healthy.ID, "/cases", "/fragments/fleet"} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405", method, path, rec.Code)
			}
		}
	}
}

func TestNewRequiresReader(t *testing.T) {
	if _, err := New(nil, Options{}); err == nil {
		t.Error("New(nil) should fail")
	}
}

// brokenReader fails every read, as a store that is down would.
type brokenReader struct{ store.Reader }

var errDown = errors.New("spanner: deadline exceeded <b>")

func (brokenReader) GetMachine(context.Context, string) (store.Machine, error) {
	return store.Machine{}, errDown
}
func (brokenReader) ListMachines(context.Context, store.MachineFilter) ([]store.Machine, error) {
	return nil, errDown
}
func (brokenReader) ListCspCases(context.Context, store.CaseFilter) ([]store.CspCase, error) {
	return nil, errDown
}
func (brokenReader) GetControllerState(context.Context, string) (store.ControllerState, error) {
	return store.ControllerState{}, errDown
}

func TestStoreErrors(t *testing.T) {
	h := newHandler(t, brokenReader{})
	msg := "spanner: deadline exceeded &lt;b&gt;"
	for path, refresh := range map[string]string{
		"/":             "/fragments/fleet?sort=state",
		"/machines/abc": "/fragments/machines/abc",
		"/signals":      "/fragments/signals?window=24h",
		"/cases":        "/fragments/cases",
	} {
		// The whole page still renders, with the error in place of the
		// content and in the banner, and keeps polling so it can recover.
		expect(t, h, path, 503, []string{shell, errorAlert, msg, "Cannot read controller state.", `hx-get="` + refresh + `"`})
	}
	for _, path := range []string{"/fragments/fleet", "/fragments/machines/abc", "/fragments/signals", "/fragments/cases"} {
		expect(t, h, path, 503, []string{errorAlert, msg}, shell)
	}
	expect(t, h, "/fragments/banner", 503, []string{"Cannot read controller state.", msg})
}

// failAfter lets the first n reads through and fails the rest, to reach the
// error paths behind the first query of each page.
type failAfter struct {
	store.Reader
	left *int
}

func (f failAfter) ok() bool { *f.left--; return *f.left >= 0 }

func (f failAfter) GetMachine(ctx context.Context, id string) (store.Machine, error) {
	if !f.ok() {
		return store.Machine{}, errDown
	}
	return f.Reader.GetMachine(ctx, id)
}
func (f failAfter) GetAttachment(ctx context.Context, n string) (store.Attachment, error) {
	if !f.ok() {
		return store.Attachment{}, errDown
	}
	return f.Reader.GetAttachment(ctx, n)
}
func (f failAfter) ListDisplacedMachines(ctx context.Context) ([]store.Machine, error) {
	if !f.ok() {
		return nil, errDown
	}
	return f.Reader.ListDisplacedMachines(ctx)
}
func (f failAfter) ListMachines(ctx context.Context, mf store.MachineFilter) ([]store.Machine, error) {
	if !f.ok() {
		return nil, errDown
	}
	return f.Reader.ListMachines(ctx, mf)
}
func (f failAfter) ListDevices(ctx context.Context, id string) ([]store.Device, error) {
	if !f.ok() {
		return nil, errDown
	}
	return f.Reader.ListDevices(ctx, id)
}
func (f failAfter) ListEvents(ctx context.Context, ef store.EventFilter) ([]events.Event, error) {
	if !f.ok() {
		return nil, errDown
	}
	return f.Reader.ListEvents(ctx, ef)
}
func (f failAfter) ListTransitions(ctx context.Context, id string, n int) ([]store.Transition, error) {
	if !f.ok() {
		return nil, errDown
	}
	return f.Reader.ListTransitions(ctx, id, n)
}
func (f failAfter) ListRepairActions(ctx context.Context, af store.ActionFilter) ([]store.RepairAction, error) {
	if !f.ok() {
		return nil, errDown
	}
	return f.Reader.ListRepairActions(ctx, af)
}
func (f failAfter) ListPreflightRuns(ctx context.Context, id string, n int) ([]store.PreflightRun, error) {
	if !f.ok() {
		return nil, errDown
	}
	return f.Reader.ListPreflightRuns(ctx, id, n)
}
func (f failAfter) ListPreflightResults(ctx context.Context, id, run string) ([]store.PreflightResult, error) {
	if !f.ok() {
		return nil, errDown
	}
	return f.Reader.ListPreflightResults(ctx, id, run)
}
func (f failAfter) ListCspCases(ctx context.Context, cf store.CaseFilter) ([]store.CspCase, error) {
	if !f.ok() {
		return nil, errDown
	}
	return f.Reader.ListCspCases(ctx, cf)
}

// Whichever query fails, the answer is the error banner: never a partial
// page, a panic or a 200.
func TestStoreErrorAtEveryQuery(t *testing.T) {
	st, f, err := NewSeededStore(context.Background(), t0, SeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/fragments/fleet", "/fragments/machines/" + f.Healthy.ID, "/fragments/signals", "/fragments/cases"} {
		for n := 0; ; n++ {
			if n > 100 {
				t.Fatalf("%s: still failing after %d reads", path, n)
			}
			left := n
			code, body := get(t, newHandler(t, failAfter{Reader: st, left: &left}), path)
			if left >= 0 {
				// Every read went through.
				if code != 200 {
					t.Errorf("%s with no failure = %d", path, code)
				}
				if n == 0 {
					t.Errorf("%s made no store reads", path)
				}
				break
			}
			if code != 503 || !strings.Contains(body, errorAlert) {
				t.Errorf("%s failing at read %d = %d, want 503 with the error banner", path, n+1, code)
			}
		}
	}
}

func TestKeepAlive(t *testing.T) {
	st, f, err := NewSeededStore(context.Background(), t0, SeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { KeepAlive(ctx, st, "", time.Millisecond); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		cs, _ := st.GetControllerState(ctx, "default")
		up, _ := st.GetMachine(ctx, f.Healthy.ID)
		if cs.LastHeartbeat.After(t0) && up.LastHeartbeat.After(t0) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("KeepAlive did not advance the heartbeats")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	// Machines whose nodes are gone stay quiet.
	for _, m := range []store.Machine{f.CSPRepair, f.Retired} {
		got, _ := st.GetMachine(context.Background(), m.ID)
		if !got.LastHeartbeat.Equal(m.LastHeartbeat) {
			t.Errorf("%s machine's heartbeat moved", m.State)
		}
	}
}
