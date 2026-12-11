//! Command line. Hand-rolled: a few dozen flags do not need a dependency.

use std::path::PathBuf;
use std::time::Duration;

use crate::checks;
use crate::cpu;
use crate::fault::{Fault, ALLOW_ENV};
use crate::gpu::{self, dcgm, hbm, nvlink, tensor, workload};
use crate::memory;
use crate::storage;

pub const DEFAULT_TIME_BUDGET: Duration = Duration::from_secs(60);

pub const HELP: &str = "\
node-component-preflight: stress one node's components and report in JSON.

Runs the selected checks one after another and prints ONE JSON document on
stdout (schema in preflight-rs/README.md). Logs go to stderr.

Usage: node-component-preflight [flags]

Checks:
  --checks LIST           comma-separated check names or groups (default: host)
                            host  cpu_compute, memory_pattern, storage_scratch
                            gpu   gpu_hbm_bandwidth, gpu_tensor_core,
                                  gpu_nvlink_bandwidth, gpu_power_thermal_soak,
                                  gpu_dcgm_diag. Each is reported unavailable
                                  where it cannot run: no NVIDIA driver or GPU
                                  (or the static build, which cannot load the
                                  driver), one GPU for nvlink, no dcgmi.
                            all   host and gpu
  --list-checks           print every check name and exit

Limits:
  --time-budget DUR       time limit for EACH check: 500ms, 30s, 2m, 1h; a
                          bare number is seconds (default: 60s)
  --threads N             worker threads; 0 means one per allowed CPU
                          (default: 0). cpu_compute uses at most one per CPU.
  --seed N                seed for every pattern and workload (default: 1)

cpu_compute:
  --cpu-iterations N      workload length per core (default: 20000). Only the
                          default seed with 20000 or 64 iterations has an
                          embedded known answer; other runs compare cores
                          with each other only.
  --cpu-slow-fraction F   a pinned core below F x the median throughput fails
                          as slow, 0 < F < 1 (default: 0.5)

memory_pattern:
  --memory-bytes SIZE     memory to test: 4096, 512M, 8G (default: 256M)
  --memory-min-gbps F     fail below this bandwidth in GB/s (default: off)

storage_scratch:
  --scratch-dir DIR       existing directory on the disk to test
                          (default: the system temporary directory)
  --storage-bytes SIZE    size of the scratch file (default: 64M)
  --storage-min-mbps F    fail below this write throughput in MB/s, fsync
                          included (default: off)

