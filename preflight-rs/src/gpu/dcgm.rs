//! gpu_dcgm_diag: runs NVIDIA's own diagnostic, `dcgmi diag -r <level> -j`,
//! and turns its JSON into one result per GPU and one for the node.
//!
//! dcgmi is part of DCGM and talks to a DCGM host engine; neither is in this
//! crate or its image. When dcgmi is not on PATH, or cannot reach a host
//! engine, the check is unavailable. This one wraps a tool and uses neither
//! CUDA nor NVML itself.
//!
//! The JSON differs between DCGM 3 and 4 (the top-level key, and how a
//! result names its GPU), so the parser looks for what both have: test
//! categories holding tests holding results with a status.

use std::io::Read;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::time::Duration;

use serde_json::{json, Map, Value};

use crate::budget::{Budget, Stop};
use crate::checks::{failure, GPU_DCGM_DIAG};
use crate::schema::{CheckResult, Outcome, Status, NODE_LEVEL};

pub const DEFAULT_PROGRAM: &str = "dcgmi";
pub const DEFAULT_LEVEL: u32 = 2;
pub const MAX_LEVEL: u32 = 4;

#[derive(Clone, Debug)]
pub struct Config {
    /// dcgmi: a path, or a name looked up on PATH.
    pub program: PathBuf,
    /// The -r level, 1 to 4.
    pub level: u32,
    /// The host engine to talk to (dcgmi --host). None is dcgmi's default.
    pub host: Option<String>,
}

/// One result of one DCGM test.
#[derive(Clone, Debug, PartialEq)]
pub struct TestResult {
    pub category: String,
    pub test: String,
    /// None for a result about the node.
    pub gpu: Option<u64>,
    pub status: TestStatus,
    /// DCGM's warnings and info for the result.
    pub messages: Vec<String>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum TestStatus {
    Pass,
    Fail,
    Warn,
    /// Skipped or not run.
    Skip,
}

impl TestStatus {
    fn parse(s: &str) -> TestStatus {
        match s.trim().to_ascii_lowercase().as_str() {
            "pass" | "passed" => TestStatus::Pass,
            "fail" | "failed" => TestStatus::Fail,
            "warn" | "warning" => TestStatus::Warn,
            _ => TestStatus::Skip,
        }
    }

    fn name(self) -> &'static str {
        match self {
            TestStatus::Pass => "pass",
            TestStatus::Fail => "fail",
            TestStatus::Warn => "warn",
            TestStatus::Skip => "skip",
        }
    }
}

fn number(v: &Value) -> Option<u64> {
    v.as_u64().or_else(|| v.as_str()?.trim().parse().ok())
}

fn texts(v: Option<&Value>, out: &mut Vec<String>) {
    match v {
        Some(Value::String(s)) if !s.is_empty() => out.push(s.clone()),
        Some(Value::Array(items)) => {
            for item in items {
                match item {
                    Value::String(s) => out.push(s.clone()),
                    // DCGM 3.3 and later: {"warning": "...", "error_id": ...}
                    Value::Object(o) => texts(o.get("warning").or(o.get("message")), out),
                    _ => {}
                }
            }
        }
        _ => {}
    }
}

/// Reads dcgmi's JSON. The error is why it holds no test results.
pub fn parse(text: &str) -> Result<Vec<TestResult>, String> {
    let doc: Value = serde_json::from_str(text.trim()).map_err(|e| format!("not JSON: {e}"))?;
    let top = doc.as_object().ok_or("not a JSON object")?;
    if let Some(e) = top.get("runtime_error") {
        return Err(format!("dcgmi reported a runtime error: {e}"));
    }
    let diag = top
        .values()
        .find(|v| v.get("test_categories").is_some())
        .ok_or("no test_categories in the output")?;
    if let Some(e) = diag.get("runtime_error") {
        return Err(format!("dcgmi reported a runtime error: {e}"));
    }
    let mut out = Vec::new();
    let empty = Vec::new();
    let list = |v: Option<&Value>| v.and_then(Value::as_array).unwrap_or(&empty).clone();
    for category in list(diag.get("test_categories")) {
        let category_name = category["category"].as_str().unwrap_or("").to_string();
        for test in list(category.get("tests")) {
            let test_name = test["name"].as_str().unwrap_or("").to_string();
            for result in list(test.get("results")) {
                let Some(status) = result["status"].as_str() else {
                    continue;
                };
                // DCGM 3: "gpu_id": "0". DCGM 4: "entity_group": "GPU",
                // "entity_id": 0.
                let gpu = match result.get("gpu_id") {
                    Some(id) => number(id),
                    None => match result["entity_group"].as_str() {
                        Some(g) if g.eq_ignore_ascii_case("gpu") => {
                            result.get("entity_id").and_then(number)
                        }
                        _ => None,
                    },
                };
                let mut messages = Vec::new();
                texts(result.get("warnings"), &mut messages);
                texts(result.get("info"), &mut messages);
                out.push(TestResult {
                    category: category_name.clone(),
                    test: test_name.clone(),
                    gpu,
                    status: TestStatus::parse(status),
                    messages,
                });
            }
        }
    }
    if out.is_empty() {
        return Err("the output holds no test results".into());
    }
    Ok(out)
}

