//! Runs the selected checks in order and assembles the report.

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::Instant;

use crate::budget::Budget;
use crate::checks;
use crate::cli::Config;
use crate::fault::{self, Fault, Kind};
use crate::gpu::cuda::Cuda;
use crate::gpu::{self, dcgm, hbm, nvlink, soak, tensor, Backend};
use crate::schema::{CheckSummary, Outcome, Report, Status, SCHEMA_VERSION, TOOL};
use crate::{cpu, memory, storage, sys, VERSION};

fn log(msg: &str) {
    eprintln!("{TOOL}: {msg}");
}

/// Runs every check in `cfg`. The error is a usage error found only at run
/// time (an injection naming a CPU this run does not test).
pub fn run(cfg: &Config, cancel: Arc<AtomicBool>) -> Result<Report, String> {
    run_with(cfg, cancel, true)
}

/// `run`, with the choice of pinning cpu_compute's workers to their CPUs.
/// Tests run several of these at once and must not pin: workers sharing a
/// core would look like slow cores.
pub fn run_with(cfg: &Config, cancel: Arc<AtomicBool>, pin: bool) -> Result<Report, String> {
    run_on(cfg, cancel, pin, Cuda::open)
}

/// The injected faults of one GPU check, by position in `devices()`.
fn gpu_faults<B: Backend>(
    faults: &[Fault],
    check: &str,
    backend: &B,
) -> Result<Vec<(usize, Kind)>, String> {
    let devices = backend.devices();
    faults
        .iter()
        .filter(|f| f.check == check)
        .map(|f| {
            let index = fault::gpu_index(&f.device);
            match devices.iter().position(|d| Some(d.index) == index) {
                Some(at) => Ok((at, f.kind)),
                None => Err(format!(
                    "--inject-fault {}: {} is not among the GPUs under test ({})",
                    f.spec(),
                    f.device,
                    devices
                        .iter()
                        .map(|d| d.id())
                        .collect::<Vec<_>>()
                        .join(", ")
                )),
            }
        })
        .collect()
}

fn bit_flips(faults: &[(usize, Kind)]) -> Vec<(usize, u32)> {
    faults
        .iter()
        .filter_map(|(at, kind)| match kind {
            Kind::BitFlip(bit) => Some((*at, *bit)),
            Kind::Slow => None,
        })
        .collect()
}

/// One GPU check that runs on the driver.
fn gpu_check<B: Backend>(name: &str, cfg: &Config, backend: &B, budget: &Budget) -> Outcome {
    let faults = match gpu_faults(&cfg.faults, name, backend) {
        Ok(f) => f,
        // Checked before any check ran, so this is not reached.
        Err(e) => return Outcome::stopped(Status::Error, e),
    };
    match name {
        checks::GPU_HBM_BANDWIDTH => hbm::run(
            backend,
            &hbm::Config {
                fraction: cfg.gpu_memory_fraction,
                seed: cfg.seed,
                min_gbps: cfg.gpu_memory_min_gbps,
                flips: bit_flips(&faults),
                chunk_words: hbm::CHUNK_WORDS,
            },
            budget,
        ),
        checks::GPU_TENSOR_CORE => tensor::run(
            backend,
            &tensor::Config {
                n: cfg.gpu_matrix_size,
                rounds: cfg.gpu_rounds,
                cycles: cfg.gpu_cycles,
                seed: cfg.seed,
                slow_fraction: cfg.gpu_slow_fraction,
                min_rate: cfg.gpu_min_rate,
                faults,
            },
            budget,
        ),
        checks::GPU_POWER_THERMAL_SOAK => soak::run(
            backend,
            &soak::Config {
                n: cfg.gpu_soak_matrix_size,
                rounds: cfg.gpu_soak_rounds,
                seed: cfg.seed,
                duration: soak::duration_within(cfg.time_budget, cfg.gpu_soak_time),
                sample_every: soak::SAMPLE_EVERY,
                slow_fraction: cfg.gpu_slow_fraction,
                max_temp_c: cfg.gpu_max_temp_c,
                faults,
            },
            budget,
        ),
        checks::GPU_NVLINK_BANDWIDTH => nvlink::run(
            backend,
            &nvlink::Config {
                bytes: cfg.gpu_nvlink_bytes,
                seed: cfg.seed,
                min_gbps: cfg.gpu_nvlink_min_gbps,
                slow_fraction: cfg.gpu_slow_fraction,
                flips: bit_flips(&faults),
            },
            budget,
        ),
        other => Outcome::stopped(Status::Error, format!("no stressor for {other}")),
    }
}

