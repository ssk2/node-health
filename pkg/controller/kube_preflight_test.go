package controller

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ssk2/node-health/pkg/preflight"
)

// The preflight Job reaches the hardware the way node-monitor does: its pod
// is the DaemonSet's template (host mounts, security context, profile
// settings) with preflight's own command, identity and service account.
func TestPreflightJobCopiesNodeMonitorTemplate(t *testing.T) {
	h := newHarness(t)
	privileged := true
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "node-monitor", Namespace: testNamespace},
		Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			ServiceAccountName: "node-monitor",
			HostPID:            true,
			Tolerations:        []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name: "node-monitor", Image: "registry/node-monitor:dev",
				Command:         []string{"node-monitor"},
				Args:            []string{"--dedupe-window=5s"},
				SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
				Env: []corev1.EnvVar{
					{Name: "NODE_HEALTH_NVIDIA_HOST_ROOT", Value: "/host"},
					{Name: "NODE_NAME", Value: "from-the-template"},
				},
				Ports:         []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
				LivenessProbe: &corev1.Probe{},
				VolumeMounts:  []corev1.VolumeMount{{Name: "host", MountPath: "/host"}},
			}},
			Volumes: []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: "/"}}}},
		}}},
	}
	if _, err := h.kube.AppsV1().DaemonSets(testNamespace).Create(ctx, ds, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	m := h.boot("gpu-0")
	h.settle()
	job := h.preflightJob(m.ID)
	pod := job.Spec.Template.Spec
	if len(pod.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(pod.Containers))
	}
	c := pod.Containers[0]
	if c.Name != preflight.ContainerName || c.Image != h.cfg.PreflightImage {
		t.Errorf("container %q image %q, want %q and the preflight image", c.Name, c.Image, preflight.ContainerName)
	}
	if len(c.Command) != 1 || c.Command[0] != "node-preflight" || len(c.Args) != 0 {
		t.Errorf("command %v args %v, want node-preflight and no args", c.Command, c.Args)
	}
	if c.SecurityContext == nil || c.SecurityContext.Privileged == nil || !*c.SecurityContext.Privileged {
		t.Error("the security context was not copied")
	}
	if len(c.Ports) != 0 || c.LivenessProbe != nil {
		t.Error("ports and probes should be dropped")
	}
	mounted := false
	for _, vm := range c.VolumeMounts {
		mounted = mounted || (vm.Name == "host" && vm.MountPath == "/host")
	}
	if !mounted || !pod.HostPID {
		t.Errorf("host access was not copied: mounts %v, hostPID %v", c.VolumeMounts, pod.HostPID)
	}
	e := env(c)
	if e["NODE_HEALTH_NVIDIA_HOST_ROOT"] != "/host" {
		t.Errorf("profile settings were not copied: %v", e)
	}
	if e["NODE_NAME"] != "gpu-0" || e[preflight.EnvMachineID] != m.ID || e[preflight.EnvRunID] == "" {
		t.Errorf("the run's own environment did not win: %v", e)
	}
	if pod.ServiceAccountName != "node-preflight" {
		t.Errorf("service account = %q, want node-preflight", pod.ServiceAccountName)
	}
	if pod.RestartPolicy != corev1.RestartPolicyNever || pod.Affinity == nil {
		t.Error("the Job is not a one-shot pinned to the node")
	}
}
