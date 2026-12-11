//! cpu_compute: every core runs the same deterministic integer and
//! floating-point workload and must arrive at the same digest.
//!
//! A core that computes a different digest from the others has corrupted
//! data silently, which no machine check reports. The digest is also compared
//! with a known answer embedded here, which catches a fault common to every
//! core. Per-core throughput is reported, and a pinned core far below the
//! median fails as slow.

use std::sync::Barrier;
use std::time::{Duration, Instant};

use crate::budget::{Budget, Stop};
use crate::checks::{failure, CPU_COMPUTE};
use crate::fault::Kind;
use crate::prng::{hex, mix64, SplitMix64};
use crate::schema::{finite, CheckResult, Outcome, Status, NODE_LEVEL};
use crate::sys;

pub const DEFAULT_SEED: u64 = 1;
/// About a second per core on a 2024 core.
pub const DEFAULT_ITERATIONS: u64 = 20_000;
/// A quick run with a known answer, for tests and smoke runs.
pub const SHORT_ITERATIONS: u64 = 64;
pub const DEFAULT_SLOW_FRACTION: f64 = 0.5;

/// Digests computed once on known-good hardware (and identical on x86-64 and
/// arm64), as (seed, iterations, digest). Other seeds and lengths have no
/// known answer and rely on the cores agreeing. Regenerate with
/// `node-component-preflight --cpu-digest --seed S --cpu-iterations N` after
/// any change to `Workload`.
const KNOWN_ANSWERS: [(u64, u64, u64); 2] = [
    (DEFAULT_SEED, SHORT_ITERATIONS, 0x62EF_D340_884C_C794),
    (DEFAULT_SEED, DEFAULT_ITERATIONS, 0xB782_E5D2_1CCD_BDCC),
];

pub fn known_answer(seed: u64, iterations: u64) -> Option<u64> {
    KNOWN_ANSWERS
        .iter()
        .find(|(s, i, _)| *s == seed && *i == iterations)
        .map(|(_, _, d)| *d)
}

const N: usize = 32;
const CHAIN_ROUNDS: u32 = 2048;

/// One core's working state. A step multiplies two random 32x32 matrices in
/// wrapping 64-bit integers and in f64, takes a division and a square root
/// of each element, folds every result bit into the running digest, and
/// then runs a multiply-rotate hash chain. Each step's inputs depend on the
/// digest so far, so one wrong bit anywhere changes everything after it.
///
/// Only +, *, / and sqrt are used on f64: IEEE 754 fixes their results, and
/// Rust never contracts a*b+c into a fused multiply-add, so the digest is
/// the same on every correct CPU.
pub struct Workload {
    seed: u64,
    h: u64,
    a: Vec<u64>,
    b: Vec<u64>,
    c: Vec<u64>,
    fa: Vec<f64>,
    fb: Vec<f64>,
    fc: Vec<f64>,
}

/// A float in [0.5, 1.5) from the top 53 bits; the conversion is exact.
#[inline]
fn unit(x: u64) -> f64 {
    0.5 + (x >> 11) as f64 * (1.0 / (1u64 << 53) as f64)
}

impl Workload {
    pub fn new(seed: u64) -> Self {
        Workload {
            seed,
            h: mix64(seed ^ 0x6E6F_6465_2D68_6C74),
            a: vec![0; N * N],
            b: vec![0; N * N],
            c: vec![0; N * N],
            fa: vec![0.0; N * N],
            fb: vec![0.0; N * N],
            fc: vec![0.0; N * N],
        }
    }

