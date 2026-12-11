package controller

import (
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
)

// A node update that fails must stop the pass: a repair must not start on a
// node the controller could not cordon and taint.
func TestFailedNodeUpdateStopsRepair(t *testing.T) {
	h := newHarness(t)
	m := h.healthy("gpu-0")
	fail := true
	h.kube.PrependReactor("update", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("the API server is having a moment")
		}
		return false, nil, nil
	})

	h.inject(m, "xid:63", events.Soft) // idle node: would go straight on to gpu_reset
	h.settle()
	h.wantState(m.ID, fsm.Degraded)
	h.wantNode("gpu-0", fsm.Healthy) // the update never landed
	if h.hasAction(m.ID, "gpu_reset") {
		t.Fatalf("a repair started on a node that was never marked\n%s", h.trail(m.ID))
	}

	fail = false
	h.settle()
	if !h.hasAction(m.ID, "gpu_reset") {
		t.Fatalf("the repair did not start once the node could be updated\n%s", h.trail(m.ID))
	}
}
