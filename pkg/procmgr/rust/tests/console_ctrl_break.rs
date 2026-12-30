// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! A console Ctrl+Break must stop the real daemon cleanly on Windows.
//!
//! The daemon manages no process here: starting one needs the account of an installed Agent. So
//! this covers the handler registration, the event delivery and the exit code, not child teardown.

#![cfg(windows)]

use std::io::{BufRead, BufReader, Read};
use std::os::windows::process::CommandExt as _;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::mpsc::{Receiver, RecvTimeoutError, Sender, channel};
use std::time::{Duration, Instant};

use windows_sys::Win32::Foundation::{ERROR_ACCESS_DENIED, ERROR_SEM_TIMEOUT, GetLastError};
use windows_sys::Win32::System::Console::{
    AllocConsole, CTRL_BREAK_EVENT, GenerateConsoleCtrlEvent, GetConsoleCP,
};
use windows_sys::Win32::System::Pipes::{NMPWAIT_NOWAIT, WaitNamedPipeW};
use windows_sys::Win32::System::Threading::CREATE_NEW_PROCESS_GROUP;

/// Logged once the config directory is read, which is after the console handler is installed.
/// When no Agent is installed, the test's `DD_LOG_LEVEL=info` applies and this line is emitted.
/// When an Agent is installed, its service environment can suppress info logs, in which case the
/// daemon's control pipe (`DD_PM_SOCKET_PATH`, also created after the console handler is
/// installed) signals readiness instead. The pipe needs the installed Agent's user to resolve, so
/// a partly removed Agent that suppresses info logs still times out.
const READY_LOG: &str = "loaded 0 process config(s)";
/// Without an installed Agent, the daemon retries an account lookup for about two seconds, and a
/// stop waits for it.
const TIMEOUT: Duration = Duration::from_secs(30);
const POLL_INTERVAL: Duration = Duration::from_millis(50);

/// Kills the daemon if the test fails before it exits.
struct Daemon(Child);

