// Package component adapts the component preflight suite to the preflight
// contract. The suite is the Rust binary node-component-preflight
// (preflight-rs/): stressors for a node's CPU, memory, storage and GPUs that
// print one JSON document. This package runs the binary and turns the document
// into profile.CheckResult values, so a failed result becomes a
// preflight:<failure> event through pkg/preflight/runner like any other.
//
// Each stressor is its own profile.Check, and each Check runs the binary
// once with just that stressor. That maps cleanly onto the suite contract: a
// result row is keyed by (check name, device), the runner gives every check
// its own timeout, and a stressor that cannot run (a GPU stressor where
// there is no NVIDIA driver, or in the static build of the binary, which
// cannot load one) is an ERROR for that check alone while the others still
// report. One Check running everything would have one name for all rows and
// would lose every result when one stressor could not run. The cost is a
// process start per stressor, which is nothing next to the stress itself.
//
// A profile includes the suite with Checks or Extend. Nothing here knows
// about a vendor.
package component

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ssk2/node-health/pkg/profile"
)

const (
	// EnvBinary is the path of node-component-preflight. When it is unset
	// the binary is looked up on PATH.
	EnvBinary = "NODE_HEALTH_COMPONENT_PREFLIGHT"
	// DefaultBinary is the name looked up on PATH.
	DefaultBinary = "node-component-preflight"

	// SchemaVersion is the document version this package reads. Any other
	// is an error: the fields may not mean what they meant.
	SchemaVersion = 1

	// SuiteVersion names the component suite in a suite version string.
	SuiteVersion = "component-v1"

	// EnvAllowInjection must be "1" in the binary's environment for it to
	// accept an injected fault. The adapter sets it only for a Check that
	// has a fault in Config.InjectFaults.
	EnvAllowInjection = "NODE_COMPONENT_PREFLIGHT_ALLOW_FAULT_INJECTION"
)

// Check names, as the binary knows them and as stored on
// PreflightResults.check_name.
const (
	CheckCPUCompute     = "cpu_compute"
	CheckMemoryPattern  = "memory_pattern"
	CheckStorageScratch = "storage_scratch"

	// The GPU stressors. They need the glibc build of the binary (the
	// component-preflight image) and the NVIDIA driver in the container;
	// without those the binary reports them unavailable, which makes the
	// Check an error. gpu_nvlink_bandwidth is also unavailable with fewer
	// than two GPUs, and gpu_dcgm_diag without dcgmi and a host engine.
	// Their device IDs are gpu<N>, the NVML index, and gpu<N>-gpu<M> for
	// a copy from one GPU to another.
	CheckGPUHBMBandwidth     = "gpu_hbm_bandwidth"
	CheckGPUTensorCore       = "gpu_tensor_core"
	CheckGPUNVLinkBandwidth  = "gpu_nvlink_bandwidth"
	CheckGPUPowerThermalSoak = "gpu_power_thermal_soak"
	CheckGPUDCGMDiag         = "gpu_dcgm_diag"
)

