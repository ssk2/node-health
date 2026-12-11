//! The JSON document printed on stdout. README.md documents it; the Go
//! adapter in pkg/preflight/component parses it strictly, so any change to a
//! field here needs a new SCHEMA_VERSION.

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

pub const SCHEMA_VERSION: u32 = 1;
pub const TOOL: &str = "node-component-preflight";

/// The device ID of a result about the whole node.
pub const NODE_LEVEL: &str = "*";

/// A failure name becomes the event signature `preflight:<failure>`, which
/// holds 64 bytes in all.
pub const MAX_FAILURE_LEN: usize = 54;

#[derive(Serialize, Deserialize, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct Report {
    pub schema_version: u32,
    pub tool: String,
    pub tool_version: String,
    pub seed: u64,
    /// True when any fault was injected. Such a run says nothing about the
    /// hardware.
    pub injected: bool,
    /// The --inject-fault specs in force, empty in a real run.
    pub injections: Vec<String>,
    /// One entry per requested check, in the order run.
    pub checks: Vec<CheckSummary>,
    /// One entry per device checked, for every check that produced results.
    pub results: Vec<CheckResult>,
}

#[derive(Serialize, Deserialize, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct CheckSummary {
    pub name: String,
    pub status: Status,
    /// Why the status is not `completed`; empty otherwise.
    pub message: String,
    pub duration_ms: u64,
}

#[derive(Serialize, Deserialize, Debug, Clone, Copy, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Status {
    /// The check ran to the end. Its results say pass or fail.
    Completed,
    /// A recognised check this build cannot run (the GPU stressors).
    Unavailable,
    /// The time budget ran out. Results are present only for faults found
    /// before that.
    TimedOut,
    /// SIGTERM or SIGINT arrived.
    Cancelled,
    /// The check could not run (allocation failed, no scratch directory...).
    Error,
}

#[derive(Serialize, Deserialize, Debug, Clone, PartialEq)]
#[serde(deny_unknown_fields)]
pub struct CheckResult {
    pub check: String,
    /// `*` for the node, `cpu<N>`, `gpu<N>`.
    pub device: String,
    pub passed: bool,
    /// Present exactly when `passed` is false.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub failure: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub value: Option<f64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub threshold: Option<f64>,
    /// Unit of value and threshold; empty when there is neither.
    pub unit: String,
    pub details: Map<String, Value>,
    /// True when a fault was injected into this device's result.
    pub injected: bool,
}

impl CheckResult {
    pub fn new(check: &str, device: &str) -> Self {
        CheckResult {
            check: check.to_string(),
            device: device.to_string(),
            passed: true,
            failure: None,
            value: None,
            threshold: None,
            unit: String::new(),
            details: Map::new(),
            injected: false,
        }
    }

    /// Marks the result failed. The first failure sticks: a result has one
    /// name, and callers apply the more serious fault first.
    pub fn fail(&mut self, failure: &str) {
        if self.passed {
            self.passed = false;
            self.failure = Some(failure.to_string());
        }
    }

    pub fn detail(&mut self, key: &str, value: impl Into<Value>) {
        self.details.insert(key.to_string(), value.into());
    }
}

/// What one stressor hands back to the runner.
#[derive(Debug, Clone, PartialEq)]
pub struct Outcome {
    pub status: Status,
    pub message: String,
    pub results: Vec<CheckResult>,
}

impl Outcome {
    pub fn completed(results: Vec<CheckResult>) -> Self {
        Outcome {
            status: Status::Completed,
            message: String::new(),
            results,
        }
    }

    pub fn stopped(status: Status, message: impl Into<String>) -> Self {
        Outcome {
            status,
            message: message.into(),
            results: Vec::new(),
        }
    }
}

/// Lower-case letters, digits and underscores, 1 to MAX_FAILURE_LEN bytes.
pub fn valid_failure_name(name: &str) -> bool {
    !name.is_empty()
        && name.len() <= MAX_FAILURE_LEN
        && name
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_')
}

/// A finite number, or nothing: JSON has no NaN or infinity.
pub fn finite(v: f64) -> Option<f64> {
    v.is_finite().then_some(v)
}

