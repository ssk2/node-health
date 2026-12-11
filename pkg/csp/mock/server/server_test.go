package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/csp/mock"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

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

// fakeRand hands out queued numbers and counts the draws. With the queue
// empty it returns 0.
type fakeRand struct {
	mu    sync.Mutex
	queue []float64
	calls int
}

func (r *fakeRand) Float64() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if len(r.queue) == 0 {
		return 0
	}
	v := r.queue[0]
	r.queue = r.queue[1:]
	return v
}

func (r *fakeRand) Push(vs ...float64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue = append(r.queue, vs...)
}

func (r *fakeRand) Calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

type fixture struct {
	t      *testing.T
	clock  *fakeClock
	rand   *fakeRand
	client *mock.Client
	url    string
}

// testConfig: 5s to acknowledge, 5s more to start the repair, 20s to finish.
func testConfig() mock.Config {
	return mock.Config{
		AckDelaySeconds:    5,
		RepairDelaySeconds: 20,
		OutcomeWeights:     map[mock.Outcome]int{mock.RepairedInPlace: 6, mock.HostReplaced: 3, mock.NoFaultFound: 1},
	}
}

func newFixture(t *testing.T, opts ...Option) *fixture {
	t.Helper()
	f := &fixture{t: t, clock: &fakeClock{t: t0}, rand: &fakeRand{}}
	var mu sync.Mutex
	n := 0
	ids := func() string {
		mu.Lock()
		defer mu.Unlock()
		n++
		return fmt.Sprintf("case-%d", n)
	}
	base := []Option{WithClock(f.clock.Now), WithRand(f.rand.Float64), WithIDs(ids), WithConfig(testConfig())}
	s, err := New(append(base, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	f.url = srv.URL
	f.client = mock.New(srv.URL)
	return f
}

func instance(name string) csp.InstanceRef {
	return csp.InstanceRef{Project: "p", Zone: "us-central1-a", Instance: name}
}

func report() csp.ReportRequest {
	return csp.ReportRequest{
		DisruptionSchedule: csp.DisruptImmediate,
		FaultReasons:       []csp.FaultReason{{Behavior: csp.BehaviorUnrecoverableGPU, Description: "xid 79 x2 in 7d"}},
	}
}

func (f *fixture) report(name string) csp.Operation {
	f.t.Helper()
	op, err := f.client.ReportHostAsFaulty(context.Background(), instance(name), report())
	if err != nil {
		f.t.Fatalf("ReportHostAsFaulty(%s): %v", name, err)
	}
	return op
}

func (f *fixture) operation(name string) csp.Operation {
	f.t.Helper()
	op, err := f.client.GetOperation(context.Background(), csp.OperationRef{Project: "p", Zone: "us-central1-a", Operation: name})
	if err != nil {
		f.t.Fatalf("GetOperation(%s): %v", name, err)
	}
	return op
}

func (f *fixture) cases(status mock.CaseStatus) []mock.Case {
	f.t.Helper()
	cs, err := f.client.ListCases(context.Background(), status)
	if err != nil {
		f.t.Fatalf("ListCases(%q): %v", status, err)
	}
	return cs
}

func (f *fixture) onlyCase() mock.Case {
	f.t.Helper()
	cs := f.cases("")
	if len(cs) != 1 {
		f.t.Fatalf("want exactly one case, got %d: %+v", len(cs), cs)
	}
	return cs[0]
}

// do sends a raw request, for what mock.Client refuses to send.
func (f *fixture) do(method, path, body string) (int, string) {
	f.t.Helper()
	req, err := http.NewRequest(method, f.url+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestLifecycleByOutcome(t *testing.T) {
	// Weights 6:3:1, drawn in the order REPAIRED_IN_PLACE, HOST_REPLACED,
	// NO_FAULT_FOUND, so the draw picks [0, .6), [.6, .9) and [.9, 1).
	tests := []struct {
		draw       float64
		outcome    mock.Outcome
		status     mock.CaseStatus
		wantFailed bool
	}{
		{0.0, mock.RepairedInPlace, mock.CaseResolved, false},
		{0.59, mock.RepairedInPlace, mock.CaseResolved, false},
		{0.6, mock.HostReplaced, mock.CaseResolved, false},
		{0.89, mock.HostReplaced, mock.CaseResolved, false},
		{0.9, mock.NoFaultFound, mock.CaseRejected, true},
		{0.999, mock.NoFaultFound, mock.CaseRejected, true},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%s/%v", tc.outcome, tc.draw), func(t *testing.T) {
			f := newFixture(t)
			f.rand.Push(tc.draw)

			op := f.report("gpu-node-1")
			if op.Name != OperationPrefix+"case-1" || op.Status != csp.OperationPending || op.Zone != "us-central1-a" || op.Error != nil {
				t.Fatalf("report returned %+v", op)
			}
			c := f.onlyCase()
			want := mock.Case{
				ID: "case-1", Instance: instance("gpu-node-1"), Operation: op.Name, Status: mock.CaseOpen,
				FaultReasons: report().FaultReasons, OpenedAt: t0, UpdatedAt: t0,
			}
			if fmt.Sprintf("%+v", c) != fmt.Sprintf("%+v", want) {
				t.Fatalf("new case = %+v\nwant       %+v", c, want)
			}

			steps := []struct {
				advance  time.Duration
				status   mock.CaseStatus
				opStatus csp.OperationStatus
				updated  time.Duration // since t0
			}{
				{4 * time.Second, mock.CaseOpen, csp.OperationPending, 0},
				{1 * time.Second, mock.CaseAcknowledged, csp.OperationRunning, 5 * time.Second},
				{4 * time.Second, mock.CaseAcknowledged, csp.OperationRunning, 5 * time.Second},
				{1 * time.Second, mock.CaseInRepair, csp.OperationRunning, 10 * time.Second},
				{19 * time.Second, mock.CaseInRepair, csp.OperationRunning, 10 * time.Second},
			}
			for _, s := range steps {
				f.clock.Advance(s.advance)
				got := f.operation(op.Name)
				if got.Status != s.opStatus || got.Error != nil || got.Done() {
					t.Fatalf("at +%v: operation = %+v, want %s", f.clock.Now().Sub(t0), got, s.opStatus)
				}
				c := f.onlyCase()
				if c.Status != s.status || c.Outcome != "" || !c.UpdatedAt.Equal(t0.Add(s.updated)) {
					t.Fatalf("at +%v: case = %+v, want %s updated at +%v", f.clock.Now().Sub(t0), c, s.status, s.updated)
				}
			}
			if n := f.rand.Calls(); n != 0 {
				t.Fatalf("outcome drawn %d times before the repair delay ran out", n)
			}

			// Look late: the case still ends when it was due, at +30s.
			f.clock.Advance(time.Hour)
			got := f.operation(op.Name)
			if !got.Done() || got.Failed() != tc.wantFailed {
				t.Fatalf("final operation = %+v, want done, failed=%v", got, tc.wantFailed)
			}
			if tc.wantFailed {
				e := got.Error.Errors[0]
				if e.Code != ErrorCodeNoFaultFound || !strings.Contains(e.Message, "no fault found") {
					t.Errorf("operation error = %+v", e)
				}
			} else if got.Error != nil {
				t.Errorf("successful operation carries an error: %+v", got.Error)
			}
			c = f.onlyCase()
			if c.Status != tc.status || c.Outcome != tc.outcome || !c.UpdatedAt.Equal(t0.Add(30*time.Second)) || !c.OpenedAt.Equal(t0) {
				t.Errorf("final case = %+v, want %s/%s updated at +30s", c, tc.status, tc.outcome)
			}
			// The outcome is drawn once and then sticks.
			f.clock.Advance(time.Hour)
			if again := f.onlyCase(); again.Outcome != tc.outcome || !again.UpdatedAt.Equal(c.UpdatedAt) {
				t.Errorf("terminal case changed: %+v", again)
			}
			if n := f.rand.Calls(); n != 1 {
				t.Errorf("outcome drawn %d times, want 1", n)
			}
		})
	}
}

func TestOutcomeDrawSkipsZeroWeights(t *testing.T) {
	for _, draw := range []float64{0, 0.5, 0.999, 1} {
		cfg := testConfig()
		cfg.OutcomeWeights = map[mock.Outcome]int{mock.HostReplaced: 1, mock.NoFaultFound: 0}
		f := newFixture(t, WithConfig(cfg))
		f.rand.Push(draw)
		f.report("n")
		f.clock.Advance(time.Minute)
		if c := f.onlyCase(); c.Outcome != mock.HostReplaced || c.Status != mock.CaseResolved {
			t.Errorf("draw %v: case = %+v, want HOST_REPLACED", draw, c)
		}
	}
}

func TestZeroDelaysFinishAtOnce(t *testing.T) {
	cfg := testConfig()
	cfg.AckDelaySeconds, cfg.RepairDelaySeconds = 0, 0
	f := newFixture(t, WithConfig(cfg))
	op := f.report("n")
	if !op.Done() || op.Failed() {
		t.Errorf("operation = %+v, want DONE", op)
	}
	if c := f.onlyCase(); c.Status != mock.CaseResolved || c.Outcome != mock.RepairedInPlace || !c.UpdatedAt.Equal(t0) {
		t.Errorf("case = %+v", c)
	}
}

func TestRepeatReportIsIdempotent(t *testing.T) {
	f := newFixture(t)
	first := f.report("gpu-node-1")

	// A repeat while OPEN returns the same operation.
	if again := f.report("gpu-node-1"); again.Name != first.Name || again.Status != csp.OperationPending {
		t.Errorf("repeat while open = %+v, want %+v", again, first)
	}
	// A repeat while the repair is running returns it too, with its status,
	// even when the report body differs.
	f.clock.Advance(12 * time.Second)
	other := report()
	other.FaultReasons = []csp.FaultReason{{Behavior: csp.BehaviorChipError}}
	again, err := f.client.ReportHostAsFaulty(context.Background(), instance("gpu-node-1"), other)
	if err != nil || again.Name != first.Name || again.Status != csp.OperationRunning {
		t.Errorf("repeat while in repair = %+v, %v", again, err)
	}
	c := f.onlyCase()
	if c.Status != mock.CaseInRepair || !c.OpenedAt.Equal(t0) || c.FaultReasons[0].Behavior != csp.BehaviorUnrecoverableGPU {
		t.Errorf("a repeat report changed the case: %+v", c)
	}

	// Another instance, and the same instance name elsewhere, get their own.
	if op := f.report("gpu-node-2"); op.Name == first.Name {
		t.Error("a different instance shared the case")
	}
	elsewhere := instance("gpu-node-1")
	elsewhere.Zone = "us-east1-b"
	if op, err := f.client.ReportHostAsFaulty(context.Background(), elsewhere, report()); err != nil || op.Name == first.Name || op.Zone != "us-east1-b" {
		t.Errorf("same name in another zone = %+v, %v", op, err)
	}
	if n := len(f.cases("")); n != 3 {
		t.Fatalf("have %d cases, want 3", n)
	}

	// Once the case is terminal, a new report opens a new case.
	f.clock.Advance(time.Hour)
	if op := f.operation(first.Name); !op.Done() {
		t.Fatalf("first case not done: %+v", op)
	}
	next := f.report("gpu-node-1")
	if next.Name == first.Name || next.Status != csp.OperationPending {
		t.Errorf("report after a terminal case = %+v, want a new pending operation", next)
	}
	if n := len(f.cases("")); n != 4 {
		t.Errorf("have %d cases, want 4", n)
	}
	// The finished operation stays readable.
	if op := f.operation(first.Name); !op.Done() {
		t.Errorf("old operation = %+v", op)
	}
}

func TestConcurrentReportsOpenOneCase(t *testing.T) {
	f := newFixture(t)
	const n = 32
	names := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			op, err := f.client.ReportHostAsFaulty(context.Background(), instance("gpu-node-1"), report())
			if err != nil {
				t.Errorf("report %d: %v", i, err)
				return
			}
			names[i] = op.Name
			// Mix in reads and writes of other state.
			_, _ = f.client.ListCases(context.Background(), "")
			_, _ = f.client.GetOperation(context.Background(), csp.OperationRef{Project: "p", Zone: "us-central1-a", Operation: op.Name})
			_, _ = f.client.PutConfig(context.Background(), testConfig())
			f.clock.Advance(time.Millisecond)
		}()
	}
	wg.Wait()
	for i, name := range names {
		if name != names[0] {
			t.Fatalf("report %d got operation %q, report 0 got %q", i, name, names[0])
		}
	}
	if cs := f.cases(""); len(cs) != 1 {
		t.Errorf("%d concurrent reports opened %d cases", n, len(cs))
	}
}

