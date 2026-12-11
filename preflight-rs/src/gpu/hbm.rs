//! gpu_hbm_bandwidth: pattern test and bandwidth of each GPU's memory.
//!
//! Most of each GPU's free memory is filled with the same patterns as
//! memory_pattern (walking ones, address in address, random from the seed,
//! each followed by its inverse) by a kernel, and verified by another kernel
//! on the GPU, so nothing crosses the PCIe bus but a count and the first few
//! words that differ. Then the first half of the buffer is copied to the
//! second half device-to-device, timed, and verified. Every GPU is tested at
//! the same time, each on its own thread.

use std::time::Instant;

use serde_json::{json, Value};

use super::{
    device_error, on_every_device, result_for, Backend, Buf, Device, Fill, Mismatches, Span,
    MAX_LISTED,
};
use crate::budget::{Budget, Stop};
use crate::checks::{failure, GPU_HBM_BANDWIDTH};
use crate::memory::Pattern;
use crate::prng::hex;
use crate::schema::{finite, CheckResult, Outcome, Status};

pub const DEFAULT_FRACTION: f64 = 0.9;
/// Words per kernel launch (1 GiB): the budget is looked at between
/// launches, and an H100 takes a few milliseconds over each.
pub const CHUNK_WORDS: u64 = 1 << 27;
/// Three patterns, each with its inverse.
const PASSES: u64 = 6;

#[derive(Clone, Debug)]
pub struct Config {
    /// The share of each GPU's free memory to test, 0 < f <= 1.
    pub fraction: f64,
    pub seed: u64,
    /// Fail below this bandwidth. None reports the bandwidth only.
    pub min_gbps: Option<f64>,
    /// Injected faults: (position in `devices()`, bit to flip in the middle
    /// word after the first write pass).
    pub flips: Vec<(usize, u32)>,
    pub chunk_words: u64,
}

/// A word that read back differently.
#[derive(Clone, Debug, PartialEq, Eq)]
struct Miscompare {
    /// "pattern" for a write-and-verify pass, "copy" for the copy.
    phase: &'static str,
    fill: Fill,
    /// Byte offset in the test buffer.
    offset: u64,
    expected: u64,
    actual: u64,
}

impl Miscompare {
    fn json(&self) -> Value {
        let xor = self.expected ^ self.actual;
        json!({
            "phase": self.phase,
            "pattern": self.fill.pattern.name(),
            "inverted": self.fill.inverted,
            "offset": self.offset,
            "expected": hex(self.expected),
            "actual": hex(self.actual),
            "xor": hex(xor),
            "bits_different": xor.count_ones(),
        })
    }
}

/// What one GPU's run measured.
#[derive(Debug, Default)]
struct Run {
    bytes: u64,
    free_bytes: u64,
    passes: u64,
    write_secs: f64,
    read_secs: f64,
    copy_secs: f64,
    copied_bytes: u64,
    count: u64,
    listed: Vec<Miscompare>,
    stopped: bool,
    injected: bool,
}

impl Run {
    fn note(&mut self, found: Mismatches, phase: &'static str, fill: Fill, offset_of_index: u64) {
        self.count += found.count;
        let mut listed = found.listed;
        listed.sort_unstable();
        for (index, actual) in listed {
            if self.listed.len() < MAX_LISTED {
                self.listed.push(Miscompare {
                    phase,
                    fill,
                    offset: (index + offset_of_index) * 8,
                    expected: fill.word(index),
                    actual,
                });
            }
        }
    }
}

/// Allocates `fraction` of the free memory, a little less each time the
/// driver refuses: the free figure does not allow for its own bookkeeping.
fn allocate<D: Device>(device: &mut D, fraction: f64, run: &mut Run) -> Result<Buf, String> {
    run.free_bytes = device.free_bytes()?;
    let mut want = (run.free_bytes as f64 * fraction) as u64;
    let mut last = String::new();
    for _ in 0..6 {
        // A whole number of 16-byte pairs, so the buffer halves evenly.
        let bytes = want & !15;
        if bytes < 16 {
            break;
        }
        match device.alloc(bytes) {
            Ok(buf) => return Ok(buf),
            Err(e) => last = e,
        }
        want = (want as f64 * 0.95) as u64;
    }
    Err(format!(
        "could not allocate {:.0}% of the {} free bytes: {last}",
        fraction * 100.0,
        run.free_bytes
    ))
}

fn test<D: Device>(
    device: &mut D,
    cfg: &Config,
    flip: Option<u32>,
    budget: &Budget,
) -> Result<Run, String> {
    let mut run = Run {
        injected: flip.is_some(),
        ..Run::default()
    };
    let buf = allocate(device, cfg.fraction, &mut run)?;
    let result = passes(device, buf, cfg, flip, budget, &mut run);
    device.release(buf);
    result.map(|()| run)
}

