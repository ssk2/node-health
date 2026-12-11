// Package server is the csp-mock HTTP server: an in-memory stand-in for
// GCE's instances.reportHostAsFaulty plus the mock-only endpoints the demo
// and dashboard use (docs/DESIGN.md, "Mock CSP API"). It serves the wire
// types of pkg/csp and pkg/csp/mock on their shared route patterns, so
// mock.Client works against it unchanged.
//
// A case moves by itself with time:
//
//	OPEN --ack delay--> ACKNOWLEDGED --ack delay--> IN_REPAIR --repair delay--> RESOLVED or REJECTED
//
// There is no background goroutine. Every request first brings all cases up
// to date against the clock, so a case's status is a function of the clock,
// the config and the random draws, and tests can drive it with a fake clock.
// A transition is stamped with the time it was due, not the time someone
// looked.
//
// The mock only records outcomes. It never changes a node or its hardware:
// making a HOST_REPLACED outcome change the fake node's identity is wired up
// elsewhere.
package server

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	mathrand "math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ssk2/node-health/pkg/csp"
	"github.com/ssk2/node-health/pkg/csp/mock"
)

// OperationPrefix starts every operation name; the rest is the case ID.
const OperationPrefix = "operation-"

// ErrorCodeNoFaultFound is the code on the error of an operation whose case
// was rejected.
const ErrorCodeNoFaultFound = "NO_FAULT_FOUND"

// MaxDelaySeconds bounds the configurable delays (one year), which keeps
// them clear of time.Duration overflow.
const MaxDelaySeconds = 365 * 24 * 60 * 60

// maxBody bounds request bodies.
const maxBody = 1 << 20

// outcomeOrder fixes the order of the weighted draw, so a given random
// number always picks the same outcome.
var outcomeOrder = []mock.Outcome{mock.RepairedInPlace, mock.HostReplaced, mock.NoFaultFound}

// DefaultConfig is the config a server starts with: quick enough for a demo,
// mostly repaired in place, no injected errors.
func DefaultConfig() mock.Config {
	return mock.Config{
		AckDelaySeconds:    5,
		RepairDelaySeconds: 20,
		OutcomeWeights: map[mock.Outcome]int{
			mock.RepairedInPlace: 6,
			mock.HostReplaced:    3,
			mock.NoFaultFound:    1,
		},
		ErrorRate: 0,
	}
}

// ValidateConfig checks a config the server can run with: delays between 0
// and MaxDelaySeconds, weights for known outcomes only, none negative and at
// least one positive, and an error rate between 0 and 1. NaN is rejected
// everywhere.
func ValidateConfig(c mock.Config) error {
	for name, v := range map[string]float64{"ackDelaySeconds": c.AckDelaySeconds, "repairDelaySeconds": c.RepairDelaySeconds} {
		if math.IsNaN(v) || v < 0 || v > MaxDelaySeconds {
			return fmt.Errorf("%s must be between 0 and %d, got %v", name, MaxDelaySeconds, v)
		}
	}
	if math.IsNaN(c.ErrorRate) || c.ErrorRate < 0 || c.ErrorRate > 1 {
		return fmt.Errorf("errorRate must be between 0 and 1, got %v", c.ErrorRate)
	}
	positive := false
	for o, w := range c.OutcomeWeights {
		if !o.Valid() {
			return fmt.Errorf("outcomeWeights: unknown outcome %q", o)
		}
		if w < 0 {
			return fmt.Errorf("outcomeWeights: weight for %s must not be negative, got %d", o, w)
		}
		if w > math.MaxInt32 {
			return fmt.Errorf("outcomeWeights: weight for %s is too large", o)
		}
		positive = positive || w > 0
	}
	if !positive {
		return errors.New("outcomeWeights needs at least one positive weight")
	}
	return nil
}

// StatusFor is the terminal case status an outcome leads to.
func StatusFor(o mock.Outcome) mock.CaseStatus {
	if o == mock.NoFaultFound {
		return mock.CaseRejected
	}
	return mock.CaseResolved
}

func terminal(s mock.CaseStatus) bool { return s == mock.CaseResolved || s == mock.CaseRejected }

func validStatus(s mock.CaseStatus) bool {
	switch s {
	case mock.CaseOpen, mock.CaseAcknowledged, mock.CaseInRepair, mock.CaseResolved, mock.CaseRejected:
		return true
	}
	return false
}

