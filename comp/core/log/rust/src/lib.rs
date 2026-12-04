// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use log::{Log, Metadata, Record};
use std::ffi::OsString;
use std::fs::{File, OpenOptions};
use std::io::Write;
use std::path::{Path, PathBuf};
use std::sync::Mutex;
use time::OffsetDateTime;

/// Size-based rotation of the log file, for the Agent's `log_file_max_size` and
/// `log_file_max_rolls`.
///
/// Three differences from the Go Agent's file writer: the newest rolled file is `<file>.1`
/// (the Go writer gives the newest the highest index), a `max_size` of `0` disables
/// rotation (the Go writer rolls on every write), and a non-empty file rolls before the write
/// that would push it past `max_size` (the Go writer rolls after it has gone over). An empty
/// file never rolls, so a single record larger than `max_size` is still written whole.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Rotation {
    /// Size in bytes above which the file is rolled. `0` disables rotation.
    pub max_size: u64,
    /// Rolled files to keep (`<file>.1` is the newest). `0` keeps them all.
    pub max_rolls: u32,
}

pub struct LogConfig {
    pub logger_name: &'static str,
    pub level: log::Level,
    pub log_file: Option<PathBuf>,
    /// Rotation of `log_file`. `None` appends to the file without bound.
    pub rotation: Option<Rotation>,
}

struct DdAgentLogger {
    logger_name: &'static str,
    level: log::Level,
    file: Mutex<Option<LogFile>>,
}

/// An append-only log file that rolls itself over when `rotation` is set.
struct LogFile {
    path: PathBuf,
    /// `None` only while a rotation is in flight, or after a failed reopen.
    file: Option<File>,
    /// Bytes in the current file, tracked so a write does not have to stat it.
    size: u64,
    rotation: Option<Rotation>,
}

fn open_append(path: &Path) -> std::io::Result<File> {
    OpenOptions::new().append(true).create(true).open(path)
}

fn numbered(path: &Path, n: u32) -> PathBuf {
    numbered_name(path, &n.to_string())
}

fn numbered_name(path: &Path, suffix: &str) -> PathBuf {
    let mut name = OsString::from(path.as_os_str());
    name.push(".");
    name.push(suffix);
    PathBuf::from(name)
}

impl LogFile {
    fn open(path: PathBuf, rotation: Option<Rotation>) -> std::io::Result<Self> {
        // A roll interrupted after the live file was staged leaves it as `<path>.rolling`.
        // Finish it before opening, or a fresh live file would hide it from the next roll.
        // Best effort: when it cannot be finished the roll-time check retries it.
        if let Some(r) = rotation
            && r.max_size > 0
        {
            let staged = numbered_name(&path, "rolling");
            if staged.exists() {
                finish_staged(&path, &staged, r.max_rolls);
            }
        }
        let file = open_append(&path)?;
        // An existing file counts in full, so one already over the limit rolls on the
        // first write instead of growing for another `max_size` bytes.
        let size = file.metadata().map(|m| m.len()).unwrap_or(0);
        Ok(Self {
            path,
            file: Some(file),
            size,
            rotation,
        })
    }

    fn write(&mut self, bytes: &[u8]) {
        if let Some(rotation) = self.rotation
            && rotation.max_size > 0
            && self.size > 0
            && self.size.saturating_add(bytes.len() as u64) > rotation.max_size
        {
            self.rotate(rotation);
        }
        if self.file.is_none() {
            self.file = open_append(&self.path).ok();
        }
        if let Some(file) = self.file.as_mut()
            && file.write_all(bytes).is_ok()
        {
            self.size = self.size.saturating_add(bytes.len() as u64);
        }
    }

    fn flush(&mut self) {
        if let Some(file) = self.file.as_mut() {
            let _ = file.flush();
        }
    }

    fn rotate(&mut self, rotation: Rotation) {
        // Close first: Windows refuses to rename a file another handle holds open
        // without delete sharing, and the handle is replaced either way.
        self.file = None;
        roll_files(&self.path, rotation.max_rolls);
        self.file = open_append(&self.path).ok();
        // Also when the rename failed and the old content is still there: counting it as
        // empty makes the next attempt come after another `max_size` bytes, not on every
        // write.
        self.size = 0;
    }
}

