// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! dd-procmgrd's own logging, configured from the Agent's `datadog.yaml`.
//!
//! `log_level`, `log_file_max_size`, `log_file_max_rolls`, `log_to_console` and
//! `disable_file_logging` resolve like every other Agent setting that procmgr reads (fleet
//! policy, then `DD_*` environment, then the file; see [`crate::config_gate`]), and mean what
//! they mean for the Agent:
//!
//! * `log_level`: `trace`, `debug`, `info`, `warn` (or `warning`), `error`, `critical`
//!   (procmgr has no level above `error`, so it reads as `error`) and `off`. The Agent's
//!   per-package form (`warn,./pkg/foo/...=debug`) is accepted, and only its bare level
//!   applies, since procmgr has no packages to select.
//! * `log_file_max_size`: `10Mb`, `10MB`, `1 GB`, or a byte count. Default `10Mb`.
//! * `log_file_max_rolls`: rolled files to keep, `0` for no limit. Default `1`.
//! * `log_to_console`: whether stdout gets the logs besides the file. Default `true`. A record
//!   the file did not take still goes to stdout, so `false` never loses one. Unlike the
//!   Agent, a scalar value that is not a boolean is not read as `false`: it is reported and
//!   the default is used, since `false` would hide the logs. A value that is not a scalar (a
//!   list or a map) is treated as unset, like for every other setting here.
//! * `disable_file_logging`: on Linux and macOS, `true` leaves stdout as the only output, and
//!   wins over `DD_PM_LOG_FILE`. Same reading of a bad value as `log_to_console`: reported, and
//!   the file stays on. Windows ignores it (an invalid value is still reported there).
//!
//! On Linux and macOS the file is `dd-procmgr.log` in the default log directory of the Agent
//! (see `unix_log_file`). It is a fixed path: it does not follow a custom `log_file` or
//! `DD_COMMON_ROOT`, so a flare, which collects the directories the Agent logs to, only
//! includes it when the Agent logs to the default one. `DD_PM_LOG_FILE` replaces the path, and
//! an empty value turns the file off. On Windows the service passes its own path.
//!
//! The settings are read once at startup. Logging is not up yet while they are read, so a
//! value that cannot be used, and a file that cannot be read or parsed, are held and
//! reported through the logger afterwards.

#[cfg(not(windows))]
use std::ffi::OsStr;
use std::path::{Path, PathBuf};

use log::LevelFilter;

use crate::{agent_yaml, config_gate};

const DEFAULT_MAX_SIZE: u64 = 10 << 20;
const DEFAULT_MAX_ROLLS: u32 = 1;
/// The schema's upper bound for `log_file_max_rolls`.
const MAX_ROLLS_LIMIT: u32 = 1000;

/// Logging settings resolved from the Agent configuration.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) struct LogSettings {
    pub level: LevelFilter,
    pub rotation: dd_agent_log::Rotation,
    pub console: bool,
    /// `false` when `disable_file_logging` is set: no log file on Linux and macOS.
    pub file_logging: bool,
}

