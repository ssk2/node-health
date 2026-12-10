package mock

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ssk2/node-health/pkg/csp"
)

// fakeServer is the smallest server that honours the contract, registered
// with the shared route patterns so a pattern typo fails here.
func fakeServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(csp.ReportRoute, func(w http.ResponseWriter, r *http.Request) {
		var req csp.ReportRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Validate() != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(csp.Operation{
			Name:   "op-" + r.PathValue("instance"),
			Zone:   r.PathValue("zone"),
			Status: csp.OperationPending,
		})
	})
	mux.HandleFunc(csp.OperationRoute, func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("op") != "op-gpu-node-1" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(csp.Operation{Name: r.PathValue("op"), Status: csp.OperationDone})
	})
	mux.HandleFunc(CasesRoute, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]Case{{ID: "c1", Status: CaseStatus(r.URL.Query().Get("status"))}})
	})
	mux.HandleFunc(ResolveRoute, func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutSuffix(r.PathValue("idAction"), ":resolve")
		var req ResolveRequest
		if !ok || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(Case{ID: id, Status: CaseResolved, Outcome: req.Outcome})
	})
	mux.HandleFunc(GetConfigRoute, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(Config{ErrorRate: 0.25})
	})
	mux.HandleFunc(PutConfigRoute, func(w http.ResponseWriter, r *http.Request) {
		var cfg Config
		json.NewDecoder(r.Body).Decode(&cfg)
		json.NewEncoder(w).Encode(cfg)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestClient(t *testing.T) {
	ctx := context.Background()
	c := New(fakeServer(t).URL + "/")
	ref := csp.InstanceRef{Project: "p", Zone: "us-central1-a", Instance: "gpu-node-1"}
	req := csp.ReportRequest{
		DisruptionSchedule: csp.DisruptImmediate,
		FaultReasons:       []csp.FaultReason{{Behavior: csp.BehaviorUnrecoverableGPU, Description: "xid 79 x2 in 7d"}},
	}

	op, err := c.ReportHostAsFaulty(ctx, ref, req)
	if err != nil {
		t.Fatalf("ReportHostAsFaulty: %v", err)
	}
	if op.Name != "op-gpu-node-1" || op.Status != csp.OperationPending || op.Done() {
		t.Errorf("operation = %+v", op)
	}

	op, err = c.GetOperation(ctx, csp.OperationRef{Project: "p", Zone: ref.Zone, Operation: op.Name})
	if err != nil || !op.Done() || op.Failed() {
		t.Errorf("GetOperation = %+v, %v", op, err)
	}

	_, err = c.GetOperation(ctx, csp.OperationRef{Project: "p", Zone: ref.Zone, Operation: "missing"})
	if !errors.Is(err, csp.ErrNotFound) {
		t.Errorf("missing operation: want ErrNotFound, got %v", err)
	}

	cases, err := c.ListCases(ctx, CaseOpen)
	if err != nil || len(cases) != 1 || cases[0].Status != CaseOpen {
		t.Errorf("ListCases = %+v, %v", cases, err)
	}

	got, err := c.ResolveCase(ctx, "c1", HostReplaced)
	if err != nil || got.ID != "c1" || got.Outcome != HostReplaced {
		t.Errorf("ResolveCase = %+v, %v", got, err)
	}

	cfg, err := c.GetConfig(ctx)
	if err != nil || cfg.ErrorRate != 0.25 {
		t.Errorf("GetConfig = %+v, %v", cfg, err)
	}
	cfg, err = c.PutConfig(ctx, Config{OutcomeWeights: map[Outcome]int{NoFaultFound: 1}})
	if err != nil || cfg.OutcomeWeights[NoFaultFound] != 1 {
		t.Errorf("PutConfig = %+v, %v", cfg, err)
	}
}

func TestClientRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	c := New("http://127.0.0.1:0") // never dialled: validation fails first
	good := csp.ReportRequest{
		DisruptionSchedule: csp.DisruptImmediate,
		FaultReasons:       []csp.FaultReason{{Behavior: csp.BehaviorChipError}},
	}
	if _, err := c.ReportHostAsFaulty(ctx, csp.InstanceRef{Project: "p"}, good); err == nil {
		t.Error("incomplete instance ref should be rejected")
	}
	ref := csp.InstanceRef{Project: "p", Zone: "z", Instance: "i"}
	bad := []csp.ReportRequest{
		{FaultReasons: good.FaultReasons},
		{DisruptionSchedule: csp.DisruptFuture},
		{DisruptionSchedule: csp.DisruptImmediate, FaultReasons: []csp.FaultReason{{Behavior: csp.BehaviorUnspecified}}},
		{DisruptionSchedule: csp.DisruptImmediate, FaultReasons: []csp.FaultReason{{Behavior: "MELTED"}}},
	}
	for i, r := range bad {
		if _, err := c.ReportHostAsFaulty(ctx, ref, r); err == nil {
			t.Errorf("bad request %d should be rejected", i)
		}
	}
	if _, err := c.ResolveCase(ctx, "c1", "EXPLODED"); err == nil {
		t.Error("unknown outcome should be rejected")
	}
}
