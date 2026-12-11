package controller

import (
	"context"
	"fmt"
	"log/slog"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/ssk2/node-health/pkg/nodeaction/reboot"
	"github.com/ssk2/node-health/pkg/store"
)

// Values of EnvInfra.
const (
	InfraDryRun = "dry-run"
	// InfraHost selects HostInfra.
	InfraHost = "host"
)

// HostInfra reboots a real machine, e.g. a GKE node: it runs `node-monitor
// host-reboot` in host mode as a privileged Job on the node, which asks the
// host's systemd for an orderly reboot (see pkg/nodeaction/reboot for the
// guards on the node). It uses no cloud API and needs no cloud credentials.
// The Job completes only after the machine has come back, and Reboot then
// waits for the Node to be Ready, so the preflight that follows has a
// kubelet to run on.
//
// Recreate is recorded and not run. Deleting the VM of a Spot H100 node
// risks not getting the capacity back, so on real hosts it stays a dry run.
type HostInfra struct {
	*DryRunInfra
	rebootJobs
}

var _ Infra = (*HostInfra)(nil)

// NewHostInfra returns the Infra for real hosts.
func NewHostInfra(kube kubernetes.Interface, cfg Config, log *slog.Logger) *HostInfra {
	return &HostInfra{DryRunInfra: NewDryRunInfra(log),
		rebootJobs: rebootJobs{kube: kube, cfg: cfg.withDefaults(), allow: reboot.AllowHost}}
}

func (h *HostInfra) Reboot(ctx context.Context, t InfraTarget) (bool, error) {
	done, err := h.rebootJobs.Reboot(ctx, t)
	if err != nil || !done {
		return false, err
	}
	node, err := h.kube.CoreV1().Nodes().Get(ctx, t.NodeName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, fmt.Errorf("reboot: node %s is gone after the reboot", t.NodeName)
	}
	if err != nil {
		return false, err
	}
	return nodeReady(node), nil
}

// Recreate is the dry run's: recorded, reported done, nothing deleted.
func (h *HostInfra) Recreate(ctx context.Context, t InfraTarget) (bool, error) {
	return h.DryRunInfra.Recreate(ctx, t)
}

// NewInfra returns the Infra for a value of EnvInfra. Dry-run mode overrides
// the kind: nothing below Kubernetes is touched, whatever is selected. An
// unknown kind is an error in either mode, so a typo cannot pass for a dry
// run.
func NewInfra(kind string, dryRun bool, kube kubernetes.Interface, r store.Reader, cfg Config, log *slog.Logger) (Infra, error) {
	switch kind {
	case "", InfraDryRun:
		return NewDryRunInfra(log), nil
	case InfraK3d, InfraHost:
		if dryRun {
			return NewDryRunInfra(log), nil
		}
		if kind == InfraK3d {
			return NewK3dInfra(kube, r, cfg, log), nil
		}
		return NewHostInfra(kube, cfg, log), nil
	}
	return nil, fmt.Errorf("unknown %s %q (want %s, %s or %s)", EnvInfra, kind, InfraDryRun, InfraK3d, InfraHost)
}
