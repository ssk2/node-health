//! The names of the checks and failures. The Go adapter mirrors them.

pub const CPU_COMPUTE: &str = "cpu_compute";
pub const MEMORY_PATTERN: &str = "memory_pattern";
pub const STORAGE_SCRATCH: &str = "storage_scratch";

pub const GPU_HBM_BANDWIDTH: &str = "gpu_hbm_bandwidth";
pub const GPU_TENSOR_CORE: &str = "gpu_tensor_core";
pub const GPU_NVLINK_BANDWIDTH: &str = "gpu_nvlink_bandwidth";
pub const GPU_POWER_THERMAL_SOAK: &str = "gpu_power_thermal_soak";
pub const GPU_DCGM_DIAG: &str = "gpu_dcgm_diag";

/// Checks that run anywhere. `--checks host` and the default.
pub const HOST: [&str; 3] = [CPU_COMPUTE, MEMORY_PATTERN, STORAGE_SCRATCH];

/// Checks that need an NVIDIA GPU and its driver (see gpu/). Without them
/// each reports itself unavailable. `--checks gpu`.
pub const GPU: [&str; 5] = [
    GPU_HBM_BANDWIDTH,
    GPU_TENSOR_CORE,
    GPU_NVLINK_BANDWIDTH,
    GPU_POWER_THERMAL_SOAK,
    GPU_DCGM_DIAG,
];

/// Failure names: the `<failure>` of a `preflight:<failure>` signature.
pub mod failure {
    /// One core's digest differs from the reference: silent data corruption.
    pub const CPU_DIGEST_MISMATCH: &str = "cpu_digest_mismatch";
    /// Every core agrees, but not with the embedded known answer.
    pub const CPU_KNOWN_ANSWER_MISMATCH: &str = "cpu_known_answer_mismatch";
    /// The cores disagree, with no known answer and no majority to say
    /// which are right.
    pub const CPU_DIGEST_DISAGREEMENT: &str = "cpu_digest_disagreement";
    /// One core's throughput is far below the median.
    pub const CPU_CORE_SLOW: &str = "cpu_core_slow";
    pub const MEMORY_MISCOMPARE: &str = "memory_miscompare";
    pub const MEMORY_BANDWIDTH_LOW: &str = "memory_bandwidth_low";
    pub const STORAGE_MISCOMPARE: &str = "storage_miscompare";
    pub const STORAGE_IO_ERROR: &str = "storage_io_error";
    pub const STORAGE_THROUGHPUT_LOW: &str = "storage_throughput_low";

    /// A GPU returned an error while it was being stressed.
    pub const GPU_DEVICE_ERROR: &str = "gpu_device_error";
    pub const GPU_MEMORY_MISCOMPARE: &str = "gpu_memory_miscompare";
    pub const GPU_MEMORY_BANDWIDTH_LOW: &str = "gpu_memory_bandwidth_low";
    /// One GPU's matmul digest differs from the reference: silent data
    /// corruption.
    pub const GPU_DIGEST_MISMATCH: &str = "gpu_digest_mismatch";
    /// Every GPU agrees, but not with the embedded known answer.
    pub const GPU_KNOWN_ANSWER_MISMATCH: &str = "gpu_known_answer_mismatch";
    /// The GPUs disagree, with no known answer and no majority.
    pub const GPU_DIGEST_DISAGREEMENT: &str = "gpu_digest_disagreement";
    /// One GPU's throughput is far below its peers', or below the limit.
    pub const GPU_COMPUTE_SLOW: &str = "gpu_compute_slow";
    pub const GPU_THERMAL_THROTTLE: &str = "gpu_thermal_throttle";
    pub const GPU_POWER_THROTTLE: &str = "gpu_power_throttle";
    /// A hardware slowdown with neither a thermal nor a power reason given.
    pub const GPU_CLOCK_THROTTLE: &str = "gpu_clock_throttle";
    pub const GPU_OVER_TEMPERATURE: &str = "gpu_over_temperature";
    /// One GPU draws far less power than its peers under the same load.
    pub const GPU_POWER_LOW: &str = "gpu_power_low";
    /// A GPU's throughput fell during the soak.
    pub const GPU_THROUGHPUT_DROP: &str = "gpu_throughput_drop";
    pub const GPU_P2P_MISCOMPARE: &str = "gpu_p2p_miscompare";
    pub const GPU_P2P_BANDWIDTH_LOW: &str = "gpu_p2p_bandwidth_low";
    pub const GPU_DCGM_DIAG_FAILED: &str = "gpu_dcgm_diag_failed";

    pub const ALL: [&str; 25] = [
        CPU_DIGEST_MISMATCH,
        CPU_KNOWN_ANSWER_MISMATCH,
        CPU_DIGEST_DISAGREEMENT,
        CPU_CORE_SLOW,
        MEMORY_MISCOMPARE,
        MEMORY_BANDWIDTH_LOW,
        STORAGE_MISCOMPARE,
        STORAGE_IO_ERROR,
        STORAGE_THROUGHPUT_LOW,
        GPU_DEVICE_ERROR,
        GPU_MEMORY_MISCOMPARE,
        GPU_MEMORY_BANDWIDTH_LOW,
        GPU_DIGEST_MISMATCH,
        GPU_KNOWN_ANSWER_MISMATCH,
        GPU_DIGEST_DISAGREEMENT,
        GPU_COMPUTE_SLOW,
        GPU_THERMAL_THROTTLE,
        GPU_POWER_THROTTLE,
        GPU_CLOCK_THROTTLE,
        GPU_OVER_TEMPERATURE,
        GPU_POWER_LOW,
        GPU_THROUGHPUT_DROP,
        GPU_P2P_MISCOMPARE,
        GPU_P2P_BANDWIDTH_LOW,
        GPU_DCGM_DIAG_FAILED,
    ];
}

pub fn is_host(name: &str) -> bool {
    HOST.contains(&name)
}

pub fn is_gpu(name: &str) -> bool {
    GPU.contains(&name)
}

/// One line on what a check does, for --list-checks.
pub fn describe(name: &str) -> &'static str {
    match name {
        CPU_COMPUTE => "integer and floating-point workload on every core; digests must agree and match the known answer",
        MEMORY_PATTERN => "write and verify walking-ones, address and random patterns and their inverses",
        STORAGE_SCRATCH => "write, fsync, read back and compare a file in the scratch directory",
        GPU_HBM_BANDWIDTH => "fill most of each GPU's memory with patterns, verify on the GPU, measure bandwidth",
        GPU_TENSOR_CORE => "integer and floating-point matmul on every GPU; digests must agree and match the known answer",
        GPU_NVLINK_BANDWIDTH => "verified peer-to-peer copies between every pair of GPUs (needs 2 GPUs)",
        GPU_POWER_THERMAL_SOAK => "every GPU at full load while temperature, power and throttling are sampled (needs NVML)",
        GPU_DCGM_DIAG => "dcgmi diag, mapped per GPU (needs dcgmi and a DCGM host engine)",
        _ => "",
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::schema::valid_failure_name;

    #[test]
    fn every_failure_name_is_a_valid_signature_name() {
        for f in failure::ALL {
            assert!(valid_failure_name(f), "{f}");
        }
    }

    #[test]
    fn every_check_is_described_and_in_one_group() {
        for c in HOST.iter().chain(GPU.iter()) {
            assert!(!describe(c).is_empty(), "{c}");
            assert!(is_host(c) != is_gpu(c), "{c}");
            assert!(
                valid_failure_name(c),
                "{c} must be usable in a failure name"
            );
        }
    }
}
