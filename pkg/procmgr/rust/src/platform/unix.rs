// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

mod group;
mod reaper;
mod spawn;

use anyhow::{Context, Result};
use nix::sys::signal::{self, Signal};
use nix::unistd::Pid;
use std::os::unix::process::ExitStatusExt;
use std::path::PathBuf;

pub(crate) use group::{GroupLedger, remaining_process_groups};
pub use reaper::{Reaper, start as start_reaper};
pub(crate) use reaper::{SupervisedPid, spawn_registered};

/// Place the child in its own process group so signals don't propagate
/// to the daemon itself and SIGTERM can target all descendants.
pub fn setup_process_group(cmd: &mut tokio::process::Command) {
    cmd.process_group(0);
}

/// Clears `O_NONBLOCK` so reads and writes on the handle block normally. Used after a nonblocking
/// open once the file type has been checked (regular files or character devices).
pub(crate) fn clear_nonblock(file: &std::fs::File) -> std::io::Result<()> {
    use std::os::unix::io::AsRawFd;
    let fd = file.as_raw_fd();
    // SAFETY: `fd` belongs to `file`, which outlives both calls.
    let flags = unsafe { nix::libc::fcntl(fd, nix::libc::F_GETFL) };
    if flags < 0 {
        return Err(std::io::Error::last_os_error());
    }
    // SAFETY: as above.
    if unsafe { nix::libc::fcntl(fd, nix::libc::F_SETFL, flags & !nix::libc::O_NONBLOCK) } < 0 {
        return Err(std::io::Error::last_os_error());
    }
    Ok(())
}

/// Negate a PID to produce the process group ID for `kill(2)`.
/// Sending a signal to `-pgid` targets every process in the group.
pub(crate) fn process_group_id(pid: u32) -> Result<Pid> {
    // PID 0 and PID 1 would make `kill` target our own group or every process we may signal.
    anyhow::ensure!(pid > 1, "refusing process group for PID {pid}");
    let raw = i32::try_from(pid).context("PID overflows i32")?;
    Ok(Pid::from_raw(-raw))
}

/// Send SIGTERM to the entire process group (graceful stop).
pub fn send_graceful_stop(pid: u32) -> Result<()> {
    signal::kill(process_group_id(pid)?, Signal::SIGTERM)
        .with_context(|| format!("failed to send SIGTERM to pgid {pid}"))?;
    Ok(())
}

/// Send SIGKILL to the entire process group (force kill).
pub fn send_force_kill(pid: u32) -> Result<()> {
    signal::kill(process_group_id(pid)?, Signal::SIGKILL)
        .with_context(|| format!("failed to send SIGKILL to pgid {pid}"))?;
    Ok(())
}

/// Extract the signal number from an exit status, if the process was
/// terminated by a signal.
pub fn last_signal(status: &std::process::ExitStatus) -> Option<i32> {
    status.signal()
}

/// Whether the process died without returning a value.
///
/// Killed by a signal means no exit code was ever produced, which is the
/// definition exactly. An external SIGTERM therefore counts as a crash even
/// though it is not a fault: the process still returned nothing, and procmgr's
/// own stops never reach here because `set_last_status` resolves
/// `stop_requested` first. The alternative, an allowlist of fault signals, has
/// to pick a side for SIGKILL, which is the OOM-killer case we specifically
/// want reported as a crash.
pub fn is_crash_exit(status: &std::process::ExitStatus) -> bool {
    status.signal().is_some()
}

pub fn default_config_dir() -> PathBuf {
    PathBuf::from("/opt/datadog-agent/processes.d")
}

/// Fleet policies directory to fall back on when no config source names one.
///
/// Unix has no equivalent of the Windows registry hint, so config gates rely on
/// `DD_FLEET_POLICIES_DIR` or `fleet_policies_dir` in the gated file.
pub fn fleet_policies_dir_fallback() -> Option<PathBuf> {
    None
}

/// Per-service environment overrides, which only the Windows SCM provides.
pub fn agent_service_env_var(_name: &str) -> Option<String> {
    None
}

pub fn stdout_inheritable() -> bool {
    true
}

pub fn stderr_inheritable() -> bool {
    true
}

struct UnixHost;

impl crate::DaemonHost for UnixHost {
    fn log_file(&self) -> Option<PathBuf> {
        crate::logging::default_log_file()
    }

    fn startup_message(&self) -> &'static str {
        "dd-procmgrd starting"
    }
}

/// Unix daemon entry point: installs early stop handlers before any startup work, then runs the
/// process manager via the shared host lifecycle.
pub(crate) fn run_daemon() -> Result<i32> {
    // Must run first, so a SIGTERM after the entrypoint's exec is recorded, not lost.
    install_early_stop_handler();
    crate::run_with_host(&mut UnixHost)
}

/// Installs SIGTERM and SIGINT handlers that only record the stop request. Called first by
/// `run_daemon` (so `dd_procmgrd::run()` must remain the first action in `main`). As PID 1 an
/// unhandled SIGTERM is discarded, and tokio chains to this handler.
pub fn install_early_stop_handler() {
    extern "C" fn on_stop(signal: nix::libc::c_int) {
        crate::stop::request_stop(signal);
    }
    let action = nix::sys::signal::SigAction::new(
        nix::sys::signal::SigHandler::Handler(on_stop),
        nix::sys::signal::SaFlags::SA_RESTART,
        nix::sys::signal::SigSet::empty(),
    );
    for sig in [Signal::SIGTERM, Signal::SIGINT] {
        // SAFETY: the handler only performs lock-free atomic operations, which are async-signal-safe.
        if let Err(err) = unsafe { nix::sys::signal::sigaction(sig, &action) } {
            // The logger is not set up yet this early.
            eprintln!("dd-procmgrd: failed to install early {sig} handler: {err}");
        }
    }
}

