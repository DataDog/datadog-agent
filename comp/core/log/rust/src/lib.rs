// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use log::{Log, Metadata, Record};
use std::ffi::OsString;
use std::fs::{File, OpenOptions};
use std::io::Write;
use std::path::{Path, PathBuf};
use std::sync::{Mutex, PoisonError};
use time::OffsetDateTime;

/// Size-based rotation of the log file, for the Agent's `log_file_max_size` and
/// `log_file_max_rolls`.
///
/// Three differences from the Go Agent's file writer: the newest rolled file is `<file>.1`
/// (the Go writer gives the newest the highest index), a `max_size` of `0` disables
/// rotation (the Go writer rolls on every write), and a non-empty file rolls before the write
/// that would push it past `max_size` (the Go writer rolls after it has gone over). An empty
/// file never rolls, so a single record larger than `max_size` is still written whole.
///
/// Rolls numbered above `max_rolls` (left by a run with a higher setting) are deleted when the
/// file is opened and after every roll. A `max_size` of `0` never deletes a roll by itself:
/// an interrupted roll left by an earlier run is still finished, under `max_rolls`.
///
/// A roll renames every existing roll while the logger's lock is held, so a large `max_rolls`
/// (or `0`, which keeps them all) makes each roll slower, and logging from every thread waits
/// until it is done.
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
    /// Whether every record also goes to stdout. When `false`, stdout is skipped only for a
    /// record the file took: with no file, a file that could not be opened, or a write that
    /// failed, the record still goes to stdout, so turning the console off never loses one.
    pub console: bool,
}

struct DdAgentLogger {
    logger_name: &'static str,
    level: log::Level,
    file: Mutex<Option<LogFile>>,
    console: bool,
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

/// Opens `path` for appending, creating it when missing.
///
/// On Unix the open refuses a symbolic link and, once open, anything that is not a regular
/// file with a single link. A daemon running as root appends to a file in a directory that
/// the Agent's own account can write to, and without this that account could point the
/// path at a file it does not own and have the daemon write log lines into it. The checks
/// run on every open, including the one after a roll.
///
/// `O_NONBLOCK` is there for a named pipe put at the path: opening one for writing waits
/// for a reader, which would hang the daemon at startup. With the flag the open fails at
/// once when nobody reads it, and a pipe that is being read is refused by the file type
/// check. It has no effect on a regular file.
#[cfg(unix)]
fn open_append(path: &Path) -> std::io::Result<File> {
    use std::os::unix::fs::OpenOptionsExt;

    let file = OpenOptions::new()
        .append(true)
        .create(true)
        .custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK)
        .open(path)?;
    confirm_named(&file, path)?;
    Ok(file)
}

/// Checks that `path` still names the file that was just opened, and that it is a single
/// regular file. Checking the descriptor alone is not enough: a directory writer can hard-link
/// a protected file at the log path and then remove the link after the open, which leaves the
/// descriptor with one link while the writes still land in the protected file. The pathname is
/// therefore stat'd without following links and must match the descriptor's device and inode,
/// with one link of its own. The link count is read on both sides because a link can be
/// removed and put back between the two stats.
///
/// Run on every open, and before every write (see `LogFile::ensure_named`).
#[cfg(unix)]
fn confirm_named(file: &File, path: &Path) -> std::io::Result<()> {
    use std::os::unix::fs::MetadataExt;

    let opened = file.metadata()?;
    let named = std::fs::symlink_metadata(path)?;
    if !opened.is_file()
        || opened.nlink() != 1
        || named.nlink() != 1
        || named.dev() != opened.dev()
        || named.ino() != opened.ino()
    {
        return Err(std::io::Error::new(
            std::io::ErrorKind::InvalidInput,
            "refusing to log to a file that is not the one at the log path, or has several hard links",
        ));
    }
    Ok(())
}

