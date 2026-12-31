// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Windows Service Control Manager (SCM) adapter for dd-procmgrd.
//!
//! Implements the SCM protocol using `windows-sys` directly:
//! - `StartServiceCtrlDispatcherW` registers with SCM (blocks the calling thread).
//! - `RegisterServiceCtrlHandlerExW` installs our control-event callback.
//! - `SetServiceStatus` reports lifecycle transitions.
//!
//! When launched interactively (not by SCM), `run_as_service` detects
//! `ERROR_FAILED_SERVICE_CONTROLLER_CONNECT` and falls back to console mode.
//!
//! The control handler bridges SCM stop events into the tokio runtime via
//! [`crate::platform::shutdown_notify()`], so `ProcessManager::run_from_env()` shuts
//! down without any API changes. Console mode does the same for Ctrl+C.

use std::ffi::c_void;
use std::path::PathBuf;
use std::sync::atomic::{AtomicPtr, Ordering};
use std::time::{Duration, Instant};

use anyhow::{Context, Result, bail};
use log::{error, info, warn};
use tokio::sync::Notify;
use windows_sys::Win32::Foundation::{
    ERROR_FAILED_SERVICE_CONTROLLER_CONNECT, ERROR_SERVICE_SPECIFIC_ERROR, GetLastError, NO_ERROR,
};
use windows_sys::Win32::System::Console::{CTRL_C_EVENT, SetConsoleCtrlHandler};
use windows_sys::Win32::System::EventLog::{
    DeregisterEventSource, EVENTLOG_ERROR_TYPE, RegisterEventSourceW, ReportEventW,
};
use windows_sys::Win32::System::Services::{
    RegisterServiceCtrlHandlerExW, SERVICE_ACCEPT_PRESHUTDOWN, SERVICE_ACCEPT_SHUTDOWN,
    SERVICE_ACCEPT_STOP, SERVICE_CONTROL_INTERROGATE, SERVICE_CONTROL_PRESHUTDOWN,
    SERVICE_CONTROL_SHUTDOWN, SERVICE_CONTROL_STOP, SERVICE_RUNNING, SERVICE_START_PENDING,
    SERVICE_STATUS, SERVICE_STOP_PENDING, SERVICE_STOPPED, SERVICE_TABLE_ENTRYW,
    SERVICE_WIN32_OWN_PROCESS, SetServiceStatus, StartServiceCtrlDispatcherW,
};

use crate::platform;

const SERVICE_NAME: &str = "dd-procmgr-service";
/// "The Service failed: %1". Must match the ID generated for `MSG_SERVICE_FAILED` (8, severity
/// Error) in pkg/util/winutil/messagestrings/messagestrings.mc, which Bazel links into this binary.
const MSG_SERVICE_FAILED: u32 = 0xC000_0008;
/// SCM wait hint. Covers one default link (90s stop_timeout plus the 10s
/// force-kill wait) with margin. Longer chains can exceed it. Advisory only
/// (WINA-180). Shutdown has its own timeouts.
const SCM_STOP_WAIT_HINT: Duration = Duration::from_secs(180);
const EXIT_GATE: Duration = Duration::from_secs(5);
/// How often the exit gate checks for a stop request while it waits.
const EXIT_GATE_POLL: Duration = Duration::from_millis(50);

/// Global status handle set by `service_main` before use in the control handler.
/// On the GNU ABI `SERVICE_STATUS_HANDLE` is `*mut c_void`, not `isize`.
static STATUS_HANDLE: AtomicPtr<c_void> = AtomicPtr::new(std::ptr::null_mut());

/// Encode `SERVICE_NAME` as a null-terminated UTF-16 slice at compile time.
/// `StartServiceCtrlDispatcherW` and `RegisterServiceCtrlHandlerExW` require
/// LPCWSTR pointers.
fn service_name_wide() -> Vec<u16> {
    SERVICE_NAME
        .encode_utf16()
        .chain(std::iter::once(0))
        .collect()
}