/// `run_with`, with the GPU backend to use. `open` is called at most once,
/// and only when a GPU check that needs the driver is among the checks.
pub fn run_on<B: Backend>(
    cfg: &Config,
    cancel: Arc<AtomicBool>,
    pin: bool,
    open: impl FnOnce() -> Result<B, String>,
) -> Result<Report, String> {
    let allowed = sys::allowed_cpus();
    let want = if cfg.threads == 0 {
        allowed.len()
    } else {
        cfg.threads
    };
    if want > allowed.len() {
        log(&format!(
            "--threads {want} is more than the {} CPUs allowed; cpu_compute uses one worker per CPU",
            allowed.len()
        ));
    }
    let cpus: Vec<usize> = allowed.iter().copied().take(want).collect();

    let mut cpu_faults = Vec::new();
    for f in &cfg.faults {
        log(&format!(
            "WARNING: FAULT INJECTION ACTIVE: {}. This run fakes a hardware fault; \
             its results say nothing about this machine.",
            f.spec()
        ));
        if f.check == checks::CPU_COMPUTE {
            match fault::cpu_index(&f.device) {
                Some(n) if cpus.contains(&n) => cpu_faults.push((n, f.kind)),
                _ => {
                    return Err(format!(
                        "--inject-fault {}: {} is not among the CPUs under test ({:?})",
                        f.spec(),
                        f.device,
                        cpus
                    ))
                }
            }
        }
    }

    let needs_driver =
        |name: &String| checks::is_gpu(name) && name.as_str() != checks::GPU_DCGM_DIAG;
    let backend = cfg.checks.iter().any(needs_driver).then(|| {
        let opened = open();
        match &opened {
            Ok(b) => log(&format!(
                "GPUs: {} ({})",
                b.devices()
                    .iter()
                    .map(|d| format!("{} {} {}", d.id(), d.name, d.uuid))
                    .collect::<Vec<_>>()
                    .join(", "),
                b.description()
            )),
            Err(e) => log(&format!("GPUs: none usable: {e}")),
        }
        opened
    });
    if let Some(Ok(b)) = &backend {
        for name in cfg.checks.iter().filter(|n| needs_driver(n)) {
            gpu_faults(&cfg.faults, name, b)?;
        }
    }

    let mut report = Report {
        schema_version: SCHEMA_VERSION,
        tool: TOOL.to_string(),
        tool_version: VERSION.to_string(),
        seed: cfg.seed,
        injected: !cfg.faults.is_empty(),
        injections: cfg.faults.iter().map(|f| f.spec()).collect(),
        checks: Vec::new(),
        results: Vec::new(),
    };

    for name in &cfg.checks {
        let started = Instant::now();
        let outcome = if cancel.load(Ordering::Relaxed) {
            Outcome::stopped(Status::Cancelled, "cancelled before the check started")
        } else if let (true, Some(Err(why))) = (needs_driver(name), &backend) {
            gpu::unavailable(name, why)
        } else {
            log(&format!(
                "{name}: starting, time budget {:?}",
                cfg.time_budget
            ));
            let budget = Budget::new(cfg.time_budget, cancel.clone());
            match name.as_str() {
                checks::CPU_COMPUTE => cpu::run(
                    &cpu::Config {
                        seed: cfg.seed,
                        iterations: cfg.cpu_iterations,
                        cpus: cpus.clone(),
                        pin,
                        slow_fraction: cfg.cpu_slow_fraction,
                        faults: cpu_faults.clone(),
                    },
                    &budget,
                ),
                checks::MEMORY_PATTERN => memory::run(
                    &memory::Config {
                        bytes: cfg.memory_bytes,
                        threads: want.max(1),
                        seed: cfg.seed,
                        min_gbps: cfg.memory_min_gbps,
                        flip_bit: fault::bit_flip(&cfg.faults, checks::MEMORY_PATTERN),
                    },
                    &budget,
                ),
                checks::STORAGE_SCRATCH => storage::run(
                    &storage::Config {
                        dir: cfg.scratch_dir.clone(),
                        bytes: cfg.storage_bytes,
                        seed: cfg.seed,
                        min_mbps: cfg.storage_min_mbps,
                        flip_bit: fault::bit_flip(&cfg.faults, checks::STORAGE_SCRATCH),
                    },
                    &budget,
                ),
                checks::GPU_DCGM_DIAG => dcgm::run(
                    &dcgm::Config {
                        program: cfg.dcgmi.clone(),
                        level: cfg.dcgm_level,
                        host: cfg.dcgm_host.clone(),
                    },
                    &budget,
                ),
                other => match &backend {
                    Some(Ok(b)) if checks::is_gpu(other) => gpu_check(other, cfg, b, &budget),
                    _ => Outcome::stopped(Status::Error, format!("no stressor for {other}")),
                },
            }
        };
        let duration = started.elapsed();
        let failed = outcome.results.iter().filter(|r| !r.passed).count();
        log(&format!(
            "{name}: {:?} in {duration:.3?}, {} results, {failed} failed{}{}",
            outcome.status,
            outcome.results.len(),
            if outcome.message.is_empty() { "" } else { ": " },
            outcome.message
        ));
        for r in outcome.results.iter().filter(|r| !r.passed) {
            log(&format!(
                "{name}: FAILED on {}: {}{}",
                r.device,
                r.failure.as_deref().unwrap_or("?"),
                if r.injected { " (INJECTED)" } else { "" }
            ));
        }
        report.checks.push(CheckSummary {
            name: name.clone(),
            status: outcome.status,
            message: outcome.message,
            duration_ms: duration.as_millis() as u64,
        });
        report.results.extend(outcome.results);
    }
    Ok(report)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::gpu::fake::{Fake, FakeGpu};
    use crate::gpu::workload;
    use std::time::Duration;

    fn small() -> Config {
        Config {
            cpu_iterations: cpu::SHORT_ITERATIONS,
            memory_bytes: 1 << 20,
            storage_bytes: 1 << 20,
            threads: 2,
            ..Config::default()
        }
    }

    fn fresh() -> Arc<AtomicBool> {
        Arc::new(AtomicBool::new(false))
    }

    fn run(cfg: &Config, cancel: Arc<AtomicBool>) -> Result<Report, String> {
        run_with(cfg, cancel, false)
    }

    #[test]
    fn a_default_shaped_run_is_valid_and_passes() {
        let r = run(&small(), fresh()).unwrap();
        r.validate().unwrap();
        assert!(!r.injected && r.injections.is_empty());
        let names: Vec<&str> = r.checks.iter().map(|c| c.name.as_str()).collect();
        assert_eq!(names, checks::HOST);
        assert!(r.checks.iter().all(|c| c.status == Status::Completed));
        assert!(r.results.iter().all(|x| x.passed), "{:?}", r.results);
        // The document survives the trip through JSON unchanged.
        let text = serde_json::to_string(&r).unwrap();
        assert_eq!(serde_json::from_str::<Report>(&text).unwrap(), r);
    }

    /// The checks that need the driver, at sizes a CPU can do in a moment.
    fn small_gpu() -> Config {
        Config {
            checks: checks::GPU[..4].iter().map(|s| s.to_string()).collect(),
            gpu_matrix_size: workload::SHORT_N,
            gpu_rounds: workload::SHORT_ROUNDS,
            gpu_soak_matrix_size: workload::SHORT_N,
            gpu_soak_rounds: workload::SHORT_ROUNDS,
            gpu_cycles: 2,
            gpu_nvlink_bytes: 32 << 10,
            gpu_soak_time: Some(Duration::from_millis(100)),
            // Nothing short of a standstill is slow on a shared test machine.
            gpu_slow_fraction: 0.001,
            ..small()
        }
    }

    fn fake(gpus: usize) -> impl FnOnce() -> Result<Fake, String> {
        move || Ok(Fake::new(vec![FakeGpu::default(); gpus]))
    }

    #[test]
    fn without_a_driver_gpu_checks_are_unavailable_and_the_rest_still_runs() {
        let mut cfg = small();
        cfg.checks = vec![
            checks::GPU_HBM_BANDWIDTH.to_string(),
            checks::MEMORY_PATTERN.to_string(),
            checks::GPU_TENSOR_CORE.to_string(),
        ];
        let mut opens = 0;
        let no_driver = || -> Result<Fake, String> {
            opens += 1;
            Err("cannot load libcuda.so.1".into())
        };
        let r = run_on(&cfg, fresh(), false, no_driver).unwrap();
        r.validate().unwrap();
        assert_eq!(opens, 1);
        for at in [0, 2] {
            assert_eq!(r.checks[at].status, Status::Unavailable);
            assert!(
                r.checks[at]
                    .message
                    .contains("is not available: cannot load libcuda.so.1"),
                "{}",
                r.checks[at].message
            );
        }
        assert_eq!(r.checks[1].status, Status::Completed);
        assert!(r.results.iter().all(|x| x.check == checks::MEMORY_PATTERN));
    }

    #[test]
    fn the_real_driver_is_absent_here_or_lists_a_gpu() {
        // Wherever the tests run, asking for a GPU check gives a valid
        // document: unavailable with no driver, results with one.
        let mut cfg = small_gpu();
        cfg.checks = vec![checks::GPU_HBM_BANDWIDTH.to_string()];
        cfg.gpu_memory_fraction = 0.01;
        let r = run(&cfg, fresh()).unwrap();
        r.validate().unwrap();
        assert!(matches!(
            r.checks[0].status,
            Status::Unavailable | Status::Completed
        ));
    }

    #[test]
    fn the_driver_is_not_opened_for_host_checks_or_dcgm() {
        let mut cfg = small();
        cfg.checks.push(checks::GPU_DCGM_DIAG.to_string());
        cfg.dcgmi = "dcgmi-that-is-not-installed".into();
        let never = || -> Result<Fake, String> { panic!("the driver was opened") };
        let r = run_on(&cfg, fresh(), false, never).unwrap();
        r.validate().unwrap();
        assert_eq!(r.checks[3].status, Status::Unavailable);
        assert!(r.checks[3]
            .message
            .contains("gpu_dcgm_diag is not available"));
    }

    #[test]
    fn gpu_checks_run_on_every_gpu_and_pass() {
        let r = run_on(&small_gpu(), fresh(), false, fake(2)).unwrap();
        r.validate().unwrap();
        let statuses: Vec<Status> = r.checks.iter().map(|c| c.status).collect();
        assert_eq!(statuses, [Status::Completed; 4], "{:?}", r.checks);
        assert!(r.results.iter().all(|x| x.passed), "{:?}", r.results);
        let devices = |check: &str| -> Vec<&str> {
            r.results
                .iter()
                .filter(|x| x.check == check)
                .map(|x| x.device.as_str())
                .collect()
        };
        assert_eq!(devices(checks::GPU_HBM_BANDWIDTH), ["gpu0", "gpu1"]);
        assert_eq!(devices(checks::GPU_TENSOR_CORE), ["*", "gpu0", "gpu1"]);
        assert_eq!(
            devices(checks::GPU_NVLINK_BANDWIDTH),
            ["gpu0-gpu1", "gpu1-gpu0"]
        );
        assert_eq!(
            devices(checks::GPU_POWER_THERMAL_SOAK),
            ["*", "gpu0", "gpu1"]
        );
        let text = serde_json::to_string(&r).unwrap();
        assert_eq!(serde_json::from_str::<Report>(&text).unwrap(), r);
    }

    #[test]
    fn with_one_gpu_only_the_pair_check_is_unavailable() {
        let r = run_on(&small_gpu(), fresh(), false, fake(1)).unwrap();
        r.validate().unwrap();
        let statuses: Vec<Status> = r.checks.iter().map(|c| c.status).collect();
        assert_eq!(
            statuses,
            [
                Status::Completed,
                Status::Completed,
                Status::Unavailable,
                Status::Completed
            ]
        );
        assert!(r.checks[2].message.contains("at least 2"));
        assert!(r.results.iter().all(|x| x.passed), "{:?}", r.results);
    }

    #[test]
    fn gpu_injections_fail_the_named_gpu_in_each_check() {
        let mut cfg = small_gpu();
        cfg.faults = vec![
            Fault::parse("gpu_hbm_bandwidth:gpu1:bitflip:9").unwrap(),
            Fault::parse("gpu_tensor_core:gpu0").unwrap(),
            Fault::parse("gpu_nvlink_bandwidth:gpu1").unwrap(),
            Fault::parse("gpu_power_thermal_soak:gpu1:bitflip:3").unwrap(),
        ];
        let r = run_on(&cfg, fresh(), false, fake(2)).unwrap();
        r.validate().unwrap();
        assert!(r.injected);
        assert_eq!(r.injections.len(), 4);
        let failed: Vec<(&str, &str, &str)> = r
            .results
            .iter()
            .filter(|x| !x.passed)
            .map(|x| {
                assert!(x.injected, "{x:?}");
                (
                    x.check.as_str(),
                    x.device.as_str(),
                    x.failure.as_deref().unwrap(),
                )
            })
            .collect();
        assert_eq!(
            failed,
            [
                ("gpu_hbm_bandwidth", "gpu1", "gpu_memory_miscompare"),
                ("gpu_tensor_core", "gpu0", "gpu_digest_mismatch"),
                ("gpu_nvlink_bandwidth", "gpu0-gpu1", "gpu_p2p_miscompare"),
                ("gpu_power_thermal_soak", "gpu1", "gpu_digest_mismatch"),
            ]
        );
    }

    #[test]
    fn an_injection_on_a_gpu_that_is_not_there_is_a_usage_error() {
        let mut cfg = small_gpu();
        cfg.faults = vec![Fault::parse("gpu_tensor_core:gpu5").unwrap()];
        let err = run_on(&cfg, fresh(), false, fake(2)).unwrap_err();
        assert!(
            err.contains("gpu5 is not among the GPUs under test (gpu0, gpu1)"),
            "{err}"
        );
    }

    #[test]
    fn a_gpu_check_gets_its_own_time_budget() {
        let mut cfg = small_gpu();
        cfg.checks.insert(0, checks::CPU_COMPUTE.to_string());
        cfg.cpu_iterations = u64::MAX;
        cfg.time_budget = Duration::from_millis(500);
        cfg.gpu_soak_time = None;
        let start = Instant::now();
        let r = run_on(&cfg, fresh(), false, fake(2)).unwrap();
        r.validate().unwrap();
        assert_eq!(r.checks[0].status, Status::TimedOut);
        // The soak holds its load for the budget less a tenth, and completes.
        let soak = r.checks.last().unwrap();
        assert_eq!(soak.status, Status::Completed);
        assert!(
            (440..2000).contains(&soak.duration_ms),
            "{}",
            soak.duration_ms
        );
        assert!(start.elapsed() < Duration::from_secs(20));
    }

    #[test]
    fn injections_are_recorded_and_fail_the_named_device() {
        let mut cfg = small();
        cfg.faults = vec![
            Fault::parse("cpu_compute:cpu1:bitflip:7").unwrap(),
            Fault::parse("memory_pattern:*").unwrap(),
            Fault::parse("storage_scratch:*:bitflip:2").unwrap(),
        ];
        if sys::allowed_cpus().len() < 2 {
            cfg.faults.remove(0);
        }
        let r = run(&cfg, fresh()).unwrap();
        r.validate().unwrap();
        assert!(r.injected);
        assert_eq!(r.injections.len(), cfg.faults.len());
        let failed: Vec<(&str, &str, &str)> = r
            .results
            .iter()
            .filter(|x| !x.passed)
            .map(|x| {
                assert!(x.injected, "{x:?}");
                (
                    x.check.as_str(),
                    x.device.as_str(),
                    x.failure.as_deref().unwrap(),
                )
            })
            .collect();
        let mut want = vec![
            ("memory_pattern", "*", "memory_miscompare"),
            ("storage_scratch", "*", "storage_miscompare"),
        ];
        if cfg.faults.len() == 3 {
            want.insert(0, ("cpu_compute", "cpu1", "cpu_digest_mismatch"));
        }
        assert_eq!(failed, want);
    }

    #[test]
    fn an_injection_on_a_cpu_not_under_test_is_a_usage_error() {
        let mut cfg = small();
        cfg.faults = vec![Fault::parse("cpu_compute:cpu100000").unwrap()];
        let err = run(&cfg, fresh()).unwrap_err();
        assert!(err.contains("not among the CPUs"), "{err}");
    }

    #[test]
    fn a_cancelled_run_marks_every_check_cancelled() {
        let cancel = fresh();
        cancel.store(true, Ordering::Relaxed);
        let r = run(&small(), cancel).unwrap();
        r.validate().unwrap();
        assert!(r.checks.iter().all(|c| c.status == Status::Cancelled));
        assert!(r.results.is_empty());
    }

    #[test]
    fn each_check_gets_its_own_time_budget() {
        let mut cfg = small();
        cfg.cpu_iterations = u64::MAX;
        cfg.time_budget = Duration::from_millis(100);
        let start = Instant::now();
        let r = run(&cfg, fresh()).unwrap();
        r.validate().unwrap();
        assert!(start.elapsed() < Duration::from_secs(10));
        assert_eq!(r.checks[0].status, Status::TimedOut);
        // The CPU check used up its budget; the others still had theirs.
        assert_eq!(r.checks[1].status, Status::Completed);
        assert_eq!(r.checks[2].status, Status::Completed);
    }
}
