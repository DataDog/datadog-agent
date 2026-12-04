// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

mod rolling;

use log::{LevelFilter, Log, Metadata, Record};
use rolling::RollingFile;
use std::io::Write;
use std::path::PathBuf;
use std::sync::Mutex;
use time::OffsetDateTime;

/// Schema default of `log_file_max_size` (`10Mb`).
pub const DEFAULT_LOG_FILE_MAX_SIZE: u64 = 10 << 20;
/// Schema default of `log_file_max_rolls`.
pub const DEFAULT_LOG_FILE_MAX_ROLLS: usize = 1;

pub struct LogConfig {
    pub logger_name: &'static str,
    pub level: LevelFilter,
    pub log_file: Option<PathBuf>,
    /// Size at which `log_file` is rolled, like `log_file_max_size`.
    pub log_file_max_size: u64,
    /// Rolled files to keep, like `log_file_max_rolls`. 0 keeps all of them.
    pub log_file_max_rolls: usize,
}

struct DdAgentLogger {
    logger_name: &'static str,
    level: LevelFilter,
    file: Mutex<Option<RollingFile>>,
}

/// Parses an Agent `log_level` value, mirroring Go `types.ValidateLogLevel`.
///
/// Matching is case-insensitive and accepts the `warning` and `disabled` aliases.
/// `critical` maps to [`LevelFilter::Error`], since `log` has no level above error.
pub fn parse_log_level(level: &str) -> Option<LevelFilter> {
    match level.to_lowercase().as_str() {
        "trace" => Some(LevelFilter::Trace),
        "debug" => Some(LevelFilter::Debug),
        "info" => Some(LevelFilter::Info),
        "warn" | "warning" => Some(LevelFilter::Warn),
        "error" | "critical" => Some(LevelFilter::Error),
        "off" | "disabled" => Some(LevelFilter::Off),
        _ => None,
    }
}

/// Parses an Agent size setting such as `log_file_max_size`, mirroring Go
/// `parseSizeInBytes` in `pkg/config/nodetreemodel/helpers.go`.
///
/// Accepts a byte count or a number followed by a case-insensitive `KB`, `MB` or `GB`
/// (powers of 1024). A value that does not parse yields 0, as it does in Go. Unlike Go's
/// `cast.ToInt`, only base-10 numbers are accepted.
pub fn parse_size_in_bytes(size: &str) -> u64 {
    let size = size.trim();
    let (number, multiplier) = match size.as_bytes() {
        [.., unit, b'b' | b'B'] if size.len() > 2 => match unit.to_ascii_lowercase() {
            b'k' => (&size[..size.len() - 2], 1 << 10),
            b'm' => (&size[..size.len() - 2], 1 << 20),
            b'g' => (&size[..size.len() - 2], 1 << 30),
            _ => (&size[..size.len() - 1], 1),
        },
        _ => (size, 1),
    };
    let number = number.trim().parse::<i64>().unwrap_or(0).max(0) as u64;
    number.saturating_mul(multiplier)
}

/// Returns the last segment of a module path (e.g. `injector` from `dd_discovery::injector`).
fn last_module_segment(module_path: &str) -> &str {
    module_path.rsplit("::").next().unwrap_or(module_path)
}

impl Log for DdAgentLogger {
    fn enabled(&self, metadata: &Metadata<'_>) -> bool {
        metadata.level() <= self.level
    }

    fn log(&self, record: &Record<'_>) {
        if !self.enabled(record.metadata()) {
            return;
        }

        let timestamp = OffsetDateTime::now_utc()
            .format(time::macros::format_description!(
                "[year]-[month]-[day] [hour]:[minute]:[second] UTC"
            ))
            .unwrap();
        let level = record.level();
        let file_path = record.file().unwrap_or("<unknown>");
        let line = record.line().unwrap_or(0);
        let module = record
            .module_path()
            .map(last_module_segment)
            .unwrap_or("<unknown>");

        let msg = format!(
            "{timestamp} | {} | {level} | ({file_path}:{line} in {module}) | {}\n",
            self.logger_name,
            record.args(),
        );

        let _ = std::io::stdout().write_all(msg.as_bytes());

        if let Ok(mut guard) = self.file.lock()
            && let Some(ref mut f) = *guard
        {
            let _ = f.write_record(msg.as_bytes());
        }
    }

    fn flush(&self) {
        let _ = std::io::stdout().flush();
        if let Ok(mut guard) = self.file.lock()
            && let Some(ref mut f) = *guard
        {
            let _ = f.flush();
        }
    }
}