// Server holds the mock's cases and config. It is safe for concurrent use.
type Server struct {
	log   *slog.Logger
	now   func() time.Time
	newID func() string

	mu sync.Mutex
	// rand returns a number in [0, 1). It is only called with mu held, so it
	// need not be safe for concurrent use.
	rand  func() float64
	cfg   mock.Config
	cases []*mock.Case          // in the order they were opened
	byID  map[string]*mock.Case // case ID -> case
	// latest is the most recent case per instance. A report for an instance
	// whose latest case is not terminal returns that case.
	latest map[csp.InstanceRef]*mock.Case
}

// Option configures New.
type Option func(*Server)

// WithClock sets the clock. The default is time.Now.
func WithClock(now func() time.Time) Option { return func(s *Server) { s.now = now } }

// WithRand sets the source of random numbers in [0, 1), used for the outcome
// draw and for injected errors. The server serialises calls to it. The
// default is math/rand/v2.
//
// The server draws once for each GCE-shaped call while ErrorRate is above
// zero (the call fails if the draw is below the rate), and once each time a
// case reaches the end of its repair delay.
func WithRand(f func() float64) Option { return func(s *Server) { s.rand = f } }

// WithSeed makes the random draws repeatable.
func WithSeed(seed uint64) Option {
	return func(s *Server) { s.rand = mathrand.New(mathrand.NewPCG(seed, seed)).Float64 }
}

// WithConfig sets the starting config in place of DefaultConfig.
func WithConfig(c mock.Config) Option { return func(s *Server) { s.cfg = cloneConfig(c) } }

// WithLogger sets the logger. The default discards.
func WithLogger(l *slog.Logger) Option { return func(s *Server) { s.log = l } }

// WithIDs sets the case ID generator. IDs must be unique and must not
// contain '/' or ':'. The default is a random UUID, so an operation name
// held by a client never matches a different case after the mock restarts.
func WithIDs(f func() string) Option { return func(s *Server) { s.newID = f } }

// New returns a server. It fails if the starting config is invalid.
func New(opts ...Option) (*Server, error) {
	s := &Server{
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		now:    time.Now,
		newID:  newUUID,
		rand:   mathrand.Float64,
		cfg:    DefaultConfig(),
		byID:   map[string]*mock.Case{},
		latest: map[csp.InstanceRef]*mock.Case{},
	}
	for _, o := range opts {
		o(s)
	}
	if err := ValidateConfig(s.cfg); err != nil {
		return nil, fmt.Errorf("csp-mock: config: %w", err)
	}
	return s, nil
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func cloneConfig(c mock.Config) mock.Config {
	w := make(map[mock.Outcome]int, len(c.OutcomeWeights))
	for k, v := range c.OutcomeWeights {
		w[k] = v
	}
	c.OutcomeWeights = w
	return c
}

func cloneCase(c *mock.Case) mock.Case {
	out := *c
	out.FaultReasons = append([]csp.FaultReason(nil), c.FaultReasons...)
	return out
}

// Handler returns the server's routes, with request logging.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") }
	mux.HandleFunc("GET /healthz", ok)
	mux.HandleFunc("GET /readyz", ok)
	mux.HandleFunc(csp.ReportRoute, s.flaky(s.handleReport))
	mux.HandleFunc(csp.OperationRoute, s.flaky(s.handleOperation))
	mux.HandleFunc(mock.CasesRoute, s.handleListCases)
	mux.HandleFunc(mock.ResolveRoute, s.handleResolve)
	mux.HandleFunc(mock.GetConfigRoute, s.handleGetConfig)
	mux.HandleFunc(mock.PutConfigRoute, s.handlePutConfig)
	return s.logRequests(mux)
}

// --- lifecycle ---

func seconds(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }

// advanceAll brings every case up to date. Callers hold mu.
func (s *Server) advanceAll(now time.Time) {
	for _, c := range s.cases {
		s.advance(c, now)
	}
}