impl Default for LogSettings {
    fn default() -> Self {
        Self {
            level: LevelFilter::Info,
            rotation: dd_agent_log::Rotation {
                max_size: DEFAULT_MAX_SIZE,
                max_rolls: DEFAULT_MAX_ROLLS,
            },
            console: true,
            file_logging: true,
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

/// The file dd-procmgrd appends its logs to on Linux and macOS, in the Agent's default log
/// directory: `/var/log/datadog/dd-procmgr.log` on Linux and `<install dir>/logs/dd-procmgr.log`
/// on macOS (the launchd plist sets `DD_INSTALL_DIR`, and `/opt/datadog-agent` is the default).
///
/// `DD_PM_LOG_FILE` is a supported override: it replaces the path, and an empty value turns
/// the file off, leaving stdout only. A path that cannot be opened (or that is a symbolic link
/// or has several hard links, which the logger refuses because the daemon can run as root) is
/// reported on stderr and the daemon carries on with stdout only. Windows does not use this:
/// the service names its own file.
#[cfg(not(windows))]
pub fn unix_log_file() -> Option<PathBuf> {
    log_file_in(
        std::env::var_os("DD_PM_LOG_FILE").as_deref(),
        std::env::var_os("DD_INSTALL_DIR").as_deref(),
    )
}

#[cfg(not(windows))]
fn log_file_in(override_path: Option<&OsStr>, install_dir: Option<&OsStr>) -> Option<PathBuf> {
    match override_path {
        Some(path) if path.is_empty() => None,
        Some(path) => Some(PathBuf::from(path)),
        None => Some(default_log_file_in(install_dir)),
    }
}

#[cfg(target_os = "macos")]
fn default_log_file_in(install_dir: Option<&OsStr>) -> PathBuf {
    let dir = install_dir
        .filter(|dir| !dir.is_empty())
        .unwrap_or(OsStr::new("/opt/datadog-agent"));
    Path::new(dir).join("logs").join("dd-procmgr.log")
}

#[cfg(all(not(windows), not(target_os = "macos")))]
fn default_log_file_in(_install_dir: Option<&OsStr>) -> PathBuf {
    PathBuf::from("/var/log/datadog/dd-procmgr.log")
}

/// Initializes the process logger with the configured level, rotation and console output.
///
/// `log_file` is the file to append to besides stdout, `None` for stdout only. Rotation
/// applies to that file, so it has no effect without one, and `log_to_console: false` has
/// no effect either: stdout is then the only place to log to. At `log_level: off` the file
/// is not opened.
pub fn init(log_file: Option<PathBuf>) -> Result<(), log::SetLoggerError> {
    init_from(&agent_config_path(), log_file)
}

fn init_from(config_path: &Path, log_file: Option<PathBuf>) -> Result<(), log::SetLoggerError> {
    let (settings, problems) = resolve(config_path);
    // `disable_file_logging` is ignored on Windows, where the service names its own file.
    let log_file = log_file_for(settings.level, log_file)
        .filter(|_| cfg!(windows) || settings.file_logging);
    let requested_file = log_file.as_ref().map(|path| path.display().to_string());
    dd_agent_log::init(dd_agent_log::LogConfig {
        logger_name: "PROCMGR",
        // `log::Level` has no `Off`, so the logger passes everything it is given and the
        // global filter below decides what is logged.
        level: log::Level::Trace,
        log_file,
        rotation: Some(settings.rotation),
        console: settings.console,
    })?;

    // Before the filter is lowered, so `log_level: error` does not hide that another
    // setting was ignored.
    for problem in deferred_warnings(settings.level, problems) {
        log::warn!("{problem}");
    }
    log::set_max_level(settings.level);

    // The values may come from fleet policy, the environment or the file, so this does not
    // name a source.
    // It says the file was asked for, not that it opened: a failure is on stderr.
    if let Some(path) = requested_file {
        let rotation = if settings.rotation.max_size == 0 {
            "disabled".to_owned()
        } else {
            let keep = match settings.rotation.max_rolls {
                0 => "all".to_owned(),
                n => n.to_string(),
            };
            format!(
                "at {} bytes, keeping {keep} rolled files",
                settings.rotation.max_size
            )
        };
        let console = if settings.console { "on" } else { "off" };
        log::debug!(
            "logging configured: level {}, log file {path} requested, rotation {rotation}, \
             console {console}",
            settings.level
        );
    } else {
        log::debug!("logging configured: level {}", settings.level);
    }
    Ok(())
}

/// The log file to hand the logger. `off` asked for silence, so the file is not opened: a
/// failed open is reported on stderr by `dd_agent_log`, outside the logger, so the level
/// filter cannot hide it.
fn log_file_for(level: LevelFilter, log_file: Option<PathBuf>) -> Option<PathBuf> {
    if level == LevelFilter::Off {
        None
    } else {
        log_file
    }
}

/// The messages to report once the logger is up. `off` asked for silence, so it gets none.
fn deferred_warnings(level: LevelFilter, problems: Vec<String>) -> Vec<String> {
    if level == LevelFilter::Off {
        Vec::new()
    } else {
        problems
    }
}

/// Reads the settings, with a message for each value that had to fall back to a default
/// and for each config file that could not be read or parsed.
fn resolve(config_path: &Path) -> (LogSettings, Vec<String>) {
    let ([level, max_size, max_rolls, console, disable_file], file_problems) =
        config_gate::resolve_agent_strings(
            &config_path.to_string_lossy(),
            [
                "log_level",
                "log_file_max_size",
                "log_file_max_rolls",
                "log_to_console",
                "disable_file_logging",
            ],
        );
    let mut malformed = Vec::new();
    let level = setting_text("log_level", level, &mut malformed);
    let max_size = setting_text("log_file_max_size", max_size, &mut malformed);
    let max_rolls = setting_text("log_file_max_rolls", max_rolls, &mut malformed);
    let console = setting_text("log_to_console", console, &mut malformed);
    let disable_file = setting_text("disable_file_logging", disable_file, &mut malformed);

    let (mut settings, mut problems) = settings_from(level, max_size, max_rolls);
    settings.console = flag("log_to_console", console, settings.console, &mut problems);
    settings.file_logging = !flag("disable_file_logging", disable_file, false, &mut problems);
    let problems = file_problems
        .into_iter()
        .map(|problem| format!("{problem}, so its logging settings were not applied"))
        .chain(malformed)
        .chain(problems)
        .collect();
    (settings, problems)
}

/// The text of a setting, or `None` to use its default. A mapping or sequence is reported
/// here: it is not a value, and the lower-priority sources were not consulted for it.
fn setting_text(
    key: &str,
    setting: config_gate::StringSetting,
    problems: &mut Vec<String>,
) -> Option<String> {
    match setting {
        config_gate::StringSetting::Unset => None,
        config_gate::StringSetting::Set(text) => Some(text),
        config_gate::StringSetting::Malformed => {
            problems.push(format!(
                "{key} must be a single value, not a mapping or list, using its default"
            ));
            None
        }
    }
}

/// A boolean setting. Unset or empty is `default`. Text that is not a boolean is not read as
/// `false` like the Agent does: it is reported and `default` is used, so a typo cannot turn
/// off the console or the file by accident.
fn flag(name: &str, text: Option<String>, default: bool, problems: &mut Vec<String>) -> bool {
    let Some(text) = text.filter(|text| !text.trim().is_empty()) else {
        return default;
    };
    agent_yaml::parse_bool_string(text.trim()).unwrap_or_else(|| {
        problems.push(format!("invalid {name} {text:?}, using {default}"));
        default
    })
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

/// `ParseLevelRules` in `pkg/util/log/types`: a comma-separated list of at most one bare
/// level and any number of `<package pattern>=<level>` overrides, with empty entries
/// ignored. procmgr has no packages to select, so the overrides are checked and then
/// ignored: the bare level applies, `info` when there is none, as in the Agent.
///
/// `None` for anything the Agent would reject: nothing but empty entries, a second bare
/// level, an empty pattern, or a level that is not one of the Agent's.
fn parse_level(text: &str) -> Option<LevelFilter> {
    let mut default = None;
    let mut instructions = 0;
    for instruction in text.split(',').map(str::trim).filter(|i| !i.is_empty()) {
        instructions += 1;
        match instruction.split_once('=') {
            None => {
                if default.is_some() {
                    return None;
                }
                default = Some(parse_single_level(instruction)?);
            }
            Some((pattern, level)) => {
                if pattern.trim().is_empty() {
                    return None;
                }
                parse_single_level(level)?;
            }
        }
    }
    (instructions > 0).then_some(default.unwrap_or(LevelFilter::Info))
}

/// `ValidateLogLevel` in `pkg/util/log/types`, onto the levels the `log` crate has.
fn parse_single_level(text: &str) -> Option<LevelFilter> {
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
    fn a_malformed_fleet_value_uses_the_default_and_does_not_fall_through() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_file_max_size: 2MB\n").unwrap();
        let fleet = dir.path().join("fleet");
        std::fs::create_dir(&fleet).unwrap();
        std::fs::write(fleet.join("datadog.yaml"), "log_file_max_size: [10Mb]\n").unwrap();
        // SAFETY: the env guard is held, and it clears the name again on drop.
        unsafe { std::env::set_var("DD_FLEET_POLICIES_DIR", &fleet) };
        config_gate::set_test_agent_service_env(Some(
            [("DD_LOG_FILE_MAX_SIZE".to_owned(), "0".to_owned())].into(),
        ));

        let (settings, problems) = resolve(&path);
        config_gate::set_test_agent_service_env(None);

        assert_eq!(settings.rotation.max_size, DEFAULT_MAX_SIZE);
        assert_eq!(problems.len(), 1, "{problems:?}");
        assert!(problems[0].contains("log_file_max_size"), "{problems:?}");
    }

    #[test]
    fn a_malformed_file_value_uses_the_default_and_does_not_fall_through() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_level: {debug: true}\n").unwrap();

        let (settings, problems) = resolve(&path);

        assert_eq!(settings.level, LevelFilter::Info);
        assert_eq!(problems.len(), 1, "{problems:?}");
        assert!(problems[0].contains("log_level"), "{problems:?}");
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

    #[test]
    fn the_process_environment_overrides_the_file() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_level: info\n").unwrap();
        // SAFETY: the env guard is held, and it clears the name again on drop.
        unsafe { std::env::set_var("DD_LOG_LEVEL", "warn") };

        assert_eq!(resolve(&path).0.level, LevelFilter::Warn);
    }

    #[test]
    fn fleet_policy_outranks_the_environment_and_the_file() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_level: info\nlog_file_max_rolls: 2\n").unwrap();
        let fleet = dir.path().join("fleet");
        std::fs::create_dir(&fleet).unwrap();
        std::fs::write(
            fleet.join("datadog.yaml"),
            "log_level: error\nlog_file_max_rolls: 9\n",
        )
        .unwrap();
        // SAFETY: the env guard is held, and it clears the name again on drop.
        unsafe { std::env::set_var("DD_FLEET_POLICIES_DIR", &fleet) };
        config_gate::set_test_agent_service_env(Some(
            [
                ("DD_LOG_LEVEL".to_owned(), "trace".to_owned()),
                ("DD_LOG_FILE_MAX_ROLLS".to_owned(), "7".to_owned()),
            ]
            .into(),
        ));

        let (settings, _) = resolve(&path);
        config_gate::set_test_agent_service_env(None);

        assert_eq!(settings.level, LevelFilter::Error);
        assert_eq!(settings.rotation.max_rolls, 9);
    }

    #[test]
    fn per_package_rules_keep_the_bare_level() {
        for (text, expected) in [
            ("warn,./pkg/foo/...=debug", LevelFilter::Warn),
            ("info,pkg/a=trace,pkg/b/...=error", LevelFilter::Info),
            ("off,./x=debug", LevelFilter::Off),
            (" debug , ,", LevelFilter::Debug),
            // No bare level: the Agent's default.
            ("./pkg/foo=debug", LevelFilter::Info),
            (".=error", LevelFilter::Info),
        ] {
            assert_eq!(parse_level(text), Some(expected), "{text:?}");
        }
    }

    #[test]
    fn what_the_agent_rejects_is_rejected() {
        for text in [
            "",
            " , ",
            // Two bare levels.
            "debug,warn",
            // An empty pattern, or an empty or unknown level.
            "=debug",
            "./pkg=loud",
            "warn,./pkg=",
            "loud,./pkg=debug",
        ] {
            assert_eq!(parse_level(text), None, "{text:?}");
        }
    }

    #[test]
    fn off_does_not_open_the_log_file() {
        let path = PathBuf::from("dd-procmgr.log");

        assert_eq!(log_file_for(LevelFilter::Off, Some(path.clone())), None);
        assert_eq!(log_file_for(LevelFilter::Off, None), None);
        for level in [
            LevelFilter::Error,
            LevelFilter::Warn,
            LevelFilter::Info,
            LevelFilter::Debug,
            LevelFilter::Trace,
        ] {
            assert_eq!(log_file_for(level, Some(path.clone())), Some(path.clone()));
            assert_eq!(log_file_for(level, None), None);
        }
    }

    #[test]
    fn off_gets_no_deferred_warnings_and_every_other_level_gets_them_all() {
        let problems = vec!["first".to_owned(), "second".to_owned()];

        assert!(deferred_warnings(LevelFilter::Off, problems.clone()).is_empty());
        for level in [
            LevelFilter::Error,
            LevelFilter::Warn,
            LevelFilter::Info,
            LevelFilter::Debug,
            LevelFilter::Trace,
        ] {
            assert_eq!(deferred_warnings(level, problems.clone()), problems);
        }
    }

    #[test]
    fn the_console_is_on_unless_log_to_console_says_otherwise() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");

        std::fs::write(&path, "log_level: info\n").unwrap();
        assert!(resolve(&path).0.console);

        for (text, expected) in [
            ("false", false),
            ("true", true),
            ("\"0\"", false),
            ("\"T\"", true),
        ] {
            std::fs::write(&path, format!("log_to_console: {text}\n")).unwrap();

            let (settings, problems) = resolve(&path);

            assert_eq!(settings.console, expected, "{text}");
            assert!(problems.is_empty(), "{text}: {problems:?}");
        }
    }

