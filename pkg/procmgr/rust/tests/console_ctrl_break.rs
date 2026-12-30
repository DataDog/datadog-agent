// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! A console Ctrl+Break must stop the real daemon cleanly on Windows.
//!
//! The daemon manages no process here: starting one needs the account of an installed Agent. So
//! this covers the handler registration, the event delivery and the exit code, not child teardown.
//!
//! Ctrl+Break usually arrives while the daemon is still starting.
//! `service::tests::ctrl_break_stops_a_managed_process_cleanly` covers a stop after a process has
//! started.

#![cfg(windows)]

use std::io::{BufRead, BufReader, Read};
use std::os::windows::process::CommandExt as _;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::mpsc::{Receiver, RecvTimeoutError, Sender, channel};
use std::time::{Duration, Instant};

use windows_sys::Win32::System::Console::{
    AllocConsole, CTRL_BREAK_EVENT, GenerateConsoleCtrlEvent, GetConsoleCP,
};
use windows_sys::Win32::System::Threading::CREATE_NEW_PROCESS_GROUP;

/// Printed to stderr once the console handler is installed, whatever the log level. The daemon may
/// still be starting, so Ctrl+Break can arrive before it is fully up. It must exit cleanly then too.
const READY_LINE: &str = "Press Ctrl+C or Ctrl+Break to stop";
/// Without an installed Agent, the daemon retries an account lookup for about two seconds. A stop
/// that arrives after the lookup starts waits for it.
const TIMEOUT: Duration = Duration::from_secs(30);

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

/// Collects output into `seen` until a line contains `pattern`, or until the daemon closes its
/// output. Returns whether the pattern was found.
fn read_until(lines: &Receiver<String>, seen: &mut Vec<String>, pattern: Option<&str>) -> bool {
    let deadline = Instant::now() + TIMEOUT;
    loop {
        match lines.recv_timeout(deadline.saturating_duration_since(Instant::now())) {
            Ok(line) => {
                let found = pattern.is_some_and(|p| line.contains(p));
                seen.push(line);
                if found {
                    return true;
                }
            }
            Err(RecvTimeoutError::Disconnected) => return false,
            Err(RecvTimeoutError::Timeout) => {
                let problem = match pattern {
                    Some(p) => format!("no {p:?} line"),
                    None => "the daemon did not exit".to_string(),
                };
                panic!("timed out: {problem}\n{}", seen.join("\n"))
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

    let mut daemon = Daemon(
        Command::new(daemon_exe(dir.path()))
            .env("DD_PM_CONFIG_DIR", &config_dir)
            .env(
                "DD_PM_SOCKET_PATH",
                format!(r"\\.\pipe\dd-procmgrd-ctrl-break-{}", std::process::id()),
            )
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
        read_until(&lines, &mut seen, Some(READY_LINE)),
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
    read_until(&lines, &mut seen, None);
    let status = daemon.0.wait().expect("daemon exit status");
    assert_eq!(
        status.code(),
        Some(0),
        "Ctrl+Break should stop the daemon cleanly, got {status}:\n{}",
        seen.join("\n")
    );
}