// Failure names: the <failure> of a preflight:<failure> signature.
const (
	FailureCPUDigestMismatch      = "cpu_digest_mismatch"
	FailureCPUKnownAnswerMismatch = "cpu_known_answer_mismatch"
	FailureCPUDigestDisagreement  = "cpu_digest_disagreement"
	FailureCPUCoreSlow            = "cpu_core_slow"
	FailureMemoryMiscompare       = "memory_miscompare"
	FailureMemoryBandwidthLow     = "memory_bandwidth_low"
	FailureStorageMiscompare      = "storage_miscompare"
	FailureStorageIOError         = "storage_io_error"
	FailureStorageThroughputLow   = "storage_throughput_low"

	// A GPU returned an error while it was being stressed.
	FailureGPUDeviceError = "gpu_device_error"
	// gpu_hbm_bandwidth.
	FailureGPUMemoryMiscompare   = "gpu_memory_miscompare"
	FailureGPUMemoryBandwidthLow = "gpu_memory_bandwidth_low"
	// gpu_tensor_core, and the soak for the first and the last.
	FailureGPUDigestMismatch      = "gpu_digest_mismatch"
	FailureGPUKnownAnswerMismatch = "gpu_known_answer_mismatch"
	FailureGPUDigestDisagreement  = "gpu_digest_disagreement"
	FailureGPUComputeSlow         = "gpu_compute_slow"
	// gpu_power_thermal_soak.
	FailureGPUThermalThrottle = "gpu_thermal_throttle"
	FailureGPUPowerThrottle   = "gpu_power_throttle"
	FailureGPUClockThrottle   = "gpu_clock_throttle"
	FailureGPUOverTemperature = "gpu_over_temperature"
	FailureGPUPowerLow        = "gpu_power_low"
	FailureGPUThroughputDrop  = "gpu_throughput_drop"
	// gpu_nvlink_bandwidth.
	FailureGPUP2PMiscompare   = "gpu_p2p_miscompare"
	FailureGPUP2PBandwidthLow = "gpu_p2p_bandwidth_low"
	// gpu_dcgm_diag.
	FailureGPUDCGMDiagFailed = "gpu_dcgm_diag_failed"
)

// Failures is every failure name the binary can report.
func Failures() []string {
	return []string{
		FailureCPUDigestMismatch, FailureCPUKnownAnswerMismatch, FailureCPUDigestDisagreement,
		FailureCPUCoreSlow, FailureMemoryMiscompare, FailureMemoryBandwidthLow,
		FailureStorageMiscompare, FailureStorageIOError, FailureStorageThroughputLow,
		FailureGPUDeviceError, FailureGPUMemoryMiscompare, FailureGPUMemoryBandwidthLow,
		FailureGPUDigestMismatch, FailureGPUKnownAnswerMismatch, FailureGPUDigestDisagreement,
		FailureGPUComputeSlow, FailureGPUThermalThrottle, FailureGPUPowerThrottle,
		FailureGPUClockThrottle, FailureGPUOverTemperature, FailureGPUPowerLow,
		FailureGPUThroughputDrop, FailureGPUP2PMiscompare, FailureGPUP2PBandwidthLow,
		FailureGPUDCGMDiagFailed,
	}
}

// Keys this package adds to CheckResult.Details.
const (
	// DetailInjected is true on a result whose fault was injected.
	DetailInjected = "injected"
	// DetailStatus is set when a check ran out of time after finding a
	// fault: the results are real, the run was not complete.
	DetailStatus = "check_status"
)

// HostChecks are the stressors that run anywhere, in the order run.
func HostChecks() []string {
	return []string{CheckCPUCompute, CheckMemoryPattern, CheckStorageScratch}
}

// GPUChecks are the stressors that need an NVIDIA GPU and its driver.
func GPUChecks() []string {
	return []string{CheckGPUHBMBandwidth, CheckGPUTensorCore, CheckGPUNVLinkBandwidth,
		CheckGPUPowerThermalSoak, CheckGPUDCGMDiag}
}

// DefaultTimeBudget is the time each stressor may take when
// Config.TimeBudget is zero.
const DefaultTimeBudget = 60 * time.Second

// DefaultGrace is how long past its time budget the binary gets to finish
// and print before it is stopped, when Config.Grace is zero.
const DefaultGrace = 30 * time.Second

