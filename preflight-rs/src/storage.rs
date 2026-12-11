//! storage_scratch: write a file of seeded random data to the scratch
//! directory, fsync it, read it back and compare every byte.
//!
//! The file is unlinked as soon as it is open, so nothing is left behind
//! whatever happens to the process afterwards, a SIGKILL included. After the
//! fsync the kernel is asked to drop the file's cached pages so that the
//! read-back comes from the device; the report says whether it agreed.

use std::fs::{File, OpenOptions};
use std::io::{self, Read, Seek, SeekFrom, Write};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Instant;

use serde_json::json;

use crate::budget::{Budget, Stop};
use crate::checks::{failure, STORAGE_SCRATCH};
use crate::prng::{hex, mix64, Checksum, SplitMix64};
use crate::schema::{finite, CheckResult, Outcome, Status, NODE_LEVEL};
use crate::sys;

pub const DEFAULT_BYTES: u64 = 64 << 20;
const BLOCK: usize = 1 << 20;
const MAX_LISTED: usize = 16;

pub struct Config {
    /// An existing directory on the device to test.
    pub dir: PathBuf,
    pub bytes: u64,
    pub seed: u64,
    /// Fail below this write throughput (fsync included). None reports only.
    pub min_mbps: Option<f64>,
    /// Injected fault: flip this bit (mod 8) of the middle byte of the file
    /// after it is written and synced.
    pub flip_bit: Option<u32>,
}

/// The scratch file. Dropping it removes the file if it still has a name.
struct Scratch {
    path: PathBuf,
    file: File,
    linked: bool,
}

static COUNTER: AtomicU64 = AtomicU64::new(0);

impl Scratch {
    fn create(dir: &Path, seed: u64) -> io::Result<Scratch> {
        let name = format!(
            ".node-component-preflight-{}-{}-{:016x}.scratch",
            std::process::id(),
            COUNTER.fetch_add(1, Ordering::Relaxed),
            seed
        );
        let path = dir.join(name);
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .open(&path)?;
        let mut s = Scratch {
            path,
            file,
            linked: true,
        };
        // An open file outlives its name on Unix, and its blocks are freed
        // when the descriptor closes, however the process ends.
        if cfg!(unix) && std::fs::remove_file(&s.path).is_ok() {
            s.linked = false;
        }
        Ok(s)
    }
}

impl Drop for Scratch {
    fn drop(&mut self) {
        if self.linked {
            let _ = std::fs::remove_file(&self.path);
        }
    }
}

/// The content of block `index` of the file.
fn fill(block: &mut [u8], seed: u64, index: u64) {
    let mut rng = SplitMix64::new(mix64(seed ^ mix64(index.wrapping_add(1))));
    for chunk in block.chunks_mut(8) {
        let bytes = rng.next_u64().to_le_bytes();
        chunk.copy_from_slice(&bytes[..chunk.len()]);
    }
}

#[derive(Default)]
struct Measured {
    stopped: bool,
    written: u64,
    read: u64,
    write_secs: f64,
    read_secs: f64,
    cache_dropped: bool,
    expected_sum: Checksum,
    actual_sum: Checksum,
    bad_bytes: u64,
    short_read: bool,
    listed: Vec<serde_json::Value>,
}

fn exercise(file: &mut File, cfg: &Config, budget: &Budget) -> io::Result<Measured> {
    let mut m = Measured::default();
    let blocks = cfg.bytes.div_ceil(BLOCK as u64);
    let block_len = |i: u64| (cfg.bytes - i * BLOCK as u64).min(BLOCK as u64) as usize;
    let mut want = vec![0u8; BLOCK];
    let mut got = vec![0u8; BLOCK];

    let t = Instant::now();
    for i in 0..blocks {
        if budget.stop().is_some() {
            m.stopped = true;
            return Ok(m);
        }
        let n = block_len(i);
        fill(&mut want[..n], cfg.seed, i);
        file.write_all(&want[..n])?;
        m.expected_sum.update(&want[..n]);
        m.written += n as u64;
    }
    file.sync_all()?;
    m.write_secs = t.elapsed().as_secs_f64();
    m.cache_dropped = sys::drop_page_cache(file);

    if let Some(bit) = cfg.flip_bit {
        let at = cfg.bytes / 2;
        let mut byte = [0u8; 1];
        file.seek(SeekFrom::Start(at))?;
        file.read_exact(&mut byte)?;
        byte[0] ^= 1 << (bit % 8);
        file.seek(SeekFrom::Start(at))?;
        file.write_all(&byte)?;
        file.sync_all()?;
    }

    file.seek(SeekFrom::Start(0))?;
    let t = Instant::now();
    for i in 0..blocks {
        if budget.stop().is_some() {
            m.stopped = true;
            return Ok(m);
        }
        let n = block_len(i);
        match file.read_exact(&mut got[..n]) {
            Ok(()) => {}
            Err(e) if e.kind() == io::ErrorKind::UnexpectedEof => {
                m.short_read = true;
                break;
            }
            Err(e) => return Err(e),
        }
        fill(&mut want[..n], cfg.seed, i);
        m.actual_sum.update(&got[..n]);
        m.read += n as u64;
        if got[..n] != want[..n] {
            for (j, (g, w)) in got[..n].iter().zip(&want[..n]).enumerate() {
                if g != w {
                    m.bad_bytes += 1;
                    if m.listed.len() < MAX_LISTED {
                        m.listed.push(json!({
                            "offset": i * BLOCK as u64 + j as u64,
                            "expected": format!("{w:02x}"),
                            "actual": format!("{g:02x}"),
                            "xor": format!("{:02x}", g ^ w),
                            "bits_different": (g ^ w).count_ones(),
                        }));
                    }
                }
            }
        }
    }
    m.read_secs = t.elapsed().as_secs_f64();
    Ok(m)
}

