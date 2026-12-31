// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Cross-platform command helpers for unit and integration tests.
//!
//! Every test that spawns a child process should use these helpers instead of
//! hard-coding `/bin/sh`, `/bin/true`, etc., so the same test source compiles
//! (and, where possible, runs) on both Unix and Windows.

/// Command that succeeds immediately (exit 0).
#[cfg(unix)]
pub fn true_cmd() -> (&'static str, Vec<String>) {
    ("/usr/bin/true", vec![])
}

/// Command that succeeds immediately (exit 0).
#[cfg(windows)]
pub fn true_cmd() -> (&'static str, Vec<String>) {
    ("cmd.exe", vec!["/C".into(), "exit 0".into()])
}

/// Command that fails immediately (exit 1).
#[cfg(unix)]
pub fn false_cmd() -> (&'static str, Vec<String>) {
    ("/usr/bin/false", vec![])
}

/// Command that fails immediately (exit 1).
#[cfg(windows)]
pub fn false_cmd() -> (&'static str, Vec<String>) {
    ("cmd.exe", vec!["/C".into(), "exit 1".into()])
}

/// Command + args for sleeping `secs` seconds.
#[cfg(unix)]
pub fn sleep_cmd(secs: u32) -> (&'static str, Vec<String>) {
    ("/bin/sleep", vec![secs.to_string()])
}

/// Command + args for sleeping `secs` seconds.
/// Uses `ping -n` instead of `timeout` because `timeout.exe` is absent in
/// minimal Windows CI containers.
#[cfg(windows)]
pub fn sleep_cmd(secs: u32) -> (&'static str, Vec<String>) {
    (
        "ping.exe",
        vec!["-n".into(), (secs + 1).to_string(), "127.0.0.1".into()],
    )
}

/// Shell command + flag for running an inline script.
/// Usage: `let (sh, flag) = shell_cmd(); Command::new(sh).args([flag, "exit 42"])`
#[cfg(unix)]
pub fn shell_cmd() -> (&'static str, &'static str) {
    ("/bin/sh", "-c")
}

/// Shell command + flag for running an inline script.
#[cfg(windows)]
pub fn shell_cmd() -> (&'static str, &'static str) {
    ("cmd.exe", "/C")
}

#[cfg(unix)]
pub fn make_fifo(path: &std::path::Path) {
    use std::os::unix::ffi::OsStrExt;
    let c_path = std::ffi::CString::new(path.as_os_str().as_bytes()).unwrap();
    // SAFETY: `c_path` is a NUL-terminated path and outlives the call.
    let rc = unsafe { nix::libc::mkfifo(c_path.as_ptr(), 0o600) };
    assert_eq!(
        rc,
        0,
        "mkfifo {}: {}",
        path.display(),
        std::io::Error::last_os_error()
    );
}

/// Build an `ExitStatus` with the given exit code.
pub fn exit_status(code: i32) -> std::process::ExitStatus {
    let (sh, flag) = shell_cmd();
    std::process::Command::new(sh)
        .args([flag, &format!("exit {code}")])
        .status()
        .unwrap()
}

/// Build an `ExitStatus` for a process killed by `signal`.
///
/// The raw wait status of a signal death is the signal number in the low bits on Linux and macOS,
/// which is what makes `ExitStatus::signal()` report it and `code()` report
/// nothing.
#[cfg(unix)]
pub fn signal_exit_status(signal: i32) -> std::process::ExitStatus {
    use std::os::unix::process::ExitStatusExt;
    // AIX kernel writes the signal in bits 16-23 and in the low byte.
    #[cfg(target_os = "aix")]
    let raw = (signal << 16) | signal;
    #[cfg(not(target_os = "aix"))]
    let raw = signal;
    std::process::ExitStatus::from_raw(raw)
}

/// Build an `ExitStatus` for a process that died without returning a value:
/// SIGSEGV on Unix, an access violation on Windows. Same fault, and the two
/// platforms report it in the only shape each one has.
#[cfg(unix)]
pub fn crash_exit_status() -> std::process::ExitStatus {
    signal_exit_status(nix::sys::signal::Signal::SIGSEGV as i32)
}

