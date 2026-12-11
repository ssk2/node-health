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

func (h *harness) setNodeReady(name string, ready bool) {
	h.t.Helper()
	n := h.node(name)
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status, LastTransitionTime: metav1.NewTime(h.clock.Now())}}
	if _, err := h.kube.CoreV1().Nodes().UpdateStatus(ctx, n, metav1.UpdateOptions{}); err != nil {
		h.t.Fatal(err)
	}
}

// With the host Infra a reboot is the same Job in host mode: it carries the
// host allow value, learns the node it runs on from the downward API, and
// may read its Node. The machine leaves REPAIRING only when the Job has
// confirmed the restart and the Node is Ready again.
func TestHostRebootWaitsForTheJobAndTheNode(t *testing.T) {
	h := newHarness(t)
	h.cfg.NodeMonitorImage = "registry/node-health:test"
	h.newControllerWith(NewHostInfra(h.kube, h.cfg, nil))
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
	env := map[string]corev1.EnvVar{}
	for _, e := range c.Env {
		env[e.Name] = e
	}
	podNode := env[reboot.EnvPodNode].ValueFrom
	if !pod.HostPID || c.SecurityContext == nil || !*c.SecurityContext.Privileged ||
		len(c.Command) != 2 || c.Command[1] != reboot.Subcommand ||
		env[reboot.EnvAllow].Value != reboot.AllowHost || env[reboot.EnvID].Value != a.ActionID ||
		env["NODE_NAME"].Value != "gpu-0" ||
		podNode == nil || podNode.FieldRef == nil || podNode.FieldRef.FieldPath != "spec.nodeName" ||
		pod.ServiceAccountName != "node-monitor" ||
		pod.RestartPolicy != corev1.RestartPolicyOnFailure {
		t.Fatalf("reboot pod = %+v", pod)
	}

	// The host is down: the Job is still running and the Node is NotReady.
	h.setNodeReady("gpu-0", false)
	h.settle()
	h.wantState(m.ID, fsm.Repairing)

	// The Job confirms the restart before the kubelet reports Ready.
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if _, err := jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	h.wantState(m.ID, fsm.Repairing)

	h.setNodeReady("gpu-0", true)
	h.settle()
	h.wantState(m.ID, fsm.Untested) // rebooted: always re-test
}

// On a real host a recreate is recorded and nothing is deleted: the Node
// object stays, and no Job is created.
func TestHostRecreateIsRecordedOnly(t *testing.T) {
	h := newHarness(t)
	h.cfg.NodeMonitorImage = "registry/node-health:test"
	host := NewHostInfra(h.kube, h.cfg, nil)
	h.newControllerWith(host)
	m := h.healthy("gpu-0")
	uid := h.node("gpu-0").UID

	h.inject(m, "host:config_drift", events.Hard) // first rung: recreate
	h.settle()
	a := h.action(m.ID, policy.ActionRecreate)
	if a.Status != "SUCCEEDED" {
		t.Fatalf("recreate action = %+v, want it recorded as done", a)
	}
	if got := h.node("gpu-0").UID; got != uid {
		t.Fatalf("the Node object was replaced: UID %s, was %s", got, uid)
	}
	for _, j := range h.jobs(m.ID) {
		if j.Name == recreateJobName(a.ActionID) || j.Name == rebootJobName(a.ActionID) {
			t.Fatalf("a recreate on a real host created Job %s", j.Name)
		}
	}
	recs := host.Records()
	if len(recs) != 1 || recs[0].Op != "recreate" {
		t.Fatalf("dry-run records = %+v, want one recreate", recs)
	}
}

func TestNewInfra(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		kind   string
		dryRun bool
		want   string // "dry-run", "k3d", "host" or "" for an error
	}{
		{"", true, "dry-run"},
		{"", false, "dry-run"},
		{"dry-run", true, "dry-run"},
		{"dry-run", false, "dry-run"},
		{"k3d", false, "k3d"},
		{"host", false, "host"},
		// Dry-run mode wins over the kind.
		{"k3d", true, "dry-run"},
		{"host", true, "dry-run"},
		// A typo is an error, not a dry run, in either mode.
		{"gke", false, ""},
		{"gke", true, ""},
		{"Host", false, ""},
		{"true", false, ""},
	}
	for _, c := range cases {
		infra, err := NewInfra(c.kind, c.dryRun, h.kube, h.store, h.cfg, nil)
		got := ""
		switch infra.(type) {
		case *DryRunInfra:
			got = "dry-run"
		case *K3dInfra:
			got = "k3d"
		case *HostInfra:
			got = "host"
		}
		if got != c.want || (err != nil) != (c.want == "") {
			t.Errorf("NewInfra(%q, dryRun=%v) = %T, %v; want %q", c.kind, c.dryRun, infra, err, c.want)
		}
	}
}