// advance applies every transition of c that is due by now, using the
// current config. Each stage is timed from the start of the stage, which is
// the case's UpdatedAt. Callers hold mu.
func (s *Server) advance(c *mock.Case, now time.Time) {
	for {
		var wait time.Duration
		switch c.Status {
		case mock.CaseOpen, mock.CaseAcknowledged:
			wait = seconds(s.cfg.AckDelaySeconds)
		case mock.CaseInRepair:
			wait = seconds(s.cfg.RepairDelaySeconds)
		default:
			return
		}
		due := c.UpdatedAt.Add(wait)
		if now.Before(due) {
			return
		}
		switch c.Status {
		case mock.CaseOpen:
			c.Status = mock.CaseAcknowledged
		case mock.CaseAcknowledged:
			c.Status = mock.CaseInRepair
		case mock.CaseInRepair:
			c.Outcome = s.drawOutcome()
			c.Status = StatusFor(c.Outcome)
		}
		c.UpdatedAt = due
		s.log.Info("case advanced", "case", c.ID, "instance", c.Instance.Instance,
			"status", c.Status, "outcome", c.Outcome, "at", due)
	}
}

// drawOutcome picks an outcome by weight. Callers hold mu.
func (s *Server) drawOutcome() mock.Outcome {
	total := 0.0
	for _, o := range outcomeOrder {
		total += float64(s.cfg.OutcomeWeights[o])
	}
	x := s.rand() * total
	last := mock.RepairedInPlace
	for _, o := range outcomeOrder {
		w := float64(s.cfg.OutcomeWeights[o])
		if w <= 0 {
			continue
		}
		if x < w {
			return o
		}
		x -= w
		last = o
	}
	return last // a draw of 1.0 or rounding: the last outcome with weight
}

// operationFor is the operation that tracks a case.
func operationFor(c *mock.Case) csp.Operation {
	op := csp.Operation{Name: c.Operation, Zone: c.Instance.Zone}
	switch c.Status {
	case mock.CaseOpen:
		op.Status = csp.OperationPending
	case mock.CaseAcknowledged, mock.CaseInRepair:
		op.Status = csp.OperationRunning
	default:
		op.Status = csp.OperationDone
		if c.Status == mock.CaseRejected {
			op.Error = &csp.OperationError{Errors: []csp.OperationErrorItem{{
				Code:    ErrorCodeNoFaultFound,
				Message: fmt.Sprintf("no fault found on the host of instance %s; case %s was rejected", c.Instance.Instance, c.ID),
			}}}
		}
	}
	return op
}

// --- handlers ---

