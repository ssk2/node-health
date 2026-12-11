package controller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"

	"github.com/ssk2/node-health/pkg/config"
	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/nodeaction"
	"github.com/ssk2/node-health/pkg/preflight"
	"github.com/ssk2/node-health/pkg/store"
)

const (
	// AutoscalerDeletionTaint marks a node the cluster autoscaler is
	// removing.
	AutoscalerDeletionTaint = "ToBeDeletedByClusterAutoscaler"

	// annotationCordonedBy marks a cordon as the controller's, so it only
	// ever lifts its own and leaves an operator's in place.
	annotationCordonedBy = fsm.Domain + "/cordoned-by"
	// Labels and annotation the controller adds to its Jobs.
	labelStateVersion   = fsm.Domain + "/state-version"
	labelAttempt        = fsm.Domain + "/attempt"
	annotationCreatedAt = fsm.Domain + "/created-at"
)

// KubeExecutor carries out core actions against the cluster.
type KubeExecutor struct {
	kube  kubernetes.Interface
	store store.Reader
	cfg   Config
}

var _ Executor = (*KubeExecutor)(nil)

// NewKubeExecutor returns an Executor that writes to the cluster. It reads
// the store only to check node attachments.
func NewKubeExecutor(kube kubernetes.Interface, r store.Reader, cfg Config) *KubeExecutor {
	return &KubeExecutor{kube: kube, store: r, cfg: cfg.withDefaults()}
}

// CheckAttachment is the gate in front of every write to a Node. It reads
// the live Node and the node's attachment and returns the Node only if the
// attachment still names this machine and this exact Node object (name and
// UID). Otherwise the error wraps store.ErrNotAttached and the caller must
// not write.
func CheckAttachment(ctx context.Context, kube kubernetes.Interface, r store.Reader, t NodeTarget) (*corev1.Node, error) {
	if t.MachineID == "" || t.NodeName == "" {
		return nil, fmt.Errorf("controller: no node for machine %q: %w", t.MachineID, store.ErrNotAttached)
	}
	node, err := kube.CoreV1().Nodes().Get(ctx, t.NodeName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("controller: node %s is gone: %w", t.NodeName, store.ErrNotAttached)
	}
	if err != nil {
		return nil, err
	}
	if t.NodeUID != "" && string(node.UID) != t.NodeUID {
		return nil, fmt.Errorf("controller: node %s was recreated since it was read (UID %s, was %s): %w",
			t.NodeName, node.UID, t.NodeUID, store.ErrNotAttached)
	}
	att, err := r.GetAttachment(ctx, node.Name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("controller: node %s has no attachment: %w", node.Name, store.ErrNotAttached)
	}
	if err != nil {
		return nil, err
	}
	if err := att.Check(t.MachineID, node.Name, string(node.UID)); err != nil {
		return nil, err
	}
	return node, nil
}

func (k *KubeExecutor) ApplyState(ctx context.Context, t NodeTarget, e fsm.Effect) error {
	node, err := CheckAttachment(ctx, k.kube, k.store, t)
	if err != nil {
		return err
	}
	if !applyEffect(node, e) {
		return nil
	}
	// The update carries the resourceVersion just read, so it cannot land on
	// a Node that changed or was replaced in between.
	_, err = k.kube.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{})
	return err
}

// applyEffect edits node to match e and reports whether anything changed.
func applyEffect(node *corev1.Node, e fsm.Effect) bool {
	changed := false
	if node.Labels[fsm.StateLabel] != e.Label {
		if node.Labels == nil {
			node.Labels = map[string]string{}
		}
		node.Labels[fsm.StateLabel] = e.Label
		changed = true
	}
	owned := map[string]bool{}
	for _, key := range fsm.HealthTaintKeys() {
		owned[key] = true
	}
	var taints []corev1.Taint
	have := false
	for _, tt := range node.Spec.Taints {
		if !owned[tt.Key] {
			taints = append(taints, tt)
			continue
		}
		if e.Taint != nil && !have && tt.Key == e.Taint.Key && tt.Value == e.Taint.Value && string(tt.Effect) == string(e.Taint.Effect) {
			taints = append(taints, tt)
			have = true
			continue
		}
		changed = true // a health taint that does not belong to this state
	}
	if e.Taint != nil && !have {
		taints = append(taints, corev1.Taint{Key: e.Taint.Key, Value: e.Taint.Value, Effect: corev1.TaintEffect(e.Taint.Effect)})
		changed = true
	}
	node.Spec.Taints = taints
	_, ours := node.Annotations[annotationCordonedBy]
	switch {
	case e.Cordon && !node.Spec.Unschedulable:
		node.Spec.Unschedulable = true
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}
		node.Annotations[annotationCordonedBy] = "node-health-controller"
		changed = true
	case !e.Cordon && node.Spec.Unschedulable && ours:
		node.Spec.Unschedulable = false
		delete(node.Annotations, annotationCordonedBy)
		changed = true
	}
	return changed
}