    // The explicit i, j, k loops fix the order of the floating-point sums.
    #[allow(clippy::needless_range_loop)]
    pub fn step(&mut self, iteration: u64) {
        let mut rng = SplitMix64::new(mix64(self.seed ^ mix64(iteration)) ^ self.h);
        for i in 0..N * N {
            self.a[i] = rng.next_u64();
            self.b[i] = rng.next_u64();
            self.fa[i] = unit(rng.next_u64());
            self.fb[i] = unit(rng.next_u64());
        }
        for i in 0..N {
            for j in 0..N {
                let mut acc = 0u64;
                let mut facc = 0.0f64;
                for k in 0..N {
                    acc = acc.wrapping_add(self.a[i * N + k].wrapping_mul(self.b[k * N + j]));
                    facc += self.fa[i * N + k] * self.fb[k * N + j];
                }
                self.c[i * N + j] = acc;
                self.fc[i * N + j] = facc;
            }
        }
        let mut h = self.h;
        for i in 0..N * N {
            h = mix64(h ^ self.c[i]);
            let q = (self.fc[i] / (self.fa[i] + 1.0)).sqrt();
            h = mix64(h ^ q.to_bits());
        }
        for _ in 0..CHAIN_ROUNDS {
            h = (h.rotate_left(27) ^ (h >> 31))
                .wrapping_mul(0x9E37_79B9_7F4A_7C15)
                .wrapping_add(iteration);
        }
        self.h = h;
    }

    pub fn digest(&self) -> u64 {
        self.h
    }

    /// Flips one bit of the running digest: an injected fault.
    pub fn corrupt(&mut self, bit: u32) {
        self.h ^= 1u64 << (bit % 64);
    }
}

/// The digest a correct core produces.
pub fn digest(seed: u64, iterations: u64) -> u64 {
    let mut w = Workload::new(seed);
    for i in 0..iterations {
        w.step(i);
    }
    w.digest()
}

pub struct Config {
    pub seed: u64,
    pub iterations: u64,
    /// The CPUs to test, one worker each. Results are named cpu<N>.
    pub cpus: Vec<usize>,
    /// Pin each worker to its CPU. Off in unit tests, which would otherwise
    /// fight over the same cores.
    pub pin: bool,
    /// A pinned core below this fraction of the median throughput is slow.
    pub slow_fraction: f64,
    /// Injected faults, by CPU.
    pub faults: Vec<(usize, Kind)>,
}

/// What one worker did.
#[derive(Debug, Clone, PartialEq)]
pub struct CoreRun {
    pub cpu: usize,
    /// None when the worker stopped before the last iteration.
    pub digest: Option<u64>,
    pub done: u64,
    pub seconds: f64,
    pub pinned: bool,
    pub injected: bool,
}

impl CoreRun {
    fn throughput(&self) -> f64 {
        if self.seconds > 0.0 {
            self.done as f64 / self.seconds
        } else {
            0.0
        }
    }
}

pub fn run(cfg: &Config, budget: &Budget) -> Outcome {
    if cfg.cpus.is_empty() {
        return Outcome::stopped(Status::Error, "no CPUs to test");
    }
    let (runs, stop) = run_cores(cfg, budget);
    evaluate(cfg, &runs, stop, budget.limit())
}

/// Runs one worker per CPU, started together, and waits for all of them.
pub fn run_cores(cfg: &Config, budget: &Budget) -> (Vec<CoreRun>, Option<Stop>) {
    let barrier = Barrier::new(cfg.cpus.len());
    let runs: Vec<CoreRun> = std::thread::scope(|s| {
        let handles: Vec<_> = cfg
            .cpus
            .iter()
            .map(|&cpu| {
                let barrier = &barrier;
                s.spawn(move || worker(cfg, cpu, budget, barrier))
            })
            .collect();
        handles
            .into_iter()
            .map(|h| h.join().expect("cpu worker panicked"))
            .collect()
    });
    let stop = if runs.iter().any(|r| r.digest.is_none()) {
        Some(budget.stop().unwrap_or(Stop::TimedOut))
    } else {
        None
    };
    (runs, stop)
}

