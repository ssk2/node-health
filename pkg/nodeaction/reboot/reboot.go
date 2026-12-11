// Package reboot restarts a node from a Job running on it, and reports
// afterwards that the restart really happened.
//
// It has two modes, and Run refuses unless the caller names one and every
// guard of that mode passes (Guard):
//
//   - k3d (AllowK3d). A k3d node is a Docker container whose restart policy
//     brings it straight back, so asking the kernel to reboot from a
//     privileged pod in the node's PID namespace restarts that one
//     container: kubelet, containerd and every pod on the node go down and
//     come back, which is what a reboot looks like to Kubernetes.
//   - host (AllowHost). A real machine, e.g. a GKE node. The pod shares the
//     host's PID namespace, so it asks the host's systemd for an orderly
//     reboot of the whole machine. It needs no cloud credentials.
//
// The Job runs the command twice. The first run leaves two markers and asks
// for the reboot, which kills it. Kubernetes restarts the pod's container
// once the node is back, and the second run sees that the marker on tmpfs
// is gone while the one on disk survived: the node went down in between.
// That run exits 0 and the Job completes.
package reboot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/fsm"
	"github.com/ssk2/node-health/pkg/profile"
)

// Subcommand of the node-monitor binary that runs Run.
const Subcommand = "host-reboot"

// Environment of the reboot container.
const (
	// EnvID names this reboot: the RepairActions action ID.
	EnvID = "NODE_HEALTH_REBOOT_ID"
	// EnvAllow must be AllowK3d or AllowHost, or nothing is rebooted. There
	// is no default: the controller sets it from its own explicit setting.
	EnvAllow  = "NODE_HEALTH_ALLOW_REBOOT"
	AllowK3d  = "k3d"
	AllowHost = "host"
	// EnvPodNode is the node the reboot pod really runs on, from the
	// downward API (spec.nodeName). In host mode it must equal the node the
	// controller asked to reboot.
	EnvPodNode = "NODE_HEALTH_REBOOT_POD_NODE"
	// EnvWaitNodeUID makes the command wait, before rebooting, until the
	// Node object with this UID is gone. A recreate sets it: the controller
	// deletes the Node, and the restart then registers a fresh one. The
	// kubelet does not register again by itself, so the order matters.
	EnvWaitNodeUID = "NODE_HEALTH_REBOOT_WAIT_NODE_UID"
)

// Paths inside the reboot container.
const (
	// StateDir is a host directory that survives the restart.
	StateDir = "/var/lib/node-health/reboot"
	// VolatileDir is the host's /run: tmpfs, emptied by the restart.
	VolatileDir = "/host/run"
	// ContainerMarker exists in the root of a Docker container. Seen through
	// PID 1 of the node, it shows the node is a container, not a real host.
	ContainerMarker = "/proc/1/root/.dockerenv"
	// NodePrefix is how k3d names its nodes.
	NodePrefix = "k3d-"
	// HostRoot is the host's root filesystem as a pod in the host's PID
	// namespace sees it. The host's systemctl is run chrooted into it.
	HostRoot = "/proc/1/root"
)

// Waits for the kill after the restart was asked for. An orderly shutdown
// first gives the kubelet its graceful shutdown period.
const (
	waitK3d  = 30 * time.Second
	waitHost = 5 * time.Minute
)

// ErrRefused means a guard failed and nothing was touched.
var ErrRefused = errors.New("reboot: refused")

// Options are Run's inputs. Tests point the paths at a temp directory and
// replace Reboot.
type Options struct {
	ID       string
	NodeName string
	Allow    string
	// PodNode is the node this process runs on (EnvPodNode). Host mode only.
	PodNode string
	// NodeLabels reads the labels of the Node object NodeName. Host mode
	// only, and required there.
	NodeLabels func() (map[string]string, error)

	StateDir        string
	VolatileDir     string
	ContainerMarker string

	// BeforeReboot, if set, runs after the markers are written and before
	// the kernel is asked. If it fails nothing is rebooted.
	BeforeReboot func() error
	// Reboot asks the kernel to restart. It does not return if it works.
	Reboot func() error
	// Wait is how long to wait to be killed after Reboot returns.
	Wait time.Duration
	// Sleep is time.Sleep, replaceable in tests.
	Sleep func(time.Duration)
}

// Guard reports why this node must not be rebooted, or nil. It reads only
// the options and the local filesystem.
//
// k3d: the caller opted in for k3d, the node is named like a k3d node, and
// the node's PID 1 runs inside a Docker container.
//
// host: the caller opted in for a real host, named the node, and this pod
// runs on that very node; the node is not a k3d container (that is the
// other mode); and there is a way to read the Node object, which Run checks
// just before it reboots (guardLive).
func Guard(o Options) error {
	switch o.Allow {
	case AllowK3d:
		if !strings.HasPrefix(o.NodeName, NodePrefix) {
			return fmt.Errorf("%w: node %q is not a k3d node", ErrRefused, o.NodeName)
		}
		if _, err := os.Stat(o.ContainerMarker); err != nil {
			return fmt.Errorf("%w: the node is not a Docker container (%s: %v)", ErrRefused, o.ContainerMarker, err)
		}
		return nil
	case AllowHost:
		if o.NodeName == "" {
			return fmt.Errorf("%w: no node named", ErrRefused)
		}
		if o.PodNode != o.NodeName {
			return fmt.Errorf("%w: asked to reboot node %q, but this pod runs on %q (%s)", ErrRefused, o.NodeName, o.PodNode, EnvPodNode)
		}
		if strings.HasPrefix(o.NodeName, NodePrefix) {
			return fmt.Errorf("%w: node %q is a k3d node; %s=%s is for real hosts", ErrRefused, o.NodeName, EnvAllow, AllowHost)
		}
		if _, err := os.Stat(o.ContainerMarker); err == nil {
			return fmt.Errorf("%w: the node is a Docker container; %s=%s is for real hosts", ErrRefused, EnvAllow, AllowHost)
		}
		if o.NodeLabels == nil {
			return fmt.Errorf("%w: no way to read the Node object", ErrRefused)
		}
		return nil
	}
	return fmt.Errorf("%w: %s is %q, want %q or %q", ErrRefused, EnvAllow, o.Allow, AllowK3d, AllowHost)
}

