package controller

import (
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/nodeaction/reboot"
	"github.com/ssk2/node-health/pkg/policy"
)

// With the k3d Infra a reboot is a Job on the node, and the machine stays in
// REPAIRING until that Job reports the node came back.
func TestK3dRebootWaitsForTheJob(t *testing.T) {
	h := newHarness(t)
	h.cfg.NodeMonitorImage = "registry/node-health:test"
	k3d := NewK3dInfra(h.kube, h.store, h.cfg, nil)
	h.newControllerWith(k3d)
	m := h.healthy("gpu-0")

	h.inject(m, "xid:79", events.Hard)
	h.settle()
	h.wantState(m.ID, fsm.Repairing)
	a := h.action(m.ID, policy.ActionReboot)

	jobs := h.kube.BatchV1().Jobs(h.cfg.Namespace)
	job, err := jobs.Get(ctx, rebootJobName(a.ActionID), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("no reboot Job: %v", err)
	}
	pod := job.Spec.Template.Spec
	c := pod.Containers[0]
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	if !pod.HostPID || c.SecurityContext == nil || !*c.SecurityContext.Privileged ||
		len(c.Command) != 2 || c.Command[1] != reboot.Subcommand ||
		env[reboot.EnvAllow] != reboot.AllowK3d || env[reboot.EnvID] != a.ActionID || env["NODE_NAME"] != "gpu-0" ||
		pod.RestartPolicy != corev1.RestartPolicyOnFailure {
		t.Fatalf("reboot pod = %+v", pod)
	}

	// Still running: nothing moves, and no second Job appears.
	h.settle()
	h.wantState(m.ID, fsm.Repairing)

	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if _, err := jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.wantState(m.ID, fsm.Untested) // rebooted: always re-test
}

// A reboot Job that fails sends the machine back to QUARANTINED.
func TestK3dRebootFailure(t *testing.T) {
	h := newHarness(t)
	h.cfg.NodeMonitorImage = "registry/node-health:test"
	h.newControllerWith(NewK3dInfra(h.kube, h.store, h.cfg, nil))
	m := h.healthy("gpu-0")
	h.inject(m, "xid:79", events.Hard)
	h.settle()
	a := h.action(m.ID, policy.ActionReboot)

	jobs := h.kube.BatchV1().Jobs(h.cfg.Namespace)
	job, err := jobs.Get(ctx, rebootJobName(a.ActionID), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Message: "refused"}}
	if _, err := jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if got := h.action(m.ID, policy.ActionReboot); got.ActionID == a.ActionID && got.Status == "SUCCEEDED" {
		t.Fatalf("the failed reboot was recorded as a success: %+v", got)
	}
	if st := h.machine(m.ID).State; st == fsm.Untested || st == fsm.Healthy {
		t.Fatalf("machine is %s after a failed reboot\n%s", st, h.trail(m.ID))
	}
}