/// See the Unix twin above.
#[cfg(windows)]
pub fn crash_exit_status() -> std::process::ExitStatus {
    use std::os::windows::process::ExitStatusExt;
    const STATUS_ACCESS_VIOLATION: u32 = 0xC000_0005;
    std::process::ExitStatus::from_raw(STATUS_ACCESS_VIOLATION)
}

/// YAML config snippet for a process that sleeps for a long time.
#[cfg(unix)]
pub fn sleep_config_yaml() -> &'static str {
    "command: /bin/sleep\nargs:\n  - '300'\n"
}

/// YAML config snippet for a process that sleeps for a long time.
/// Uses `ping -n` instead of `timeout` because `timeout.exe` is absent in
/// minimal Windows CI containers.
#[cfg(windows)]
pub fn sleep_config_yaml() -> &'static str {
    "command: ping.exe\nargs:\n  - '-n'\n  - '301'\n  - '127.0.0.1'\n"
}

/// YAML for a process that exits successfully and never restarts.
#[cfg(unix)]
pub fn true_config_yaml() -> &'static str {
    "command: /usr/bin/true\nrestart: never\n"
}

/// YAML for a process that exits successfully and never restarts.
#[cfg(windows)]
pub fn true_config_yaml() -> &'static str {
    "command: cmd.exe\nargs:\n  - '/C'\n  - 'exit 0'\nrestart: never\n"
}

/// YAML for a process that exits with failure and never restarts.
#[cfg(unix)]
pub fn false_config_yaml() -> &'static str {
    "command: /usr/bin/false\nrestart: never\n"
}

/// YAML for a process that exits with failure and never restarts.
#[cfg(windows)]
pub fn false_config_yaml() -> &'static str {
    "command: cmd.exe\nargs:\n  - '/C'\n  - 'exit 1'\nrestart: never\n"
}

/// Command that ignores graceful-stop and sleeps forever.
/// Used to test forced-kill (SIGKILL / TerminateProcess) on timeout.
///
/// The loop ensures that even though `sleep` (a child) is killed by SIGTERM,
/// the shell (which traps SIGTERM) restarts it, keeping the process alive
/// until SIGKILL arrives.
#[cfg(unix)]
pub fn trap_term_sleep() -> (&'static str, Vec<String>) {
    (
        "/bin/sh",
        vec![
            "-c".into(),
            "trap '' TERM; while true; do sleep 60; done".into(),
        ],
    )
}

/// [`trap_term_sleep`] that creates `ready` once SIGTERM is trapped, for tests
/// that must not signal it before then: until the trap is in place, SIGTERM
/// kills the shell like any other process.
#[cfg(unix)]
pub fn trap_term_sleep_ready(ready: &std::path::Path) -> (&'static str, Vec<String>) {
    (
        "/bin/sh",
        vec![
            "-c".into(),
            format!(
                "trap '' TERM; : > '{}'; while true; do sleep 60; done",
                ready.display()
            ),
        ],
    )
}

/// Polls until `path` exists, failing after `deadline`.
#[cfg(unix)]
pub async fn wait_for_file(path: &std::path::Path, deadline: std::time::Duration) {
    let started = std::time::Instant::now();
    while !path.exists() {
        assert!(
            started.elapsed() < deadline,
            "{} did not appear within {deadline:?}",
            path.display()
        );
        tokio::time::sleep(std::time::Duration::from_millis(10)).await;
    }
}

/// Command that ignores graceful-stop and sleeps forever.
/// Used to test forced-kill (TerminateProcess) on timeout.
///
/// Long-running child that ignores graceful stop on Windows.
///
/// Uses `ping` (same as other sleep helpers): it ignores CTRL_BREAK_EVENT, so
/// `wait_for_stop` must escalate to TerminateProcess. Avoids `powershell.exe`,
/// which is not always on PATH in minimal CI containers.
#[cfg(windows)]
pub fn trap_term_sleep() -> (&'static str, Vec<String>) {
    sleep_cmd(60)
}

