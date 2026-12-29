// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

mod stdio;

use anyhow::{Context, Result};
use log::info;
use std::path::Path;
use tokio::process::Command;

use crate::handle::ProcessHandle;
use crate::process::ManagedProcess;
use crate::spawn::SpawnRequest;

use super::{setup_process_group, spawn_registered, stderr_inheritable, stdout_inheritable};
use stdio::to_command_stdio;

impl ManagedProcess {
    pub(crate) fn spawn_child_handle(&mut self) -> Result<ProcessHandle> {
        let process_name = self.name();
        info!("[{process_name}] spawn profile: {}", self.profile());
        // Unix does not switch users, so the child runs as dd-procmgrd.
        let request = SpawnRequest::from_config(process_name, self.config(), true)?;
        let (mut cmd, opened_files) = request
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
            drop_command(&opened_files, cmd);
            return Err(err).with_context(spawn_failed);
        }
        // `spawn_registered` holds the supervised lock while it runs its closure, and the reaper
        // can hold that lock for a while. A stop can arrive during that wait, so check again under
        // the lock. The closure borrows `cmd`, so the stdio files close only after the lock is
        // released.
        let spawned = spawn_registered(|| {
            crate::stop::refuse_if_requested("starting the process")?;
            cmd.spawn()
        });
        // `Command::spawn` borrows `cmd`, so `cmd` still owns the parent's copies of the opened
        // stdio descriptors on both `Ok` and `Err`. Drop it off this thread in either case.
        drop_command(&opened_files, cmd);
        let child = spawned.with_context(spawn_failed)?;
        Ok(child.into_process_handle())
    }
}

/// Drops `cmd` after a spawn attempt. A command that opened stdio files is handed to
/// [`crate::stop::drop_detached`], which closes it on a detached thread (or leaks it if discard
/// capacity is full or no thread can start), since closing a file can block on a stalled mount.
/// A command with no opened files drops here, because nothing in it can block, and it takes no
/// discard slot.
fn drop_command(opened_files: &[&Path], cmd: Command) {
    if opened_files.is_empty() {
        return;
    }
    crate::stop::drop_detached(opened_files, cmd);
}

