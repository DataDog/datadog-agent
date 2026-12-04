// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

mod stdio;

use anyhow::{Context, Result};
use log::info;
use tokio::process::Command;

use crate::handle::ProcessHandle;
use crate::process::ManagedProcess;
use crate::spawn::{SpawnRequest, StdioSetting};

use super::{setup_process_group, spawn_registered, stderr_inheritable, stdout_inheritable};
use stdio::to_command_stdio;

impl ManagedProcess {
    pub(crate) fn spawn_child_handle(&mut self) -> Result<ProcessHandle> {
        let process_name = self.name();
        info!("[{process_name}] spawn profile: {}", self.profile());
        // Unix does not switch users, so the child runs as dd-procmgrd.
        let request = SpawnRequest::from_config(process_name, self.config(), true)?;
        let mut cmd = request
            .to_command(stdout_inheritable(), stderr_inheritable())
            .with_context(|| format!("[{process_name}] failed to open a stdio file"))?;
        setup_process_group(&mut cmd);
        let spawn_failed = || {
            format!(
                "[{process_name}] failed to spawn: {}",
                self.config().command
            )
        };
        // Setup above can run long enough for a stop to arrive, so check right before the spawn.
        // This check is a fast path that skips the wait for the supervised lock.
        if let Err(err) = crate::stop::refuse_if_requested("starting the process") {
            // `cmd` holds the opened stdio files, and closing one can block, so drop it off this
            // thread.
            crate::stop::drop_detached(cmd);
            return Err(err).with_context(spawn_failed);
        }
        // `spawn_registered` holds the supervised lock while it runs its closure, and the reaper
        // can hold that lock for a while. A stop can arrive during that wait, so check again under
        // the lock. The closure borrows `cmd`, so the stdio files close only after the lock is
        // released.
        let mut refused = false;
        let spawned = spawn_registered(|| {
            if let Err(err) = crate::stop::refuse_if_requested("starting the process") {
                refused = true;
                return Err(err);
            }
            cmd.spawn()
        });
        if refused {
            crate::stop::drop_detached(cmd);
        }
        let child = spawned.with_context(spawn_failed)?;
        Ok(child.into_process_handle())
    }
}

