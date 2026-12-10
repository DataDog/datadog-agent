// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! The stop request, readable before the shutdown future is polled.

use std::io;
#[cfg(unix)]
use std::sync::atomic::{AtomicBool, AtomicI32, Ordering};

/// Set by the early stop handler. Never cleared.
#[cfg(unix)]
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

/// Platforms without the early handler never record a stop.
#[cfg(not(unix))]
pub(crate) fn recorded_stop() -> Option<&'static str> {
    None
}

static LOGGED: std::sync::Once = std::sync::Once::new();

/// Logs `received <signal>` once per process. A second caller waits for the first to finish.
pub(crate) fn log_received(signal: &str) {
    LOGGED.call_once(|| log::info!("received {signal}"));
}

pub(crate) fn io_kinds(err: &anyhow::Error) -> impl Iterator<Item = io::ErrorKind> + '_ {
    err.chain()
        .filter_map(|cause| cause.downcast_ref::<io::Error>())
        .map(io::Error::kind)
}