// Config is how the stressors are run. The zero value runs the binary found
// by EnvBinary or on PATH with its own defaults, which are small.
type Config struct {
	// Runner runs the binary. Nil means ExecRunner with Binary.
	Runner Runner
	// Binary is the path of the binary. Empty means $EnvBinary, then
	// DefaultBinary on PATH.
	Binary string

	// TimeBudget is passed to the binary as each stressor's limit. Zero
	// means DefaultTimeBudget. Keep it under the runner's check timeout.
	TimeBudget time.Duration
	// Grace is added to TimeBudget to bound the process. Zero means
	// DefaultGrace.
	Grace time.Duration

	// Threads is the worker count. Zero means one per allowed CPU.
	Threads int
	// Seed seeds every pattern and workload. Zero means the binary's
	// default, the only seed cpu_compute has a known answer for.
	Seed uint64

	// CPUIterations is cpu_compute's workload length. Zero means the
	// binary's default.
	CPUIterations uint64
	// CPUSlowFraction fails a core below this fraction of the median
	// throughput. Zero means the binary's default.
	CPUSlowFraction float64

	// MemoryBytes is how much memory memory_pattern tests. Zero means the
	// binary's default. It must fit in the pod's memory limit.
	MemoryBytes uint64
	// MemoryMinGBps fails memory_pattern below this bandwidth. Zero is no
	// limit. It comes from the profile's fleet baseline.
	MemoryMinGBps float64

	// ScratchDir is an existing directory on the disk storage_scratch
	// tests. Empty means the binary's default, the temporary directory.
	ScratchDir string
	// StorageBytes is the size of the scratch file. Zero means the
	// binary's default.
	StorageBytes uint64
	// StorageMinMBps fails storage_scratch below this write throughput.
	// Zero is no limit.
	StorageMinMBps float64

	// GPUMemoryFraction is the share of each GPU's free memory that
	// gpu_hbm_bandwidth fills and verifies. Zero means the binary's
	// default, 0.9.
	GPUMemoryFraction float64
	// GPUMemoryMinGBps fails a GPU whose copy bandwidth is below it. Zero
	// is no limit. It comes from the profile's fleet baseline.
	GPUMemoryMinGBps float64
	// GPUMatrixSize, GPURounds and GPUCycles size gpu_tensor_core: cycles
	// of rounds of an n x n matmul. Zero means the binary's defaults, for
	// which it has a known answer.
	GPUMatrixSize uint32
	GPURounds     uint64
	GPUCycles     uint64
	// GPUSlowFraction fails a GPU, or a pair of GPUs, below this fraction
	// of its peers' median, and in the soak a GPU whose power is below
	// this fraction of its peers' or whose throughput at the end is below
	// this fraction of the start's. Zero means the binary's default.
	GPUSlowFraction float64
	// GPUMinRate fails a GPU below this many matmul rounds per second in
	// gpu_tensor_core. Zero is no limit.
	GPUMinRate float64
	// GPUSoakTime is how long gpu_power_thermal_soak holds the load. Zero
	// means the time budget less a tenth, which is also the most.
	GPUSoakTime time.Duration
	// GPUSoakMatrixSize and GPUSoakRounds size the soak's load. Zero means
	// the binary's defaults, chosen to keep an H100 near its power limit.
	GPUSoakMatrixSize uint32
	GPUSoakRounds     uint64
	// GPUMaxTempC fails a GPU that reaches this temperature in the soak.
	// Zero means the GPU's own slowdown temperature.
	GPUMaxTempC float64
	// GPUNVLinkBytes is the size of each peer-to-peer copy. Zero means
	// the binary's default.
	GPUNVLinkBytes uint64
	// GPUNVLinkMinGBps fails a pair of GPUs below this bandwidth. Zero is
	// no limit.
	GPUNVLinkMinGBps float64
	// DCGMLevel is the dcgmi diag -r level, 1 to 4. Zero means the
	// binary's default, 2.
	DCGMLevel int
	// DCGMHost is the DCGM host engine, as dcgmi --host takes it. Empty
	// means dcgmi's default.
	DCGMHost string
	// DCGMI is the dcgmi to run. Empty means dcgmi on PATH.
	DCGMI string

	// InjectFaults are fault specs for tests and the k3d demo, e.g.
	// "cpu_compute:cpu3" or "gpu_tensor_core:gpu0" (see
	// preflight-rs/README.md). Each goes to the
	// Check it names. A result from an injected run carries
	// DetailInjected. Never set it from anything but a deliberate test
	// switch.
	InjectFaults []string
}

