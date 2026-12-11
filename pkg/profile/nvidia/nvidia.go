// Package nvidia is the accelerator profile for 8x H100 SXM HGX nodes. It is
// a stub: the names below are the contract, and the detectors, checks and
// actions behind them land in delivery step 3 and the GKE integration.
package nvidia

import (
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/profile"
)

// Name is the profile name.
const Name = "nvidia-h100-sxm-8"

// SuiteVersion is the preflight suite version.
const SuiteVersion = "nvidia-h100-v1"

// Actions specific to this profile (docs/DESIGN.md, "NVIDIA H100 actions").
const (
	ActionGPUReset             policy.Action = "gpu_reset"
	ActionRestartFabricManager policy.Action = "restart_fabric_manager"
	ActionReloadDriver         policy.Action = "reload_driver"
	ActionNvidiaBugReport      policy.Action = "nvidia_bug_report"
	ActionDCGMDiag             policy.Action = "dcgm_diag"
)

// Detector names, one per signal source.
const (
	DetectorKmsg      = "kmsg"
	DetectorDCGM      = "dcgm"
	DetectorNVML      = "nvml"
	DetectorJournald  = "journald"
	DetectorSysfs     = "sysfs"
	DetectorRasdaemon = "rasdaemon"
)

// Preflight check names (suite v1).
const (
	CheckInventory       = "inventory"
	CheckDCGMDiagR2      = "dcgm_diag_r2"
	CheckRowRemapECC     = "row_remap_ecc"
	CheckMatmulChecksum  = "matmul_checksum"
	CheckNCCLAllReduce   = "nccl_allreduce"
	CheckGPUNICBandwidth = "gpu_nic_bandwidth"
)

// Profile implements profile.Profile.
type Profile struct{}

func init() { profile.Register(Profile{}) }

func (Profile) Name() string { return Name }

func (Profile) Manifest() profile.Manifest {
	return profile.Manifest{GPUCount: 8, GPUModel: "NVIDIA H100 80GB HBM3", NICCount: 8}
}

func (Profile) Detectors() []profile.Detector {
	return []profile.Detector{
		profile.StubDetector(DetectorKmsg),
		profile.StubDetector(DetectorDCGM),
		profile.StubDetector(DetectorNVML),
		profile.StubDetector(DetectorJournald),
		profile.StubDetector(DetectorSysfs),
		profile.StubDetector(DetectorRasdaemon),
	}
}

func (Profile) Preflight() profile.PreflightSuite {
	return profile.StubSuite(SuiteVersion,
		CheckInventory, CheckDCGMDiagR2, CheckRowRemapECC,
		CheckMatmulChecksum, CheckNCCLAllReduce, CheckGPUNICBandwidth)
}

func (Profile) Actions() []profile.Action {
	return []profile.Action{
		profile.StubAction(ActionGPUReset),
		profile.StubAction(ActionRestartFabricManager),
		profile.StubAction(ActionReloadDriver),
		profile.StubAction(ActionNvidiaBugReport),
		profile.StubAction(ActionDCGMDiag),
	}
}

func (Profile) DefaultPolicy() (*policy.Policy, error) { return policy.Seed() }
