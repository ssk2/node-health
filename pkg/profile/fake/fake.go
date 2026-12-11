// Package fake is the accelerator profile for the k3d test bed: 8 synthetic
// GPUs per node, a detector that reads from a fault injector in place of
// kmsg and DCGM, a preflight that honours injected faults and a gpu_reset
// that clears them (docs/PLAN.md, "Test bed").
//
// Everything lives in files in one directory on the node (DefaultDir, or
// $NODE_HEALTH_FAKE_DIR), mounted into node-monitor, the preflight Job and
// action Jobs with hostPath:
//
//	identity.json  host serial and 8 GPU serials, random, written on first use
//	kmsg.log       synthetic kernel log; the injector appends NVRM: Xid lines
//	state.json     per-GPU flags and counters (row remap pending, SDC, missing)
//
// Faults are injected through Node's methods, by `node-monitor fake-inject`
// on the node (which `nhctl inject` runs) or directly in tests.
package fake

import (
	"context"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/profile/xid"
	"github.com/ssk2/node-health/pkg/store"
)

// Name is the profile name.
const Name = "fake-h100-8"

// SuiteVersion is the preflight suite version.
const SuiteVersion = "fake-h100-v1"

// ActionGPUReset clears a fake GPU's injected state. It has the same name as
// the NVIDIA action so the H100 rules run unchanged.
const ActionGPUReset policy.Action = "gpu_reset"

// DetectorInjector reads faults written by `nhctl inject`.
const DetectorInjector = "injector"

// Preflight check names. They match the NVIDIA suite where the fake can
// stand in for the real check.
const (
	CheckInventory      = "inventory"
	CheckRowRemapECC    = "row_remap_ecc"
	CheckMatmulChecksum = "matmul_checksum"
)

// Profile implements profile.Profile. The registered zero value works on the
// node directory named by the environment (FromEnv), looked up on each call.
type Profile struct {
	// Node, if set, is used in place of the environment's. Tests set it.
	Node *Node
}

func init() { profile.Register(Profile{}) }

func (p Profile) node() *Node {
	if p.Node != nil {
		return p.Node
	}
	return FromEnv()
}

func (Profile) Name() string { return Name }

func (Profile) Manifest() profile.Manifest {
	return profile.Manifest{GPUCount: GPUCount, GPUModel: gpuModel, NICCount: 8}
}

func (p Profile) Detectors() []profile.Detector {
	return []profile.Detector{NewInjector(p.node())}
}

func (p Profile) Preflight() profile.PreflightSuite { return suite{p.node()} }

func (p Profile) Actions() []profile.Action {
	return []profile.Action{gpuReset{p.node()}}
}

// DefaultPolicy is the H100 seed rules under this profile's name.
func (Profile) DefaultPolicy() (*policy.Policy, error) {
	p, err := policy.Seed()
	if err != nil {
		return nil, err
	}
	return p.ForProfile(Name), nil
}

// Inventory returns what node-monitor registers for the node it runs on. It
// satisfies node-monitor's inventory interface (pkg/monitor).
func (p Profile) Inventory(ctx context.Context, nodeName string) (store.Registration, error) {
	return p.node().Inventory(ctx, nodeName)
}

// FollowOn reports whether an event only ever trails another error on the
// same device (Xid 45), so node-monitor folds it into that one.
func (Profile) FollowOn(e events.Event) bool {
	return e.Xid != nil && xid.Lookup(*e.Xid).FollowOn
}

// ComponentFaults returns the faults planted in the component preflight
// suite (component.FaultSource).
func (p Profile) ComponentFaults() ([]string, error) {
	s, err := p.node().State()
	return s.ComponentFaults, err
}