/// Waits for SIGTERM or SIGINT. Handlers install on this call, not on the first poll. Call it
/// inside the tokio runtime. A stop recorded before this call resolves the future on the watcher
/// task, so a caller that polls once must also check the stop flag.
pub fn shutdown_signal() -> impl std::future::Future<Output = ()> {
    use tokio::signal::unix::{SignalKind, signal};
    let mut sigterm = signal(SignalKind::terminate()).expect("failed to register SIGTERM handler");
    let mut sigint = signal(SignalKind::interrupt()).expect("failed to register SIGINT handler");
    // On a multi-thread runtime the watcher can log while the main thread is blocked.
    let (mut done_tx, done_rx) = tokio::sync::oneshot::channel::<()>();
    tokio::spawn(async move {
        let name = match crate::stop::recorded_stop() {
            // A stop recorded before shutdown_signal registers the streams never reaches them.
            Some(name) => name,
            None => {
                let by_stream = tokio::select! {
                    biased;
                    _ = sigterm.recv() => "SIGTERM",
                    _ = sigint.recv() => "SIGINT",
                    // The returned future was dropped. Nobody waits for this signal.
                    _ = done_tx.closed() => return,
                };
                // The early handler records the first signal, which can differ from the stream that won.
                crate::stop::recorded_stop().unwrap_or(by_stream)
            }
        };
        crate::stop::log_received(name);
        let _ = done_tx.send(());
    });
    async move {
        let _ = done_rx.await;
    }
}

pub(crate) fn intended_spawn_user(
    _process_name: &str,
    _profile: crate::spawn::SpawnProfile,
) -> String {
    match supervisor_user() {
        Ok(user) => user,
        Err(e) => {
            log::warn!("intended spawn user lookup failed: {e:#}");
            "unknown".to_string()
        }
    }
}

fn supervisor_user() -> Result<String> {
    passwd_name_for_uid(nix::unistd::Uid::effective())
}

fn passwd_name_for_uid(uid: nix::unistd::Uid) -> Result<String> {
    use nix::unistd::User;

    User::from_uid(uid)
        .context("getpwuid")?
        .map(|u| u.name)
        .context("no passwd entry for uid")
}

pub(crate) fn runtime_user_for_pid(pid: u32) -> Option<String> {
    match lookup_runtime_user(pid) {
        Ok(user) => Some(user),
        Err(e) => {
            log::debug!("[pid={pid}] runtime user lookup failed: {e:#}");
            None
        }
    }
}

#[cfg(target_os = "linux")]
fn lookup_runtime_user(pid: u32) -> Result<String> {
    use nix::unistd::Uid;
    use std::fs::File;
    use std::io::BufReader;

    let status_path = format!("/proc/{pid}/status");
    let file = File::open(&status_path).context("open process status")?;
    let uid = parse_effective_uid(BufReader::new(file)).context("parse process uid")?;
    passwd_name_for_uid(Uid::from_raw(uid))
}

#[cfg(target_os = "linux")]
fn parse_effective_uid<R: std::io::BufRead>(reader: R) -> Result<u32> {
    for line in reader.lines() {
        let line = line?;
        if let Some(rest) = line.strip_prefix("Uid:") {
            let effective = rest
                .split_whitespace()
                .nth(1)
                .context("parse effective uid from Uid line")?;
            return effective.parse().context("parse uid");
        }
    }
    anyhow::bail!("Uid not found in process status")
}

#[cfg(target_os = "macos")]
fn lookup_runtime_user(pid: u32) -> Result<String> {
    use libc::{PROC_PIDTBSDINFO, c_int, proc_bsdinfo, proc_pidinfo};
    use nix::unistd::Uid;

    let mut info = unsafe { std::mem::zeroed::<proc_bsdinfo>() };
    let size = std::mem::size_of::<proc_bsdinfo>() as c_int;
    let result = unsafe {
        proc_pidinfo(
            pid as c_int,
            PROC_PIDTBSDINFO,
            0,
            (&raw mut info).cast(),
            size,
        )
    };
    if result != size {
        anyhow::bail!("proc_pidinfo: {}", std::io::Error::last_os_error());
    }

    passwd_name_for_uid(Uid::from_raw(info.pbi_uid))
}

#[cfg(not(any(target_os = "linux", target_os = "macos")))]
fn lookup_runtime_user(_pid: u32) -> Result<String> {
    anyhow::bail!("runtime user lookup is not supported on this platform")
}

#[cfg(test)]
#[cfg(target_os = "linux")]
mod runtime_user_tests {
    use super::parse_effective_uid;
    use std::io::Cursor;

    #[test]
    fn parse_effective_uid_reads_second_field() {
        let status = "Name:\tsleep\nUid:\t1000\t0\t0\t0\n";
        let reader = Cursor::new(status.as_bytes());
        assert_eq!(parse_effective_uid(reader).expect("effective uid"), 0);
    }
}

#[cfg(test)]
mod process_group_id_tests {
    use super::*;

    /// PIDs 0 and 1 would name our own group or every process we may signal, so they never become
    /// a group ID.
    #[test]
    fn process_group_id_refuses_pids_that_name_many_processes() {
        assert!(process_group_id(0).is_err());
        assert!(process_group_id(1).is_err());
        assert_eq!(process_group_id(2).unwrap(), Pid::from_raw(-2));
    }
}

#[cfg(test)]
mod intended_spawn_user_tests {
    use super::*;
    use crate::spawn::SpawnProfile;

    #[test]
    fn agent_profile_uses_supervisor_user() {
        let expected = supervisor_user().expect("current user");
        assert_eq!(
            intended_spawn_user("datadog-agent-trace", SpawnProfile::Agent),
            expected
        );
    }
}
