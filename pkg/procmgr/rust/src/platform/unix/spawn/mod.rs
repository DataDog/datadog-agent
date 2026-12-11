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
use crate::spawn::SpawnRequest;

use super::{setup_process_group, spawn_registered, stderr_inheritable, stdout_inheritable};
use stdio::to_command_stdio;

impl ManagedProcess {
    pub(crate) fn spawn_child_handle(&mut self) -> Result<ProcessHandle> {
        let process_name = self.name();
        info!("[{process_name}] spawn profile: {}", self.profile());
        // Unix does not switch users, so the child runs as dd-procmgrd.
        let request = SpawnRequest::from_config(process_name, self.config(), true)?;
        let mut cmd = request.to_command(stdout_inheritable(), stderr_inheritable());
        setup_process_group(&mut cmd);
        let spawn_failed = || {
            format!(
                "[{process_name}] failed to spawn: {}",
                self.config().command
            )
        };
        // Setup above can run long enough for a stop to arrive, so check right before the spawn.
        // This check is a fast path that skips the wait for the supervised lock.
        crate::stop::refuse_if_requested("starting the process").with_context(spawn_failed)?;
        // `spawn_registered` holds the supervised lock while it runs its closure, and the reaper
        // can hold that lock for a while. A stop can arrive during that wait, so check again under
        // the lock.
        let child = spawn_registered(|| {
            crate::stop::refuse_if_requested("starting the process")?;
            cmd.spawn()
        })
        .with_context(spawn_failed)?;
        Ok(child.into_process_handle())
    }
}

impl SpawnRequest {
    pub(crate) fn to_command(&self, stdout_inheritable: bool, stderr_inheritable: bool) -> Command {
        let mut cmd = Command::new(self.command());
        cmd.args(self.args());
        cmd.env_clear();
        for (k, v) in self.env() {
            cmd.env(k, v);
        }
        if let Some(dir) = self.working_dir() {
            cmd.current_dir(dir);
        }
        cmd.stdout(to_command_stdio(self.stdout_setting(), stdout_inheritable));
        cmd.stderr(to_command_stdio(self.stderr_setting(), stderr_inheritable));
        cmd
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
}