    #[test]
    fn the_process_environment_overrides_log_to_console_in_the_file() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_to_console: true\n").unwrap();
        // SAFETY: the env guard is held, and it clears the name again on drop.
        unsafe { std::env::set_var("DD_LOG_TO_CONSOLE", "false") };

        assert!(!resolve(&path).0.console);
    }

    /// The Agent reads text that is not a boolean as `false`. Here that would hide the logs,
    /// so the console stays on and the value is reported.
    #[test]
    fn an_unusable_log_to_console_keeps_the_console_on_and_is_reported() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_to_console: sometimes\n").unwrap();

        let (settings, problems) = resolve(&path);

        assert!(settings.console);
        assert_eq!(problems.len(), 1, "{problems:?}");
        assert!(problems[0].contains("log_to_console"), "{problems:?}");
    }

    #[cfg(not(windows))]
    #[test]
    fn the_unix_log_file_is_next_to_the_agents_logs() {
        #[cfg(target_os = "macos")]
        {
            let default = Some(PathBuf::from("/opt/datadog-agent/logs/dd-procmgr.log"));
            assert_eq!(log_file_in(None, None), default);
            assert_eq!(log_file_in(None, Some(OsStr::new(""))), default);
            assert_eq!(
                log_file_in(None, Some(OsStr::new("/Applications/datadog"))),
                Some(PathBuf::from("/Applications/datadog/logs/dd-procmgr.log"))
            );
        }
        #[cfg(not(target_os = "macos"))]
        {
            // Linux does not look at the install dir: the logs are under /var/log/datadog.
            for install_dir in [None, Some(""), Some("/opt/datadog-agent")] {
                assert_eq!(
                    log_file_in(None, install_dir.map(OsStr::new)),
                    Some(PathBuf::from("/var/log/datadog/dd-procmgr.log"))
                );
            }
        }
    }

    #[cfg(not(windows))]
    #[test]
    fn dd_pm_log_file_replaces_the_default_and_an_empty_one_turns_the_file_off() {
        let install_dir = Some(OsStr::new("/opt/datadog-agent"));
        assert_eq!(
            log_file_in(Some(OsStr::new("/tmp/pm.log")), install_dir),
            Some(PathBuf::from("/tmp/pm.log"))
        );
        assert_eq!(log_file_in(Some(OsStr::new("")), install_dir), None);
    }

    /// A path that is not UTF-8 is still a path: it must not fall back to the default.
    #[cfg(unix)]
    #[test]
    fn a_non_utf8_dd_pm_log_file_is_kept() {
        use std::os::unix::ffi::OsStrExt;
        let path = OsStr::from_bytes(b"/tmp/pm-\xff.log");

        assert_eq!(log_file_in(Some(path), None), Some(PathBuf::from(path)));
    }

    #[test]
    fn disable_file_logging_turns_the_file_off_and_a_bad_value_does_not() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");

        std::fs::write(&path, "log_level: info\n").unwrap();
        assert!(resolve(&path).0.file_logging);

        std::fs::write(&path, "disable_file_logging: true\n").unwrap();
        let (settings, problems) = resolve(&path);
        assert!(!settings.file_logging);
        assert!(problems.is_empty(), "{problems:?}");

        std::fs::write(&path, "disable_file_logging: nope\n").unwrap();
        let (settings, problems) = resolve(&path);
        assert!(settings.file_logging, "a typo must not turn the file off");
        assert_eq!(problems.len(), 1, "{problems:?}");
        assert!(problems[0].contains("disable_file_logging"), "{problems:?}");
    }

    #[test]
    fn the_environment_turns_the_file_off_over_datadog_yaml() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "disable_file_logging: false\n").unwrap();
        // SAFETY: the env guard is held, and it clears the name again on drop.
        unsafe { std::env::set_var("DD_DISABLE_FILE_LOGGING", "true") };

        assert!(!resolve(&path).0.file_logging);
    }

    #[test]
    fn fleet_policy_outranks_the_environment_for_log_to_console() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_to_console: true\n").unwrap();
        let fleet = dir.path().join("fleet");
        std::fs::create_dir(&fleet).unwrap();
        std::fs::write(fleet.join("datadog.yaml"), "log_to_console: false\n").unwrap();
        // SAFETY: the env guard is held, and it clears the names again on drop.
        unsafe {
            std::env::set_var("DD_FLEET_POLICIES_DIR", &fleet);
            std::env::set_var("DD_LOG_TO_CONSOLE", "true");
        }

        assert!(!resolve(&path).0.console);
    }

    #[test]
    fn empty_and_whitespace_log_to_console_count_as_unset() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        for text in ["\"\"", "\"  \""] {
            std::fs::write(&path, format!("log_to_console: {text}\n")).unwrap();

            let (settings, problems) = resolve(&path);

            assert!(settings.console, "{text}");
            assert!(problems.is_empty(), "{text}: {problems:?}");
        }
    }

    /// Plain `yes`, `no`, `on` and `off` are booleans to the YAML parser, as they are to the
    /// Agent, and the quoted spellings are those of `strconv.ParseBool`. Text that is neither
    /// is reported and keeps the console on (see the test above).
    #[test]
    fn log_to_console_reads_the_agents_boolean_spellings() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        for (text, expected) in [
            ("\"1\"", true),
            ("\"t\"", true),
            ("\"TRUE\"", true),
            ("\"0\"", false),
            ("\"f\"", false),
            ("\"False\"", false),
            ("yes", true),
            ("on", true),
            ("no", false),
            ("off", false),
        ] {
            std::fs::write(&path, format!("log_to_console: {text}\n")).unwrap();

            let (settings, problems) = resolve(&path);

            assert_eq!(settings.console, expected, "{text}");
            assert!(problems.is_empty(), "{text}: {problems:?}");
        }
    }

    #[test]
    fn a_bad_log_to_console_does_not_discard_the_other_settings() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(
            &path,
            "log_to_console: sometimes\nlog_level: debug\nlog_file_max_size: 2MB\nlog_file_max_rolls: 4\n",
        )
        .unwrap();

        let (settings, problems) = resolve(&path);

        assert!(settings.console);
        assert_eq!(settings.level, LevelFilter::Debug);
        assert_eq!(settings.rotation.max_size, 2 << 20);
        assert_eq!(settings.rotation.max_rolls, 4);
        assert_eq!(problems.len(), 1, "{problems:?}");
    }
}
