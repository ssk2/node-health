//! A backend that runs the kernels on the CPU, for the unit tests: the
//! stressors' judging is tested against it, with faults a real GPU cannot
//! be asked to have.

use std::collections::{BTreeSet, HashMap};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use super::{
    workload, Backend, Buf, Device, DeviceInfo, Fill, Flip, Limits, Mismatches, Span, Telemetry,
};

/// One fake GPU and what is wrong with it. The default is healthy.
#[derive(Clone, Debug)]
pub struct FakeGpu {
    pub total_bytes: u64,
    /// Free memory the driver reports but will not hand out.
    pub unallocatable_bytes: u64,
    /// (word, bits): those bits of that word of every buffer always read 1.
    pub stuck_bits: Vec<(u64, u64)>,
    /// XORed into the first word of every copy within the device.
    pub copy_xor: u64,
    /// XORed into the first word of every peer copy that arrives here.
    pub peer_xor: u64,
    pub fail_open: Option<String>,
    /// The number of fills that work before one returns an error.
    pub fail_fill_after: Option<u32>,
    /// Time every fill, verify and copy takes.
    pub op_delay: Duration,
    /// Time every matmul round and every peer copy to this GPU takes.
    pub slow_delay: Duration,
    /// Matmul calls (counted from 0) that compute a wrong result.
    pub wrong_matmuls: std::ops::Range<u64>,
    /// Successive NVML samples; the last repeats. Empty means cool and busy.
    pub telemetry: Vec<Telemetry>,
    pub limits: Limits,
}

impl Default for FakeGpu {
    fn default() -> Self {
        FakeGpu {
            total_bytes: 256 << 10,
            unallocatable_bytes: 0,
            stuck_bits: Vec::new(),
            copy_xor: 0,
            peer_xor: 0,
            fail_open: None,
            fail_fill_after: None,
            op_delay: Duration::ZERO,
            slow_delay: Duration::ZERO,
            wrong_matmuls: 0..0,
            telemetry: Vec::new(),
            limits: Limits {
                slowdown_temp_c: Some(87.0),
                power_limit_w: Some(700.0),
            },
        }
    }
}

/// A healthy sample: busy, cool, drawing `power_w`.
pub fn sample(temperature_c: f64, power_w: f64, throttle_reasons: u64) -> Telemetry {
    Telemetry {
        temperature_c: Some(temperature_c),
        power_w: Some(power_w),
        throttle_reasons: Some(throttle_reasons),
        utilization_pct: Some(100.0),
    }
}

type Live = Arc<Mutex<BTreeSet<(usize, u64)>>>;

pub struct Fake {
    gpus: Vec<FakeGpu>,
    infos: Vec<DeviceInfo>,
    samples: Vec<AtomicUsize>,
    live: Live,
    /// False makes `telemetry` return None, as with no NVML.
    pub nvml: bool,
    pub peer_access: Option<bool>,
}

impl Fake {
    pub fn new(gpus: Vec<FakeGpu>) -> Fake {
        let infos = gpus
            .iter()
            .enumerate()
            .map(|(i, g)| DeviceInfo {
                index: i,
                name: "Fake GPU".into(),
                uuid: format!("GPU-00000000-0000-0000-0000-{i:012x}"),
                total_bytes: g.total_bytes,
            })
            .collect();
        Fake {
            samples: gpus.iter().map(|_| AtomicUsize::new(0)).collect(),
            gpus,
            infos,
            live: Live::default(),
            nvml: true,
            peer_access: Some(true),
        }
    }

    /// (device, handle) of every buffer allocated and not released.
    pub fn leaked_buffers(&self) -> Vec<(usize, u64)> {
        self.live.lock().unwrap().iter().copied().collect()
    }
}

impl Backend for Fake {
    type Device = FakeDevice;

    fn description(&self) -> String {
        "fake".into()
    }

    fn devices(&self) -> &[DeviceInfo] {
        &self.infos
    }

    fn open(&self, at: usize) -> Result<FakeDevice, String> {
        let gpu = self.gpus[at].clone();
        if let Some(e) = &gpu.fail_open {
            return Err(e.clone());
        }
        Ok(FakeDevice {
            at,
            gpu,
            bufs: HashMap::new(),
            next: 0x1000,
            fills: 0,
            matmuls: 0,
            live: self.live.clone(),
        })
    }

    fn telemetry(&self, at: usize) -> Option<Telemetry> {
        if !self.nvml {
            return None;
        }
        let n = self.samples[at].fetch_add(1, Ordering::Relaxed);
        let script = &self.gpus[at].telemetry;
        Some(
            script
                .get(n)
                .or(script.last())
                .copied()
                .unwrap_or_else(|| sample(55.0, 400.0, 0)),
        )
    }

    fn limits(&self, at: usize) -> Limits {
        self.gpus[at].limits
    }

    fn peer_access(&self, _from: usize, _to: usize) -> Option<bool> {
        self.peer_access
    }