#[cfg(not(unix))]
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
        // Best effort: when it cannot be finished, the next roll retries it, or the next
        // start does when rotation is off (`max_size` 0, so no roll ever runs). Finished
        // even then: the staged file is a log that would otherwise stay there for good.
        if let Some(r) = rotation {
            let staged = numbered_name(&path, "rolling");
            if staged.exists() {
                finish_staged(&path, &staged, r.max_rolls);
            } else {
                remove_stale_parked(&path);
            }
            // Rolls a run with a higher `max_rolls` left behind go now, not at the next roll,
            // which a small live file may be far from. Not while a staged file is still
            // waiting, and not with rotation off: that never deletes a roll by itself (it
            // does finish an interrupted one, above).
            if r.max_size > 0 && !staged.exists() {
                prune_rolls_above(&path, r.max_rolls);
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

    /// Makes sure the open handle still names the log path. A file deleted or replaced under
    /// the daemon is no longer where the logs are read from, so the handle is dropped and the
    /// path is opened again through the same checks. Without this, records written to an
    /// unlinked file would count as written while nothing can read them.
    #[cfg(unix)]
    fn ensure_named(&mut self) {
        if let Some(file) = self.file.as_ref()
            && confirm_named(file, &self.path).is_err()
        {
            self.file = None;
        }
    }

    #[cfg(not(unix))]
    fn ensure_named(&mut self) {}

    /// Appends `bytes`, rolling first when that is due. Returns whether the file took them.
    fn write(&mut self, bytes: &[u8]) -> bool {
        if let Some(rotation) = self.rotation
            && rotation.max_size > 0
            && self.size > 0
            && self.size.saturating_add(bytes.len() as u64) > rotation.max_size
        {
            self.rotate(rotation);
        }
        self.ensure_named();
        if self.file.is_none() {
            self.file = open_append(&self.path).ok();
            if let Some(file) = self.file.as_ref() {
                // The count is of the new file, not of the one that was deleted.
                self.size = file.metadata().map_or(0, |m| m.len());
            }
        }
        if let Some(file) = self.file.as_mut()
            && file.write_all(bytes).is_ok()
        {
            self.size = self.size.saturating_add(bytes.len() as u64);
            return true;
        }
        false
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
        let rolled = roll_files(&self.path, rotation.max_rolls);
        self.file = open_append(&self.path).ok();
        self.size = match rolled {
            // A new, empty live file in both cases.
            Roll::Rolled | Roll::Fresh => 0,
            // The old content is still there. A failure may be brief (a reader that is about
            // to let go), so the next attempt comes after `max_size / 8` more bytes: soon
            // enough to catch a brief one, and not on every write when it lasts.
            Roll::Kept => rotation.max_size - rotation.max_size / 8,
        };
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
///
/// When a roll cannot be undone completely, the live file stays staged as `<path>.rolling`
/// with the parked roll beside it, which is the state an interrupted roll leaves, and the next
/// roll or start finishes it. Moving the live file back then would hide that state, and the
/// next start would delete the parked roll.
fn roll_files(path: &Path, max_rolls: u32) -> Roll {
    roll_files_with(path, max_rolls, &|from, to| std::fs::rename(from, to))
}

/// What [`roll_files`] did to the live file.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Roll {
    /// Rolled: the live path is free for a new, empty file.
    Rolled,
    /// Not rolled, and the live file is where it was.
    Kept,
    /// Not rolled, and the live file is staged as `<path>.rolling` (or lost with it): the live
    /// path is free for a new, empty file.
    Fresh,
}

fn roll_files_with(path: &Path, max_rolls: u32, rename: Rename) -> Roll {
    let staged = numbered_name(path, "rolling");
    if staged.exists() {
        // The live file is not touched whatever comes of it.
        if finish_staged_with(path, &staged, max_rolls, rename) != Finish::Done {
            return Roll::Kept;
        }
    } else {
        remove_stale_parked(path);
    }
    if rename(path, &staged).is_err() {
        return Roll::Kept;
    }
    match finish_staged_with(path, &staged, max_rolls, rename) {
        Finish::Done => Roll::Rolled,
        // The staging file is still there, and this puts the live file back.
        Finish::Undone => match rename(&staged, path) {
            Ok(()) => Roll::Kept,
            Err(_) => Roll::Fresh,
        },
        Finish::Stuck => Roll::Fresh,
    }
}

/// Removes a `<path>.parked` left by a roll that was cut short. With no `.rolling` next to it
/// no roll is in flight, and the parked file is only ever a roll that was being dropped, so
/// it is not put back. Best effort.
fn remove_stale_parked(path: &Path) {
    let _ = std::fs::remove_file(numbered_name(path, "parked"));
}

/// Indices of the rolls `<path>.N` that exist, ascending. The directory is listed rather than
/// probed one index at a time, so a gap left by an earlier failed deletion cannot hide the
/// rolls beyond it.
///
/// `None` when the directory cannot be listed completely (or the file name is not UTF-8):
/// an empty answer would read as "no rolls exist", which is not the same thing.
fn roll_indices(path: &Path) -> Option<Vec<u32>> {
    let base = path.file_name().and_then(|b| b.to_str())?;
    let dir = match path.parent() {
        Some(p) if !p.as_os_str().is_empty() => p,
        _ => Path::new("."),
    };
    let mut indices = Vec::new();
    for entry in std::fs::read_dir(dir).ok()? {
        let name = entry.ok()?.file_name();
        let Some(suffix) = name
            .to_str()
            .and_then(|n| n.strip_prefix(base))
            .and_then(|n| n.strip_prefix('.'))
        else {
            continue;
        };
        // Only the canonical spelling counts: `agent.log.01` is not roll 1.
        if let Ok(n) = suffix.parse::<u32>()
            && n >= 1
            && n.to_string() == suffix
        {
            indices.push(n);
        }
    }
    indices.sort_unstable();
    Some(indices)
}

/// Deletes the rolls numbered above `max_rolls`, which a run with a higher setting left
/// behind. `0` keeps every roll. Best effort: a directory that cannot be listed is pruned
/// by the next roll.
fn prune_rolls_above(path: &Path, max_rolls: u32) {
    if max_rolls == 0 {
        return;
    }
    let Some(indices) = roll_indices(path) else {
        return;
    };
    for n in indices.into_iter().filter(|n| *n > max_rolls) {
        let _ = std::fs::remove_file(numbered(path, n));
    }
}

/// Moves the staged file onto `<path>.1`, refusing when `.1` is still there. Nothing is
/// replaced by this step: the shift has vacated `.1`, or the roll that was there is parked.
/// The refusal is a backstop, so a roll that is still in the way fails the roll instead of
/// being overwritten, whatever led to it.
fn place_staged(staged: &Path, path: &Path, rename: Rename) -> bool {
    let first = numbered(path, 1);
    !first.exists() && rename(staged, &first).is_ok()
}

/// How a roll renames a file. Always `std::fs::rename` outside the tests, which fail chosen
/// calls to check what a roll that breaks halfway leaves behind.
type Rename<'a> = &'a dyn Fn(&Path, &Path) -> std::io::Result<()>;

/// How [`finish_staged_with`] ended.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Finish {
    /// The staged file is `.1`, and the rolls beyond `max_rolls` are gone.
    Done,
    /// A step failed and everything was put back: the staged file and every roll, as before.
    Undone,
    /// A step failed and putting everything back failed too. The staged file is still staged
    /// and the dropped roll is still parked, which the next call finishes.
    Stuck,
}

fn finish_staged(path: &Path, staged: &Path, max_rolls: u32) -> Finish {
    finish_staged_with(path, staged, max_rolls, &|from, to| {
        std::fs::rename(from, to)
    })
}

/// Moves the staged file to `<path>.1` after shifting the existing rolls up, then drops
/// the rolls beyond `max_rolls`. When a step fails it puts the staged file and every
/// existing roll back where they were (`Undone`), or leaves them for the next call to finish
/// when that fails too (`Stuck`).
///
/// Only the unbroken run of rolls from `.1` is shifted, so a gap (or a roll that was
/// cut short in the middle of the shift) never has a roll moved onto one that is still there:
/// the shift is the same whether this is a roll or the recovery of one. The roll that is
/// dropped, `<path>.<max_rolls>`, is parked first, and only when the shift really reaches
/// it, and deleted once the staged file has reached `.1`, so a failure cannot cost it.
///
/// The undo stops at its first failed rename, and the parked roll is put back only when the
/// whole undo worked: a later step would rename onto a name that was never vacated.
fn finish_staged_with(path: &Path, staged: &Path, max_rolls: u32, rename: Rename) -> Finish {
    // `n + 1` must not overflow, so an unlimited setting stops one short of `u32::MAX`.
    let room = if max_rolls == 0 {
        u32::MAX - 1
    } else {
        max_rolls - 1
    };
    // A listing that fails says nothing about which rolls exist, and shifting on a guess
    // could replace one. Leave everything as it is: the live file goes back.
    let Some(existing) = roll_indices(path) else {
        return Finish::Undone;
    };
    // The unbroken run from `.1`, up to `room`. Highest first when moved, so each move
    // lands on an index that has already been vacated.
    let mut shift: Vec<u32> = (1..=room)
        .take_while(|n| existing.binary_search(n).is_ok())
        .collect();
    shift.reverse();

    // The shift reaches `.max_rolls` only when every index below it is taken. (With a
    // `max_rolls` of 1 that is the staged file itself landing on `.1`.)
    let dropped =
        (max_rolls > 0 && shift.len() as u32 == room && existing.binary_search(&max_rolls).is_ok())
            .then(|| numbered(path, max_rolls));
    let parked = numbered_name(path, "parked");
    if let Some(old) = &dropped {
        // What is parked is only ever a roll that was being dropped: one left by a cut-short
        // roll goes first. When it cannot, the roll fails and everything stays as it was.
        if parked.exists() && std::fs::remove_file(&parked).is_err() {
            return Finish::Undone;
        }
        if rename(old, &parked).is_err() {
            return Finish::Undone;
        }
    }

    let mut moved: Vec<(PathBuf, PathBuf)> = Vec::new();
    let mut ok = true;
    for n in shift {
        let (from, to) = (numbered(path, n), numbered(path, n + 1));
        match rename(&from, &to) {
            Ok(()) => moved.push((from, to)),
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
            Err(_) => {
                ok = false;
                break;
            }
        }
    }
    if ok {
        ok = place_staged(staged, path, rename);
    }
    if !ok {
        // Undo the shift newest move first, then put the parked roll back.
        for (from, to) in moved.iter().rev() {
            if rename(to, from).is_err() {
                return Finish::Stuck;
            }
        }
        if let Some(old) = &dropped
            && rename(&parked, old).is_err()
        {
            return Finish::Stuck;
        }
        return Finish::Undone;
    }

    // Whether or not it was this call that parked it: what is left is a roll that was
    // being dropped. Best effort, and the next roll or start removes it otherwise.
    remove_stale_parked(path);
    prune_rolls_above(path, max_rolls);
    Finish::Done
}

/// Returns the last segment of a module path (e.g. `injector` from `dd_discovery::injector`).
fn last_module_segment(module_path: &str) -> &str {
    module_path.rsplit("::").next().unwrap_or(module_path)
}

impl DdAgentLogger {
    /// Writes one formatted record to the file and, per `console`, to `console_out`.
    ///
    /// `console_out` gets the record when `console` is set, and also when the file did not
    /// take it (no file, or a failed write), so no record is lost. A poisoned lock is
    /// recovered: a panic in another thread must not turn the file off for good.
    fn emit(&self, msg: &[u8], console_out: &mut dyn Write) {
        let in_file = self
            .file
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .as_mut()
            .is_some_and(|f| f.write(msg));
        if self.console || !in_file {
            let _ = console_out.write_all(msg);
        }
    }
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

        self.emit(msg.as_bytes(), &mut std::io::stdout());
    }

    fn flush(&self) {
        let _ = std::io::stdout().flush();
        if let Some(f) = self
            .file
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .as_mut()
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
        console: config.console,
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
            console: true,
        }
    }

    const RECORD: &[u8] = b"a record\n";

    fn console_logger(file: Option<LogFile>, console: bool) -> DdAgentLogger {
        DdAgentLogger {
            logger_name: "TEST",
            level: log::Level::Info,
            file: Mutex::new(file),
            console,
        }
    }

    #[test]
    fn test_console_on_writes_the_record_to_the_file_and_the_console() {
        let tmp = tempfile::NamedTempFile::new().unwrap();
        let file = LogFile::open(tmp.path().to_path_buf(), None).unwrap();
        let mut console = Vec::new();

        console_logger(Some(file), true).emit(RECORD, &mut console);

        assert_eq!(console, RECORD);
        assert_eq!(std::fs::read(tmp.path()).unwrap(), RECORD);
    }

    #[test]
    fn test_console_off_skips_the_console_when_the_file_took_the_record() {
        let tmp = tempfile::NamedTempFile::new().unwrap();
        let file = LogFile::open(tmp.path().to_path_buf(), None).unwrap();
        let mut console = Vec::new();

        console_logger(Some(file), false).emit(RECORD, &mut console);

        assert!(console.is_empty(), "{console:?}");
        assert_eq!(std::fs::read(tmp.path()).unwrap(), RECORD);
    }

    #[test]
    fn test_console_off_still_writes_to_the_console_when_there_is_no_file() {
        let mut console = Vec::new();

        console_logger(None, false).emit(RECORD, &mut console);

        assert_eq!(console, RECORD);
    }

    /// A file that cannot take the write must not swallow the record: with the console off it
    /// would be the only place the record could have gone.
    #[test]
    fn test_console_off_still_writes_to_the_console_when_the_file_cannot_take_the_record() {
        let tmp = tempfile::NamedTempFile::new().unwrap();
        // A handle opened for reading only: every write to it fails.
        let read_only = LogFile {
            path: tmp.path().to_path_buf(),
            file: Some(File::open(tmp.path()).unwrap()),
            size: 0,
            rotation: None,
        };
        let mut console = Vec::new();

        console_logger(Some(read_only), false).emit(RECORD, &mut console);

        assert_eq!(console, RECORD);
        assert!(std::fs::read(tmp.path()).unwrap().is_empty());
    }

    #[test]
    fn test_a_poisoned_lock_keeps_writing_to_the_file() {
        let tmp = tempfile::NamedTempFile::new().unwrap();
        let file = LogFile::open(tmp.path().to_path_buf(), None).unwrap();
        let logger = console_logger(Some(file), false);
        std::thread::scope(|s| {
            let _ = s
                .spawn(|| {
                    let _guard = logger.file.lock().unwrap();
                    panic!("poison the lock");
                })
                .join();
        });
        assert!(logger.file.is_poisoned());
        let mut console = Vec::new();

        logger.emit(RECORD, &mut console);

        assert!(console.is_empty(), "{console:?}");
        assert_eq!(std::fs::read(tmp.path()).unwrap(), RECORD);
    }

    /// The daemon may run as root in a directory the Agent's account can write to.
    #[cfg(unix)]
    #[test]
    fn test_a_symlinked_log_path_is_refused_and_its_target_left_alone() {
        let dir = tempfile::tempdir().unwrap();
        let target = dir.path().join("target");
        std::fs::write(&target, b"untouched\n").unwrap();
        let link = dir.path().join("dd.log");
        std::os::unix::fs::symlink(&target, &link).unwrap();

        assert!(LogFile::open(link, None).is_err());

        assert_eq!(std::fs::read(&target).unwrap(), b"untouched\n");
    }

    #[cfg(unix)]
    #[test]
    fn test_a_hard_linked_log_file_is_refused_and_its_other_name_left_alone() {
        let dir = tempfile::tempdir().unwrap();
        let other = dir.path().join("other");
        std::fs::write(&other, b"untouched\n").unwrap();
        let log = dir.path().join("dd.log");
        std::fs::hard_link(&other, &log).unwrap();

        assert!(LogFile::open(log, None).is_err());

        assert_eq!(std::fs::read(&other).unwrap(), b"untouched\n");
    }

    #[cfg(unix)]
    #[test]
    fn test_a_symlink_planted_while_the_file_is_closed_is_refused_on_the_reopen() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("dd.log");
        let target = dir.path().join("target");
        std::fs::write(&target, b"untouched\n").unwrap();
        let mut file = LogFile::open(path.clone(), None).unwrap();
        // The state after a failed reopen: no handle, and the write reopens the path.
        file.file = None;
        std::fs::remove_file(&path).unwrap();
        std::os::unix::fs::symlink(&target, &path).unwrap();

        assert!(!file.write(b"after\n"));

        assert_eq!(std::fs::read(&target).unwrap(), b"untouched\n");
    }

    /// A roll moves whatever is at the live name aside, a link included, and starts a fresh
    /// file: the link's target is never written to.
    #[cfg(unix)]
    #[test]
    fn test_a_symlink_planted_before_a_roll_is_moved_aside_not_followed() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("dd.log");
        let target = dir.path().join("target");
        std::fs::write(&target, b"untouched\n").unwrap();
        let rotation = Some(Rotation {
            max_size: 10,
            max_rolls: 1,
        });
        let mut file = LogFile::open(path.clone(), rotation).unwrap();
        assert!(file.write(b"0123456789"));
        std::fs::remove_file(&path).unwrap();
        std::os::unix::fs::symlink(&target, &path).unwrap();

        assert!(file.write(b"after\n"));

        assert_eq!(std::fs::read(&target).unwrap(), b"untouched\n");
        assert_eq!(std::fs::read(&path).unwrap(), b"after\n");
    }

    /// A named pipe at the log path must not hang the daemon: with no reader the open fails.
    #[cfg(unix)]
    #[test]
    fn test_a_named_pipe_at_the_log_path_is_refused_without_blocking() {
        use std::os::unix::ffi::OsStrExt;
        let dir = tempfile::tempdir().unwrap();
        let fifo = dir.path().join("dd.log");
        let c_path = std::ffi::CString::new(fifo.as_os_str().as_bytes()).unwrap();
        // SAFETY: `c_path` is a valid NUL-terminated path.
        assert_eq!(unsafe { libc::mkfifo(c_path.as_ptr(), 0o600) }, 0);

        assert!(LogFile::open(fifo, None).is_err());
    }

    #[cfg(unix)]
    #[test]
    fn test_a_dangling_symlink_is_refused_and_its_target_not_created() {
        let dir = tempfile::tempdir().unwrap();
        let target = dir.path().join("target");
        let link = dir.path().join("dd.log");
        std::os::unix::fs::symlink(&target, &link).unwrap();

        assert!(LogFile::open(link, None).is_err());

        assert!(!target.exists());
    }

    #[cfg(unix)]
    #[test]
    fn test_a_device_is_refused() {
        assert!(LogFile::open(PathBuf::from("/dev/null"), None).is_err());
    }

    /// The Copilot case: the log name is a hard link to another file, and the link is removed
    /// after the open. The descriptor then has one link, so only the pathname check can tell.
    #[cfg(unix)]
    #[test]
    fn test_a_hard_link_removed_after_the_open_is_refused() {
        let dir = tempfile::tempdir().unwrap();
        let other = dir.path().join("other");
        std::fs::write(&other, b"untouched\n").unwrap();
        let log = dir.path().join("dd.log");
        std::fs::hard_link(&other, &log).unwrap();
        let file = OpenOptions::new().append(true).open(&log).unwrap();
        std::fs::remove_file(&log).unwrap();

        assert!(confirm_named(&file, &log).is_err());
    }

    /// The name is replaced after the open with a different file: the descriptor is not what
    /// the path names any more.
    #[cfg(unix)]
    #[test]
    fn test_a_path_swapped_after_the_open_is_refused() {
        let dir = tempfile::tempdir().unwrap();
        let log = dir.path().join("dd.log");
        let file = OpenOptions::new()
            .append(true)
            .create(true)
            .open(&log)
            .unwrap();
        std::fs::remove_file(&log).unwrap();
        std::fs::write(&log, b"other\n").unwrap();

        assert!(confirm_named(&file, &log).is_err());
    }

    #[cfg(unix)]
    #[test]
    fn test_an_unchanged_regular_file_passes_the_pathname_check() {
        let dir = tempfile::tempdir().unwrap();
        let log = dir.path().join("dd.log");
        let file = OpenOptions::new()
            .append(true)
            .create(true)
            .open(&log)
            .unwrap();

        assert!(confirm_named(&file, &log).is_ok());
    }

    /// The log file is deleted under the daemon with the console off. The write must reach a
    /// file the logs can be read from, not count as written to the unlinked one.
    #[cfg(unix)]
    #[test]
    fn test_a_log_file_deleted_while_open_is_reopened_on_the_next_write() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("dd.log");
        let mut file = LogFile::open(path.clone(), None).unwrap();
        assert!(file.write(b"first\n"));
        std::fs::remove_file(&path).unwrap();

        assert!(file.write(b"second\n"));

        assert_eq!(std::fs::read(&path).unwrap(), b"second\n");
    }

    /// The log path is replaced with a symlink after the file was deleted: the write is
    /// refused and the link's target is not written to, so the caller falls back to stdout.
    #[cfg(unix)]
    #[test]
    fn test_a_log_path_replaced_by_a_symlink_while_open_is_refused_and_not_followed() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("dd.log");
        let target = dir.path().join("target");
        std::fs::write(&target, b"untouched\n").unwrap();
        let mut file = LogFile::open(path.clone(), None).unwrap();
        std::fs::remove_file(&path).unwrap();
        std::os::unix::fs::symlink(&target, &path).unwrap();

        assert!(!file.write(b"after\n"));

        assert_eq!(std::fs::read(&target).unwrap(), b"untouched\n");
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
            console: true,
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
        std::fs::write(numbered(&path, 1), b"old").unwrap();
        // A directory in the parking spot cannot be cleared, so the roll that has to park `.1` fails.
        let blocker = numbered_name(&path, "parked");
        std::fs::create_dir(&blocker).unwrap();
        std::fs::write(blocker.join("keep"), b"x").unwrap();

        for _ in 0..3 {
            logger.log(&log_record!(log::Level::Info, "x"));
        }

        assert_eq!(lines(&path), 3, "no record is lost when the roll fails");
        assert_eq!(
            std::fs::read(numbered(&path, 1)).unwrap(),
            b"old",
            "the existing roll is untouched"
        );
        assert!(blocker.join("keep").exists());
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
        std::fs::write(numbered(&path, 1), b"old").unwrap();
        // A directory in the parking spot cannot be cleared, so finishing the stranded file fails.
        std::fs::create_dir(numbered_name(&path, "parked")).unwrap();

        roll_files(&path, 1);

        assert_eq!(std::fs::read(&path).unwrap(), b"live");
        assert_eq!(
            std::fs::read(numbered_name(&path, "rolling")).unwrap(),
            b"stranded"
        );
        assert_eq!(std::fs::read(numbered(&path, 1)).unwrap(), b"old");
    }

    #[test]
    fn test_failed_roll_keeps_every_roll_with_max_rolls_three() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, b"live").unwrap();
        for n in 1..=3 {
            std::fs::write(numbered(&path, n), format!("roll {n}")).unwrap();
        }
        // A directory in the parking spot cannot be cleared, so the roll fails before anything moves.
        std::fs::create_dir(numbered_name(&path, "parked")).unwrap();

        roll_files(&path, 3);

        assert_eq!(std::fs::read(&path).unwrap(), b"live");
        for n in 1..=3 {
            assert_eq!(
                std::fs::read(numbered(&path, n)).unwrap(),
                format!("roll {n}").as_bytes(),
                "roll {n} was lost"
            );
        }
    }

    #[test]
    fn test_prune_removes_rolls_past_a_gap() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, vec![b'a'; 4096]).unwrap();
        std::fs::write(numbered(&path, 1), b"one").unwrap();
        // `.2` is already gone, as after a deletion that failed partway: `.3` and `.4` must
        // still be pruned.
        std::fs::write(numbered(&path, 3), b"three").unwrap();
        std::fs::write(numbered(&path, 4), b"four").unwrap();
        let rotation = Rotation {
            max_size: 1024,
            max_rolls: 1,
        };
        let logger = make_logger(&path, log::Level::Info, Some(rotation));

        logger.log(&log_record!(log::Level::Info, "fresh"));

        assert_eq!(std::fs::metadata(numbered(&path, 1)).unwrap().len(), 4096);
        for n in 2..=4 {
            assert!(!numbered(&path, n).exists(), "roll {n} should be pruned");
        }
    }

    /// Search and write permission without read: names still resolve and files still move,
    /// but the directory cannot be listed, which is the failure `roll_indices` reports.
    #[cfg(unix)]
    #[test]
    fn test_roll_leaves_every_roll_when_the_directory_cannot_be_listed() {
        use std::os::unix::fs::PermissionsExt;

        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, b"live").unwrap();
        for n in 1..=3 {
            std::fs::write(numbered(&path, n), format!("roll {n}")).unwrap();
        }
        std::fs::set_permissions(dir.path(), std::fs::Permissions::from_mode(0o300)).unwrap();
        // Permissions do not apply to root, and then there is no failure to test.
        let listable = std::fs::read_dir(dir.path()).is_ok();
        if !listable {
            roll_files(&path, 3);
        }
        std::fs::set_permissions(dir.path(), std::fs::Permissions::from_mode(0o700)).unwrap();
        if listable {
            eprintln!("skipped: the directory is still listable, so this runs as root");
            return;
        }

        assert_eq!(std::fs::read(&path).unwrap(), b"live");
        for n in 1..=3 {
            assert_eq!(
                std::fs::read(numbered(&path, n)).unwrap(),
                format!("roll {n}").as_bytes(),
                "roll {n} was lost"
            );
        }
        assert!(!numbered_name(&path, "parked").exists());
        assert!(!numbered_name(&path, "rolling").exists());
    }

    #[test]
    fn test_open_finishes_a_staged_roll_even_when_rotation_is_now_disabled() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        let staged = numbered_name(&path, "rolling");
        std::fs::write(&staged, b"stranded").unwrap();
        let rotation = Rotation {
            max_size: 0,
            max_rolls: 1,
        };

        let _logger = make_logger(&path, log::Level::Info, Some(rotation));

        assert!(!staged.exists());
        assert_eq!(std::fs::read(numbered(&path, 1)).unwrap(), b"stranded");
    }

    #[test]
    fn test_a_record_larger_than_max_size_is_written_whole_and_rolls_next() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        // Smaller than any one formatted record.
        let rotation = Rotation {
            max_size: 8,
            max_rolls: 1,
        };
        let logger = make_logger(&path, log::Level::Info, Some(rotation));

        logger.log(&log_record!(log::Level::Info, "first"));

        assert_eq!(
            lines(&path),
            1,
            "an oversized record is not split or dropped"
        );
        assert!(!numbered(&path, 1).exists(), "an empty file never rolls");

        logger.log(&log_record!(log::Level::Info, "second"));

        assert!(
            std::fs::read_to_string(numbered(&path, 1))
                .unwrap()
                .contains("first")
        );
        assert!(std::fs::read_to_string(&path).unwrap().contains("second"));
    }

    /// Writes `agent.log` rolls and returns the contents of `agent.log.1..=n` in order, with
    /// `None` for a roll that does not exist.
    fn rolls(path: &Path, n: u32) -> Vec<Option<Vec<u8>>> {
        (1..=n)
            .map(|i| std::fs::read(numbered(path, i)).ok())
            .collect()
    }

    fn some(text: &str) -> Option<Vec<u8>> {
        Some(text.as_bytes().to_vec())
    }

    #[test]
    fn test_a_gap_below_the_oldest_roll_does_not_drop_it() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, b"live").unwrap();
        std::fs::write(numbered(&path, 1), b"A").unwrap();
        std::fs::write(numbered(&path, 3), b"C").unwrap();

        assert_eq!(roll_files(&path, 3), Roll::Rolled);

        assert_eq!(
            rolls(&path, 3),
            vec![some("live"), some("A"), some("C")],
            "`.3` had room and must stay"
        );
        assert!(!numbered_name(&path, "parked").exists());
    }

    #[test]
    fn test_a_missing_first_roll_just_takes_the_staged_file() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, b"live").unwrap();
        std::fs::write(numbered(&path, 2), b"B").unwrap();
        std::fs::write(numbered(&path, 3), b"C").unwrap();

        assert_eq!(roll_files(&path, 3), Roll::Rolled);

        assert_eq!(rolls(&path, 3), vec![some("live"), some("B"), some("C")]);
    }

    /// A roll with `max_rolls` 3 over `.1=A .2=B .3=C` stages the live file `S`, parks `C`,
    /// then moves `.2` and `.1` up. Cut short after each step, the next start has to
    /// finish it to `.1=S .2=A .3=B` and not lose `B`.
    #[test]
    fn test_open_finishes_a_roll_cut_short_after_each_step() {
        let after_park: [(u32, &str); 2] = [(1, "A"), (2, "B")];
        let after_two_to_three: [(u32, &str); 2] = [(1, "A"), (3, "B")];
        let after_one_to_two: [(u32, &str); 2] = [(2, "A"), (3, "B")];
        for state in [after_park, after_two_to_three, after_one_to_two] {
            let dir = tempfile::tempdir().unwrap();
            let path = dir.path().join("agent.log");
            std::fs::write(numbered_name(&path, "rolling"), b"S").unwrap();
            std::fs::write(numbered_name(&path, "parked"), b"C").unwrap();
            for (n, text) in state {
                std::fs::write(numbered(&path, n), text).unwrap();
            }
            let rotation = Rotation {
                max_size: 1024,
                max_rolls: 3,
            };

            let _logger = make_logger(&path, log::Level::Info, Some(rotation));

            assert_eq!(
                rolls(&path, 3),
                vec![some("S"), some("A"), some("B")],
                "from {state:?}"
            );
            assert!(!numbered_name(&path, "rolling").exists(), "from {state:?}");
            assert!(!numbered_name(&path, "parked").exists(), "from {state:?}");
        }
    }

    #[test]
    fn test_a_leftover_parked_file_is_removed_at_open_and_at_the_next_roll() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        let parked = numbered_name(&path, "parked");
        let rotation = Rotation {
            max_size: 1024,
            max_rolls: 3,
        };

        std::fs::write(&parked, b"stale").unwrap();
        let _logger = make_logger(&path, log::Level::Info, Some(rotation));
        assert!(!parked.exists(), "left by a roll cut short, at open");

        std::fs::write(&path, b"live").unwrap();
        std::fs::write(&parked, b"stale").unwrap();
        assert_eq!(roll_files(&path, 3), Roll::Rolled);
        assert!(!parked.exists(), "left by a roll cut short, at the roll");
        assert_eq!(rolls(&path, 1), vec![some("live")]);
    }

    #[test]
    fn test_a_leftover_parked_file_does_not_stop_the_roll_that_has_to_park() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, b"live").unwrap();
        for (n, text) in [(1, "A"), (2, "B"), (3, "C")] {
            std::fs::write(numbered(&path, n), text).unwrap();
        }
        std::fs::write(numbered_name(&path, "parked"), b"stale").unwrap();

        assert_eq!(roll_files(&path, 3), Roll::Rolled);

        assert_eq!(rolls(&path, 3), vec![some("live"), some("A"), some("B")]);
        assert!(!numbered_name(&path, "parked").exists());
    }

    #[test]
    fn test_a_failed_roll_is_retried_after_a_slack_not_a_whole_file() {
        let dir = tempfile::tempdir().unwrap();
        let (logger, path) = rotated_logger(dir.path(), 16, 1);
        std::fs::write(numbered(&path, 1), b"old").unwrap();
        // A directory in the parking spot cannot be cleared, so every roll fails.
        let blocker = numbered_name(&path, "parked");
        std::fs::create_dir(&blocker).unwrap();
        std::fs::write(blocker.join("keep"), b"x").unwrap();

        // The 17th record would pass `max_size`: the roll is tried, and fails.
        for _ in 0..17 {
            logger.log(&log_record!(log::Level::Info, "x"));
        }
        assert_eq!(lines(&path), 17);
        assert_eq!(std::fs::read(numbered(&path, 1)).unwrap(), b"old");
        std::fs::remove_dir_all(&blocker).unwrap();

        // Still inside the slack of `max_size / 8` (two records): no new attempt yet.
        logger.log(&log_record!(log::Level::Info, "x"));
        assert_eq!(lines(&path), 18);
        assert_eq!(std::fs::read(numbered(&path, 1)).unwrap(), b"old");

        // Past it, the roll is tried again, and now works. Not 16 records later.
        logger.log(&log_record!(log::Level::Info, "x"));
        assert_eq!(lines(&numbered(&path, 1)), 18);
        assert_eq!(lines(&path), 1);
    }

    /// A rename that fails on the calls numbered in `fail_at` (counting from 1) and is
    /// `std::fs::rename` otherwise.
    fn renaming_but_failing(
        fail_at: &[usize],
    ) -> impl Fn(&Path, &Path) -> std::io::Result<()> + use<'_> {
        let calls = std::cell::Cell::new(0usize);
        move |from: &Path, to: &Path| {
            calls.set(calls.get() + 1);
            if fail_at.contains(&calls.get()) {
                Err(std::io::Error::other("injected"))
            } else {
                std::fs::rename(from, to)
            }
        }
    }

    #[test]
    fn test_a_roll_that_fails_at_any_rename_puts_everything_back() {
        // With rolls `A B C` and room for three, `C` is parked (rename 1), then `.2` and `.1`
        // move up and the staged file is placed (renames 2 to 4). With `A B` there is room to
        // spare, so nothing is parked and there are 3 renames.
        for (rolls_before, renames) in [(vec!["A", "B", "C"], 4), (vec!["A", "B"], 3)] {
            for fail_at in 1..=renames {
                let dir = tempfile::tempdir().unwrap();
                let path = dir.path().join("agent.log");
                let staged = numbered_name(&path, "rolling");
                std::fs::write(&staged, b"S").unwrap();
                for (i, text) in rolls_before.iter().enumerate() {
                    std::fs::write(numbered(&path, i as u32 + 1), text).unwrap();
                }

                assert_eq!(
                    finish_staged_with(&path, &staged, 3, &renaming_but_failing(&[fail_at])),
                    Finish::Undone,
                    "{rolls_before:?}, rename {fail_at} fails"
                );

                let now = rolls(&path, 3);
                let expected: Vec<Option<Vec<u8>>> = (0..3)
                    .map(|i| rolls_before.get(i).map(|text| text.as_bytes().to_vec()))
                    .collect();
                assert_eq!(now, expected, "{rolls_before:?}, rename {fail_at} fails");
                assert_eq!(
                    std::fs::read(&staged).unwrap(),
                    b"S",
                    "{rolls_before:?}, rename {fail_at} fails"
                );
                assert!(
                    !numbered_name(&path, "parked").exists(),
                    "{rolls_before:?}, rename {fail_at} fails"
                );
            }
        }
    }

    /// When the undo fails too, the roll is left as an interrupted one is: the staged file and
    /// the parked roll stay, nothing is deleted, and finishing it afterwards loses nothing.
    #[test]
    fn test_a_roll_that_cannot_be_undone_is_left_for_the_next_one_to_finish() {
        // Renames of a roll of `A B C` (max 3): 1 park `C`, 2 `.2` up, 3 `.1` up, 4 place `S`,
        // then the undo: 5 `.2` back to `.1`, 6 `.3` back to `.2`, 7 `C` back from `.parked`.
        // The place fails at 4 together with one undo step, or the first shift fails at 2
        // and the restore of `C` (the next rename, 3) with it.
        for fail_at in [vec![4, 5], vec![4, 6], vec![4, 7], vec![2, 3]] {
            let dir = tempfile::tempdir().unwrap();
            let path = dir.path().join("agent.log");
            let staged = numbered_name(&path, "rolling");
            std::fs::write(&staged, b"S").unwrap();
            for (n, text) in [(1, "A"), (2, "B"), (3, "C")] {
                std::fs::write(numbered(&path, n), text).unwrap();
            }

            assert_eq!(
                finish_staged_with(&path, &staged, 3, &renaming_but_failing(&fail_at)),
                Finish::Stuck,
                "failing renames {fail_at:?}"
            );
            assert_eq!(std::fs::read(&staged).unwrap(), b"S", "{fail_at:?}");
            assert_eq!(
                std::fs::read(numbered_name(&path, "parked")).unwrap(),
                b"C",
                "{fail_at:?}"
            );

            assert_eq!(
                finish_staged(&path, &staged, 3),
                Finish::Done,
                "{fail_at:?}"
            );
            assert_eq!(
                rolls(&path, 3),
                vec![some("S"), some("A"), some("B")],
                "{fail_at:?}"
            );
            assert!(!staged.exists(), "{fail_at:?}");
            assert!(!numbered_name(&path, "parked").exists(), "{fail_at:?}");
        }
    }

    #[test]
    fn test_a_roll_that_cannot_be_undone_does_not_move_the_live_file_back() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, b"live").unwrap();
        for (n, text) in [(1, "A"), (2, "B"), (3, "C")] {
            std::fs::write(numbered(&path, n), text).unwrap();
        }
        // 1 stage the live file, 2 park, 3 and 4 shift, 5 place fails, 6 the first undo fails.
        let rename = renaming_but_failing(&[5, 6]);

        assert_eq!(roll_files_with(&path, 3, &rename), Roll::Fresh);

        assert!(!path.exists(), "the live path is free for a new file");
        assert_eq!(
            std::fs::read(numbered_name(&path, "rolling")).unwrap(),
            b"live"
        );
        assert_eq!(std::fs::read(numbered_name(&path, "parked")).unwrap(), b"C");

        // What the logger does next: a new live file, and the next roll finishes the old one.
        std::fs::write(&path, b"new").unwrap();
        assert_eq!(roll_files(&path, 3), Roll::Rolled);
        assert_eq!(rolls(&path, 3), vec![some("new"), some("live"), some("A")]);
    }

    #[test]
    fn test_a_small_live_file_still_prunes_the_rolls_above_a_lowered_max_rolls_at_open() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        std::fs::write(&path, b"small").unwrap();
        for n in 1..=5 {
            std::fs::write(numbered(&path, n), format!("roll {n}")).unwrap();
        }
        let rotation = Rotation {
            max_size: 1024,
            max_rolls: 2,
        };

        let _logger = make_logger(&path, log::Level::Info, Some(rotation));

        assert_eq!(rolls(&path, 2), vec![some("roll 1"), some("roll 2")]);
        for n in 3..=5 {
            assert!(!numbered(&path, n).exists(), "roll {n} should be pruned");
        }
        assert_eq!(std::fs::read(&path).unwrap(), b"small");
    }

    #[test]
    fn test_rotation_off_never_deletes_a_roll_at_open() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        for n in 1..=5 {
            std::fs::write(numbered(&path, n), format!("roll {n}")).unwrap();
        }
        let rotation = Rotation {
            max_size: 0,
            max_rolls: 2,
        };

        let _logger = make_logger(&path, log::Level::Info, Some(rotation));

        assert!(numbered(&path, 5).exists());
    }

    #[test]
    fn test_place_staged_refuses_while_the_first_roll_is_there() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent.log");
        let staged = numbered_name(&path, "rolling");
        std::fs::write(&staged, b"S").unwrap();
        std::fs::write(numbered(&path, 1), b"A").unwrap();

        assert!(!place_staged(&staged, &path, &|from, to| std::fs::rename(
            from, to
        )));
        assert_eq!(std::fs::read(&staged).unwrap(), b"S");
        assert_eq!(std::fs::read(numbered(&path, 1)).unwrap(), b"A");

        std::fs::remove_file(numbered(&path, 1)).unwrap();

        assert!(place_staged(&staged, &path, &|from, to| std::fs::rename(
            from, to
        )));
        assert!(!staged.exists());
        assert_eq!(std::fs::read(numbered(&path, 1)).unwrap(), b"S");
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
