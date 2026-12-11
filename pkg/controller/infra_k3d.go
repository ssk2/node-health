package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/nodeaction"
	"github.com/ssk2/node-health/pkg/nodeaction/reboot"
)

// InfraK3d is the value of EnvInfra that selects K3dInfra.
const InfraK3d = "k3d"

// K3dInfra reboots a k3d node for real: it runs `node-monitor host-reboot`
// as a privileged Job on the node, which restarts the node's container (see
// pkg/nodeaction/reboot). The Job completes only after the node has come
// back, so "done" means the reboot happened, not that it was asked for.
//
// It is for the k3d test bed only. The command refuses to act on anything
// that is not a k3d node, and the controller only uses K3dInfra when it is
// selected and dry-run is off.
//
// Recreate is still recorded and not performed.
type K3dInfra struct {
	*DryRunInfra
	kube kubernetes.Interface
	cfg  Config
}

var _ Infra = (*K3dInfra)(nil)

// NewK3dInfra returns the k3d Infra.
func NewK3dInfra(kube kubernetes.Interface, cfg Config, log *slog.Logger) *K3dInfra {
	return &K3dInfra{DryRunInfra: NewDryRunInfra(log), kube: kube, cfg: cfg.withDefaults()}
}

// rebootJobName is the Job for one reboot action.
func rebootJobName(actionID string) string { return "reboot-" + actionID }

func (k *K3dInfra) Reboot(ctx context.Context, t InfraTarget) (bool, error) {
	if k.cfg.NodeMonitorImage == "" {
		return false, fmt.Errorf("controller: %s is not set, cannot reboot a node", EnvNodeMonitorImage)
	}
	jobs := k.kube.BatchV1().Jobs(k.cfg.Namespace)
	job, err := jobs.Get(ctx, rebootJobName(t.ActionID), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = jobs.Create(ctx, k.rebootJob(t), metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return false, err
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch phase, msg := jobPhase(job); phase {
	case PhaseSucceeded:
		return true, nil
	case PhaseFailed:
		if msg == "" {
			msg = "reboot Job failed"
		}
		return false, errors.New(msg)
	}
	return false, nil
}

func (k *K3dInfra) rebootJob(t InfraTarget) *batchv1.Job {
	privileged := true
	dir, hostRun := corev1.HostPathDirectoryOrCreate, corev1.HostPathDirectory
	pod := corev1.PodSpec{
		// The node's PID namespace, so the kernel restarts the node's
		// container and not this pod's.
		HostPID: true,
		Containers: []corev1.Container{{
			Name:    nodeaction.ContainerName,
			Image:   k.cfg.NodeMonitorImage,
			Command: []string{"node-monitor", reboot.Subcommand},
			Env: []corev1.EnvVar{
				{Name: config.EnvNodeName, Value: t.NodeName},
				{Name: reboot.EnvID, Value: t.ActionID},
				{Name: reboot.EnvAllow, Value: reboot.AllowK3d},
			},
			SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "state", MountPath: reboot.StateDir},
				{Name: "run", MountPath: reboot.VolatileDir},
			},
		}},
		Volumes: []corev1.Volume{
			{Name: "state", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: reboot.StateDir, Type: &dir}}},
			{Name: "run", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/run", Type: &hostRun}}},
		},
		// Stay on the node through the restart, whatever taints it has.
		Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
	}
	pinToNode(&pod, t.NodeName)
	labels := map[string]string{
		nodeaction.LabelActionID:  t.ActionID,
		nodeaction.LabelMachineID: t.MachineID,
	}
	job := oneShotJob(rebootJobName(t.ActionID), k.cfg.Namespace, labels, time.Now(), pod)
	// Unlike the other Jobs this one must run twice: the first run is killed
	// by the reboot it asks for, and the second confirms it. Kubernetes
	// restarts the container in place once the node is back.
	job.Spec.Template.Spec.RestartPolicy = corev1.RestartPolicyOnFailure
	retries := int32(4)
	job.Spec.BackoffLimit = &retries
	return job
}
