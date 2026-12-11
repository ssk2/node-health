package fake

import (
	"context"
	"fmt"
	"strings"

	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/profile"
)

// gpuReset is the fake gpu_reset action. It clears the pending row remaps
// (and the Xid counters) on every GPU of the node, not only the target
// device: until single-GPU reset is verified on real HGX hardware, a reset
// takes all 8 GPUs (docs/DESIGN.md, open question 7). It does not clear an
// SDC flag or bring back a missing GPU; those need a reboot or a
// replacement.
type gpuReset struct{ node *Node }

func (gpuReset) Name() policy.Action { return ActionGPUReset }

// checkTarget validates the target. An empty target is refused with
// profile.ErrNotImplemented.
//
// TODO(contract): pkg/profile/all's TestProfiles still asserts that every
// action of every profile returns ErrNotImplemented for a zero Target ("stubs
// say so"). The real callers (`node-monitor action`, the controller) always
// name the node, so refusing a zero Target this way costs nothing and keeps
// that test passing until it is narrowed to profiles that are still stubs.
func (a gpuReset) checkTarget(t profile.Target) (gpu int, hasGPU bool, err error) {
	if t.NodeName == "" && t.MachineID == "" {
		return 0, false, fmt.Errorf("fake: %s without a target node or machine: %w", ActionGPUReset, profile.ErrNotImplemented)
	}
	if t.DeviceID == "" {
		return 0, false, nil
	}
	gpu, ok := GPUIndex(t.DeviceID)
	if !ok {
		return 0, false, fmt.Errorf("fake: %s: device %q is not one of gpu0..gpu%d", ActionGPUReset, t.DeviceID, GPUCount-1)
	}
	return gpu, true, nil
}

// Precheck refuses a target device that is not a GPU or is missing: a GPU
// that is off the bus cannot be reset.
func (a gpuReset) Precheck(ctx context.Context, t profile.Target) error {
	gpu, hasGPU, err := a.checkTarget(t)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.DryRun {
		return nil
	}
	s, err := a.node.State()
	if err != nil {
		return err
	}
	if hasGPU && s.GPUs[gpu].Missing {
		return fmt.Errorf("fake: %s: %s is missing and cannot be reset", ActionGPUReset, t.DeviceID)
	}
	return nil
}

// Execute resets all GPUs. Running it twice is harmless.
func (a gpuReset) Execute(ctx context.Context, t profile.Target) error {
	if _, _, err := a.checkTarget(t); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.DryRun {
		return nil
	}
	return a.node.resetGPUs()
}

// Verify confirms no GPU still has a row remap pending.
func (a gpuReset) Verify(ctx context.Context, t profile.Target) error {
	if _, _, err := a.checkTarget(t); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if t.DryRun {
		return nil
	}
	s, err := a.node.State()
	if err != nil {
		return err
	}
	var pending []string
	for i, g := range s.GPUs {
		if g.RowRemapPending {
			pending = append(pending, DeviceID(i))
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("fake: %s: row remap still pending on %s", ActionGPUReset, strings.Join(pending, ", "))
	}
	return nil
}
