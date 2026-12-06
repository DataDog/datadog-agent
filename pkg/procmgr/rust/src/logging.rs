// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! dd-procmgrd's own logging, configured from the Agent's `datadog.yaml`.
//!
//! `log_level`, `log_file_max_size` and `log_file_max_rolls` resolve like the Agent's
//! settings of the same name (fleet policy, then `DD_*` env, then the file, then the
//! schema default), so dd-procmgr's log follows the same config as the other Agent logs.
//! They are read once at startup, before the logger exists, so a `datadog.yaml` that does
//! not parse is reported by the first config gate that reads it rather than here.

use std::path::{Path, PathBuf};

use anyhow::{Context, Result};
use log::{LevelFilter, warn};

use crate::config_gate;
use crate::platform;

const LOGGER_NAME: &str = "PROCMGR";

#[derive(Debug, PartialEq)]
struct LogSettings {
    level: LevelFilter,
    max_size: u64,
    max_rolls: usize,
    /// Values that could not be used, reported once the logger is up.
    rejected: Vec<String>,
}

/// Initializes the logger, writing to `log_file` as well as stdout when set.
pub fn init(log_file: Option<PathBuf>) -> Result<()> {
    let settings = resolve(platform::agent_config_file().as_deref());
    dd_agent_log::init(dd_agent_log::LogConfig {
        logger_name: LOGGER_NAME,
        level: settings.level,
        log_file,
        log_file_max_size: settings.max_size,
        log_file_max_rolls: settings.max_rolls,
    })
    .context("failed to initialize logging")?;
    for rejected in &settings.rejected {
        warn!("{rejected}");
    }
    Ok(())
}