func TestForcedResolve(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		outcome mock.Outcome
		status  mock.CaseStatus
		failed  bool
	}{
		{mock.RepairedInPlace, mock.CaseResolved, false},
		{mock.HostReplaced, mock.CaseResolved, false},
		{mock.NoFaultFound, mock.CaseRejected, true},
	}
	for _, tc := range tests {
		t.Run(string(tc.outcome), func(t *testing.T) {
			f := newFixture(t)
			op := f.report("gpu-node-1")
			f.clock.Advance(2 * time.Second) // still OPEN: the timers say wait
			got, err := f.client.ResolveCase(ctx, "case-1", tc.outcome)
			if err != nil {
				t.Fatalf("ResolveCase: %v", err)
			}
			if got.ID != "case-1" || got.Status != tc.status || got.Outcome != tc.outcome || !got.UpdatedAt.Equal(t0.Add(2*time.Second)) {
				t.Errorf("resolved case = %+v", got)
			}
			if o := f.operation(op.Name); !o.Done() || o.Failed() != tc.failed {
				t.Errorf("operation = %+v, want done, failed=%v", o, tc.failed)
			}
			// The timers do not override a forced outcome, and nothing was drawn.
			f.clock.Advance(time.Hour)
			if c := f.onlyCase(); c.Outcome != tc.outcome || !c.UpdatedAt.Equal(got.UpdatedAt) {
				t.Errorf("case after the timers = %+v", c)
			}
			if n := f.rand.Calls(); n != 0 {
				t.Errorf("forced outcome still drew %d random numbers", n)
			}

			// Resolving a terminal case is a conflict and changes nothing.
			_, err = f.client.ResolveCase(ctx, "case-1", mock.HostReplaced)
			if err == nil || !strings.Contains(err.Error(), "409") || errors.Is(err, csp.ErrNotFound) {
				t.Errorf("second resolve: want a 409, got %v", err)
			}
			if c := f.onlyCase(); c.Outcome != tc.outcome {
				t.Errorf("second resolve changed the outcome to %s", c.Outcome)
			}
		})
	}
}

