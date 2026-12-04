// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Size-based log rotation, matching the Go Agent's
//! `pkg/util/log/slog/filewriter.RollingFileWriterSize` in postfix mode.
//!
//! Once the live file reaches `max_size`, the next write renames it to `<name>.<N>`,
//! where `N` is one more than the highest roll already on disk, and deletes the
//! lowest-numbered rolls beyond `max_rolls`. A `max_rolls` of 0 keeps every roll, as
//! `log_file_max_rolls: 0` does for the Agent.

use std::fs::{self, File, OpenOptions};
use std::io::{self, Write};
use std::path::{Path, PathBuf};

pub(crate) struct RollingFile {
    path: PathBuf,
    max_size: u64,
    max_rolls: usize,
    file: Option<File>,
    size: u64,
    /// Size at which the next roll is attempted: `max_size`, or later after a failed roll.
    roll_at: u64,
}

impl RollingFile {
    /// Opens `path` for appending, creating it and its parent directories if needed.
    pub(crate) fn open(path: PathBuf, max_size: u64, max_rolls: usize) -> io::Result<Self> {
        let mut rolling = Self {
            path,
            max_size,
            max_rolls,
            file: None,
            size: 0,
            roll_at: max_size,
        };
        rolling.open_if_needed()?;
        Ok(rolling)
    }

    fn open_if_needed(&mut self) -> io::Result<()> {
        if self.file.is_some() {
            return Ok(());
        }
        if let Some(parent) = self.path.parent()
            && !parent.as_os_str().is_empty()
        {
            fs::create_dir_all(parent)?;
        }
        let file = OpenOptions::new()
            .append(true)
            .create(true)
            .open(&self.path)?;
        // An existing file counts toward the limit, so a restart does not reset it.
        self.size = file.metadata()?.len();
        self.file = Some(file);
        Ok(())
    }

    /// Writes one record, rolling first if the live file has reached `max_size`.
    ///
    /// A failed roll does not drop the record: it is appended to the live file and the
    /// roll is retried once another `max_size` bytes have been written. On Windows a
    /// rename fails while another process holds the file without delete sharing.
    pub(crate) fn write_record(&mut self, buf: &[u8]) -> io::Result<()> {
        if self.file.is_some() && self.size >= self.roll_at {
            match self.roll() {
                Ok(()) => self.roll_at = self.max_size,
                Err(err) => {
                    let _ = io::stderr().write_all(
                        format!(
                            "WARNING: could not roll log file {}: {err}\n",
                            self.path.display()
                        )
                        .as_bytes(),
                    );
                    // Reopen first, so the threshold counts from the length the file has.
                    self.open_if_needed()?;
                    self.roll_at = self.size.saturating_add(self.max_size);
                }
            }
        }
        self.open_if_needed()?;
        let Some(file) = self.file.as_mut() else {
            return Err(io::Error::other("log file is not open"));
        };
        file.write_all(buf)?;
        self.size = self.size.saturating_add(buf.len() as u64);
        Ok(())
    }

    pub(crate) fn flush(&mut self) -> io::Result<()> {
        match self.file.as_mut() {
            Some(file) => file.flush(),
            None => Ok(()),
        }
    }

    fn roll(&mut self) -> io::Result<()> {
        // Close before renaming: Windows cannot rename a file this process holds open.
        self.file = None;
        let mut history = roll_history(&self.path)?;
        let next = history.last().map_or(1, |&n| n + 1);
        fs::rename(&self.path, rolled_path(&self.path, next))?;
        history.push(next);
        if self.max_rolls > 0 && history.len() > self.max_rolls {
            for &n in &history[..history.len() - self.max_rolls] {
                if let Err(err) = fs::remove_file(rolled_path(&self.path, n)) {
                    let _ = io::stderr().write_all(
                        format!("WARNING: could not delete old log roll: {err}\n").as_bytes(),
                    );
                }
            }
        }
        Ok(())
    }
}

/// Roll numbers already on disk for `path`, lowest first.
fn roll_history(path: &Path) -> io::Result<Vec<u64>> {
    let Some(name) = path.file_name().and_then(|name| name.to_str()) else {
        return Ok(Vec::new());
    };
    let prefix = format!("{name}.");
    let dir = match path.parent() {
        Some(parent) if !parent.as_os_str().is_empty() => parent,
        _ => Path::new("."),
    };
    let mut rolls: Vec<u64> = fs::read_dir(dir)?
        .filter_map(|entry| entry.ok())
        .filter(|entry| entry.file_type().is_ok_and(|kind| kind.is_file()))
        .filter_map(|entry| {
            entry
                .file_name()
                .to_str()?
                .strip_prefix(&prefix)?
                .parse()
                .ok()
        })
        .collect();
    rolls.sort_unstable();
    Ok(rolls)
}

