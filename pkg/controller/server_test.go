package controller

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestHandler(t *testing.T) {
	ready := false
	h := Handler(func() bool { return ready })
	get := func(path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}
	if get("/healthz") != 200 || get("/readyz") != 503 {
		t.Fatal("want healthz 200 and readyz 503 before ready")
	}
	ready = true
	if get("/readyz") != 200 {
		t.Fatal("want readyz 200 once ready")
	}
	if get("/machines") != 404 {
		t.Fatal("there is no other API in this step")
	}
}

// Leader election against the fake clientset: the function runs once the
// Lease is held, with this replica recorded as the holder.
func TestRunWithLeaderElection(t *testing.T) {
	kube := fake.NewClientset()
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	led := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- RunWithLeaderElection(cctx, kube, testNamespace, "controller-0", slog.New(slog.DiscardHandler), func(ctx context.Context) {
			close(led)
			<-ctx.Done()
		})
	}()
	select {
	case <-led:
	case <-time.After(10 * time.Second):
		t.Fatal("never became leader")
	}
	lease, err := kube.CoordinationV1().Leases(testNamespace).Get(ctx, LeaseName, metav1.GetOptions{})
	if err != nil || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "controller-0" {
		t.Fatalf("lease = %+v, err %v", lease, err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("did not stop when cancelled")
	}
}