fn set_service_status(
    state: u32,
    controls: u32,
    win32_exit: u32,
    service_specific: u32,
    wait_hint_ms: u32,
) {
    let handle = STATUS_HANDLE.load(Ordering::SeqCst);
    if handle.is_null() {
        return;
    }
    let status = SERVICE_STATUS {
        dwServiceType: SERVICE_WIN32_OWN_PROCESS,
        dwCurrentState: state,
        dwControlsAccepted: controls,
        dwWin32ExitCode: win32_exit,
        dwServiceSpecificExitCode: service_specific,
        dwCheckPoint: 0,
        dwWaitHint: wait_hint_ms,
    };
    unsafe {
        SetServiceStatus(handle, &status);
    }
}

fn stopped_exit_codes(code: i32) -> (u32, u32) {
    if code == 0 {
        (NO_ERROR, 0)
    } else {
        (ERROR_SERVICE_SPECIFIC_ERROR, code as u32)
    }
}

fn set_service_stopped(code: i32) {
    let (win32, specific) = stopped_exit_codes(code);
    set_service_status(SERVICE_STOPPED, 0, win32, specific, 0);
}

/// SCM control-event callback. Runs on an OS thread managed by SCM, not
/// inside the tokio runtime.
unsafe extern "system" fn ctrl_handler(
    control: u32,
    _event_type: u32,
    _event_data: *mut c_void,
    _context: *mut c_void,
) -> u32 {
    match control {
        SERVICE_CONTROL_STOP | SERVICE_CONTROL_SHUTDOWN | SERVICE_CONTROL_PRESHUTDOWN => {
            set_service_status(
                SERVICE_STOP_PENDING,
                0,
                NO_ERROR,
                0,
                SCM_STOP_WAIT_HINT.as_millis() as u32,
            );
            // Lets the spawn and reload checks and any bounded filesystem read see the stop before
            // shutdown_notify is polled.
            crate::stop::request_stop();
            platform::shutdown_notify().notify_one();
            NO_ERROR
        }
        SERVICE_CONTROL_INTERROGATE => NO_ERROR,
        _ => NO_ERROR,
    }
}

/// Best-effort write to the Windows Application event log under `SERVICE_NAME`.
/// SCM-launched processes have no stderr handle, and the log file may not be open, so without this
/// a failed start can leave no explanation.
fn report_error_to_event_log(message: &str) {
    let source = service_name_wide();
    let handle = unsafe { RegisterEventSourceW(std::ptr::null(), source.as_ptr()) };
    if handle.is_null() {
        return;
    }
    let wide: Vec<u16> = message.encode_utf16().chain(std::iter::once(0)).collect();
    let strings = [wide.as_ptr()];
    unsafe {
        ReportEventW(
            handle,
            EVENTLOG_ERROR_TYPE,
            0,
            MSG_SERVICE_FAILED,
            std::ptr::null_mut(),
            strings.len() as u16,
            0,
            strings.as_ptr(),
            std::ptr::null(),
        );
        let _ = DeregisterEventSource(handle);
    }
}

/// Entry point called by SCM on a new thread via `StartServiceCtrlDispatcherW`.
unsafe extern "system" fn service_main(_argc: u32, _argv: *mut *mut u16) {
    let name = service_name_wide();

    let handle = unsafe {
        RegisterServiceCtrlHandlerExW(name.as_ptr(), Some(ctrl_handler), std::ptr::null_mut())
    };
    if handle.is_null() {
        // The logger is not initialized yet. Write to the Windows Application event log (SCM
        // launches have no stderr handle), and also write to stderr while ignoring any write
        // error: eprintln! would panic, and a panic cannot unwind out of this extern "system"
        // callback, so it would abort.
        use std::io::Write as _;
        let error = unsafe { GetLastError() };
        let msg = format!("dd-procmgrd: RegisterServiceCtrlHandlerExW failed: {error}");
        report_error_to_event_log(&msg);
        let _ = writeln!(std::io::stderr(), "{msg}");
        return;
    }
    STATUS_HANDLE.store(handle, Ordering::SeqCst);

    set_service_status(SERVICE_START_PENDING, 0, NO_ERROR, 0, 10_000);

    finish_service(
        run_service_inner(),
        report_error_to_event_log,
        set_service_stopped,
    );
}

