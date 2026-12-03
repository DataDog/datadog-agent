// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use crate::helpers::{StatusProcessesCount, TestEnv, pid_is_alive, wait_for_pid_gone};
use dd_procmgrd::test_helpers;
use std::time::Duration;
#[cfg(unix)]
use std::time::Instant;

#[test]
fn daemon_starts_ready() {
    let env = TestEnv::new();
    let procmgr = env.start();
    let status = procmgr.require_status();
    status.assert_ready();
    status.assert_version_not_empty();
    status.assert_processes_count(StatusProcessesCount::zeros());
}

#[test]
fn status_fails_without_daemon() {
    let env = TestEnv::new();
    env.status()
        .expect_err("expected status to fail without daemon");
}

#[test]
fn status_ready_without_config_dir() {
    let env = TestEnv::with_missing_config_dir();
    let procmgr = env.start();
    let status = procmgr.require_status();
    status.assert_ready();
    status.assert_processes_count(StatusProcessesCount::zeros());
}

#[test]
fn test_cli_daemon_nonexistent_config_dir() {
    let env = TestEnv::with_missing_config_dir();
    let config_dir = env.config_dir().display().to_string();
    let env = env.start();

    env.daemon().wait_for_log_default(&format!(
        "config directory {config_dir} does not exist, no processes to manage"
    ));

    env.cli_status()
        .assert_success()
        .assert_field("Ready", "true")
        .assert_field("Total Processes", "0");

    env.cli_list()
        .assert_success()
        .assert_stdout_contains("No processes");
}

#[test]
fn test_cli_daemon_shutdown_stops_children() {
    let env = TestEnv::new()
        .with_config("sleeper", test_helpers::sleep_config_yaml())
        .start();

    env.daemon().wait_for_log_default("[sleeper] spawned");

    let pid = env.cli_list().pid_from_table_row("sleeper");
    assert!(pid_is_alive(pid), "child PID {pid} should be alive");

    drop(env);

    assert!(
        wait_for_pid_gone(pid, Duration::from_secs(5)),
        "child PID {pid} should be gone after daemon shutdown"
    );
}

#[cfg(unix)]
#[test]
fn test_cli_daemon_shutdown_via_sigint() {
    let env = TestEnv::new()
        .with_config("sleeper", test_helpers::sleep_config_yaml())
        .start();

    env.daemon().wait_for_log_default("[sleeper] spawned");

    let child_pid = env.cli_list().pid_from_table_row("sleeper");
    let daemon_pid = env.daemon_pid();

    assert!(pid_is_alive(child_pid), "child should be alive");
    assert!(pid_is_alive(daemon_pid), "daemon should be alive");

    env.daemon().send_signal(nix::sys::signal::Signal::SIGINT);
    drop(env);

    assert!(
        !pid_is_alive(daemon_pid),
        "daemon PID {daemon_pid} should be gone after SIGINT"
    );
    assert!(
        !pid_is_alive(child_pid),
        "child PID {child_pid} should be gone after SIGINT shutdown"
    );
}

/// How long the staging probe may take to report ready.
#[cfg(unix)]
const PROBE_TIMEOUT: Duration = Duration::from_secs(30);

/// Name of the staging directory the probe is told about. It matches the `mktemp` shape that the
/// entrypoint is meant to create, and the probe fixture passes the same name.
#[cfg(unix)]
const STAGING_NAME: &str = "procmgr-processes.d.probe01";

/// Launch token written into the staging directory. It is what `DD_PM_CLEANUP_TOKEN` must match.
#[cfg(unix)]
const STAGING_TOKEN: &str = "01234567-89ab-cdef-0123-456789abcdef";

/// Create the staging directory as the entrypoint would: a `mktemp`-named directory with the
/// launch token file and some content under it.
#[cfg(unix)]
fn make_staging_dir(env: &TestEnv) -> std::path::PathBuf {
    // The daemon refuses a parent that other users can write, and this root is the parent. Its
    // mode follows the umask in some builds (seen with umask 002 on Linux), so set it explicitly.
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(env.env_root(), std::fs::Permissions::from_mode(0o700))
        .expect("failed to make the test root private");
    let dir = env.env_root().join(STAGING_NAME);
    std::fs::create_dir_all(dir.join("services").join("custom"))
        .expect("failed to create staging directory");
    std::fs::write(
        dir.join("services").join("custom").join("run"),
        b"#!/bin/sh\n",
    )
    .expect("failed to write staged file");
    // The name must match STAGING_TOKEN_FILE in src/platform/staging.rs.
    std::fs::write(
        dir.join(".dd-procmgr-cleanup"),
        format!("{STAGING_TOKEN}\n"),
    )
    .expect("failed to write launch token");
    dir
}