func TestResolveAfterTimersFinishedIsConflict(t *testing.T) {
	f := newFixture(t)
	f.report("n")
	f.clock.Advance(time.Hour) // nobody has looked, but the case is over
	code, body := f.do(http.MethodPost, mock.ResolvePath("case-1"), `{"outcome":"HOST_REPLACED"}`)
	if code != http.StatusConflict {
		t.Errorf("resolve = %d %s, want 409", code, body)
	}
	if c := f.onlyCase(); c.Outcome != mock.RepairedInPlace {
		t.Errorf("case = %+v", c)
	}
}

func TestResolveErrors(t *testing.T) {
	f := newFixture(t)
	f.report("n")

	if _, err := f.client.ResolveCase(context.Background(), "missing", mock.HostReplaced); !errors.Is(err, csp.ErrNotFound) {
		t.Errorf("unknown case: want ErrNotFound, got %v", err)
	}
	tests := []struct {
		name, path, body string
		want             int
	}{
		{"unknown outcome", mock.ResolvePath("case-1"), `{"outcome":"EXPLODED"}`, 400},
		{"missing outcome", mock.ResolvePath("case-1"), `{}`, 400},
		{"not JSON", mock.ResolvePath("case-1"), `outcome=HOST_REPLACED`, 400},
		{"empty body", mock.ResolvePath("case-1"), ``, 400},
		{"unknown field", mock.ResolvePath("case-1"), `{"outcome":"HOST_REPLACED","when":"now"}`, 400},
		{"unknown case", mock.ResolvePath("nope"), `{"outcome":"HOST_REPLACED"}`, 404},
		{"no action", mock.CasesPath + "/case-1", `{"outcome":"HOST_REPLACED"}`, 404},
		{"other action", mock.CasesPath + "/case-1:reopen", `{"outcome":"HOST_REPLACED"}`, 404},
		{"no id", mock.CasesPath + "/:resolve", `{"outcome":"HOST_REPLACED"}`, 404},
	}
	for _, tc := range tests {
		code, body := f.do(http.MethodPost, tc.path, tc.body)
		if code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, code, body, tc.want)
		}
		var e errorBody
		if err := json.Unmarshal([]byte(body), &e); err != nil || e.Error.Code != tc.want || e.Error.Message == "" {
			t.Errorf("%s: error body %q is not a GCE-shaped error", tc.name, body)
		}
	}
	if c := f.onlyCase(); c.Status != mock.CaseOpen {
		t.Errorf("failed resolves changed the case: %+v", c)
	}
}