impl SpawnRequest {
    pub(crate) fn to_command(
        &self,
        stdout_inheritable: bool,
        stderr_inheritable: bool,
    ) -> std::io::Result<Command> {
        let mut cmd = Command::new(self.command());
        cmd.args(self.args());
        cmd.env_clear();
        for (k, v) in self.env() {
            cmd.env(k, v);
        }
        if let Some(dir) = self.working_dir() {
            cmd.current_dir(dir);
        }
        let stdout = to_command_stdio(self.stdout_setting(), stdout_inheritable)?;
        match to_command_stdio(self.stderr_setting(), stderr_inheritable) {
            Ok(stderr) => {
                cmd.stdout(stdout);
                cmd.stderr(stderr);
                Ok(cmd)
            }
            Err(err) => {
                // A stdout file that already opened can block on close on a stalled mount, so it
                // must not drop on the manager thread. Inherited and null stdio hold no file.
                if matches!(self.stdout_setting(), StdioSetting::File(_)) {
                    crate::stop::drop_detached(stdout);
                }
                Err(err)
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::ProcessConfig;

    #[tokio::test]
    async fn a_stop_after_setup_refuses_the_spawn_before_the_child_starts() {
        let config = ProcessConfig {
            command: "/bin/sh".to_string(),
            args: vec!["-c".to_string(), "exit 0".to_string()],
            stdout: "null".to_string(),
            stderr: "null".to_string(),
            ..Default::default()
        };
        let mut process =
            ManagedProcess::new_config("boundary".to_string(), "uuid".to_string(), config);

        // The request's own check passes. The stop is seen by the check right before the spawn.
        let _stop = crate::stop::testing::stop_after(1);
        let err = process
            .spawn_child_handle()
            .err()
            .expect("a stop before the OS spawn must refuse it");

        assert!(
            crate::stop::io_kinds(&err).any(|k| k == std::io::ErrorKind::Interrupted),
            "{err:#}"
        );
        assert!(
            format!("{err:#}").contains("starting the process"),
            "{err:#}"
        );
    }

    #[tokio::test]
    async fn a_stop_during_the_lock_wait_refuses_the_spawn_before_the_child_starts() {
        let config = ProcessConfig {
            command: "/bin/sh".to_string(),
            args: vec!["-c".to_string(), "exit 0".to_string()],
            stdout: "null".to_string(),
            stderr: "null".to_string(),
            ..Default::default()
        };
        let mut process =
            ManagedProcess::new_config("boundary".to_string(), "uuid".to_string(), config);

        // Check 1 is the request's own check and check 2 is the check before the lock. The stop is
        // seen by check 3, the one taken under the supervised lock.
        let _stop = crate::stop::testing::stop_after(2);
        let err = process
            .spawn_child_handle()
            .err()
            .expect("a stop during the lock wait must refuse the spawn");

        assert!(
            crate::stop::io_kinds(&err).any(|k| k == std::io::ErrorKind::Interrupted),
            "{err:#}"
        );
        assert!(
            format!("{err:#}").contains("starting the process"),
            "{err:#}"
        );
    }

    #[test]
    fn a_stalled_stderr_open_fails_after_stdout_opened() {
        let dir = tempfile::tempdir().unwrap();
        let stdout = dir.path().join("out.log");
        let stderr = dir.path().join("stalled-err.log");
        let _stalled = crate::stop::testing::stall(&stderr);
        let config = ProcessConfig {
            command: "/bin/true".to_string(),
            stdout: stdout.display().to_string(),
            stderr: stderr.display().to_string(),
            ..Default::default()
        };
        let request = SpawnRequest::from_config("two-stream", &config, true).unwrap();

        let detached = crate::stop::testing::record_detached();
        let err = request.to_command(true, true).unwrap_err();
        assert_eq!(err.kind(), std::io::ErrorKind::TimedOut, "{err}");
        assert!(
            stdout.exists(),
            "stdout must have opened before stderr stalled"
        );
        assert_eq!(
            detached.names(),
            [std::any::type_name::<std::process::Stdio>()],
            "the opened stdout must be closed off this thread"
        );
    }

    #[test]
    fn a_failed_stderr_open_detaches_only_a_stdout_file() {
        let dir = tempfile::tempdir().unwrap();
        let stdout_file = dir.path().join("out.log");
        let cases = [
            (stdout_file.display().to_string(), 1),
            ("null".to_string(), 0),
            ("inherit".to_string(), 0),
        ];
        for (stdout, expected) in cases {
            let config = ProcessConfig {
                command: "/bin/true".to_string(),
                stdout: stdout.clone(),
                stderr: dir.path().join("err.log").display().to_string(),
                ..Default::default()
            };
            let request = SpawnRequest::from_config("two-stream", &config, true).unwrap();

            // A stdout file takes one check to open, so the stop is seen by the stderr open.
            let checks = u32::try_from(expected).unwrap();
            let _stop = crate::stop::testing::stop_after(checks);
            let detached = crate::stop::testing::record_detached();
            let err = request.to_command(true, true).unwrap_err();
            assert_eq!(
                err.kind(),
                std::io::ErrorKind::Interrupted,
                "{stdout}: {err}"
            );
            assert_eq!(
                detached.names(),
                vec![std::any::type_name::<std::process::Stdio>(); expected],
                "stdout {stdout}"
            );
        }
    }

    #[tokio::test]
    async fn a_refused_spawn_detaches_the_command_holding_the_stdio_files() {
        // Check 1 is the request's own check and checks 2 and 3 open stdout and stderr. Check 4 is
        // the one before the lock and check 5 the one under it.
        for (checks, site) in [(3, "before the lock"), (4, "under the lock")] {
            let dir = tempfile::tempdir().unwrap();
            let config = ProcessConfig {
                command: "/bin/sh".to_string(),
                args: vec!["-c".to_string(), "exit 0".to_string()],
                stdout: dir.path().join("out.log").display().to_string(),
                stderr: dir.path().join("err.log").display().to_string(),
                ..Default::default()
            };
            let mut process =
                ManagedProcess::new_config("boundary".to_string(), "uuid".to_string(), config);

            let _stop = crate::stop::testing::stop_after(checks);
            let detached = crate::stop::testing::record_detached();
            let err = process
                .spawn_child_handle()
                .err()
                .unwrap_or_else(|| panic!("a stop {site} must refuse the spawn"));
            assert!(
                format!("{err:#}").contains("starting the process"),
                "{site}: {err:#}"
            );
            assert_eq!(
                detached.names(),
                [std::any::type_name::<Command>()],
                "{site}: the command must be dropped off this thread"
            );
        }
    }
}
