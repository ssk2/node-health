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
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/nodeaction"
	"github.com/ssk2/node-health/pkg/nodeaction/reboot"
	"github.com/ssk2/node-health/pkg/store"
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
// Recreate does the same after deleting the Node object, so the restarted
// kubelet registers a fresh Node: new UID, the pool's untested taint and
// labels again. The hardware is the same, so node-monitor registers the
// same machine on the new Node. That is what deleting a VM and letting the
// instance group recreate it looks like to Kubernetes.
type K3dInfra struct {
	*DryRunInfra
	rebootJobs
	store store.Reader
}

var _ Infra = (*K3dInfra)(nil)

// NewK3dInfra returns the k3d Infra.
func NewK3dInfra(kube kubernetes.Interface, r store.Reader, cfg Config, log *slog.Logger) *K3dInfra {
	return &K3dInfra{DryRunInfra: NewDryRunInfra(log), store: r,
		rebootJobs: rebootJobs{kube: kube, cfg: cfg.withDefaults(), allow: reboot.AllowK3d}}
}

// Reboot restarts the node's container and is done when it is back.
func (k *K3dInfra) Reboot(ctx context.Context, t InfraTarget) (bool, error) {
	return k.rebootJobs.Reboot(ctx, t)
}

// rebootJobs runs `node-monitor host-reboot` Jobs on nodes, in one of the
// command's two modes (reboot.AllowK3d or reboot.AllowHost). The mode is
// fixed when the Infra is built and passed to the command, which refuses
// unless its own guards for that mode pass on the node.
type rebootJobs struct {
	kube  kubernetes.Interface
	cfg   Config
	allow string
}

// rebootJobName is the Job for one reboot action.
func rebootJobName(actionID string) string { return "reboot-" + actionID }

// Reboot starts the reboot Job for the action, or reports how the one
// already started is doing. Done means the Job saw the node come back.
func (k *rebootJobs) Reboot(ctx context.Context, t InfraTarget) (bool, error) {
	if k.cfg.NodeMonitorImage == "" {
		return false, fmt.Errorf("controller: %s is not set, cannot reboot a node", EnvNodeMonitorImage)
	}
	jobs := k.kube.BatchV1().Jobs(k.cfg.Namespace)
	job, err := jobs.Get(ctx, rebootJobName(t.ActionID), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = jobs.Create(ctx, k.rebootJob(rebootJobName(t.ActionID), t), metav1.CreateOptions{})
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

// recreateJobName is the Job for one recreate action.
func recreateJobName(actionID string) string { return "recreate-" + actionID }

// annotationOldNodeUID on a recreate Job is the UID of the Node to replace.
const annotationOldNodeUID = fsm.Domain + "/old-node-uid"

// Recreate runs in three steps, each safe to repeat:
//
//  1. Start the reboot Job, told to wait until the Node object is gone.
//  2. Once its pod is running, delete the Node object. The pod sees that
//     and restarts the node, and the kubelet registers a new Node.
//  3. Done when the Job has confirmed the restart, a Node with a new UID is
//     Ready, and node-monitor has attached the machine to it.
func (k *K3dInfra) Recreate(ctx context.Context, t InfraTarget) (bool, error) {
	if k.cfg.NodeMonitorImage == "" {
		return false, fmt.Errorf("controller: %s is not set, cannot recreate a node", EnvNodeMonitorImage)
	}
	jobs := k.kube.BatchV1().Jobs(k.cfg.Namespace)
	name := recreateJobName(t.ActionID)
	job, err := jobs.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if t.NodeUID == "" {
			return false, errors.New("recreate: the node is already gone and no recreate was started for it")
		}
		j := k.rebootJob(name, t)
		j.Annotations[annotationOldNodeUID] = t.NodeUID
		c := &j.Spec.Template.Spec.Containers[0]
		c.Env = append(c.Env, corev1.EnvVar{Name: reboot.EnvWaitNodeUID, Value: t.NodeUID})
		// The pod reads its own Node to see it go; node-monitor's service
		// account may do exactly that and nothing more.
		j.Spec.Template.Spec.ServiceAccountName = k.cfg.NodeMonitorDaemonSet
		_, err = jobs.Create(ctx, j, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return false, err
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	phase, msg := jobPhase(job)
	if phase == PhaseFailed {
		if msg == "" {
			msg = "recreate Job failed"
		}
		return false, errors.New(msg)
	}
	oldUID := job.Annotations[annotationOldNodeUID]

	node, err := k.kube.CoreV1().Nodes().Get(ctx, t.NodeName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil // deleted; waiting for the kubelet to register again
	}
	if err != nil {
		return false, err
	}
	if string(node.UID) == oldUID {
		if phase == PhaseSucceeded {
			return false, errors.New("recreate: the node restarted but its Node object was never replaced")
		}
		running, err := k.jobPodRunning(ctx, name)
		if err != nil || !running {
			return false, err
		}
		// Only this exact Node object: never one that replaced it meanwhile.
		err = k.kube.CoreV1().Nodes().Delete(ctx, node.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &node.UID}})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return false, err
		}
		return false, nil
	}
	// A new Node object. Finished once the restart is confirmed, the node is
	// Ready and the machine is attached to it.
	if phase != PhaseSucceeded || !nodeReady(node) {
		return false, nil
	}
	att, err := k.store.GetAttachment(ctx, node.Name)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return att.MachineID == t.MachineID && att.NodeUID == string(node.UID), nil
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// jobPodRunning reports whether the Job has a pod whose container started.
func (k *K3dInfra) jobPodRunning(ctx context.Context, jobName string) (bool, error) {
	pods, err := k.kube.CoreV1().Pods(k.cfg.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + jobName})
	if err != nil {
		return false, err
	}
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodRunning {
			return true, nil
		}
	}
	return false, nil
}