/// Reports the outcome of the service. The event is written before SERVICE_STOPPED, because the
/// process can exit as soon as SCM sees that state.
fn finish_service(
    result: Result<i32>,
    report_error: impl FnOnce(&str),
    set_stopped: impl FnOnce(i32),
) {
    match result {
        Ok(code) => set_stopped(code),
        Err(e) => {
            error!("service failed: {e:#}");
            report_error(&format!("dd-procmgrd: {e:#}"));
            set_stopped(1);
        }
    }
}

struct ScmHost {
    running_since: Option<Instant>,
}

impl crate::DaemonHost for ScmHost {
    fn log_file(&self) -> Option<PathBuf> {
        crate::logging::default_log_file()
    }

    fn startup_message(&self) -> &'static str {
        "dd-procmgrd starting (SCM mode)"
    }

    fn on_runtime_ready(&mut self) {
        set_service_status(
            SERVICE_RUNNING,
            SERVICE_ACCEPT_STOP | SERVICE_ACCEPT_SHUTDOWN | SERVICE_ACCEPT_PRESHUTDOWN,
            NO_ERROR,
            0,
            0,
        );
        self.running_since = Some(Instant::now());
    }

    fn on_exit(&mut self, result: &Result<i32>) {
        match result {
            Ok(0) => {}
            Ok(code) => info!("ProcessManager exited with code {code}"),
            Err(e) => warn!("ProcessManager exited with error: {e:#}"),
        }

        if let Some(running_since) = self.running_since {
            hold_exit_gate(
                || running_since.elapsed(),
                crate::stop::is_requested,
                std::thread::sleep,
            );
        }
    }
}

/// Keeps the service alive until it has been running for EXIT_GATE, so SCM treats a start
/// followed by a quick exit as successful (mirrors Go's runTimeExitGate). This only matters when
/// the service exits on its own: for example, `Restart-Service datadogagent` restarts dependent
/// services, and one with nothing to run would otherwise make the restart report an error.
///
/// When SCM (or Ctrl+C) asked the service to stop, there is no start to protect, so the gate
/// returns at once, including when the stop arrives while the gate is already waiting.
/// Otherwise a stop right after a start (e.g. an MSI rollback right after StartDDServices) would
/// wait out the remainder of EXIT_GATE.
fn hold_exit_gate(
    running_for: impl Fn() -> Duration,
    stop_requested: impl Fn() -> bool,
    sleep: impl Fn(Duration),
) {
    while !stop_requested() {
        match EXIT_GATE.checked_sub(running_for()) {
            Some(remaining) if !remaining.is_zero() => sleep(remaining.min(EXIT_GATE_POLL)),
            _ => return,
        }
    }
}

struct ConsoleFallbackHost;

impl crate::DaemonHost for ConsoleFallbackHost {
    fn log_file(&self) -> Option<PathBuf> {
        None
    }

    fn startup_message(&self) -> &'static str {
        "dd-procmgrd starting (console mode: not launched by SCM)"
    }

    fn before_runtime(&mut self) -> Result<()> {
        // Before the runtime so an early Ctrl+C is kept.
        install_console_ctrl_handler(SetConsoleCtrlHandler)
    }
}

/// Core service logic: runs ProcessManager with SCM lifecycle hooks.
fn run_service_inner() -> Result<i32> {
    crate::run_with_host(&mut ScmHost {
        running_since: None,
    })
}

/// Run as a Windows service. If launched interactively (not by SCM), falls
/// back to console mode so the binary remains debuggable.
pub fn run_as_service() -> Result<i32> {
    let name = service_name_wide();

    let table: [SERVICE_TABLE_ENTRYW; 2] = [
        SERVICE_TABLE_ENTRYW {
            lpServiceName: name.as_ptr() as *mut u16,
            lpServiceProc: Some(service_main),
        },
        // Null-terminated sentinel entry.
        SERVICE_TABLE_ENTRYW {
            lpServiceName: std::ptr::null_mut(),
            lpServiceProc: None,
        },
    ];

    let ok = unsafe { StartServiceCtrlDispatcherW(table.as_ptr()) };
    if ok != 0 {
        return Ok(0);
    }

    let err = unsafe { GetLastError() };
    if err == ERROR_FAILED_SERVICE_CONTROLLER_CONNECT {
        return run_console_fallback();
    }

    let msg = format!("StartServiceCtrlDispatcherW failed: error {err}");
    report_error_to_event_log(&format!("dd-procmgrd: {msg}"));
    bail!("{msg}");
}