    fn copy_peer(
        &self,
        dst: &mut FakeDevice,
        dst_buf: Buf,
        src: &mut FakeDevice,
        src_buf: Buf,
        bytes: u64,
    ) -> Result<(), String> {
        std::thread::sleep(dst.gpu.slow_delay);
        let words = (bytes / 8) as usize;
        let from = src.words(src_buf)?[..words].to_vec();
        let xor = dst.gpu.peer_xor;
        let to = dst.words(dst_buf)?;
        to[..words].copy_from_slice(&from);
        to[0] ^= xor;
        dst.settle(dst_buf);
        Ok(())
    }
}

pub struct FakeDevice {
    at: usize,
    gpu: FakeGpu,
    bufs: HashMap<u64, Vec<u64>>,
    next: u64,
    fills: u32,
    matmuls: u64,
    live: Live,
}

impl FakeDevice {
    fn words(&mut self, buf: Buf) -> Result<&mut Vec<u64>, String> {
        self.bufs
            .get_mut(&buf.handle)
            .ok_or_else(|| "CUDA_ERROR_INVALID_VALUE (1): no such buffer".to_string())
    }

    fn range(&mut self, span: Span) -> Result<&mut [u64], String> {
        let (at, end) = (span.at as usize, (span.at + span.words) as usize);
        self.words(span.buf)?
            .get_mut(at..end)
            .ok_or_else(|| "CUDA_ERROR_ILLEGAL_ADDRESS (700): span outside the buffer".to_string())
    }

    /// Applies the stuck bits after anything wrote to the buffer.
    fn settle(&mut self, buf: Buf) {
        let stuck = self.gpu.stuck_bits.clone();
        if let Some(words) = self.bufs.get_mut(&buf.handle) {
            for (word, bits) in stuck {
                if let Some(w) = words.get_mut(word as usize) {
                    *w |= bits;
                }
            }
        }
    }

    fn used(&self) -> u64 {
        self.bufs.values().map(|b| b.len() as u64 * 8).sum()
    }
}

impl Device for FakeDevice {
    fn free_bytes(&mut self) -> Result<u64, String> {
        Ok(self.gpu.total_bytes - self.used())
    }

    fn alloc(&mut self, bytes: u64) -> Result<Buf, String> {
        if bytes + self.gpu.unallocatable_bytes > self.gpu.total_bytes - self.used() {
            return Err("CUDA_ERROR_OUT_OF_MEMORY (2)".into());
        }
        let handle = self.next;
        self.next += 0x1000;
        self.bufs.insert(handle, vec![0; (bytes / 8) as usize]);
        self.live.lock().unwrap().insert((self.at, handle));
        Ok(Buf { handle, bytes })
    }

    fn release(&mut self, buf: Buf) {
        self.bufs.remove(&buf.handle);
        self.live.lock().unwrap().remove(&(self.at, buf.handle));
    }

    fn fill(&mut self, span: Span, fill: Fill) -> Result<(), String> {
        std::thread::sleep(self.gpu.op_delay);
        if self.gpu.fail_fill_after.is_some_and(|n| self.fills >= n) {
            return Err("ncp_fill: CUDA_ERROR_LAUNCH_FAILED (719)".into());
        }
        self.fills += 1;
        for (i, w) in self.range(span)?.iter_mut().enumerate() {
            *w = fill.word(span.index_base + i as u64);
        }
        self.settle(span.buf);
        Ok(())
    }

    fn verify(&mut self, span: Span, fill: Fill, max_listed: usize) -> Result<Mismatches, String> {
        std::thread::sleep(self.gpu.op_delay);
        let mut found = Mismatches::default();
        for (i, w) in self.range(span)?.iter().enumerate() {
            let index = span.index_base + i as u64;
            if *w != fill.word(index) {
                found.count += 1;
                found.listed.push((index, *w));
            }
        }
        // A real GPU lists whichever it finds first.
        found.listed.reverse();
        found.listed.truncate(max_listed);
        Ok(found)
    }

    fn xor_word(&mut self, buf: Buf, word: u64, mask: u64) -> Result<(), String> {
        *self
            .words(buf)?
            .get_mut(word as usize)
            .ok_or("CUDA_ERROR_ILLEGAL_ADDRESS (700)")? ^= mask;
        Ok(())
    }

    fn copy(&mut self, buf: Buf, dst: u64, src: u64, words: u64) -> Result<(), String> {
        std::thread::sleep(self.gpu.op_delay);
        let xor = self.gpu.copy_xor;
        let all = self.words(buf)?;
        let (dst, src, words) = (dst as usize, src as usize, words as usize);
        if src + words > all.len() || dst + words > all.len() {
            return Err("CUDA_ERROR_ILLEGAL_ADDRESS (700)".into());
        }
        all.copy_within(src..src + words, dst);
        all[dst] ^= xor;
        self.settle(buf);
        Ok(())
    }

    fn matmul(&mut self, n: u32, seed: u64, flip: Option<Flip>) -> Result<Vec<u64>, String> {
        std::thread::sleep(self.gpu.slow_delay);
        let mut rows = workload::rows(n, seed, flip, 1);
        if self.gpu.wrong_matmuls.contains(&self.matmuls) {
            rows[0] ^= 1 << 17;
        }
        self.matmuls += 1;
        Ok(rows)
    }
}

impl Drop for FakeDevice {
    fn drop(&mut self) {
        // Closing a device frees its memory, as destroying a context does.
        let mut live = self.live.lock().unwrap();
        live.retain(|(at, _)| *at != self.at);
    }
}