/// Wait until the probe has installed its SIGTERM handler, so the stop exercises the handler.
#[cfg(unix)]
fn wait_for_probe_ready(env: &TestEnv) {
    let ready = env.env_root().join("staging-probe-ready");
    let deadline = Instant::now() + PROBE_TIMEOUT;
    while !ready.exists() {
        assert!(
            Instant::now() < deadline,
            "staging_probe never reported ready"
        );
        std::thread::sleep(Duration::from_millis(50));
    }
}

/// What the probe saw when it was told to stop, written before it exited.
#[cfg(unix)]
fn read_probe_record(env: &TestEnv) -> String {
    std::fs::read_to_string(env.env_root().join("staging-probe-record"))
        .expect("the probe should record its view on graceful stop")
        .trim()
        .to_string()
}

/// With the opt-in, the child sees the staging directory while it stops, and the directory is
/// gone once the daemon exits. The probe checks again after a wait, so the directory was still
/// there while the child ran, which means it was removed after the children stopped.
#[cfg(unix)]
#[test]
fn staging_dir_is_removed_after_children_stop_when_opted_in() {
    let env = TestEnv::new().with_process("staging_probe");
    let staging = make_staging_dir(&env);
    let staging_str = staging.display().to_string();
    let mut procmgr = env
        .with_daemon_env(&[
            ("DD_PM_CLEANUP_DIR", staging_str.as_str()),
            ("DD_PM_CLEANUP_TOKEN", STAGING_TOKEN),
        ])
        .start();
    procmgr
        .wait_for_process_running("staging_probe")
        .expect("staging_probe should be running");
    wait_for_probe_ready(&procmgr);

    let status = procmgr.stop_daemon();
    assert_eq!(
        status.code(),
        Some(0),
        "daemon should exit cleanly: {status:?}"
    );
    assert_eq!(
        read_probe_record(&procmgr),
        "at_stop=true after_wait=true",
        "the child must see the staging directory while it stops"
    );
    assert!(
        !staging.exists(),
        "the opted-in daemon must remove its staging directory before it exits"
    );
}

/// Without the opt-in the staging directory is left alone, even though the launch token file is
/// present.
#[cfg(unix)]
#[test]
fn staging_dir_is_left_alone_without_the_opt_in() {
    let env = TestEnv::new().with_process("staging_probe");
    let staging = make_staging_dir(&env);
    let mut procmgr = env.start();
    procmgr
        .wait_for_process_running("staging_probe")
        .expect("staging_probe should be running");
    wait_for_probe_ready(&procmgr);

    let status = procmgr.stop_daemon();
    assert_eq!(
        status.code(),
        Some(0),
        "daemon should exit cleanly: {status:?}"
    );
    assert_eq!(read_probe_record(&procmgr), "at_stop=true after_wait=true");
    assert!(
        // The name must match STAGING_TOKEN_FILE in src/platform/staging.rs.
        staging.join(".dd-procmgr-cleanup").is_file(),
        "without DD_PM_CLEANUP_DIR the staging directory must stay in place"
    );
    assert!(
        staging
            .join("services")
            .join("custom")
            .join("run")
            .is_file()
    );
}

/// The path alone is not an opt-in. Without the token the daemon must not remove the directory,
/// even though `DD_PM_CLEANUP_DIR` names it.
#[cfg(unix)]
#[test]
fn staging_dir_is_left_alone_when_only_the_path_is_set() {
    let env = TestEnv::new().with_process("staging_probe");
    let staging = make_staging_dir(&env);
    let staging_str = staging.display().to_string();
    let mut procmgr = env
        .with_daemon_env(&[("DD_PM_CLEANUP_DIR", staging_str.as_str())])
        .start();
    procmgr
        .wait_for_process_running("staging_probe")
        .expect("staging_probe should be running");
    wait_for_probe_ready(&procmgr);

    let status = procmgr.stop_daemon();
    assert_eq!(
        status.code(),
        Some(0),
        "daemon should exit cleanly: {status:?}"
    );
    assert_eq!(read_probe_record(&procmgr), "at_stop=true after_wait=true");
    procmgr.assert_daemon_log_line_contains(&["no cleanup token", staging_str.as_str()]);
    assert!(
        // The name must match STAGING_TOKEN_FILE in src/platform/staging.rs.
        staging.join(".dd-procmgr-cleanup").is_file(),
        "without DD_PM_CLEANUP_TOKEN the staging directory must stay in place"
    );
    assert!(
        staging
            .join("services")
            .join("custom")
            .join("run")
            .is_file()
    );
}
