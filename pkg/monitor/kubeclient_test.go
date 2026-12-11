package monitor

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/ssk2/node-health/pkg/events"
)

func pod(ns, name, node string, phase corev1.PodPhase, ownerKind, ownerName string) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Phase: phase},
	}
	if ownerKind != "" {
		p.OwnerReferences = []metav1.OwnerReference{{Kind: ownerKind, Name: ownerName}}
	}
	return p
}

func TestClientKube(t *testing.T) {
	static := pod("kube-system", "kube-proxy-agent-0", "agent-0", corev1.PodRunning, "", "")
	static.Annotations = map[string]string{mirrorPodAnnotation: "abc"}
	objs := []runtime.Object{
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: "agent-0", UID: "0b6d3c1e-uid", Labels: map[string]string{ZoneLabel: "zone-a"},
		}},
		pod("training", "llm-0", "agent-0", corev1.PodRunning, "Job", "llm"),
		pod("training", "notebook", "agent-0", corev1.PodRunning, "", ""),
		pod("training", "pending", "agent-0", corev1.PodPending, "ReplicaSet", "web-5d9"),
		pod("training", "done", "agent-0", corev1.PodSucceeded, "Job", "old"),
		pod("training", "crashed", "agent-0", corev1.PodFailed, "Job", "old"),
		pod("node-health", "node-monitor-x", "agent-0", corev1.PodRunning, "DaemonSet", "node-monitor"),
		pod("training", "llm-1", "agent-1", corev1.PodRunning, "Job", "llm"),
		static,
	}
	k := NewClientKube(k8sfake.NewClientset(objs...))
	ctx := context.Background()

	n, err := k.Node(ctx, "agent-0")
	if err != nil {
		t.Fatal(err)
	}
	if n.UID != "0b6d3c1e-uid" || n.Labels[ZoneLabel] != "zone-a" {
		t.Errorf("node = %+v", n)
	}
	if _, err := k.Node(ctx, "agent-9"); err == nil {
		t.Error("a missing node should be an error")
	}

	got, err := k.Workloads(ctx, "agent-0")
	if err != nil {
		t.Fatal(err)
	}
	want := []events.Workload{
		{Namespace: "training", Pod: "llm-0", Job: "llm"},
		{Namespace: "training", Pod: "notebook"},
		{Namespace: "training", Pod: "pending"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("workloads = %+v, want %+v", got, want)
	}
	if got, err := k.Workloads(ctx, "agent-7"); err != nil || len(got) != 0 {
		t.Errorf("workloads on an empty node = %+v, %v", got, err)
	}
}