/// Shell command that exits with the value of the given environment variable.
#[cfg(unix)]
pub fn exit_env_cmd(var: &str) -> (&'static str, Vec<String>) {
    let (sh, flag) = shell_cmd();
    (sh, vec![flag.to_string(), format!("exit ${var}")])
}

/// Shell command that exits with the value of the given environment variable.
#[cfg(windows)]
pub fn exit_env_cmd(var: &str) -> (&'static str, Vec<String>) {
    let (sh, flag) = shell_cmd();
    (sh, vec![flag.to_string(), format!("exit %{var}%")])
}

/// Shell command that exits with the given code.
pub fn exit_cmd(code: i32) -> (&'static str, Vec<String>) {
    let (sh, flag) = shell_cmd();
    (sh, vec![flag.to_string(), format!("exit {code}")])
}

// ---------------------------------------------------------------------------
// YAML config builders
// ---------------------------------------------------------------------------

/// Build a YAML config from a command, args, and extra options.
pub fn cmd_yaml(cmd: &str, args: &[String], extra: &str) -> String {
    let mut yaml = format!("command: {cmd}\n");
    if !args.is_empty() {
        yaml.push_str("args:\n");
        for arg in args {
            yaml.push_str(&format!("  - '{}'\n", arg));
        }
    }
    yaml.push_str(extra);
    yaml
}

/// Sleep config with extra options appended.
pub fn sleep_config_with(extra: &str) -> String {
    let (cmd, args) = sleep_cmd(300);
    cmd_yaml(cmd, &args, extra)
}

/// True-command config with extra options (NO default restart policy).
pub fn true_config_with(extra: &str) -> String {
    let (cmd, args) = true_cmd();
    cmd_yaml(cmd, &args, extra)
}

/// False-command config with extra options (NO default restart policy).
pub fn false_config_with(extra: &str) -> String {
    let (cmd, args) = false_cmd();
    cmd_yaml(cmd, &args, extra)
}

/// The args for the platform's sleep command as a JSON value (for assertions).
pub fn sleep_args_json() -> serde_json::Value {
    let (_, args) = sleep_cmd(300);
    serde_json::json!(args)
}

/// The args for the platform's sleep command joined for display (for assertions).
pub fn sleep_args_display() -> String {
    let (_, args) = sleep_cmd(300);
    args.join(" ")
}

/// Cross-platform temp directory path string.
pub fn temp_dir_str() -> String {
    std::env::temp_dir().display().to_string()
}

// ---------------------------------------------------------------------------
// Misc
// ---------------------------------------------------------------------------

pub fn python_exe() -> String {
    if let Ok(python) = std::env::var("PYTHON")
        && !python.is_empty()
    {
        return python;
    }
    #[cfg(unix)]
    {
        "python3".to_string()
    }
    #[cfg(windows)]
    {
        "python.exe".to_string()
    }
}

/// Fixed UUID for deterministic tests.
pub fn test_uuid() -> String {
    "00000000-0000-0000-0000-000000000000".to_string()
}

/// Best-effort teardown: force-kill a process group so tests don't leak children.
pub fn cleanup_process(pid: u32) {
    let _ = crate::platform::send_force_kill(pid);
}

/// Check if a PID is still alive.
#[cfg(unix)]
pub fn pid_is_alive(pid: u32) -> bool {
    use nix::sys::signal::kill;
    use nix::unistd::Pid;
    kill(Pid::from_raw(pid as i32), None).is_ok()
}