GPU checks (every GPU the driver lists is tested, as gpu<N>):
  --gpu-memory-fraction F gpu_hbm_bandwidth: share of each GPU's free memory
                          to fill and verify, 0 < F <= 1 (default: 0.9)
  --gpu-memory-min-gbps F fail a GPU below this copy bandwidth in GB/s
                          (default: off)
  --gpu-matrix-size N     gpu_tensor_core: the matrices are N x N
                          (default: 1024)
  --gpu-rounds N          gpu_tensor_core: matmul rounds per cycle (default:
                          64). Only the default seed has embedded known
                          answers, for 1024 x 64, 4096 x 4 and 64 x 4; other
                          runs compare GPUs with each other and each GPU's
                          cycles with its first.
  --gpu-cycles N          gpu_tensor_core: cycles to run (default: 8)
  --gpu-slow-fraction F   a GPU (or a pair of GPUs) below F x its peers'
                          median fails as slow; also the soak's limit for
                          power against peers and for throughput at the end
                          against the start, 0 < F < 1 (default: 0.5)
  --gpu-min-rate F        gpu_tensor_core: fail a GPU below this many rounds
                          per second (default: off)
  --gpu-soak-time DUR     gpu_power_thermal_soak: how long to hold the load
                          (default and at most: the time budget less a tenth)
  --gpu-soak-matrix-size N  the soak's matrices (default: 4096, which keeps
                          an H100 near its power limit)
  --gpu-soak-rounds N     the soak's rounds per cycle (default: 4)
  --gpu-max-temp C        the soak fails a GPU that reaches this temperature
                          (default: the GPU's own slowdown temperature)
  --gpu-nvlink-bytes SIZE gpu_nvlink_bandwidth: bytes per copy (default: 1G)
  --gpu-nvlink-min-gbps F fail a pair below this bandwidth (default: off)
  --dcgm-level N          gpu_dcgm_diag: the dcgmi diag -r level, 1 to 4
                          (default: 2)
  --dcgm-host HOST        the DCGM host engine, as dcgmi --host takes it
  --dcgmi PATH            the dcgmi to run (default: dcgmi on PATH)

Output:
  --pretty                indent the JSON
  --cpu-digest            print the cpu_compute digest for --seed and
                          --cpu-iterations and exit (to regenerate the
                          embedded known answers)
  --gpu-digest            the same for the GPU matmul, computed on the CPU,
                          for --seed, --gpu-matrix-size and --gpu-rounds
  --version               print the version and exit
  --help                  print this help and exit

Exit status:
  0  the run finished and the document says what was found (pass or fail,
     and per check: completed, unavailable, timed_out or error)
  1  internal error; no valid document was produced
  2  bad usage
  3  interrupted by SIGTERM or SIGINT; the document marks what was cancelled
";

#[derive(Debug, Clone, PartialEq)]
pub struct Config {
    pub checks: Vec<String>,
    pub time_budget: Duration,
    /// 0 means one per allowed CPU.
    pub threads: usize,
    pub seed: u64,
    pub cpu_iterations: u64,
    pub cpu_slow_fraction: f64,
    pub memory_bytes: u64,
    pub memory_min_gbps: Option<f64>,
    pub scratch_dir: PathBuf,
    pub storage_bytes: u64,
    pub storage_min_mbps: Option<f64>,
    pub gpu_memory_fraction: f64,
    pub gpu_memory_min_gbps: Option<f64>,
    pub gpu_matrix_size: u32,
    pub gpu_rounds: u64,
    pub gpu_cycles: u64,
    pub gpu_slow_fraction: f64,
    pub gpu_min_rate: Option<f64>,
    /// None means the time budget less a tenth.
    pub gpu_soak_time: Option<Duration>,
    pub gpu_soak_matrix_size: u32,
    pub gpu_soak_rounds: u64,
    /// None means the GPU's own slowdown temperature.
    pub gpu_max_temp_c: Option<f64>,
    pub gpu_nvlink_bytes: u64,
    pub gpu_nvlink_min_gbps: Option<f64>,
    pub dcgm_level: u32,
    pub dcgm_host: Option<String>,
    pub dcgmi: PathBuf,
    pub pretty: bool,
    pub faults: Vec<Fault>,
}

impl Default for Config {
    fn default() -> Self {
        Config {
            checks: checks::HOST.iter().map(|s| s.to_string()).collect(),
            time_budget: DEFAULT_TIME_BUDGET,
            threads: 0,
            seed: cpu::DEFAULT_SEED,
            cpu_iterations: cpu::DEFAULT_ITERATIONS,
            cpu_slow_fraction: cpu::DEFAULT_SLOW_FRACTION,
            memory_bytes: memory::DEFAULT_BYTES,
            memory_min_gbps: None,
            scratch_dir: std::env::temp_dir(),
            storage_bytes: storage::DEFAULT_BYTES,
            storage_min_mbps: None,
            gpu_memory_fraction: hbm::DEFAULT_FRACTION,
            gpu_memory_min_gbps: None,
            gpu_matrix_size: workload::DEFAULT_N,
            gpu_rounds: workload::DEFAULT_ROUNDS,
            gpu_cycles: tensor::DEFAULT_CYCLES,
            gpu_slow_fraction: gpu::DEFAULT_SLOW_FRACTION,
            gpu_min_rate: None,
            gpu_soak_time: None,
            gpu_soak_matrix_size: workload::SOAK_N,
            gpu_soak_rounds: workload::SOAK_ROUNDS,
            gpu_max_temp_c: None,
            gpu_nvlink_bytes: nvlink::DEFAULT_BYTES,
            gpu_nvlink_min_gbps: None,
            dcgm_level: dcgm::DEFAULT_LEVEL,
            dcgm_host: None,
            dcgmi: PathBuf::from(dcgm::DEFAULT_PROGRAM),
            pretty: false,
            faults: Vec::new(),
        }
    }
}

#[derive(Debug, Clone, PartialEq)]
pub enum Command {
    Run(Box<Config>),
    Help,
    Version,
    ListChecks,
    CpuDigest {
        seed: u64,
        iterations: u64,
    },
    /// With --gpu-matrix-size and --gpu-rounds.
    GpuDigest {
        seed: u64,
        n: u32,
        rounds: u64,
    },
}

/// Parses "500ms", "30s", "2m", "1h" or a bare number of seconds.
pub fn parse_duration(s: &str) -> Result<Duration, String> {
    let bad = || format!("bad duration {s:?} (want e.g. 500ms, 30s, 2m, 1h)");
    let (digits, per_unit_ms) = if let Some(n) = s.strip_suffix("ms") {
        (n, 1u64)
    } else if let Some(n) = s.strip_suffix('s') {
        (n, 1000)
    } else if let Some(n) = s.strip_suffix('m') {
        (n, 60_000)
    } else if let Some(n) = s.strip_suffix('h') {
        (n, 3_600_000)
    } else {
        (s, 1000)
    };
    let n: u64 = digits.parse().map_err(|_| bad())?;
    n.checked_mul(per_unit_ms)
        .map(Duration::from_millis)
        .ok_or_else(bad)
}

/// Parses a byte count with an optional binary suffix: K, M, G, T, with or
/// without a trailing "i", "B" or "iB".
pub fn parse_size(s: &str) -> Result<u64, String> {
    let bad = || format!("bad size {s:?} (want e.g. 4096, 512M, 8G)");
    let t = s
        .strip_suffix("iB")
        .or_else(|| s.strip_suffix('B'))
        .or_else(|| s.strip_suffix('i'))
        .unwrap_or(s);
    let (digits, shift) = match t.chars().last() {
        Some('K') | Some('k') => (&t[..t.len() - 1], 10),
        Some('M') | Some('m') => (&t[..t.len() - 1], 20),
        Some('G') | Some('g') => (&t[..t.len() - 1], 30),
        Some('T') | Some('t') => (&t[..t.len() - 1], 40),
        _ => (t, 0),
    };
    let n: u64 = digits.parse().map_err(|_| bad())?;
    n.checked_mul(1u64 << shift).ok_or_else(bad)
}

fn parse_checks(list: &str) -> Result<Vec<String>, String> {
    let mut out: Vec<String> = Vec::new();
    let mut add = |names: &[&str]| {
        for n in names {
            if !out.iter().any(|o| o == n) {
                out.push(n.to_string());
            }
        }
    };
    for item in list.split(',').map(str::trim) {
        match item {
            "host" => add(&checks::HOST),
            "gpu" => add(&checks::GPU),
            "all" => {
                add(&checks::HOST);
                add(&checks::GPU);
            }
            name if checks::is_host(name) || checks::is_gpu(name) => add(&[name]),
            other => {
                return Err(format!(
                    "unknown check {other:?}; see --list-checks for the names"
                ))
            }
        }
    }
    Ok(out)
}

fn number<T: std::str::FromStr>(flag: &str, v: &str) -> Result<T, String> {
    v.parse()
        .map_err(|_| format!("{flag}: {v:?} is not a valid number"))
}

fn positive_rate(flag: &str, v: &str) -> Result<Option<f64>, String> {
    let f: f64 = number(flag, v)?;
    if !f.is_finite() || f < 0.0 {
        return Err(format!("{flag} must be a number that is not negative"));
    }
    // Zero means off, like leaving the flag out.
    Ok((f > 0.0).then_some(f))
}

/// Parses the arguments after the program name. `allow_injection` is whether
/// the environment permits --inject-fault (see fault.rs).
pub fn parse<I>(args: I, allow_injection: bool) -> Result<Command, String>
where
    I: IntoIterator<Item = String>,
{
    let mut cfg = Config::default();
    let mut cpu_digest = false;
    let mut gpu_digest = false;
    let mut it = args.into_iter();
    while let Some(arg) = it.next() {
        let (flag, inline) = match arg.split_once('=') {
            Some((f, v)) if f.starts_with("--") => (f.to_string(), Some(v.to_string())),
            _ => (arg.clone(), None),
        };
        let flag = flag.as_str();
        // Flags that take no value.
        let switch = matches!(
            flag,
            "--help"
                | "-h"
                | "--version"
                | "--list-checks"
                | "--pretty"
                | "--cpu-digest"
                | "--gpu-digest"
        );
        if switch {
            if inline.is_some() {
                return Err(format!("{flag} takes no value"));
            }
            match flag {
                "--help" | "-h" => return Ok(Command::Help),
                "--version" => return Ok(Command::Version),
                "--list-checks" => return Ok(Command::ListChecks),
                "--pretty" => cfg.pretty = true,
                "--gpu-digest" => gpu_digest = true,
                _ => cpu_digest = true,
            }
            continue;
        }
        let known = matches!(
            flag,
            "--checks"
                | "--time-budget"
                | "--threads"
                | "--seed"
                | "--cpu-iterations"
                | "--cpu-slow-fraction"
                | "--memory-bytes"
                | "--memory-min-gbps"
                | "--scratch-dir"
                | "--storage-bytes"
                | "--storage-min-mbps"
                | "--gpu-memory-fraction"
                | "--gpu-memory-min-gbps"
                | "--gpu-matrix-size"
                | "--gpu-rounds"
                | "--gpu-cycles"
                | "--gpu-slow-fraction"
                | "--gpu-min-rate"
                | "--gpu-soak-time"
                | "--gpu-soak-matrix-size"
                | "--gpu-soak-rounds"
                | "--gpu-max-temp"
                | "--gpu-nvlink-bytes"
                | "--gpu-nvlink-min-gbps"
                | "--dcgm-level"
                | "--dcgm-host"
                | "--dcgmi"
                | "--inject-fault"
        );
        if !known {
            return Err(format!("unknown argument {arg:?}"));
        }
        let v = match inline.or_else(|| it.next()) {
            Some(v) => v,
            None => return Err(format!("{flag} needs a value")),
        };
        match flag {
            "--checks" => cfg.checks = parse_checks(&v)?,
            "--time-budget" => {
                cfg.time_budget = parse_duration(&v)?;
                if cfg.time_budget.is_zero() {
                    return Err("--time-budget must be more than zero".into());
                }
            }
            "--threads" => cfg.threads = number(flag, &v)?,
            "--seed" => cfg.seed = number(flag, &v)?,
            "--cpu-iterations" => {
                cfg.cpu_iterations = number(flag, &v)?;
                if cfg.cpu_iterations == 0 {
                    return Err("--cpu-iterations must be at least 1".into());
                }
            }
            "--cpu-slow-fraction" => {
                cfg.cpu_slow_fraction = number(flag, &v)?;
                if !(cfg.cpu_slow_fraction > 0.0 && cfg.cpu_slow_fraction < 1.0) {
                    return Err("--cpu-slow-fraction must be between 0 and 1".into());
                }
            }
            "--memory-bytes" => cfg.memory_bytes = parse_size(&v)?,
            "--memory-min-gbps" => cfg.memory_min_gbps = positive_rate(flag, &v)?,
            "--scratch-dir" => cfg.scratch_dir = PathBuf::from(v),
            "--storage-bytes" => cfg.storage_bytes = parse_size(&v)?,
            "--storage-min-mbps" => cfg.storage_min_mbps = positive_rate(flag, &v)?,
            "--gpu-memory-fraction" => {
                cfg.gpu_memory_fraction = number(flag, &v)?;
                if !(cfg.gpu_memory_fraction > 0.0 && cfg.gpu_memory_fraction <= 1.0) {
                    return Err("--gpu-memory-fraction must be more than 0 and at most 1".into());
                }
            }
            "--gpu-memory-min-gbps" => cfg.gpu_memory_min_gbps = positive_rate(flag, &v)?,
            "--gpu-matrix-size" | "--gpu-soak-matrix-size" => {
                let n: u32 = number(flag, &v)?;
                if n == 0 || n > workload::MAX_N {
                    return Err(format!("{flag} must be between 1 and {}", workload::MAX_N));
                }
                if flag == "--gpu-matrix-size" {
                    cfg.gpu_matrix_size = n;
                } else {
                    cfg.gpu_soak_matrix_size = n;
                }
            }
            "--gpu-rounds" | "--gpu-soak-rounds" => {
                let rounds: u64 = number(flag, &v)?;
                if rounds == 0 {
                    return Err(format!("{flag} must be at least 1"));
                }
                if flag == "--gpu-rounds" {
                    cfg.gpu_rounds = rounds;
                } else {
                    cfg.gpu_soak_rounds = rounds;
                }
            }
            "--gpu-cycles" => {
                cfg.gpu_cycles = number(flag, &v)?;
                if cfg.gpu_cycles == 0 {
                    return Err("--gpu-cycles must be at least 1".into());
                }
            }
            "--gpu-slow-fraction" => {
                cfg.gpu_slow_fraction = number(flag, &v)?;
                if !(cfg.gpu_slow_fraction > 0.0 && cfg.gpu_slow_fraction < 1.0) {
                    return Err("--gpu-slow-fraction must be between 0 and 1".into());
                }
            }
            "--gpu-min-rate" => cfg.gpu_min_rate = positive_rate(flag, &v)?,
            "--gpu-soak-time" => {
                let d = parse_duration(&v)?;
                if d.is_zero() {
                    return Err("--gpu-soak-time must be more than zero".into());
                }
                cfg.gpu_soak_time = Some(d);
            }
            "--gpu-max-temp" => cfg.gpu_max_temp_c = positive_rate(flag, &v)?,
            "--gpu-nvlink-bytes" => {
                cfg.gpu_nvlink_bytes = parse_size(&v)?;
                if cfg.gpu_nvlink_bytes < 8 {
                    return Err("--gpu-nvlink-bytes must be at least 8".into());
                }
            }
            "--gpu-nvlink-min-gbps" => cfg.gpu_nvlink_min_gbps = positive_rate(flag, &v)?,
            "--dcgm-level" => {
                cfg.dcgm_level = number(flag, &v)?;
                if !(1..=dcgm::MAX_LEVEL).contains(&cfg.dcgm_level) {
                    return Err(format!("--dcgm-level must be 1 to {}", dcgm::MAX_LEVEL));
                }
            }
            "--dcgm-host" => cfg.dcgm_host = Some(v),
            "--dcgmi" => cfg.dcgmi = PathBuf::from(v),
            _ => cfg.faults.push(Fault::parse(&v)?),
        }
    }
    if cpu_digest {
        return Ok(Command::CpuDigest {
            seed: cfg.seed,
            iterations: cfg.cpu_iterations,
        });
    }
    if gpu_digest {
        return Ok(Command::GpuDigest {
            seed: cfg.seed,
            n: cfg.gpu_matrix_size,
            rounds: cfg.gpu_rounds,
        });
    }
    if !cfg.faults.is_empty() && !allow_injection {
        return Err(format!(
            "--inject-fault fakes a hardware fault and is refused unless {ALLOW_ENV}=1 is set"
        ));
    }
    for f in &cfg.faults {
        if !cfg.checks.contains(&f.check) {
            return Err(format!(
                "--inject-fault {}: {} is not among the checks to run",
                f.spec(),
                f.check
            ));
        }
    }
    Ok(Command::Run(Box::new(cfg)))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::fault::Kind;

    fn args(s: &str) -> Vec<String> {
        s.split_whitespace().map(String::from).collect()
    }

    fn run(s: &str) -> Config {
        match parse(args(s), false) {
            Ok(Command::Run(c)) => *c,
            other => panic!("{s}: {other:?}"),
        }
    }

    #[test]
    fn defaults() {
        let c = run("");
        assert_eq!(c, Config::default());
        assert_eq!(
            c.checks,
            ["cpu_compute", "memory_pattern", "storage_scratch"]
        );
        assert_eq!(c.time_budget, Duration::from_secs(60));
        assert_eq!((c.threads, c.seed), (0, 1));
    }

    #[test]
    fn every_flag_in_both_spellings() {
        let c = run(
            "--checks cpu_compute,gpu --time-budget=1500ms --threads 4 --seed=9 \
             --cpu-iterations 64 --cpu-slow-fraction 0.25 --memory-bytes 2G --memory-min-gbps=3.5 \
             --scratch-dir /scratch --storage-bytes=16MiB --storage-min-mbps 200 --pretty",
        );
        assert_eq!(c.checks.len(), 6);
        assert_eq!(c.checks[0], "cpu_compute");
        assert_eq!(c.time_budget, Duration::from_millis(1500));
        assert_eq!((c.threads, c.seed, c.cpu_iterations), (4, 9, 64));
        assert_eq!(c.cpu_slow_fraction, 0.25);
        assert_eq!(c.memory_bytes, 2 << 30);
        assert_eq!(c.memory_min_gbps, Some(3.5));
        assert_eq!(c.scratch_dir, PathBuf::from("/scratch"));
        assert_eq!(c.storage_bytes, 16 << 20);
        assert_eq!(c.storage_min_mbps, Some(200.0));
        assert!(c.pretty);
    }

    #[test]
    fn every_gpu_flag() {
        let c = run(
            "--checks gpu --gpu-memory-fraction 0.5 --gpu-memory-min-gbps=300 --gpu-matrix-size 64 \
             --gpu-rounds 4 --gpu-cycles=2 --gpu-slow-fraction 0.25 --gpu-min-rate 10 \
             --gpu-soak-time 90s --gpu-soak-matrix-size 2048 --gpu-soak-rounds=8 --gpu-max-temp=80 --gpu-nvlink-bytes 256M \
             --gpu-nvlink-min-gbps 20 --dcgm-level 3 --dcgm-host engine:5555 --dcgmi /opt/dcgmi",
        );
        assert_eq!(c.checks, checks::GPU);
        assert_eq!(c.gpu_memory_fraction, 0.5);
        assert_eq!(c.gpu_memory_min_gbps, Some(300.0));
        assert_eq!((c.gpu_matrix_size, c.gpu_rounds, c.gpu_cycles), (64, 4, 2));
        assert_eq!(c.gpu_slow_fraction, 0.25);
        assert_eq!(c.gpu_min_rate, Some(10.0));
        assert_eq!(c.gpu_soak_time, Some(Duration::from_secs(90)));
        assert_eq!((c.gpu_soak_matrix_size, c.gpu_soak_rounds), (2048, 8));
        assert_eq!(c.gpu_max_temp_c, Some(80.0));
        assert_eq!(c.gpu_nvlink_bytes, 256 << 20);
        assert_eq!(c.gpu_nvlink_min_gbps, Some(20.0));
        assert_eq!(c.dcgm_level, 3);
        assert_eq!(c.dcgm_host.as_deref(), Some("engine:5555"));
        assert_eq!(c.dcgmi, PathBuf::from("/opt/dcgmi"));

        let d = run("");
        assert_eq!(d.gpu_memory_fraction, 0.9);
        assert_eq!(
            (d.gpu_matrix_size, d.gpu_rounds, d.gpu_cycles),
            (1024, 64, 8)
        );
        assert_eq!((d.gpu_soak_time, d.gpu_max_temp_c), (None, None));
        assert_eq!((d.gpu_soak_matrix_size, d.gpu_soak_rounds), (4096, 4));
        assert_eq!((d.gpu_nvlink_bytes, d.dcgm_level), (1 << 30, 2));
    }

    #[test]
    fn check_groups_expand_without_duplicates() {
        assert_eq!(run("--checks all").checks.len(), 8);
        assert_eq!(run("--checks host,cpu_compute,all").checks.len(), 8);
        assert_eq!(
            run("--checks gpu_hbm_bandwidth").checks,
            ["gpu_hbm_bandwidth"]
        );
    }

    #[test]
    fn other_commands() {
        assert_eq!(parse(args("--help"), false), Ok(Command::Help));
        assert_eq!(parse(args("--seed 3 -h"), false), Ok(Command::Help));
        assert_eq!(parse(args("--version"), false), Ok(Command::Version));
        assert_eq!(parse(args("--list-checks"), false), Ok(Command::ListChecks));
        assert_eq!(
            parse(args("--cpu-digest --seed 5 --cpu-iterations 7"), false),
            Ok(Command::CpuDigest {
                seed: 5,
                iterations: 7
            })
        );
        assert_eq!(
            parse(
                args("--gpu-digest --seed 5 --gpu-matrix-size 32 --gpu-rounds 2"),
                false
            ),
            Ok(Command::GpuDigest {
                seed: 5,
                n: 32,
                rounds: 2
            })
        );
    }

    #[test]
    fn bad_usage() {
        for bad in [
            "--nope",
            "extra",
            "--checks",
            "--checks cpu_compute,bogus",
            "--time-budget 0",
            "--time-budget 5x",
            "--threads -1",
            "--seed abc",
            "--cpu-iterations 0",
            "--cpu-slow-fraction 1.5",
            "--cpu-slow-fraction 0",
            "--memory-bytes 12Q",
            "--memory-min-gbps -1",
            "--storage-bytes 99999999999T",
            "--pretty=yes",
            "--gpu-memory-fraction 0",
            "--gpu-memory-fraction 1.5",
            "--gpu-matrix-size 0",
            "--gpu-matrix-size 100000",
            "--gpu-rounds 0",
            "--gpu-cycles 0",
            "--gpu-slow-fraction 1",
            "--gpu-soak-time 0",
            "--gpu-soak-matrix-size 0",
            "--gpu-soak-rounds 0",
            "--gpu-max-temp hot",
            "--gpu-nvlink-bytes 4",
            "--dcgm-level 0",
            "--dcgm-level 5",
            "--gpu-digest=1",
        ] {
            assert!(parse(args(bad), true).is_err(), "{bad}");
        }
    }

    #[test]
    fn durations_and_sizes() {
        assert_eq!(parse_duration("250ms"), Ok(Duration::from_millis(250)));
        assert_eq!(parse_duration("30s"), Ok(Duration::from_secs(30)));
        assert_eq!(parse_duration("2m"), Ok(Duration::from_secs(120)));
        assert_eq!(parse_duration("1h"), Ok(Duration::from_secs(3600)));
        assert_eq!(parse_duration("45"), Ok(Duration::from_secs(45)));
        assert!(parse_duration("").is_err());
        assert!(parse_duration("-1s").is_err());

        assert_eq!(parse_size("4096"), Ok(4096));
        assert_eq!(parse_size("4K"), Ok(4096));
        assert_eq!(parse_size("512M"), Ok(512 << 20));
        assert_eq!(parse_size("8GiB"), Ok(8 << 30));
        assert_eq!(parse_size("1Ti"), Ok(1 << 40));
        assert_eq!(parse_size("64MB"), Ok(64 << 20));
        assert!(parse_size("M").is_err());
        assert!(parse_size("").is_err());
    }

    #[test]
    fn a_zero_rate_threshold_means_off() {
        assert_eq!(run("--memory-min-gbps 0").memory_min_gbps, None);
    }

    #[test]
    fn injection_needs_the_flag_and_the_environment() {
        let spec = "--inject-fault cpu_compute:cpu3";
        let err = parse(args(spec), false).unwrap_err();
        assert!(err.contains(ALLOW_ENV), "{err}");

        match parse(args(spec), true) {
            Ok(Command::Run(c)) => {
                assert_eq!(c.faults.len(), 1);
                assert_eq!(c.faults[0].kind, Kind::BitFlip(0));
            }
            other => panic!("{other:?}"),
        }
        // The environment alone injects nothing.
        assert!(run("").faults.is_empty());
        match parse(args(""), true) {
            Ok(Command::Run(c)) => assert!(c.faults.is_empty()),
            other => panic!("{other:?}"),
        }
    }

    #[test]
    fn injection_must_target_a_selected_check() {
        let err = parse(
            args("--checks memory_pattern --inject-fault cpu_compute:cpu0"),
            true,
        )
        .unwrap_err();
        assert!(err.contains("not among the checks"), "{err}");
    }

    #[test]
    fn help_lists_every_flag_but_not_injection() {
        for flag in [
            "--checks",
            "--list-checks",
            "--time-budget",
            "--threads",
            "--seed",
            "--cpu-iterations",
            "--cpu-slow-fraction",
            "--memory-bytes",
            "--memory-min-gbps",
            "--scratch-dir",
            "--storage-bytes",
            "--storage-min-mbps",
            "--gpu-memory-fraction",
            "--gpu-memory-min-gbps",
            "--gpu-matrix-size",
            "--gpu-rounds",
            "--gpu-cycles",
            "--gpu-slow-fraction",
            "--gpu-min-rate",
            "--gpu-soak-time",
            "--gpu-soak-matrix-size",
            "--gpu-soak-rounds",
            "--gpu-max-temp",
            "--gpu-nvlink-bytes",
            "--gpu-nvlink-min-gbps",
            "--dcgm-level",
            "--dcgm-host",
            "--dcgmi",
            "--pretty",
            "--cpu-digest",
            "--gpu-digest",
            "--version",
            "--help",
        ] {
            assert!(HELP.contains(flag), "{flag}");
        }
        assert!(!HELP.contains("inject"));
    }
}
