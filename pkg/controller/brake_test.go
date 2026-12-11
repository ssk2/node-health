package controller

import (
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/store"
)

// The brake's share is of the machines on a node now. Machines detached by a
// scale-down keep their rows and must not raise the limit.
func TestFleetBrakeIgnoresDetachedMachines(t *testing.T) {
	h := newHarness(t)
	var ms []store.Machine
	for _, n := range []string{"gpu-0", "gpu-1", "gpu-2", "gpu-3"} {
		ms = append(ms, h.healthy(n))
	}
	// 36 more machines that have since been scaled away. Counted, the pool
	// would be 40 and 5% of it would allow two machines.
	for i := 0; i < 36; i++ {
		name := fmt.Sprintf("gone-%d", i)
		n := h.addNode(name)
		g := h.register(name, "serial-"+name)
		if err := h.kube.CoreV1().Nodes().Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := h.store.DetachNode(ctx, g.ID, string(n.UID)); err != nil {
			t.Fatal(err)
		}
	}
	h.settle()

	for _, m := range ms[:3] {
		h.inject(m, "xid:79", events.Hard)
	}
	h.settle()
	held := 0
	for _, m := range ms[:3] {
		if h.machine(m.ID).State == fsm.Healthy {
			held++
		}
	}
	st := h.controllerState()
	if held != 2 || !st.BrakeOn() || !strings.Contains(st.BrakeReason, "of 4 machines") || !strings.Contains(st.BrakeReason, "limit 1") {
		t.Fatalf("held %d of 3; brake = %+v", held, st)
	}
}
