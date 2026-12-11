//! The GPU stressors: HBM pattern and bandwidth, a known-answer matmul,
//! a power and thermal soak, peer-to-peer copies, and DCGM diagnostics.
//!
//! The stressors are written against the `Backend` and `Device` traits and
//! hold all the judging. `cuda` implements the traits on the NVIDIA driver
//! (libcuda.so.1 and libnvidia-ml.so.1, loaded at run time) and is the only
//! unsafe code here; `fake` implements them on the CPU for the unit tests.
//! `workload` is the CPU reference of what the kernels compute, which is
//! where the known answers come from.

use std::sync::Barrier;

use crate::checks::failure;
use crate::memory::Pattern;
use crate::schema::{CheckResult, Outcome, Status};

#[allow(unsafe_code)]
pub mod cuda;
pub mod dcgm;
#[cfg(test)]
pub mod fake;
pub mod hbm;
pub mod nvlink;
pub mod soak;
pub mod tensor;
pub mod workload;

/// Miscompares listed in a result's details; the count is always complete.
pub const MAX_LISTED: usize = 16;

pub const DEFAULT_SLOW_FRACTION: f64 = 0.5;

/// One GPU as the report names it.
#[derive(Clone, Debug, PartialEq)]
pub struct DeviceInfo {
    /// The N of `gpu<N>`: the NVML index, which is what node-monitor and
    /// nvidia-smi use. The CUDA ordinal when NVML is not there.
    pub index: usize,
    pub name: String,
    /// `GPU-xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx`, as NVML prints it.
    pub uuid: String,
    pub total_bytes: u64,
}

impl DeviceInfo {
    pub fn id(&self) -> String {
        format!("gpu{}", self.index)
    }
}

/// A device allocation. Only the device that made it can use it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Buf {
    pub handle: u64,
    pub bytes: u64,
}

impl Buf {
    pub fn words(&self) -> u64 {
        self.bytes / 8
    }
}

/// `words` words of `buf` starting at word `at`, holding the pattern words
/// of index `index_base` onwards.
#[derive(Clone, Copy, Debug)]
pub struct Span {
    pub buf: Buf,
    pub at: u64,
    pub words: u64,
    pub index_base: u64,
}

/// Which pattern a span holds. The words are `memory::Pattern::word`.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Fill {
    pub pattern: Pattern,
    pub inverted: bool,
    pub seed: u64,
}

impl Fill {
    pub fn word(&self, index: u64) -> u64 {
        self.pattern.word(index, self.seed, self.inverted)
    }
}

/// What a verify kernel found in one span.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Mismatches {
    pub count: u64,
    /// Up to the requested number of (pattern index, word read), in no
    /// particular order.
    pub listed: Vec<(u64, u64)>,
}

/// One NVML sample. A field the driver would not give is None.
#[derive(Clone, Copy, Debug, Default, PartialEq)]
pub struct Telemetry {
    pub temperature_c: Option<f64>,
    pub power_w: Option<f64>,
    /// NVML's clocks-throttle-reasons bit mask.
    pub throttle_reasons: Option<u64>,
    pub utilization_pct: Option<f64>,
}

#[derive(Clone, Copy, Debug, Default, PartialEq)]
pub struct Limits {
    /// The temperature at which the GPU slows itself down.
    pub slowdown_temp_c: Option<f64>,
    pub power_limit_w: Option<f64>,
}

/// A wrong word in one element of a matmul round, for fault injection.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Flip {
    pub element: u64,
    pub mask: u64,
}

/// The GPUs of this node and what can be done between them.
pub trait Backend: Sync {
    type Device: Device;

    /// The driver, for the report.
    fn description(&self) -> String;
    /// Ascending by index.
    fn devices(&self) -> &[DeviceInfo];
    /// Opens the device at position `at` of `devices()`.
    fn open(&self, at: usize) -> Result<Self::Device, String>;
    /// None when there is no NVML.
    fn telemetry(&self, at: usize) -> Option<Telemetry>;
    fn limits(&self, at: usize) -> Limits;
    /// Whether `from` can address `to`'s memory directly (over NVLink or
    /// PCIe) rather than through the host. None when the driver will not say.
    fn peer_access(&self, from: usize, to: usize) -> Option<bool>;
    /// Copies `bytes` from the start of `src_buf` on `src` to the start of
    /// `dst_buf` on `dst`, and waits for it.
    fn copy_peer(
        &self,
        dst: &mut Self::Device,
        dst_buf: Buf,
        src: &mut Self::Device,
        src_buf: Buf,
        bytes: u64,
    ) -> Result<(), String>;
}

