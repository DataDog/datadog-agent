// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Daemon boot: readiness, a missing config directory, and what the daemon logs while it starts.
//! Stopping the daemon is in `daemon_shutdown`.

#[cfg(unix)]
use crate::helpers::DaemonHandle;
use crate::helpers::{StatusProcessesCount, TestEnv};
#[cfg(unix)]
use std::time::Duration;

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

/// A missing config directory is not an error: the daemon logs that there is nothing to manage,
/// becomes ready with no processes, and lists none.
#[test]
fn missing_config_dir_is_logged_and_lists_nothing() {
    let procmgr = TestEnv::with_missing_config_dir().start();

    let status = procmgr.require_status();
    status.assert_ready();
    status.assert_processes_count(StatusProcessesCount::zeros());

    // The Windows service can set DD_LOG_LEVEL, which can hide this INFO line.
    #[cfg(not(windows))]
    {
        let message = format!(
            "config directory {} does not exist, no processes to manage",
            procmgr.config_dir().display()
        );
        procmgr.assert_daemon_log_line_contains(&[&message]);
    }
    procmgr.require_list().assert_empty();
}

/// An unusable `log_file_max_rolls` is held until the logger is up. With `log_level: error`
/// the report still has to get through, and the INFO lines have to stay out.
#[test]
fn log_level_error_hides_info_but_reports_an_ignored_setting() {
    let mut env = TestEnv::new()
        .with_daemon_env(&[("DD_LOG_LEVEL", "error"), ("DD_LOG_FILE_MAX_ROLLS", "many")])
        .start();

    env.assert_daemon_log_line_contains(&["invalid log_file_max_rolls"]);
    env.stop_daemon_and_drain_output();
    env.assert_daemon_log_count("| INFO |", 0);
}

/// `off` asked for silence, so not even the report of an ignored setting is logged.
#[test]
fn log_level_off_silences_the_daemon() {
    let mut env = TestEnv::new()
        .with_daemon_env(&[("DD_LOG_LEVEL", "off"), ("DD_LOG_FILE_MAX_ROLLS", "many")])
        .start();

    // Everything the daemon wrote has to be captured before it is counted.
    env.stop_daemon_and_drain_output();

    env.assert_daemon_log_count("| PROCMGR |", 0);
    #[cfg(not(windows))]
    env.assert_no_daemon_log_file();
}

/// `DD_LOG_LEVEL=debug` has the daemon log at debug, which the harness's `info` pin hides.
#[test]
fn log_level_debug_from_the_environment_shows_debug_lines() {
    let env = TestEnv::new()
        .with_daemon_env(&[("DD_LOG_LEVEL", "debug")])
        .start();

    env.assert_daemon_log_line_contains(&["| DEBUG |"]);
}

/// `log_level` in `datadog.yaml` is read from `DD_CONF_DIR`. Windows reads it from the
/// ProgramData directory instead, so this runs where the variable applies.
#[cfg(not(windows))]
#[test]
fn log_level_debug_from_datadog_yaml_shows_debug_lines() {
    let env = TestEnv::new();
    std::fs::write(env.env_root().join("datadog.yaml"), "log_level: debug\n")
        .expect("failed to write datadog.yaml");
    let conf_dir = env
        .env_root()
        .to_str()
        .expect("temp dir is not UTF-8")
        .to_owned();
    // An empty `DD_LOG_LEVEL` counts as unset, which takes off the harness's `info` pin so
    // the file decides.
    let env = env
        .with_daemon_env(&[("DD_CONF_DIR", &conf_dir), ("DD_LOG_LEVEL", "")])
        .start();

    env.assert_daemon_log_line_contains(&["| DEBUG |"]);
}

#[cfg(target_os = "macos")]
#[test]
fn macos_daemon_writes_no_log_file_even_with_dd_pm_log_file_set() {
    let env = TestEnv::new().start();

    env.assert_daemon_log_line_contains(&["dd-procmgrd starting"]);
    env.assert_no_daemon_log_file();
}

