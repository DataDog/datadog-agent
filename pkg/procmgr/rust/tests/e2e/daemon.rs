// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

#[cfg(unix)]
use crate::helpers::{DaemonHandle, ProcessExpect, ReloadExpect};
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

/// An unusable `log_file_max_rolls` is held until the logger is up. With `log_level: error`
/// the report still has to get through, and the INFO lines have to stay out.
#[test]
fn log_level_error_hides_info_but_reports_an_ignored_setting() {
    let env = TestEnv::new()
        .with_daemon_env(&[("DD_LOG_LEVEL", "error"), ("DD_LOG_FILE_MAX_ROLLS", "many")])
        .start();

    assert!(
        env.daemon()
            .wait_for_log_default("invalid log_file_max_rolls"),
        "the ignored setting was not reported: {:?}",
        env.daemon().captured_logs()
    );
    assert_eq!(
        env.daemon().count_log_matches("| INFO |"),
        0,
        "INFO lines at log_level error: {:?}",
        env.daemon().captured_logs()
    );
}

/// `off` asked for silence, so not even the report of an ignored setting is logged.
#[test]
fn log_level_off_silences_the_daemon() {
    let mut env = TestEnv::new()
        .with_daemon_env(&[("DD_LOG_LEVEL", "off"), ("DD_LOG_FILE_MAX_ROLLS", "many")])
        .start();

    // Everything the daemon wrote has to be captured before it is counted.
    env.stop_daemon_and_drain_output();

    assert_eq!(
        env.daemon().count_log_matches("| PROCMGR |"),
        0,
        "output at log_level off: {:?}",
        env.daemon().captured_logs()
    );
    #[cfg(not(windows))]
    assert!(
        !env.daemon().isolated_log_file().exists(),
        "the log file exists although log_level is off"
    );
}

/// `DD_LOG_LEVEL=debug` has the daemon log at debug, which the harness's `info` pin hides.
#[test]
fn log_level_debug_from_the_environment_shows_debug_lines() {
    let env = TestEnv::new()
        .with_daemon_env(&[("DD_LOG_LEVEL", "debug")])
        .start();

    assert!(
        env.daemon().wait_for_log_default("| DEBUG |"),
        "no debug line at log_level debug: {:?}",
        env.daemon().captured_logs()
    );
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

    assert!(
        env.daemon().wait_for_log_default("| DEBUG |"),
        "no debug line with log_level: debug in datadog.yaml: {:?}",
        env.daemon().captured_logs()
    );
}

#[cfg(target_os = "macos")]
#[test]
fn macos_daemon_writes_no_log_file_even_with_dd_pm_log_file_set() {
    let env = TestEnv::new().start();

    assert!(
        env.daemon().wait_for_log_default("dd-procmgrd starting"),
        "no start line on stdout: {:?}",
        env.daemon().captured_logs()
    );
    assert!(
        !env.daemon().isolated_log_file().exists(),
        "macOS daemon should not create a log file even when DD_PM_LOG_FILE is set"
    );
}

#[cfg(target_os = "linux")]
#[test]
fn daemon_logs_to_its_file_and_to_stdout_by_default() {
    let env = TestEnv::new().start();

    assert!(
        env.daemon().wait_for_log_default("dd-procmgrd starting"),
        "no start line on stdout: {:?}",
        env.daemon().captured_logs()
    );
    assert!(
        env.daemon()
            .wait_for_file_containing(&env.daemon().isolated_log_file(), "dd-procmgrd starting")
            .is_some(),
        "no start line in the log file"
    );
}

#[cfg(target_os = "linux")]
#[test]
fn log_to_console_false_logs_only_to_the_file() {
    let mut env = TestEnv::new()
        .with_daemon_env(&[("DD_LOG_TO_CONSOLE", "false")])
        .start();
    let log_file = env.daemon().isolated_log_file();

    assert!(
        env.daemon()
            .wait_for_file_containing(&log_file, "dd-procmgrd starting")
            .is_some(),
        "no start line in the log file: {:?}",
        env.daemon().captured_logs()
    );
    env.stop_daemon_and_drain_output();

    assert_eq!(
        env.daemon().count_log_matches("| PROCMGR |"),
        0,
        "stdout lines with the console off: {:?}",
        env.daemon().captured_logs()
    );
}