func (c Config) timeBudget() time.Duration {
	if c.TimeBudget > 0 {
		return c.TimeBudget
	}
	return DefaultTimeBudget
}

func (c Config) grace() time.Duration {
	if c.Grace > 0 {
		return c.Grace
	}
	return DefaultGrace
}

func (c Config) runner() Runner {
	if c.Runner != nil {
		return c.Runner
	}
	return ExecRunner{Path: c.Binary}
}

// faultsFor returns the injected faults that name a check.
func (c Config) faultsFor(check string) []string {
	var out []string
	for _, f := range c.InjectFaults {
		if name, _, _ := strings.Cut(f, ":"); name == check {
			out = append(out, f)
		}
	}
	return out
}

// args is the command line for one stressor.
func (c Config) args(check string) []string {
	a := []string{"--checks", check,
		"--time-budget", strconv.FormatInt(c.timeBudget().Milliseconds(), 10) + "ms"}
	add := func(flag, value string) { a = append(a, flag, value) }
	float := func(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }
	if c.Threads > 0 {
		add("--threads", strconv.Itoa(c.Threads))
	}
	if c.Seed != 0 {
		add("--seed", strconv.FormatUint(c.Seed, 10))
	}
	switch check {
	case CheckCPUCompute:
		if c.CPUIterations > 0 {
			add("--cpu-iterations", strconv.FormatUint(c.CPUIterations, 10))
		}
		if c.CPUSlowFraction > 0 {
			add("--cpu-slow-fraction", float(c.CPUSlowFraction))
		}
	case CheckMemoryPattern:
		if c.MemoryBytes > 0 {
			add("--memory-bytes", strconv.FormatUint(c.MemoryBytes, 10))
		}
		if c.MemoryMinGBps > 0 {
			add("--memory-min-gbps", float(c.MemoryMinGBps))
		}
	case CheckStorageScratch:
		if c.ScratchDir != "" {
			add("--scratch-dir", c.ScratchDir)
		}
		if c.StorageBytes > 0 {
			add("--storage-bytes", strconv.FormatUint(c.StorageBytes, 10))
		}
		if c.StorageMinMBps > 0 {
			add("--storage-min-mbps", float(c.StorageMinMBps))
		}
	case CheckGPUHBMBandwidth:
		if c.GPUMemoryFraction > 0 {
			add("--gpu-memory-fraction", float(c.GPUMemoryFraction))
		}
		if c.GPUMemoryMinGBps > 0 {
			add("--gpu-memory-min-gbps", float(c.GPUMemoryMinGBps))
		}
	case CheckGPUTensorCore:
		if c.GPUMatrixSize > 0 {
			add("--gpu-matrix-size", strconv.FormatUint(uint64(c.GPUMatrixSize), 10))
		}
		if c.GPURounds > 0 {
			add("--gpu-rounds", strconv.FormatUint(c.GPURounds, 10))
		}
		if c.GPUCycles > 0 {
			add("--gpu-cycles", strconv.FormatUint(c.GPUCycles, 10))
		}
		if c.GPUSlowFraction > 0 {
			add("--gpu-slow-fraction", float(c.GPUSlowFraction))
		}
		if c.GPUMinRate > 0 {
			add("--gpu-min-rate", float(c.GPUMinRate))
		}
	case CheckGPUPowerThermalSoak:
		if c.GPUSoakTime > 0 {
			add("--gpu-soak-time", strconv.FormatInt(c.GPUSoakTime.Milliseconds(), 10)+"ms")
		}
		if c.GPUSoakMatrixSize > 0 {
			add("--gpu-soak-matrix-size", strconv.FormatUint(uint64(c.GPUSoakMatrixSize), 10))
		}
		if c.GPUSoakRounds > 0 {
			add("--gpu-soak-rounds", strconv.FormatUint(c.GPUSoakRounds, 10))
		}
		if c.GPUSlowFraction > 0 {
			add("--gpu-slow-fraction", float(c.GPUSlowFraction))
		}
		if c.GPUMaxTempC > 0 {
			add("--gpu-max-temp", float(c.GPUMaxTempC))
		}
	case CheckGPUNVLinkBandwidth:
		if c.GPUNVLinkBytes > 0 {
			add("--gpu-nvlink-bytes", strconv.FormatUint(c.GPUNVLinkBytes, 10))
		}
		if c.GPUNVLinkMinGBps > 0 {
			add("--gpu-nvlink-min-gbps", float(c.GPUNVLinkMinGBps))
		}
		if c.GPUSlowFraction > 0 {
			add("--gpu-slow-fraction", float(c.GPUSlowFraction))
		}
	case CheckGPUDCGMDiag:
		if c.DCGMLevel > 0 {
			add("--dcgm-level", strconv.Itoa(c.DCGMLevel))
		}
		if c.DCGMHost != "" {
			add("--dcgm-host", c.DCGMHost)
		}
		if c.DCGMI != "" {
			add("--dcgmi", c.DCGMI)
		}
	}
	for _, f := range c.faultsFor(check) {
		add("--inject-fault", f)
	}
	return a
}

