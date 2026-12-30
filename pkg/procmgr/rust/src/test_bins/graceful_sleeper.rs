// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Test child for Windows graceful-stop integration tests.
//!
//! Managed children use `CREATE_NO_WINDOW`, so this process starts with a console that has no
//! window. It allocates one only when started without any, because `CTRL_BREAK` cannot be
//! delivered without a console. The same executable also provides the production console
//! signaling dispatcher and an explicit non-reporting helper test mode.

use std::sync::atomic::{AtomicBool, Ordering};
use std::thread;
use std::time::Duration;
use windows_sys::Win32::Foundation::TRUE;
use windows_sys::Win32::System::Console::{
    AllocConsole, CTRL_BREAK_EVENT, GetConsoleCP, GetConsoleWindow, SetConsoleCtrlHandler,
};

static STOP: AtomicBool = AtomicBool::new(false);

/// Tells a stop by CTRL_BREAK from any other exit. Keep it equal to `GRACEFUL_SLEEPER_STOPPED` in
/// `src/test_helpers.rs`, which this binary cannot use.
const STOPPED_BY_CTRL_BREAK: i32 = 43;

unsafe extern "system" fn on_console_ctrl(ctrl: u32) -> i32 {
    if ctrl == CTRL_BREAK_EVENT {
        STOP.store(true, Ordering::Release);
        return TRUE;
    }
    0
}

fn ensure_console() {
    unsafe {
        if !GetConsoleWindow().is_null() {
            return;
        }
        if AllocConsole() == 0 && GetConsoleCP() == 0 {
            std::process::exit(3);
        }
    }
}

fn main() {
    if let Some(code) = dd_procmgrd::platform::dispatch_internal_console_signal() {
        std::process::exit(code);
    }
    let args: Vec<_> = std::env::args_os().skip(1).collect();
    match args.as_slice() {
        [] => {}
        [mode] if mode == "--internal-console-hang" => loop {
            thread::park();
        },
        _ => std::process::exit(2),
    }
    // Before the handler, because allocating a console resets the registered handlers.
    ensure_console();
    unsafe {
        if SetConsoleCtrlHandler(Some(on_console_ctrl), 1) == 0 {
            std::process::exit(2);
        }
    }
    while !STOP.load(Ordering::Acquire) {
        thread::sleep(Duration::from_millis(10));
    }
    std::process::exit(STOPPED_BY_CTRL_BREAK);
}
