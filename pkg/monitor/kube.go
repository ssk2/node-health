package monitor

import (
	"context"
	"fmt"
	"sync"

	"github.com/ssk2/node-health/pkg/events"
)

// ZoneLabel is the well-known node label node-monitor reads the zone from
// when the profile's inventory does not give one.
const ZoneLabel = "topology.kubernetes.io/zone"

// NodeInfo is what node-monitor needs to know about its Node object.
type NodeInfo struct {
	// UID changes when the Node object is recreated under the same name.
	UID    string
	Labels map[string]string
}

// Kube is node-monitor's view of Kubernetes. It is read-only on purpose:
// node-monitor never taints, labels or cordons.
type Kube interface {
	// Node returns the Node object's UID and labels.
	Node(ctx context.Context, name string) (NodeInfo, error)
	// Workloads returns the pods running on the node that are not part of
	// the node's own plumbing (DaemonSet and static pods), for
	// events.Event.Workloads.
	Workloads(ctx context.Context, nodeName string) ([]events.Workload, error)
}

// FakeKube is a Kube for tests.
type FakeKube struct {
	mu    sync.Mutex
	nodes map[string]NodeInfo
	pods  map[string][]events.Workload
	err   error
	// counts of calls, for tests of caching
	nodeCalls, workloadCalls int
}

// NewFakeKube returns an empty cluster.
func NewFakeKube() *FakeKube {
	return &FakeKube{nodes: map[string]NodeInfo{}, pods: map[string][]events.Workload{}}
}

// SetNode adds or replaces a Node object.
func (f *FakeKube) SetNode(name, uid string, labels map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodes[name] = NodeInfo{UID: uid, Labels: labels}
}

// SetWorkloads sets the pods on a node.
func (f *FakeKube) SetWorkloads(nodeName string, w ...events.Workload) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pods[nodeName] = w
}

// SetError makes every call fail with err until it is set to nil.
func (f *FakeKube) SetError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// Calls returns how many Node and Workloads calls were made.
func (f *FakeKube) Calls() (node, workloads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.nodeCalls, f.workloadCalls
}

func (f *FakeKube) Node(_ context.Context, name string) (NodeInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodeCalls++
	if f.err != nil {
		return NodeInfo{}, f.err
	}
	n, ok := f.nodes[name]
	if !ok {
		return NodeInfo{}, fmt.Errorf("monitor: node %q not found", name)
	}
	return n, nil
}

func (f *FakeKube) Workloads(_ context.Context, nodeName string) ([]events.Workload, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.workloadCalls++
	if f.err != nil {
		return nil, f.err
	}
	return append([]events.Workload(nil), f.pods[nodeName]...), nil
}