func TestListCasesFilterAndOrder(t *testing.T) {
	f := newFixture(t)
	if cs := f.cases(""); cs == nil || len(cs) != 0 {
		t.Errorf("empty list = %#v, want an empty JSON array", cs)
	}
	if code, body := f.do(http.MethodGet, mock.CasesPath, ""); strings.TrimSpace(body) != "[]" {
		t.Errorf("empty list body = %d %q, want []", code, body)
	}

	f.report("a") // case-1 at +0s
	f.clock.Advance(6 * time.Second)
	f.report("b") // case-2 at +6s
	f.clock.Advance(6 * time.Second)
	f.report("c") // case-3 at +12s
	f.report("d") // case-4 at +12s too
	if _, err := f.client.ResolveCase(context.Background(), "case-4", mock.NoFaultFound); err != nil {
		t.Fatal(err)
	}
	f.report("e") // case-5 at +12s, then resolved
	if _, err := f.client.ResolveCase(context.Background(), "case-5", mock.HostReplaced); err != nil {
		t.Fatal(err)
	}
	// Now, at +12s: a is IN_REPAIR, b is ACKNOWLEDGED, c is OPEN.

	ids := func(cs []mock.Case) string {
		var out []string
		for _, c := range cs {
			out = append(out, c.ID)
		}
		return strings.Join(out, ",")
	}
	tests := []struct {
		status mock.CaseStatus
		want   string
	}{
		{"", "case-5,case-4,case-3,case-2,case-1"}, // newest first
		{mock.CaseOpen, "case-3"},
		{mock.CaseAcknowledged, "case-2"},
		{mock.CaseInRepair, "case-1"},
		{mock.CaseResolved, "case-5"},
		{mock.CaseRejected, "case-4"},
	}
	for _, tc := range tests {
		got := f.cases(tc.status)
		if ids(got) != tc.want {
			t.Errorf("status %q: got %s, want %s", tc.status, ids(got), tc.want)
		}
		for _, c := range got {
			if tc.status != "" && c.Status != tc.status {
				t.Errorf("status %q: case %s is %s", tc.status, c.ID, c.Status)
			}
		}
	}
	if code, body := f.do(http.MethodGet, mock.CasesPath+"?status=BROKEN", ""); code != http.StatusBadRequest {
		t.Errorf("unknown status filter = %d %s, want 400", code, body)
	}
}

func TestConfigRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	c := mock.New(srv.URL)

	got, err := c.GetConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	def := DefaultConfig()
	if fmt.Sprint(got) != fmt.Sprint(def) {
		t.Errorf("starting config = %+v, want the default %+v", got, def)
	}
	if def.AckDelaySeconds != 5 || def.RepairDelaySeconds != 20 || def.ErrorRate != 0 ||
		def.OutcomeWeights[mock.RepairedInPlace] <= def.OutcomeWeights[mock.HostReplaced] ||
		def.OutcomeWeights[mock.HostReplaced] <= def.OutcomeWeights[mock.NoFaultFound] {
		t.Errorf("unexpected defaults: %+v", def)
	}

	want := mock.Config{
		AckDelaySeconds:    0.5,
		RepairDelaySeconds: 2,
		OutcomeWeights:     map[mock.Outcome]int{mock.NoFaultFound: 1},
		ErrorRate:          0.25,
	}
	put, err := c.PutConfig(ctx, want)
	if err != nil {
		t.Fatalf("PutConfig: %v", err)
	}
	got, err = c.GetConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(put) != fmt.Sprint(want) || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("put returned %+v, get returned %+v, want %+v", put, got, want)
	}
}

func TestPutConfigValidation(t *testing.T) {
	f := newFixture(t)
	before, err := f.client.GetConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{
		"negative ack delay":    `{"ackDelaySeconds":-1,"repairDelaySeconds":1,"outcomeWeights":{"HOST_REPLACED":1}}`,
		"negative repair delay": `{"ackDelaySeconds":1,"repairDelaySeconds":-0.1,"outcomeWeights":{"HOST_REPLACED":1}}`,
		"huge delay":            `{"ackDelaySeconds":1e300,"repairDelaySeconds":1,"outcomeWeights":{"HOST_REPLACED":1}}`,
		"negative weight":       `{"outcomeWeights":{"HOST_REPLACED":1,"NO_FAULT_FOUND":-1}}`,
		"all weights zero":      `{"outcomeWeights":{"HOST_REPLACED":0,"NO_FAULT_FOUND":0}}`,
		"no weights":            `{"ackDelaySeconds":1,"repairDelaySeconds":1}`,
		"unknown outcome":       `{"outcomeWeights":{"HOST_REPLACED":1,"VANISHED":1}}`,
		"fractional weight":     `{"outcomeWeights":{"HOST_REPLACED":1.5}}`,
		"error rate above 1":    `{"outcomeWeights":{"HOST_REPLACED":1},"errorRate":1.01}`,
		"negative error rate":   `{"outcomeWeights":{"HOST_REPLACED":1},"errorRate":-0.01}`,
		"NaN error rate":        `{"outcomeWeights":{"HOST_REPLACED":1},"errorRate":NaN}`,
		"string delay":          `{"ackDelaySeconds":"5","outcomeWeights":{"HOST_REPLACED":1}}`,
		"unknown field":         `{"outcomeWeights":{"HOST_REPLACED":1},"ackDelay":5}`,
		"not JSON":              `ackDelaySeconds=5`,
		"empty body":            ``,
		"two values":            `{"outcomeWeights":{"HOST_REPLACED":1}} {"outcomeWeights":{"HOST_REPLACED":2}}`,
	}
	for name, body := range bad {
		if code, resp := f.do(http.MethodPut, mock.ConfigPath, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, resp)
		}
	}
	after, err := f.client.GetConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("a rejected PUT changed the config: %+v", after)
	}

	// The edges are allowed.
	ok := []string{
		`{"ackDelaySeconds":0,"repairDelaySeconds":0,"outcomeWeights":{"REPAIRED_IN_PLACE":1},"errorRate":0}`,
		`{"outcomeWeights":{"REPAIRED_IN_PLACE":0,"HOST_REPLACED":0,"NO_FAULT_FOUND":7},"errorRate":1}`,
	}
	for _, body := range ok {
		if code, resp := f.do(http.MethodPut, mock.ConfigPath, body); code != http.StatusOK {
			t.Errorf("PUT %s: %d %s, want 200", body, code, resp)
		}
	}
}

