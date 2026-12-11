package nvidia

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/monitor"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/store"
	"github.com/ssk2/node-health/pkg/store/memstore"
)

// The profile under the real node-monitor engine: it registers the machine
// from the inventory, runs both detectors, skips the ones that are still
// stubs, and writes the events to the store.
func TestUnderNodeMonitor(t *testing.T) {
	e := newTestEnv(t)
	e.sys.Now = time.Now // the engine and the store use the real clock
	st := memstore.New()
	kube := monitor.NewFakeKube()
	kube.SetNode(testNode, "uid-1", map[string]string{profile.NodeLabel: Name})
	eng, err := monitor.New(monitor.Options{
		Profile:       Profile{Sys: e.sys},
		NodeName:      testNode,
		Store:         st,
		Kube:          kube,
		DedupeWindow:  20 * time.Millisecond,
		WriteInterval: 10 * time.Millisecond,
		TickInterval:  5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- eng.Run(cctx) }()
	waitFor(t, "registration", eng.Ready)
	waitFor(t, "both detectors to start", func() bool {
		e.kmsg.mu.Lock()
		defer e.kmsg.mu.Unlock()
		return e.kmsg.opens >= 1 && e.smi.ran("--format=csv,noheader,nounits") >= 1
	})

	machineID := eng.MachineID()
	m, err := st.GetMachine(ctx, machineID)
	if err != nil {
		t.Fatal(err)
	}
	if m.State != fsm.Untested || m.CSP != CSPGCE || m.CSPInstanceID != "4242424242424242" || m.Zone != "us-central1-a" {
		t.Errorf("machine = %+v", m)
	}

	// An Xid 63 in the kernel log, and the remap then shows as pending.
	e.kmsg.feed("4,1533,1205433481400,-;NVRM: Xid (PCI:0000:86:00): 63, pid='<unknown>', name=<unknown>, Row Remapper: New row marked for remapping, reset gpu to activate.\n")
	e.smi.edit(t, "remap", "00000000:86:00.0, 0, 0, No, No", "00000000:86:00.0, 1, 0, Yes, No")
	list := func() []string {
		evs, err := st.ListEvents(ctx, store.EventFilter{MachineID: machineID})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, ev := range evs {
			if ev.Source != events.SourceNodeMonitor || ev.NodeName != testNode {
				t.Errorf("event = %+v", ev)
			}
			out = append(out, ev.DeviceID+" "+string(ev.Signature)+" "+string(ev.Severity))
		}
		sort.Strings(out)
		return out
	}
	waitFor(t, "both events in the store", func() bool { return len(list()) >= 2 })
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the engine did not stop")
	}
	want := []string{"gpu4 gpu:row_remap_pending SOFT", "gpu4 xid:63 SOFT"}
	if got := list(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("events %v, want %v", got, want)
	}
	if n := eng.Metrics.DetectorErrors.Load(); n != 0 {
		t.Errorf("%d detector errors", n)
	}
}
