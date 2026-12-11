//! gpu_power_thermal_soak: every GPU at full load together for the soak
//! time, while NVML is sampled for temperature, power draw and the reasons
//! the GPU gives for throttling its clocks.
//!
//! The load is the matmul workload of gpu_tensor_core, cycle after cycle, so
//! the soak also catches a GPU that starts to corrupt data once it is hot:
//! every cycle's digest is checked. A GPU fails if it throttles for heat or
//! power, reaches its slowdown temperature, draws far less power than its
//! peers under the same load, or slows down between the first and the last
//! quarter of the soak.

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Barrier;
use std::time::{Duration, Instant};

use super::tensor::{injected_flip, mismatches, Reference};
use super::workload::{known_answer, round_seed, Cycle};
use super::{
    device_error, result_for, upper_median, Backend, Device, DeviceInfo, Limits, Telemetry,
};
use crate::budget::{Budget, Stop};
use crate::checks::{failure, GPU_POWER_THERMAL_SOAK};
use crate::fault::Kind;
use crate::prng::hex;
use crate::schema::{finite, CheckResult, Outcome, Status, NODE_LEVEL};

pub const SAMPLE_EVERY: Duration = Duration::from_millis(500);
/// Rounds the first quarter of the soak must hold for the last quarter's
/// throughput to be judged against it.
const MIN_ROUNDS_TO_COMPARE: u64 = 4;

/// NVML's clocks-throttle-reasons bits (nvml.h, nvmlClocksThrottleReasons).
pub const REASON_GPU_IDLE: u64 = 0x1;
pub const REASON_APP_CLOCKS: u64 = 0x2;
pub const REASON_SW_POWER_CAP: u64 = 0x4;
pub const REASON_HW_SLOWDOWN: u64 = 0x8;
pub const REASON_SYNC_BOOST: u64 = 0x10;
pub const REASON_SW_THERMAL: u64 = 0x20;
pub const REASON_HW_THERMAL: u64 = 0x40;
pub const REASON_HW_POWER_BRAKE: u64 = 0x80;
pub const REASON_DISPLAY_CLOCKS: u64 = 0x100;

const REASON_NAMES: [(u64, &str); 9] = [
    (REASON_GPU_IDLE, "gpu_idle"),
    (REASON_APP_CLOCKS, "applications_clocks_setting"),
    (REASON_SW_POWER_CAP, "sw_power_cap"),
    (REASON_HW_SLOWDOWN, "hw_slowdown"),
    (REASON_SYNC_BOOST, "sync_boost"),
    (REASON_SW_THERMAL, "sw_thermal_slowdown"),
    (REASON_HW_THERMAL, "hw_thermal_slowdown"),
    (REASON_HW_POWER_BRAKE, "hw_power_brake_slowdown"),
    (REASON_DISPLAY_CLOCKS, "display_clock_setting"),
];

pub fn reason_names(mask: u64) -> Vec<&'static str> {
    REASON_NAMES
        .iter()
        .filter(|(bit, _)| mask & bit != 0)
        .map(|(_, name)| *name)
        .collect()
}

#[derive(Clone, Debug)]
pub struct Config {
    pub n: u32,
    pub rounds: u64,
    pub seed: u64,
    /// How long the load is held.
    pub duration: Duration,
    pub sample_every: Duration,
    /// Fails a GPU whose power draw, or whose throughput, is below this
    /// fraction of its peers' median, or whose throughput in the last
    /// quarter is below this fraction of the first quarter's.
    pub slow_fraction: f64,
    /// Fail at this temperature. None means the GPU's own slowdown
    /// temperature, as NVML reports it.
    pub max_temp_c: Option<f64>,
    /// Injected faults: (position in `devices()`, kind).
    pub faults: Vec<(usize, Kind)>,
}

/// The soak time for a check with this time budget: what was asked for, but
/// never so much that the budget runs out before the report is written.
pub fn duration_within(budget: Duration, asked: Option<Duration>) -> Duration {
    let reserve = (budget / 10).clamp(Duration::from_millis(1), Duration::from_secs(10));
    let most = budget.saturating_sub(reserve);
    asked.map_or(most, |d| d.min(most))
}

