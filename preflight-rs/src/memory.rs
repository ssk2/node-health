//! memory_pattern: write patterns over a buffer and read them back.
//!
//! Three patterns, each followed by its bitwise inverse so every bit of
//! every word holds both a 0 and a 1:
//!
//!   - walking ones: one set bit per word, moving with the address, which
//!     finds stuck-at and coupled bits;
//!   - address in address: each word holds its own offset, which finds
//!     addressing faults (two addresses reaching one cell);
//!   - random from the seed, which finds data-dependent faults.
//!
//! The buffer is split between threads for both the write and the verify
//! pass. The result is one for the node: user space cannot say which DIMM a
//! virtual address is on (see README.md).

use std::hint::black_box;
use std::time::Instant;

use serde_json::json;

use crate::budget::{Budget, Stop};
use crate::checks::{failure, MEMORY_PATTERN};
use crate::prng::{hex, stream};
use crate::schema::{finite, CheckResult, Outcome, Status, NODE_LEVEL};

pub const DEFAULT_BYTES: u64 = 256 << 20;
/// Miscompares listed in the details; the count is always complete.
const MAX_LISTED: usize = 16;
/// Words between looks at the budget (512 KiB).
const BLOCK_WORDS: usize = 1 << 16;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Pattern {
    WalkingOnes,
    Address,
    Random,
}

impl Pattern {
    pub const ALL: [Pattern; 3] = [Pattern::WalkingOnes, Pattern::Address, Pattern::Random];