fn passes<D: Device>(
    device: &mut D,
    buf: Buf,
    cfg: &Config,
    mut flip: Option<u32>,
    budget: &Budget,
    run: &mut Run,
) -> Result<(), String> {
    let words = buf.words();
    run.bytes = words * 8;
    let chunk = cfg.chunk_words.max(1);
    // Spans of at most `chunk` words covering words [from, from + len) of
    // the buffer, holding the pattern from index `index_base` on.
    let spans = |from: u64, len: u64, index_base: u64| {
        (0..len.div_ceil(chunk)).map(move |c| {
            let start = c * chunk;
            Span {
                buf,
                at: from + start,
                words: chunk.min(len - start),
                index_base: index_base + start,
            }
        })
    };
    let mut last = None;
    for pattern in Pattern::ALL {
        for inverted in [false, true] {
            let fill = Fill {
                pattern,
                inverted,
                seed: cfg.seed,
            };
            let t = Instant::now();
            for span in spans(0, words, 0) {
                if budget.stop().is_some() {
                    run.stopped = true;
                    return Ok(());
                }
                device.fill(span, fill)?;
            }
            run.write_secs += t.elapsed().as_secs_f64();
            if let Some(bit) = flip.take() {
                device.xor_word(buf, words / 2, 1u64 << (bit % 64))?;
            }
            let t = Instant::now();
            for span in spans(0, words, 0) {
                if budget.stop().is_some() {
                    run.stopped = true;
                    return Ok(());
                }
                let found = device.verify(span, fill, MAX_LISTED)?;
                run.note(found, "pattern", fill, 0);
            }
            run.read_secs += t.elapsed().as_secs_f64();
            run.passes += 1;
            last = Some(fill);
        }
    }

    // The buffer now holds the last pattern. Copy its first half over the
    // second, and check that the second half is now the first.
    let (half, fill) = (words / 2, last.expect("six passes ran"));
    let t = Instant::now();
    for span in spans(0, half, 0) {
        if budget.stop().is_some() {
            run.stopped = true;
            return Ok(());
        }
        device.copy(buf, half + span.at, span.at, span.words)?;
        run.copied_bytes += span.words * 8;
    }
    run.copy_secs = t.elapsed().as_secs_f64();
    for span in spans(half, half, 0) {
        if budget.stop().is_some() {
            run.stopped = true;
            return Ok(());
        }
        let found = device.verify(span, fill, MAX_LISTED)?;
        run.note(found, "copy", fill, half);
    }
    Ok(())
}

fn rate(bytes: u64, secs: f64) -> f64 {
    if secs > 0.0 {
        bytes as f64 / secs / 1e9
    } else {
        0.0
    }
}

