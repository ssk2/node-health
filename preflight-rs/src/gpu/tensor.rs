//! gpu_tensor_core: the design's matmul_checksum. Every GPU runs the same
//! deterministic matmul workload (see `workload`) and must arrive at the
//! same digest, cycle after cycle.
//!
//! A GPU whose digest differs has corrupted data silently, which no Xid
//! reports. The digest is compared with a known answer computed on a CPU,
//! which also catches a fault common to every GPU, with the other GPUs, and
//! with the same GPU's other cycles. Throughput is reported per GPU, and one
//! far below its peers fails as slow.

use std::time::{Duration, Instant};

use serde_json::json;

use super::workload::{known_answer, round_seed, Cycle};
use super::{
    device_error, majority, on_every_device, result_for, upper_median, Backend, Device, Flip,
    MAX_LISTED,
};
use crate::budget::{Budget, Stop};
use crate::checks::{failure, GPU_TENSOR_CORE};
use crate::fault::Kind;
use crate::prng::hex;
use crate::schema::{finite, CheckResult, Outcome, Status, NODE_LEVEL};

pub const DEFAULT_CYCLES: u64 = 8;

#[derive(Clone, Debug)]
pub struct Config {
    /// The matrices are n x n.
    pub n: u32,
    /// Rounds per cycle.
    pub rounds: u64,
    pub cycles: u64,
    pub seed: u64,
    /// A GPU below this fraction of its peers' median throughput is slow.
    pub slow_fraction: f64,
    /// Fail below this many rounds per second. None is no limit.
    pub min_rate: Option<f64>,
    /// Injected faults: (position in `devices()`, kind).
    pub faults: Vec<(usize, Kind)>,
}

/// What one GPU did.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct GpuRun {
    /// The digest of each finished cycle.
    pub digests: Vec<u64>,
    pub rounds_done: u64,
    pub seconds: f64,
    pub stopped: bool,
    pub injected: bool,
}

impl GpuRun {
    fn rate(&self) -> f64 {
        if self.seconds > 0.0 {
            self.rounds_done as f64 / self.seconds
        } else {
            0.0
        }
    }
}

/// The element and bit an injected flip corrupts.
pub fn injected_flip(n: u32, bit: u32) -> Flip {
    Flip {
        element: u64::from(n) * u64::from(n) / 2,
        mask: 1u64 << (bit % 64),
    }
}

/// The digest every cycle is compared with.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Reference {
    pub digest: Option<u64>,
    /// Where it comes from: known_answer, gpus, majority, first_cycle, none.
    pub source: &'static str,
    /// A failure of the node as a whole, when no one GPU can be blamed.
    pub node_failure: Option<&'static str>,
}

impl Reference {
    /// `digests` holds each GPU's cycle digests. The reference is the known
    /// answer when there is one, otherwise what most GPUs computed in their
    /// first cycle, otherwise (one GPU) that GPU's own first cycle.
    pub fn choose(known: Option<u64>, digests: &[&[u64]]) -> Reference {
        let firsts: Vec<u64> = digests.iter().filter_map(|d| d.first().copied()).collect();
        let all_same = digests
            .iter()
            .flat_map(|d| d.iter())
            .all(|d| Some(d) == firsts.first());
        let (digest, source, node_failure) = match known {
            // Every cycle of several GPUs agrees on a digest that is not the
            // known answer: one fault common to the node (or a wrong table).
            Some(k) if firsts.len() >= 2 && all_same && firsts[0] != k => (
                Some(firsts[0]),
                "gpus",
                Some(failure::GPU_KNOWN_ANSWER_MISMATCH),
            ),
            Some(k) => (Some(k), "known_answer", None),
            None if firsts.len() == 1 => (Some(firsts[0]), "first_cycle", None),
            None => match majority(&firsts) {
                Some(m) => (Some(m), "majority", None),
                None if firsts.is_empty() => (None, "none", None),
                None => (None, "none", Some(failure::GPU_DIGEST_DISAGREEMENT)),
            },
        };
        Reference {
            digest,
            source,
            node_failure,
        }
    }
}

