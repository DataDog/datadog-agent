// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! dd-procmgrd's own logging, configured from the Agent's `datadog.yaml`.
//!
//! `log_level`, `log_file_max_size` and `log_file_max_rolls` resolve like every other
//! Agent setting that procmgr reads (fleet policy, then `DD_*` environment, then the file;
//! see [`crate::config_gate`]), and mean what they mean for the Agent:
//!
//! * `log_level`: `trace`, `debug`, `info`, `warn` (or `warning`), `error`, `critical`
//!   (procmgr has no level above `error`, so it reads as `error`) and `off`.
//! * `log_file_max_size`: `10Mb`, `10MB`, `1 GB`, or a byte count. Default `10Mb`.
//! * `log_file_max_rolls`: rolled files to keep, `0` for no limit. Default `1`.
//!
//! The settings are read once at startup. Logging is not up yet while they are read, so a
//! value that cannot be used, and a file that cannot be read or parsed, are held and
//! reported through the logger afterwards.

use std::path::{Path, PathBuf};

use log::LevelFilter;

use crate::config_gate;

const DEFAULT_MAX_SIZE: u64 = 10 << 20;
const DEFAULT_MAX_ROLLS: u32 = 1;
/// The schema's upper bound for `log_file_max_rolls`.
const MAX_ROLLS_LIMIT: u32 = 1000;

/// Logging settings resolved from the Agent configuration.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) struct LogSettings {
    pub level: LevelFilter,
    pub rotation: dd_agent_log::Rotation,
}

impl Default for LogSettings {
    fn default() -> Self {
        Self {
            level: LevelFilter::Info,
            rotation: dd_agent_log::Rotation {
                max_size: DEFAULT_MAX_SIZE,
                max_rolls: DEFAULT_MAX_ROLLS,
            },
        }
    }
}

/// `datadog.yaml` as the Agent service on this platform reads it.
#[cfg(windows)]
fn agent_config_path() -> PathBuf {
    crate::platform::program_data_root().join("datadog.yaml")
}

/// `DD_CONF_DIR` is how the service definitions say where the Agent's config is: the launchd
/// plist points it at `/opt/datadog-agent/etc`, and the experiment unit at
/// `/etc/datadog-agent-exp`.
#[cfg(not(windows))]
fn agent_config_path() -> PathBuf {
    config_path_in(std::env::var("DD_CONF_DIR").ok().as_deref())
}

#[cfg(not(windows))]
fn config_path_in(conf_dir: Option<&str>) -> PathBuf {
    match conf_dir.filter(|dir| !dir.is_empty()) {
        Some(dir) => Path::new(dir).join("datadog.yaml"),
        None => PathBuf::from(DEFAULT_CONFIG_PATH),
    }
}

#[cfg(all(not(windows), target_os = "macos"))]
const DEFAULT_CONFIG_PATH: &str = "/opt/datadog-agent/etc/datadog.yaml";
#[cfg(all(not(windows), not(target_os = "macos")))]
const DEFAULT_CONFIG_PATH: &str = crate::env::AGENT_CONFIG_PATH;

/// Initializes the process logger with the configured level and rotation.
///
/// `log_file` is the file to append to besides stdout, `None` for stdout only. Rotation
/// applies to that file, so it has no effect without one.
pub fn init(log_file: Option<PathBuf>) -> Result<(), log::SetLoggerError> {
    init_from(&agent_config_path(), log_file)
}

fn init_from(config_path: &Path, log_file: Option<PathBuf>) -> Result<(), log::SetLoggerError> {
    let (settings, problems) = resolve(config_path);
    let rotates = log_file.is_some();
    dd_agent_log::init(dd_agent_log::LogConfig {
        logger_name: "PROCMGR",
        // `log::Level` has no `Off`, so the logger passes everything it is given and the
        // global filter below decides what is logged. That also lets the level move at
        // runtime without rebuilding the logger.
        level: log::Level::Trace,
        log_file,
        rotation: Some(settings.rotation),
    })?;

    // Before the filter is lowered, so `log_level: error` does not hide that another
    // setting was ignored. `off` asked for silence.
    if settings.level != LevelFilter::Off {
        for problem in problems {
            log::warn!("{problem}");
        }
    }
    log::set_max_level(settings.level);

    if rotates {
        log::debug!(
            "logging configured from {}: level {}, rotate at {} bytes keeping {} rolled files",
            config_path.display(),
            settings.level,
            settings.rotation.max_size,
            settings.rotation.max_rolls,
        );
    } else {
        log::debug!(
            "logging configured from {}: level {}",
            config_path.display(),
            settings.level
        );
    }
    Ok(())
}

/// Reads the settings, with a message for each value that had to fall back to a default
/// and for each config file that could not be read or parsed.
fn resolve(config_path: &Path) -> (LogSettings, Vec<String>) {
    let ([level, max_size, max_rolls], file_problems) = config_gate::resolve_agent_strings(
        &config_path.to_string_lossy(),
        ["log_level", "log_file_max_size", "log_file_max_rolls"],
    );
    let (settings, mut problems) = settings_from(level, max_size, max_rolls);
    problems.splice(
        0..0,
        file_problems
            .into_iter()
            .map(|problem| format!("{problem}, so its logging settings were not applied")),
    );
    (settings, problems)
}