/// Console Ctrl+C handler. Runs on an OS thread, so it works while the runtime is blocked.
unsafe extern "system" fn console_ctrl_handler(ctrl_type: u32) -> i32 {
    console_ctrl_event(
        ctrl_type,
        crate::stop::request_stop,
        platform::shutdown_notify(),
    )
}

/// Returns 1 for the first Ctrl+C. A repeat or any other event returns 0, so the default handler
/// runs and a stuck shutdown can still be ended.
fn console_ctrl_event(ctrl_type: u32, request_stop: impl FnOnce() -> bool, notify: &Notify) -> i32 {
    if ctrl_type != CTRL_C_EVENT || !request_stop() {
        return 0;
    }
    notify.notify_one();
    1
}

/// The signature of `SetConsoleCtrlHandler`, so a test can make the registration fail.
type RegisterCtrlHandler =
    unsafe extern "system" fn(Option<unsafe extern "system" fn(u32) -> i32>, i32) -> i32;

/// Installs [`console_ctrl_handler`] through `register`. Without it Ctrl+C ends the daemon
/// abruptly, so a failure is an error.
fn install_console_ctrl_handler(register: RegisterCtrlHandler) -> Result<()> {
    if unsafe { register(Some(console_ctrl_handler), 1) } == 0 {
        return Err(std::io::Error::last_os_error())
            .context("failed to install the console control handler");
    }
    Ok(())
}