impl SpawnRequest {
    pub(crate) fn to_command(
        &self,
        stdout_inheritable: bool,
        stderr_inheritable: bool,
    ) -> std::io::Result<(Command, Vec<&Path>)> {
        let mut cmd = Command::new(self.command());
        cmd.args(self.args());
        cmd.env_clear();
        for (k, v) in self.env() {
            cmd.env(k, v);
        }
        if let Some(dir) = self.working_dir() {
            cmd.current_dir(dir);
        }
        let (stdout, stdout_file) = to_command_stdio(self.stdout_setting(), stdout_inheritable)?;
        match to_command_stdio(self.stderr_setting(), stderr_inheritable) {
            Ok((stderr, stderr_file)) => {
                cmd.stdout(stdout);
                cmd.stderr(stderr);
                let mut opened_files = Vec::new();
                if let Some(path) = stdout_file {
                    opened_files.push(path);
                }
                if let Some(path) = stderr_file
                    && stdout_file != Some(path)
                {
                    opened_files.push(path);
                }
                Ok((cmd, opened_files))
            }
            Err(err) => {
                // A stdout file that already opened can block on close on a stalled mount, so it
                // must not drop on the manager thread. Inherited, null, and fallback stdio hold no
                // file.
                if let Some(path) = stdout_file {
                    crate::stop::drop_detached(&[path], stdout);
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
    fn a_stalled_stderr_open_falls_back_after_stdout_opened() {
        let dir = tempfile::tempdir().unwrap();
        let stdout = dir.path().join("out.log");
        let stderr = dir.path().join("missing").join("stalled-err.log");
        let _stall = crate::stop::testing::stall(&stderr);
        let config = ProcessConfig {
            command: "/bin/true".to_string(),
            stdout: stdout.display().to_string(),
            stderr: stderr.display().to_string(),
            ..Default::default()
        };
        let request = SpawnRequest::from_config("two-stream", &config, true).unwrap();

        let detached = crate::stop::testing::record_detached();
        let (_cmd, opened_files) = request.to_command(true, true).unwrap();
        assert!(
            stdout.exists(),
            "stdout must have opened before stderr stalled"
        );
        assert_eq!(opened_files, vec![stdout.as_path()]);
        assert!(
            detached.names().is_empty(),
            "stdout stays attached to the command when stderr falls back: {:?}",
            detached.names()
        );
        assert!(
            crate::stop::testing::has_given_up_read(&stderr),
            "stderr fallback must come from a timed-out read, not a normal open error"
        );
    }

    #[test]
    fn a_failed_stderr_open_detaches_only_a_stdout_file() {
        let dir = tempfile::tempdir().unwrap();
        let stdout_file = dir.path().join("out.log");
        let unopenable_stdout = dir.path().join("missing").join("out.log");
        // (stdout setting, bounded checks before stderr open, expected detached count)
        let cases = [
            (stdout_file.display().to_string(), 1u32, 1usize),
            (unopenable_stdout.display().to_string(), 1u32, 0usize),
            ("null".to_string(), 0u32, 0usize),
            ("inherit".to_string(), 0u32, 0usize),
        ];
        for (stdout, checks, expected) in cases {
            let config = ProcessConfig {
                command: "/bin/true".to_string(),
                stdout: stdout.clone(),
                stderr: dir.path().join("err.log").display().to_string(),
                ..Default::default()
            };
            let request = SpawnRequest::from_config("two-stream", &config, true).unwrap();

            // A file stdout takes one check to open (whether it opens or falls back), so the stop
            // is seen by the stderr open.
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
            let files: Vec<_> = detached.values().into_iter().map(|v| v.files).collect();
            assert_eq!(
                files,
                vec![vec![stdout_file.clone()]; expected],
                "stdout {stdout}"
            );
        }
    }

    #[test]
    fn to_command_deduplicates_same_stdout_and_stderr_path() {
        let dir = tempfile::tempdir().unwrap();
        let shared = dir.path().join("shared.log");
        let config = ProcessConfig {
            command: "/bin/true".to_string(),
            stdout: shared.display().to_string(),
            stderr: shared.display().to_string(),
            ..Default::default()
        };
        let request = SpawnRequest::from_config("shared-stream", &config, true).unwrap();

        let (_cmd, opened_files) = request.to_command(true, true).unwrap();
        assert_eq!(opened_files, vec![shared.as_path()]);
    }

    #[tokio::test]
    async fn a_failed_spawn_detaches_the_command_holding_the_stdio_files() {
        let dir = tempfile::tempdir().unwrap();
        let (out_path, err_path) = (dir.path().join("out.log"), dir.path().join("err.log"));
        let missing_cmd = dir.path().join("does-not-exist");
        let config = ProcessConfig {
            command: missing_cmd.display().to_string(),
            stdout: out_path.display().to_string(),
            stderr: err_path.display().to_string(),
            ..Default::default()
        };
        let mut process =
            ManagedProcess::new_config("missing-bin".to_string(), "uuid".to_string(), config);

        let detached = crate::stop::testing::record_detached();
        let err = process
            .spawn_child_handle()
            .err()
            .expect("a missing binary must fail the spawn");
        assert!(
            crate::stop::io_kinds(&err).any(|k| k == std::io::ErrorKind::NotFound),
            "{err:#}"
        );
        assert_eq!(
            detached.names(),
            [std::any::type_name::<Command>()],
            "the command must be dropped off this thread"
        );
        let files: Vec<_> = detached.values().into_iter().map(|v| v.files).collect();
        assert_eq!(files, vec![vec![out_path, err_path]]);
    }

    #[tokio::test]
    async fn a_successful_spawn_detaches_the_command_holding_the_stdio_files() {
        let dir = tempfile::tempdir().unwrap();
        let (out_path, err_path) = (dir.path().join("out.log"), dir.path().join("err.log"));
        let config = ProcessConfig {
            command: "/bin/sh".to_string(),
            args: vec!["-c".to_string(), "exit 0".to_string()],
            stdout: out_path.display().to_string(),
            stderr: err_path.display().to_string(),
            ..Default::default()
        };
        let mut process =
            ManagedProcess::new_config("ok-spawn".to_string(), "uuid".to_string(), config);

        let detached = crate::stop::testing::record_detached();
        let mut handle = process.spawn_child_handle().expect("spawn must succeed");
        assert_eq!(
            detached.names(),
            [std::any::type_name::<Command>()],
            "the command holding the parent stdio fds must be dropped off this thread"
        );
        let files: Vec<_> = detached.values().into_iter().map(|v| v.files).collect();
        assert_eq!(files, vec![vec![out_path, err_path]]);
        let status = handle.wait().await.expect("wait on child");
        assert!(status.success(), "{status:?}");
    }

    #[tokio::test]
    async fn a_refused_spawn_detaches_the_command_holding_the_stdio_files() {
        // Check 1 is the request's own check and checks 2 and 3 open stdout and stderr. Check 4 is
        // the one before the lock and check 5 the one under it.
        for (checks, site) in [(3, "before the lock"), (4, "under the lock")] {
            let dir = tempfile::tempdir().unwrap();
            let (out_path, err_path) = (dir.path().join("out.log"), dir.path().join("err.log"));
            let config = ProcessConfig {
                command: "/bin/sh".to_string(),
                args: vec!["-c".to_string(), "exit 0".to_string()],
                stdout: out_path.display().to_string(),
                stderr: err_path.display().to_string(),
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
            let files: Vec<_> = detached.values().into_iter().map(|v| v.files).collect();
            assert_eq!(
                files,
                vec![vec![out_path.clone(), err_path.clone()]],
                "{site}: the discard must name both stdio files"
            );
        }
    }

    #[tokio::test]
    async fn a_refused_spawn_without_stdio_files_takes_no_discard() {
        // With no files there is no open, so check 1 is the request's own check and check 2 is the
        // one before the lock. The stop is seen by check 2.
        let config = ProcessConfig {
            command: "/bin/sh".to_string(),
            args: vec!["-c".to_string(), "exit 0".to_string()],
            stdout: "null".to_string(),
            stderr: "inherit".to_string(),
            ..Default::default()
        };
        let mut process =
            ManagedProcess::new_config("no-files".to_string(), "uuid".to_string(), config);

        let _stop = crate::stop::testing::stop_after(1);
        let detached = crate::stop::testing::record_detached();
        let err = process
            .spawn_child_handle()
            .err()
            .expect("a stop must refuse the spawn");
        assert!(
            format!("{err:#}").contains("starting the process"),
            "{err:#}"
        );
        assert!(
            detached.names().is_empty(),
            "a command with no stdio files must not take a discard: {:?}",
            detached.names()
        );
    }
}