impl Drop for Daemon {
    fn drop(&mut self) {
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

/// The daemon executable. Bazel passes a runfile path, and Windows cannot execute a runfile in
/// place, so it is copied into `dir`. Cargo passes an absolute path.
fn daemon_exe(dir: &Path) -> PathBuf {
    let bin =
        std::env::var("CARGO_BIN_EXE_dd-procmgrd").expect("CARGO_BIN_EXE_dd-procmgrd not set");
    if Path::new(&bin).is_absolute() {
        return bin.into();
    }
    let runfile = runfiles::Runfiles::create()
        .expect("runfiles")
        .rlocation_from(&bin, option_env!("REPOSITORY_NAME").unwrap_or(""))
        .unwrap_or_else(|| panic!("no runfile for {bin:?}"));
    let exe = dir.join("dd-procmgrd.exe");
    std::fs::copy(&runfile, &exe)
        .unwrap_or_else(|e| panic!("failed to copy {}: {e}", runfile.display()));
    exe
}

fn forward_lines(output: impl Read + Send + 'static, lines: Sender<String>) {
    std::thread::spawn(move || {
        for line in BufReader::new(output).lines().map_while(Result::ok) {
            let _ = lines.send(line);
        }
    });
}

/// Returns whether the daemon's named pipe has been created.
fn pipe_exists(pipe_path: &str) -> bool {
    let wide: Vec<u16> = pipe_path.encode_utf16().chain(std::iter::once(0)).collect();
    // NMPWAIT_NOWAIT probes without waiting. 0 would use the pipe's default timeout instead.
    // SAFETY: `wide` is NUL-terminated for the duration of the call.
    if unsafe { WaitNamedPipeW(wide.as_ptr(), NMPWAIT_NOWAIT) } != 0 {
        return true;
    }
    // SAFETY: reads the calling thread's last Win32 error code.
    let err = unsafe { GetLastError() };
    // ERROR_SEM_TIMEOUT: the pipe exists but no instance was free in time.
    matches!(err, ERROR_ACCESS_DENIED | ERROR_SEM_TIMEOUT)
}

/// Waits until either `READY_LOG` appears or the daemon's control pipe exists, or until the
/// daemon closes its output. Returns whether readiness was observed.
fn wait_until_ready(lines: &Receiver<String>, seen: &mut Vec<String>, pipe_path: &str) -> bool {
    let deadline = Instant::now() + TIMEOUT;
    loop {
        if pipe_exists(pipe_path) {
            return true;
        }
        let remaining = deadline.saturating_duration_since(Instant::now());
        if remaining.is_zero() {
            panic!(
                "timed out waiting for {READY_LOG:?} or pipe {pipe_path:?}\n{}",
                seen.join("\n")
            );
        }
        match lines.recv_timeout(POLL_INTERVAL.min(remaining)) {
            Ok(line) => {
                let found = line.contains(READY_LOG);
                seen.push(line);
                if found {
                    return true;
                }
            }
            Err(RecvTimeoutError::Disconnected) => return false,
            Err(RecvTimeoutError::Timeout) => {}
        }
    }
}

/// Collects remaining output into `seen` until the daemon closes its output.
fn drain_until_eof(lines: &Receiver<String>, seen: &mut Vec<String>) {
    let deadline = Instant::now() + TIMEOUT;
    loop {
        match lines.recv_timeout(deadline.saturating_duration_since(Instant::now())) {
            Ok(line) => seen.push(line),
            Err(RecvTimeoutError::Disconnected) => return,
            Err(RecvTimeoutError::Timeout) => {
                panic!("timed out: the daemon did not exit\n{}", seen.join("\n"));
            }
        }
    }
}

#[test]
fn ctrl_break_stops_the_daemon_cleanly() {
    // A console event only reaches processes that share the sender's console.
    // SAFETY: neither call takes a pointer.
    unsafe {
        if GetConsoleCP() == 0 {
            assert_ne!(
                AllocConsole(),
                0,
                "AllocConsole failed: {}",
                std::io::Error::last_os_error()
            );
        }
    }

    let dir = tempfile::tempdir().expect("temp dir");
    let config_dir = dir.path().join("processes.d");
    let fleet_dir = dir.path().join("fleet");
    std::fs::create_dir(&config_dir).expect("config dir");
    std::fs::create_dir(&fleet_dir).expect("fleet dir");

    let pipe_path = format!(r"\\.\pipe\dd-procmgrd-ctrl-break-{}", std::process::id());
    let mut daemon = Daemon(
        Command::new(daemon_exe(dir.path()))
            .env("DD_PM_CONFIG_DIR", &config_dir)
            .env("DD_PM_SOCKET_PATH", &pipe_path)
            .env("DD_FLEET_POLICIES_DIR", &fleet_dir)
            .env("DD_LOG_LEVEL", "info")
            .env_remove("DD_PM_CLEANUP_DIR")
            .env_remove("DD_PM_CLEANUP_TOKEN")
            // Its own group, so the event does not reach this test.
            .creation_flags(CREATE_NEW_PROCESS_GROUP)
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .expect("start dd-procmgrd"),
    );
    let (sender, lines) = channel();
    forward_lines(daemon.0.stdout.take().expect("stdout"), sender.clone());
    forward_lines(daemon.0.stderr.take().expect("stderr"), sender);

    let mut seen = Vec::new();
    assert!(
        wait_until_ready(&lines, &mut seen, &pipe_path),
        "the daemon ended before it was ready:\n{}",
        seen.join("\n")
    );
    let early_exit = daemon.0.try_wait().expect("daemon status");
    assert!(
        early_exit.is_none(),
        "the daemon ended before Ctrl+Break: {early_exit:?}"
    );

    // SAFETY: takes no pointer. The group ID is the PID of a child that has not been waited on.
    let sent = unsafe { GenerateConsoleCtrlEvent(CTRL_BREAK_EVENT, daemon.0.id()) };
    assert_ne!(
        sent,
        0,
        "failed to send Ctrl+Break: {}",
        std::io::Error::last_os_error()
    );

    // The output closes when the daemon exits.
    drain_until_eof(&lines, &mut seen);
    let status = daemon.0.wait().expect("daemon exit status");
    assert_eq!(
        status.code(),
        Some(0),
        "Ctrl+Break should stop the daemon cleanly, got {status}:\n{}",
        seen.join("\n")
    );
}
