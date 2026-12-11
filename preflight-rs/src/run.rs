//! Runs the selected checks in order and assembles the report.

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::Instant;

use crate::budget::Budget;
use crate::checks;
use crate::cli::Config;
use crate::fault;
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
        } else if checks::is_gpu(name) {
            checks::unavailable(name)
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
                other => Outcome::stopped(Status::Error, format!("no stressor for {other}")),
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
    use crate::fault::Fault;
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

    #[test]
    fn gpu_checks_are_unavailable_and_the_rest_still_runs() {
        let mut cfg = small();
        cfg.checks = vec![
            checks::GPU_HBM_BANDWIDTH.to_string(),
            checks::MEMORY_PATTERN.to_string(),
        ];
        let r = run(&cfg, fresh()).unwrap();
        r.validate().unwrap();
        assert_eq!(r.checks[0].status, Status::Unavailable);
        assert!(r.checks[0].message.contains("not available in this build"));
        assert_eq!(r.checks[1].status, Status::Completed);
        assert!(r.results.iter().all(|x| x.check == checks::MEMORY_PATTERN));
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