// flaky fails the configured share of calls with a 503 before the handler
// runs. Only the GCE-shaped routes are wrapped.
func (s *Server) flaky(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		fail := s.cfg.ErrorRate > 0 && s.rand() < s.cfg.ErrorRate
		s.mu.Unlock()
		if fail {
			writeError(w, http.StatusServiceUnavailable, "injected error: the mock is configured to fail a share of calls (errorRate)")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	ref := csp.InstanceRef{Project: r.PathValue("project"), Zone: r.PathValue("zone"), Instance: r.PathValue("instance")}
	var req csp.ReportRequest
	if err := decode(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := ref.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	now := s.now().UTC()
	s.advanceAll(now)
	c, exists := s.latest[ref]
	created := false
	if !exists || terminal(c.Status) {
		id := s.newID()
		c = &mock.Case{
			ID:           id,
			Instance:     ref,
			Operation:    OperationPrefix + id,
			Status:       mock.CaseOpen,
			FaultReasons: append([]csp.FaultReason(nil), req.FaultReasons...),
			OpenedAt:     now,
			UpdatedAt:    now,
		}
		s.cases = append(s.cases, c)
		s.byID[id] = c
		s.latest[ref] = c
		created = true
		// With a zero ack delay the case has already moved on.
		s.advance(c, now)
	}
	op := operationFor(c)
	id := c.ID
	s.mu.Unlock()

	if created {
		s.log.Info("case opened", "case", id, "project", ref.Project, "zone", ref.Zone, "instance", ref.Instance,
			"schedule", req.DisruptionSchedule, "reasons", req.FaultReasons)
	} else {
		s.log.Info("repeat report; returning the open case", "case", id, "instance", ref.Instance)
	}
	writeJSON(w, http.StatusOK, op)
}

func (s *Server) handleOperation(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("op")
	id, ok := strings.CutPrefix(name, OperationPrefix)

	s.mu.Lock()
	s.advanceAll(s.now().UTC())
	c := s.byID[id]
	// An operation lives in one project and zone, as on GCE.
	found := ok && c != nil && c.Instance.Project == r.PathValue("project") && c.Instance.Zone == r.PathValue("zone")
	var op csp.Operation
	if found {
		op = operationFor(c)
	}
	s.mu.Unlock()

	if !found {
		writeError(w, http.StatusNotFound, fmt.Sprintf("operation %q was not found", name))
		return
	}
	writeJSON(w, http.StatusOK, op)
}

func (s *Server) handleListCases(w http.ResponseWriter, r *http.Request) {
	status := mock.CaseStatus(r.URL.Query().Get("status"))
	if status != "" && !validStatus(status) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown status %q", status))
		return
	}

	s.mu.Lock()
	s.advanceAll(s.now().UTC())
	out := make([]mock.Case, 0, len(s.cases))
	// Newest first: walk the open order backwards, then sort by open time.
	// The sort is stable, so cases opened at the same instant keep that order.
	for i := len(s.cases) - 1; i >= 0; i-- {
		if c := s.cases[i]; status == "" || c.Status == status {
			out = append(out, cloneCase(c))
		}
	}
	s.mu.Unlock()

	sort.SliceStable(out, func(i, j int) bool { return out[i].OpenedAt.After(out[j].OpenedAt) })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request) {
	id, ok := strings.CutSuffix(r.PathValue("idAction"), ":resolve")
	if !ok || id == "" {
		writeError(w, http.StatusNotFound, "not found: the only case action is POST "+mock.ResolvePath("{id}"))
		return
	}
	var req mock.ResolveRequest
	if err := decode(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !req.Outcome.Valid() {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown outcome %q (want %s, %s or %s)",
			req.Outcome, mock.RepairedInPlace, mock.HostReplaced, mock.NoFaultFound))
		return
	}

	s.mu.Lock()
	now := s.now().UTC()
	s.advanceAll(now)
	c := s.byID[id]
	var (
		out  mock.Case
		code = http.StatusOK
	)
	switch {
	case c == nil:
		code = http.StatusNotFound
	case terminal(c.Status):
		code = http.StatusConflict
		out = cloneCase(c)
	default:
		c.Outcome = req.Outcome
		c.Status = StatusFor(req.Outcome)
		c.UpdatedAt = now
		out = cloneCase(c)
	}
	s.mu.Unlock()

	switch code {
	case http.StatusNotFound:
		writeError(w, code, fmt.Sprintf("case %q was not found", id))
	case http.StatusConflict:
		writeError(w, code, fmt.Sprintf("case %s is already %s with outcome %s", id, out.Status, out.Outcome))
	default:
		s.log.Info("case resolved by request", "case", id, "instance", out.Instance.Instance,
			"status", out.Status, "outcome", out.Outcome)
		writeJSON(w, code, out)
	}
}

func (s *Server) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	cfg := cloneConfig(s.cfg)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	var cfg mock.Config
	if err := decode(w, r, &cfg); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := ValidateConfig(cfg); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg = cloneConfig(cfg)

	s.mu.Lock()
	// Settle everything that was due under the old config first, so the new
	// delays only apply to what is still ahead.
	s.advanceAll(s.now().UTC())
	s.cfg = cfg
	out := cloneConfig(cfg)
	s.mu.Unlock()

	s.log.Info("config replaced", "ackDelaySeconds", out.AckDelaySeconds, "repairDelaySeconds", out.RepairDelaySeconds,
		"outcomeWeights", out.OutcomeWeights, "errorRate", out.ErrorRate)
	writeJSON(w, http.StatusOK, out)
}

// --- plumbing ---

// decode reads a JSON body into v, rejecting unknown fields and trailing
// data.
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	if dec.More() {
		return errors.New("invalid JSON body: data after the first value")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// errorBody is the shape of a GCE API error.
type errorBody struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, code int, msg string) {
	var b errorBody
	b.Error.Code, b.Error.Message = code, msg
	writeJSON(w, code, b)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// logRequests logs one line per request. Probes are logged at debug level.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		if rec.status == 0 {
			rec.status = http.StatusOK
		}
		level := slog.LevelInfo
		switch {
		case r.URL.Path == "/healthz" || r.URL.Path == "/readyz":
			level = slog.LevelDebug
		case rec.status >= 500:
			level = slog.LevelWarn
		}
		s.log.Log(r.Context(), level, "request", "method", r.Method, "path", r.URL.Path, "query", r.URL.RawQuery,
			"status", rec.status, "duration", time.Since(start), "remote", r.RemoteAddr)
	})
}