// isWorkloadPod reports whether a pod counts as work on a node: not a
// DaemonSet or static pod, not finished, and not one of the controller's own
// Jobs.
func isWorkloadPod(p *corev1.Pod) bool {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return false
	}
	if _, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		return false
	}
	if _, own := p.Labels[preflight.LabelMachineID]; own {
		return false
	}
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" {
			return false
		}
	}
	return true
}

// workloadPods lists the workload pods on a node.
func workloadPods(ctx context.Context, kube kubernetes.Interface, nodeName string) ([]corev1.Pod, error) {
	list, err := kube.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", nodeName).String(),
	})
	if err != nil {
		return nil, err
	}
	var out []corev1.Pod
	for i := range list.Items {
		if p := &list.Items[i]; p.Spec.NodeName == nodeName && isWorkloadPod(p) {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (k *KubeExecutor) Drain(ctx context.Context, t NodeTarget, force bool) (int, error) {
	if _, err := CheckAttachment(ctx, k.kube, k.store, t); err != nil {
		return 0, err
	}
	pods, err := workloadPods(ctx, k.kube, t.NodeName)
	if err != nil {
		return 0, err
	}
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		if force {
			err = k.kube.CoreV1().Pods(p.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{})
		} else {
			err = k.kube.CoreV1().Pods(p.Namespace).EvictV1(ctx, &policyv1.Eviction{
				ObjectMeta: metav1.ObjectMeta{Name: p.Name, Namespace: p.Namespace},
			})
		}
		// 429 is a PodDisruptionBudget saying not yet: the pod stays and is
		// tried again on the next pass.
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsTooManyRequests(err) {
			return len(pods), err
		}
	}
	left, err := workloadPods(ctx, k.kube, t.NodeName)
	return len(left), err
}

// pinToNode makes a pod schedulable only on one node, through the scheduler,
// the way DaemonSet pods are pinned.
func pinToNode(spec *corev1.PodSpec, nodeName string) {
	spec.NodeName = ""
	spec.NodeSelector = nil
	spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchFields: []corev1.NodeSelectorRequirement{{
					Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{nodeName},
				}},
			}},
		},
	}}
}

func setEnv(c *corev1.Container, vars ...corev1.EnvVar) {
	for _, v := range vars {
		replaced := false
		for i := range c.Env {
			if c.Env[i].Name == v.Name {
				c.Env[i], replaced = v, true
			}
		}
		if !replaced {
			c.Env = append(c.Env, v)
		}
	}
}

// healthTolerations lets a Job run on a node in any health state, cordoned
// or not: preflight runs in UNTESTED and repairs run in REPAIRING.
func healthTolerations() []corev1.Toleration {
	var out []corev1.Toleration
	for _, key := range append(fsm.HealthTaintKeys(), corev1.TaintNodeUnschedulable) {
		out = append(out, corev1.Toleration{Key: key, Operator: corev1.TolerationOpExists})
	}
	return out
}

// mountHostPaths mounts each host directory read-write at the same path in
// the pod's first container, unless the pod already mounts something there.
func mountHostPaths(pod *corev1.PodSpec, paths []string) {
	c := &pod.Containers[0]
	typ := corev1.HostPathDirectoryOrCreate
	for i, p := range paths {
		mounted := false
		for _, m := range c.VolumeMounts {
			mounted = mounted || m.MountPath == p
		}
		if mounted {
			continue
		}
		name := fmt.Sprintf("node-health-host-%d", i)
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: name,
			VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: p, Type: &typ}}})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: p})
	}
}

func oneShotJob(name, namespace string, labels map[string]string, now time.Time, pod corev1.PodSpec) *batchv1.Job {
	// No retries inside the Job: a pod that restarts would reuse its run or
	// action ID. A failed Job is a failed attempt, and the controller makes
	// the next one under a new ID.
	backoff := int32(0)
	pod.RestartPolicy = corev1.RestartPolicyNever
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, Labels: labels,
			Annotations: map[string]string{annotationCreatedAt: now.UTC().Format(time.RFC3339Nano)},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoff,
			Template:     corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: pod},
		},
	}
}