func TestValidateConfig(t *testing.T) {
	// What JSON cannot carry, checked on the function directly.
	mutate := map[string]func(*mock.Config){
		"NaN ack delay":     func(c *mock.Config) { c.AckDelaySeconds = math.NaN() },
		"NaN repair delay":  func(c *mock.Config) { c.RepairDelaySeconds = math.NaN() },
		"+Inf ack delay":    func(c *mock.Config) { c.AckDelaySeconds = math.Inf(1) },
		"-Inf repair delay": func(c *mock.Config) { c.RepairDelaySeconds = math.Inf(-1) },
		"NaN error rate":    func(c *mock.Config) { c.ErrorRate = math.NaN() },
		"+Inf error rate":   func(c *mock.Config) { c.ErrorRate = math.Inf(1) },
		"nil weights":       func(c *mock.Config) { c.OutcomeWeights = nil },
		"huge weight":       func(c *mock.Config) { c.OutcomeWeights[mock.HostReplaced] = math.MaxInt64 },
	}
	for name, m := range mutate {
		c := testConfig()
		m(&c)
		if err := ValidateConfig(c); err == nil {
			t.Errorf("%s: accepted %+v", name, c)
		}
		if _, err := New(WithConfig(c)); err == nil {
			t.Errorf("%s: New accepted %+v", name, c)
		}
	}
	if err := ValidateConfig(DefaultConfig()); err != nil {
		t.Errorf("default config: %v", err)
	}
}

func TestConfigChangeAppliesToWhatIsAhead(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.report("a")
	f.clock.Advance(6 * time.Second) // due to be ACKNOWLEDGED at +5s; nobody has looked

	// Longer delays must not undo a transition that was already due.
	slow := testConfig()
	slow.AckDelaySeconds, slow.RepairDelaySeconds = 1000, 1000
	slow.OutcomeWeights = map[mock.Outcome]int{mock.HostReplaced: 1}
	if _, err := f.client.PutConfig(ctx, slow); err != nil {
		t.Fatal(err)
	}
	if c := f.onlyCase(); c.Status != mock.CaseAcknowledged || !c.UpdatedAt.Equal(t0.Add(5*time.Second)) {
		t.Fatalf("case = %+v, want ACKNOWLEDGED at +5s", c)
	}
	f.clock.Advance(500 * time.Second)
	if c := f.onlyCase(); c.Status != mock.CaseAcknowledged {
		t.Fatalf("case = %+v, want still ACKNOWLEDGED under the slow config", c)
	}

	// Shorter delays apply to the case in flight, with the new outcome mix.
	fast := slow
	fast.AckDelaySeconds, fast.RepairDelaySeconds = 1, 1
	if _, err := f.client.PutConfig(ctx, fast); err != nil {
		t.Fatal(err)
	}
	if c := f.onlyCase(); c.Status != mock.CaseResolved || c.Outcome != mock.HostReplaced {
		t.Errorf("case = %+v, want RESOLVED/HOST_REPLACED", c)
	}
}

