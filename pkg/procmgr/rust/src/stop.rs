// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! The stop request, readable before the shutdown future is polled, and the checks that refuse
//! spawns, config scans and reload commits once it is set.

use std::io;
#[cfg(unix)]
use std::sync::atomic::AtomicI32;
use std::sync::atomic::{AtomicBool, Ordering};

/// Set by the early stop handler, and on Windows by the service stop handler. Never cleared.
static STOP: AtomicBool = AtomicBool::new(false);

/// The stop signal number that set `STOP`, or 0. Stored before `STOP` is set.
#[cfg(unix)]
static STOP_SIGNAL: AtomicI32 = AtomicI32::new(0);

/// Records a stop request. Only lock-free atomic operations, so it is safe in a signal handler.
#[cfg(unix)]
pub(crate) fn request_stop(signal: i32) {
    // Keep the first signal, so the name matches the one that set the flag.
    let _ = STOP_SIGNAL.compare_exchange(0, signal, Ordering::SeqCst, Ordering::SeqCst);
    STOP.store(true, Ordering::SeqCst);
}

/// Records a stop request. Lock-free, so it is safe from the Windows service stop handler.
#[cfg(not(unix))]
pub(crate) fn request_stop() {
    STOP.store(true, Ordering::SeqCst);
}

/// Name of the recorded stop signal, or `None` if no stop was recorded.
#[cfg(unix)]
pub(crate) fn recorded_stop() -> Option<&'static str> {
    use nix::libc::{SIGINT, SIGTERM};
    // Read the flag before the name, since `request_stop` stores the name first.
    STOP.load(Ordering::SeqCst)
        .then(|| match STOP_SIGNAL.load(Ordering::SeqCst) {
            SIGTERM => "SIGTERM",
            SIGINT => "SIGINT",
            _ => "stop signal",
        })
}

/// Non-Unix stops reach startup through the shutdown future, so none is reported here.
#[cfg(not(unix))]
pub(crate) fn recorded_stop() -> Option<&'static str> {
    None
}

static LOGGED: std::sync::Once = std::sync::Once::new();

/// Logs `received <signal>` once per process. A second caller waits for the first to finish.
pub(crate) fn log_received(signal: &str) {
    LOGGED.call_once(|| log::info!("received {signal}"));
}

pub(crate) fn is_requested() -> bool {
    STOP.load(Ordering::SeqCst) || forced_stop()
}

/// Refuses with `Interrupted` once a stop is requested. Called at the end of setup and again right
/// before the OS spawn, so a stop that arrived during setup cannot reach `fork` or `CreateProcess`.
pub(crate) fn refuse_if_requested(before: &str) -> io::Result<()> {
    if is_requested() {
        return Err(io::Error::new(
            io::ErrorKind::Interrupted,
            format!("stop requested before {before}"),
        ));
    }
    Ok(())
}

#[cfg(test)]
fn forced_stop() -> bool {
    testing::forced_stop()
}

#[cfg(not(test))]
fn forced_stop() -> bool {
    false
}

pub(crate) fn io_kinds(err: &anyhow::Error) -> impl Iterator<Item = io::ErrorKind> + '_ {
    err.chain()
        .filter_map(|cause| cause.downcast_ref::<io::Error>())
        .map(io::Error::kind)
}

/// True when `err` carries `ErrorKind::Interrupted` and a stop has been requested.
pub(crate) fn is_stop_refusal(err: &anyhow::Error) -> bool {
    is_requested() && io_kinds(err).any(|k| k == io::ErrorKind::Interrupted)
}

#[cfg(test)]
pub(crate) mod testing {
    use std::cell::Cell;
    use std::marker::PhantomData;

    thread_local! {
        /// `None`: no forced stop. `Some(n)`: the stop is seen by the check after `n` more checks.
        static FORCED_STOP: Cell<Option<u32>> = const { Cell::new(None) };
    }

    /// Ends the forced stop when dropped, restoring whatever was set before. The forced stop is
    /// thread-local, so the guard is not `Send`: it must drop on the thread that created it.
    #[must_use = "the forced stop ends when the guard drops"]
    pub(crate) struct ForcedStop {
        previous: Option<u32>,
        _not_send: PhantomData<*const ()>,
    }

    impl Drop for ForcedStop {
        fn drop(&mut self) {
            FORCED_STOP.with(|forced| forced.set(self.previous));
        }
    }

    /// Forces a stop on this thread until the guard drops. The process-wide flag is never cleared,
    /// so setting it here would fail the tests running beside this one.
    pub(crate) fn force_stop() -> ForcedStop {
        set(Some(0))
    }

    /// Forces a stop that the checks see only after `checks` more of them, so a test can let setup
    /// pass and stop before a later step. Each call to [`is_requested`](super::is_requested) is one
    /// check.
    pub(crate) fn stop_after(checks: u32) -> ForcedStop {
        set(Some(checks))
    }

    fn set(value: Option<u32>) -> ForcedStop {
        let previous = FORCED_STOP.with(|forced| forced.replace(value));
        ForcedStop {
            previous,
            _not_send: PhantomData,
        }
    }

    pub(super) fn forced_stop() -> bool {
        FORCED_STOP.with(|forced| match forced.get() {
            None => false,
            Some(0) => true,
            Some(n) => {
                forced.set(Some(n - 1));
                false
            }
        })
    }
}