/// Uses `WaitForSingleObject` with a zero timeout instead of `GetExitCodeProcess`
/// to avoid false positives when a process exits with code 259 (`STILL_ACTIVE`).
#[cfg(windows)]
pub fn pid_is_alive(pid: u32) -> bool {
    use windows_sys::Win32::Foundation::CloseHandle;
    use windows_sys::Win32::System::Threading::{
        OpenProcess, PROCESS_SYNCHRONIZE, WaitForSingleObject,
    };
    const WAIT_TIMEOUT: u32 = 258;
    unsafe {
        let handle = OpenProcess(PROCESS_SYNCHRONIZE, 0, pid);
        if handle.is_null() {
            return false;
        }
        let ret = WaitForSingleObject(handle, 0);
        CloseHandle(handle);
        ret == WAIT_TIMEOUT
    }
}

/// Wait until a PID is no longer alive, or timeout.
pub fn wait_for_pid_gone(pid: u32, timeout: std::time::Duration) -> bool {
    let deadline = std::time::Instant::now() + timeout;
    while pid_is_alive(pid) {
        if std::time::Instant::now() >= deadline {
            return false;
        }
        std::thread::sleep(std::time::Duration::from_millis(50));
    }
    true
}

/// Sleep duration for long-running test children.
///
/// On Windows, tests use `ping -n` as a sleep substitute. This must stay well
/// above typical CI scheduling jitter: if ping exits naturally before
/// `request_stop`, `wait_for_stop` returns early and the process stays `Exited`
/// instead of `Stopped`. Stop tests still finish in ~`stop_timeout` (1s) via
/// force-kill, so a larger value here does not slow them down.
#[cfg(windows)]
pub const TEST_SLEEP_SECS: u32 = 30;

#[cfg(unix)]
pub const TEST_SLEEP_SECS: u32 = 60;

/// Alternate sleep duration for reload tests that need a different command line.
pub const ALT_TEST_SLEEP_SECS: u32 = TEST_SLEEP_SECS + 10;

/// Command for a long-running child that exits promptly on graceful stop
/// (SIGTERM on Unix, CTRL_BREAK on Windows).
#[cfg(unix)]
pub fn graceful_stop_cmd() -> (String, Vec<String>) {
    let (cmd, args) = sleep_cmd(TEST_SLEEP_SECS);
    (cmd.to_string(), args)
}

/// Windows Bazel runfiles expose file runfiles as directory junctions that
/// `CreateProcessW` cannot execute. Copy the resolved binary into `TEST_TMPDIR`
/// before spawning, matching the pattern in `comp/trace/config/impl/config_test.go`.
#[cfg(windows)]
fn materialize_windows_test_executable(src: &std::path::Path) -> std::path::PathBuf {
    if std::env::var("BAZEL_TEST").as_deref() != Ok("1") {
        return src.to_path_buf();
    }

    let dst_dir = std::env::var("TEST_TMPDIR")
        .map(std::path::PathBuf::from)
        .unwrap_or_else(|_| std::env::temp_dir());
    let dst = dst_dir.join("graceful-sleeper.exe");
    if dst.is_file() {
        return dst;
    }

    if !src.is_file() {
        panic!(
            "graceful-sleeper runfile resolved to a non-file path: {}",
            src.display()
        );
    }

    std::fs::copy(src, &dst).unwrap_or_else(|err| {
        panic!(
            "failed to copy graceful-sleeper from {} to {}: {}",
            src.display(),
            dst.display(),
            err
        );
    });
    dst
}