/// One opened GPU. Every call returns when the GPU has finished the work.
pub trait Device: Send {
    fn free_bytes(&mut self) -> Result<u64, String>;
    fn alloc(&mut self, bytes: u64) -> Result<Buf, String>;
    fn release(&mut self, buf: Buf);
    fn fill(&mut self, span: Span, fill: Fill) -> Result<(), String>;
    fn verify(&mut self, span: Span, fill: Fill, max_listed: usize) -> Result<Mismatches, String>;
    /// XORs one word of the buffer with `mask` (fault injection).
    fn xor_word(&mut self, buf: Buf, word: u64, mask: u64) -> Result<(), String>;
    /// Copies `words` words within one buffer.
    fn copy(&mut self, buf: Buf, dst: u64, src: u64, words: u64) -> Result<(), String>;
    /// One matmul round (see `workload`): the n row sums.
    fn matmul(&mut self, n: u32, seed: u64, flip: Option<Flip>) -> Result<Vec<u64>, String>;
}

/// The outcome of a GPU check when there is no usable backend.
pub fn unavailable(check: &str, why: &str) -> Outcome {
    Outcome::stopped(
        Status::Unavailable,
        format!("{check} is not available: {why}"),
    )
}

/// A result for `info` carrying what identifies the GPU.
pub fn result_for(check: &str, info: &DeviceInfo) -> CheckResult {
    let mut r = CheckResult::new(check, &info.id());
    r.detail("name", info.name.clone());
    r.detail("uuid", info.uuid.clone());
    r
}

/// A GPU that returned an error in the middle of a stressor has failed it:
/// a GPU that falls off the bus or reports an uncorrectable error under load
/// is a finding, not a check that could not run.
pub fn device_error(check: &str, info: &DeviceInfo, error: &str) -> CheckResult {
    let mut r = result_for(check, info);
    r.detail("error", error);
    r.fail(failure::GPU_DEVICE_ERROR);
    r
}

/// Opens every device on its own thread and runs `work` on each, all
/// starting together. One entry per device, in order.
pub fn on_every_device<B, T, F>(backend: &B, work: F) -> Vec<Result<T, String>>
where
    B: Backend,
    T: Send,
    F: Fn(usize, &mut B::Device) -> Result<T, String> + Sync,
{
    let n = backend.devices().len();
    let barrier = Barrier::new(n);
    let (work, barrier) = (&work, &barrier);
    std::thread::scope(|s| {
        let handles: Vec<_> = (0..n)
            .map(|at| {
                s.spawn(move || {
                    let opened = backend.open(at);
                    barrier.wait();
                    let mut device = opened?;
                    work(at, &mut device)
                })
            })
            .collect();
        handles
            .into_iter()
            .map(|h| h.join().expect("GPU worker panicked"))
            .collect()
    })
}

/// The middle value, the upper one of the two when the count is even: with
/// two GPUs the healthy one is the yardstick for the other.
pub fn upper_median(values: &[f64]) -> f64 {
    let mut v = values.to_vec();
    v.sort_by(f64::total_cmp);
    v.get(v.len() / 2).copied().unwrap_or(0.0)
}

/// The value more than half of `values` share.
pub fn majority(values: &[u64]) -> Option<u64> {
    let mut sorted = values.to_vec();
    sorted.sort_unstable();
    let candidate = *sorted.get(sorted.len() / 2)?;
    let count = sorted.iter().filter(|d| **d == candidate).count();
    (count * 2 > sorted.len()).then_some(candidate)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn upper_median_and_majority() {
        assert_eq!(upper_median(&[]), 0.0);
        assert_eq!(upper_median(&[3.0, 1.0, 2.0]), 2.0);
        assert_eq!(upper_median(&[1.0, 4.0]), 4.0);
        assert_eq!(upper_median(&[4.0, 1.0, 2.0, 3.0]), 3.0);
        assert_eq!(majority(&[1, 2, 1]), Some(1));
        assert_eq!(majority(&[1, 2]), None);
        assert_eq!(majority(&[7]), Some(7));
        assert_eq!(majority(&[]), None);
    }
}
