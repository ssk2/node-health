// Package mock is the csp.Client for cmd/csp-mock, plus the mock-only
// endpoints the dashboard and demo use (cases, forced outcomes, config).
// The types here are the wire contract between this client and the csp-mock
// server.
package mock

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/csp"
)

// Name is the provider name for the mock.
const Name = "mock"

// Mock-only paths and ServeMux route patterns.
const (
	CasesPath  = "/mock/v1/cases"
	ConfigPath = "/mock/v1/config"

	CasesRoute     = "GET /mock/v1/cases"
	ResolveRoute   = "POST /mock/v1/cases/{idAction}" // {id}:resolve
	GetConfigRoute = "GET /mock/v1/config"
	PutConfigRoute = "PUT /mock/v1/config"
)

// ResolvePath is the URL path that forces an outcome on a case.
func ResolvePath(caseID string) string { return CasesPath + "/" + caseID + ":resolve" }

// Outcome is how the mock ends a case.
type Outcome string

const (
	// RepairedInPlace: the same host and GPU serials come back.
	RepairedInPlace Outcome = "REPAIRED_IN_PLACE"
	// HostReplaced: the VM returns on a host with new serials.
	HostReplaced Outcome = "HOST_REPLACED"
	// NoFaultFound: the provider rejects the case.
	NoFaultFound Outcome = "NO_FAULT_FOUND"
)

// Valid reports whether o is a known outcome.
func (o Outcome) Valid() bool {
	return o == RepairedInPlace || o == HostReplaced || o == NoFaultFound
}

// CaseStatus matches CspCases.status.
type CaseStatus string

const (
	CaseOpen         CaseStatus = "OPEN"
	CaseAcknowledged CaseStatus = "ACKNOWLEDGED"
	CaseInRepair     CaseStatus = "IN_REPAIR"
	CaseResolved     CaseStatus = "RESOLVED"
	CaseRejected     CaseStatus = "REJECTED"
)

// Case is a repair case as the mock tracks it.
type Case struct {
	ID           string            `json:"id"`
	Instance     csp.InstanceRef   `json:"instance"`
	Operation    string            `json:"operation"`
	Status       CaseStatus        `json:"status"`
	FaultReasons []csp.FaultReason `json:"faultReasons"`
	Outcome      Outcome           `json:"outcome,omitempty"`
	OpenedAt     time.Time         `json:"openedAt"`
	UpdatedAt    time.Time         `json:"updatedAt"`
}

// ResolveRequest is the body of POST /mock/v1/cases/{id}:resolve.
type ResolveRequest struct {
	Outcome Outcome `json:"outcome"`
}

// Config tunes the mock: delays, outcome mix and error rate.
type Config struct {
	// AckDelaySeconds and RepairDelaySeconds set how long a case sits in
	// OPEN and IN_REPAIR before it moves on by itself.
	AckDelaySeconds    float64 `json:"ackDelaySeconds"`
	RepairDelaySeconds float64 `json:"repairDelaySeconds"`
	// OutcomeWeights is the weighted mix of automatic outcomes.
	OutcomeWeights map[Outcome]int `json:"outcomeWeights"`
	// ErrorRate is the share of API calls (0 to 1) that fail with a 5xx.
	ErrorRate float64 `json:"errorRate"`
}

// Client talks to csp-mock over HTTP. The two csp.Client calls use the GCE
// paths, so pointing BaseURL at the real API is the path to a gcp client.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

var _ csp.Client = (*Client)(nil)

// New returns a client for the csp-mock at baseURL (e.g. http://csp-mock:8080).
func New(baseURL string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// Name implements csp.Client.
func (c *Client) Name() string { return Name }

// ReportHostAsFaulty implements csp.Client.
func (c *Client) ReportHostAsFaulty(ctx context.Context, ref csp.InstanceRef, req csp.ReportRequest) (csp.Operation, error) {
	var op csp.Operation
	if err := ref.Validate(); err != nil {
		return op, err
	}
	if err := req.Validate(); err != nil {
		return op, err
	}
	return op, c.do(ctx, http.MethodPost, csp.ReportPath(ref), nil, req, &op)
}

// GetOperation implements csp.Client.
func (c *Client) GetOperation(ctx context.Context, ref csp.OperationRef) (csp.Operation, error) {
	var op csp.Operation
	return op, c.do(ctx, http.MethodGet, csp.OperationPath(ref), nil, nil, &op)
}

// ListCases returns the mock's cases, filtered by status when it is set.
func (c *Client) ListCases(ctx context.Context, status CaseStatus) ([]Case, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", string(status))
	}
	var out []Case
	return out, c.do(ctx, http.MethodGet, CasesPath, q, nil, &out)
}

// ResolveCase forces an outcome on a case.
func (c *Client) ResolveCase(ctx context.Context, caseID string, outcome Outcome) (Case, error) {
	var out Case
	if !outcome.Valid() {
		return out, fmt.Errorf("mock: unknown outcome %q", outcome)
	}
	return out, c.do(ctx, http.MethodPost, ResolvePath(caseID), nil, ResolveRequest{Outcome: outcome}, &out)
}

// GetConfig reads the mock's config.
func (c *Client) GetConfig(ctx context.Context) (Config, error) {
	var out Config
	return out, c.do(ctx, http.MethodGet, ConfigPath, nil, nil, &out)
}

// PutConfig replaces the mock's config.
func (c *Client) PutConfig(ctx context.Context, cfg Config) (Config, error) {
	var out Config
	return out, c.do(ctx, http.MethodPut, ConfigPath, nil, cfg, &out)
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	u := c.BaseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("mock: %s %s: %w", method, path, csp.ErrNotFound)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("mock: %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
