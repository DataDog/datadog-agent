// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use anyhow::Context;
use std::path::PathBuf;

pub mod agent_yaml;
#[cfg(test)]
mod aio_catalog;
mod clock;
pub mod command;
pub mod config;
pub mod config_gate;
#[cfg(test)]
mod darwin_catalog;
pub mod env;
#[cfg(all(test, windows))]
mod fleet_data_plane_template;
#[cfg(all(test, windows))]
mod fleet_process_template;
#[cfg(all(test, windows))]
mod fleet_security_template;
#[cfg(all(test, windows))]
mod fleet_sysprobe_template;
#[cfg(all(test, windows))]
mod fleet_template_support;
#[cfg(all(test, windows))]
mod fleet_trace_template;
pub mod grpc;
mod handle;
pub mod logging;
pub mod manager;
pub mod ordering;
pub mod platform;
pub mod process;
#[cfg(windows)]
pub mod service;
pub mod shutdown;
mod spawn;
pub mod state;
mod stop;
#[cfg(any(test, feature = "test-helpers"))]
pub mod test_helpers;
pub mod transport;
pub mod uuid_gen;

/// Platform-specific hooks around the shared daemon boot lifecycle.
pub(crate) trait DaemonHost {
    fn log_file(&self) -> Option<PathBuf>;
    fn startup_message(&self) -> &'static str;
    fn before_runtime(&mut self) -> anyhow::Result<()> {
        Ok(())
    }
    fn on_runtime_ready(&mut self) {}
    fn on_exit(&mut self, _result: &anyhow::Result<i32>) {}
}

/// Entry point for the `dd-procmgrd` daemon binary.
pub fn run() -> anyhow::Result<i32> {
    platform::run_daemon()
}

pub(crate) fn run_with_host(host: &mut impl DaemonHost) -> anyhow::Result<i32> {
    run_with_host_inner(
        host,
        |log_file| logging::init(log_file).context("failed to initialize logging"),
        |runtime| runtime.block_on(manager::ProcessManager::run_from_env()),
    )
}

fn run_with_host_inner(
    host: &mut impl DaemonHost,
    init_logging: impl FnOnce(Option<PathBuf>) -> anyhow::Result<()>,
    run_manager: impl FnOnce(&tokio::runtime::Runtime) -> anyhow::Result<i32>,
) -> anyhow::Result<i32> {
    init_logging(host.log_file())?;
    log::info!("{}", host.startup_message());
    host.before_runtime()?;
    let runtime = tokio::runtime::Runtime::new().context("failed to create tokio runtime")?;
    host.on_runtime_ready();
    let result = run_manager(&runtime);
    host.on_exit(&result);
    result
}

#[cfg(test)]
mod daemon_host_tests {
    use super::*;
    use std::cell::RefCell;
    use std::rc::Rc;

    struct RecordingHost {
        log_file: Option<PathBuf>,
        before_runtime_err: Option<&'static str>,
        /// Shared with the closures, which run while the host is mutably borrowed.
        events: Rc<RefCell<Vec<&'static str>>>,
        exit_code: Option<i32>,
        saw_error: bool,
    }

    impl DaemonHost for RecordingHost {
        fn log_file(&self) -> Option<PathBuf> {
            self.log_file.clone()
        }

        fn startup_message(&self) -> &'static str {
            "test starting"
        }

        fn before_runtime(&mut self) -> anyhow::Result<()> {
            self.events.borrow_mut().push("before_runtime");
            if let Some(msg) = self.before_runtime_err {
                anyhow::bail!("{msg}");
            }
            Ok(())
        }

        fn on_runtime_ready(&mut self) {
            self.events.borrow_mut().push("runtime_ready");
        }

        fn on_exit(&mut self, result: &anyhow::Result<i32>) {
            self.events.borrow_mut().push("exit");
            match result {
                Ok(code) => self.exit_code = Some(*code),
                Err(_) => self.saw_error = true,
            }
        }
    }

    #[test]
    fn run_with_host_invokes_lifecycle_hooks_in_order() {
        let expected_log = Some(PathBuf::from("/tmp/test.log"));
        let mut host = RecordingHost {
            log_file: expected_log.clone(),
            before_runtime_err: None,
            events: Rc::default(),
            exit_code: None,
            saw_error: false,
        };
        let events = Rc::clone(&host.events);
        let mut seen_log = None;

        let code = run_with_host_inner(
            &mut host,
            |log_file| {
                events.borrow_mut().push("init_logging");
                seen_log = log_file;
                Ok(())
            },
            |_rt| {
                events.borrow_mut().push("run_manager");
                Ok(42)
            },
        )
        .expect("run should succeed");

        assert_eq!(code, 42);
        assert_eq!(seen_log, expected_log);
        assert_eq!(
            *events.borrow(),
            [
                "init_logging",
                "before_runtime",
                "runtime_ready",
                "run_manager",
                "exit"
            ]
        );
        assert_eq!(host.exit_code, Some(42));
        assert!(!host.saw_error);
    }

    #[test]
    fn run_with_host_stops_when_logging_init_fails() {
        let mut host = RecordingHost {
            log_file: None,
            before_runtime_err: None,
            events: Rc::default(),
            exit_code: None,
            saw_error: false,
        };

        let err = run_with_host_inner(
            &mut host,
            |_| anyhow::bail!("logger already set"),
            |_rt| panic!("manager should not run when logging init fails"),
        )
        .unwrap_err();

        assert!(err.to_string().contains("logger already set"));
        assert!(host.events.borrow().is_empty());
    }

    #[test]
    fn run_with_host_stops_when_before_runtime_fails() {
        let mut host = RecordingHost {
            log_file: None,
            before_runtime_err: Some("ctrl handler failed"),
            events: Rc::default(),
            exit_code: None,
            saw_error: false,
        };

        let err = run_with_host_inner(
            &mut host,
            |_| Ok(()),
            |_rt| panic!("manager should not run when before_runtime fails"),
        )
        .unwrap_err();

        assert!(err.to_string().contains("ctrl handler failed"));
        assert_eq!(*host.events.borrow(), ["before_runtime"]);
    }

    #[test]
    fn run_with_host_invokes_on_exit_when_manager_fails() {
        let mut host = RecordingHost {
            log_file: None,
            before_runtime_err: None,
            events: Rc::default(),
            exit_code: None,
            saw_error: false,
        };

        let err = run_with_host_inner(&mut host, |_| Ok(()), |_rt| anyhow::bail!("manager failed"))
            .unwrap_err();

        assert!(err.to_string().contains("manager failed"));
        assert_eq!(
            *host.events.borrow(),
            ["before_runtime", "runtime_ready", "exit"]
        );
        assert!(host.saw_error);
    }
}
