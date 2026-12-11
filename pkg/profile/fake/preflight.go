package fake

import (
	"context"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/profile"
)

// Failure names: the <failure> in a preflight:<failure> event signature.
// FailureChecksum must stay "matmul_checksum_mismatch" to match the seeded
// preflight-sdc policy rule (events.SigPreflightSDC).
const (
	FailureInventory = "inventory_mismatch"
	FailureRowRemap  = "row_remap_pending"
	FailureChecksum  = "matmul_checksum_mismatch"
)

// suite is the fake preflight suite: three checks that read the injected
// state, standing in for the inventory, counter and matmul checks of the
// NVIDIA suite.
type suite struct{ node *Node }

func (s suite) Version() string { return SuiteVersion }

func (s suite) Checks() []profile.Check {
	return []profile.Check{
		check{CheckInventory, s.node, checkInventory},
		check{CheckRowRemapECC, s.node, checkRowRemap},
		check{CheckMatmulChecksum, s.node, checkChecksum},
	}
}

type check struct {
	name string
	node *Node
	run  func(*Node) ([]profile.CheckResult, error)
}

func (c check) Name() string { return c.name }

func (c check) Run(ctx context.Context) ([]profile.CheckResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.run(c.node)
}

func ptr(v float64) *float64 { return &v }

// checkInventory passes if all 8 GPUs of the identity are visible. It is a
// node-level check: one result for the node. A node with no identity file
// has not been started by node-monitor yet, and the check cannot run.
func checkInventory(n *Node) ([]profile.CheckResult, error) {
	id, err := n.Identity()
	if err != nil {
		return nil, err
	}
	s, err := n.State()
	if err != nil {
		return nil, err
	}
	var missing []string
	for i, g := range s.GPUs {
		if g.Missing {
			missing = append(missing, DeviceID(i))
		}
	}
	visible := len(id.GPUs) - len(missing)
	r := profile.CheckResult{
		DeviceID:  events.NodeLevelDevice,
		Passed:    visible == GPUCount,
		Value:     ptr(float64(visible)),
		Threshold: ptr(GPUCount),
		Unit:      "gpus",
		Details:   map[string]any{"host_serial": id.HostSerial, "model": gpuModel},
	}
	if !r.Passed {
		r.Failure = FailureInventory
		r.Details["missing"] = missing
	}
	return []profile.CheckResult{r}, nil
}

// checkRowRemap fails each GPU that has a row remap pending. GPUs that are
// missing are the inventory check's to report and are skipped here.
func checkRowRemap(n *Node) ([]profile.CheckResult, error) {
	return perGPU(n, FailureRowRemap, "rows", func(g GPUState) bool { return g.RowRemapPending })
}

// checkChecksum fails each GPU with planted silent data corruption: the
// matmul result would not match the reference.
func checkChecksum(n *Node) ([]profile.CheckResult, error) {
	return perGPU(n, FailureChecksum, "mismatches", func(g GPUState) bool { return g.SDC })
}

// perGPU returns one result per visible GPU. The value is the count of
// faults found (0 or 1) against a threshold of zero.
func perGPU(n *Node, failure, unit string, bad func(GPUState) bool) ([]profile.CheckResult, error) {
	s, err := n.State()
	if err != nil {
		return nil, err
	}
	var out []profile.CheckResult
	for i, g := range s.GPUs {
		if g.Missing {
			continue
		}
		r := profile.CheckResult{DeviceID: DeviceID(i), Passed: !bad(g), Value: ptr(0), Threshold: ptr(0), Unit: unit}
		if !r.Passed {
			r.Value = ptr(1)
			r.Failure = failure
		}
		out = append(out, r)
	}
	return out, nil
}
