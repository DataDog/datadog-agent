// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

mod agent_service_sid;
mod child_env;
mod console;
mod installer_lsa_password;
mod job_object;
mod local_account;
mod local_agent_account;
mod pipe_caller;
mod pipe_security;
mod process;
mod runtime_user;
mod secure_utf16;
mod service_account;
mod sid;
mod signaling_helper;
mod spawn;
mod token_identity;
mod wide;

use std::future::Future;
use std::path::PathBuf;
use std::sync::OnceLock;
use std::task::Poll;
use tokio::sync::Notify;

pub(crate) use spawn::user_profile::UserProfileGuard;
pub(crate) use spawn::{SpawnCredential, resolve_initial_spawn_identity};

pub use child_env::agent_service_env_var;
pub(crate) use child_env::{baseline_env_vars_for_spawn, merge_env_overrides};
#[cfg(test)]
pub(crate) use console::caller_console_state;
pub use console::{is_crash_exit, last_signal, send_force_kill};
pub use job_object::JobObject;
pub(crate) use pipe_caller::pipe_client_may_mutate;
pub(crate) use pipe_security::create_pipe_server;
pub(crate) use process::{
    ProcessWaitOutcome, WAIT_INFINITE, terminate_process, wait_for_process_exit_ms,
};
pub(crate) use runtime_user::runtime_user_for_pid;
#[cfg(test)]
pub(crate) use signaling_helper::Outcome as SignalOutcome;
pub use signaling_helper::dispatch_internal_console_signal;
pub(crate) use signaling_helper::{
    Delivery, SignalingHelper, send_graceful_stop, wait_for_graceful_stop,
};

/// Windows daemon entry point: handles the internal signaling-helper mode first (bypassing SCM),
/// then runs as an SCM service with interactive console fallback.
pub(crate) fn run_daemon() -> anyhow::Result<i32> {
    if let Some(code) = dispatch_internal_console_signal() {
        return Ok(code);
    }
    crate::service::run_as_service()
}

static SHUTDOWN_NOTIFY: OnceLock<Notify> = OnceLock::new();

pub fn shutdown_notify() -> &'static Notify {
    SHUTDOWN_NOTIFY.get_or_init(Notify::new)
}

#[must_use = "dropping the reaper stops it"]
pub struct Reaper;

pub fn start_reaper() -> Reaper {
    Reaper
}

/// Resolves on an SCM stop or console Ctrl+C or Ctrl+Break, or at once when the stop flag is already
/// set. Not tokio's `ctrl_c`, which a blocked fs call stalls. The handlers set the flag before they
/// notify, so the flag is checked on every poll.
pub async fn shutdown_signal() {
    let mut notified = std::pin::pin!(shutdown_notify().notified());
    std::future::poll_fn(|cx| {
        if crate::stop::is_requested() {
            return Poll::Ready(());
        }
        notified.as_mut().poll(cx)
    })
    .await;
    crate::stop::log_received("stop request");
}

pub(crate) fn open_datadog_agent_key() -> Option<windows_registry::Key> {
    use windows_registry::LOCAL_MACHINE;
    use windows_sys::Win32::System::Registry::KEY_WOW64_64KEY;

    LOCAL_MACHINE
        .options()
        .read()
        .access(KEY_WOW64_64KEY)
        .open(r"SOFTWARE\Datadog\Datadog Agent")
        .ok()
}

pub(crate) fn registry_nonempty_string(key: &windows_registry::Key, name: &str) -> Option<String> {
    let value: String = key.get_string(name).ok()?;
    if value.is_empty() { None } else { Some(value) }
}

pub fn program_data_root() -> PathBuf {
    open_datadog_agent_key()
        .and_then(|k| registry_nonempty_string(&k, "ConfigRoot"))
        .map(PathBuf::from)
        .unwrap_or_else(default_program_data_dir)
}

fn default_program_data_dir() -> PathBuf {
    let base = std::env::var("ProgramData").unwrap_or_else(|_| r"C:\ProgramData".to_string());
    PathBuf::from(base).join("Datadog")
}

fn install_root_from_registry() -> Option<PathBuf> {
    open_datadog_agent_key()
        .and_then(|k| registry_nonempty_string(&k, "InstallPath"))
        .map(PathBuf::from)
}

fn default_install_root() -> PathBuf {
    let program_files =
        std::env::var("ProgramFiles").unwrap_or_else(|_| r"C:\Program Files".to_string());
    PathBuf::from(program_files)
        .join("Datadog")
        .join("Datadog Agent")
}

fn install_root() -> PathBuf {
    install_root_from_registry().unwrap_or_else(default_install_root)
}

pub fn install_root_for_tests() -> PathBuf {
    install_root()
}

pub fn default_config_dir() -> PathBuf {
    install_root().join("processes.d")
}

/// Fleet policies directory when neither `DD_FLEET_POLICIES_DIR` nor the gated config
/// file names one.
///
/// Mirrors `FleetConfigOverride` in `pkg/config/setup/config_windows.go`: the registry
/// value, or nothing at all. The installer's managed-process path
/// (`paths.FleetPoliciesDirForManagedProcess`) does fall back to the stable managed
/// directory, but it hands that value over as `DD_FLEET_POLICIES_DIR`, so the caller
/// sees it from the environment rather than from here. Falling back to that directory
/// here would load policy the Agent itself ignores.
pub fn fleet_policies_dir_fallback() -> Option<PathBuf> {
    fleet_policies_dir_from_registry().map(PathBuf::from)
}

fn fleet_policies_dir_from_registry() -> Option<String> {
    open_datadog_agent_key().and_then(|k| registry_nonempty_string(&k, "fleet_policies_dir"))
}

#[cfg(test)]
mod tests {
    use std::task::{Context, Waker};

    use super::*;

    #[test]
    fn shutdown_signal_resolves_at_once_when_a_stop_is_requested() {
        let _stop = crate::stop::testing::force_stop();
        let mut signal = std::pin::pin!(shutdown_signal());
        let mut cx = Context::from_waker(Waker::noop());
        assert!(signal.as_mut().poll(&mut cx).is_ready());
    }
}