#[cfg(target_os = "linux")]
#[test]
fn daemon_logs_to_its_file_and_to_stdout_by_default() {
    let env = TestEnv::new().start();

    env.assert_daemon_log_line_contains(&["dd-procmgrd starting"]);
    env.assert_daemon_log_file_contains("dd-procmgrd starting");
}

#[cfg(target_os = "linux")]
#[test]
fn log_to_console_false_logs_only_to_the_file() {
    let mut env = TestEnv::new()
        .with_daemon_env(&[("DD_LOG_TO_CONSOLE", "false")])
        .start();

    env.assert_daemon_log_file_contains("dd-procmgrd starting");
    env.stop_daemon_and_drain_output();

    env.assert_daemon_log_count("| PROCMGR |", 0);
}

#[cfg(not(windows))]
#[test]
fn disable_file_logging_writes_no_log_file() {
    let env = TestEnv::new()
        .with_daemon_env(&[("DD_DISABLE_FILE_LOGGING", "true")])
        .start();

    env.assert_daemon_log_line_contains(&["dd-procmgrd starting"]);
    env.assert_no_daemon_log_file();
}

#[cfg(target_os = "linux")]
#[test]
fn an_unopenable_log_file_falls_back_to_stdout_even_with_the_console_off() {
    let env = TestEnv::new();
    let blocker = env.env_root().join("blocker");
    std::fs::write(&blocker, "").expect("failed to write blocker");
    let log_file = blocker
        .join("dd-procmgr.log")
        .to_str()
        .expect("temp dir is not UTF-8")
        .to_owned();
    let env = env
        .with_daemon_env(&[
            ("DD_PM_LOG_FILE", &log_file),
            ("DD_LOG_TO_CONSOLE", "false"),
        ])
        .start();

    env.assert_daemon_log_line_contains(&["could not open log file"]);
    env.assert_daemon_log_line_contains(&["dd-procmgrd starting"]);
}

#[cfg(target_os = "linux")]
#[test]
fn the_log_file_rolls_over_at_log_file_max_size() {
    let env = TestEnv::new()
        .with_daemon_env(&[("DD_LOG_FILE_MAX_SIZE", "200")])
        .start();

    env.assert_daemon_rolled_log_file_contains("| PROCMGR |");
}

/// Without its control channel the daemon cannot be reached, so the reason must be logged while it
/// runs, not only when it stops. The supervised processes stay up.
#[cfg(unix)]
#[test]
fn an_unusable_socket_path_is_logged_while_the_daemon_runs() {
    let env = TestEnv::new().with_process("sleeper");
    let not_a_dir = env.env_root().join("not-a-dir");
    std::fs::write(&not_a_dir, "").expect("failed to create the blocking file");
    let mut daemon = DaemonHandle::start(env.config_dir(), &not_a_dir.join("procmgr.sock"));

    let logged_while_running = daemon.wait_for_log_line_contains(
        &[
            "| ERROR |",
            "gRPC server failed",
            "failed to create socket directory",
            "os error",
        ],
        Duration::from_secs(10),
    );
    let spawned = daemon.wait_for_log_default("[sleeper] spawned");
    let early_exit = daemon.try_exit_status();
    // Stopped before any assertion, because dropping the handle would leave the sleeper running.
    let status = daemon.stop_and_drain_output();

    let logs = daemon.captured_logs();
    assert!(
        logged_while_running,
        "the control channel failure was not logged while running: {logs:?}"
    );
    assert!(spawned, "the process was not started: {logs:?}");
    assert_eq!(
        early_exit, None,
        "the daemon must keep supervising without its control channel: {logs:?}"
    );
    assert!(status.success(), "the stop failed with {status}: {logs:?}");
    assert_eq!(
        daemon.count_log_matches("gRPC server failed"),
        1,
        "the failure must be logged once: {logs:?}"
    );
}
