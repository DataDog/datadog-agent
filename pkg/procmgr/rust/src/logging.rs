// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! dd-procmgrd's own logging, configured from the Agent's `datadog.yaml`.
//!
//! `log_level` resolves like every other Agent setting that procmgr reads (fleet policy,
//! then `DD_*` environment, then the file; see [`crate::config_gate`]), and means what it
//! means for the Agent:
//!
//! * `trace`, `debug`, `info`, `warn` (or `warning`), `error`, `critical` (procmgr has no
//!   level above `error`, so it reads as `error`) and `off`. The Agent's per-package form
//!   (`warn,./pkg/foo/...=debug`) is accepted, and only its bare level applies, since
//!   procmgr has no packages to select.
//!
//! The level is read once at startup. Logging is not up yet while it is read, so a value
//! that cannot be used, and a file that cannot be read or parsed, are held and reported
//! through the logger afterwards.

use std::path::{Path, PathBuf};

use log::LevelFilter;

use crate::config_gate;

/// The level when `log_level` is unset or unusable, as in the Agent.
const DEFAULT_LEVEL: LevelFilter = LevelFilter::Info;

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

/// Initializes the process logger at the configured level.
///
/// `log_file` is the file to append to besides stdout, `None` for stdout only.
pub fn init(log_file: Option<PathBuf>) -> Result<(), log::SetLoggerError> {
    init_from(&agent_config_path(), log_file)
}

fn init_from(config_path: &Path, log_file: Option<PathBuf>) -> Result<(), log::SetLoggerError> {
    let (level, problems) = resolve(config_path);
    dd_agent_log::init(dd_agent_log::LogConfig {
        logger_name: "PROCMGR",
        // `log::Level` has no `Off`, so the logger passes everything it is given and the
        // global filter below decides what is logged.
        level: log::Level::Trace,
        log_file,
    })?;

    // Before the filter is lowered, so `log_level: error` does not hide a problem report
    // that is at error level.
    for problem in deferred_warnings(level, problems) {
        log::warn!("{problem}");
    }
    log::set_max_level(level);

    // The value may come from fleet policy, the environment or the file, so this does not
    // name a source.
    log::debug!("logging configured: level {level}");
    Ok(())
}

/// The messages to report once the logger is up. `off` asked for silence, so it gets none.
fn deferred_warnings(level: LevelFilter, problems: Vec<String>) -> Vec<String> {
    if level == LevelFilter::Off {
        Vec::new()
    } else {
        problems
    }
}

/// Reads the level, with a message for an unusable value and for a config file that could
/// not be read or parsed.
fn resolve(config_path: &Path) -> (LevelFilter, Vec<String>) {
    let ([level], file_problems) =
        config_gate::resolve_agent_strings(&config_path.to_string_lossy(), ["log_level"]);
    let (level, mut problems) = level_from(level);
    problems.splice(
        0..0,
        file_problems
            .into_iter()
            .map(|problem| format!("{problem}, so its log_level was not applied")),
    );
    (level, problems)
}

fn level_from(text: Option<String>) -> (LevelFilter, Vec<String>) {
    match text.filter(|text| !text.trim().is_empty()) {
        None => (DEFAULT_LEVEL, Vec::new()),
        Some(text) => match parse_level(&text) {
            Some(level) => (level, Vec::new()),
            None => (
                DEFAULT_LEVEL,
                vec![format!("unknown log_level {text:?}, using {DEFAULT_LEVEL}")],
            ),
        },
    }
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
    (instructions > 0).then_some(default.unwrap_or(DEFAULT_LEVEL))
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
    fn unset_level_is_info() {
        let (level, problems) = level_from(None);

        assert_eq!(level, LevelFilter::Info);
        assert!(problems.is_empty());
    }

    #[test]
    fn empty_value_counts_as_unset() {
        let (level, problems) = level_from(Some("   ".into()));

        assert_eq!(level, LevelFilter::Info);
        assert!(problems.is_empty());
    }

    #[test]
    fn an_unknown_level_falls_back_to_info_and_is_reported() {
        let (level, problems) = level_from(Some("loud".into()));

        assert_eq!(level, LevelFilter::Info);
        assert_eq!(problems.len(), 1, "{problems:?}");
        assert!(problems[0].contains("log_level"), "{problems:?}");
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
    fn level_resolves_from_datadog_yaml() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_level: debug\n").unwrap();

        let (level, problems) = resolve(&path);

        assert_eq!(level, LevelFilter::Debug);
        assert!(problems.is_empty());
    }

    /// The Windows quoting rule from the schema: `off` has to be quoted or YAML reads a bool.
    #[test]
    fn quoted_off_silences_procmgr() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_level: \"off\"\n").unwrap();

        assert_eq!(resolve(&path).0, LevelFilter::Off);
    }

    #[test]
    fn a_missing_or_unparseable_config_uses_the_default_level() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let broken = dir.path().join("datadog.yaml");
        std::fs::write(&broken, "log_level: [unterminated").unwrap();

        let (level, problems) = resolve(&dir.path().join("absent.yaml"));
        assert_eq!(level, DEFAULT_LEVEL);
        assert!(
            problems.is_empty(),
            "a missing file is normal: {problems:?}"
        );

        let (level, problems) = resolve(&broken);
        assert_eq!(level, DEFAULT_LEVEL);
        assert_eq!(problems.len(), 1, "{problems:?}");
        assert!(problems[0].starts_with("parse "), "{problems:?}");
        assert!(problems[0].contains("datadog.yaml"), "{problems:?}");
        assert!(
            problems[0].ends_with("so its log_level was not applied"),
            "{problems:?}"
        );
    }

    #[test]
    fn env_overrides_the_file() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_level: info\n").unwrap();
        config_gate::set_test_agent_service_env(Some(
            [("DD_LOG_LEVEL".to_owned(), "trace".to_owned())].into(),
        ));

        let (level, _) = resolve(&path);
        config_gate::set_test_agent_service_env(None);

        assert_eq!(level, LevelFilter::Trace);
    }

    #[test]
    fn the_process_environment_overrides_the_file() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_level: info\n").unwrap();
        // SAFETY: the env guard is held, and it clears the name again on drop.
        unsafe { std::env::set_var("DD_LOG_LEVEL", "warn") };

        assert_eq!(resolve(&path).0, LevelFilter::Warn);
    }

    #[test]
    fn fleet_policy_outranks_the_environment_and_the_file() {
        let _env = config_gate::test_env_guard();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("datadog.yaml");
        std::fs::write(&path, "log_level: info\n").unwrap();
        let fleet = dir.path().join("fleet");
        std::fs::create_dir(&fleet).unwrap();
        std::fs::write(fleet.join("datadog.yaml"), "log_level: error\n").unwrap();
        // SAFETY: the env guard is held, and it clears the name again on drop.
        unsafe { std::env::set_var("DD_FLEET_POLICIES_DIR", &fleet) };
        config_gate::set_test_agent_service_env(Some(
            [("DD_LOG_LEVEL".to_owned(), "trace".to_owned())].into(),
        ));

        let (level, _) = resolve(&path);
        config_gate::set_test_agent_service_env(None);

        assert_eq!(level, LevelFilter::Error);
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
}
