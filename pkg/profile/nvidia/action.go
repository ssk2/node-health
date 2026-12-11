package nvidia

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/profile"
)

// gpuResetArgs is the nvidia-smi command line of a reset. With no -i it
// resets every GPU of the node.
var gpuResetArgs = []string{"--gpu-reset"}

// gpuReset is the gpu_reset action: `nvidia-smi --gpu-reset`. It resets
// every GPU of the node, not only the target device: until a single-GPU
// reset is verified on real HGX hardware, a reset takes all of them
// (docs/DESIGN.md, open question 7). The fake profile does the same.
//
// The command itself is run by System.mutate and nowhere else, which is
// where a dry run and an unarmed node are stopped.
//
// Not done yet, against the design's description of the action: stopping
// and restarting the GPU clients (DCGM, the persistence daemon). The
// precheck refuses to reset while any compute process holds a GPU; a daemon
// that holds one without being a compute process will make nvidia-smi
// refuse, which fails the action without harm.
type gpuReset struct{ sys *System }

func (gpuReset) Name() policy.Action { return ActionGPUReset }

// Plan returns the commands Execute would run for a target, as argv after
// nvidia-smi.
func (gpuReset) Plan(profile.Target) [][]string { return [][]string{gpuResetArgs} }

// checkTarget refuses a target that does not name this node, or names a
// device that is not one of its GPUs.
func (a gpuReset) checkTarget(t profile.Target) error {
	if t.NodeName == "" {
		return fmt.Errorf("nvidia: %s without a target node", ActionGPUReset)
	}
	if own := a.sys.NodeName; own != "" && own != t.NodeName {
		return fmt.Errorf("nvidia: %s targets node %s, but this is %s", ActionGPUReset, t.NodeName, own)
	}
	if t.DeviceID == "" {
		return nil
	}
	if reg := a.sys.Registered(); reg != nil {
		for _, g := range reg.GPUs {
			if DeviceID(g.Index) == t.DeviceID {
				return nil
			}
		}
		return fmt.Errorf("nvidia: %s: device %q is not a registered GPU of this node", ActionGPUReset, t.DeviceID)
	}
	var i int
	if _, err := fmt.Sscanf(t.DeviceID, "gpu%d", &i); err != nil || i < 0 || DeviceID(i) != t.DeviceID {
		return fmt.Errorf("nvidia: %s: device %q is not a GPU", ActionGPUReset, t.DeviceID)
	}
	return nil
}

// Precheck refuses the reset when the target is wrong or any compute
// process is on a GPU: a reset under a running job kills it. The query is
// read-only, so it is made in a dry run too.
func (a gpuReset) Precheck(ctx context.Context, t profile.Target) error {
	if err := a.checkTarget(t); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	apps, err := a.sys.QueryComputeApps(ctx)
	if err != nil {
		return fmt.Errorf("nvidia: %s: cannot list compute processes: %w", ActionGPUReset, err)
	}
	if len(apps) > 0 {
		var who []string
		for _, p := range apps {
			who = append(who, fmt.Sprintf("%s (pid %d)", p.Name, p.PID))
		}
		sort.Strings(who)
		return fmt.Errorf("nvidia: %s: %d compute processes are using the GPUs: %s",
			ActionGPUReset, len(apps), strings.Join(who, ", "))
	}
	return nil
}

// Execute resets all GPUs. Running it twice is harmless. In a dry run, and
// on a node where repairs are not armed, nothing is run.
func (a gpuReset) Execute(ctx context.Context, t profile.Target) error {
	if err := a.checkTarget(t); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, args := range a.Plan(t) {
		ran, err := a.sys.mutate(ctx, t, args...)
		if err != nil {
			return fmt.Errorf("nvidia: %s: %w", ActionGPUReset, err)
		}
		if !ran {
			return nil // a dry run
		}
	}
	// xid_clean counts Xids from here on: the ones before the reset are
	// what it was for.
	stamp := a.sys.now().UTC().Format(time.RFC3339Nano) + "\n"
	if err := a.sys.writeState(ResetFile, []byte(stamp)); err != nil {
		a.sys.log().Warn("gpu_reset: could not record the reset time; xid_clean will still count earlier Xids", "err", err)
	}
	return nil
}

// Verify confirms that every registered GPU is listed again and none has a
// row remap pending. A dry run reset nothing, so there is nothing to verify.
func (a gpuReset) Verify(ctx context.Context, t profile.Target) error {
	if err := a.checkTarget(t); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.DryRun {
		return nil
	}
	l, err := a.sys.ListGPUs(ctx)
	if err != nil {
		return fmt.Errorf("nvidia: %s: %w", ActionGPUReset, err)
	}
	listed := map[string]bool{}
	for _, g := range l.Visible() {
		listed[g.UUID] = true
	}
	reg := a.sys.Registered()
	if reg != nil {
		var gone []string
		for _, g := range reg.GPUs {
			if !listed[g.UUID] {
				gone = append(gone, DeviceID(g.Index))
			}
		}
		if len(gone) > 0 {
			return fmt.Errorf("nvidia: %s: not listed after the reset: %s", ActionGPUReset, strings.Join(gone, ", "))
		}
	} else if want := a.sys.expectedGPUs(); len(listed) != want {
		return fmt.Errorf("nvidia: %s: %d GPUs listed after the reset, want %d", ActionGPUReset, len(listed), want)
	}
	remaps, err := a.sys.QueryRemappedRows(ctx)
	if err != nil {
		return fmt.Errorf("nvidia: %s: %w", ActionGPUReset, err)
	}
	var pending []string
	for _, r := range remaps {
		if r.Pending.OK && r.Pending.V {
			dev, ok := reg.DeviceFor(r.UUID, r.PCIBusID)
			if !ok {
				dev = r.PCIBusID
			}
			pending = append(pending, dev)
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("nvidia: %s: row remap still pending on %s", ActionGPUReset, strings.Join(pending, ", "))
	}
	return nil
}
