package monitor

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ssk2/node-health/pkg/events"
)

// mirrorPodAnnotation marks a static pod's mirror object.
const mirrorPodAnnotation = "kubernetes.io/config.mirror"

// ClientKube is the Kube backed by the Kubernetes API. It needs get on
// nodes and list on pods, and nothing else.
type ClientKube struct {
	client kubernetes.Interface
}

// NewClientKube wraps a clientset.
func NewClientKube(c kubernetes.Interface) *ClientKube { return &ClientKube{client: c} }

// NewClientKubeFromEnv connects with the pod's service account, or outside
// a cluster with the default kubeconfig ($KUBECONFIG, ~/.kube/config).
func NewClientKubeFromEnv() (*ClientKube, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), nil).ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("monitor: no in-cluster config and no kubeconfig: %w", err)
		}
	}
	// Calls are made from the event loop; never let one hang it.
	cfg.Timeout = 10 * time.Second
	c, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("monitor: %w", err)
	}
	return NewClientKube(c), nil
}

func (k *ClientKube) Node(ctx context.Context, name string) (NodeInfo, error) {
	n, err := k.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return NodeInfo{}, err
	}
	return NodeInfo{UID: string(n.UID), Labels: n.Labels}, nil
}

// Workloads lists the pods bound to the node and keeps the ones that are
// work: not finished, and not owned by a DaemonSet or the node itself.
func (k *ClientKube) Workloads(ctx context.Context, nodeName string) ([]events.Workload, error) {
	pods, err := k.client.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", nodeName).String(),
	})
	if err != nil {
		return nil, err
	}
	var out []events.Workload
	for i := range pods.Items {
		p := &pods.Items[i]
		// The fake clientset ignores field selectors; filter here too.
		if p.Spec.NodeName != nodeName || !isWorkload(p) {
			continue
		}
		out = append(out, events.Workload{Namespace: p.Namespace, Pod: p.Name, Job: ownerJob(p)})
	}
	return out, nil
}

func isWorkload(p *corev1.Pod) bool {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
		return false
	}
	if _, mirror := p.Annotations[mirrorPodAnnotation]; mirror {
		return false
	}
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" || o.Kind == "Node" {
			return false
		}
	}
	return true
}

// ownerJob returns the name of the Job that owns the pod, if one does.
func ownerJob(p *corev1.Pod) string {
	for _, o := range p.OwnerReferences {
		if o.Kind == "Job" {
			return o.Name
		}
	}
	return ""
}
