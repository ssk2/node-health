//! gpu_nvlink_bandwidth: peer-to-peer copies between every ordered pair of
//! GPUs, one pair at a time, verified on the receiving GPU.
//!
//! On an HGX H100 board the GPUs reach each other over NVLink, and a copy
//! between two of them (cuMemcpyPeer) goes over that link. A pair far slower
//! than the others, or data that arrives changed, points at the link. With
//! fewer than two GPUs there is no pair to test and the check is
//! unavailable.

use std::time::Instant;

use serde_json::{json, Value};

use super::{upper_median, Backend, Buf, Device, DeviceInfo, Fill, Span, MAX_LISTED};
use crate::budget::{Budget, Stop};
use crate::checks::{failure, GPU_NVLINK_BANDWIDTH};
use crate::memory::Pattern;
use crate::prng::{hex, stream};
use crate::schema::{finite, CheckResult, Outcome, Status};

pub const DEFAULT_BYTES: u64 = 1 << 30;
/// Copies per pair. The first is not timed: it sets up the peer mapping.
const COPIES: u32 = 4;

#[derive(Clone, Debug)]
pub struct Config {
    /// Bytes per copy. Less is used on a GPU with less free memory.
    pub bytes: u64,
    pub seed: u64,
    /// Fail a pair below this bandwidth. None is no limit.
    pub min_gbps: Option<f64>,
    /// A pair below this fraction of the pairs' median bandwidth is slow.
    pub slow_fraction: f64,
    /// Injected faults: (position in `devices()` of the receiving GPU, bit
    /// to flip in the middle word of what arrived).
    pub flips: Vec<(usize, u32)>,
}

/// What one ordered pair measured.
#[derive(Debug, Default)]
struct Pair {
    bytes: u64,
    timed_copies: u32,
    seconds: f64,
    miscompares: u64,
    listed: Vec<Value>,
    injected: bool,
}

struct Opened<D> {
    device: D,
    buf: Buf,
}

fn pair_id(src: &DeviceInfo, dst: &DeviceInfo) -> String {
    format!("{}-{}", src.id(), dst.id())
}

/// Copies src's buffer to dst's several times and verifies what arrived.
/// None when the budget stopped it.
fn copy_pair<B: Backend>(
    backend: &B,
    cfg: &Config,
    (src_at, src): (usize, &mut Opened<B::Device>),
    (dst_at, dst): (usize, &mut Opened<B::Device>),
    budget: &Budget,
) -> Result<Option<Pair>, String> {
    let words = src.buf.words().min(dst.buf.words());
    let flip = cfg
        .flips
        .iter()
        .find(|(d, _)| *d == dst_at)
        .map(|(_, b)| *b);
    let mut pair = Pair {
        bytes: words * 8,
        injected: flip.is_some(),
        ..Pair::default()
    };
    // A different pattern for every pair, so that data left over from the
    // pair before cannot pass for this one's.
    let fill = Fill {
        pattern: Pattern::Random,
        inverted: false,
        seed: stream(cfg.seed, (src_at as u64) << 32 | dst_at as u64),
    };
    let span = |buf: Buf| Span {
        buf,
        at: 0,
        words,
        index_base: 0,
    };
    src.device
        .fill(span(src.buf), fill)
        .map_err(|e| format!("on the sending GPU: {e}"))?;
    for copy in 0..COPIES {
        if budget.stop().is_some() {
            return Ok(None);
        }
        let t = Instant::now();
        backend.copy_peer(
            &mut dst.device,
            dst.buf,
            &mut src.device,
            src.buf,
            words * 8,
        )?;
        if copy > 0 {
            pair.seconds += t.elapsed().as_secs_f64();
            pair.timed_copies += 1;
        }
    }
    if let Some(bit) = flip {
        dst.device
            .xor_word(dst.buf, words / 2, 1u64 << (bit % 64))?;
    }
    let found = dst.device.verify(span(dst.buf), fill, MAX_LISTED)?;
    pair.miscompares = found.count;
    let mut listed = found.listed;
    listed.sort_unstable();
    pair.listed = listed
        .into_iter()
        .map(|(index, actual)| {
            let expected = fill.word(index);
            json!({
                "offset": index * 8,
                "expected": hex(expected),
                "actual": hex(actual),
                "xor": hex(expected ^ actual),
                "bits_different": (expected ^ actual).count_ones(),
            })
        })
        .collect();
    Ok(Some(pair))
}