#[cfg(windows)]
pub(crate) fn graceful_sleeper_exe() -> String {
    static CACHED: std::sync::OnceLock<String> = std::sync::OnceLock::new();
    CACHED
        .get_or_init(|| {
            // BUILD.bazel passes $(rlocationpath :graceful-sleeper) here. A cargo
            // run has no runfiles tree, so it points at a built executable instead.
            let sleeper_bin = std::env::var("GRACEFUL_SLEEPER_BIN")
                .expect("GRACEFUL_SLEEPER_BIN is set by the Bazel test target");
            let sleeper_path = std::path::Path::new(&sleeper_bin);
            let resolved = if sleeper_path.is_absolute() && sleeper_path.is_file() {
                sleeper_path.to_path_buf()
            } else {
                let runfiles = runfiles::Runfiles::create()
                    .expect("graceful-sleeper is a runfile, so this test needs `bazel test`");
                // What `rlocation!` expands to. The macro reads REPOSITORY_NAME through
                // `env!`, which only Bazel sets, and that would stop the crate compiling
                // under cargo. An absent name means the main repo, which is what "" is.
                runfiles
                    .rlocation_from(&sleeper_bin, option_env!("REPOSITORY_NAME").unwrap_or(""))
                    .filter(|path| path.is_file())
                    .unwrap_or_else(|| {
                        panic!("no graceful-sleeper runfile for {sleeper_bin:?}");
                    })
            };
            materialize_windows_test_executable(&resolved)
                .to_string_lossy()
                .into_owned()
        })
        .clone()
}

#[cfg(windows)]
pub fn graceful_stop_cmd() -> (String, Vec<String>) {
    (graceful_sleeper_exe(), vec![])
}

/// Exit code of `graceful-sleeper` once its handler received CTRL_BREAK. Keep it equal to
/// `STOPPED_BY_CTRL_BREAK` in `src/test_bins/graceful_sleeper.rs`.
#[cfg(windows)]
const GRACEFUL_SLEEPER_STOPPED: i32 = 43;

/// True when CTRL_BREAK ended a `graceful-sleeper`. A CTRL_BREAK that beats its handler ends it
/// through the default handler. Code 0 does not count: closing a job may also give it.
#[cfg(windows)]
pub fn stopped_by_ctrl_break(exit_code: i32) -> bool {
    use windows_sys::Win32::Foundation::STATUS_CONTROL_C_EXIT;
    [GRACEFUL_SLEEPER_STOPPED, STATUS_CONTROL_C_EXIT].contains(&exit_code)
}

/// `ProcessConfig` for a child that exits on graceful stop without force-kill.
pub fn graceful_stop_test_config() -> crate::config::ProcessConfig {
    let (cmd, args) = graceful_stop_cmd();
    crate::config::ProcessConfig {
        command: cmd,
        args,
        stop_timeout: Some(5),
        stdout: "null".to_string(),
        stderr: "null".to_string(),
        ..Default::default()
    }
}

/// Uses a short `stop_timeout` on all platforms: Windows `ping` ignores graceful
/// stop, so `wait_for_stop` must escalate to force-kill quickly.
pub fn sleep_test_config(secs: u32) -> crate::config::ProcessConfig {
    let (cmd, args) = sleep_cmd(secs);
    crate::config::ProcessConfig {
        command: cmd.to_string(),
        args,
        stop_timeout: Some(1),
        stdout: "null".to_string(),
        stderr: "null".to_string(),
        ..Default::default()
    }
}

#[cfg(windows)]
pub fn privileged_process_agent_command_line() -> (String, Vec<String>) {
    let install_root = crate::platform::install_root_for_tests();
    let etc_root = crate::platform::program_data_root();
    let command = install_root
        .join(r"bin\agent\process-agent.exe")
        .to_string_lossy()
        .into_owned();
    let args = vec![
        "--cfgpath".to_string(),
        etc_root.join("datadog.yaml").to_string_lossy().into_owned(),
    ];
    (command, args)
}

#[cfg(windows)]
fn yaml_single_quoted(value: &str) -> String {
    format!("'{}'", value.replace('\'', "''"))
}

#[cfg(windows)]
pub fn privileged_process_agent_yaml(extra: &str) -> String {
    let (command, args) = privileged_process_agent_command_line();
    let mut yaml = format!("command: {}\n", yaml_single_quoted(&command));
    yaml.push_str("args:\n");
    for arg in &args {
        yaml.push_str(&format!("  - {}\n", yaml_single_quoted(arg)));
    }
    yaml.push_str("auto_start: true\n");
    yaml.push_str(extra);
    yaml
}