pub fn run<B: Backend>(backend: &B, cfg: &Config, budget: &Budget) -> Outcome {
    let runs = on_every_device(backend, |at, device| {
        let flip = cfg
            .flips
            .iter()
            .find(|(d, _)| *d == at)
            .map(|(_, bit)| *bit);
        test(device, cfg, flip, budget)
    });
    let stop = budget.stop();
    if stop == Some(Stop::Cancelled) {
        return Outcome::stopped(Status::Cancelled, "cancelled during the GPU memory test");
    }

    let mut results: Vec<CheckResult> = Vec::new();
    let mut stopped = Vec::new();
    for (info, run) in backend.devices().iter().zip(runs) {
        let run = match run {
            Ok(run) => run,
            Err(e) => {
                results.push(device_error(GPU_HBM_BANDWIDTH, info, &e));
                continue;
            }
        };
        if run.stopped {
            stopped.push(format!(
                "{} after {} of {PASSES} passes",
                info.id(),
                run.passes
            ));
            if run.count == 0 {
                // No verdict on this GPU.
                continue;
            }
        }
        // Traffic through the memory during the copy: every byte copied is
        // read once and written once.
        let bandwidth = 2.0 * rate(run.copied_bytes, run.copy_secs);
        let mut res = result_for(GPU_HBM_BANDWIDTH, info);
        res.unit = "GB/s".into();
        res.threshold = cfg.min_gbps;
        res.injected = run.injected;
        res.detail("bytes", run.bytes);
        res.detail("free_bytes", run.free_bytes);
        res.detail("total_bytes", info.total_bytes);
        res.detail("seed", cfg.seed);
        res.detail("passes", run.passes);
        res.detail(
            "write_gbps",
            finite(rate(run.passes * run.bytes, run.write_secs)),
        );
        res.detail(
            "read_gbps",
            finite(rate(run.passes * run.bytes, run.read_secs)),
        );
        res.detail("miscompares", run.count);
        if run.count > 0 {
            res.detail(
                "first_miscompares",
                run.listed.iter().map(Miscompare::json).collect::<Vec<_>>(),
            );
            res.fail(failure::GPU_MEMORY_MISCOMPARE);
        }
        if !run.stopped {
            res.value = finite(bandwidth);
            res.detail("copy_gbps", finite(bandwidth / 2.0));
            if cfg.min_gbps.is_some_and(|min| bandwidth < min) {
                res.fail(failure::GPU_MEMORY_BANDWIDTH_LOW);
            }
        }
        results.push(res);
    }

    if stopped.is_empty() {
        return Outcome::completed(results);
    }
    // A fault found before the budget ran out is still a fault; a GPU that
    // passed what it got through has no verdict.
    results.retain(|r| !r.passed);
    Outcome {
        status: Status::TimedOut,
        message: format!(
            "the time budget of {:?} ran out ({}); raise --time-budget or lower --gpu-memory-fraction",
            budget.limit(),
            stopped.join(", ")
        ),
        results,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::gpu::fake::{Fake, FakeGpu};
    use std::time::Duration;

    fn config() -> Config {
        Config {
            fraction: DEFAULT_FRACTION,
            seed: 7,
            min_gbps: None,
            flips: Vec::new(),
            // Several launches per pass, the last one short.
            chunk_words: 1000,
        }
    }

    fn long() -> Budget {
        Budget::of(Duration::from_secs(600))
    }

    #[test]
    fn clean_gpus_pass_and_report_bandwidth() {
        let fake = Fake::new(vec![FakeGpu::default(), FakeGpu::default()]);
        let o = run(&fake, &config(), &long());
        assert_eq!(o.status, Status::Completed, "{}", o.message);
        assert_eq!(o.results.len(), 2);
        for (r, device) in o.results.iter().zip(["gpu0", "gpu1"]) {
            assert!(r.passed, "{r:?}");
            assert_eq!((r.device.as_str(), r.unit.as_str()), (device, "GB/s"));
            assert!(r.value.unwrap() > 0.0);
            assert_eq!(r.details["passes"], 6);
            assert_eq!(r.details["miscompares"], 0);
            // 90% of the fake's free memory, in whole 16-byte pairs.
            let free = r.details["free_bytes"].as_u64().unwrap();
            let bytes = r.details["bytes"].as_u64().unwrap();
            assert_eq!(bytes, ((free as f64 * 0.9) as u64) & !15);
            assert!(r.details["uuid"].as_str().unwrap().starts_with("GPU-"));
            assert!(!r.injected);
        }
        assert!(fake.leaked_buffers().is_empty());
    }

    #[test]
    fn an_injected_flip_fails_that_gpu_with_offset_and_bit() {
        let fake = Fake::new(vec![FakeGpu::default(), FakeGpu::default()]);
        let mut cfg = config();
        cfg.flips = vec![(1, 9)];
        let o = run(&fake, &cfg, &long());
        assert_eq!(o.status, Status::Completed);
        assert!(o.results[0].passed && !o.results[0].injected);
        let r = &o.results[1];
        assert!(!r.passed && r.injected);
        assert_eq!(r.failure.as_deref(), Some(failure::GPU_MEMORY_MISCOMPARE));
        assert_eq!(r.details["miscompares"], 1);
        let m = &r.details["first_miscompares"][0];
        let bytes = r.details["bytes"].as_u64().unwrap();
        assert_eq!(m["offset"], (bytes / 8 / 2) * 8);
        assert_eq!(m["xor"], hex(1 << 9));
        assert_eq!(m["bits_different"], 1);
        assert_eq!(m["pattern"], "walking_ones");
        assert_eq!(m["phase"], "pattern");
    }

    #[test]
    fn a_stuck_bit_is_found_by_the_patterns_that_clear_it() {
        // Bit 3 of word 4321 always reads 1.
        let fake = Fake::new(vec![FakeGpu {
            stuck_bits: vec![(4321, 1 << 3)],
            ..FakeGpu::default()
        }]);
        let o = run(&fake, &config(), &long());
        let r = &o.results[0];
        assert_eq!(r.failure.as_deref(), Some(failure::GPU_MEMORY_MISCOMPARE));
        assert!(!r.injected);
        // Three of the six passes expect a 0 there (walking ones, the
        // inverted address, and one of the two random passes), and each sees
        // it. If the last pass is one of them, the copy carries the wrong
        // word into the second half, where it is seen once more.
        let count = r.details["miscompares"].as_u64().unwrap();
        assert!((3..=4).contains(&count), "{count}");
        let listed = r.details["first_miscompares"].as_array().unwrap();
        assert_eq!(listed.len() as u64, count);
        let half = r.details["bytes"].as_u64().unwrap() / 2;
        for m in listed {
            let in_copy = m["phase"] == "copy";
            assert_eq!(m["offset"], 4321 * 8 + if in_copy { half } else { 0 });
            assert_eq!(m["xor"], hex(1 << 3));
        }
        assert_eq!(listed[0]["pattern"], "walking_ones");
    }

    #[test]
    fn a_copy_that_corrupts_is_found_in_the_copy_phase() {
        let fake = Fake::new(vec![FakeGpu {
            copy_xor: 1 << 60,
            ..FakeGpu::default()
        }]);
        let o = run(&fake, &config(), &long());
        let r = &o.results[0];
        assert_eq!(r.failure.as_deref(), Some(failure::GPU_MEMORY_MISCOMPARE));
        let first = &r.details["first_miscompares"][0];
        assert_eq!(first["phase"], "copy");
        assert_eq!(first["xor"], hex(1 << 60));
        let bytes = r.details["bytes"].as_u64().unwrap();
        assert!(first["offset"].as_u64().unwrap() >= bytes / 2);
    }

    #[test]
    fn bandwidth_below_the_threshold_fails() {
        let fake = Fake::new(vec![FakeGpu::default()]);
        let mut cfg = config();
        cfg.min_gbps = Some(1e9);
        let r = &run(&fake, &cfg, &long()).results[0];
        assert_eq!(
            r.failure.as_deref(),
            Some(failure::GPU_MEMORY_BANDWIDTH_LOW)
        );
        assert_eq!(r.threshold, Some(1e9));
        cfg.min_gbps = Some(1e-9);
        assert!(run(&fake, &cfg, &long()).results[0].passed);
    }

    #[test]
    fn a_gpu_that_errors_fails_alone() {
        let fake = Fake::new(vec![
            FakeGpu::default(),
            FakeGpu {
                fail_open: Some("CUDA_ERROR_ECC_UNCORRECTABLE (214)".into()),
                ..FakeGpu::default()
            },
            FakeGpu {
                fail_fill_after: Some(3),
                ..FakeGpu::default()
            },
        ]);
        let o = run(&fake, &config(), &long());
        assert_eq!(o.status, Status::Completed);
        assert!(o.results[0].passed);
        for r in &o.results[1..] {
            assert_eq!(r.failure.as_deref(), Some(failure::GPU_DEVICE_ERROR));
            assert!(r.details["error"].as_str().unwrap().contains("CUDA_ERROR"));
        }
        assert!(fake.leaked_buffers().is_empty());
    }

    #[test]
    fn the_time_budget_and_cancellation_are_honoured() {
        let fake = Fake::new(vec![FakeGpu::default()]);
        let o = run(&fake, &config(), &Budget::of(Duration::ZERO));
        assert_eq!(o.status, Status::TimedOut);
        assert!(o.results.is_empty());
        assert!(
            o.message.contains("gpu0 after 0 of 6 passes"),
            "{}",
            o.message
        );
        assert!(fake.leaked_buffers().is_empty());

        let cancel = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(true));
        let o = run(
            &fake,
            &config(),
            &Budget::new(Duration::from_secs(60), cancel),
        );
        assert_eq!(o.status, Status::Cancelled);
        assert!(o.results.is_empty());
    }

    #[test]
    fn a_fault_found_before_the_budget_ran_out_is_still_reported() {
        // Every launch takes a millisecond and there are 29 to a pass: the
        // stuck bit is seen within the first 60 or so, and the six passes
        // cannot finish in 300.
        let fake = Fake::new(vec![
            FakeGpu {
                stuck_bits: vec![(10, 1 << 1)],
                op_delay: Duration::from_millis(1),
                ..FakeGpu::default()
            },
            FakeGpu {
                op_delay: Duration::from_millis(1),
                ..FakeGpu::default()
            },
        ]);
        let o = run(&fake, &config(), &Budget::of(Duration::from_millis(300)));
        assert_eq!(o.status, Status::TimedOut);
        assert_eq!(o.results.len(), 1, "{:?}", o.results);
        assert_eq!(o.results[0].device, "gpu0");
        assert_eq!(
            o.results[0].failure.as_deref(),
            Some(failure::GPU_MEMORY_MISCOMPARE)
        );
        assert!(o.results[0].value.is_none());
    }

    #[test]
    fn memory_that_cannot_be_allocated_is_a_device_error() {
        let fake = Fake::new(vec![FakeGpu::default()]);
        let mut cfg = config();
        cfg.fraction = 1e-9;
        let r = &run(&fake, &cfg, &long()).results[0];
        assert_eq!(r.failure.as_deref(), Some(failure::GPU_DEVICE_ERROR));
    }
}
