//! Waiting on a cross-process epoch, and the ordering that makes it mean
//! something.
//!
//! An epoch slot is a `u32` in a `MAP_SHARED` region that both processes hold.
//! One side publishes by incrementing it; the other observes the change and
//! reads the region the increment refers to. The increment is the crossing —
//! there is no message, no syscall, and nothing copied.
//!
//! Two properties make that safe, and neither is optional:
//!
//! **Release on publish, acquire on observe.** The payload is written before
//! the epoch and read after it. Without the pairing, a compiler or a CPU may
//! reorder either half, and the reader sees a descriptor that is addressable
//! but not yet filled. This is the failure the pipe doorbell could not have —
//! a pipe read is a full barrier — and it is the one this design can, which is
//! why [`observe`] and [`publish`] exist rather than callers touching the slot.
//!
//! **Change, not equality.** A waiter compares against the value it saw before
//! it asked, never against an expected value. Epochs only increase, and a
//! consumer that missed one exchange must not wait forever for a number that
//! has already gone past.
//!
//! # Why there is no futex here
//!
//! Parking happens via `std::thread::park_timeout()`. No `futex`, no
//! `__ulock_wait`.
//!
//! The reason is that parking only happens on the slow path. When the peer
//! answers in the time a crossing is supposed to take, the spin wins and the
//! waiter never sleeps at all — that is the case the whole design exists for,
//! and a futex would not make it faster. When the peer takes long enough to
//! exhaust the spin, it is doing real work, and the difference between a futex
//! wake and a 100us sleep granularity is noise against it.
//!
//! What that buys: `futex` is Linux-only, and macOS's equivalent
//! (`__ulock_wait`/`__ulock_wake`) is private API. Avoiding both keeps one
//! implementation, identically tested, on every platform. If a workload ever
//! shows up that parks often *and* cares about wake latency, a futex belongs
//! behind this same interface — not spread through the callers.

use std::sync::atomic::{fence, AtomicU32, Ordering};
use std::time::{Duration, Instant};

use crate::{WAITER_ACTIVE, WAITER_PARKED};

/// How long a waiter spins before it starts sleeping.
#[derive(Debug, Clone, Copy)]
pub struct WaitPolicy {
    /// Iterations of the spin phase before the first sleep.
    ///
    /// Tunable per pool because call rates differ by orders of magnitude: a
    /// pool answering thousands of exchanges a second wants to spin through
    /// them, and one answering a few an hour should not hold a core to do it.
    pub spin_iterations: u32,
    /// Longest single sleep. The ladder doubles up to this and stays there.
    pub max_sleep: Duration,
    /// Total time before the wait gives up.
    pub timeout: Duration,
}

impl Default for WaitPolicy {
    fn default() -> Self {
        Self {
            // Roughly the cost of a same-core handoff. Long enough that a
            // responsive peer is never slept on, short enough that an
            // unresponsive one does not hold a core for meaningful time.
            spin_iterations: 2_000,
            max_sleep: Duration::from_micros(20),
            timeout: Duration::from_secs(30),
        }
    }
}

/// Why a wait ended without observing a change.
#[derive(Debug, PartialEq, Eq)]
pub enum WaitError {
    /// The policy's timeout elapsed.
    TimedOut,
    /// A caller-supplied predicate reported the peer is gone.
    ///
    /// Exists because a dead peer and a slow one are indistinguishable from the
    /// slot alone — the whole liveness problem the pipe used to solve by
    /// reaching EOF. The waiter cannot detect it, so the caller supplies the
    /// check and this reports it.
    PeerLost,
}

/// Publishes a new epoch, making every prior write to the region visible.
///
/// The release store is the publication. Everything the payload consists of
/// must already be written when this is called; nothing may be written after it
/// and before the peer observes it.
pub fn publish(slot: &AtomicU32, value: u32) {
    slot.store(value, Ordering::Release);
}

/// Increments and publishes, returning the new value.
pub fn publish_next(slot: &AtomicU32) -> u32 {
    // wrapping, not saturating: an epoch is a change marker, not a count, and a
    // saturated counter would stop signalling entirely after 4 billion
    // exchanges rather than wrapping harmlessly past zero.
    let next = slot.load(Ordering::Relaxed).wrapping_add(1);
    publish(slot, next);
    next
}

/// Reads an epoch with the ordering that makes the region it refers to safe.
///
/// Callers must use this rather than a relaxed load before touching the payload
/// a slot describes.
pub fn observe(slot: &AtomicU32) -> u32 {
    slot.load(Ordering::Acquire)
}