// Checks returns one profile.Check per named stressor, in the order given.
// With no names it returns the HostChecks. A name the binary does not know
// is not rejected here; the binary refuses it and the Check errors.
func Checks(cfg Config, names ...string) []profile.Check {
	if len(names) == 0 {
		names = HostChecks()
	}
	out := make([]profile.Check, 0, len(names))
	for _, n := range names {
		out = append(out, check{name: n, cfg: cfg})
	}
	return out
}

type suite struct {
	version string
	checks  []profile.Check
}

func (s suite) Version() string         { return s.version }
func (s suite) Checks() []profile.Check { return s.checks }

// Suite is the component suite alone.
func Suite(cfg Config, names ...string) profile.PreflightSuite {
	return suite{SuiteVersion, Checks(cfg, names...)}
}

// Extend returns base followed by the component checks: the extended
// preflight of the design. Its version is "<base version>+component-v1".
func Extend(base profile.PreflightSuite, cfg Config, names ...string) profile.PreflightSuite {
	checks := append([]profile.Check{}, base.Checks()...)
	return suite{base.Version() + "+" + SuiteVersion, append(checks, Checks(cfg, names...)...)}
}

// check is one stressor.
type check struct {
	name string
	cfg  Config
}

func (c check) Name() string { return c.name }

// Run runs the binary for this stressor and maps its document. An error
// means the stressor could not run or could not be believed: the binary is
// missing, exited non-zero, timed out, printed something this package cannot
// read, or reported the check unavailable.
func (c check) Run(ctx context.Context) ([]profile.CheckResult, error) {
	limit := c.cfg.timeBudget() + c.cfg.grace()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	faults := c.cfg.faultsFor(c.name)
	var env []string
	if len(faults) > 0 {
		env = []string{EnvAllowInjection + "=1"}
	}
	stdout, err := c.cfg.runner().Run(ctx, c.cfg.args(c.name), env)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("component: %s did not finish within %s: %w", c.name, limit, err)
		}
		return nil, fmt.Errorf("component: %s: %w", c.name, err)
	}
	rep, err := parse(stdout)
	if err != nil {
		return nil, fmt.Errorf("component: %s: %w", c.name, err)
	}
	results, err := rep.results(c.name, len(faults) > 0)
	if err != nil {
		return nil, fmt.Errorf("component: %s: %w", c.name, err)
	}
	return results, nil
}
