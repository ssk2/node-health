//! Time budget and cancellation shared by every stressor.

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

/// Why a stressor stopped early.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Stop {
    TimedOut,
    Cancelled,
}

/// One check's deadline plus the process-wide cancel flag (set by SIGTERM
/// and SIGINT). Stressors poll `stop` between blocks of work, at least every
/// few milliseconds.
#[derive(Clone, Debug)]
pub struct Budget {
    deadline: Instant,
    limit: Duration,
    cancel: Arc<AtomicBool>,
}

impl Budget {
    pub fn new(limit: Duration, cancel: Arc<AtomicBool>) -> Self {
        Budget {
            deadline: Instant::now() + limit,
            limit,
            cancel,
        }
    }

    /// A budget with its own cancel flag, for tests and simple callers.
    pub fn of(limit: Duration) -> Self {
        Budget::new(limit, Arc::new(AtomicBool::new(false)))
    }

    pub fn limit(&self) -> Duration {
        self.limit
    }

    /// Cancellation wins over the deadline: a cancelled run is not a slow one.
    #[inline]
    pub fn stop(&self) -> Option<Stop> {
        if self.cancel.load(Ordering::Relaxed) {
            Some(Stop::Cancelled)
        } else if Instant::now() >= self.deadline {
            Some(Stop::TimedOut)
        } else {
            None
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stops_on_deadline_and_on_cancel() {
        let cancel = Arc::new(AtomicBool::new(false));
        let b = Budget::new(Duration::from_secs(3600), cancel.clone());
        assert_eq!(b.stop(), None);
        cancel.store(true, Ordering::Relaxed);
        assert_eq!(b.stop(), Some(Stop::Cancelled));

        let expired = Budget::of(Duration::ZERO);
        assert_eq!(expired.stop(), Some(Stop::TimedOut));
    }
}
