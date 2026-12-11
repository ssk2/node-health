//! Runs the built binary the way the Go adapter does.

use std::process::{Command, Output, Stdio};
use std::time::{Duration, Instant};

use node_component_preflight::fault::ALLOW_ENV;
use node_component_preflight::schema::{Report, Status};

const BIN: &str = env!("CARGO_BIN_EXE_node-component-preflight");

/// Small sizes, and a slow threshold that the other tests running on the
/// same cores cannot trip.
const SMALL: [&str; 8] = [
    "--cpu-iterations",
    "64",
    "--memory-bytes",
    "1M",
    "--storage-bytes",
    "1M",
    "--cpu-slow-fraction",
    "0.001",
];

fn run(args: &[&str], allow_injection: bool) -> Output {
    let mut cmd = Command::new(BIN);
    cmd.args(args).env_remove(ALLOW_ENV);
    if allow_injection {
        cmd.env(ALLOW_ENV, "1");
    }
    cmd.output().expect("run the binary")
}

fn report(out: &Output) -> Report {
    let text = String::from_utf8(out.stdout.clone()).unwrap();
    assert_eq!(
        text.lines().count(),
        1,
        "stdout is one line of JSON: {text}"
    );
    let r: Report = serde_json::from_str(&text).unwrap_or_else(|e| panic!("{e}: {text}"));
    r.validate().unwrap();
    r
}

fn stderr(out: &Output) -> String {
    String::from_utf8_lossy(&out.stderr).into_owned()
}

#[test]
fn a_run_prints_one_valid_document_and_exits_zero() {
    let out = run(&SMALL, false);
    assert_eq!(out.status.code(), Some(0), "{}", stderr(&out));
    let r = report(&out);
    assert_eq!(r.schema_version, 1);
    assert!(!r.injected);
    assert_eq!(r.checks.len(), 3);
    assert!(r.checks.iter().all(|c| c.status == Status::Completed));
    assert!(r.results.iter().all(|x| x.passed), "{:?}", r.results);
    assert!(r.results.iter().any(|x| x.device.starts_with("cpu")));
    assert!(stderr(&out).contains("cpu_compute"));
}

#[test]
fn help_version_and_list_exit_zero() {
    let out = run(&["--help"], false);
    assert_eq!(out.status.code(), Some(0));
    assert!(String::from_utf8_lossy(&out.stdout).contains("--time-budget"));

    let out = run(&["--version"], false);
    assert_eq!(out.status.code(), Some(0));
    assert!(String::from_utf8_lossy(&out.stdout).starts_with("node-component-preflight "));

    let out = run(&["--list-checks"], false);
    let text = String::from_utf8_lossy(&out.stdout).into_owned();
    assert_eq!(text.lines().count(), 8);
    assert!(text.contains("gpu_tensor_core\tunavailable"));
    assert!(text.contains("gpu_dcgm_diag\tunavailable"));
}

#[test]
fn bad_usage_exits_two_with_nothing_on_stdout() {
    let out = run(&["--bogus"], false);
    assert_eq!(out.status.code(), Some(2));
    assert!(out.stdout.is_empty());
    assert!(stderr(&out).contains("--bogus"));
}

#[test]
fn a_gpu_check_is_unavailable_but_the_run_exits_zero() {
    let mut args = SMALL.to_vec();
    args.extend(["--checks", "gpu,memory_pattern"]);
    let out = run(&args, false);
    assert_eq!(out.status.code(), Some(0), "{}", stderr(&out));
    let r = report(&out);
    assert_eq!(r.checks.len(), 6);
    // The tests run where there is no NVIDIA driver and no dcgmi.
    for c in &r.checks[..5] {
        assert_eq!(c.status, Status::Unavailable, "{}", c.name);
        assert!(
            c.message
                .starts_with(&format!("{} is not available: ", c.name)),
            "{}",
            c.message
        );
    }
    if cfg!(target_env = "musl") {
        assert!(r.checks[0].message.contains("static build"));
    }
    assert!(r.checks[4].message.contains("dcgmi"));
    assert_eq!(r.checks[5].status, Status::Completed);
    assert!(r.results.iter().all(|x| x.check == "memory_pattern"));
}