fn worker(cfg: &Config, cpu: usize, budget: &Budget, barrier: &Barrier) -> CoreRun {
    let pinned = cfg.pin && sys::pin_current_thread(cpu);
    let mut flip = None;
    let mut slow = false;
    for (c, kind) in &cfg.faults {
        if *c == cpu {
            match kind {
                Kind::BitFlip(bit) => flip = Some(*bit),
                Kind::Slow => slow = true,
            }
        }
    }
    let flip_at = (cfg.iterations / 2).max(1);
    let mut w = Workload::new(cfg.seed);
    barrier.wait();
    let start = Instant::now();
    let mut done = 0u64;
    let mut stopped = false;
    while done < cfg.iterations {
        if budget.stop().is_some() {
            stopped = true;
            break;
        }
        let began = Instant::now();
        w.step(done);
        done += 1;
        if let Some(bit) = flip {
            if done == flip_at {
                w.corrupt(bit);
            }
        }
        if slow {
            std::thread::sleep(began.elapsed() * 4);
        }
    }
    CoreRun {
        cpu,
        digest: (!stopped).then(|| w.digest()),
        done,
        seconds: start.elapsed().as_secs_f64(),
        pinned,
        injected: flip.is_some() || slow,
    }
}

fn median(values: &[f64]) -> f64 {
    let mut v = values.to_vec();
    v.sort_by(f64::total_cmp);
    match v.len() {
        0 => 0.0,
        n if n % 2 == 1 => v[n / 2],
        n => (v[n / 2 - 1] + v[n / 2]) / 2.0,
    }
}

/// The digest more than half of `digests` share.
fn majority(digests: &[u64]) -> Option<u64> {
    let mut sorted = digests.to_vec();
    sorted.sort_unstable();
    let candidate = *sorted.get(sorted.len() / 2)?;
    let count = sorted.iter().filter(|d| **d == candidate).count();
    (count * 2 > sorted.len()).then_some(candidate)
}

