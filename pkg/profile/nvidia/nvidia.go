// Package nvidia is the accelerator profile for 8x H100 SXM HGX nodes.
//
// The image is built without cgo, so the profile reaches the GPUs through
// things a static binary can use: /dev/kmsg for the driver's Xid lines, the
// nvidia-smi binary for inventory, health queries and resets, sysfs DMI for
// the host serial and the GCE metadata server for the cloud identity. Every
// one of those sits behind a small interface on System (a command runner, a
// kernel log source, a metadata source, a clock), so the logic is tested
// with fakes and the fixtures under testdata/.
//
// What is real: the inventory, the kmsg and smi-poll detectors, the
// inventory, row_remap_ecc, driver and xid_clean preflight checks, and the
// gpu_reset action. What is still a stub is named in Detectors, Preflight
// and Actions below and returns profile.ErrNotImplemented.
//
// The implemented parts have run on one real node: a GKE a3-highgpu-1g (one
// H100, GKE-managed driver 580.178.04). testdata/README.md says which
// fixtures are captures from it and which are still written from
// documentation (anything that needs 8 GPUs or a fault).
package nvidia

import (
	"context"

	"github.com/ssk2/node-health/pkg/events"
	"github.com/ssk2/node-health/pkg/policy"
	"github.com/ssk2/node-health/pkg/profile"
	"github.com/ssk2/node-health/pkg/profile/xid"
	"github.com/ssk2/node-health/pkg/store"
)

// Name is the profile name.
const Name = "nvidia-h100-sxm-8"

// SuiteVersion is the preflight suite version.
const SuiteVersion = "nvidia-h100-v1"

// Manifest values: the golden inventory of the machine type.
const (
	GPUCount = 8
	GPUModel = "NVIDIA H100 80GB HBM3"
)

// Actions specific to this profile (docs/DESIGN.md, "NVIDIA H100 actions").
// Only gpu_reset is implemented; the rest are stubs.
const (
	ActionGPUReset             policy.Action = "gpu_reset"
	ActionRestartFabricManager policy.Action = "restart_fabric_manager"
	ActionReloadDriver         policy.Action = "reload_driver"
	ActionNvidiaBugReport      policy.Action = "nvidia_bug_report"
	ActionDCGMDiag             policy.Action = "dcgm_diag"
)

// Detector names, one per signal source. kmsg and smi-poll are implemented;
// smi-poll stands in for the design's NVML source, read through nvidia-smi.
const (
	DetectorKmsg      = "kmsg"
	DetectorSMIPoll   = "smi-poll"
	DetectorDCGM      = "dcgm"
	DetectorJournald  = "journald"
	DetectorSysfs     = "sysfs"
	DetectorRasdaemon = "rasdaemon"
	// DetectorXidInject exists only when EnvXidInjectFile is set.
	DetectorXidInject = "xid-inject"
)

// Preflight check names (suite v1). The first four are implemented.
// matmul_checksum is a slot that returns profile.ErrNotImplemented; the last
// three are not in the suite yet.
const (
	CheckInventory       = "inventory"
	CheckRowRemapECC     = "row_remap_ecc"
	CheckDriver          = "driver"
	CheckXidClean        = "xid_clean"
	CheckMatmulChecksum  = "matmul_checksum"
	CheckDCGMDiagR2      = "dcgm_diag_r2"
	CheckNCCLAllReduce   = "nccl_allreduce"
	CheckGPUNICBandwidth = "gpu_nic_bandwidth"
)

// Profile implements profile.Profile. The registered zero value works on the
// node described by the environment (FromEnv), built on first use.
type Profile struct {
	// Sys, if set, is used in place of the environment's. Tests set it.
	Sys *System
}

func init() { profile.Register(Profile{}) }

func (p Profile) sys() *System {
	if p.Sys != nil {
		return p.Sys
	}
	return defaultSystem()
}

func (Profile) Name() string { return Name }

// Manifest is the golden inventory of this deployment: the machine type's,
// with the GPU count and model the environment overrides (EnvGPUCount,
// EnvGPUModel). It is what the preflight inventory check compares against,
// so node-monitor's startup check and preflight agree on a 1-GPU node.
func (p Profile) Manifest() profile.Manifest {
	s := p.sys()
	return profile.Manifest{GPUCount: s.expectedGPUs(), GPUModel: s.expectedModel(), NICCount: 8}
}

func (p Profile) Detectors() []profile.Detector {
	s := p.sys()
	ds := []profile.Detector{
		&KmsgDetector{sys: s},
		&SMIPoll{sys: s},
		profile.StubDetector(DetectorDCGM),
		profile.StubDetector(DetectorJournald),
		profile.StubDetector(DetectorSysfs),
		profile.StubDetector(DetectorRasdaemon),
	}
	// Only where the deployment names an injection file.
	if s.XidInjectFile != "" {
		ds = append(ds, &XidInjectDetector{sys: s})
	}
	return ds
}

func (p Profile) Preflight() profile.PreflightSuite { return suite{p.sys()} }

func (p Profile) Actions() []profile.Action {
	return []profile.Action{
		gpuReset{p.sys()},
		profile.StubAction(ActionRestartFabricManager),
		profile.StubAction(ActionReloadDriver),
		profile.StubAction(ActionNvidiaBugReport),
		profile.StubAction(ActionDCGMDiag),
	}
}

func (Profile) DefaultPolicy() (*policy.Policy, error) { return policy.Seed() }

// Inventory returns what node-monitor registers for the node it runs on. It
// satisfies node-monitor's inventory interface (pkg/monitor).
func (p Profile) Inventory(ctx context.Context, nodeName string) (store.Registration, error) {
	return p.sys().Inventory(ctx, nodeName)
}

// FollowOn reports whether an event only ever trails another error on the
// same device (Xid 45), so node-monitor folds it into that one.
func (Profile) FollowOn(e events.Event) bool {
	return e.Xid != nil && xid.Lookup(*e.Xid).FollowOn
}