#[test]
fn a_gpu_injection_is_accepted_and_recorded_even_with_no_gpu() {
    let args = [
        "--checks",
        "gpu_tensor_core",
        "--inject-fault",
        "gpu_tensor_core:gpu0:slow",
    ];
    let out = run(&args, true);
    assert_eq!(out.status.code(), Some(0), "{}", stderr(&out));
    let r = report(&out);
    assert!(r.injected);
    assert_eq!(r.injections, ["gpu_tensor_core:gpu0:slow"]);
    assert_eq!(r.checks[0].status, Status::Unavailable);

    let out = run(
        &["--checks", "gpu", "--inject-fault", "gpu_dcgm_diag:gpu0"],
        true,
    );
    assert_eq!(out.status.code(), Some(2));
    assert!(out.stdout.is_empty());
}

#[test]
fn the_gpu_digest_command_prints_the_known_answer() {
    let out = run(
        &[
            "--gpu-digest",
            "--gpu-matrix-size",
            "64",
            "--gpu-rounds",
            "4",
        ],
        false,
    );
    assert_eq!(out.status.code(), Some(0));
    assert_eq!(
        String::from_utf8_lossy(&out.stdout).trim(),
        "e33a46bc3b40ff6b"
    );
}

#[test]
fn injection_is_refused_without_the_environment_variable() {
    let mut args = SMALL.to_vec();
    args.extend(["--inject-fault", "memory_pattern:*"]);
    let out = run(&args, false);
    assert_eq!(out.status.code(), Some(2));
    assert!(out.stdout.is_empty());
    assert!(stderr(&out).contains(ALLOW_ENV));
}

#[test]
fn the_environment_variable_alone_injects_nothing() {
    let out = run(&SMALL, true);
    assert_eq!(out.status.code(), Some(0));
    let r = report(&out);
    assert!(!r.injected && r.results.iter().all(|x| x.passed && !x.injected));
}

#[test]
fn an_injected_fault_fails_loudly_and_is_marked() {
    let mut args = SMALL.to_vec();
    args.extend([
        "--inject-fault",
        "cpu_compute:cpu0:bitflip:5",
        "--inject-fault=storage_scratch:*",
        "--threads",
        "3",
    ]);
    let out = run(&args, true);
    assert_eq!(out.status.code(), Some(0), "{}", stderr(&out));
    assert!(stderr(&out).contains("FAULT INJECTION ACTIVE"));
    let r = report(&out);
    assert!(r.injected);
    assert_eq!(
        r.injections,
        ["cpu_compute:cpu0:bitflip:5", "storage_scratch:*:bitflip:0"]
    );
    let failed: Vec<&str> = r
        .results
        .iter()
        .filter(|x| !x.passed)
        .map(|x| {
            assert!(x.injected);
            x.failure.as_deref().unwrap()
        })
        .collect();
    // With one CPU the lone core cannot be told from the node.
    assert!(
        failed == ["cpu_digest_mismatch", "storage_miscompare"]
            || failed == ["cpu_known_answer_mismatch", "storage_miscompare"],
        "{failed:?}"
    );
    assert!(r
        .results
        .iter()
        .filter(|x| x.check == "memory_pattern")
        .all(|x| x.passed && !x.injected));
}

#[test]
fn the_time_budget_ends_a_check_that_would_run_for_ever() {
    let start = Instant::now();
    let out = run(
        &[
            "--checks",
            "cpu_compute",
            "--cpu-iterations",
            "1000000000000",
            "--time-budget",
            "200ms",
        ],
        false,
    );
    assert!(start.elapsed() < Duration::from_secs(20));
    assert_eq!(out.status.code(), Some(0));
    let r = report(&out);
    assert_eq!(r.checks[0].status, Status::TimedOut);
    assert!(r.results.is_empty());
}

#[test]
fn sigterm_stops_the_run_and_still_prints_the_document() {
    let child = Command::new(BIN)
        .args(["--cpu-iterations", "1000000000000", "--time-budget", "5m"])
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .unwrap();
    std::thread::sleep(Duration::from_millis(300));
    let killed = Command::new("kill")
        .args(["-TERM", &child.id().to_string()])
        .status()
        .unwrap();
    assert!(killed.success());
    let start = Instant::now();
    let out = child.wait_with_output().unwrap();
    assert!(start.elapsed() < Duration::from_secs(20));
    assert_eq!(out.status.code(), Some(3), "{}", stderr(&out));
    let r = report(&out);
    assert_eq!(r.checks.len(), 3);
    assert!(r.checks.iter().all(|c| c.status == Status::Cancelled));
}