/// Turns the workers' runs into results: one for the node and one per core.
///
/// The reference digest is the known answer when there is one, otherwise
/// what most cores computed. When the budget ran out, the check still
/// completes if most cores finished and every straggler is a slow core (that
/// is a finding); otherwise it reports timed_out, because the budget was too
/// small for this machine and nothing can be said.
pub fn evaluate(cfg: &Config, runs: &[CoreRun], stop: Option<Stop>, limit: Duration) -> Outcome {
    if stop == Some(Stop::Cancelled) {
        return Outcome::stopped(Status::Cancelled, "cancelled before every core finished");
    }
    let finished: Vec<u64> = runs.iter().filter_map(|r| r.digest).collect();
    let throughputs: Vec<f64> = runs.iter().map(CoreRun::throughput).collect();
    let median_tp = median(&throughputs);
    let slow_below = cfg.slow_fraction * median_tp;
    let is_slow = |r: &CoreRun| r.pinned && r.throughput() < slow_below;

    let timed_out = |why: String| {
        Outcome::stopped(
            Status::TimedOut,
            format!(
                "{why} within the time budget of {limit:?}; raise --time-budget or lower --cpu-iterations"
            ),
        )
    };
    if finished.len() * 2 <= runs.len() {
        return timed_out(format!(
            "only {} of {} cores finished {} iterations",
            finished.len(),
            runs.len(),
            cfg.iterations
        ));
    }
    if let Some(r) = runs.iter().find(|r| r.digest.is_none() && !is_slow(r)) {
        return timed_out(format!(
            "cpu{} did {} of {} iterations at a normal rate",
            r.cpu, r.done, cfg.iterations
        ));
    }

    let known = known_answer(cfg.seed, cfg.iterations);
    let all_same = finished.iter().all(|d| *d == finished[0]);
    // (the digest a core is compared with, the node-level failure if any)
    let (reference, node_failure) = match known {
        // Every core agrees on a digest that is not the known answer: one
        // fault common to the node (or a wrong table), not one per core.
        Some(k) if all_same && finished[0] != k => {
            (Some(finished[0]), Some(failure::CPU_KNOWN_ANSWER_MISMATCH))
        }
        Some(k) => (Some(k), None),
        None => match majority(&finished) {
            Some(m) => (Some(m), None),
            None => (None, Some(failure::CPU_DIGEST_DISAGREEMENT)),
        },
    };

    let mut results = Vec::with_capacity(runs.len() + 1);
    let (mut mismatched, mut slow_cores) = (0u64, 0u64);
    for r in runs {
        let mut res = CheckResult::new(CPU_COMPUTE, &format!("cpu{}", r.cpu));
        res.value = finite(r.throughput());
        res.threshold = finite(slow_below);
        res.unit = "iterations/s".into();
        res.injected = r.injected;
        res.detail("iterations_done", r.done);
        res.detail("seconds", r.seconds);
        res.detail("pinned", r.pinned);
        if let Some(d) = r.digest {
            res.detail("digest", hex(d));
        }
        if let Some(want) = reference {
            res.detail("expected_digest", hex(want));
            if let Some(d) = r.digest.filter(|d| *d != want) {
                res.detail("xor", hex(d ^ want));
                res.fail(failure::CPU_DIGEST_MISMATCH);
                mismatched += 1;
            }
        }
        if is_slow(r) {
            res.detail("slow", true);
            res.fail(failure::CPU_CORE_SLOW);
            slow_cores += 1;
        }
        results.push(res);
    }

    let mut node = CheckResult::new(CPU_COMPUTE, NODE_LEVEL);
    node.value = finite(median_tp);
    node.unit = "iterations/s".into();
    node.injected = runs.iter().any(|r| r.injected);
    node.detail("cores", runs.len() as u64);
    node.detail(
        "cores_pinned",
        runs.iter().filter(|r| r.pinned).count() as u64,
    );
    node.detail("cores_mismatched", mismatched);
    node.detail("cores_slow", slow_cores);
    node.detail("seed", cfg.seed);
    node.detail("iterations", cfg.iterations);
    node.detail("slow_fraction", cfg.slow_fraction);
    node.detail(
        "known_answer",
        match known {
            None => "none_for_this_seed_and_length",
            Some(_) if node_failure.is_some() => "mismatch",
            Some(_) => "matched",
        },
    );
    if let Some(k) = known {
        node.detail("known_digest", hex(k));
    }
    if let Some(d) = reference {
        node.detail("reference_digest", hex(d));
    }
    if let Some(f) = node_failure {
        node.fail(f);
    }
    results.insert(0, node);
    Outcome::completed(results)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn config(cpus: usize) -> Config {
        Config {
            seed: DEFAULT_SEED,
            iterations: SHORT_ITERATIONS,
            cpus: (0..cpus).collect(),
            pin: false,
            slow_fraction: DEFAULT_SLOW_FRACTION,
            faults: Vec::new(),
        }
    }

    fn long() -> Budget {
        Budget::of(Duration::from_secs(600))
    }

    fn by_device<'a>(o: &'a Outcome, device: &str) -> &'a CheckResult {
        o.results
            .iter()
            .find(|r| r.device == device)
            .unwrap_or_else(|| panic!("no result for {device}"))
    }

    fn core(cpu: usize, digest: Option<u64>, done: u64, seconds: f64) -> CoreRun {
        CoreRun {
            cpu,
            digest,
            done,
            seconds,
            pinned: true,
            injected: false,
        }
    }

    #[test]
    fn known_answer_short() {
        assert_eq!(
            hex(digest(DEFAULT_SEED, SHORT_ITERATIONS)),
            hex(known_answer(DEFAULT_SEED, SHORT_ITERATIONS).unwrap())
        );
    }

    #[test]
    fn known_answer_default() {
        assert_eq!(
            hex(digest(DEFAULT_SEED, DEFAULT_ITERATIONS)),
            hex(known_answer(DEFAULT_SEED, DEFAULT_ITERATIONS).unwrap())
        );
    }

    #[test]
    fn digest_depends_on_seed_and_length() {
        let d = digest(DEFAULT_SEED, 8);
        assert_ne!(d, digest(DEFAULT_SEED + 1, 8));
        assert_ne!(d, digest(DEFAULT_SEED, 9));
        assert_eq!(d, digest(DEFAULT_SEED, 8));
        assert_eq!(known_answer(DEFAULT_SEED, 8), None);
    }

    #[test]
    fn same_digest_whatever_the_thread_count() {
        let want = hex(known_answer(DEFAULT_SEED, SHORT_ITERATIONS).unwrap());
        for threads in [1, 2, 3, 8] {
            let o = run(&config(threads), &long());
            assert_eq!(o.status, Status::Completed, "{threads} threads");
            assert_eq!(o.results.len(), threads + 1);
            for r in &o.results {
                assert!(r.passed, "{threads} threads: {r:?}");
                assert!(!r.injected);
                if r.device != NODE_LEVEL {
                    assert_eq!(r.details["digest"], want.as_str(), "{}", r.device);
                    assert!(r.value.unwrap() > 0.0);
                }
            }
            assert_eq!(by_device(&o, NODE_LEVEL).details["known_answer"], "matched");
        }
    }

    #[test]
    fn injected_bit_flip_fails_that_core_only() {
        for bit in [0, 17, 63] {
            let mut cfg = config(4);
            cfg.faults = vec![(3, Kind::BitFlip(bit))];
            let o = run(&cfg, &long());
            assert_eq!(o.status, Status::Completed);
            for device in ["*", "cpu0", "cpu1", "cpu2"] {
                assert!(by_device(&o, device).passed, "bit {bit} {device}");
            }
            let bad = by_device(&o, "cpu3");
            assert!(!bad.passed);
            assert_eq!(bad.failure.as_deref(), Some(failure::CPU_DIGEST_MISMATCH));
            assert!(bad.injected);
            assert_ne!(bad.details["digest"], bad.details["expected_digest"]);
            assert!(by_device(&o, "*").injected);
            assert!(!by_device(&o, "cpu0").injected);
        }
    }

    #[test]
    fn without_a_known_answer_the_majority_is_the_reference() {
        let mut cfg = config(3);
        cfg.seed = 99;
        cfg.iterations = 16;
        cfg.faults = vec![(1, Kind::BitFlip(5))];
        let o = run(&cfg, &long());
        assert_eq!(o.status, Status::Completed);
        assert!(by_device(&o, "*").passed);
        assert_eq!(
            by_device(&o, "*").details["known_answer"],
            "none_for_this_seed_and_length"
        );
        assert!(by_device(&o, "cpu0").passed && by_device(&o, "cpu2").passed);
        assert_eq!(
            by_device(&o, "cpu1").failure.as_deref(),
            Some(failure::CPU_DIGEST_MISMATCH)
        );
    }

    #[test]
    fn two_cores_that_disagree_with_no_known_answer_fail_the_node() {
        let mut cfg = config(2);
        cfg.seed = 99;
        let runs = [core(0, Some(1), 64, 1.0), core(1, Some(2), 64, 1.0)];
        let o = evaluate(&cfg, &runs, None, Duration::from_secs(1));
        assert_eq!(
            by_device(&o, "*").failure.as_deref(),
            Some(failure::CPU_DIGEST_DISAGREEMENT)
        );
        assert!(by_device(&o, "cpu0").passed && by_device(&o, "cpu1").passed);
    }

    #[test]
    fn all_cores_wrong_in_the_same_way_is_one_node_failure() {
        let cfg = config(3);
        let wrong = known_answer(cfg.seed, cfg.iterations).unwrap() ^ 4;
        let runs: Vec<CoreRun> = (0..3).map(|c| core(c, Some(wrong), 64, 1.0)).collect();
        let o = evaluate(&cfg, &runs, None, Duration::from_secs(1));
        assert_eq!(o.status, Status::Completed);
        let node = by_device(&o, "*");
        assert_eq!(
            node.failure.as_deref(),
            Some(failure::CPU_KNOWN_ANSWER_MISMATCH)
        );
        assert_eq!(node.details["known_answer"], "mismatch");
        assert_eq!(o.results.iter().filter(|r| !r.passed).count(), 1);
    }

    #[test]
    fn a_core_far_below_the_median_is_slow() {
        let cfg = config(4);
        let good = known_answer(cfg.seed, cfg.iterations).unwrap();
        let mut runs: Vec<CoreRun> = (0..4).map(|c| core(c, Some(good), 64, 1.0)).collect();
        runs[2].seconds = 2.5; // 40% of the median
        runs[1].seconds = 1.6; // 62%: not slow
        let o = evaluate(&cfg, &runs, None, Duration::from_secs(10));
        let slow = by_device(&o, "cpu2");
        assert_eq!(slow.failure.as_deref(), Some(failure::CPU_CORE_SLOW));
        assert!(slow.value.unwrap() < slow.threshold.unwrap());
        assert_eq!(slow.unit, "iterations/s");
        assert_eq!(o.results.iter().filter(|r| !r.passed).count(), 1);

        // The same numbers from workers that could not be pinned prove
        // nothing about a core.
        for r in &mut runs {
            r.pinned = false;
        }
        let o = evaluate(&cfg, &runs, None, Duration::from_secs(10));
        assert!(o.results.iter().all(|r| r.passed));
    }

    #[test]
    fn a_mismatch_outranks_slow() {
        let cfg = config(3);
        let good = known_answer(cfg.seed, cfg.iterations).unwrap();
        let mut runs: Vec<CoreRun> = (0..3).map(|c| core(c, Some(good), 64, 1.0)).collect();
        runs[0].digest = Some(good ^ 1);
        runs[0].seconds = 10.0;
        let o = evaluate(&cfg, &runs, None, Duration::from_secs(60));
        let bad = by_device(&o, "cpu0");
        assert_eq!(bad.failure.as_deref(), Some(failure::CPU_DIGEST_MISMATCH));
        assert_eq!(bad.details["slow"], true);
    }

    #[test]
    fn timeout_with_a_slow_straggler_is_a_finding() {
        let cfg = config(3);
        let good = known_answer(cfg.seed, cfg.iterations).unwrap();
        let runs = [
            core(0, Some(good), 64, 1.0),
            core(1, Some(good), 64, 1.0),
            core(2, None, 6, 1.0),
        ];
        let o = evaluate(&cfg, &runs, Some(Stop::TimedOut), Duration::from_secs(1));
        assert_eq!(o.status, Status::Completed);
        assert_eq!(
            by_device(&o, "cpu2").failure.as_deref(),
            Some(failure::CPU_CORE_SLOW)
        );
    }

    #[test]
    fn timeout_without_a_verdict_is_timed_out() {
        let cfg = config(3);
        let good = known_answer(cfg.seed, cfg.iterations).unwrap();
        // Nobody finished.
        let none: Vec<CoreRun> = (0..3).map(|c| core(c, None, 10, 1.0)).collect();
        let o = evaluate(&cfg, &none, Some(Stop::TimedOut), Duration::from_secs(1));
        assert_eq!(o.status, Status::TimedOut);
        assert!(o.results.is_empty() && !o.message.is_empty());
        // Most finished, the straggler was nearly there: the budget is tight.
        let runs = [
            core(0, Some(good), 64, 1.0),
            core(1, Some(good), 64, 1.0),
            core(2, None, 60, 1.0),
        ];
        let o = evaluate(&cfg, &runs, Some(Stop::TimedOut), Duration::from_secs(1));
        assert_eq!(o.status, Status::TimedOut);
        assert!(o.message.contains("cpu2"), "{}", o.message);
    }

    #[test]
    fn cancelled_reports_nothing() {
        let cfg = config(2);
        let runs = [core(0, None, 1, 1.0), core(1, None, 1, 1.0)];
        let o = evaluate(&cfg, &runs, Some(Stop::Cancelled), Duration::from_secs(1));
        assert_eq!(o.status, Status::Cancelled);
        assert!(o.results.is_empty());
    }

    #[test]
    fn time_budget_is_honoured() {
        let mut cfg = config(2);
        cfg.iterations = u64::MAX;
        let start = Instant::now();
        let o = run(&cfg, &Budget::of(Duration::from_millis(150)));
        let took = start.elapsed();
        assert_eq!(o.status, Status::TimedOut);
        assert!(took >= Duration::from_millis(150), "{took:?}");
        assert!(took < Duration::from_secs(5), "{took:?}");
    }

    #[test]
    fn median_and_majority() {
        assert_eq!(median(&[3.0, 1.0, 2.0]), 2.0);
        assert_eq!(median(&[4.0, 1.0, 2.0, 3.0]), 2.5);
        assert_eq!(majority(&[1, 2, 1]), Some(1));
        assert_eq!(majority(&[1, 2]), None);
        assert_eq!(majority(&[7]), Some(7));
        assert_eq!(majority(&[1, 2, 3, 3]), None);
    }
}