func (k *rebootJobs) rebootJob(name string, t InfraTarget) *batchv1.Job {
	privileged := true
	dir, hostRun := corev1.HostPathDirectoryOrCreate, corev1.HostPathDirectory
	pod := corev1.PodSpec{
		// The node's PID namespace, so what restarts is the node (a k3d
		// node's container, or the real host) and not this pod.
		HostPID: true,
		Containers: []corev1.Container{{
			Name:    nodeaction.ContainerName,
			Image:   k.cfg.NodeMonitorImage,
			Command: []string{"node-monitor", reboot.Subcommand},
			Env: []corev1.EnvVar{
				{Name: config.EnvNodeName, Value: t.NodeName},
				{Name: reboot.EnvID, Value: t.ActionID},
				{Name: reboot.EnvAllow, Value: k.allow},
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
	if k.allow == reboot.AllowHost {
		// The command compares the node it is on with the node it was told
		// to reboot, and reads that Node's labels: node-monitor's service
		// account may read Nodes and change nothing.
		c := &pod.Containers[0]
		c.Env = append(c.Env, corev1.EnvVar{Name: reboot.EnvPodNode,
			ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"}}})
		pod.ServiceAccountName = k.cfg.NodeMonitorDaemonSet
	}
	pinToNode(&pod, t.NodeName)
	labels := map[string]string{
		nodeaction.LabelActionID:  t.ActionID,
		nodeaction.LabelMachineID: t.MachineID,
	}
	job := oneShotJob(name, k.cfg.Namespace, labels, time.Now(), pod)
	// Unlike the other Jobs this one must run twice: the first run is killed
	// by the reboot it asks for, and the second confirms it. Kubernetes
	// restarts the container in place once the node is back.
	job.Spec.Template.Spec.RestartPolicy = corev1.RestartPolicyOnFailure
	retries := int32(4)
	job.Spec.BackoffLimit = &retries
	return job
}