/// One result for the node and one per GPU that DCGM reported on.
pub fn results(tests: &[TestResult], level: u32) -> Vec<CheckResult> {
    let mut gpus: Vec<u64> = tests.iter().filter_map(|t| t.gpu).collect();
    gpus.sort_unstable();
    gpus.dedup();
    let devices = std::iter::once(None).chain(gpus.into_iter().map(Some));
    devices
        .map(|gpu| {
            let device = gpu.map_or(NODE_LEVEL.to_string(), |g| format!("gpu{g}"));
            let mut res = CheckResult::new(GPU_DCGM_DIAG, &device);
            let mine: Vec<&TestResult> = tests.iter().filter(|t| t.gpu == gpu).collect();
            let mut statuses = Map::new();
            let (mut failed, mut warned) = (Vec::new(), Vec::new());
            for t in &mine {
                statuses.insert(t.test.clone(), t.status.name().into());
                let entry = json!({
                    "category": t.category,
                    "test": t.test,
                    "messages": t.messages,
                });
                match t.status {
                    TestStatus::Fail => failed.push(entry),
                    TestStatus::Warn => warned.push(entry),
                    _ => {}
                }
            }
            res.value = Some(failed.len() as f64);
            res.threshold = Some(0.0);
            res.unit = "failed tests".into();
            res.detail("level", level);
            res.detail("tests", statuses);
            res.detail("tests_run", mine.len() as u64);
            if !warned.is_empty() {
                res.detail("warned", warned);
            }
            if !failed.is_empty() {
                res.detail("failed", failed);
                res.fail(failure::GPU_DCGM_DIAG_FAILED);
            }
            res
        })
        .collect()
}

/// The file `program` names, searching PATH for a bare name.
pub fn find(program: &Path) -> Option<PathBuf> {
    if program.components().count() > 1 {
        return program.is_file().then(|| program.to_path_buf());
    }
    let path = std::env::var_os("PATH")?;
    std::env::split_paths(&path)
        .map(|dir| dir.join(program))
        .find(|p| p.is_file())
}

fn excerpt(text: &str) -> String {
    let t = text.trim();
    let cut: String = t.chars().take(300).collect();
    if cut.len() < t.len() {
        format!("{cut}...")
    } else {
        cut
    }
}

fn read_all(mut from: impl Read + Send + 'static) -> std::thread::JoinHandle<String> {
    std::thread::spawn(move || {
        let mut bytes = Vec::new();
        let _ = from.read_to_end(&mut bytes);
        String::from_utf8_lossy(&bytes).into_owned()
    })
}