pub fn run<B: Backend>(backend: &B, cfg: &Config, budget: &Budget) -> Outcome {
    let infos = backend.devices();
    if infos.len() < 2 {
        return super::unavailable(
            GPU_NVLINK_BANDWIDTH,
            &format!(
                "it copies between pairs of GPUs and needs at least 2; this node has {}",
                infos.len()
            ),
        );
    }

    // Open every GPU and give each one buffer. A GPU that cannot be opened
    // fails every pair it is part of.
    let mut opened: Vec<Result<Opened<B::Device>, String>> = (0..infos.len())
        .map(|at| {
            let mut device = backend.open(at)?;
            let bytes = cfg.bytes.min(device.free_bytes()? / 2) & !7;
            let buf = device.alloc(bytes)?;
            Ok(Opened { device, buf })
        })
        .collect();

    let mut results: Vec<CheckResult> = Vec::new();
    let mut measured: Vec<(usize, f64)> = Vec::new();
    let mut stopped = None;
    'pairs: for src_at in 0..infos.len() {
        for dst_at in 0..infos.len() {
            if src_at == dst_at {
                continue;
            }
            let id = pair_id(&infos[src_at], &infos[dst_at]);
            let mut res = CheckResult::new(GPU_NVLINK_BANDWIDTH, &id);
            res.unit = "GB/s".into();
            res.detail("from", infos[src_at].uuid.clone());
            res.detail("to", infos[dst_at].uuid.clone());
            res.detail("peer_access", backend.peer_access(src_at, dst_at));
            // Two distinct elements of `opened`, mutably.
            let (lo, hi) = opened.split_at_mut(src_at.max(dst_at));
            let (a, b) = (&mut lo[src_at.min(dst_at)], &mut hi[0]);
            let (src, dst) = if src_at < dst_at { (a, b) } else { (b, a) };
            let outcome = match (src, dst) {
                (Ok(src), Ok(dst)) => copy_pair(backend, cfg, (src_at, src), (dst_at, dst), budget),
                (Err(e), _) => Err(format!("{}: {e}", infos[src_at].id())),
                (_, Err(e)) => Err(format!("{}: {e}", infos[dst_at].id())),
            };
            match outcome {
                Ok(None) => {
                    stopped = Some(id);
                    break 'pairs;
                }
                Ok(Some(pair)) => {
                    let gbps = if pair.seconds > 0.0 {
                        f64::from(pair.timed_copies) * pair.bytes as f64 / pair.seconds / 1e9
                    } else {
                        0.0
                    };
                    res.value = finite(gbps);
                    res.injected = pair.injected;
                    res.detail("bytes", pair.bytes);
                    res.detail("copies", pair.timed_copies);
                    res.detail("miscompares", pair.miscompares);
                    if pair.miscompares > 0 {
                        res.detail("first_miscompares", pair.listed);
                        res.fail(failure::GPU_P2P_MISCOMPARE);
                    }
                    measured.push((results.len(), gbps));
                }
                Err(e) => {
                    res.detail("error", e);
                    res.fail(failure::GPU_DEVICE_ERROR);
                }
            }
            results.push(res);
        }
    }
    for o in opened.iter_mut().flatten() {
        o.device.release(o.buf);
    }
    drop(opened);

    if budget.stop() == Some(Stop::Cancelled) {
        return Outcome::stopped(
            Status::Cancelled,
            "cancelled during the peer-to-peer copies",
        );
    }
    if let Some(pair) = stopped {
        results.retain(|r| !r.passed);
        return Outcome {
            status: Status::TimedOut,
            message: format!(
                "the time budget of {:?} ran out at pair {pair}; raise --time-budget or lower --gpu-nvlink-bytes",
                budget.limit()
            ),
            results,
        };
    }

    // A pair is slow against the other pairs, or against the absolute limit.
    let rates: Vec<f64> = measured.iter().map(|(_, g)| *g).collect();
    let peer_limit = if rates.len() >= 2 {
        cfg.slow_fraction * upper_median(&rates)
    } else {
        0.0
    };
    let limit = peer_limit.max(cfg.min_gbps.unwrap_or(0.0));
    for (at, gbps) in measured {
        let res = &mut results[at];
        res.threshold = (limit > 0.0).then_some(limit).and_then(finite);
        if gbps < limit {
            res.fail(failure::GPU_P2P_BANDWIDTH_LOW);
        }
    }
    if results.is_empty() {
        // Cannot happen with two or more GPUs; a completed check needs a result.
        return Outcome::stopped(Status::Error, "no pair of GPUs was tested");
    }
    Outcome::completed(results)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::gpu::fake::{Fake, FakeGpu};
    use std::time::Duration;

    fn config() -> Config {
        Config {
            bytes: 64 << 10,
            seed: 5,
            min_gbps: None,
            // The copies of a fake take as long as the test machine lets
            // them: nothing short of a standstill is slow here.
            slow_fraction: 0.001,
            flips: Vec::new(),
        }
    }

    fn long() -> Budget {
        Budget::of(Duration::from_secs(600))
    }

    /// GPUs whose every peer copy takes 2 ms, so that rates are set by the
    /// fake and not by the test machine.
    fn gpus(n: usize) -> Vec<FakeGpu> {
        vec![
            FakeGpu {
                slow_delay: Duration::from_millis(2),
                ..FakeGpu::default()
            };
            n
        ]
    }

    fn by_device<'a>(o: &'a Outcome, device: &str) -> &'a CheckResult {
        o.results
            .iter()
            .find(|r| r.device == device)
            .unwrap_or_else(|| panic!("no result for {device}"))
    }

    #[test]
    fn fewer_than_two_gpus_is_unavailable() {
        let o = run(&Fake::new(gpus(1)), &config(), &long());
        assert_eq!(o.status, Status::Unavailable);
        assert!(
            o.message.contains("at least 2; this node has 1"),
            "{}",
            o.message
        );
        assert!(o.results.is_empty());
    }

    #[test]
    fn every_ordered_pair_is_copied_and_verified() {
        let fake = Fake::new(gpus(3));
        let o = run(&fake, &config(), &long());
        assert_eq!(o.status, Status::Completed, "{}", o.message);
        let devices: Vec<&str> = o.results.iter().map(|r| r.device.as_str()).collect();
        assert_eq!(
            devices,
            [
                "gpu0-gpu1",
                "gpu0-gpu2",
                "gpu1-gpu0",
                "gpu1-gpu2",
                "gpu2-gpu0",
                "gpu2-gpu1"
            ]
        );
        for r in &o.results {
            assert!(r.passed, "{r:?}");
            assert_eq!(r.unit, "GB/s");
            assert!(r.value.unwrap() > 0.0 && r.threshold.unwrap() > 0.0);
            assert_eq!(r.details["bytes"], 64 << 10);
            assert_eq!(r.details["copies"], 3);
            assert_eq!(r.details["miscompares"], 0);
            assert_eq!(r.details["peer_access"], true);
        }
        assert!(fake.leaked_buffers().is_empty());
    }

    #[test]
    fn data_that_arrives_changed_fails_the_pairs_into_that_gpu() {
        let mut g = gpus(3);
        g[2].peer_xor = 1 << 33;
        let o = run(&Fake::new(g), &config(), &long());
        for (pair, bad) in [
            ("gpu0-gpu2", true),
            ("gpu1-gpu2", true),
            ("gpu2-gpu0", false),
        ] {
            let r = by_device(&o, pair);
            assert_eq!(r.passed, !bad, "{pair}");
            if bad {
                assert_eq!(r.failure.as_deref(), Some(failure::GPU_P2P_MISCOMPARE));
                assert_eq!(r.details["first_miscompares"][0]["offset"], 0);
                assert_eq!(r.details["first_miscompares"][0]["xor"], hex(1 << 33));
                assert!(!r.injected);
            }
        }
    }

    #[test]
    fn an_injected_flip_fails_the_pairs_into_that_gpu() {
        let mut cfg = config();
        cfg.flips = vec![(0, 7)];
        let o = run(&Fake::new(gpus(2)), &cfg, &long());
        let bad = by_device(&o, "gpu1-gpu0");
        assert_eq!(bad.failure.as_deref(), Some(failure::GPU_P2P_MISCOMPARE));
        assert!(bad.injected);
        assert_eq!(
            bad.details["first_miscompares"][0]["offset"],
            (64 << 10) / 2
        );
        assert_eq!(bad.details["first_miscompares"][0]["bits_different"], 1);
        let good = by_device(&o, "gpu0-gpu1");
        assert!(good.passed && !good.injected);
    }

    #[test]
    fn a_pair_far_slower_than_the_others_fails() {
        // Twenty times slower, judged at five times.
        let mut g = gpus(3);
        g[1].slow_delay = Duration::from_millis(40);
        let mut cfg = config();
        cfg.slow_fraction = 0.2;
        let o = run(&Fake::new(g), &cfg, &long());
        for r in &o.results {
            let into_slow = r.device.ends_with("-gpu1");
            assert_eq!(!r.passed, into_slow, "{r:?}");
            if into_slow {
                assert_eq!(r.failure.as_deref(), Some(failure::GPU_P2P_BANDWIDTH_LOW));
            }
        }
    }

    #[test]
    fn an_absolute_limit_applies_too() {
        let mut cfg = config();
        cfg.min_gbps = Some(1e9);
        let o = run(&Fake::new(gpus(2)), &cfg, &long());
        for r in &o.results {
            assert_eq!(r.failure.as_deref(), Some(failure::GPU_P2P_BANDWIDTH_LOW));
            assert_eq!(r.threshold, Some(1e9));
        }
    }

    #[test]
    fn a_gpu_that_cannot_be_opened_fails_its_pairs_only() {
        let mut g = gpus(3);
        g[0].fail_open = Some("cuCtxCreate: CUDA_ERROR_UNKNOWN (999)".into());
        let o = run(&Fake::new(g), &config(), &long());
        assert_eq!(o.status, Status::Completed);
        for r in &o.results {
            let with_dead = r.device.contains("gpu0");
            assert_eq!(!r.passed, with_dead, "{r:?}");
            if with_dead {
                assert_eq!(r.failure.as_deref(), Some(failure::GPU_DEVICE_ERROR));
                assert!(r.details["error"].as_str().unwrap().starts_with("gpu0: "));
            }
        }
    }

    #[test]
    fn the_time_budget_and_cancellation_are_honoured() {
        let fake = Fake::new(gpus(2));
        let o = run(&fake, &config(), &Budget::of(Duration::ZERO));
        assert_eq!(o.status, Status::TimedOut);
        assert!(o.results.is_empty());
        assert!(o.message.contains("gpu0-gpu1"), "{}", o.message);
        assert!(fake.leaked_buffers().is_empty());

        let cancel = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(true));
        let o = run(
            &fake,
            &config(),
            &Budget::new(Duration::from_secs(60), cancel),
        );
        assert_eq!(o.status, Status::Cancelled);
    }
}