// guardLive is the host mode's last check before the reboot is asked for:
// the Node object must belong to a pool this system manages (it carries the
// profile label) and the controller must have put it in REPAIRING, which
// means it is cordoned and drained. A reboot Job created by anything else,
// or left over from a repair that has ended, reboots nothing.
func guardLive(o Options) error {
	if o.Allow != AllowHost {
		return nil
	}
	labels, err := o.NodeLabels()
	if err != nil {
		return fmt.Errorf("%w: cannot read node %s: %v", ErrRefused, o.NodeName, err)
	}
	if labels[profile.NodeLabel] == "" {
		return fmt.Errorf("%w: node %s has no %s label: not a node this system manages", ErrRefused, o.NodeName, profile.NodeLabel)
	}
	if got := labels[fsm.StateLabel]; got != string(fsm.Repairing) {
		return fmt.Errorf("%w: node %s is %s=%q, want %s", ErrRefused, o.NodeName, fsm.StateLabel, got, fsm.Repairing)
	}
	return nil
}

// Run is one run of the reboot container. It returns nil only when the node
// has been restarted since the first run for this ID.
func Run(o Options) error {
	if o.ID == "" || strings.ContainsAny(o.ID, "/\\") || strings.HasPrefix(o.ID, ".") {
		return fmt.Errorf("reboot: bad ID %q", o.ID)
	}
	if err := Guard(o); err != nil {
		return err
	}
	onDisk := filepath.Join(o.StateDir, "requested-"+o.ID)
	onTmpfs := filepath.Join(o.VolatileDir, "node-health-reboot-"+o.ID)

	if _, err := os.Stat(onDisk); err == nil {
		if _, err := os.Stat(onTmpfs); errors.Is(err, os.ErrNotExist) {
			// Asked before, and tmpfs has been wiped since: it happened.
			return os.Remove(onDisk)
		}
		// Asked before but the node never went down. Ask again.
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// Confirming a reboot that happened needs no further check; asking for
	// one does.
	if err := guardLive(o); err != nil {
		return err
	}

	// tmpfs first: if this run dies between the two writes, the next one
	// starts from scratch and cannot mistake a crash for a reboot.
	if err := os.WriteFile(onTmpfs, nil, 0o600); err != nil {
		return fmt.Errorf("reboot: mark tmpfs: %w", err)
	}
	if err := os.MkdirAll(o.StateDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(onDisk, nil, 0o600); err != nil {
		return fmt.Errorf("reboot: mark disk: %w", err)
	}
	if o.BeforeReboot != nil {
		if err := o.BeforeReboot(); err != nil {
			// Leave no trace, so a later run cannot take this for a reboot.
			os.Remove(onDisk)
			os.Remove(onTmpfs)
			return fmt.Errorf("reboot: not rebooting: %w", err)
		}
	}
	if err := o.Reboot(); err != nil {
		return fmt.Errorf("reboot: %w", err)
	}
	o.Sleep(o.Wait)
	return errors.New("reboot: asked the kernel to restart, but this process is still running")
}

// FromEnv returns the options for a real run in the reboot container.
// The caller adds NodeLabels in host mode.
func FromEnv(getenv func(string) string, nodeName string) Options {
	o := Options{
		ID: getenv(EnvID), NodeName: nodeName, Allow: getenv(EnvAllow), PodNode: getenv(EnvPodNode),
		StateDir: StateDir, VolatileDir: VolatileDir, ContainerMarker: ContainerMarker,
		Reboot: kernelReboot, Wait: waitK3d, Sleep: time.Sleep,
	}
	if o.Allow == AllowHost {
		o.Reboot, o.Wait = func() error { return hostReboot(HostRoot) }, waitHost
	}
	return o
}

// WaitNodeGone returns a BeforeReboot that waits until the Node no longer
// has the given UID: deleted, or replaced. uid reads the Node's current UID
// and reports false when the Node does not exist.
func WaitNodeGone(oldUID string, uid func() (string, bool, error), timeout, every time.Duration, sleep func(time.Duration)) func() error {
	return func() error {
		for waited := time.Duration(0); ; waited += every {
			cur, exists, err := uid()
			if err == nil && (!exists || cur != oldUID) {
				return nil
			}
			if waited >= timeout {
				if err != nil {
					return fmt.Errorf("could not read the node: %w", err)
				}
				return fmt.Errorf("node object %s was not deleted within %s", oldUID, timeout)
			}
			sleep(every)
		}
	}
}