func (k *KubeExecutor) StartPreflight(ctx context.Context, j PreflightJob) error {
	if k.cfg.PreflightImage == "" {
		return fmt.Errorf("controller: %s is not set, cannot run preflight", config.EnvPreflightImage)
	}
	if _, err := CheckAttachment(ctx, k.kube, k.store, j.Target); err != nil {
		return err
	}
	// Preflight needs what node-monitor needs to reach the hardware (host
	// mounts, security context, the profile's settings), so its pod is built
	// from the same template. It keeps its own service account and image.
	pod, err := k.nodePod(ctx, k.cfg.PreflightImage)
	if err != nil {
		return err
	}
	c := &pod.Containers[0]
	c.Name = preflight.ContainerName
	c.Image = k.cfg.PreflightImage
	// The image holds every binary and has no entrypoint, so name the one to run.
	c.Command = []string{"node-preflight"}
	c.Args = nil
	setEnv(c, k.cfg.JobEnv...)
	setEnv(c,
		corev1.EnvVar{Name: config.EnvProfile, Value: j.Profile},
		corev1.EnvVar{Name: config.EnvNodeName, Value: j.Target.NodeName},
		corev1.EnvVar{Name: preflight.EnvMachineID, Value: j.Target.MachineID},
		corev1.EnvVar{Name: preflight.EnvRunID, Value: j.RunID},
		corev1.EnvVar{Name: preflight.EnvTrigger, Value: string(j.Trigger)},
	)
	pod.ServiceAccountName = k.cfg.PreflightServiceAccount
	pod.Tolerations = append(pod.Tolerations, healthTolerations()...)
	mountHostPaths(&pod, k.cfg.JobHostPaths)
	pinToNode(&pod, j.Target.NodeName)
	labels := map[string]string{
		preflight.LabelRunID:     j.RunID,
		preflight.LabelMachineID: j.Target.MachineID,
		labelStateVersion:        strconv.FormatInt(j.StateVersion, 10),
		labelAttempt:             strconv.Itoa(j.Attempt),
	}
	_, err = k.kube.BatchV1().Jobs(k.cfg.Namespace).Create(ctx,
		oneShotJob(preflight.JobName(j.RunID), k.cfg.Namespace, labels, j.CreatedAt, pod), metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func jobPhase(j *batchv1.Job) (Phase, string) {
	for _, c := range j.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return PhaseSucceeded, ""
		case batchv1.JobFailed:
			return PhaseFailed, c.Message
		}
	}
	return PhaseRunning, ""
}

func (k *KubeExecutor) machineJobs(ctx context.Context, machineID string) ([]batchv1.Job, error) {
	list, err := k.kube.BatchV1().Jobs(k.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: preflight.LabelMachineID + "=" + machineID,
	})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (k *KubeExecutor) PreflightJobs(ctx context.Context, machineID string) ([]PreflightJobStatus, error) {
	jobs, err := k.machineJobs(ctx, machineID)
	if err != nil {
		return nil, err
	}
	var out []PreflightJobStatus
	for i := range jobs {
		j := &jobs[i]
		runID, ok := j.Labels[preflight.LabelRunID]
		if !ok {
			continue
		}
		s := PreflightJobStatus{RunID: runID}
		s.Attempt, _ = strconv.Atoi(j.Labels[labelAttempt])
		s.StateVersion, _ = strconv.ParseInt(j.Labels[labelStateVersion], 10, 64)
		s.CreatedAt, _ = time.Parse(time.RFC3339Nano, j.Annotations[annotationCreatedAt])
		s.Phase, _ = jobPhase(j)
		out = append(out, s)
	}
	return out, nil
}