fn settings_from(
    level: Option<String>,
    max_size: Option<String>,
    max_rolls: Option<String>,
) -> (LogSettings, Vec<String>) {
    let mut settings = LogSettings::default();
    let mut problems = Vec::new();

    if let Some(text) = level.filter(|text| !text.trim().is_empty()) {
        match parse_level(&text) {
            Some(parsed) => settings.level = parsed,
            None => problems.push(format!(
                "unknown log_level {text:?}, using {}",
                settings.level
            )),
        }
    }
    if let Some(text) = max_size.filter(|text| !text.trim().is_empty()) {
        match parse_size_in_bytes(&text) {
            Some(parsed) => settings.rotation.max_size = parsed,
            None => problems.push(format!(
                "invalid log_file_max_size {text:?}, using {} bytes",
                settings.rotation.max_size
            )),
        }
    }
    if let Some(text) = max_rolls.filter(|text| !text.trim().is_empty()) {
        match text.trim().parse::<u32>() {
            Ok(parsed) if parsed > MAX_ROLLS_LIMIT => {
                settings.rotation.max_rolls = MAX_ROLLS_LIMIT;
                problems.push(format!(
                    "log_file_max_rolls {parsed} is above the maximum, using {MAX_ROLLS_LIMIT}"
                ));
            }
            Ok(parsed) => settings.rotation.max_rolls = parsed,
            Err(_) => problems.push(format!(
                "invalid log_file_max_rolls {text:?}, using {}",
                settings.rotation.max_rolls
            )),
        }
    }
    (settings, problems)
}

/// `ValidateLogLevel` in `pkg/util/log/types`, onto the levels the `log` crate has.
fn parse_level(text: &str) -> Option<LevelFilter> {
    Some(match text.trim().to_ascii_lowercase().as_str() {
        "trace" => LevelFilter::Trace,
        "debug" => LevelFilter::Debug,
        "info" => LevelFilter::Info,
        "warn" | "warning" => LevelFilter::Warn,
        "error" | "critical" => LevelFilter::Error,
        "off" | "disabled" => LevelFilter::Off,
        _ => return None,
    })
}