    pub fn name(self) -> &'static str {
        match self {
            Pattern::WalkingOnes => "walking_ones",
            Pattern::Address => "address",
            Pattern::Random => "random",
        }
    }

    /// The word that belongs at word `index` of the buffer.
    #[inline]
    pub fn word(self, index: u64, seed: u64, inverted: bool) -> u64 {
        let w = match self {
            Pattern::WalkingOnes => 1u64 << (index % 64),
            Pattern::Address => index.wrapping_mul(8),
            Pattern::Random => stream(seed, index),
        };
        if inverted {
            !w
        } else {
            w
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Miscompare {
    pub pattern: Pattern,
    pub inverted: bool,
    /// Byte offset of the word in the buffer.
    pub offset: u64,
    pub expected: u64,
    pub actual: u64,
}

impl Miscompare {
    fn json(&self) -> serde_json::Value {
        let xor = self.expected ^ self.actual;
        json!({
            "pattern": self.pattern.name(),
            "inverted": self.inverted,
            "offset": self.offset,
            "expected": hex(self.expected),
            "actual": hex(self.actual),
            "xor": hex(xor),
            "bits_different": xor.count_ones(),
        })
    }
}

/// One pass over the buffer.
#[derive(Clone, Copy, Debug)]
pub struct Pass {
    pub pattern: Pattern,
    pub inverted: bool,
    pub seed: u64,
    pub threads: usize,
}

fn chunk_len(words: usize, threads: usize) -> usize {
    words.div_ceil(threads.max(1)).max(1)
}

/// Fills the buffer with the pattern. Returns false if the budget stopped it.
pub fn write(buf: &mut [u64], pass: Pass, budget: &Budget) -> bool {
    let len = chunk_len(buf.len(), pass.threads);
    std::thread::scope(|s| {
        let handles: Vec<_> = buf
            .chunks_mut(len)
            .enumerate()
            .map(|(n, chunk)| {
                s.spawn(move || {
                    let mut index = (n * len) as u64;
                    for block in chunk.chunks_mut(BLOCK_WORDS) {
                        if budget.stop().is_some() {
                            return false;
                        }
                        for w in block {
                            *w = pass.pattern.word(index, pass.seed, pass.inverted);
                            index += 1;
                        }
                    }
                    true
                })
            })
            .collect();
        // Join every writer before judging: all() alone would stop at the
        // first one that was cut short.
        let done: Vec<bool> = handles
            .into_iter()
            .map(|h| h.join().expect("memory writer panicked"))
            .collect();
        done.into_iter().all(|d| d)
    })
}

/// What a verify pass found.
#[derive(Debug, Default)]
pub struct Verified {
    /// The first few miscompares, in address order.
    pub listed: Vec<Miscompare>,
    pub count: u64,
    /// False if the budget stopped the pass.
    pub finished: bool,
}

/// Compares the buffer with the pattern.
pub fn verify(buf: &[u64], pass: Pass, budget: &Budget) -> Verified {
    let len = chunk_len(buf.len(), pass.threads);
    let parts: Vec<Verified> = std::thread::scope(|s| {
        let handles: Vec<_> = buf
            .chunks(len)
            .enumerate()
            .map(|(n, chunk)| {
                s.spawn(move || {
                    let mut out = Verified {
                        finished: true,
                        ..Verified::default()
                    };
                    let mut index = (n * len) as u64;
                    for block in chunk.chunks(BLOCK_WORDS) {
                        if budget.stop().is_some() {
                            out.finished = false;
                            break;
                        }
                        for actual in block {
                            let expected = pass.pattern.word(index, pass.seed, pass.inverted);
                            if *actual != expected {
                                out.count += 1;
                                if out.listed.len() < MAX_LISTED {
                                    out.listed.push(Miscompare {
                                        pattern: pass.pattern,
                                        inverted: pass.inverted,
                                        offset: index * 8,
                                        expected,
                                        actual: *actual,
                                    });
                                }
                            }
                            index += 1;
                        }
                    }
                    out
                })
            })
            .collect();
        handles
            .into_iter()
            .map(|h| h.join().expect("memory verifier panicked"))
            .collect()
    });
    let mut all = Verified {
        finished: true,
        ..Verified::default()
    };
    for p in parts {
        all.count += p.count;
        all.finished &= p.finished;
        all.listed.extend(p.listed);
    }
    all.listed.truncate(MAX_LISTED);
    all
}

pub struct Config {
    pub bytes: u64,
    pub threads: usize,
    pub seed: u64,
    /// Fail below this bandwidth. None reports the bandwidth only.
    pub min_gbps: Option<f64>,
    /// Injected fault: flip this bit of the middle word after the first
    /// write pass.
    pub flip_bit: Option<u32>,
}

pub fn run(cfg: &Config, budget: &Budget) -> Outcome {
    let words = (cfg.bytes / 8) as usize;
    if words == 0 {
        return Outcome::stopped(Status::Error, "--memory-bytes must be at least 8");
    }
    let mut buf: Vec<u64> = Vec::new();
    if buf.try_reserve_exact(words).is_err() {
        return Outcome::stopped(
            Status::Error,
            format!("could not allocate {} bytes", words as u64 * 8),
        );
    }
    let bytes = words as u64 * 8;
    let threads = cfg.threads.max(1);

    let mut listed: Vec<Miscompare> = Vec::new();
    let mut count = 0u64;
    let (mut write_secs, mut read_secs) = (0.0f64, 0.0f64);
    let mut passes = 0u64;
    let mut stopped = false;
    let mut flip = cfg.flip_bit;

    // Touching the pages for the first time can take a while on a large
    // buffer, so it is done in steps that look at the budget. The capacity
    // is already reserved; this never reallocates.
    while buf.len() < words && !stopped {
        if budget.stop().is_some() {
            stopped = true;
        } else {
            buf.resize(words.min(buf.len() + 64 * BLOCK_WORDS), 0);
        }
    }

    'passes: for pattern in Pattern::ALL {
        for inverted in [false, true] {
            if stopped {
                break 'passes;
            }
            let pass = Pass {
                pattern,
                inverted,
                seed: cfg.seed,
                threads,
            };
            let t = Instant::now();
            if !write(&mut buf, pass, budget) {
                stopped = true;
                break 'passes;
            }
            write_secs += t.elapsed().as_secs_f64();
            if let Some(bit) = flip.take() {
                buf[words / 2] ^= 1u64 << (bit % 64);
            }
            // The compiler must not assume the buffer still holds what was
            // just written: that is the thing under test.
            black_box(&mut buf);
            let t = Instant::now();
            let v = verify(&buf, pass, budget);
            count += v.count;
            for m in v.listed {
                if listed.len() < MAX_LISTED {
                    listed.push(m);
                }
            }
            if !v.finished {
                stopped = true;
                break 'passes;
            }
            read_secs += t.elapsed().as_secs_f64();
            passes += 1;
        }
    }
    drop(buf);

    let stop = stopped.then(|| budget.stop().unwrap_or(Stop::TimedOut));
    if stop == Some(Stop::Cancelled) {
        return Outcome::stopped(Status::Cancelled, "cancelled during the memory test");
    }
    if stopped && count == 0 {
        return Outcome::stopped(
            Status::TimedOut,
            format!(
                "{passes} of 6 passes over {bytes} bytes finished within the time budget of {:?}; \
                 raise --time-budget or lower --memory-bytes",
                budget.limit()
            ),
        );
    }

    let gbps = |secs: f64| {
        if secs > 0.0 {
            (passes * bytes) as f64 / secs / 1e9
        } else {
            0.0
        }
    };
    let total_secs = write_secs + read_secs;
    let bandwidth = if total_secs > 0.0 {
        (2 * passes * bytes) as f64 / total_secs / 1e9
    } else {
        0.0
    };

    let mut res = CheckResult::new(MEMORY_PATTERN, NODE_LEVEL);
    res.value = finite(bandwidth);
    res.threshold = cfg.min_gbps;
    res.unit = "GB/s".into();
    res.injected = cfg.flip_bit.is_some();
    res.detail("bytes", bytes);
    res.detail("threads", threads as u64);
    res.detail("seed", cfg.seed);
    res.detail("passes", passes);
    res.detail("write_gbps", finite(gbps(write_secs)));
    res.detail("read_gbps", finite(gbps(read_secs)));
    res.detail("miscompares", count);
    if count > 0 {
        res.detail(
            "first_miscompares",
            listed.iter().map(Miscompare::json).collect::<Vec<_>>(),
        );
        res.fail(failure::MEMORY_MISCOMPARE);
    }
    if !stopped {
        if let Some(min) = cfg.min_gbps {
            if bandwidth < min {
                res.fail(failure::MEMORY_BANDWIDTH_LOW);
            }
        }
    }
    Outcome {
        // A fault found before the budget ran out is still a fault.
        status: if stopped {
            Status::TimedOut
        } else {
            Status::Completed
        },
        message: if stopped {
            format!(
                "stopped after {passes} of 6 passes by the time budget of {:?}, with {count} miscompares found",
                budget.limit()
            )
        } else {
            String::new()
        },
        results: vec![res],
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;

    fn long() -> Budget {
        Budget::of(Duration::from_secs(600))
    }

    fn config(bytes: u64) -> Config {
        Config {
            bytes,
            threads: 4,
            seed: 7,
            min_gbps: None,
            flip_bit: None,
        }
    }

    #[test]
    fn patterns_are_what_they_say() {
        assert_eq!(Pattern::WalkingOnes.word(0, 0, false), 1);
        assert_eq!(Pattern::WalkingOnes.word(63, 0, false), 1 << 63);
        assert_eq!(Pattern::WalkingOnes.word(64, 0, false), 1);
        assert_eq!(Pattern::WalkingOnes.word(1, 0, true), !2);
        assert_eq!(Pattern::Address.word(5, 0, false), 40);
        assert_eq!(Pattern::Address.word(5, 0, true), !40);
        assert_ne!(
            Pattern::Random.word(5, 1, false),
            Pattern::Random.word(5, 2, false)
        );
        assert_eq!(
            Pattern::Random.word(5, 1, true),
            !Pattern::Random.word(5, 1, false)
        );
    }

    #[test]
    fn every_pattern_detects_a_single_flipped_bit() {
        // An odd length, so chunks are uneven, over several blocks.
        let words = 3 * BLOCK_WORDS + 1234;
        let mut buf = vec![0u64; words];
        for pattern in Pattern::ALL {
            for inverted in [false, true] {
                for threads in [1, 3, 8] {
                    let pass = Pass {
                        pattern,
                        inverted,
                        seed: 42,
                        threads,
                    };
                    assert!(write(&mut buf, pass, &long()));
                    let clean = verify(&buf, pass, &long());
                    assert!(clean.finished);
                    assert_eq!(clean.count, 0, "{pattern:?} inverted={inverted}");

                    for (word, bit) in [(0usize, 0u32), (words / 2, 31), (words - 1, 63)] {
                        buf[word] ^= 1 << bit;
                        let v = verify(&buf, pass, &long());
                        assert_eq!(v.count, 1, "{pattern:?} inverted={inverted} word {word}");
                        let m = &v.listed[0];
                        assert_eq!(m.offset, word as u64 * 8);
                        assert_eq!(m.expected ^ m.actual, 1 << bit);
                        assert_eq!((m.pattern, m.inverted), (pattern, inverted));
                        buf[word] ^= 1 << bit;
                    }
                }
            }
        }
    }

    #[test]
    fn verify_lists_only_the_first_miscompares_but_counts_all() {
        let mut buf = vec![0u64; 4096];
        let pass = Pass {
            pattern: Pattern::Address,
            inverted: false,
            seed: 0,
            threads: 2,
        };
        assert!(write(&mut buf, pass, &long()));
        for w in buf.iter_mut().take(100) {
            *w ^= 0xFF;
        }
        let v = verify(&buf, pass, &long());
        assert_eq!(v.count, 100);
        assert_eq!(v.listed.len(), MAX_LISTED);
        assert_eq!(v.listed[0].offset, 0);
    }

    #[test]
    fn a_clean_run_passes_and_reports_bandwidth() {
        let o = run(&config(4 << 20), &long());
        assert_eq!(o.status, Status::Completed);
        assert_eq!(o.results.len(), 1);
        let r = &o.results[0];
        assert!(r.passed, "{r:?}");
        assert_eq!((r.device.as_str(), r.unit.as_str()), ("*", "GB/s"));
        assert!(r.value.unwrap() > 0.0);
        assert_eq!(r.threshold, None);
        assert_eq!(r.details["passes"], 6);
        assert_eq!(r.details["miscompares"], 0);
        assert!(!r.injected);
    }

    #[test]
    fn an_injected_flip_is_reported_with_offset_and_bit() {
        let mut cfg = config(1 << 20);
        cfg.flip_bit = Some(9);
        let o = run(&cfg, &long());
        assert_eq!(o.status, Status::Completed);
        let r = &o.results[0];
        assert!(!r.passed && r.injected);
        assert_eq!(r.failure.as_deref(), Some(failure::MEMORY_MISCOMPARE));
        assert_eq!(r.details["miscompares"], 1);
        let m = &r.details["first_miscompares"][0];
        assert_eq!(m["offset"], (1u64 << 20) / 2);
        assert_eq!(m["xor"], hex(1 << 9));
        assert_eq!(m["bits_different"], 1);
        assert_eq!(m["pattern"], "walking_ones");
        assert_eq!(m["inverted"], false);
    }

    #[test]
    fn bandwidth_below_the_threshold_fails() {
        let mut cfg = config(1 << 20);
        cfg.min_gbps = Some(1e9);
        let o = run(&cfg, &long());
        let r = &o.results[0];
        assert_eq!(r.failure.as_deref(), Some(failure::MEMORY_BANDWIDTH_LOW));
        assert_eq!(r.threshold, Some(1e9));

        cfg.min_gbps = Some(1e-9);
        assert!(run(&cfg, &long()).results[0].passed);
    }

    #[test]
    fn time_budget_is_honoured() {
        let o = run(&config(64 << 20), &Budget::of(Duration::ZERO));
        assert_eq!(o.status, Status::TimedOut);
        assert!(o.results.is_empty());
        assert!(o.message.contains("0 of 6 passes"), "{}", o.message);

        // A real deadline in the middle of a run that would take far longer.
        let start = Instant::now();
        let o = run(&config(1 << 30), &Budget::of(Duration::from_millis(50)));
        assert_eq!(o.status, Status::TimedOut);
        assert!(o.results.is_empty());
        assert!(start.elapsed() < Duration::from_secs(5));
    }

    #[test]
    fn too_small_or_impossible_sizes_are_errors() {
        assert_eq!(run(&config(7), &long()).status, Status::Error);
        assert_eq!(run(&config(u64::MAX / 2), &long()).status, Status::Error);
    }
}