func TestReportAndOperationErrors(t *testing.T) {
	f := newFixture(t)
	path := csp.ReportPath(instance("gpu-node-1"))
	bad := map[string]string{
		"no schedule":          `{"faultReasons":[{"behavior":"CHIP_ERROR"}]}`,
		"bad schedule":         `{"disruptionSchedule":"SOON","faultReasons":[{"behavior":"CHIP_ERROR"}]}`,
		"no reasons":           `{"disruptionSchedule":"IMMEDIATE"}`,
		"empty reasons":        `{"disruptionSchedule":"IMMEDIATE","faultReasons":[]}`,
		"unspecified behavior": `{"disruptionSchedule":"IMMEDIATE","faultReasons":[{"behavior":"BEHAVIOR_UNSPECIFIED"}]}`,
		"unknown behavior":     `{"disruptionSchedule":"IMMEDIATE","faultReasons":[{"behavior":"MELTED"}]}`,
		"not JSON":             `disruptionSchedule=IMMEDIATE`,
		"empty body":           ``,
	}
	for name, body := range bad {
		code, resp := f.do(http.MethodPost, path, body)
		if code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, resp)
		}
	}
	if n := len(f.cases("")); n != 0 {
		t.Errorf("rejected reports opened %d cases", n)
	}

	op := f.report("gpu-node-1")
	ctx := context.Background()
	missing := []csp.OperationRef{
		{Project: "p", Zone: "us-central1-a", Operation: "missing"},
		{Project: "p", Zone: "us-central1-a", Operation: OperationPrefix + "missing"},
		{Project: "p", Zone: "us-central1-a", Operation: "case-1"}, // the case ID is not the operation name
		{Project: "p", Zone: "us-east1-b", Operation: op.Name},     // right name, wrong zone
		{Project: "other", Zone: "us-central1-a", Operation: op.Name},
	}
	for _, ref := range missing {
		if _, err := f.client.GetOperation(ctx, ref); !errors.Is(err, csp.ErrNotFound) {
			t.Errorf("GetOperation(%+v): want ErrNotFound, got %v", ref, err)
		}
	}

	// Wrong methods and unknown paths.
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, path, 405},
		{http.MethodDelete, mock.ConfigPath, 405},
		{http.MethodPost, mock.CasesPath, 405},
		{http.MethodGet, "/compute/v1/projects/p/zones/z/instances/i", 404},
		{http.MethodGet, "/nope", 404},
	} {
		if code, _ := f.do(tc.method, tc.path, ""); code != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, code, tc.want)
		}
	}
}

func TestErrorRate(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig()
	cfg.ErrorRate = 0.5
	f := newFixture(t, WithConfig(cfg))
	opRef := csp.OperationRef{Project: "p", Zone: "us-central1-a", Operation: OperationPrefix + "case-1"}

	// A draw below the rate fails the report before it does anything.
	f.rand.Push(0.49)
	_, err := f.client.ReportHostAsFaulty(ctx, instance("gpu-node-1"), report())
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("report with draw 0.49: want a 503, got %v", err)
	}
	if n := len(f.cases("")); n != 0 {
		t.Fatalf("a failed report opened %d cases", n)
	}
	// Even an invalid report gets the 503: the failure comes first.
	f.rand.Push(0.1)
	if code, _ := f.do(http.MethodPost, csp.ReportPath(instance("gpu-node-1")), `{}`); code != http.StatusServiceUnavailable {
		t.Errorf("invalid report with draw 0.1 = %d, want 503", code)
	}

	// The retry, with a draw at the rate, goes through, and so does a second
	// retry: one case.
	f.rand.Push(0.5, 0.99)
	op := f.report("gpu-node-1")
	if again := f.report("gpu-node-1"); again.Name != op.Name {
		t.Errorf("retry opened another case: %q then %q", op.Name, again.Name)
	}

	// Operation polls fail the same way.
	f.rand.Push(0.2, 0.7)
	if _, err := f.client.GetOperation(ctx, opRef); err == nil || !strings.Contains(err.Error(), "503") || errors.Is(err, csp.ErrNotFound) {
		t.Errorf("poll with draw 0.2: want a 503, got %v", err)
	}
	if got, err := f.client.GetOperation(ctx, opRef); err != nil || got.Status != csp.OperationPending {
		t.Errorf("poll with draw 0.7 = %+v, %v", got, err)
	}
	draws := f.rand.Calls()
	if draws != 6 {
		t.Errorf("%d draws for 6 GCE-shaped calls", draws)
	}

	// The mock-only endpoints never fail this way, and do not draw. The
	// fake returns 0 when its queue is empty, which would fail any call
	// that did.
	always := cfg
	always.ErrorRate = 1
	if _, err := f.client.PutConfig(ctx, always); err != nil {
		t.Fatalf("PutConfig: %v", err)
	}
	if _, err := f.client.GetConfig(ctx); err != nil {
		t.Errorf("GetConfig: %v", err)
	}
	if cs, err := f.client.ListCases(ctx, ""); err != nil || len(cs) != 1 {
		t.Errorf("ListCases = %v, %v", cs, err)
	}
	if _, err := f.client.ResolveCase(ctx, "case-1", mock.RepairedInPlace); err != nil {
		t.Errorf("ResolveCase: %v", err)
	}
	for _, p := range []string{"/healthz", "/readyz"} {
		if code, _ := f.do(http.MethodGet, p, ""); code != http.StatusOK {
			t.Errorf("GET %s = %d", p, code)
		}
	}
	if f.rand.Calls() != draws {
		t.Errorf("mock-only endpoints drew %d random numbers", f.rand.Calls()-draws)
	}
	// At rate 1 every GCE-shaped call fails.
	f.rand.Push(0.999999)
	if _, err := f.client.GetOperation(ctx, opRef); err == nil {
		t.Error("poll at error rate 1 succeeded")
	}
}