/// Rolls `path` to `<path>.1`, shifting the existing `<path>.N` up and keeping at most
/// `max_rolls` of them (`0` keeps every roll).
///
/// Best effort, and no roll is deleted before the live file has been staged. The live file goes
/// to a staging name first, so a rename that cannot happen (on Windows, a reader holding
/// the file without delete sharing) leaves every roll in place. A later failure moves it
/// back. A staging file left by an interrupted roll is finished first, and the live file
/// is not touched when that fails.
fn roll_files(path: &Path, max_rolls: u32) {
    let staged = numbered_name(path, "rolling");
    if staged.exists() && !finish_staged(path, &staged, max_rolls) {
        return;
    }
    if std::fs::rename(path, &staged).is_err() {
        return;
    }
    if !finish_staged(path, &staged, max_rolls) {
        // The staging file is still there if it never reached `.1`, and this puts the
        // live file back.
        let _ = std::fs::rename(&staged, path);
    }
}

/// Moves the staged file to `<path>.1` after shifting the existing rolls up, then drops
/// the rolls beyond `max_rolls`. Returns `false`, with the staged file in place, when a
/// rename failed. Only the contiguous run of rolls is shifted, which keeps the work
/// proportional to the rolls that exist rather than to `max_rolls`.
fn finish_staged(path: &Path, staged: &Path, max_rolls: u32) -> bool {
    // `n + 1` must not overflow, so an unlimited setting stops one short of `u32::MAX`.
    let room = if max_rolls == 0 {
        u32::MAX - 1
    } else {
        max_rolls - 1
    };
    let top = (1..=room)
        .take_while(|n| numbered(path, *n).exists())
        .last()
        .unwrap_or(0);
    for n in (1..=top).rev() {
        if let Err(e) = std::fs::rename(numbered(path, n), numbered(path, n + 1))
            && e.kind() != std::io::ErrorKind::NotFound
        {
            return false;
        }
    }
    // Replaces the previous `.1` on Unix and Windows alike. When `max_rolls` is 1 that is
    // what drops the oldest roll, and only now that the staged file is safe to move.
    if std::fs::rename(staged, numbered(path, 1)).is_err() {
        return false;
    }

    // Rolls beyond the limit are left by a run with a higher `max_rolls`: drop the
    // contiguous run above it so lowering the setting frees the disk.
    if max_rolls > 0 {
        let excess = std::iter::successors(max_rolls.checked_add(1), |n| n.checked_add(1))
            .map(|n| numbered(path, n))
            .take_while(|p| p.exists());
        for p in excess {
            let _ = std::fs::remove_file(p);
        }
    }
    true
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
            f.write(msg.as_bytes());
        }
    }

    fn flush(&self) {
        let _ = std::io::stdout().flush();
        if let Ok(mut guard) = self.file.lock()
            && let Some(ref mut f) = *guard
        {
            f.flush();
        }
    }
}