/// Build a `ProcessConfig` with null stdio, suitable for tests.
pub fn make_config(command: &str, args: Vec<String>) -> crate::config::ProcessConfig {
    crate::config::ProcessConfig {
        command: command.to_string(),
        args,
        stdout: "null".to_string(),
        stderr: "null".to_string(),
        ..Default::default()
    }
}

/// Sets variables in the supervisor's own environment for as long as the guard lives.
///
/// Only inheritance tests need this: the environment is process-global, so a
/// test that sets a variable and then panics would leak it into every test
/// running afterwards in the same binary. The lock keeps two such tests from
/// overlapping.
pub struct EnvGuard {
    restore: Vec<(String, Option<String>)>,
    _lock: tokio::sync::MutexGuard<'static, ()>,
}

impl EnvGuard {
    pub async fn set(vars: &[(&str, &str)]) -> Self {
        static LOCK: std::sync::LazyLock<tokio::sync::Mutex<()>> =
            std::sync::LazyLock::new(|| tokio::sync::Mutex::new(()));

        let lock = LOCK.lock().await;
        let restore = vars
            .iter()
            .map(|(name, _)| ((*name).to_string(), std::env::var(name).ok()))
            .collect();
        for (name, value) in vars {
            unsafe { std::env::set_var(name, value) };
        }
        Self {
            restore,
            _lock: lock,
        }
    }
}

impl Drop for EnvGuard {
    fn drop(&mut self) {
        for (name, previous) in &self.restore {
            match previous {
                Some(value) => unsafe { std::env::set_var(name, value) },
                None => unsafe { std::env::remove_var(name) },
            }
        }
    }
}

#[cfg(test)]
pub(crate) use captured_logs::capture_logs;

#[cfg(test)]
mod captured_logs {
    use std::cell::RefCell;
    use std::marker::PhantomData;
    use std::sync::OnceLock;

    thread_local! {
        /// Records logged on this thread while a [`CapturedLogs`] guard is alive.
        static CAPTURED: RefCell<Option<Vec<(log::Level, String)>>> = const { RefCell::new(None) };
    }

    struct CaptureLogger;

    impl log::Log for CaptureLogger {
        fn enabled(&self, _metadata: &log::Metadata) -> bool {
            CAPTURED.with(|captured| captured.borrow().is_some())
        }

        fn log(&self, record: &log::Record) {
            if !self.enabled(record.metadata()) {
                return;
            }
            let message = record.args().to_string();
            CAPTURED.with(|captured| {
                if let Some(records) = captured.borrow_mut().as_mut() {
                    records.push((record.level(), message));
                }
            });
        }

        fn flush(&self) {}
    }

    /// Records the log records this thread emits until it drops. Thread-local, so tests running
    /// beside this one do not add to it.
    #[must_use = "capturing stops when the guard drops"]
    pub(crate) struct CapturedLogs {
        previous: Option<Vec<(log::Level, String)>>,
        _not_send: PhantomData<*const ()>,
    }

    impl CapturedLogs {
        /// Messages logged at `level` so far, in order.
        pub(crate) fn at(&self, level: log::Level) -> Vec<String> {
            CAPTURED.with(|captured| {
                captured
                    .borrow()
                    .iter()
                    .flatten()
                    .filter(|(l, _)| *l == level)
                    .map(|(_, message)| message.clone())
                    .collect()
            })
        }
    }

    impl Drop for CapturedLogs {
        fn drop(&mut self) {
            let previous = self.previous.take();
            CAPTURED.with(|captured| *captured.borrow_mut() = previous);
        }
    }

    pub(crate) fn capture_logs() -> CapturedLogs {
        static INSTALLED: OnceLock<()> = OnceLock::new();
        INSTALLED.get_or_init(|| {
            log::set_logger(&CaptureLogger).expect("no other logger in the library tests");
            log::set_max_level(log::LevelFilter::Trace);
        });
        let previous = CAPTURED.with(|captured| captured.borrow_mut().replace(Vec::new()));
        CapturedLogs {
            previous,
            _not_send: PhantomData,
        }
    }
}
