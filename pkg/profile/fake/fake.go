// Package fake is the accelerator profile for the k3d test bed: 8 synthetic
// GPUs per node, detectors that read from a fault injector in place of kmsg
// and DCGM, and a preflight that honours injected faults (docs/PLAN.md,
// "Test bed"). It is a stub until delivery step 3.
package fake

import (
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/profile"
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

// Profile implements profile.Profile.
type Profile struct{}

func init() { profile.Register(Profile{}) }

func (Profile) Name() string { return Name }

func (Profile) Manifest() profile.Manifest {
	return profile.Manifest{GPUCount: 8, GPUModel: "Fake H100", NICCount: 8}
}

func (Profile) Detectors() []profile.Detector {
	return []profile.Detector{profile.StubDetector(DetectorInjector)}
}

func (Profile) Preflight() profile.PreflightSuite {
	return profile.StubSuite(SuiteVersion, CheckInventory, CheckRowRemapECC, CheckMatmulChecksum)
}

func (Profile) Actions() []profile.Action {
	return []profile.Action{profile.StubAction(ActionGPUReset)}
}

// DefaultPolicy is the H100 seed rules under this profile's name.
func (Profile) DefaultPolicy() (*policy.Policy, error) {
	p, err := policy.Seed()
	if err != nil {
		return nil, err
	}
	return p.ForProfile(Name), nil
}
