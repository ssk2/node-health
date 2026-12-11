//! The names of the checks and failures. The Go adapter mirrors them.

use crate::schema::{Outcome, Status};

pub const CPU_COMPUTE: &str = "cpu_compute";
pub const MEMORY_PATTERN: &str = "memory_pattern";
pub const STORAGE_SCRATCH: &str = "storage_scratch";

pub const GPU_HBM_BANDWIDTH: &str = "gpu_hbm_bandwidth";
pub const GPU_TENSOR_CORE: &str = "gpu_tensor_core";
pub const GPU_NVLINK_BANDWIDTH: &str = "gpu_nvlink_bandwidth";
pub const GPU_POWER_THERMAL_SOAK: &str = "gpu_power_thermal_soak";
pub const GPU_DCGM_DIAG: &str = "gpu_dcgm_diag";

/// Checks this build runs for real. `--checks host` and the default.
pub const HOST: [&str; 3] = [CPU_COMPUTE, MEMORY_PATTERN, STORAGE_SCRATCH];

/// Checks named by the design that need CUDA and a GPU. Recognised, and
/// reported as unavailable. `--checks gpu`.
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

    pub const ALL: [&str; 9] = [
        CPU_DIGEST_MISMATCH,
        CPU_KNOWN_ANSWER_MISMATCH,
        CPU_DIGEST_DISAGREEMENT,
        CPU_CORE_SLOW,
        MEMORY_MISCOMPARE,
        MEMORY_BANDWIDTH_LOW,
        STORAGE_MISCOMPARE,
        STORAGE_IO_ERROR,
        STORAGE_THROUGHPUT_LOW,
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
        GPU_HBM_BANDWIDTH => "per-GPU HBM write/read bandwidth and pattern test (needs CUDA)",
        GPU_TENSOR_CORE => "per-GPU tensor-core FP8 and BF16 GEMM throughput with checksum (needs CUDA)",
        GPU_NVLINK_BANDWIDTH => "per-link NVLink peer-to-peer copy bandwidth (needs CUDA)",
        GPU_POWER_THERMAL_SOAK => "sustained full-power load watching temperature, power and clock throttling (needs CUDA and NVML)",
        GPU_DCGM_DIAG => "DCGM diagnostic level 3 or 4 (needs dcgmi and the DCGM host engine)",
        _ => "",
    }
}

/// The result of asking for a GPU check: recognised, not runnable here.
pub fn unavailable(name: &str) -> Outcome {
    Outcome::stopped(
        Status::Unavailable,
        format!(
            "{name} is not available in this build: it needs CUDA and an NVIDIA GPU \
             (see preflight-rs/README.md for how it is to be implemented)"
        ),
    )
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

    #[test]
    fn gpu_checks_are_unavailable_with_no_results() {
        for c in GPU {
            let o = unavailable(c);
            assert_eq!(o.status, Status::Unavailable);
            assert!(o.results.is_empty());
            assert!(o.message.contains("not available in this build"));
        }
    }
}