/// What one GPU computed during the soak.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Load {
    pub digests: Vec<u64>,
    pub rounds_done: u64,
    /// Rounds finished in each quarter of the soak time.
    pub quarters: [u64; 4],
    pub seconds: f64,
    pub injected: bool,
}

fn load<D: Device>(
    device: &mut D,
    cfg: &Config,
    fault: Option<Kind>,
    done: &AtomicBool,
    budget: &Budget,
) -> Result<Load, String> {
    let mut out = Load {
        injected: fault.is_some(),
        ..Load::default()
    };
    let start = Instant::now();
    let quarter = cfg.duration.as_secs_f64() / 4.0;
    let mut first_cycle = true;
    'soak: loop {
        let mut cycle = Cycle::new(cfg.seed);
        for round in 0..cfg.rounds {
            if done.load(Ordering::Relaxed) || budget.stop().is_some() {
                break 'soak;
            }
            let flip = match fault {
                Some(Kind::BitFlip(bit)) if first_cycle && round == cfg.rounds / 2 => {
                    Some(injected_flip(cfg.n, bit))
                }
                _ => None,
            };
            let began = Instant::now();
            cycle.add_round(&device.matmul(cfg.n, round_seed(cfg.seed, round), flip)?);
            // An injected slowdown starts halfway, like a GPU that throttles
            // once it is hot.
            if fault == Some(Kind::Slow) && start.elapsed() >= cfg.duration / 2 {
                std::thread::sleep(began.elapsed() * 4);
            }
            out.rounds_done += 1;
            let q = if quarter > 0.0 {
                (start.elapsed().as_secs_f64() / quarter) as usize
            } else {
                3
            };
            out.quarters[q.min(3)] += 1;
        }
        out.digests.push(cycle.digest());
        first_cycle = false;
    }
    out.seconds = start.elapsed().as_secs_f64();
    Ok(out)
}

pub fn run<B: Backend>(backend: &B, cfg: &Config, budget: &Budget) -> Outcome {
    let infos = backend.devices();
    let n = infos.len();
    // One sample of every GPU at rest, before any load.
    let mut samples: Vec<Vec<Telemetry>> = Vec::with_capacity(n);
    for at in 0..n {
        match backend.telemetry(at) {
            Some(t) => samples.push(vec![t]),
            None => {
                return super::unavailable(
                    GPU_POWER_THERMAL_SOAK,
                    "it needs NVML (libnvidia-ml.so.1) to read temperature and power, \
                     and NVML could not be loaded",
                )
            }
        }
    }
    let done = AtomicBool::new(false);
    // The workers and the sampler start together, once every GPU is open
    // and has run one round (which allocates and compiles nothing later).
    let barrier = Barrier::new(n + 1);
    let (done_ref, barrier_ref) = (&done, &barrier);
    let loads: Vec<Result<Load, String>> = std::thread::scope(|s| {
        let handles: Vec<_> = (0..n)
            .map(|at| {
                s.spawn(move || {
                    let ready = backend.open(at).and_then(|mut d| {
                        d.matmul(cfg.n, round_seed(cfg.seed, 0), None)?;
                        Ok(d)
                    });
                    barrier_ref.wait();
                    let fault = cfg.faults.iter().find(|(d, _)| *d == at).map(|(_, k)| *k);
                    load(&mut ready?, cfg, fault, done_ref, budget)
                })
            })
            .collect();
        barrier.wait();
        let start = Instant::now();
        loop {
            for (at, list) in samples.iter_mut().enumerate() {
                if let Some(t) = backend.telemetry(at) {
                    list.push(t);
                }
            }
            let left = cfg.duration.saturating_sub(start.elapsed());
            if left.is_zero() || budget.stop().is_some() {
                break;
            }
            std::thread::sleep(left.min(cfg.sample_every));
        }
        done.store(true, Ordering::Relaxed);
        handles
            .into_iter()
            .map(|h| h.join().expect("GPU worker panicked"))
            .collect()
    });
    if budget.stop() == Some(Stop::Cancelled) {
        return Outcome::stopped(Status::Cancelled, "cancelled during the soak");
    }
    let limits: Vec<Limits> = (0..n).map(|at| backend.limits(at)).collect();
    Outcome::completed(evaluate(cfg, infos, &loads, &samples, &limits))
}