fn rolled_path(path: &Path, n: u64) -> PathBuf {
    let mut rolled = path.as_os_str().to_owned();
    rolled.push(format!(".{n}"));
    PathBuf::from(rolled)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn read(path: &Path, n: u64) -> Option<String> {
        let path = if n == 0 {
            path.to_path_buf()
        } else {
            rolled_path(path, n)
        };
        fs::read_to_string(path).ok()
    }

    fn write_all(rolling: &mut RollingFile, records: &[&str]) {
        for record in records {
            rolling.write_record(record.as_bytes()).unwrap();
        }
    }

    #[test]
    fn rolls_on_the_first_write_after_reaching_max_size() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("test.log");
        let mut rolling = RollingFile::open(path.clone(), 10, 0).unwrap();

        write_all(&mut rolling, &["12345", "67890", "abc", "defghijk", "Z"]);

        assert_eq!(read(&path, 1).as_deref(), Some("1234567890"));
        assert_eq!(read(&path, 2).as_deref(), Some("abcdefghijk"));
        assert_eq!(read(&path, 0).as_deref(), Some("Z"));
    }

    #[test]
    fn keeps_only_the_newest_max_rolls() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("test.log");
        let mut rolling = RollingFile::open(path.clone(), 2, 1).unwrap();

        write_all(&mut rolling, &["aa", "bb", "cc", "dd"]);

        // Go's naming keeps counting up rather than shifting: the survivor is `.3`.
        assert_eq!(read(&path, 1), None);
        assert_eq!(read(&path, 2), None);
        assert_eq!(read(&path, 3).as_deref(), Some("cc"));
        assert_eq!(read(&path, 0).as_deref(), Some("dd"));
    }

    #[test]
    fn zero_max_rolls_keeps_every_roll() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("test.log");
        let mut rolling = RollingFile::open(path.clone(), 1, 0).unwrap();

        write_all(&mut rolling, &["a", "b", "c", "d"]);

        assert_eq!(read(&path, 1).as_deref(), Some("a"));
        assert_eq!(read(&path, 2).as_deref(), Some("b"));
        assert_eq!(read(&path, 3).as_deref(), Some("c"));
        assert_eq!(read(&path, 0).as_deref(), Some("d"));
    }

    #[test]
    fn existing_file_counts_toward_max_size() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("test.log");
        fs::write(&path, "0123456789").unwrap();
        let mut rolling = RollingFile::open(path.clone(), 10, 1).unwrap();

        write_all(&mut rolling, &["new"]);

        assert_eq!(read(&path, 1).as_deref(), Some("0123456789"));
        assert_eq!(read(&path, 0).as_deref(), Some("new"));
    }

    #[test]
    fn numbering_continues_from_rolls_already_on_disk() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("test.log");
        fs::write(rolled_path(&path, 7), "old").unwrap();
        fs::write(dir.path().join("test.log.notanumber"), "ignored").unwrap();
        fs::write(dir.path().join("other.log.9"), "ignored").unwrap();
        fs::write(&path, "full").unwrap();
        let mut rolling = RollingFile::open(path.clone(), 4, 0).unwrap();

        write_all(&mut rolling, &["next"]);

        assert_eq!(read(&path, 7).as_deref(), Some("old"));
        assert_eq!(read(&path, 8).as_deref(), Some("full"));
        assert_eq!(read(&path, 0).as_deref(), Some("next"));
        assert!(dir.path().join("test.log.notanumber").exists());
        assert!(dir.path().join("other.log.9").exists());
    }

    #[cfg(unix)]
    #[test]
    fn failed_roll_waits_for_another_max_size_bytes() {
        use std::os::unix::fs::PermissionsExt;

        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("test.log");
        fs::write(&path, "1234").unwrap();
        let mut rolling = RollingFile::open(path.clone(), 4, 1).unwrap();
        // A read-only directory makes the rename fail while appends still succeed, like
        // a Windows reader holding the file without delete sharing.
        fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o555)).unwrap();
        if fs::write(dir.path().join("probe"), "").is_ok() {
            // Running as root, which ignores directory permissions.
            fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o755)).unwrap();
            return;
        }

        write_all(&mut rolling, &["a"]);
        assert_eq!(
            rolling.roll_at, 8,
            "retry once another max_size bytes are written"
        );
        write_all(&mut rolling, &["b", "c"]);
        assert_eq!(rolling.roll_at, 8, "no retry before the new threshold");

        fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o755)).unwrap();
        write_all(&mut rolling, &["d", "e"]);

        assert_eq!(read(&path, 1).as_deref(), Some("1234abcd"));
        assert_eq!(read(&path, 0).as_deref(), Some("e"));
        assert_eq!(rolling.roll_at, 4);
    }

    #[test]
    fn creates_parent_directories() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("nested").join("dir").join("test.log");

        let mut rolling = RollingFile::open(path.clone(), 10, 1).unwrap();
        write_all(&mut rolling, &["hello"]);

        assert_eq!(read(&path, 0).as_deref(), Some("hello"));
    }
}
