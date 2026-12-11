package controller

import (
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/nodeaction"
	"github.com/ssk2/node-health/pkg/nodeaction/reboot"
	"github.com/ssk2/node-health/pkg/policy"
)

// A recreate replaces the Node object: the Job waits for the old Node to be
// deleted, the controller deletes it once the Job's pod is running, and the
// action is done only when the same machine is attached to a new, Ready
// Node. The machine is never detached or treated as faulty in between.
func TestK3dRecreateReplacesTheNode(t *testing.T) {
	h := newHarness(t)
	h.cfg.NodeMonitorImage = "registry/node-health:test"
	h.newControllerWith(NewK3dInfra(h.kube, h.store, h.cfg, nil))
	m := h.healthy("gpu-0")
	oldUID := string(h.node("gpu-0").UID)

	h.inject(m, "host:config_drift", events.Hard) // first rung: recreate
	h.settle()
	h.wantState(m.ID, fsm.Repairing)
	a := h.action(m.ID, policy.ActionRecreate)

	jobs := h.kube.BatchV1().Jobs(h.cfg.Namespace)
	job, err := jobs.Get(ctx, recreateJobName(a.ActionID), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("no recreate Job: %v", err)
	}
	env := map[string]string{}
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env[reboot.EnvWaitNodeUID] != oldUID || job.Annotations[annotationOldNodeUID] != oldUID {
		t.Fatalf("the Job does not wait for node %s: env %v, annotations %v", oldUID, env, job.Annotations)
	}

	// No pod running yet: the Node must not be deleted, or the pod could
	// never start on it.
	h.settle()
	if string(h.node("gpu-0").UID) != oldUID {
		t.Fatal("the Node was deleted before the Job's pod was running")
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "recreate-pod", Namespace: h.cfg.Namespace, Labels: map[string]string{"job-name": job.Name, nodeaction.LabelMachineID: m.ID}},
		Spec:       corev1.PodSpec{NodeName: "gpu-0"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if _, err := h.kube.CoreV1().Pods(h.cfg.Namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if _, err := h.kube.CoreV1().Nodes().Get(ctx, "gpu-0", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the old Node is still there: %v", err)
	}
	// The Node is gone by the controller's own hand: not a fault, no detach.
	h.settle()
	h.wantState(m.ID, fsm.Repairing)
	if att, err := h.store.GetAttachment(ctx, "gpu-0"); err != nil || att.MachineID != m.ID {
		t.Fatalf("the machine was detached during its own recreate: %+v, %v", att, err)
	}

	// The node restarts: the Job confirms, the kubelet registers a new Node.
	job, _ = jobs.Get(ctx, job.Name, metav1.GetOptions{})
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if _, err := jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.addNode("gpu-0")
	h.settle()
	h.wantState(m.ID, fsm.Repairing) // node-monitor has not registered on the new Node yet

	h.register("gpu-0", "serial-gpu-0") // same hardware, new Node UID
	h.settle()
	got := h.wantState(m.ID, fsm.Untested)
	if got.ID != m.ID {
		t.Fatal("a different machine")
	}
	if a := h.action(m.ID, policy.ActionRecreate); a.Status != "SUCCEEDED" {
		t.Fatalf("recreate = %+v", a)
	}
	if uid := string(h.node("gpu-0").UID); uid == oldUID {
		t.Fatal("still the old Node")
	}
}