/// The mean of the values that are there.
fn mean(values: impl Iterator<Item = f64>) -> Option<f64> {
    let v: Vec<f64> = values.collect();
    (!v.is_empty()).then(|| v.iter().sum::<f64>() / v.len() as f64)
}

fn max(values: impl Iterator<Item = f64>) -> Option<f64> {
    values.reduce(f64::max)
}

/// Judges the soak: one result per GPU, and one for the node.
pub fn evaluate(
    cfg: &Config,
    infos: &[DeviceInfo],
    loads: &[Result<Load, String>],
    samples: &[Vec<Telemetry>],
    limits: &[Limits],
) -> Vec<CheckResult> {
    let ran: Vec<&Load> = loads.iter().filter_map(|l| l.as_ref().ok()).collect();
    let digests: Vec<&[u64]> = ran.iter().map(|l| l.digests.as_slice()).collect();
    let known = known_answer(cfg.seed, cfg.n, cfg.rounds);
    let reference = Reference::choose(known, &digests);

    let rate = |l: &Load| {
        if l.seconds > 0.0 {
            l.rounds_done as f64 / l.seconds
        } else {
            0.0
        }
    };
    // Power under load: the mean over the second half of the samples, by
    // when the GPU has been busy for a while.
    let power = |at: usize| {
        let s = &samples[at];
        mean(s[s.len() / 2..].iter().filter_map(|t| t.power_w))
    };
    let peers = ran.len() >= 2;
    let rate_limit = peers.then(|| {
        cfg.slow_fraction * upper_median(&ran.iter().copied().map(rate).collect::<Vec<_>>())
    });
    let powers: Vec<f64> = (0..infos.len())
        .filter(|at| loads[*at].is_ok())
        .filter_map(power)
        .collect();
    let power_limit = (powers.len() >= 2).then(|| cfg.slow_fraction * upper_median(&powers));

    let mut results = Vec::with_capacity(infos.len() + 1);
    let mut failed = 0u64;
    for (at, info) in infos.iter().enumerate() {
        let l = match &loads[at] {
            Ok(l) => l,
            Err(e) => {
                results.push(device_error(GPU_POWER_THERMAL_SOAK, info, e));
                failed += 1;
                continue;
            }
        };
        let s = &samples[at];
        let temp_max = max(s.iter().filter_map(|t| t.temperature_c));
        let temp_limit = cfg.max_temp_c.or(limits[at].slowdown_temp_c);
        // Idle is expected in the first sample and is not a throttle.
        let reasons = s
            .iter()
            .filter_map(|t| t.throttle_reasons)
            .fold(0, |a, b| a | b)
            & !REASON_GPU_IDLE;
        let power_avg = power(at);

        let mut res = result_for(GPU_POWER_THERMAL_SOAK, info);
        res.value = temp_max.and_then(finite);
        res.threshold = temp_limit;
        res.unit = "C".into();
        res.injected = l.injected;
        res.detail("soak_seconds", l.seconds);
        res.detail("samples", s.len() as u64);
        res.detail("temperature_max_c", temp_max);
        res.detail(
            "temperature_start_c",
            s.first().and_then(|t| t.temperature_c),
        );
        res.detail("power_avg_w", power_avg);
        res.detail("power_max_w", max(s.iter().filter_map(|t| t.power_w)));
        res.detail("power_limit_w", limits[at].power_limit_w);
        res.detail(
            "utilization_avg_pct",
            mean(s[s.len() / 2..].iter().filter_map(|t| t.utilization_pct)),
        );
        res.detail("throttle_reasons", reason_names(reasons));
        res.detail("throttle_reasons_mask", format!("{reasons:#x}"));
        res.detail("rounds_done", l.rounds_done);
        res.detail("cycles_done", l.digests.len() as u64);
        res.detail("rounds_per_s", finite(rate(l)));
        let quarter = cfg.duration.as_secs_f64() / 4.0;
        let (rate_start, rate_end) = if quarter > 0.0 {
            (
                l.quarters[0] as f64 / quarter,
                l.quarters[3] as f64 / quarter,
            )
        } else {
            (0.0, 0.0)
        };
        res.detail("rounds_per_s_first_quarter", finite(rate_start));
        res.detail("rounds_per_s_last_quarter", finite(rate_end));

        // The more serious fault first: the first failure is the one named.
        if let Some(want) = reference.digest {
            res.detail("expected_digest", hex(want));
            let (count, listed) = mismatches(&l.digests, want);
            res.detail("cycles_mismatched", count);
            if count > 0 {
                res.detail("mismatches", listed);
                res.fail(failure::GPU_DIGEST_MISMATCH);
            }
        }
        if reasons & (REASON_SW_THERMAL | REASON_HW_THERMAL) != 0 {
            res.fail(failure::GPU_THERMAL_THROTTLE);
        }
        if reasons & REASON_HW_POWER_BRAKE != 0 {
            res.fail(failure::GPU_POWER_THROTTLE);
        }
        if reasons & REASON_HW_SLOWDOWN != 0 {
            res.fail(failure::GPU_CLOCK_THROTTLE);
        }
        if temp_max
            .zip(temp_limit)
            .is_some_and(|(t, limit)| t >= limit)
        {
            res.fail(failure::GPU_OVER_TEMPERATURE);
        }
        if let Some(limit) = power_limit {
            res.detail("power_low_below_w", finite(limit));
            if power_avg.is_some_and(|p| p < limit) {
                res.fail(failure::GPU_POWER_LOW);
            }
        }
        // With only a round or two in a quarter the two rates say little.
        if l.quarters[0] >= MIN_ROUNDS_TO_COMPARE && rate_end < cfg.slow_fraction * rate_start {
            res.fail(failure::GPU_THROUGHPUT_DROP);
        }
        if let Some(limit) = rate_limit {
            res.detail("slow_below_rounds_per_s", finite(limit));
            if rate(l) < limit {
                res.fail(failure::GPU_COMPUTE_SLOW);
            }
        }
        if !res.passed {
            failed += 1;
        }
        results.push(res);
    }

    let mut node = CheckResult::new(GPU_POWER_THERMAL_SOAK, NODE_LEVEL);
    node.value = finite(powers.iter().sum());
    node.unit = "W".into();
    node.injected = ran.iter().any(|l| l.injected);
    node.detail("gpus", infos.len() as u64);
    node.detail("gpus_failed", failed);
    node.detail("soak_seconds_asked", cfg.duration.as_secs_f64());
    node.detail("seed", cfg.seed);
    node.detail("matrix_size", cfg.n);
    node.detail("rounds_per_cycle", cfg.rounds);
    node.detail("slow_fraction", cfg.slow_fraction);
    node.detail("reference", reference.source);
    if let Some(d) = reference.digest {
        node.detail("reference_digest", hex(d));
    }
    if let Some(f) = reference.node_failure {
        node.fail(f);
    }
    results.insert(0, node);
    results
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::gpu::fake::{sample, Fake, FakeGpu};
    use crate::gpu::workload::{DEFAULT_SEED, SHORT_N, SHORT_ROUNDS};

    fn config(duration_ms: u64) -> Config {
        Config {
            n: 16,
            rounds: SHORT_ROUNDS,
            seed: 99,
            duration: Duration::from_millis(duration_ms),
            sample_every: Duration::from_millis(10),
            slow_fraction: 0.5,
            max_temp_c: None,
            faults: Vec::new(),
        }
    }

    /// For tests that run a real soak on a machine that may be busy: nothing
    /// short of a standstill counts as slow.
    fn relaxed(duration_ms: u64) -> Config {
        Config {
            slow_fraction: 0.001,
            ..config(duration_ms)
        }
    }

    fn long() -> Budget {
        Budget::of(Duration::from_secs(600))
    }

    /// A GPU whose every round takes a millisecond, so that rates are set by
    /// the fake and not by how busy the test machine is.
    fn gpu() -> FakeGpu {
        FakeGpu {
            slow_delay: Duration::from_millis(1),
            ..FakeGpu::default()
        }
    }

    fn by_device<'a>(results: &'a [CheckResult], device: &str) -> &'a CheckResult {
        results
            .iter()
            .find(|r| r.device == device)
            .unwrap_or_else(|| panic!("no result for {device}"))
    }

    /// A load that ran evenly for the whole of a 4 second soak.
    fn steady(rounds_per_quarter: u64) -> Result<Load, String> {
        Ok(Load {
            digests: vec![7; 3],
            rounds_done: 4 * rounds_per_quarter,
            quarters: [rounds_per_quarter; 4],
            seconds: 4.0,
            injected: false,
        })
    }

    fn judge(
        cfg: &Config,
        loads: &[Result<Load, String>],
        samples: &[Vec<Telemetry>],
    ) -> Vec<CheckResult> {
        let fake = Fake::new(vec![FakeGpu::default(); loads.len()]);
        let limits: Vec<Limits> = (0..loads.len()).map(|at| fake.limits(at)).collect();
        evaluate(cfg, fake.devices(), loads, samples, &limits)
    }

    #[test]
    fn a_healthy_soak_passes_and_reports_what_it_saw() {
        let fake = Fake::new(vec![
            FakeGpu {
                telemetry: vec![
                    sample(40.0, 80.0, REASON_GPU_IDLE),
                    sample(60.0, 500.0, 0),
                    sample(71.0, 640.0, REASON_SW_POWER_CAP),
                ],
                ..gpu()
            },
            gpu(),
        ]);
        let cfg = relaxed(200);
        let start = Instant::now();
        let o = run(&fake, &cfg, &long());
        assert!(start.elapsed() >= Duration::from_millis(200));
        assert_eq!(o.status, Status::Completed, "{}", o.message);
        assert_eq!(o.results.len(), 3);
        assert!(o.results.iter().all(|r| r.passed), "{:?}", o.results);
        let g = by_device(&o.results, "gpu0");
        assert_eq!(
            (g.value, g.threshold, g.unit.as_str()),
            (Some(71.0), Some(87.0), "C")
        );
        assert_eq!(g.details["temperature_start_c"], 40.0);
        assert_eq!(g.details["power_max_w"], 640.0);
        assert_eq!(g.details["power_avg_w"], 640.0);
        assert_eq!(g.details["power_limit_w"], 700.0);
        // The software power cap is the GPU working at its limit, not a fault.
        assert_eq!(g.details["throttle_reasons"][0], "sw_power_cap");
        assert_eq!(g.details["throttle_reasons_mask"], "0x4");
        assert!(g.details["samples"].as_u64().unwrap() >= 10);
        assert!(g.details["cycles_done"].as_u64().unwrap() >= 2);
        assert_eq!(g.details["cycles_mismatched"], 0);
        let node = by_device(&o.results, "*");
        assert_eq!(node.unit, "W");
        assert_eq!(node.value, Some(640.0 + 400.0));
        assert_eq!(node.details["reference"], "majority");
    }

    #[test]
    fn throttling_fails_by_its_reason() {
        for (reasons, want) in [
            (REASON_SW_THERMAL, failure::GPU_THERMAL_THROTTLE),
            (
                REASON_HW_THERMAL | REASON_HW_SLOWDOWN,
                failure::GPU_THERMAL_THROTTLE,
            ),
            (
                REASON_HW_POWER_BRAKE | REASON_HW_SLOWDOWN,
                failure::GPU_POWER_THROTTLE,
            ),
            (REASON_HW_SLOWDOWN, failure::GPU_CLOCK_THROTTLE),
        ] {
            // Seen in one sample only: that is enough.
            let samples = vec![vec![
                sample(50.0, 400.0, 0),
                sample(60.0, 400.0, reasons),
                sample(60.0, 400.0, 0),
            ]];
            let r = judge(&config(4000), &[steady(100)], &samples);
            let g = by_device(&r, "gpu0");
            assert_eq!(g.failure.as_deref(), Some(want), "{reasons:#x}");
        }
        for harmless in [REASON_GPU_IDLE, REASON_SW_POWER_CAP, REASON_APP_CLOCKS] {
            let samples = vec![vec![sample(50.0, 400.0, harmless)]];
            let r = judge(&config(4000), &[steady(100)], &samples);
            assert!(by_device(&r, "gpu0").passed, "{harmless:#x}");
        }
    }

    #[test]
    fn reaching_the_temperature_limit_fails() {
        let samples = vec![vec![sample(50.0, 400.0, 0), sample(87.0, 400.0, 0)]];
        let r = judge(&config(4000), &[steady(100)], &samples);
        let g = by_device(&r, "gpu0");
        assert_eq!(g.failure.as_deref(), Some(failure::GPU_OVER_TEMPERATURE));
        assert_eq!((g.value, g.threshold), (Some(87.0), Some(87.0)));

        // The flag overrides the GPU's own limit, both ways.
        let mut cfg = config(4000);
        cfg.max_temp_c = Some(90.0);
        assert!(by_device(&judge(&cfg, &[steady(100)], &samples), "gpu0").passed);
        cfg.max_temp_c = Some(60.0);
        let r = judge(&cfg, &[steady(100)], &samples);
        assert_eq!(by_device(&r, "gpu0").threshold, Some(60.0));
        assert!(!by_device(&r, "gpu0").passed);
    }

    #[test]
    fn a_gpu_drawing_far_less_power_than_its_peers_fails() {
        let hot = vec![sample(70.0, 600.0, 0); 4];
        let weak = vec![sample(50.0, 250.0, 0); 4];
        let loads = [steady(100), steady(100), steady(100)];
        let r = judge(
            &config(4000),
            &loads,
            &[hot.clone(), weak.clone(), hot.clone()],
        );
        let g = by_device(&r, "gpu1");
        assert_eq!(g.failure.as_deref(), Some(failure::GPU_POWER_LOW));
        assert_eq!(g.details["power_low_below_w"], 300.0);
        assert!(by_device(&r, "gpu0").passed && by_device(&r, "gpu2").passed);
        assert_eq!(by_device(&r, "*").details["gpus_failed"], 1);
        // A lone GPU has no peers to be compared with.
        assert!(by_device(&judge(&config(4000), &loads[..1], &[weak]), "gpu0").passed);
    }

    #[test]
    fn a_gpu_that_slows_down_or_lags_its_peers_fails() {
        let s = vec![sample(60.0, 400.0, 0); 4];
        let mut fading = steady(100).unwrap();
        fading.quarters = [100, 100, 60, 40];
        fading.rounds_done = 300;
        let r = judge(&config(4000), &[Ok(fading)], std::slice::from_ref(&s));
        let g = by_device(&r, "gpu0");
        assert_eq!(g.failure.as_deref(), Some(failure::GPU_THROUGHPUT_DROP));
        assert_eq!(g.details["rounds_per_s_first_quarter"], 100.0);
        assert_eq!(g.details["rounds_per_s_last_quarter"], 40.0);

        let loads = [steady(100), steady(40), steady(100)];
        let r = judge(&config(4000), &loads, &[s.clone(), s.clone(), s]);
        let g = by_device(&r, "gpu1");
        assert_eq!(g.failure.as_deref(), Some(failure::GPU_COMPUTE_SLOW));
        assert_eq!(g.details["slow_below_rounds_per_s"], 50.0);
    }

    #[test]
    fn corruption_under_load_outranks_everything_and_an_error_fails_alone() {
        let s = vec![sample(90.0, 400.0, REASON_HW_THERMAL); 2];
        let mut corrupt = steady(100).unwrap();
        corrupt.digests = vec![7, 8, 7];
        let loads = [
            steady(100),
            Ok(corrupt),
            Err("ncp_matmul: CUDA_ERROR_ECC_UNCORRECTABLE (214)".to_string()),
        ];
        let cool = vec![sample(60.0, 400.0, 0); 2];
        let r = judge(&config(4000), &loads, &[cool.clone(), s, cool]);
        let g = by_device(&r, "gpu1");
        assert_eq!(g.failure.as_deref(), Some(failure::GPU_DIGEST_MISMATCH));
        assert_eq!(g.details["mismatches"][0]["cycle"], 1);
        assert_eq!(
            by_device(&r, "gpu2").failure.as_deref(),
            Some(failure::GPU_DEVICE_ERROR)
        );
        assert!(by_device(&r, "gpu0").passed);
        assert_eq!(by_device(&r, "*").details["gpus_failed"], 2);
    }

    #[test]
    fn injected_faults_are_found_on_a_lone_gpu() {
        let mut cfg = relaxed(300);
        cfg.faults = vec![(0, Kind::BitFlip(3))];
        let o = run(&Fake::new(vec![gpu()]), &cfg, &long());
        let g = by_device(&o.results, "gpu0");
        assert_eq!(g.failure.as_deref(), Some(failure::GPU_DIGEST_MISMATCH));
        assert!(g.injected && by_device(&o.results, "*").injected);

        // The last quarter runs at a fifth of the first's rate; judged at
        // 0.7, the first quarter would have to stall to hide that.
        cfg.faults = vec![(0, Kind::Slow)];
        cfg.duration = Duration::from_millis(600);
        cfg.slow_fraction = 0.7;
        let o = run(&Fake::new(vec![gpu()]), &cfg, &long());
        let g = by_device(&o.results, "gpu0");
        assert_eq!(
            g.failure.as_deref(),
            Some(failure::GPU_THROUGHPUT_DROP),
            "{:?}",
            g.details
        );
        assert!(g.injected);
    }

    #[test]
    fn the_known_answer_is_used_when_there_is_one() {
        let cfg = Config {
            n: SHORT_N,
            seed: DEFAULT_SEED,
            ..relaxed(100)
        };
        let wrong = FakeGpu {
            wrong_matmuls: 0..u64::MAX,
            ..FakeGpu::default()
        };
        let o = run(&Fake::new(vec![wrong]), &cfg, &long());
        assert_eq!(
            by_device(&o.results, "*").details["reference"],
            "known_answer"
        );
        assert_eq!(
            by_device(&o.results, "gpu0").failure.as_deref(),
            Some(failure::GPU_DIGEST_MISMATCH)
        );
        let o = run(&Fake::new(vec![FakeGpu::default()]), &cfg, &long());
        assert!(o.results.iter().all(|r| r.passed), "{:?}", o.results);
    }

    #[test]
    fn without_nvml_the_soak_is_unavailable_and_cancel_stops_it() {
        let mut fake = Fake::new(vec![gpu()]);
        fake.nvml = false;
        let o = run(&fake, &relaxed(50), &long());
        assert_eq!(o.status, Status::Unavailable);
        assert!(o.message.contains("NVML"), "{}", o.message);

        let cancel = std::sync::Arc::new(AtomicBool::new(false));
        let budget = Budget::new(Duration::from_secs(600), cancel.clone());
        let fake = Fake::new(vec![gpu()]);
        let start = Instant::now();
        let o = std::thread::scope(|s| {
            s.spawn(|| {
                std::thread::sleep(Duration::from_millis(50));
                cancel.store(true, Ordering::Relaxed);
            });
            run(&fake, &relaxed(60_000), &budget)
        });
        assert_eq!(o.status, Status::Cancelled);
        assert!(start.elapsed() < Duration::from_secs(10));
    }

    #[test]
    fn the_soak_time_fits_in_the_budget() {
        let s = Duration::from_secs;
        assert_eq!(duration_within(s(60), None), s(54));
        assert_eq!(duration_within(s(600), None), s(590));
        assert_eq!(duration_within(s(60), Some(s(30))), s(30));
        assert_eq!(duration_within(s(60), Some(s(300))), s(54));
        assert!(duration_within(Duration::from_millis(5), None) < Duration::from_millis(5));
    }

    #[test]
    fn reason_names_cover_the_mask() {
        assert_eq!(reason_names(0), Vec::<&str>::new());
        assert_eq!(
            reason_names(REASON_SW_POWER_CAP | REASON_HW_THERMAL),
            ["sw_power_cap", "hw_thermal_slowdown"]
        );
    }
}