/// The details of the cycles of one GPU that differ from the reference, and
/// how many there are.
pub fn mismatches(digests: &[u64], want: u64) -> (u64, Vec<serde_json::Value>) {
    let wrong: Vec<_> = digests
        .iter()
        .enumerate()
        .filter(|(_, d)| **d != want)
        .collect();
    let listed = wrong
        .iter()
        .take(MAX_LISTED)
        .map(|(c, d)| json!({"cycle": c, "digest": hex(**d), "xor": hex(**d ^ want)}))
        .collect();
    (wrong.len() as u64, listed)
}

fn work<D: Device>(
    device: &mut D,
    cfg: &Config,
    fault: Option<Kind>,
    budget: &Budget,
) -> Result<GpuRun, String> {
    let mut run = GpuRun {
        injected: fault.is_some(),
        ..GpuRun::default()
    };
    // One unmeasured round first: it allocates the matrices and brings the
    // GPU out of idle, which is not the throughput being measured.
    device.matmul(cfg.n, round_seed(cfg.seed, 0), None)?;
    let start = Instant::now();
    'cycles: for cycle_no in 0..cfg.cycles {
        let mut cycle = Cycle::new(cfg.seed);
        for round in 0..cfg.rounds {
            if budget.stop().is_some() {
                run.stopped = true;
                break 'cycles;
            }
            // The flip goes in the last cycle, so that the cycles before it
            // are clean and a lone GPU with no known answer still shows it.
            let flip = match fault {
                Some(Kind::BitFlip(bit))
                    if cycle_no == cfg.cycles - 1 && round == cfg.rounds / 2 =>
                {
                    Some(injected_flip(cfg.n, bit))
                }
                _ => None,
            };
            let began = Instant::now();
            cycle.add_round(&device.matmul(cfg.n, round_seed(cfg.seed, round), flip)?);
            if fault == Some(Kind::Slow) {
                std::thread::sleep(began.elapsed() * 4);
            }
            run.rounds_done += 1;
        }
        run.digests.push(cycle.digest());
    }
    run.seconds = start.elapsed().as_secs_f64();
    Ok(run)
}

pub fn run<B: Backend>(backend: &B, cfg: &Config, budget: &Budget) -> Outcome {
    let runs = on_every_device(backend, |at, device| {
        let fault = cfg.faults.iter().find(|(d, _)| *d == at).map(|(_, k)| *k);
        work(device, cfg, fault, budget)
    });
    evaluate(backend, cfg, &runs, budget.stop(), budget.limit())
}