pub fn init(config: LogConfig) -> Result<(), log::SetLoggerError> {
    let file = config.log_file.and_then(|path| {
        // Create parent directories if needed
        if let Some(parent) = path.parent()
            && !parent.exists()
        {
            let _ = std::fs::create_dir_all(parent);
        }
        match LogFile::open(path.clone(), config.rotation) {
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
    log::set_max_level(config.level.to_level_filter());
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

    fn make_logger(path: &Path, level: log::Level, rotation: Option<Rotation>) -> DdAgentLogger {
        DdAgentLogger {
            logger_name: "TEST",
            level,
            file: Mutex::new(Some(LogFile::open(path.to_path_buf(), rotation).unwrap())),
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
        let logger = make_logger(tmp.path(), log::Level::Info, None);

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
        let logger = make_logger(tmp.path(), log::Level::Warn, None);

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
        let logger = make_logger(tmp.path(), log::Level::Warn, None);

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
            level: log::Level::Info,
            log_file: Some(log_path.clone()),
            rotation: None,
        });
        // init() may fail due to set_boxed_logger being called once per process,
        // but the directory creation happens before that call.
        assert!(
            log_path.parent().unwrap().exists(),
            "parent directories should have been created"
        );
    }

    /// Length in bytes of one formatted record, so `record_len * n` sizes a file in records.
    fn record_len(logger: &DdAgentLogger, path: &Path) -> u64 {
        logger.log(&log_record!(log::Level::Info, "x"));
        std::fs::metadata(path).unwrap().len()
    }

    fn rotated_logger(
        dir: &Path,
        records_per_file: u64,
        max_rolls: u32,
    ) -> (DdAgentLogger, PathBuf) {
        let path = dir.join("agent.log");
        let probe = make_logger(&path, log::Level::Info, None);
        let line = record_len(&probe, &path);
        // Closed first: Windows keeps a deleted file's name taken while a handle is open.
        drop(probe);
        std::fs::remove_file(&path).unwrap();
        let rotation = Rotation {
            max_size: line * records_per_file,
            max_rolls,
        };
        (make_logger(&path, log::Level::Info, Some(rotation)), path)
    }

    fn lines(path: &Path) -> usize {
        std::fs::read_to_string(path).unwrap().lines().count()
    }

    #[test]
    fn test_rotation_rolls_to_dot_one_and_keeps_max_rolls() {
        let dir = tempfile::tempdir().unwrap();
        let (logger, path) = rotated_logger(dir.path(), 2, 1);

        for _ in 0..5 {
            logger.log(&log_record!(log::Level::Info, "x"));
        }

        assert_eq!(
            lines(&path),
            1,
            "5 records, 2 per file: the live file holds the last"
        );
        assert_eq!(lines(&numbered(&path, 1)), 2);
        assert!(
            !numbered(&path, 2).exists(),
            "max_rolls=1 keeps one old file"
        );
    }

    #[test]
    fn test_rotation_keeps_several_rolls_newest_first() {
        let dir = tempfile::tempdir().unwrap();
        let (logger, path) = rotated_logger(dir.path(), 1, 2);

        logger.log(&log_record!(log::Level::Info, "first"));
        logger.log(&log_record!(log::Level::Info, "second"));
        logger.log(&log_record!(log::Level::Info, "third"));
        logger.log(&log_record!(log::Level::Info, "fourth"));

        let read = |p: PathBuf| std::fs::read_to_string(p).unwrap();
        assert!(read(path.clone()).contains("fourth"));
        assert!(read(numbered(&path, 1)).contains("third"));
        assert!(read(numbered(&path, 2)).contains("second"));
        assert!(!numbered(&path, 3).exists(), "the oldest roll is dropped");
    }

    #[test]
    fn test_rotation_zero_max_rolls_keeps_every_roll() {
        let dir = tempfile::tempdir().unwrap();
        let (logger, path) = rotated_logger(dir.path(), 1, 0);

        for _ in 0..5 {
            logger.log(&log_record!(log::Level::Info, "x"));
        }

        for n in 1..=4 {
            assert!(numbered(&path, n).exists(), "roll {n} was dropped");
        }
        assert_eq!(lines(&path), 1);
    }

    #[test]
    fn test_rotation_rolls_an_oversized_existing_file_on_first_write() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, vec![b'a'; 4096]).unwrap();
        let rotation = Rotation {
            max_size: 1024,
            max_rolls: 1,
        };
        let logger = make_logger(&path, log::Level::Info, Some(rotation));

        logger.log(&log_record!(log::Level::Info, "fresh"));

        assert_eq!(std::fs::metadata(numbered(&path, 1)).unwrap().len(), 4096);
        assert_eq!(lines(&path), 1);
    }

    #[test]
    fn test_no_rotation_or_zero_max_size_never_rolls() {
        for rotation in [
            None,
            Some(Rotation {
                max_size: 0,
                max_rolls: 1,
            }),
        ] {
            let dir = tempfile::tempdir().unwrap();
            let path = dir.path().join("agent.log");
            let logger = make_logger(&path, log::Level::Info, rotation);

            for _ in 0..50 {
                logger.log(&log_record!(log::Level::Info, "x"));
            }

            assert_eq!(lines(&path), 50);
            assert!(!numbered(&path, 1).exists());
        }
    }

    #[test]
    fn test_rotation_survives_a_failed_roll() {
        let dir = tempfile::tempdir().unwrap();
        let (logger, path) = rotated_logger(dir.path(), 1, 1);
        // A directory in the way makes moving `agent.log` onto `agent.log.1` fail.
        let blocker = numbered(&path, 1);
        std::fs::create_dir(&blocker).unwrap();
        std::fs::write(blocker.join("keep"), b"x").unwrap();

        for _ in 0..3 {
            logger.log(&log_record!(log::Level::Info, "x"));
        }

        assert_eq!(lines(&path), 3, "no record is lost when the roll fails");
        assert!(
            blocker.join("keep").exists(),
            "the existing roll is untouched"
        );
        assert!(
            !numbered_name(&path, "rolling").exists(),
            "the staged file went back"
        );
    }

    #[test]
    fn test_rotation_leaves_every_roll_when_the_live_file_cannot_move() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(numbered(&path, 1), b"old one").unwrap();
        std::fs::write(numbered(&path, 2), b"old two").unwrap();
        // No live file to move: the first step fails and nothing else may be touched.
        roll_files(&path, 2);

        assert_eq!(std::fs::read(numbered(&path, 1)).unwrap(), b"old one");
        assert_eq!(std::fs::read(numbered(&path, 2)).unwrap(), b"old two");
    }

    #[test]
    fn test_lowering_max_rolls_prunes_the_rolls_above_it() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, vec![b'a'; 4096]).unwrap();
        for n in 1..=5 {
            std::fs::write(numbered(&path, n), format!("roll {n}")).unwrap();
        }
        let rotation = Rotation {
            max_size: 1024,
            max_rolls: 2,
        };
        let logger = make_logger(&path, log::Level::Info, Some(rotation));

        logger.log(&log_record!(log::Level::Info, "fresh"));

        assert_eq!(std::fs::metadata(numbered(&path, 1)).unwrap().len(), 4096);
        assert_eq!(std::fs::read(numbered(&path, 2)).unwrap(), b"roll 1");
        for n in 3..=5 {
            assert!(!numbered(&path, n).exists(), "roll {n} should be pruned");
        }
    }

    #[test]
    fn test_open_finishes_a_roll_interrupted_after_staging() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        let staged = numbered_name(&path, "rolling");
        std::fs::write(&staged, b"stranded").unwrap();
        std::fs::write(numbered(&path, 1), b"older").unwrap();
        let rotation = Rotation {
            max_size: 1024,
            max_rolls: 2,
        };

        let _logger = make_logger(&path, log::Level::Info, Some(rotation));

        assert!(!staged.exists());
        assert_eq!(std::fs::read(numbered(&path, 1)).unwrap(), b"stranded");
        assert_eq!(std::fs::read(numbered(&path, 2)).unwrap(), b"older");
    }

    #[test]
    fn test_roll_finishes_a_stranded_staging_file_without_losing_it() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, b"live").unwrap();
        std::fs::write(numbered_name(&path, "rolling"), b"stranded").unwrap();

        roll_files(&path, 2);

        assert!(!numbered_name(&path, "rolling").exists());
        assert!(!path.exists());
        assert_eq!(std::fs::read(numbered(&path, 1)).unwrap(), b"live");
        assert_eq!(std::fs::read(numbered(&path, 2)).unwrap(), b"stranded");
    }

    #[test]
    fn test_roll_leaves_the_live_file_when_a_stranded_file_cannot_be_finished() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, b"live").unwrap();
        std::fs::write(numbered_name(&path, "rolling"), b"stranded").unwrap();
        let blocker = numbered(&path, 1);
        std::fs::create_dir(&blocker).unwrap();

        roll_files(&path, 1);

        assert_eq!(std::fs::read(&path).unwrap(), b"live");
        assert_eq!(
            std::fs::read(numbered_name(&path, "rolling")).unwrap(),
            b"stranded"
        );
    }

    #[test]
    fn test_roll_files_does_not_overflow_with_the_largest_max_rolls() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        for max_rolls in [0, u32::MAX] {
            std::fs::write(&path, b"live").unwrap();
            roll_files(&path, max_rolls);
            assert_eq!(std::fs::read(numbered(&path, 1)).unwrap(), b"live");
        }
    }
}