/// Fallback console mode: runs the process manager directly without SCM,
/// useful for interactive debugging.
fn run_console_fallback() -> Result<i32> {
    crate::run_with_host(&mut ConsoleFallbackHost)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Runs `hold_exit_gate` on a fake clock. `stop_at` is when a stop request arrives, if any.
    /// Returns how long the gate held the service.
    fn exit_gate_hold(started_at: Duration, stop_at: Option<Duration>) -> Duration {
        let now = std::cell::Cell::new(started_at);
        hold_exit_gate(
            || now.get(),
            || stop_at.is_some_and(|t| now.get() >= t),
            |d| now.set(now.get() + d),
        );
        now.get() - started_at
    }

    #[test]
    fn the_exit_gate_holds_a_quick_self_exit_until_exit_gate() {
        assert_eq!(
            exit_gate_hold(Duration::from_secs(1), None),
            Duration::from_secs(4)
        );
    }

    #[test]
    fn the_exit_gate_does_not_hold_a_service_running_longer_than_exit_gate() {
        assert_eq!(exit_gate_hold(Duration::from_secs(6), None), Duration::ZERO);
    }

    #[test]
    fn the_exit_gate_does_not_hold_a_requested_stop() {
        assert_eq!(
            exit_gate_hold(Duration::ZERO, Some(Duration::ZERO)),
            Duration::ZERO
        );
    }

    #[test]
    fn the_exit_gate_ends_early_when_a_stop_arrives_while_it_waits() {
        let held = exit_gate_hold(Duration::ZERO, Some(Duration::from_secs(2)));
        assert!(
            held >= Duration::from_secs(2) && held < Duration::from_secs(2) + EXIT_GATE_POLL * 2,
            "held {held:?}"
        );
    }

    #[test]
    fn test_stopped_exit_codes_clean() {
        assert_eq!(stopped_exit_codes(0), (NO_ERROR, 0));
    }

    #[test]
    fn test_stopped_exit_codes_critical_child() {
        assert_eq!(stopped_exit_codes(42), (ERROR_SERVICE_SPECIFIC_ERROR, 42));
        assert_eq!(stopped_exit_codes(1), (ERROR_SERVICE_SPECIFIC_ERROR, 1));
    }

    /// Runs `finish_service` and returns its calls in order.
    fn finish_calls(result: Result<i32>) -> Vec<String> {
        let calls = std::cell::RefCell::new(Vec::new());
        finish_service(
            result,
            |msg| calls.borrow_mut().push(format!("event: {msg}")),
            |code| calls.borrow_mut().push(format!("stopped: {code}")),
        );
        calls.into_inner()
    }

    #[test]
    fn a_service_failure_is_reported_before_the_stopped_status() {
        let err = anyhow::anyhow!("access denied").context("failed to create tokio runtime");
        assert_eq!(
            finish_calls(Err(err)),
            [
                "event: dd-procmgrd: failed to create tokio runtime: access denied",
                "stopped: 1"
            ]
        );
    }

    #[test]
    fn a_service_exit_code_is_not_reported_as_a_failure() {
        assert_eq!(finish_calls(Ok(0)), ["stopped: 0"]);
        assert_eq!(finish_calls(Ok(42)), ["stopped: 42"]);
    }

    /// Whether `notify` holds a permit. Consumes it.
    fn is_notified(notify: &Notify) -> bool {
        use std::future::Future;
        use std::task::{Context, Poll, Waker};
        let mut notified = std::pin::pin!(notify.notified());
        notified
            .as_mut()
            .poll(&mut Context::from_waker(Waker::noop()))
            == Poll::Ready(())
    }

    unsafe extern "system" fn refuse_registration(
        _handler: Option<unsafe extern "system" fn(u32) -> i32>,
        _add: i32,
    ) -> i32 {
        0
    }

    static REGISTERED_HANDLER: std::sync::atomic::AtomicBool =
        std::sync::atomic::AtomicBool::new(false);
    static REGISTERED_ADD: std::sync::atomic::AtomicI32 = std::sync::atomic::AtomicI32::new(0);

    unsafe extern "system" fn accept_registration(
        handler: Option<unsafe extern "system" fn(u32) -> i32>,
        add: i32,
    ) -> i32 {
        use std::sync::atomic::Ordering;
        REGISTERED_HANDLER.store(handler.is_some(), Ordering::SeqCst);
        REGISTERED_ADD.store(add, Ordering::SeqCst);
        1
    }

    #[test]
    fn a_failed_console_handler_registration_is_an_error() {
        use std::sync::atomic::Ordering;
        let err = install_console_ctrl_handler(refuse_registration)
            .expect_err("console mode must not run without its Ctrl+C handler");
        assert!(
            format!("{err:#}").contains("failed to install the console control handler"),
            "{err:#}"
        );
        REGISTERED_HANDLER.store(false, Ordering::SeqCst);
        REGISTERED_ADD.store(0, Ordering::SeqCst);
        install_console_ctrl_handler(accept_registration).unwrap();
        assert!(REGISTERED_HANDLER.load(Ordering::SeqCst));
        assert_eq!(REGISTERED_ADD.load(Ordering::SeqCst), 1);
    }

    #[test]
    fn first_ctrl_c_is_taken_and_wakes_the_manager() {
        let notify = Notify::new();
        assert_eq!(console_ctrl_event(CTRL_C_EVENT, || true, &notify), 1);
        assert!(is_notified(&notify));
    }

    #[test]
    fn repeated_ctrl_c_is_left_to_the_default_handler() {
        let notify = Notify::new();
        assert_eq!(console_ctrl_event(CTRL_C_EVENT, || false, &notify), 0);
        assert!(!is_notified(&notify));
    }

    #[test]
    fn other_console_events_do_not_request_a_stop() {
        use windows_sys::Win32::System::Console::{CTRL_BREAK_EVENT, CTRL_CLOSE_EVENT};
        let notify = Notify::new();
        for event in [CTRL_BREAK_EVENT, CTRL_CLOSE_EVENT] {
            let taken = console_ctrl_event(event, || unreachable!("no stop request"), &notify);
            assert_eq!(taken, 0);
        }
        assert!(!is_notified(&notify));
    }
}