fn resolve(agent_config: Option<&Path>) -> LogSettings {
    let agent_config = agent_config.map(|path| path.to_string_lossy());
    let [level, max_size, max_rolls] = config_gate::resolve_agent_strings(
        agent_config.as_deref(),
        ["log_level", "log_file_max_size", "log_file_max_rolls"],
    );
    let mut rejected = Vec::new();

    let level = match level {
        None => LevelFilter::Info,
        Some(text) => dd_agent_log::parse_log_level(&text).unwrap_or_else(|| {
            rejected.push(format!("unknown log_level {text:?}, using info"));
            LevelFilter::Info
        }),
    };

    // An unparseable size is 0, which rolls on every write, as it does for the Agent.
    let max_size = max_size.map_or(dd_agent_log::DEFAULT_LOG_FILE_MAX_SIZE, |text| {
        dd_agent_log::parse_size_in_bytes(&text)
    });

    // Go reads this with `GetInt`, so an unparseable value is 0, which keeps every roll.
    // A negative value wraps to a huge `uint` there, which also never deletes a roll.
    let max_rolls = match max_rolls {
        None => dd_agent_log::DEFAULT_LOG_FILE_MAX_ROLLS,
        Some(text) => text.trim().parse::<i64>().map_or_else(
            |_| {
                rejected.push(format!(
                    "invalid log_file_max_rolls {text:?}, keeping every rolled file"
                ));
                0
            },
            |rolls| usize::try_from(rolls).unwrap_or(0),
        ),
    };

    LogSettings {
        level,
        max_size,
        max_rolls,
        rejected,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const ENV_VARS: [&str; 3] = [
        "DD_LOG_LEVEL",
        "DD_LOG_FILE_MAX_SIZE",
        "DD_LOG_FILE_MAX_ROLLS",
    ];

    /// Holds the gate env lock and clears the logging variables on both ends.
    struct LogEnv {
        _guard: config_gate::TestEnvGuard,
    }

    impl LogEnv {
        fn new() -> Self {
            let guard = config_gate::test_env_guard();
            clear_log_env();
            Self { _guard: guard }
        }

        fn set(&self, name: &str, value: &str) {
            // SAFETY: the gate env lock is held for the lifetime of `self`.
            unsafe { std::env::set_var(name, value) };
        }
    }

    impl Drop for LogEnv {
        fn drop(&mut self) {
            clear_log_env();
        }
    }

    fn clear_log_env() {
        for name in ENV_VARS {
            // SAFETY: only called while the gate env lock is held.
            unsafe { std::env::remove_var(name) };
        }
    }

    fn write_agent_config(dir: &tempfile::TempDir, contents: &str) -> PathBuf {
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, contents).unwrap();
        path
    }

    fn settings(level: LevelFilter, max_size: u64, max_rolls: usize) -> LogSettings {
        LogSettings {
            level,
            max_size,
            max_rolls,
            rejected: Vec::new(),
        }
    }

    #[test]
    fn schema_defaults_without_config() {
        let _env = LogEnv::new();
        assert_eq!(
            resolve(None),
            settings(
                LevelFilter::Info,
                dd_agent_log::DEFAULT_LOG_FILE_MAX_SIZE,
                dd_agent_log::DEFAULT_LOG_FILE_MAX_ROLLS,
            )
        );
    }

    #[test]
    fn missing_file_uses_defaults() {
        let _env = LogEnv::new();
        let dir = tempfile::tempdir().unwrap();
        assert_eq!(
            resolve(Some(&dir.path().join("datadog.yaml"))),
            settings(
                LevelFilter::Info,
                dd_agent_log::DEFAULT_LOG_FILE_MAX_SIZE,
                dd_agent_log::DEFAULT_LOG_FILE_MAX_ROLLS,
            )
        );
    }

    #[test]
    fn reads_settings_from_datadog_yaml() {
        let _env = LogEnv::new();
        let dir = tempfile::tempdir().unwrap();
        let path = write_agent_config(
            &dir,
            "log_level: DEBUG\nlog_file_max_size: 5Mb\nlog_file_max_rolls: 3\n",
        );
        assert_eq!(
            resolve(Some(&path)),
            settings(LevelFilter::Debug, 5 << 20, 3)
        );
    }

    #[test]
    fn env_overrides_datadog_yaml() {
        let env = LogEnv::new();
        let dir = tempfile::tempdir().unwrap();
        let path = write_agent_config(
            &dir,
            "log_level: debug\nlog_file_max_size: 5Mb\nlog_file_max_rolls: 3\n",
        );
        env.set("DD_LOG_LEVEL", "warn");
        env.set("DD_LOG_FILE_MAX_SIZE", "1024");
        env.set("DD_LOG_FILE_MAX_ROLLS", "0");
        assert_eq!(resolve(Some(&path)), settings(LevelFilter::Warn, 1024, 0));
    }

    #[test]
    fn env_applies_without_datadog_yaml() {
        let env = LogEnv::new();
        env.set("DD_LOG_LEVEL", "trace");
        assert_eq!(
            resolve(None),
            settings(
                LevelFilter::Trace,
                dd_agent_log::DEFAULT_LOG_FILE_MAX_SIZE,
                dd_agent_log::DEFAULT_LOG_FILE_MAX_ROLLS,
            )
        );
    }

    #[test]
    fn invalid_values_are_reported() {
        let _env = LogEnv::new();
        let dir = tempfile::tempdir().unwrap();
        let path = write_agent_config(
            &dir,
            "log_level: verbose\nlog_file_max_size: lots\nlog_file_max_rolls: many\n",
        );
        let resolved = resolve(Some(&path));
        assert_eq!(resolved.level, LevelFilter::Info);
        assert_eq!(resolved.max_size, 0);
        assert_eq!(resolved.max_rolls, 0);
        assert_eq!(
            resolved.rejected,
            [
                "unknown log_level \"verbose\", using info",
                "invalid log_file_max_rolls \"many\", keeping every rolled file",
            ]
        );
    }

    #[test]
    fn negative_max_rolls_keeps_every_roll() {
        let _env = LogEnv::new();
        let dir = tempfile::tempdir().unwrap();
        let path = write_agent_config(&dir, "log_file_max_rolls: -1\n");
        assert_eq!(resolve(Some(&path)).max_rolls, 0);
    }
}