#[cfg(not(windows))]
#[test]
fn disable_file_logging_writes_no_log_file() {
    let env = TestEnv::new()
        .with_daemon_env(&[("DD_DISABLE_FILE_LOGGING", "true")])
        .start();

    assert!(
        env.daemon().wait_for_log_default("dd-procmgrd starting"),
        "no start line on stdout: {:?}",
        env.daemon().captured_logs()
    );
    assert!(
        !env.daemon().isolated_log_file().exists(),
        "the log file exists although file logging is disabled"
    );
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

    assert!(
        env.daemon().wait_for_log_default("could not open log file"),
        "the open failure was not reported: {:?}",
        env.daemon().captured_logs()
    );
    assert!(
        env.daemon().wait_for_log_default("dd-procmgrd starting"),
        "the logs were lost with the console off and no file: {:?}",
        env.daemon().captured_logs()
    );
}

#[cfg(target_os = "linux")]
#[test]
fn the_log_file_rolls_over_at_log_file_max_size() {
    let env = TestEnv::new()
        .with_daemon_env(&[("DD_LOG_FILE_MAX_SIZE", "200")])
        .start();
    let mut rolled = env.daemon().isolated_log_file().into_os_string();
    rolled.push(".1");

    let content = env
        .daemon()
        .wait_for_file_containing(std::path::Path::new(&rolled), "| PROCMGR |");

    assert!(
        content.is_some(),
        "the log file did not roll at 200 bytes: {:?}",
        env.daemon().captured_logs()
    );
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

#[cfg(unix)]
mod startup_stop {
    use crate::helpers::{DaemonHandle, TestEnv, pid_is_alive, wait_for_pid_gone};
    use dd_procmgrd::test_helpers;
    use nix::sys::signal::Signal;
    use std::io::Write;
    use std::os::unix::fs::OpenOptionsExt;
    use std::path::{Path, PathBuf};
    use std::process::ExitStatus;
    use std::sync::mpsc::{Receiver, Sender, channel};
    use std::thread::JoinHandle;
    use std::time::Duration;

    const TIMEOUT: Duration = Duration::from_secs(10);
    const GATE_OPEN: &str = "apm_config:\n  enabled: true\n";

    /// A FIFO the daemon blocks on until `release` writes `content` to it. Dropping the guard
    /// releases the writer and waits for it, so a panic does not leave a thread blocked in open(2).
    struct BlockedFifo {
        path: PathBuf,
        opened: Receiver<()>,
        release: Option<Sender<()>>,
        writer: Option<JoinHandle<()>>,
    }

    impl BlockedFifo {
        fn new(path: &Path, content: String) -> Self {
            let status = std::process::Command::new("mkfifo").arg(path).status();
            assert!(
                status.is_ok_and(|s| s.success()),
                "mkfifo {}",
                path.display()
            );
            let (opened_tx, opened) = channel();
            let (release, release_rx) = channel::<()>();
            let open_path = path.to_owned();
            let writer = std::thread::spawn(move || {
                let mut fifo = std::fs::OpenOptions::new()
                    .write(true)
                    .open(open_path)
                    .expect("open FIFO for writing");
                let _ = opened_tx.send(());
                // A dropped sender makes recv fail, so the writer returns without writing.
                if release_rx.recv().is_ok() {
                    let _ = fifo.write_all(content.as_bytes());
                }
            });
            Self {
                path: path.to_owned(),
                opened,
                release: Some(release),
                writer: Some(writer),
            }
        }

        /// Waits until the daemon has opened the FIFO, so it is blocked on it.
        fn wait_opened(&self, daemon: &DaemonHandle) {
            self.opened.recv_timeout(TIMEOUT).unwrap_or_else(|e| {
                panic!(
                    "daemon never opened {} ({e})\n{}",
                    self.path.display(),
                    logs(daemon)
                )
            });
        }

        fn release(&mut self) {
            if let Some(release) = self.release.take() {
                let _ = release.send(());
            }
            if let Some(writer) = self.writer.take() {
                writer.join().expect("writer thread panicked");
            }
        }
    }

    impl Drop for BlockedFifo {
        fn drop(&mut self) {
            // Dropping the sender releases the writer without writing.
            drop(self.release.take());
            let Some(writer) = self.writer.take() else {
                return;
            };
            // Keep a reader open so a writer still in open(2) can finish before the join.
            let _reader = std::fs::OpenOptions::new()
                .read(true)
                .custom_flags(libc::O_NONBLOCK)
                .open(&self.path);
            let _ = writer.join();
        }
    }

    /// Kills a child's process group when dropped, unless disarmed. The child leads its own group.
    struct KillGroupOnDrop(Option<u32>);

    impl KillGroupOnDrop {
        /// Stops the guard from killing the group. Call it once the child has exited, since the PID
        /// may be reused after that.
        fn disarm(&mut self) {
            self.0 = None;
        }
    }

    impl Drop for KillGroupOnDrop {
        fn drop(&mut self) {
            if let Some(pid) = self.0 {
                // A pid of 0 or 1 would name this test's own group or every process we can signal.
                if pid > 1 {
                    // SAFETY: a negative PID targets only the process group led by the child.
                    unsafe { libc::kill(-(pid as libc::pid_t), libc::SIGKILL) };
                }
            }
        }
    }

    fn logs(daemon: &DaemonHandle) -> String {
        daemon.captured_logs().join("\n")
    }

    fn assert_logged(daemon: &DaemonHandle, line: &str) {
        assert!(
            daemon.wait_for_log(line, TIMEOUT),
            "{line:?} was not logged\n{}",
            logs(daemon)
        );
    }

    /// PID of a spawned process, read from its `[name] spawned (pid=N, ...)` log line.
    fn spawned_pid(daemon: &DaemonHandle, name: &str) -> u32 {
        let prefix = format!("[{name}] spawned (pid=");
        let text = logs(daemon);
        let (_, rest) = text
            .split_once(&prefix)
            .unwrap_or_else(|| panic!("no spawn line for {name}"));
        let (pid, _) = rest.split_once(',').expect("pid is followed by a comma");
        pid.parse().expect("pid is a number")
    }

    fn start_daemon(env: &TestEnv) -> DaemonHandle {
        DaemonHandle::start(env.config_dir(), env.socket_path())
    }

    /// A process that starts after `after`, once `gate` has a key set.
    fn gated_config(after: &str, gate: &Path) -> String {
        format!(
            "command: {}\nauto_start: true\nafter:\n  - {after}\ncondition_config_any:\n  - path: {}\n    keys:\n      - apm_config.enabled\n",
            test_helpers::true_cmd().0,
            gate.display()
        )
    }

    /// Sends SIGTERM while startup is blocked on `fifo`, and returns the daemon's exit status. The
    /// FIFO is released only after the daemon exits, so the stop must end the run while the gate
    /// read is still blocked.
    fn stop_during_startup(daemon: &mut DaemonHandle, fifo: &mut BlockedFifo) -> ExitStatus {
        daemon.send_signal(Signal::SIGTERM);
        assert_logged(daemon, "received SIGTERM");
        let status = daemon
            .wait_for_exit(TIMEOUT)
            .expect("daemon did not exit after SIGTERM while the gate read was blocked");
        fifo.release();
        status
    }

    /// Asserts a daemon that exited with `code` logged its stop once and its final line.
    fn assert_stopped_with(daemon: &DaemonHandle, status: ExitStatus, code: i32) {
        assert_eq!(
            status.code(),
            Some(code),
            "unexpected exit status {status:?}"
        );
        assert_logged(daemon, &format!("dd-procmgrd stopped (exit code {code})"));
        assert_eq!(
            daemon.count_log_matches("received SIGTERM"),
            1,
            "stop signal should be logged once\n{}",
            logs(daemon)
        );
    }

    /// A SIGTERM during a gate read stops the start pass and tears down an earlier child.
    #[test]
    fn test_cli_daemon_shutdown_during_startup_exits_cleanly() {
        let env = TestEnv::new();
        let gate = env.env_root().join("gate.fifo");
        let env = env
            .with_config(
                "earlier",
                &format!("{}auto_start: true\n", test_helpers::sleep_config_yaml()),
            )
            .with_config("gated", &gated_config("earlier", &gate));
        // Declared before the daemon, so on a panic the daemon is stopped before the child.
        let mut fifo = BlockedFifo::new(&gate, GATE_OPEN.into());
        let mut kill_earlier = KillGroupOnDrop(None);
        let mut daemon = start_daemon(&env);
        fifo.wait_opened(&daemon);
        assert_logged(&daemon, "[earlier] spawned");
        let earlier_pid = spawned_pid(&daemon, "earlier");
        // The daemon handle only kills the daemon, so this guard kills the child group on a panic.
        kill_earlier.0 = Some(earlier_pid);
        assert!(
            pid_is_alive(earlier_pid),
            "earlier PID {earlier_pid} should be alive"
        );

        let status = stop_during_startup(&mut daemon, &mut fifo);
        assert!(
            wait_for_pid_gone(earlier_pid, Duration::from_secs(5)),
            "earlier PID {earlier_pid} should be stopped by teardown after a stop during startup"
        );
        // Disarm once the child is gone, so a failed assertion cannot signal a reused PID.
        kill_earlier.disarm();
        assert_stopped_with(&daemon, status, 0);
        // The gate read was still blocked when the daemon exited, so "gated" must not have started.
        assert_eq!(
            daemon.count_log_matches("[gated] spawned"),
            0,
            "a gated process started after a stop during the start pass"
        );
        assert_eq!(
            daemon.count_log_matches("stop requested during startup"),
            1,
            "the pending stop should end the start pass"
        );
    }

    /// A startup stop preserves an earlier critical spawn failure's exit code.
    #[test]
    fn test_cli_daemon_startup_stop_keeps_critical_spawn_failure_exit_code() {
        let env = TestEnv::new();
        let gate = env.env_root().join("gate.fifo");
        let env = env
            .with_config(
                "critical",
                "command: /nonexistent/dd-procmgr-missing-binary\nauto_start: true\nexit_with_supervisor: true\n",
            )
            .with_config("gated", &gated_config("critical", &gate));
        let mut fifo = BlockedFifo::new(&gate, GATE_OPEN.into());
        let mut daemon = start_daemon(&env);
        fifo.wait_opened(&daemon);
        assert_logged(&daemon, "critical process failed to start");

        let status = stop_during_startup(&mut daemon, &mut fifo);
        // 1 is the critical spawn failure exit code. The stop must not replace it with 0.
        assert_stopped_with(&daemon, status, 1);
        assert_eq!(
            daemon.count_log_matches("[gated] spawned"),
            0,
            "gated process started after a stop during the start pass"
        );
        assert_eq!(
            daemon.count_log_matches("stop requested during startup"),
            1,
            "the pending stop should end the start pass"
        );
    }

    /// A FIFO environment file is refused at once, so the critical process fails to start and the
    /// daemon exits with the spawn failure code without waiting for a writer.
    #[test]
    fn test_cli_daemon_critical_env_file_fifo_fails_the_start() {
        let env = TestEnv::new();
        let env_file = env.env_root().join("env.fifo");
        test_helpers::make_fifo(&env_file);
        let config = test_helpers::true_config_with(&format!(
            "auto_start: true\nexit_with_supervisor: true\nenvironment_file: {}\n",
            env_file.display()
        ));
        let env = env.with_config("critical", &config);
        let mut daemon = start_daemon(&env);

        let status = daemon
            .wait_for_exit(TIMEOUT)
            .expect("daemon did not exit after a FIFO environment file");
        assert_eq!(status.code(), Some(1), "unexpected exit status {status:?}");
        assert_logged(&daemon, "dd-procmgrd stopped (exit code 1)");
        assert_eq!(
            daemon.count_log_matches("critical process failed to start"),
            1,
            "the FIFO should fail the critical start"
        );
        assert_eq!(
            daemon.count_log_matches("[critical] spawned"),
            0,
            "critical process started with a FIFO environment file"
        );
    }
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
    assert!(
        env.daemon()
            .wait_for_log("received SIGINT", Duration::from_secs(10)),
        "daemon should log the SIGINT stop\n{}",
        env.daemon().captured_logs().join("\n")
    );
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
    wait_for_file(&env.env_root().join("staging-probe-ready"));
}

/// What the probe saw when it was told to stop, written before it exited.
#[cfg(unix)]
fn read_probe_record(env: &TestEnv) -> String {
    std::fs::read_to_string(env.env_root().join("staging-probe-record"))
        .expect("the probe should record its view on graceful stop")
        .trim()
        .to_string()
}

/// Wait until `path` exists. Fixtures publish files with a rename, so an existing file is complete.
#[cfg(unix)]
fn wait_for_file(path: &std::path::Path) {
    let deadline = Instant::now() + PROBE_TIMEOUT;
    while !path.exists() {
        assert!(
            Instant::now() < deadline,
            "{} never appeared",
            path.display()
        );
        std::thread::sleep(Duration::from_millis(50));
    }
}

/// The daemon logs this once it starts waiting for the member's process group. The test releases
/// the member only after this line, so the member always checks while the daemon is waiting.
#[cfg(unix)]
const WAITING_FOR_GROUPS: &str = "staging cleanup waiting for 1 process group";

/// Let the member check the directory and exit.
#[cfg(unix)]
fn release_member(procmgr: &TestEnv) {
    std::fs::write(procmgr.env_root().join("staging-member-release"), "release")
        .expect("failed to release the member");
}

/// Send SIGTERM, release the member once the daemon is waiting for its group, then wait for the
/// daemon to exit.
#[cfg(unix)]
fn stop_while_member_waits(procmgr: &mut TestEnv) -> std::process::ExitStatus {
    procmgr.send_daemon_sigterm();
    assert!(
        procmgr.daemon().wait_for_log_default(WAITING_FOR_GROUPS),
        "the daemon should wait for the member's process group before cleanup"
    );
    release_member(procmgr);
    procmgr
        .wait_for_daemon_exit(PROBE_TIMEOUT)
        .expect("the daemon should exit once the member is released")
}

/// Check what the member saw. It must have seen the directory while it waited, and the directory
/// must be gone once the daemon has exited.
#[cfg(unix)]
fn assert_member_saw_staging(procmgr: &TestEnv, staging: &std::path::Path) {
    let record_path = procmgr.env_root().join("staging-member-record");
    wait_for_file(&record_path);
    let record =
        std::fs::read_to_string(&record_path).expect("the member's record should be readable");
    assert_eq!(
        record.trim(),
        "present",
        "the member must still see the staging directory while it runs"
    );
    assert!(
        !staging.exists(),
        "the opted-in daemon must remove its staging directory once the member has exited"
    );
}

/// A member that outlives its leader keeps the staging directory until it exits. The leader exits
/// before shutdown, so only the group recorded at its launch covers the member.
#[cfg(unix)]
#[test]
fn staging_dir_waits_for_a_member_of_an_exited_leader() {
    let env = TestEnv::new().with_process("staging_leader");
    let staging = make_staging_dir(&env);
    let staging_str = staging.display().to_string();
    let mut procmgr = env
        .with_daemon_env(&[
            ("DD_PM_CLEANUP_DIR", staging_str.as_str()),
            ("DD_PM_CLEANUP_TOKEN", STAGING_TOKEN),
        ])
        .start();
    procmgr.assert_process_state_within("staging_leader", ProcessExpect::Exited);
    wait_for_file(&procmgr.env_root().join("staging-member-ready"));

    let status = stop_while_member_waits(&mut procmgr);
    assert_eq!(
        status.code(),
        Some(0),
        "daemon should exit cleanly: {status:?}"
    );
    assert_member_saw_staging(&procmgr, &staging);
}

/// A reload that removes the leader's config must not forget the leader's group. The leader has
/// exited and its member still waits, so shutdown must wait for the member as it would without the
/// reload.
#[cfg(unix)]
#[test]
fn staging_dir_waits_for_a_member_when_a_reload_removes_its_leader() {
    let env = TestEnv::new().with_process("staging_leader");
    let staging = make_staging_dir(&env);
    let staging_str = staging.display().to_string();
    let mut procmgr = env
        .with_daemon_env(&[
            ("DD_PM_CLEANUP_DIR", staging_str.as_str()),
            ("DD_PM_CLEANUP_TOKEN", STAGING_TOKEN),
        ])
        .start();
    procmgr.assert_process_state_within("staging_leader", ProcessExpect::Exited);
    wait_for_file(&procmgr.env_root().join("staging-member-ready"));

    procmgr.remove_process_yaml("staging_leader");
    procmgr.assert_reload_matches(ReloadExpect {
        removed: Some(vec!["staging_leader".into()]),
        unchanged: Some(vec![]),
        added: Some(vec![]),
        modified: Some(vec![]),
        preserve_running_pids: vec![],
    });

    let status = stop_while_member_waits(&mut procmgr);
    assert_eq!(
        status.code(),
        Some(0),
        "daemon should exit cleanly: {status:?}"
    );
    assert_member_saw_staging(&procmgr, &staging);
}

/// A member that outlives the group wait keeps the staging directory, and the daemon logs that it
/// skipped cleanup. The member is held until the daemon gives up, so the wait runs out its deadline.
#[cfg(unix)]
#[test]
fn staging_dir_is_kept_when_a_member_outlives_the_group_wait() {
    let env = TestEnv::new().with_process("staging_leader");
    let staging = make_staging_dir(&env);
    let staging_str = staging.display().to_string();
    let mut procmgr = env
        .with_daemon_env(&[
            ("DD_PM_CLEANUP_DIR", staging_str.as_str()),
            ("DD_PM_CLEANUP_TOKEN", STAGING_TOKEN),
        ])
        .start();
    procmgr.assert_process_state_within("staging_leader", ProcessExpect::Exited);
    wait_for_file(&procmgr.env_root().join("staging-member-ready"));

    procmgr.send_daemon_sigterm();
    assert!(
        procmgr.daemon().wait_for_log_default(WAITING_FOR_GROUPS),
        "the daemon should wait for the member's process group before cleanup"
    );
    let status = procmgr
        .wait_for_daemon_exit(PROBE_TIMEOUT)
        .expect("the daemon should exit once its group wait gives up");
    assert_eq!(
        status.code(),
        Some(0),
        "daemon should exit cleanly: {status:?}"
    );
    assert!(
        staging.exists(),
        "the staging directory must stay while a member of its group still runs"
    );
    procmgr.assert_daemon_log_line_contains(&["staging cleanup skipped"]);
    // Let the member finish before the environment is torn down. It must still see the directory,
    // so its record is `present`. Waiting for the record keeps teardown from racing the member.
    release_member(&procmgr);
    let record = procmgr.env_root().join("staging-member-record");
    wait_for_file(&record);
    assert_eq!(
        std::fs::read_to_string(&record)
            .expect("the member's record should be readable")
            .trim(),
        "present",
        "the member should still see the staging directory after the daemon gave up"
    );
}

/// A staging directory whose parent other users can write is refused before the group wait starts.
/// The daemon logs the refusal and does not wait, so the member still sees the directory and the
/// directory is kept.
#[cfg(unix)]
#[test]
fn staging_dir_in_a_writable_parent_is_refused_before_the_group_wait() {
    use std::os::unix::fs::PermissionsExt;
    let env = TestEnv::new().with_process("staging_leader");
    let staging = make_staging_dir(&env);
    // Writable by the group and not sticky, so the daemon must refuse the directory.
    std::fs::set_permissions(env.env_root(), std::fs::Permissions::from_mode(0o775))
        .expect("failed to make the parent writable by its group");
    let staging_str = staging.display().to_string();
    let mut procmgr = env
        .with_daemon_env(&[
            ("DD_PM_CLEANUP_DIR", staging_str.as_str()),
            ("DD_PM_CLEANUP_TOKEN", STAGING_TOKEN),
        ])
        .start();
    procmgr.assert_process_state_within("staging_leader", ProcessExpect::Exited);
    wait_for_file(&procmgr.env_root().join("staging-member-ready"));

    procmgr.send_daemon_sigterm();
    let status = procmgr
        .wait_for_daemon_exit(PROBE_TIMEOUT)
        .expect("the daemon should exit once the refused directory is skipped");
    procmgr.drain_daemon_output();
    assert_eq!(
        status.code(),
        Some(0),
        "daemon should exit cleanly: {status:?}"
    );
    procmgr
        .assert_daemon_log_line_contains(&["staging cleanup skipped", "writable by other users"]);
    assert_eq!(
        procmgr
            .daemon()
            .count_log_matches("staging cleanup waiting"),
        0,
        "a refused directory must not wait on process groups"
    );
    assert!(staging.exists(), "a refused directory must be kept");

    // Let the member finish. It must still see the directory it was started in.
    release_member(&procmgr);
    let record = procmgr.env_root().join("staging-member-record");
    wait_for_file(&record);
    assert_eq!(
        std::fs::read_to_string(&record)
            .expect("the member's record should be readable")
            .trim(),
        "present",
        "the member should still see the refused staging directory"
    );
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

    let status = procmgr.stop_daemon_and_drain_output();
    assert_eq!(
        status.code(),
        Some(0),
        "daemon should exit cleanly: {status:?}"
    );
    assert_eq!(read_probe_record(&procmgr), "at_stop=true after_wait=true");
    assert_eq!(
        procmgr
            .daemon()
            .count_log_matches("staging cleanup waiting"),
        0,
        "without the opt-in the daemon must not wait on process groups"
    );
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

/// With only `DD_PM_CLEANUP_DIR` set and no token, a surviving process-group member must not delay
/// shutdown for the group-exit deadline; the daemon logs the missing token and exits at once.
#[cfg(unix)]
#[test]
fn staging_path_without_token_does_not_wait_for_surviving_member() {
    let env = TestEnv::new().with_process("staging_leader");
    let staging = make_staging_dir(&env);
    let staging_str = staging.display().to_string();
    let mut procmgr = env
        .with_daemon_env(&[("DD_PM_CLEANUP_DIR", staging_str.as_str())])
        .start();
    procmgr.assert_process_state_within("staging_leader", ProcessExpect::Exited);
    wait_for_file(&procmgr.env_root().join("staging-member-ready"));

    let status = procmgr.stop_daemon_and_drain_output();
    assert_eq!(
        status.code(),
        Some(0),
        "daemon should exit cleanly: {status:?}"
    );
    procmgr.assert_daemon_log_line_contains(&["no cleanup token", staging_str.as_str()]);
    assert_eq!(
        procmgr
            .daemon()
            .count_log_matches("staging cleanup waiting"),
        0,
        "missing token must not trigger the group-exit wait"
    );
    assert!(
        staging.exists(),
        "without DD_PM_CLEANUP_TOKEN the staging directory must stay in place"
    );
    release_member(&procmgr);
    let record = procmgr.env_root().join("staging-member-record");
    wait_for_file(&record);
    assert_eq!(
        std::fs::read_to_string(&record)
            .expect("the member's record should be readable")
            .trim(),
        "present",
        "the member should still see the staging directory"
    );
}