/// Turns the GPUs' runs into results: one for the node and one per GPU.
///
/// The reference digest is the known answer when there is one, otherwise
/// what most GPUs computed in their first cycle, otherwise (one GPU) that
/// GPU's own first cycle. When the budget ran out, the check still completes
/// if most GPUs finished and every straggler is a slow GPU (that is a
/// finding); otherwise it reports timed_out.
pub fn evaluate<B: Backend>(
    backend: &B,
    cfg: &Config,
    runs: &[Result<GpuRun, String>],
    stop: Option<Stop>,
    limit: Duration,
) -> Outcome {
    if stop == Some(Stop::Cancelled) {
        return Outcome::stopped(Status::Cancelled, "cancelled before every GPU finished");
    }
    let infos = backend.devices();
    let ran: Vec<(usize, &GpuRun)> = runs
        .iter()
        .enumerate()
        .filter_map(|(at, r)| r.as_ref().ok().map(|r| (at, r)))
        .collect();
    let rates: Vec<f64> = ran.iter().map(|(_, r)| r.rate()).collect();
    let median = upper_median(&rates);
    // Peers are needed to call a GPU slow; an absolute limit is not.
    let peer_limit = if ran.len() >= 2 {
        cfg.slow_fraction * median
    } else {
        0.0
    };
    let slow_below = peer_limit.max(cfg.min_rate.unwrap_or(0.0));
    let is_slow = |r: &GpuRun| r.rate() < slow_below;

    let finished = ran.iter().filter(|(_, r)| !r.stopped).count();
    let timed_out = |why: String| {
        Outcome::stopped(
            Status::TimedOut,
            format!(
                "{why} within the time budget of {limit:?}; raise --time-budget or lower --gpu-cycles"
            ),
        )
    };
    if !ran.is_empty() && finished * 2 <= ran.len() {
        return timed_out(format!(
            "only {finished} of {} GPUs finished {} cycles",
            ran.len(),
            cfg.cycles
        ));
    }
    if let Some((at, r)) = ran.iter().find(|(_, r)| r.stopped && !is_slow(r)) {
        return timed_out(format!(
            "{} did {} of {} rounds at a normal rate",
            infos[*at].id(),
            r.rounds_done,
            cfg.cycles * cfg.rounds
        ));
    }

    let known = known_answer(cfg.seed, cfg.n, cfg.rounds);
    let digests: Vec<&[u64]> = ran.iter().map(|(_, r)| r.digests.as_slice()).collect();
    let Reference {
        digest: reference,
        source,
        node_failure,
    } = Reference::choose(known, &digests);

    let mut results = Vec::with_capacity(infos.len() + 1);
    let (mut mismatched, mut slow, mut errors) = (0u64, 0u64, 0u64);
    for (at, info) in infos.iter().enumerate() {
        let r = match &runs[at] {
            Ok(r) => r,
            Err(e) => {
                results.push(device_error(GPU_TENSOR_CORE, info, e));
                errors += 1;
                continue;
            }
        };
        let mut res = result_for(GPU_TENSOR_CORE, info);
        res.value = finite(r.rate());
        res.threshold = (slow_below > 0.0).then_some(slow_below).and_then(finite);
        res.unit = "rounds/s".into();
        res.injected = r.injected;
        res.detail("rounds_done", r.rounds_done);
        res.detail("cycles_done", r.digests.len() as u64);
        res.detail("seconds", r.seconds);
        if let Some(d) = r.digests.first() {
            res.detail("digest", hex(*d));
        }
        if let Some(want) = reference {
            res.detail("expected_digest", hex(want));
            let (count, listed) = mismatches(&r.digests, want);
            res.detail("cycles_mismatched", count);
            if count > 0 {
                res.detail("mismatches", listed);
                res.fail(failure::GPU_DIGEST_MISMATCH);
                mismatched += 1;
            }
        }
        if is_slow(r) {
            res.detail("slow", true);
            res.fail(failure::GPU_COMPUTE_SLOW);
            slow += 1;
        }
        results.push(res);
    }

    let mut node = CheckResult::new(GPU_TENSOR_CORE, NODE_LEVEL);
    node.value = finite(median);
    node.unit = "rounds/s".into();
    node.injected = ran.iter().any(|(_, r)| r.injected);
    node.detail("gpus", infos.len() as u64);
    node.detail("gpus_mismatched", mismatched);
    node.detail("gpus_slow", slow);
    node.detail("gpus_with_errors", errors);
    node.detail("seed", cfg.seed);
    node.detail("matrix_size", cfg.n);
    node.detail("rounds_per_cycle", cfg.rounds);
    node.detail("cycles", cfg.cycles);
    // Three dot products of n terms for each of n * n elements.
    node.detail("multiply_adds_per_round", 3 * u64::from(cfg.n).pow(3));
    node.detail("slow_fraction", cfg.slow_fraction);
    node.detail("driver", backend.description());
    node.detail(
        "known_answer",
        match known {
            _ if digests.iter().all(|d| d.is_empty()) => "not_checked",
            None => "none_for_this_seed_and_size",
            Some(k)
                if node_failure.is_some()
                    || digests.iter().flat_map(|d| d.iter()).any(|d| *d != k) =>
            {
                "mismatch"
            }
            Some(_) => "matched",
        },
    );
    if let Some(k) = known {
        node.detail("known_digest", hex(k));
    }
    if let Some(d) = reference {
        node.detail("reference_digest", hex(d));
    }
    node.detail("reference", source);
    if let Some(f) = node_failure {
        node.fail(f);
    }
    results.insert(0, node);
    Outcome::completed(results)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::gpu::fake::{Fake, FakeGpu};
    use crate::gpu::workload::{DEFAULT_SEED, SHORT_N, SHORT_ROUNDS};

    fn config() -> Config {
        Config {
            n: SHORT_N,
            rounds: SHORT_ROUNDS,
            cycles: 3,
            seed: DEFAULT_SEED,
            slow_fraction: 0.5,
            min_rate: None,
            faults: Vec::new(),
        }
    }

    /// A smaller workload with no known answer.
    fn unknown() -> Config {
        Config {
            n: 16,
            seed: 99,
            ..config()
        }
    }

    /// For the tests that time real work on the fake: a busy test machine
    /// must not make a healthy GPU look slow.
    fn timed(mut cfg: Config) -> Config {
        cfg.slow_fraction = 0.001;
        cfg
    }

    fn long() -> Budget {
        Budget::of(Duration::from_secs(600))
    }

    fn healthy(n: usize) -> Fake {
        Fake::new(vec![FakeGpu::default(); n])
    }

    fn by_device<'a>(o: &'a Outcome, device: &str) -> &'a CheckResult {
        o.results
            .iter()
            .find(|r| r.device == device)
            .unwrap_or_else(|| panic!("no result for {device}"))
    }

    fn gpu_run(digests: &[u64], rounds: u64, seconds: f64) -> Result<GpuRun, String> {
        Ok(GpuRun {
            digests: digests.to_vec(),
            rounds_done: rounds,
            seconds,
            stopped: false,
            injected: false,
        })
    }

    #[test]
    fn healthy_gpus_match_the_known_answer() {
        let fake = healthy(2);
        let o = run(&fake, &timed(config()), &long());
        assert_eq!(o.status, Status::Completed, "{}", o.message);
        assert_eq!(o.results.len(), 3);
        assert!(o.results.iter().all(|r| r.passed), "{:?}", o.results);
        let node = by_device(&o, "*");
        assert_eq!(node.details["known_answer"], "matched");
        assert_eq!(node.details["reference"], "known_answer");
        assert_eq!(node.details["gpus"], 2);
        assert_eq!(node.unit, "rounds/s");
        let g = by_device(&o, "gpu1");
        assert_eq!(g.details["cycles_done"], 3);
        assert_eq!(g.details["rounds_done"], 3 * SHORT_ROUNDS);
        assert_eq!(g.details["digest"], g.details["expected_digest"]);
        assert_eq!(
            g.details["digest"],
            hex(known_answer(DEFAULT_SEED, SHORT_N, SHORT_ROUNDS).unwrap())
        );
        assert!(g.value.unwrap() > 0.0);
    }

    #[test]
    fn an_injected_flip_fails_that_gpu_only() {
        for cfg in [config(), unknown()] {
            let fake = healthy(3);
            let mut cfg = timed(cfg);
            cfg.faults = vec![(1, Kind::BitFlip(5))];
            let o = run(&fake, &cfg, &long());
            assert_eq!(o.status, Status::Completed);
            let bad = by_device(&o, "gpu1");
            assert_eq!(bad.failure.as_deref(), Some(failure::GPU_DIGEST_MISMATCH));
            assert!(bad.injected);
            assert_eq!(bad.details["cycles_mismatched"], 1);
            assert_eq!(bad.details["mismatches"][0]["cycle"], 2);
            assert!(by_device(&o, "gpu0").passed && by_device(&o, "gpu2").passed);
            assert!(!by_device(&o, "gpu0").injected);
            let node = by_device(&o, "*");
            assert!(node.passed && node.injected);
            assert_eq!(node.details["gpus_mismatched"], 1);
        }
    }

    #[test]
    fn a_lone_gpu_is_judged_by_the_known_answer_or_by_its_own_cycles() {
        // Wrong in the second cycle only (calls 0 is the warm-up round).
        let wrong = FakeGpu {
            wrong_matmuls: 1 + SHORT_ROUNDS..2 + SHORT_ROUNDS,
            ..FakeGpu::default()
        };
        for (cfg, source) in [(config(), "known_answer"), (unknown(), "first_cycle")] {
            let o = run(&Fake::new(vec![wrong.clone()]), &cfg, &long());
            let g = by_device(&o, "gpu0");
            assert_eq!(g.failure.as_deref(), Some(failure::GPU_DIGEST_MISMATCH));
            assert!(!g.injected);
            assert_eq!(g.details["mismatches"][0]["cycle"], 1);
            assert_eq!(by_device(&o, "*").details["reference"], source);
        }
        // Wrong in every cycle: only the known answer can tell.
        let always = FakeGpu {
            wrong_matmuls: 0..u64::MAX,
            ..FakeGpu::default()
        };
        let o = run(&Fake::new(vec![always.clone()]), &config(), &long());
        let g = by_device(&o, "gpu0");
        assert_eq!(g.failure.as_deref(), Some(failure::GPU_DIGEST_MISMATCH));
        assert_eq!(g.details["cycles_mismatched"], 3);
        assert_eq!(by_device(&o, "*").details["known_answer"], "mismatch");
    }

    #[test]
    fn without_a_known_answer_the_majority_is_the_reference() {
        let fake = healthy(3);
        let runs = [
            gpu_run(&[5, 5], 8, 1.0),
            gpu_run(&[6, 5], 8, 1.0),
            gpu_run(&[5, 5], 8, 1.0),
        ];
        let o = evaluate(&fake, &unknown(), &runs, None, Duration::from_secs(1));
        assert_eq!(by_device(&o, "*").details["reference"], "majority");
        assert_eq!(
            by_device(&o, "gpu1").failure.as_deref(),
            Some(failure::GPU_DIGEST_MISMATCH)
        );
        assert!(by_device(&o, "gpu0").passed && by_device(&o, "gpu2").passed);
    }

    #[test]
    fn two_gpus_that_disagree_with_no_known_answer_fail_the_node() {
        let fake = healthy(2);
        let runs = [gpu_run(&[5], 4, 1.0), gpu_run(&[6], 4, 1.0)];
        let o = evaluate(&fake, &unknown(), &runs, None, Duration::from_secs(1));
        assert_eq!(
            by_device(&o, "*").failure.as_deref(),
            Some(failure::GPU_DIGEST_DISAGREEMENT)
        );
        assert!(by_device(&o, "gpu0").passed && by_device(&o, "gpu1").passed);
    }

    #[test]
    fn all_gpus_wrong_in_the_same_way_is_one_node_failure() {
        let fake = healthy(2);
        let runs = [gpu_run(&[5, 5], 8, 1.0), gpu_run(&[5, 5], 8, 1.0)];
        let o = evaluate(&fake, &config(), &runs, None, Duration::from_secs(1));
        let node = by_device(&o, "*");
        assert_eq!(
            node.failure.as_deref(),
            Some(failure::GPU_KNOWN_ANSWER_MISMATCH)
        );
        assert_eq!(node.details["known_answer"], "mismatch");
        assert!(by_device(&o, "gpu0").passed);
    }

    #[test]
    fn a_gpu_far_below_its_peers_is_slow() {
        let fake = healthy(3);
        let k = known_answer(DEFAULT_SEED, SHORT_N, SHORT_ROUNDS).unwrap();
        let runs = [
            gpu_run(&[k], 4, 1.0),
            gpu_run(&[k], 4, 2.5), // 40% of the median
            gpu_run(&[k], 4, 1.0),
        ];
        let o = evaluate(&fake, &config(), &runs, None, Duration::from_secs(1));
        let slow = by_device(&o, "gpu1");
        assert_eq!(slow.failure.as_deref(), Some(failure::GPU_COMPUTE_SLOW));
        assert_eq!(slow.threshold, Some(2.0));
        assert!(by_device(&o, "gpu0").passed && by_device(&o, "gpu2").passed);
        assert_eq!(by_device(&o, "*").details["gpus_slow"], 1);

        // With two GPUs the faster one is the yardstick.
        let o = evaluate(
            &healthy(2),
            &config(),
            &runs[..2],
            None,
            Duration::from_secs(1),
        );
        assert_eq!(
            by_device(&o, "gpu1").failure.as_deref(),
            Some(failure::GPU_COMPUTE_SLOW)
        );
        // A lone GPU has no peers, only the absolute limit if one is set.
        let o = evaluate(
            &healthy(1),
            &config(),
            &runs[1..2],
            None,
            Duration::from_secs(1),
        );
        assert!(by_device(&o, "gpu0").passed);
        assert_eq!(by_device(&o, "gpu0").threshold, None);
        let mut cfg = config();
        cfg.min_rate = Some(2.0);
        let o = evaluate(&healthy(1), &cfg, &runs[1..2], None, Duration::from_secs(1));
        assert_eq!(
            by_device(&o, "gpu0").failure.as_deref(),
            Some(failure::GPU_COMPUTE_SLOW)
        );
    }

    #[test]
    fn an_injected_slow_gpu_is_measured_as_slow() {
        let fake = Fake::new(vec![
            FakeGpu {
                slow_delay: Duration::from_millis(4),
                ..FakeGpu::default()
            };
            3
        ]);
        // Five times slower, judged at three: a busy test machine must not
        // make a healthy GPU look slow.
        let mut cfg = unknown();
        cfg.slow_fraction = 0.3;
        cfg.faults = vec![(2, Kind::Slow)];
        let o = run(&fake, &cfg, &long());
        let slow = by_device(&o, "gpu2");
        assert_eq!(slow.failure.as_deref(), Some(failure::GPU_COMPUTE_SLOW));
        assert!(slow.injected);
        assert!(by_device(&o, "gpu0").passed && by_device(&o, "gpu1").passed);
    }

    #[test]
    fn a_mismatch_outranks_slow_and_an_error_fails_alone() {
        let fake = healthy(3);
        let k = known_answer(DEFAULT_SEED, SHORT_N, SHORT_ROUNDS).unwrap();
        let runs = [
            gpu_run(&[k], 4, 1.0),
            gpu_run(&[k ^ 1], 4, 9.0),
            Err("ncp_matmul: CUDA_ERROR_LAUNCH_FAILED (719)".to_string()),
        ];
        let o = evaluate(&fake, &config(), &runs, None, Duration::from_secs(1));
        let bad = by_device(&o, "gpu1");
        assert_eq!(bad.failure.as_deref(), Some(failure::GPU_DIGEST_MISMATCH));
        assert_eq!(bad.details["slow"], true);
        let dead = by_device(&o, "gpu2");
        assert_eq!(dead.failure.as_deref(), Some(failure::GPU_DEVICE_ERROR));
        assert_eq!(by_device(&o, "*").details["gpus_with_errors"], 1);
        assert!(by_device(&o, "gpu0").passed);
    }

    #[test]
    fn timeout_without_a_verdict_is_timed_out_and_cancel_reports_nothing() {
        let fake = healthy(2);
        let o = run(&fake, &config(), &Budget::of(Duration::ZERO));
        assert_eq!(o.status, Status::TimedOut);
        assert!(o.results.is_empty());
        assert!(o.message.contains("--gpu-cycles"), "{}", o.message);

        let cancel = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(true));
        let o = run(
            &fake,
            &config(),
            &Budget::new(Duration::from_secs(60), cancel),
        );
        assert_eq!(o.status, Status::Cancelled);
    }

    #[test]
    fn timeout_with_a_slow_straggler_is_a_finding() {
        let fake = healthy(3);
        let k = known_answer(DEFAULT_SEED, SHORT_N, SHORT_ROUNDS).unwrap();
        let mut straggler = GpuRun {
            digests: vec![k],
            rounds_done: 5,
            seconds: 10.0,
            stopped: true,
            injected: false,
        };
        let runs = [
            gpu_run(&[k, k, k], 12, 1.0),
            gpu_run(&[k, k, k], 12, 1.0),
            Ok(straggler.clone()),
        ];
        let o = evaluate(
            &fake,
            &config(),
            &runs,
            Some(Stop::TimedOut),
            Duration::from_secs(10),
        );
        assert_eq!(o.status, Status::Completed);
        assert_eq!(
            by_device(&o, "gpu2").failure.as_deref(),
            Some(failure::GPU_COMPUTE_SLOW)
        );
        // A straggler at a normal rate means the budget was too small.
        straggler.seconds = 0.5;
        let runs = [runs[0].clone(), runs[1].clone(), Ok(straggler)];
        let o = evaluate(
            &fake,
            &config(),
            &runs,
            Some(Stop::TimedOut),
            Duration::from_secs(10),
        );
        assert_eq!(o.status, Status::TimedOut);
    }
}