/// `parseSizeInBytes` in `pkg/config/nodetreemodel/helpers.go`: an optional `b`, `kb`,
/// `mb` or `gb` suffix in any case, powers of 1024. Unlike the Agent, which reads text it
/// cannot parse, or a negative number, as `0`, this returns `None` so the caller can say
/// so and use the default: here `0` turns rotation off, and a typo must not do that.
fn parse_size_in_bytes(text: &str) -> Option<u64> {
    let text = text.trim();
    let lower = text.to_ascii_lowercase();
    let (digits, multiplier) = match lower.strip_suffix('b') {
        Some(rest) => match rest.chars().last() {
            Some('k') => (&rest[..rest.len() - 1], 1u64 << 10),
            Some('m') => (&rest[..rest.len() - 1], 1 << 20),
            Some('g') => (&rest[..rest.len() - 1], 1 << 30),
            _ => (rest, 1),
        },
        None => (lower.as_str(), 1),
    };
    digits.trim().parse::<u64>().ok()?.checked_mul(multiplier)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn levels_follow_the_agent_spellings() {
        for (text, expected) in [
            ("trace", LevelFilter::Trace),
            ("DEBUG", LevelFilter::Debug),
            (" info ", LevelFilter::Info),
            ("warn", LevelFilter::Warn),
            ("warning", LevelFilter::Warn),
            ("error", LevelFilter::Error),
            ("critical", LevelFilter::Error),
            ("off", LevelFilter::Off),
            ("disabled", LevelFilter::Off),
        ] {
            assert_eq!(parse_level(text), Some(expected), "{text:?}");
        }
        assert_eq!(parse_level("verbose"), None);
        assert_eq!(parse_level(""), None);
    }

    #[test]
    fn sizes_follow_parse_size_in_bytes() {
        for (text, expected) in [
            ("10Mb", Some(10 << 20)),
            ("10MB", Some(10 << 20)),
            ("10mb", Some(10 << 20)),
            ("1 GB", Some(1 << 30)),
            ("512kb", Some(512 << 10)),
            ("10485760", Some(10 << 20)),
            ("100b", Some(100)),
            ("  7  ", Some(7)),
            ("0", Some(0)),
            ("-1", None),
            ("-10mb", None),
            ("-+5", None),
            ("- 5", None),
            ("", None),
            ("lots", None),
            ("Mb", None),
            ("99999999999999999999gb", None),
        ] {
            assert_eq!(parse_size_in_bytes(text), expected, "{text:?}");
        }
    }

    #[test]
    fn unset_settings_use_the_agent_defaults() {
        let (settings, problems) = settings_from(None, None, None);

        assert_eq!(settings, LogSettings::default());
        assert_eq!(settings.level, LevelFilter::Info);
        assert_eq!(settings.rotation.max_size, 10 << 20);
        assert_eq!(settings.rotation.max_rolls, 1);
        assert!(problems.is_empty());
    }

    #[test]
    fn empty_values_count_as_unset() {
        let (settings, problems) =
            settings_from(Some(String::new()), Some("  ".into()), Some(String::new()));

        assert_eq!(settings, LogSettings::default());
        assert!(problems.is_empty());
    }

    #[test]
    fn configured_values_are_used() {
        let (settings, problems) =
            settings_from(Some("debug".into()), Some("1MB".into()), Some("0".into()));

        assert_eq!(settings.level, LevelFilter::Debug);
        assert_eq!(settings.rotation.max_size, 1 << 20);
        assert_eq!(settings.rotation.max_rolls, 0);
        assert!(problems.is_empty());
    }

    #[test]
    fn rolls_are_capped_at_the_schema_maximum_and_say_so() {
        let (settings, problems) = settings_from(None, None, Some("5000".into()));

        assert_eq!(settings.rotation.max_rolls, MAX_ROLLS_LIMIT);
        assert_eq!(problems.len(), 1, "{problems:?}");
        assert!(problems[0].contains("log_file_max_rolls"));
    }

    #[test]
    fn rolls_at_the_maximum_are_not_reported() {
        let (settings, problems) = settings_from(None, None, Some("1000".into()));

        assert_eq!(settings.rotation.max_rolls, 1000);
        assert!(problems.is_empty());
    }

    #[cfg(not(windows))]
    #[test]
    fn config_path_follows_dd_conf_dir() {
        assert_eq!(
            config_path_in(Some("/etc/datadog-agent-exp")),
            Path::new("/etc/datadog-agent-exp/datadog.yaml")
        );
        assert_eq!(
            config_path_in(Some("/opt/datadog-agent/etc")),
            Path::new("/opt/datadog-agent/etc/datadog.yaml")
        );
    }

    #[cfg(not(windows))]
    #[test]
    fn config_path_without_dd_conf_dir_is_the_platform_default() {
        for unset in [None, Some("")] {
            assert_eq!(config_path_in(unset), Path::new(DEFAULT_CONFIG_PATH));
        }
    }

    #[test]
    fn invalid_values_fall_back_one_by_one_and_are_reported() {
        let (settings, problems) =
            settings_from(Some("loud".into()), Some("big".into()), Some("-2".into()));

        assert_eq!(settings, LogSettings::default());
        assert_eq!(problems.len(), 3, "{problems:?}");
        assert!(problems[0].contains("log_level"));
        assert!(problems[1].contains("log_file_max_size"));
        assert!(problems[2].contains("log_file_max_rolls"));
    }

    #[test]
    fn a_bad_value_does_not_discard_the_good_ones() {
        let (settings, problems) =
            settings_from(Some("warn".into()), Some("big".into()), Some("3".into()));

        assert_eq!(settings.level, LevelFilter::Warn);
        assert_eq!(settings.rotation.max_size, 10 << 20);
        assert_eq!(settings.rotation.max_rolls, 3);
        assert_eq!(problems.len(), 1);
    }

    #[test]
    fn settings_resolve_from_datadog_yaml() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(
            &path,
            "log_level: debug\nlog_file_max_size: 2MB\nlog_file_max_rolls: 4\n",
        )
        .unwrap();

        let (settings, problems) = resolve(&path);

        assert_eq!(settings.level, LevelFilter::Debug);
        assert_eq!(settings.rotation.max_size, 2 << 20);
        assert_eq!(settings.rotation.max_rolls, 4);
        assert!(problems.is_empty());
    }

    /// The Windows quoting rule from the schema: `off` has to be quoted or YAML reads a bool.
    #[test]
    fn quoted_off_silences_procmgr() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_level: \"off\"\n").unwrap();

        assert_eq!(resolve(&path).0.level, LevelFilter::Off);
    }

    #[test]
    fn a_missing_or_unparseable_config_uses_defaults() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let broken = dir.path().join("datadog.yaml");
        std::fs::write(&broken, "log_level: [unterminated").unwrap();

        let (settings, problems) = resolve(&dir.path().join("absent.yaml"));
        assert_eq!(settings, LogSettings::default());
        assert!(
            problems.is_empty(),
            "a missing file is normal: {problems:?}"
        );

        let (settings, problems) = resolve(&broken);
        assert_eq!(settings, LogSettings::default());
        assert_eq!(problems.len(), 1, "{problems:?}");
        assert!(problems[0].starts_with("parse "), "{problems:?}");
        assert!(problems[0].contains("datadog.yaml"), "{problems:?}");
    }

    #[test]
    fn env_overrides_the_file() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_level: info\nlog_file_max_rolls: 2\n").unwrap();
        config_gate::set_test_agent_service_env(Some(
            [
                ("DD_LOG_LEVEL".to_owned(), "trace".to_owned()),
                ("DD_LOG_FILE_MAX_ROLLS".to_owned(), "7".to_owned()),
            ]
            .into(),
        ));

        let (settings, _) = resolve(&path);
        config_gate::set_test_agent_service_env(None);

        assert_eq!(settings.level, LevelFilter::Trace);
        assert_eq!(settings.rotation.max_rolls, 7);
    }
}