func TestSeedIsRepeatable(t *testing.T) {
	run := func(seed uint64) string {
		clock := &fakeClock{t: t0}
		s, err := New(WithSeed(seed), WithClock(clock.Now), WithConfig(testConfig()))
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(s.Handler())
		defer srv.Close()
		c := mock.New(srv.URL)
		for i := range 40 {
			if _, err := c.ReportHostAsFaulty(context.Background(), instance(fmt.Sprintf("n%d", i)), report()); err != nil {
				t.Fatal(err)
			}
		}
		clock.Advance(time.Hour)
		cs, err := c.ListCases(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range cs {
			out = append(out, string(c.Outcome))
		}
		return strings.Join(out, ",")
	}
	a, b := run(7), run(7)
	if a != b {
		t.Errorf("same seed, different outcomes:\n%s\n%s", a, b)
	}
	for _, o := range outcomeOrder {
		if !strings.Contains(a, string(o)) {
			t.Errorf("40 cases at weights 6:3:1 never drew %s: %s", o, a)
		}
	}
}

func TestRequestLogging(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	log := slog.New(slog.NewJSONHandler(lockedWriter{&mu, &buf}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f := newFixture(t, WithLogger(log))
	f.report("gpu-node-1")
	f.do(http.MethodGet, "/healthz", "")
	f.do(http.MethodGet, "/nope", "")

	mu.Lock()
	out := buf.String()
	mu.Unlock()
	for _, want := range []string{
		`"msg":"case opened"`, `"case":"case-1"`,
		`"msg":"request"`, `"method":"POST"`, `"status":200`, `"status":404`, `"path":"/healthz"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s:\n%s", want, out)
		}
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestMainFlags(t *testing.T) {
	tests := []struct {
		args []string
		code int
		want string
	}{
		{[]string{"--version"}, 0, "csp-mock v1.2.3"},
		{[]string{"--help"}, 0, "-listen"},
		{[]string{"--bogus"}, 2, "bogus"},
		{[]string{"--error-rate", "2"}, 2, "errorRate"},
		{[]string{"--ack-delay", "-1s"}, 2, "ackDelaySeconds"},
		{[]string{"--listen", "not-an-address"}, 1, "listen failed"},
	}
	for _, tc := range tests {
		var out, errOut bytes.Buffer
		if code := Main(context.Background(), "csp-mock", "v1.2.3", tc.args, &out, &errOut); code != tc.code {
			t.Errorf("%v: exit %d, want %d (%s)", tc.args, code, tc.code, errOut.String())
		}
		if all := out.String() + errOut.String(); !strings.Contains(all, tc.want) {
			t.Errorf("%v: output %q lacks %q", tc.args, all, tc.want)
		}
	}
}

func TestMainServesUntilCancelled(t *testing.T) {
	// Take a free port, release it, and have Main listen there.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	var errOut bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Main(ctx, "csp-mock", "test", []string{"--listen", addr, "--ack-delay", "0s", "--repair-delay", "0s", "--seed", "1"},
			io.Discard, lockedWriter{&mu, &errOut})
	}()

	c := mock.New("http://" + addr)
	var op csp.Operation
	deadline := time.Now().Add(5 * time.Second)
	for {
		op, err = c.ReportHostAsFaulty(context.Background(), instance("gpu-node-1"), report())
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("server never came up: %v", err)
	}
	if !op.Done() {
		t.Errorf("with zero delays from the flags the operation should be done: %+v", op)
	}

	cancel() // what SIGTERM does in the binary
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d after a graceful stop", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Main did not return after its context was cancelled")
	}
	mu.Lock()
	logs := errOut.String()
	mu.Unlock()
	if !strings.Contains(logs, `"msg":"stopped"`) {
		t.Errorf("no stop line in the log:\n%s", logs)
	}
}

func TestServeLetsInFlightRequestsFinish(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		fmt.Fprint(w, "finished")
	})
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, ln, h) }()

	got := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			got <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		got <- string(b)
	}()
	<-started
	cancel()
	select {
	case err := <-served:
		t.Fatalf("Serve returned (%v) with a request in flight", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if body := <-got; body != "finished" {
		t.Errorf("in-flight request got %q", body)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve: %v", err)
	}
}