func (k *KubeExecutor) DeleteJobs(ctx context.Context, machineID string) error {
	jobs, err := k.machineJobs(ctx, machineID)
	if err != nil {
		return err
	}
	bg := metav1.DeletePropagationBackground
	for i := range jobs {
		err := k.kube.BatchV1().Jobs(k.cfg.Namespace).Delete(ctx, jobs[i].Name, metav1.DeleteOptions{PropagationPolicy: &bg})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// nodePod builds the pod for a Job on a node (preflight or a node action)
// from the node-monitor DaemonSet's own template, so it gets the same image,
// host mounts, security context and profile and store settings without the
// controller knowing any of them. When the DaemonSet does not exist the pod
// is a bare container running fallbackImage.
func (k *KubeExecutor) nodePod(ctx context.Context, fallbackImage string) (corev1.PodSpec, error) {
	ds, err := k.kube.AppsV1().DaemonSets(k.cfg.Namespace).Get(ctx, k.cfg.NodeMonitorDaemonSet, metav1.GetOptions{})
	if err == nil && len(ds.Spec.Template.Spec.Containers) > 0 {
		pod := *ds.Spec.Template.Spec.DeepCopy()
		c := pod.Containers[0]
		c.Ports, c.LivenessProbe, c.ReadinessProbe, c.StartupProbe = nil, nil, nil, nil
		pod.Containers = []corev1.Container{c}
		return pod, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return corev1.PodSpec{}, err
	}
	if fallbackImage == "" {
		return corev1.PodSpec{}, fmt.Errorf("controller: DaemonSet %s/%s not found and no image is set (%s, %s), cannot run a Job on the node",
			k.cfg.Namespace, k.cfg.NodeMonitorDaemonSet, EnvNodeMonitorImage, config.EnvPreflightImage)
	}
	return corev1.PodSpec{Containers: []corev1.Container{{Image: fallbackImage}}}, nil
}

func (k *KubeExecutor) RunNodeAction(ctx context.Context, a NodeAction) (Outcome, error) {
	jobs := k.kube.BatchV1().Jobs(k.cfg.Namespace)
	name := nodeaction.JobName(a.ActionID)
	job, err := jobs.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := CheckAttachment(ctx, k.kube, k.store, a.Target); err != nil {
			return Outcome{}, err
		}
		pod, err := k.nodePod(ctx, k.cfg.NodeMonitorImage)
		if err != nil {
			return Outcome{}, err
		}
		c := &pod.Containers[0]
		c.Name = nodeaction.ContainerName
		c.Command = []string{"node-monitor", nodeaction.Subcommand}
		c.Args = nil
		c.TerminationMessagePath = nodeaction.TerminationMessagePath
		setEnv(c, k.cfg.JobEnv...)
		setEnv(c,
			corev1.EnvVar{Name: config.EnvProfile, Value: a.Profile},
			corev1.EnvVar{Name: config.EnvNodeName, Value: a.Target.NodeName},
			corev1.EnvVar{Name: nodeaction.EnvAction, Value: string(a.Action)},
			corev1.EnvVar{Name: nodeaction.EnvActionID, Value: a.ActionID},
			corev1.EnvVar{Name: nodeaction.EnvMachineID, Value: a.Target.MachineID},
			corev1.EnvVar{Name: nodeaction.EnvDeviceID, Value: a.DeviceID},
			// Said outright: without it the action is a dry run. In
			// dry-run mode this executor is not reached (DryRunExecutor
			// creates no Job).
			corev1.EnvVar{Name: config.EnvDryRun, Value: "false"},
		)
		pod.Tolerations = append(pod.Tolerations, healthTolerations()...)
		mountHostPaths(&pod, k.cfg.JobHostPaths)
		pinToNode(&pod, a.Target.NodeName)
		labels := map[string]string{
			nodeaction.LabelActionID:  a.ActionID,
			nodeaction.LabelMachineID: a.Target.MachineID,
		}
		_, err = jobs.Create(ctx, oneShotJob(name, k.cfg.Namespace, labels, time.Now(), pod), metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return Outcome{}, err
		}
		return Outcome{Phase: PhaseRunning}, nil
	}
	if err != nil {
		return Outcome{}, err
	}
	phase, msg := jobPhase(job)
	if phase == PhaseFailed {
		if m := k.terminationMessage(ctx, a.ActionID); m != "" {
			msg = m
		}
		if msg == "" {
			msg = "action Job failed"
		}
	}
	return Outcome{Phase: phase, Message: msg}, nil
}

// terminationMessage returns the reason a failed action wrote before it
// exited, if its pod is still there.
func (k *KubeExecutor) terminationMessage(ctx context.Context, actionID string) string {
	pods, err := k.kube.CoreV1().Pods(k.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: nodeaction.LabelActionID + "=" + actionID,
	})
	if err != nil {
		return ""
	}
	for _, p := range pods.Items {
		for _, cs := range p.Status.ContainerStatuses {
			if t := cs.State.Terminated; t != nil && t.ExitCode != 0 && t.Message != "" {
				return t.Message
			}
		}
	}
	return ""
}