pub fn run(cfg: &Config, budget: &Budget) -> Outcome {
    let unavailable = |why: &str| super::unavailable(GPU_DCGM_DIAG, why);
    let Some(program) = find(&cfg.program) else {
        return unavailable(&format!(
            "{} was not found; it comes with NVIDIA DCGM and needs a DCGM host engine",
            cfg.program.display()
        ));
    };
    let mut cmd = Command::new(&program);
    cmd.args(["diag", "-r", &cfg.level.to_string(), "-j"]);
    if let Some(host) = &cfg.host {
        cmd.args(["--host", host]);
    }
    cmd.stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    // "Text file busy" means the file was open for writing at that instant
    // (it was being installed, or, in the tests, another thread forked while
    // the script was being written); it passes.
    let mut attempts = 0;
    let mut child = loop {
        match cmd.spawn() {
            Ok(c) => break c,
            Err(e) if e.kind() == std::io::ErrorKind::ExecutableFileBusy && attempts < 50 => {
                attempts += 1;
                std::thread::sleep(Duration::from_millis(10));
            }
            Err(e) => {
                return Outcome::stopped(
                    Status::Error,
                    format!("could not run {}: {e}", program.display()),
                )
            }
        }
    };
    let stdout = read_all(child.stdout.take().expect("stdout is piped"));
    let stderr = read_all(child.stderr.take().expect("stderr is piped"));
    let exit = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) => {}
            Err(e) => {
                let _ = child.kill();
                return Outcome::stopped(Status::Error, format!("waiting for dcgmi: {e}"));
            }
        }
        if let Some(stop) = budget.stop() {
            // The readers are left behind: they end when the pipes close.
            let _ = child.kill();
            let _ = child.wait();
            return match stop {
                Stop::Cancelled => Outcome::stopped(Status::Cancelled, "cancelled while dcgmi ran"),
                Stop::TimedOut => Outcome::stopped(
                    Status::TimedOut,
                    format!(
                        "dcgmi diag -r {} did not finish within the time budget of {:?}; \
                         raise --time-budget or lower --dcgm-level",
                        cfg.level,
                        budget.limit()
                    ),
                ),
            };
        }
        std::thread::sleep(Duration::from_millis(20));
    };
    let stdout = stdout.join().unwrap_or_default();
    let stderr = stderr.join().unwrap_or_default();

    // dcgmi exits non-zero when a test fails and still prints the document,
    // so the document is read first and the exit status only explains its
    // absence.
    match parse(&stdout) {
        Ok(tests) => Outcome::completed(results(&tests, cfg.level)),
        Err(why) => {
            let said = format!("{} {}", excerpt(&stdout), excerpt(&stderr));
            let lower = said.to_ascii_lowercase();
            if lower.contains("unable to establish a connection")
                || lower.contains("unable to connect")
                || lower.contains("connection refused")
            {
                return unavailable(&format!(
                    "dcgmi could not reach a DCGM host engine: {}",
                    said.trim()
                ));
            }
            Outcome::stopped(
                Status::Error,
                format!(
                    "dcgmi diag ({exit}) gave no usable result: {why}: {}",
                    said.trim()
                ),
            )
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::PermissionsExt;

    const DCGM3_PASS: &str = include_str!("../../testdata/dcgm/dcgm3-diag-r2-pass.json");
    const DCGM3_FAIL: &str = include_str!("../../testdata/dcgm/dcgm3-diag-r3-fail.json");
    const DCGM4_PASS: &str = include_str!("../../testdata/dcgm/dcgm4-diag-r2-pass.json");

    fn long() -> Budget {
        Budget::of(Duration::from_secs(600))
    }

    fn by_device<'a>(results: &'a [CheckResult], device: &str) -> &'a CheckResult {
        results
            .iter()
            .find(|r| r.device == device)
            .unwrap_or_else(|| panic!("no result for {device}"))
    }

    /// A stand-in for dcgmi: a shell script in its own directory.
    struct Script {
        dir: PathBuf,
        path: PathBuf,
    }

    impl Script {
        fn new(name: &str, body: &str) -> Script {
            let dir = std::env::temp_dir().join(format!("ncp-dcgm-{}-{name}", std::process::id()));
            std::fs::create_dir_all(&dir).unwrap();
            let path = dir.join("dcgmi");
            std::fs::write(&path, format!("#!/bin/sh\n{body}\n")).unwrap();
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755)).unwrap();
            Script { dir, path }
        }

        fn config(&self) -> Config {
            Config {
                program: self.path.clone(),
                level: 2,
                host: None,
            }
        }
    }

    impl Drop for Script {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.dir);
        }
    }

    #[test]
    fn dcgm3_pass_gives_one_passing_result_per_gpu_and_for_the_node() {
        let tests = parse(DCGM3_PASS).unwrap();
        let r = results(&tests, 2);
        let devices: Vec<&str> = r.iter().map(|x| x.device.as_str()).collect();
        assert_eq!(devices, ["*", "gpu0"]);
        assert!(r.iter().all(|x| x.passed), "{r:?}");
        let node = by_device(&r, "*");
        assert_eq!(node.details["tests"]["Denylist"], "pass");
        assert_eq!(node.details["level"], 2);
        let gpu = by_device(&r, "gpu0");
        assert_eq!((gpu.value, gpu.threshold), (Some(0.0), Some(0.0)));
        assert_eq!(gpu.details["tests"]["GPU Memory"], "pass");
        assert_eq!(gpu.details["tests"]["PCIe"], "pass");
    }

    #[test]
    fn dcgm3_failure_fails_only_the_gpu_it_names() {
        let tests = parse(DCGM3_FAIL).unwrap();
        let r = results(&tests, 3);
        let devices: Vec<&str> = r.iter().map(|x| x.device.as_str()).collect();
        assert_eq!(devices, ["*", "gpu0", "gpu1"]);
        assert!(by_device(&r, "*").passed && by_device(&r, "gpu0").passed);
        let bad = by_device(&r, "gpu1");
        assert_eq!(bad.failure.as_deref(), Some(failure::GPU_DCGM_DIAG_FAILED));
        assert_eq!(bad.value, Some(1.0));
        assert_eq!(bad.details["tests"]["Diagnostic"], "fail");
        assert_eq!(bad.details["failed"][0]["test"], "Diagnostic");
        assert_eq!(bad.details["failed"][0]["category"], "Stress");
        assert!(bad.details["failed"][0]["messages"][0]
            .as_str()
            .unwrap()
            .contains("double bit ECC"));
        // A warning is recorded and does not fail.
        let warned = by_device(&r, "gpu0");
        assert_eq!(warned.details["warned"][0]["test"], "Targeted Power");
        // Skipped tests are listed as such.
        assert_eq!(bad.details["tests"]["Targeted Stress"], "skip");
    }

    #[test]
    fn dcgm4_names_gpus_by_entity() {
        let tests = parse(DCGM4_PASS).unwrap();
        let r = results(&tests, 2);
        let devices: Vec<&str> = r.iter().map(|x| x.device.as_str()).collect();
        assert_eq!(devices, ["*", "gpu0"]);
        assert!(r.iter().all(|x| x.passed), "{r:?}");
        assert!(by_device(&r, "gpu0").details["tests_run"].as_u64().unwrap() >= 3);
    }

    #[test]
    fn output_with_no_results_is_refused() {
        assert!(parse("").is_err());
        assert!(parse("Error: unable to establish a connection").is_err());
        assert!(parse("{}").unwrap_err().contains("test_categories"));
        assert!(parse(r#"{"DCGM GPU Diagnostic": {"test_categories": []}}"#).is_err());
        let e =
            parse(r#"{"DCGM GPU Diagnostic": {"runtime_error": "boom", "test_categories": []}}"#);
        assert!(e.unwrap_err().contains("boom"));
    }

    #[test]
    fn without_dcgmi_the_check_is_unavailable() {
        let cfg = Config {
            program: PathBuf::from("dcgmi-that-is-not-installed"),
            level: 2,
            host: None,
        };
        let o = run(&cfg, &long());
        assert_eq!(o.status, Status::Unavailable);
        assert!(o.message.contains("was not found"), "{}", o.message);
        assert!(find(Path::new("/no/such/dir/dcgmi")).is_none());
        assert!(find(Path::new("sh")).is_some());
    }

    #[test]
    fn runs_dcgmi_and_maps_its_document_even_when_it_exits_non_zero() {
        let s = Script::new(
            "fail",
            &format!(
                "[ \"$*\" = \"diag -r 2 -j\" ] || {{ echo \"bad args: $*\" >&2; exit 9; }}\n\
                 cat <<'EOF'\n{DCGM3_FAIL}\nEOF\nexit 226"
            ),
        );
        let o = run(&s.config(), &long());
        assert_eq!(o.status, Status::Completed, "{}", o.message);
        assert_eq!(
            by_device(&o.results, "gpu1").failure.as_deref(),
            Some(failure::GPU_DCGM_DIAG_FAILED)
        );
    }

    #[test]
    fn the_host_is_passed_on() {
        let s = Script::new(
            "host",
            &format!(
                "[ \"$*\" = \"diag -r 3 -j --host engine:5555\" ] || {{ echo \"bad args: $*\" >&2; exit 9; }}\n\
                 cat <<'EOF'\n{DCGM3_PASS}\nEOF"
            ),
        );
        let mut cfg = s.config();
        cfg.level = 3;
        cfg.host = Some("engine:5555".into());
        let o = run(&cfg, &long());
        assert_eq!(o.status, Status::Completed, "{}", o.message);
    }

    #[test]
    fn no_host_engine_is_unavailable_and_garbage_is_an_error() {
        let s = Script::new(
            "noengine",
            "echo 'Error: unable to establish a connection to the specified host: localhost' >&2; exit 255",
        );
        let o = run(&s.config(), &long());
        assert_eq!(o.status, Status::Unavailable);
        assert!(o.message.contains("host engine"), "{}", o.message);

        let s = Script::new("garbage", "echo 'Segmentation fault'; exit 139");
        let o = run(&s.config(), &long());
        assert_eq!(o.status, Status::Error);
        assert!(o.message.contains("Segmentation fault"), "{}", o.message);
    }

    #[test]
    fn the_time_budget_stops_dcgmi() {
        let s = Script::new("slow", "exec sleep 30");
        let start = std::time::Instant::now();
        let o = run(&s.config(), &Budget::of(Duration::from_millis(100)));
        assert_eq!(o.status, Status::TimedOut);
        assert!(o.message.contains("--dcgm-level"), "{}", o.message);
        assert!(start.elapsed() < Duration::from_secs(10));

        let cancel = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(true));
        let o = run(&s.config(), &Budget::new(Duration::from_secs(60), cancel));
        assert_eq!(o.status, Status::Cancelled);
    }
}
