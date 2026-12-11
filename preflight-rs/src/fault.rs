//! Fault injection, for tests and the k3d demo only.
//!
//! A fault corrupts what a real stressor sees (a bit of one core's working
//! state, one memory word, one byte of the scratch file, one word of GPU
//! memory, one element of a GPU's matmul), so the detection
//! and reporting path runs end to end without broken hardware. It takes two
//! deliberate steps to turn on: the --inject-fault flag, which --help does
//! not list, and ALLOW_ENV set to "1" in the environment. Either alone is a
//! usage error. Each fault is logged on stderr and recorded in the report.

use crate::checks;
use crate::schema::NODE_LEVEL;

/// The flag is refused unless this variable is "1".
pub const ALLOW_ENV: &str = "NODE_COMPONENT_PREFLIGHT_ALLOW_FAULT_INJECTION";

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    /// Flip this bit (0..=63) of the data under test.
    BitFlip(u32),
    /// Make the core or GPU run several times slower. cpu_compute,
    /// gpu_tensor_core and gpu_power_thermal_soak only.
    Slow,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Fault {
    pub check: String,
    pub device: String,
    pub kind: Kind,
}

impl Fault {
    /// Parses `<check>:<device>[:bitflip[:<bit>]]` or `<check>:<device>:slow`.
    pub fn parse(spec: &str) -> Result<Fault, String> {
        let parts: Vec<&str> = spec.split(':').collect();
        let bad = |why: &str| format!("--inject-fault {spec:?}: {why}");
        if parts.len() < 2 || parts.len() > 4 {
            return Err(bad("want <check>:<device>[:bitflip[:<bit>]|:slow]"));
        }
        let (check, device) = (parts[0], parts[1]);
        let kind = match (parts.get(2).copied(), parts.get(3).copied()) {
            (None, _) | (Some("bitflip"), None) => Kind::BitFlip(0),
            (Some("bitflip"), Some(bit)) => match bit.parse::<u32>() {
                Ok(b) if b < 64 => Kind::BitFlip(b),
                _ => return Err(bad("the bit must be 0 to 63")),
            },
            (Some("slow"), None) => Kind::Slow,
            _ => return Err(bad("the kind must be bitflip[:<bit>] or slow")),
        };
        match check {
            checks::CPU_COMPUTE => {
                if cpu_index(device).is_none() {
                    return Err(bad("the device must be cpu<N>"));
                }
            }
            checks::MEMORY_PATTERN | checks::STORAGE_SCRATCH => {
                if device != NODE_LEVEL {
                    return Err(bad("the device must be *"));
                }
                if kind == Kind::Slow {
                    return Err(bad("slow does not apply to this check"));
                }
            }
            checks::GPU_DCGM_DIAG => {
                return Err(bad(
                    "gpu_dcgm_diag runs dcgmi, into which nothing can be injected",
                ))
            }
            c if checks::is_gpu(c) => {
                if gpu_index(device).is_none() {
                    return Err(bad("the device must be gpu<N>"));
                }
                let compute = c == checks::GPU_TENSOR_CORE || c == checks::GPU_POWER_THERMAL_SOAK;
                if kind == Kind::Slow && !compute {
                    return Err(bad(
                        "slow applies to cpu_compute, gpu_tensor_core and gpu_power_thermal_soak only",
                    ));
                }
            }
            _ => return Err(bad("unknown check")),
        }
        Ok(Fault {
            check: check.to_string(),
            device: device.to_string(),
            kind,
        })
    }

    /// The canonical spec, as recorded in the report.
    pub fn spec(&self) -> String {
        match self.kind {
            Kind::BitFlip(bit) => format!("{}:{}:bitflip:{}", self.check, self.device, bit),
            Kind::Slow => format!("{}:{}:slow", self.check, self.device),
        }
    }
}

/// The N of `cpu<N>`.
pub fn cpu_index(device: &str) -> Option<usize> {
    index_after(device, "cpu")
}

/// The N of `gpu<N>`.
pub fn gpu_index(device: &str) -> Option<usize> {
    index_after(device, "gpu")
}

fn index_after(device: &str, prefix: &str) -> Option<usize> {
    let n = device.strip_prefix(prefix)?;
    if n.is_empty() || !n.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    n.parse().ok()
}

/// The bit to flip for `check`, when a bit flip was asked for.
pub fn bit_flip(faults: &[Fault], check: &str) -> Option<u32> {
    faults.iter().find_map(|f| match f.kind {
        Kind::BitFlip(bit) if f.check == check => Some(bit),
        _ => None,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_specs() {
        let f = Fault::parse("cpu_compute:cpu3").unwrap();
        assert_eq!((f.device.as_str(), f.kind), ("cpu3", Kind::BitFlip(0)));
        assert_eq!(f.spec(), "cpu_compute:cpu3:bitflip:0");
        assert_eq!(
            Fault::parse("cpu_compute:cpu0:slow").unwrap().kind,
            Kind::Slow
        );
        assert_eq!(
            Fault::parse("memory_pattern:*:bitflip:63").unwrap().kind,
            Kind::BitFlip(63)
        );
        let f = Fault::parse("gpu_hbm_bandwidth:gpu1:bitflip:9").unwrap();
        assert_eq!((f.device.as_str(), f.kind), ("gpu1", Kind::BitFlip(9)));
        for spec in [
            "gpu_tensor_core:gpu0",
            "gpu_tensor_core:gpu0:slow",
            "gpu_power_thermal_soak:gpu7:slow",
            "gpu_power_thermal_soak:gpu7:bitflip:63",
            "gpu_nvlink_bandwidth:gpu1",
        ] {
            let f = Fault::parse(spec).unwrap();
            assert_eq!(Fault::parse(&f.spec()).unwrap(), f, "{spec}");
        }
        let f = Fault::parse("storage_scratch:*:bitflip").unwrap();
        assert_eq!(Fault::parse(&f.spec()).unwrap(), f);
    }

    #[test]
    fn rejects_bad_specs() {
        for bad in [
            "",
            "cpu_compute",
            "cpu_compute:*",
            "cpu_compute:cpu",
            "cpu_compute:cpux",
            "cpu_compute:cpu1:bitflip:64",
            "cpu_compute:cpu1:melt",
            "memory_pattern:cpu1",
            "memory_pattern:*:slow",
            "storage_scratch:*:bitflip:1:2",
            "gpu_hbm_bandwidth:*",
            "gpu_hbm_bandwidth:cpu0",
            "gpu_hbm_bandwidth:gpu0:slow",
            "gpu_nvlink_bandwidth:gpu0-gpu1",
            "gpu_nvlink_bandwidth:gpu0:slow",
            "gpu_dcgm_diag:gpu0",
            "nonsense:*",
        ] {
            assert!(Fault::parse(bad).is_err(), "{bad}");
        }
    }
}