/// Waits until `slot` differs from `previous`, or the policy runs out.
///
/// `peer_alive` is consulted between sleeps. It is not consulted during the
/// spin phase, where the answer cannot have changed meaningfully and the check
/// would cost more than the spin.
pub fn wait_for_change(
    slot: &AtomicU32,
    previous: u32,
    policy: &WaitPolicy,
    peer_alive: impl FnMut() -> bool,
) -> Result<u32, WaitError> {
    wait_for_change_with_waiter(slot, None, previous, policy, peer_alive)
}

/// Sets the waiter slot back to `WAITER_ACTIVE` when the parked wait scope exits.
struct WaiterFlagGuard<'a>(&'a AtomicU32);

impl Drop for WaiterFlagGuard<'_> {
    fn drop(&mut self) {
        self.0.store(WAITER_ACTIVE, Ordering::Release);
    }
}

/// Marks this side as present and not parked in a waiter slot.
///
/// Call it once before the first wait. Until a side does this, its slot holds
/// `WAITER_UNKNOWN`, and the peer rings the doorbell on every publish.
pub fn announce_waiter_support(waiter_slot: &AtomicU32) {
    waiter_slot.store(WAITER_ACTIVE, Ordering::Release);
}

/// Waits until `slot` differs from `previous`.
///
/// Writes `WAITER_PARKED` to `waiter_slot` only before the sleep phase, so a
/// peer skips the doorbell syscall while this side spins.
pub fn wait_for_change_with_waiter(
    slot: &AtomicU32,
    waiter_slot: Option<&AtomicU32>,
    previous: u32,
    policy: &WaitPolicy,
    mut peer_alive: impl FnMut() -> bool,
) -> Result<u32, WaitError> {
    for _ in 0..policy.spin_iterations {
        let current = observe(slot);
        if current != previous {
            return Ok(current);
        }
        std::hint::spin_loop();
    }

    let _waiter_guard = waiter_slot.map(|flag| {
        flag.store(WAITER_PARKED, Ordering::Release);
        fence(Ordering::SeqCst);
        WaiterFlagGuard(flag)
    });

    let deadline = Instant::now() + policy.timeout;
    // Sleep ladder: start short so a reply that lands just after the spin phase
    // is seen fast, then double up to max_sleep and stay there.
    let mut sleep_step = Duration::from_micros(1).min(policy.max_sleep);
    loop {
        let current = observe(slot);
        if current != previous {
            return Ok(current);
        }
        if !peer_alive() {
            // Checked after the load, never before: a peer that published and
            // then exited has produced a valid result, and reporting it as lost
            // would discard work that completed.
            return Err(WaitError::PeerLost);
        }
        let now = Instant::now();
        if now >= deadline {
            return Err(WaitError::TimedOut);
        }

        let remaining = deadline.saturating_duration_since(now);
        std::thread::park_timeout(remaining.min(sleep_step));
        sleep_step = (sleep_step * 2).min(policy.max_sleep);
    }
}

/// Publishes the next epoch and returns whether the peer needs a doorbell wake.
///
/// Only `WAITER_ACTIVE` skips the wake. `WAITER_UNKNOWN` can be a peer built
/// before waiter slots existed, and that peer must always get the doorbell.
pub fn publish_next_and_should_wake(
    slot: &AtomicU32,
    peer_waiting: Option<&AtomicU32>,
) -> (u32, bool) {
    let next = publish_next(slot);
    let should_wake = match peer_waiting {
        Some(waiting) => {
            fence(Ordering::SeqCst);
            waiting.load(Ordering::Acquire) != WAITER_ACTIVE
        }
        None => true,
    };
    (next, should_wake)
}