/// EIO is the device failing; anything else (no space, read-only, quota) is
/// the environment and means the check could not run.
fn is_device_error(e: &io::Error) -> bool {
    e.raw_os_error() == Some(libc::EIO)
}

pub fn run(cfg: &Config, budget: &Budget) -> Outcome {
    if cfg.bytes == 0 {
        return Outcome::stopped(Status::Error, "--storage-bytes must be at least 1");
    }
    match std::fs::metadata(&cfg.dir) {
        Ok(m) if m.is_dir() => {}
        Ok(_) => {
            return Outcome::stopped(
                Status::Error,
                format!("scratch path {} is not a directory", cfg.dir.display()),
            )
        }
        Err(e) => {
            return Outcome::stopped(
                Status::Error,
                format!("scratch directory {}: {e}", cfg.dir.display()),
            )
        }
    }
    let mut scratch = match Scratch::create(&cfg.dir, cfg.seed) {
        Ok(s) => s,
        Err(e) => {
            return Outcome::stopped(
                Status::Error,
                format!("could not create a file in {}: {e}", cfg.dir.display()),
            )
        }
    };
    let outcome = exercise(&mut scratch.file, cfg, budget);
    drop(scratch);

    let mut res = CheckResult::new(STORAGE_SCRATCH, NODE_LEVEL);
    res.unit = "MB/s".into();
    res.threshold = cfg.min_mbps;
    res.injected = cfg.flip_bit.is_some();
    res.detail("dir", cfg.dir.display().to_string());
    res.detail("bytes", cfg.bytes);
    res.detail("seed", cfg.seed);

    let m = match outcome {
        Ok(m) => m,
        Err(e) if is_device_error(&e) => {
            res.detail("error", e.to_string());
            res.fail(failure::STORAGE_IO_ERROR);
            return Outcome::completed(vec![res]);
        }
        Err(e) => {
            return Outcome::stopped(
                Status::Error,
                format!("I/O on the scratch file in {}: {e}", cfg.dir.display()),
            )
        }
    };
    if m.stopped {
        return match budget.stop().unwrap_or(Stop::TimedOut) {
            Stop::Cancelled => {
                Outcome::stopped(Status::Cancelled, "cancelled during the storage test")
            }
            Stop::TimedOut => Outcome::stopped(
                Status::TimedOut,
                format!(
                    "wrote {} and read back {} of {} bytes within the time budget of {:?}; \
                     raise --time-budget or lower --storage-bytes",
                    m.written,
                    m.read,
                    cfg.bytes,
                    budget.limit()
                ),
            ),
        };
    }

    let mbps = |bytes: u64, secs: f64| {
        if secs > 0.0 {
            bytes as f64 / secs / 1e6
        } else {
            0.0
        }
    };
    let write_mbps = mbps(m.written, m.write_secs);
    res.value = finite(write_mbps);
    res.detail("write_mbps", finite(write_mbps));
    res.detail("read_mbps", finite(mbps(m.read, m.read_secs)));
    res.detail("page_cache_dropped", m.cache_dropped);
    res.detail("checksum_expected", hex(m.expected_sum.value()));
    res.detail("checksum_actual", hex(m.actual_sum.value()));
    res.detail("miscompared_bytes", m.bad_bytes);
    res.detail("short_read", m.short_read);
    if m.bad_bytes > 0 || m.short_read {
        res.detail("bytes_read", m.read);
        res.detail("first_miscompares", m.listed);
        res.fail(failure::STORAGE_MISCOMPARE);
    }
    if let Some(min) = cfg.min_mbps {
        if write_mbps < min {
            res.fail(failure::STORAGE_THROUGHPUT_LOW);
        }
    }
    Outcome::completed(vec![res])
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;

    /// A directory of its own under the system temp directory, removed on
    /// drop.
    struct TempDir(PathBuf);

    impl TempDir {
        fn new(tag: &str) -> TempDir {
            let dir = std::env::temp_dir().join(format!(
                "ncp-test-{}-{}-{}",
                std::process::id(),
                tag,
                COUNTER.fetch_add(1, Ordering::Relaxed)
            ));
            std::fs::create_dir_all(&dir).unwrap();
            TempDir(dir)
        }

        fn entries(&self) -> Vec<String> {
            std::fs::read_dir(&self.0)
                .unwrap()
                .map(|e| e.unwrap().file_name().to_string_lossy().into_owned())
                .collect()
        }
    }

    impl Drop for TempDir {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.0);
        }
    }

    fn long() -> Budget {
        Budget::of(Duration::from_secs(600))
    }

    fn config(dir: &TempDir, bytes: u64) -> Config {
        Config {
            dir: dir.0.clone(),
            bytes,
            seed: 11,
            min_mbps: None,
            flip_bit: None,
        }
    }

    #[test]
    fn blocks_differ_and_are_deterministic() {
        let (mut a, mut b, mut c) = (vec![0u8; 4099], vec![0u8; 4099], vec![0u8; 4099]);
        fill(&mut a, 1, 0);
        fill(&mut b, 1, 0);
        fill(&mut c, 1, 1);
        assert_eq!(a, b);
        assert_ne!(a, c);
    }

    #[test]
    fn a_clean_run_passes_and_leaves_nothing() {
        let dir = TempDir::new("clean");
        // Not a multiple of the block size.
        let o = run(&config(&dir, 3 * BLOCK as u64 + 777), &long());
        assert_eq!(o.status, Status::Completed, "{}", o.message);
        let r = &o.results[0];
        assert!(r.passed, "{r:?}");
        assert_eq!((r.device.as_str(), r.unit.as_str()), ("*", "MB/s"));
        assert!(r.value.unwrap() > 0.0);
        assert_eq!(r.details["checksum_expected"], r.details["checksum_actual"]);
        assert_eq!(r.details["miscompared_bytes"], 0);
        assert!(dir.entries().is_empty(), "{:?}", dir.entries());
    }

    #[test]
    fn an_injected_flip_is_a_miscompare_and_the_file_is_still_removed() {
        let dir = TempDir::new("flip");
        let mut cfg = config(&dir, 2 * BLOCK as u64);
        cfg.flip_bit = Some(3);
        let o = run(&cfg, &long());
        assert_eq!(o.status, Status::Completed, "{}", o.message);
        let r = &o.results[0];
        assert!(!r.passed && r.injected);
        assert_eq!(r.failure.as_deref(), Some(failure::STORAGE_MISCOMPARE));
        assert_eq!(r.details["miscompared_bytes"], 1);
        let m = &r.details["first_miscompares"][0];
        assert_eq!(m["offset"], BLOCK as u64);
        assert_eq!(m["xor"], "08");
        assert_ne!(r.details["checksum_expected"], r.details["checksum_actual"]);
        assert!(dir.entries().is_empty(), "{:?}", dir.entries());
    }

    #[test]
    fn time_budget_is_honoured_and_the_file_is_removed() {
        let dir = TempDir::new("budget");
        let o = run(&config(&dir, 8 * BLOCK as u64), &Budget::of(Duration::ZERO));
        assert_eq!(o.status, Status::TimedOut);
        assert!(o.results.is_empty());
        assert!(dir.entries().is_empty(), "{:?}", dir.entries());
    }

    #[test]
    fn a_scratch_file_that_keeps_its_name_is_removed_on_drop() {
        let dir = TempDir::new("drop");
        let mut s = Scratch::create(&dir.0, 1).unwrap();
        // Put the name back, as on a platform that cannot unlink early.
        File::create(&s.path).unwrap();
        s.linked = true;
        assert_eq!(dir.entries().len(), 1);
        drop(s);
        assert!(dir.entries().is_empty());
    }

    #[test]
    fn a_missing_directory_or_zero_size_is_an_error() {
        let dir = TempDir::new("missing");
        let mut cfg = config(&dir, 1024);
        cfg.dir = dir.0.join("nope");
        let o = run(&cfg, &long());
        assert_eq!(o.status, Status::Error);
        assert!(o.message.contains("nope"), "{}", o.message);

        let file = dir.0.join("a-file");
        File::create(&file).unwrap();
        cfg.dir = file;
        assert_eq!(run(&cfg, &long()).status, Status::Error);

        assert_eq!(run(&config(&dir, 0), &long()).status, Status::Error);
    }

    #[test]
    fn throughput_below_the_threshold_fails() {
        let dir = TempDir::new("slow");
        let mut cfg = config(&dir, BLOCK as u64);
        cfg.min_mbps = Some(1e12);
        let o = run(&cfg, &long());
        assert_eq!(
            o.results[0].failure.as_deref(),
            Some(failure::STORAGE_THROUGHPUT_LOW)
        );
    }

    #[test]
    fn only_eio_is_a_device_error() {
        assert!(is_device_error(&io::Error::from_raw_os_error(libc::EIO)));
        assert!(!is_device_error(&io::Error::from_raw_os_error(
            libc::ENOSPC
        )));
        assert!(!is_device_error(&io::Error::other("x")));
    }
}