pub fn init(config: LogConfig) -> Result<(), log::SetLoggerError> {
    let file = config.log_file.and_then(|path| {
        match RollingFile::open(
            path.clone(),
            config.log_file_max_size,
            config.log_file_max_rolls,
        ) {
            Ok(f) => Some(f),
            Err(e) => {
                let _ = std::io::stderr().write_all(
                    format!(
                        "WARNING: could not open log file {}: {e}, logging to stdout only\n",
                        path.display()
                    )
                    .as_bytes(),
                );
                None
            }
        }
    });

    let logger = Box::new(DdAgentLogger {
        logger_name: config.logger_name,
        level: config.level,
        file: Mutex::new(file),
    });

    log::set_boxed_logger(logger)?;
    log::set_max_level(config.level);
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_last_module_segment() {
        assert_eq!(last_module_segment("dd_discovery::injector"), "injector");
        assert_eq!(last_module_segment("main"), "main");
        assert_eq!(last_module_segment("a::b::c"), "c");
        assert_eq!(last_module_segment(""), "");
    }

    fn make_logger(path: &std::path::Path, level: LevelFilter) -> DdAgentLogger {
        DdAgentLogger {
            logger_name: "TEST",
            level,
            file: Mutex::new(Some(
                RollingFile::open(path.to_path_buf(), u64::MAX, 0).unwrap(),
            )),
        }
    }

    macro_rules! log_record {
        ($level:expr, $msg:literal) => {
            Record::builder()
                .args(format_args!($msg))
                .level($level)
                .file(Some("src/main.rs"))
                .line(Some(42))
                .module_path(Some("my_crate::my_module"))
                .build()
        };
    }

    // The log output format must match the agent log grok parsing rules in
    // integrations-core so that log management can parse agent logs:
    // https://github.com/DataDog/integrations-core/blob/2a5ad5eb40a777ff1cc80db054edf57c3cd7178b/datadog_cluster_agent/assets/logs/agent.yaml#L26-L41
    //
    // Expected format:
    //   YYYY-MM-DD HH:MM:SS UTC | <logger_name> | <LEVEL> | (<file>:<line> in <module>) | <message>
    fn log_line_regex() -> regex::Regex {
        regex::Regex::new(
            r"^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} UTC \| (\S+) \| (\w+) \| \(([^:]+):(\d+) in (\S+)\) \| (.+)$",
        )
        .unwrap()
    }

    #[test]
    fn test_log_writes_to_file() {
        let tmp = tempfile::NamedTempFile::new().unwrap();
        let logger = make_logger(tmp.path(), LevelFilter::Info);

        logger.log(&log_record!(log::Level::Info, "hello world"));

        let content = std::fs::read_to_string(tmp.path()).unwrap();
        let line = content.trim_end();
        let re = log_line_regex();
        let caps = re
            .captures(line)
            .unwrap_or_else(|| panic!("log line did not match expected format: {line}"));
        assert_eq!(&caps[1], "TEST");
        assert_eq!(&caps[2], "INFO");
        assert_eq!(&caps[3], "src/main.rs");
        assert_eq!(&caps[4], "42");
        assert_eq!(&caps[5], "my_module");
        assert_eq!(&caps[6], "hello world");
    }

    #[test]
    fn test_log_format_fields() {
        let tmp = tempfile::NamedTempFile::new().unwrap();
        let logger = make_logger(tmp.path(), LevelFilter::Warn);

        logger.log(&log_record!(log::Level::Warn, "something bad"));

        let content = std::fs::read_to_string(tmp.path()).unwrap();
        let line = content.trim_end();
        let re = log_line_regex();
        let caps = re
            .captures(line)
            .unwrap_or_else(|| panic!("log line did not match expected format: {line}"));
        assert_eq!(&caps[1], "TEST");
        assert_eq!(&caps[2], "WARN");
        assert_eq!(&caps[3], "src/main.rs");
        assert_eq!(&caps[4], "42");
        assert_eq!(&caps[5], "my_module");
        assert_eq!(&caps[6], "something bad");
    }

    #[test]
    fn test_log_level_filtering() {
        let tmp = tempfile::NamedTempFile::new().unwrap();
        let logger = make_logger(tmp.path(), LevelFilter::Warn);

        // INFO is below WARN, should be filtered out
        logger.log(&log_record!(log::Level::Info, "should not appear"));

        let content = std::fs::read_to_string(tmp.path()).unwrap();
        assert!(content.is_empty(), "expected no output, got: {content}");
    }

    #[test]
    fn test_log_creates_parent_dirs() {
        let tmp_dir = tempfile::tempdir().unwrap();
        let log_path = tmp_dir
            .path()
            .join("subdir")
            .join("nested")
            .join("agent.log");

        assert!(!log_path.parent().unwrap().exists());

        let _ = init(LogConfig {
            logger_name: "TEST",
            level: LevelFilter::Info,
            log_file: Some(log_path.clone()),
            log_file_max_size: DEFAULT_LOG_FILE_MAX_SIZE,
            log_file_max_rolls: DEFAULT_LOG_FILE_MAX_ROLLS,
        });
        // init() may fail due to set_boxed_logger being called once per process,
        // but the directory creation happens before that call.
        assert!(
            log_path.parent().unwrap().exists(),
            "parent directories should have been created"
        );
    }

    #[test]
    fn test_parse_log_level() {
        for (input, expected) in [
            ("trace", Some(LevelFilter::Trace)),
            ("DEBUG", Some(LevelFilter::Debug)),
            ("Info", Some(LevelFilter::Info)),
            ("warn", Some(LevelFilter::Warn)),
            ("warning", Some(LevelFilter::Warn)),
            ("error", Some(LevelFilter::Error)),
            ("critical", Some(LevelFilter::Error)),
            ("off", Some(LevelFilter::Off)),
            ("disabled", Some(LevelFilter::Off)),
            ("verbose", None),
            ("", None),
        ] {
            assert_eq!(parse_log_level(input), expected, "{input:?}");
        }
    }

    #[test]
    fn test_parse_size_in_bytes() {
        for (input, expected) in [
            ("10485760", 10_485_760),
            ("10Mb", 10 << 20),
            ("10MB", 10 << 20),
            ("10mb", 10 << 20),
            (" 5 KB ", 5 << 10),
            ("2gb", 2 << 30),
            ("100b", 100),
            ("100B", 100),
            ("5b", 0),
            ("-1", 0),
            ("ten", 0),
            ("", 0),
        ] {
            assert_eq!(parse_size_in_bytes(input), expected, "{input:?}");
        }
    }
}