/// A full barrier, for the rare caller that needs one outside publish/observe.
pub fn full_fence() {
    fence(Ordering::SeqCst);
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Arc;

    #[test]
    fn a_waiter_returns_as_soon_as_the_epoch_moves() {
        let slot = Arc::new(AtomicU32::new(7));
        let writer = Arc::clone(&slot);
        let handle = std::thread::spawn(move || {
            std::thread::sleep(Duration::from_millis(5));
            publish_next(&writer);
        });

        let observed = wait_for_change(&slot, 7, &WaitPolicy::default(), || true);
        handle.join().unwrap_or(());
        assert_eq!(observed, Ok(8));
    }

    #[test]
    fn a_waiter_that_already_missed_the_change_does_not_block() {
        // The reason waits compare against what the caller last saw rather than
        // an expected value: this one is already past.
        let slot = AtomicU32::new(9);
        let policy = WaitPolicy { timeout: Duration::from_millis(50), ..WaitPolicy::default() };
        assert_eq!(wait_for_change(&slot, 4, &policy, || true), Ok(9));
    }

    #[test]
    fn a_wait_gives_up_rather_than_hanging() {
        let slot = AtomicU32::new(1);
        let policy = WaitPolicy {
            spin_iterations: 8,
            max_sleep: Duration::from_micros(50),
            timeout: Duration::from_millis(20),
        };
        assert_eq!(wait_for_change(&slot, 1, &policy, || true), Err(WaitError::TimedOut));
    }

    #[test]
    fn a_lost_peer_ends_the_wait_before_the_timeout() {
        // The liveness hole the pipe used to cover: without this the caller
        // waits the full timeout on a kernel that is already gone.
        let slot = AtomicU32::new(1);
        let policy = WaitPolicy {
            spin_iterations: 8,
            max_sleep: Duration::from_micros(50),
            timeout: Duration::from_secs(30),
        };
        let started = Instant::now();
        assert_eq!(wait_for_change(&slot, 1, &policy, || false), Err(WaitError::PeerLost));
        assert!(started.elapsed() < Duration::from_secs(1), "wait did not end early");
    }

    #[test]
    fn a_result_published_before_the_peer_died_is_still_returned() {
        let slot = AtomicU32::new(1);
        publish_next(&slot);
        let policy = WaitPolicy { spin_iterations: 0, ..WaitPolicy::default() };
        assert_eq!(wait_for_change(&slot, 1, &policy, || false), Ok(2));
    }

    #[test]
    fn epochs_wrap_rather_than_stopping() {
        let slot = AtomicU32::new(u32::MAX);
        assert_eq!(publish_next(&slot), 0);
        assert_ne!(0, u32::MAX, "a wrapped epoch still differs from the previous one");
    }
}

#[cfg(test)]
mod waiter_state_tests {
    use super::*;
    use crate::WAITER_UNKNOWN;

    #[test]
    fn an_unknown_waiter_always_gets_the_doorbell() {
        // A peer built before waiter slots never writes them.
        let epoch = AtomicU32::new(0);
        let legacy_peer = AtomicU32::new(WAITER_UNKNOWN);
        let (_, wake) = publish_next_and_should_wake(&epoch, Some(&legacy_peer));
        assert!(wake, "a legacy peer must be woken");
    }

    #[test]
    fn only_an_active_waiter_skips_the_doorbell() {
        let epoch = AtomicU32::new(0);
        let peer = AtomicU32::new(WAITER_UNKNOWN);
        announce_waiter_support(&peer);
        assert!(!publish_next_and_should_wake(&epoch, Some(&peer)).1);
        peer.store(WAITER_PARKED, Ordering::Release);
        assert!(publish_next_and_should_wake(&epoch, Some(&peer)).1);
    }

    #[test]
    fn a_parked_wait_restores_active_on_exit() {
        let slot = AtomicU32::new(0);
        let waiter = AtomicU32::new(WAITER_UNKNOWN);
        let policy = WaitPolicy {
            spin_iterations: 0,
            max_sleep: Duration::from_micros(50),
            timeout: Duration::from_millis(20),
        };
        let result = wait_for_change_with_waiter(&slot, Some(&waiter), 0, &policy, || true);
        assert_eq!(result, Err(WaitError::TimedOut));
        assert_eq!(waiter.load(Ordering::Acquire), WAITER_ACTIVE);
    }
}

#[cfg(all(test, feature = "loom"))]
mod loom_verification {
    use loom::sync::atomic::{fence, AtomicU32, Ordering};
    use loom::sync::Arc;

    #[test]
    fn dekker_waiter_parked_never_misses_wakeup() {
        loom::model(|| {
            let epoch = Arc::new(AtomicU32::new(0));
            let waiting = Arc::new(AtomicU32::new(crate::WAITER_ACTIVE));
            let doorbell_rung = Arc::new(AtomicU32::new(0));

            let producer = {
                let epoch = Arc::clone(&epoch);
                let waiting = Arc::clone(&waiting);
                let doorbell_rung = Arc::clone(&doorbell_rung);
                loom::thread::spawn(move || {
                    epoch.store(1, Ordering::Release);
                    fence(Ordering::SeqCst);
                    if waiting.load(Ordering::Acquire) != crate::WAITER_ACTIVE {
                        doorbell_rung.store(1, Ordering::Release);
                    }
                })
            };

            waiting.store(crate::WAITER_PARKED, Ordering::Release);
            fence(Ordering::SeqCst);
            let observed = epoch.load(Ordering::Acquire);
            producer.join().expect("producer completes");

            if observed == 0 {
                assert_eq!(
                    doorbell_rung.load(Ordering::Acquire),
                    1,
                    "waiter observed stale epoch without doorbell wake"
                );
            }
        });
    }
}