impl Report {
    /// Checks the rules the schema states beyond field types. The binary
    /// refuses to print a document that breaks them.
    pub fn validate(&self) -> Result<(), String> {
        if self.schema_version != SCHEMA_VERSION {
            return Err(format!("schema_version is {}", self.schema_version));
        }
        if self.injected == self.injections.is_empty() {
            return Err("injected must be true exactly when injections is not empty".into());
        }
        let mut seen = std::collections::BTreeSet::new();
        for c in &self.checks {
            if !seen.insert(c.name.as_str()) {
                return Err(format!("check {} is listed twice", c.name));
            }
            if (c.status == Status::Completed) != c.message.is_empty() {
                return Err(format!(
                    "check {}: message must be set exactly when status is not completed",
                    c.name
                ));
            }
        }
        let mut devices = std::collections::BTreeSet::new();
        for r in &self.results {
            let at = format!("result {}/{}", r.check, r.device);
            let Some(c) = self.checks.iter().find(|c| c.name == r.check) else {
                return Err(format!("{at}: check is not in checks"));
            };
            match c.status {
                Status::Completed => {}
                Status::TimedOut if !r.passed => {}
                _ => return Err(format!("{at}: not allowed with status {:?}", c.status)),
            }
            if r.device.is_empty() {
                return Err(format!("{at}: empty device"));
            }
            if !devices.insert((r.check.as_str(), r.device.as_str())) {
                return Err(format!("{at}: listed twice"));
            }
            match (&r.failure, r.passed) {
                (None, true) => {}
                (Some(f), false) if valid_failure_name(f) => {}
                (Some(f), false) => return Err(format!("{at}: bad failure name {f:?}")),
                _ => return Err(format!("{at}: failure must be set exactly when not passed")),
            }
            if r.injected && !self.injected {
                return Err(format!("{at}: injected result in a run with no injection"));
            }
            for v in [r.value, r.threshold].into_iter().flatten() {
                if !v.is_finite() {
                    return Err(format!("{at}: value or threshold is not finite"));
                }
            }
        }
        for c in &self.checks {
            if c.status == Status::Completed && !self.results.iter().any(|r| r.check == c.name) {
                return Err(format!("check {} completed with no results", c.name));
            }
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample() -> Report {
        let mut failed = CheckResult::new("cpu_compute", "cpu3");
        failed.fail("cpu_digest_mismatch");
        failed.value = Some(1234.5);
        failed.threshold = Some(600.0);
        failed.unit = "iterations/s".into();
        failed.detail("digest", "00000000deadbeef");
        failed.injected = true;
        Report {
            schema_version: SCHEMA_VERSION,
            tool: TOOL.into(),
            tool_version: "0.1.0".into(),
            seed: 1,
            injected: true,
            injections: vec!["cpu_compute:cpu3".into()],
            checks: vec![
                CheckSummary {
                    name: "cpu_compute".into(),
                    status: Status::Completed,
                    message: String::new(),
                    duration_ms: 12,
                },
                CheckSummary {
                    name: "gpu_hbm_bandwidth".into(),
                    status: Status::Unavailable,
                    message: "not available in this build".into(),
                    duration_ms: 0,
                },
            ],
            results: vec![CheckResult::new("cpu_compute", NODE_LEVEL), failed],
        }
    }

    #[test]
    fn report_round_trips_through_json() {
        let r = sample();
        r.validate().unwrap();
        let text = serde_json::to_string(&r).unwrap();
        let back: Report = serde_json::from_str(&text).unwrap();
        assert_eq!(back, r);
    }

    #[test]
    fn json_has_the_documented_field_names() {
        let v: Value = serde_json::to_value(sample()).unwrap();
        let top: Vec<&str> = v.as_object().unwrap().keys().map(String::as_str).collect();
        assert_eq!(
            top,
            [
                "checks",
                "injected",
                "injections",
                "results",
                "schema_version",
                "seed",
                "tool",
                "tool_version"
            ]
        );
        assert_eq!(v["schema_version"], 1);
        assert_eq!(v["checks"][1]["status"], "unavailable");
        let passed = v["results"][0].as_object().unwrap();
        let keys: Vec<&str> = passed.keys().map(String::as_str).collect();
        assert_eq!(
            keys,
            ["check", "details", "device", "injected", "passed", "unit"]
        );
        let failed = &v["results"][1];
        assert_eq!(failed["failure"], "cpu_digest_mismatch");
        assert_eq!(failed["device"], "cpu3");
        assert_eq!(failed["value"], 1234.5);
        assert_eq!(failed["threshold"], 600.0);
    }

    #[test]
    fn unknown_fields_are_rejected() {
        let mut v = serde_json::to_value(sample()).unwrap();
        v["surprise"] = Value::Bool(true);
        assert!(serde_json::from_value::<Report>(v).is_err());
    }

    #[test]
    fn failure_names_are_checked() {
        for good in ["a", "cpu_digest_mismatch", "x9", &"a".repeat(54)] {
            assert!(valid_failure_name(good), "{good}");
        }
        for bad in ["", "Upper", "dash-ed", "sp ace", "colon:", &"a".repeat(55)] {
            assert!(!valid_failure_name(bad), "{bad}");
        }
    }

    #[test]
    fn validate_rejects_broken_documents() {
        let mut r = sample();
        r.results[1].failure = None;
        assert!(r.validate().is_err());

        let mut r = sample();
        r.results[0].failure = Some("oops".into());
        assert!(r.validate().is_err());

        let mut r = sample();
        r.results[1].failure = Some("Not-Valid".into());
        assert!(r.validate().is_err());

        let mut r = sample();
        r.injections.clear();
        assert!(r.validate().is_err());

        let mut r = sample();
        r.results[1].device = NODE_LEVEL.into();
        assert!(r.validate().is_err(), "two results for one device");

        let mut r = sample();
        r.results.clear();
        assert!(r.validate().is_err(), "completed with no results");

        let mut r = sample();
        r.results[0].check = "gpu_hbm_bandwidth".into();
        assert!(r.validate().is_err(), "results for an unavailable check");
    }
}
