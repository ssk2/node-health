//! The only `unsafe` in the crate: two Linux system calls that std has no
//! safe wrapper for. Both degrade to "not done" (false) elsewhere or on
//! failure, and the caller records that in the report.

use std::fs::File;

/// Pins the calling thread to one CPU. Without it a worker floats between
/// cores and a digest mismatch could not be blamed on a core.
#[cfg(target_os = "linux")]
pub fn pin_current_thread(cpu: usize) -> bool {
    if cpu >= libc::CPU_SETSIZE as usize {
        return false;
    }
    // SAFETY: cpu_set_t is a plain bit mask for which all-zero is a valid
    // value. CPU_SET writes inside the mask because cpu < CPU_SETSIZE.
    // sched_setaffinity only reads size_of::<cpu_set_t>() bytes from the
    // live local `set`; pid 0 means the calling thread.
    unsafe {
        let mut set: libc::cpu_set_t = std::mem::zeroed();
        libc::CPU_SET(cpu, &mut set);
        libc::sched_setaffinity(0, std::mem::size_of::<libc::cpu_set_t>(), &set) == 0
    }
}

#[cfg(not(target_os = "linux"))]
pub fn pin_current_thread(_cpu: usize) -> bool {
    false
}

/// Asks the kernel to drop the file's cached pages, so that the read-back
/// comes from the device and not from the memory just written. Advisory:
/// it does nothing on tmpfs, and the kernel may keep pages.
#[cfg(target_os = "linux")]
pub fn drop_page_cache(file: &File) -> bool {
    use std::os::fd::AsRawFd;
    // SAFETY: the descriptor is open for as long as `file` is borrowed, and
    // posix_fadvise takes no pointers.
    unsafe { libc::posix_fadvise(file.as_raw_fd(), 0, 0, libc::POSIX_FADV_DONTNEED) == 0 }
}

#[cfg(not(target_os = "linux"))]
pub fn drop_page_cache(_file: &File) -> bool {
    false
}

/// The CPUs this process may run on (its cpuset), in ascending order. Falls
/// back to 0..available_parallelism when /proc does not say.
pub fn allowed_cpus() -> Vec<usize> {
    if let Ok(status) = std::fs::read_to_string("/proc/self/status") {
        for line in status.lines() {
            if let Some(list) = line.strip_prefix("Cpus_allowed_list:") {
                if let Some(cpus) = parse_cpu_list(list.trim()) {
                    if !cpus.is_empty() {
                        return cpus;
                    }
                }
            }
        }
    }
    let n = std::thread::available_parallelism().map_or(1, |n| n.get());
    (0..n).collect()
}

/// Parses the kernel's list format, e.g. "0-3,8,10-11".
pub fn parse_cpu_list(list: &str) -> Option<Vec<usize>> {
    let mut out = Vec::new();
    for part in list.split(',').filter(|p| !p.is_empty()) {
        match part.split_once('-') {
            Some((lo, hi)) => {
                let (lo, hi): (usize, usize) = (lo.trim().parse().ok()?, hi.trim().parse().ok()?);
                if hi < lo || hi - lo > 1 << 16 {
                    return None;
                }
                out.extend(lo..=hi);
            }
            None => out.push(part.trim().parse().ok()?),
        }
    }
    out.sort_unstable();
    out.dedup();
    Some(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_cpu_lists() {
        assert_eq!(
            parse_cpu_list("0-3,8,10-11"),
            Some(vec![0, 1, 2, 3, 8, 10, 11])
        );
        assert_eq!(parse_cpu_list("5"), Some(vec![5]));
        assert_eq!(parse_cpu_list("3-1"), None);
        assert_eq!(parse_cpu_list("a"), None);
    }

    #[test]
    fn allowed_cpus_is_never_empty() {
        assert!(!allowed_cpus().is_empty());
    }
}
