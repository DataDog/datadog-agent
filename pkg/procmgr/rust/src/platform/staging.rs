// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Removal of the per-launch staging directory that `procmgr-all-in-one` creates.
//!
//! The directory sits in a parent that other containers can share (for example the
//! `/var/run/datadog-procmgr-staging` volume), so a path
//! checked once can name a different object when it is used again. The checks and the removal
//! therefore act on one directory descriptor opened without following links. Every entry is
//! then opened and unlinked relative to its parent descriptor, and the directory itself is
//! unlinked only if its name still refers to that same inode.

use std::ffi::{CStr, CString};
use std::io::{self, Read};
use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd, OwnedFd, RawFd};
use std::os::unix::ffi::OsStrExt;
use std::path::{Component, Path};

use nix::libc;

/// Directory name prefix of the per-launch `mktemp` staging directory created by `procmgr-all-in-one`.
const STARTUP_STAGING_PREFIX: &str = "procmgr-processes.d.";

/// File the entrypoint writes into the staging directory for this launch.
const STAGING_TOKEN_FILE: &str = ".dd-procmgr-cleanup";

/// Maximum byte length read from the token file, including its trailing newline. Tokens must be
/// at least 32 characters from `[A-Za-z0-9-]`, and any token file larger than this bound is
/// rejected.
const STAGING_TOKEN_MAX_LEN: u64 = 128;

/// The deepest directory nesting that is removed. A deeper tree is left in place.
const STAGING_MAX_DEPTH: usize = 256;

/// The most entries one directory may hold and still be removed. A larger directory is left in
/// place, so the names kept in memory during a removal stay bounded.
const STAGING_MAX_ENTRIES: usize = 1024;

/// The most names that may be held at once across the whole walk, sixteen full directories' worth.
/// A directory whose listing would pass it is left in place, so memory stays bounded for a deep
/// tree as well as a wide one.
const STAGING_MAX_HELD_ENTRIES: usize = 16_384;

/// Whether the entrypoint asked for staging cleanup by setting both `DD_PM_CLEANUP_DIR` and
/// `DD_PM_CLEANUP_TOKEN` to non-empty UTF-8 values. The token's format and match against the
/// directory are checked later, by the removal itself.
pub(crate) fn staging_cleanup_requested() -> bool {
    std::env::var("DD_PM_CLEANUP_DIR").is_ok_and(|raw| !raw.is_empty())
        && std::env::var("DD_PM_CLEANUP_TOKEN").is_ok_and(|token| !token.is_empty())
}

/// Remove `DD_PM_CLEANUP_DIR` after the children have stopped, giving up after `deadline`. The
/// entrypoint sets it, with `DD_PM_CLEANUP_TOKEN`, only for a staging directory this start created.
pub fn remove_startup_staging_dir(deadline: std::time::Duration) {
    let Ok(raw) = std::env::var("DD_PM_CLEANUP_DIR") else {
        return;
    };
    if raw.is_empty() {
        return;
    }
    let path = Path::new(&raw);
    let token = match std::env::var("DD_PM_CLEANUP_TOKEN") {
        Ok(token) if !token.is_empty() => token,
        _ => {
            log::warn!(
                "not removing DD_PM_CLEANUP_DIR {}: no cleanup token",
                path.display()
            );
            return;
        }
    };
    if let Err(err) = remove_checked_staging_dir(path, &token, deadline) {
        log::warn!(
            "DD_PM_CLEANUP_DIR {} was not removed: {err}",
            path.display()
        );
    }
}

fn remove_checked_staging_dir(
    path: &Path,
    token: &str,
    deadline: std::time::Duration,
) -> Result<(), String> {
    remove_staging_dir_within(path, token, deadline, remove_staging_dir_contents)
}

/// Runs `work` on a helper thread and waits at most `deadline` for its result. A stalled
/// filesystem then holds only that thread, and the caller gives up. The work is not cancelled, so
/// it may still finish after the caller has given up. `what` names the step in the error, and
/// `late_note` is appended to the timeout error.
fn within_deadline<T: Send + 'static>(
    deadline: std::time::Duration,
    what: &str,
    late_note: &str,
    work: impl FnOnce() -> T + Send + 'static,
) -> Result<T, String> {
    let (tx, rx) = std::sync::mpsc::channel();
    std::thread::Builder::new()
        .name("staging-cleanup".into())
        .spawn(move || {
            let _ = tx.send(work());
        })
        .map_err(|err| format!("cleanup thread could not start: {err}"))?;
    match rx.recv_timeout(deadline) {
        Ok(value) => Ok(value),
        Err(std::sync::mpsc::RecvTimeoutError::Timeout) => Err(format!(
            "{what} did not finish within {}s{late_note}",
            deadline.as_secs_f64()
        )),
        Err(std::sync::mpsc::RecvTimeoutError::Disconnected) => {
            Err(format!("{what} thread ended unexpectedly"))
        }
    }
}

/// Runs every check that must pass before anything inside the directory is touched, and returns
/// the directory opened without following links. Nothing is removed here. The eligibility check
/// and the removal both call this, so they cannot drift apart.
fn open_checked_staging_dir(path: &Path, token: &str) -> Result<OpenedStaging, String> {
    check_startup_staging_dir(path).map_err(str::to_string)?;
    let staging = open_staging_dir(path)?;
    check_parent_is_private(&staging.parent)?;
    check_staging_dir_on_parent_mount(&staging)?;
    check_staging_dir_owner(&staging.dir).map_err(str::to_string)?;
    check_staging_launch_token(&staging.dir, token).map_err(str::to_string)?;
    Ok(staging)
}

/// Why the staging directory named by `DD_PM_CLEANUP_DIR` would be refused, or `None` when the
/// removal may proceed. The checks run within `deadline` and remove nothing. Shutdown calls this
/// before it waits on process groups, so it does not wait for a directory that would be refused.
/// The removal still makes every check when it runs.
pub(crate) fn staging_cleanup_refusal(deadline: std::time::Duration) -> Option<String> {
    let raw = std::env::var("DD_PM_CLEANUP_DIR").unwrap_or_default();
    let token = std::env::var("DD_PM_CLEANUP_TOKEN").unwrap_or_default();
    within_deadline(deadline, "eligibility check", "", move || {
        open_checked_staging_dir(Path::new(&raw), &token).map(|_| ())
    })
    .and_then(|checked| checked)
    .err()
}

/// Removes the staging directory on a helper thread within `deadline`. `remove` empties the
/// opened directory, and the directory is unlinked after it.
///
/// Giving up is best effort: the helper thread is not cancelled, and a removal that was cut
/// off can leave the tree partly removed.
fn remove_staging_dir_within(
    path: &Path,
    token: &str,
    deadline: std::time::Duration,
    remove: impl FnOnce(&OwnedFd) -> Result<(), String> + Send + 'static,
) -> Result<(), String> {
    // A removal with no time left must not start: the helper thread would keep unlinking files
    // after the caller had already given up.
    if deadline.is_zero() {
        return Err("no time left for the removal".into());
    }
    let owned = path.to_path_buf();
    let token = token.to_string();
    let result = within_deadline(
        deadline,
        "removal",
        ", continuing in background",
        move || {
            open_checked_staging_dir(&owned, &token).and_then(|staging| {
                remove(&staging.dir)?;
                unlink_staging_dir(&staging)
            })
        },
    )?;
    result?;
    log::info!("removed staging directory {}", path.display());
    Ok(())
}

fn cstring(bytes: &[u8]) -> io::Result<CString> {
    CString::new(bytes).map_err(|_| io::Error::from_raw_os_error(libc::EINVAL))
}

/// Open `name` relative to `dirfd` (or the working directory for `AT_FDCWD`) as a directory.
/// With `nofollow`, a final symlink is an error instead of being followed.
fn open_dir_at(dirfd: RawFd, name: &CStr, nofollow: bool) -> io::Result<OwnedFd> {
    let mut flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC;
    if nofollow {
        flags |= libc::O_NOFOLLOW;
    }
    // SAFETY: `name` is a valid NUL-terminated string, and the descriptor is owned right away.
    let fd = unsafe { libc::openat(dirfd, name.as_ptr(), flags) };
    if fd < 0 {
        return Err(io::Error::last_os_error());
    }
    // SAFETY: `fd` is a new descriptor that nothing else owns.
    Ok(unsafe { OwnedFd::from_raw_fd(fd) })
}

/// The staging directory and the parent it was found in. The parent is resolved once, and
/// the directory and its final unlink are both relative to it, so a rename of an ancestor
/// while the tree is removed cannot send the unlink somewhere else.
struct OpenedStaging {
    parent: OwnedFd,
    name: CString,
    dir: OwnedFd,
}

fn open_staging_dir(path: &Path) -> Result<OpenedStaging, String> {
    let (Some(parent), Some(name)) = (path.parent(), path.file_name()) else {
        return Err("path has no parent directory".into());
    };
    let c_parent = cstring(parent.as_os_str().as_bytes()).map_err(|err| err.to_string())?;
    let name = cstring(name.as_bytes()).map_err(|err| err.to_string())?;
    let parent = open_dir_at(libc::AT_FDCWD, &c_parent, false)
        .map_err(|err| format!("parent directory could not be opened: {err}"))?;
    let dir =
        open_dir_at(parent.as_raw_fd(), &name, true).map_err(|err| match err.raw_os_error() {
            Some(libc::ENOENT) => "path does not exist".to_string(),
            Some(libc::ELOOP | libc::ENOTDIR) => "path is a symlink or not a directory".to_string(),
            _ => format!("directory could not be opened without following links: {err}"),
        })?;
    Ok(OpenedStaging { parent, name, dir })
}

fn fstat(fd: RawFd) -> io::Result<libc::stat> {
    // SAFETY: an all-zero `stat` is a valid value, and `fstat` fills it in.
    let mut st: libc::stat = unsafe { std::mem::zeroed() };
    // SAFETY: `st` is a valid out pointer.
    if unsafe { libc::fstat(fd, &mut st) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(st)
}

/// `fstatat` without following a final symlink.
fn fstatat_nofollow(dirfd: RawFd, name: &CStr) -> io::Result<libc::stat> {
    // SAFETY: an all-zero `stat` is a valid value, and `fstatat` fills it in.
    let mut st: libc::stat = unsafe { std::mem::zeroed() };
    // SAFETY: `name` is NUL-terminated and `st` is a valid out pointer.
    if unsafe { libc::fstatat(dirfd, name.as_ptr(), &mut st, libc::AT_SYMLINK_NOFOLLOW) } != 0 {
        return Err(io::Error::last_os_error());
    }
    Ok(st)
}

#[allow(
    clippy::unnecessary_cast,
    reason = "mode_t is u16 on macOS and u32 on Linux"
)]
fn is_dir(st: &libc::stat) -> bool {
    st.st_mode as u32 & libc::S_IFMT as u32 == libc::S_IFDIR as u32
}

/// The same directory entry: same device and inode.
fn same_object(a: &libc::stat, b: &libc::stat) -> bool {
    a.st_dev == b.st_dev && a.st_ino == b.st_ino
}

/// The parent is shared with other containers. A writer that the parent admits can replace the
/// staging directory's name after the checks, and the final unlink would then act on the
/// replacement. Refuse a parent that a user other than the owner can write to, unless it is
/// sticky: a sticky parent stops other users from replacing an entry that this user owns. The
/// parent must also be owned by this user or by root, since sticky does not restrict the owner.
#[allow(
    clippy::unnecessary_cast,
    reason = "mode_t is u16 on macOS and u32 on Linux"
)]
fn check_parent_is_private(parent: &OwnedFd) -> Result<(), String> {
    let st = fstat(parent.as_raw_fd()).map_err(|err| err.to_string())?;
    let euid = nix::unistd::Uid::effective().as_raw();
    if st.st_uid != euid && st.st_uid != 0 {
        return Err("parent directory is not owned by this process or root".into());
    }
    let mode = st.st_mode as u32;
    let writable_by_others = mode & 0o022 != 0;
    let sticky = mode & 0o1000 != 0;
    if writable_by_others && !sticky {
        return Err("parent directory is writable by other users and is not sticky".into());
    }
    Ok(())
}

/// The staging directory must be on the mount of its parent. A mount at the staging path holds
/// someone else's data, and the walk only checks mounts below the directory it starts from, so
/// this is checked before anything inside the directory is touched.
fn check_staging_dir_on_parent_mount(staging: &OpenedStaging) -> Result<(), String> {
    let parent_st = fstat(staging.parent.as_raw_fd()).map_err(|err| err.to_string())?;
    let dir_st = fstat(staging.dir.as_raw_fd()).map_err(|err| err.to_string())?;
    if dir_st.st_dev != parent_st.st_dev {
        return Err("directory is a mount point".into());
    }
    let parent_mount = Mount::of(&staging.parent, &parent_st).map_err(|err| err.to_string())?;
    match parent_mount.is_crossed_by(&staging.dir) {
        Ok(false) => Ok(()),
        Ok(true) => Err("directory is a mount point".into()),
        Err(err) => Err(err.to_string()),
    }
}

/// The owner is what ties the opened directory to this process.
fn check_staging_dir_owner(dir: &OwnedFd) -> Result<(), &'static str> {
    let st = fstat(dir.as_raw_fd()).map_err(|_| "directory metadata could not be read")?;
    if !is_dir(&st) {
        return Err("path is not a directory");
    }
    if st.st_uid != nix::unistd::Uid::effective().as_raw() {
        return Err("directory is not owned by this process");
    }
    Ok(())
}

/// The token is what ties the opened directory to the launch that created it. The file is
/// opened relative to the directory without following links, and read with a bound.
fn check_staging_launch_token(dir: &OwnedFd, token: &str) -> Result<(), &'static str> {
    if token.len() < 32
        || !token
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || byte == b'-')
    {
        return Err("cleanup token is not a launch token");
    }
    let name = cstring(STAGING_TOKEN_FILE.as_bytes()).map_err(|_| "token name is invalid")?;
    // SAFETY: `name` is NUL-terminated, and the descriptor is owned right away.
    let fd = unsafe {
        libc::openat(
            dir.as_raw_fd(),
            name.as_ptr(),
            libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_NONBLOCK | libc::O_CLOEXEC,
        )
    };
    if fd < 0 {
        let err = io::Error::last_os_error();
        return Err(match err.raw_os_error() {
            Some(libc::ENOENT) => "cleanup token file is missing",
            Some(libc::ELOOP) => "cleanup token file is a symlink",
            _ => "cleanup token file could not be read",
        });
    }
    // SAFETY: `fd` is a new descriptor that nothing else owns.
    let file = std::fs::File::from(unsafe { OwnedFd::from_raw_fd(fd) });
    let meta = file
        .metadata()
        .map_err(|_| "cleanup token file could not be read")?;
    if !meta.file_type().is_file() {
        return Err("cleanup token file is not a regular file");
    }
    let mut bytes = Vec::new();
    file.take(STAGING_TOKEN_MAX_LEN + 1)
        .read_to_end(&mut bytes)
        .map_err(|_| "cleanup token file could not be read")?;
    if bytes.len() as u64 > STAGING_TOKEN_MAX_LEN {
        return Err("cleanup token file is too large");
    }
    let stored = bytes.strip_suffix(b"\n").unwrap_or(&bytes);
    if stored != token.as_bytes() {
        return Err("cleanup token does not match this directory");
    }
    Ok(())
}

/// Checks the shape of the path only. This is an advisory filter that refuses what is plainly
/// not a staging directory, before anything is opened. What the path names is decided by the
/// descriptor that `open_staging_dir` opens without following links, and by the owner and
/// token checks on that descriptor.
fn check_startup_staging_dir(path: &Path) -> Result<(), &'static str> {
    if !path.is_absolute() {
        return Err("path is not absolute");
    }
    // A path ending in "/" or "/." can name a symlink's target, and file_name() ignores both
    // suffixes, so refuse them before the name check.
    let raw = path.as_os_str().as_encoded_bytes();
    if raw.ends_with(b"/") || raw.ends_with(b"/.") {
        return Err("path ends with a separator or .");
    }
    if path
        .components()
        .any(|component| component == Component::ParentDir)
    {
        return Err("path contains ..");
    }
    let Some(name) = path.file_name().and_then(|name| name.to_str()) else {
        return Err("path has no directory name");
    };
    let Some(suffix) = name.strip_prefix(STARTUP_STAGING_PREFIX) else {
        return Err("directory was not created as a per-launch staging directory");
    };
    if suffix.len() < 6 || !suffix.chars().all(|ch| ch.is_ascii_alphanumeric()) {
        return Err("directory name is not a mktemp suffix");
    }
    Ok(())
}

/// Empty the opened directory. Entries are reached only through descriptors, so a link inside
/// the tree is unlinked and never followed, and a directory swapped for another object while
/// the tree is walked is not entered. Directories get `u+rwx` through their own descriptor, so a
/// mode 0555 copy is removable. Files keep their mode: unlinking one needs access to its
/// directory only, and a file hard-linked into the tree shares its inode with the original
/// outside it. Best effort: an entry that cannot be removed does not stop the others, and the
/// first failure is returned.
///
/// A directory that has no owner read bit and was made by a service cannot be opened without a
/// path, and no path is used here, so it and what it holds stay until the volume is removed.
/// The entrypoint repairs the modes of the copies it stages, so only directories that a
/// service creates later are affected.
fn remove_staging_dir_contents(dir: &OwnedFd) -> Result<(), String> {
    let st = fstat(dir.as_raw_fd()).map_err(|err| err.to_string())?;
    let mount = Mount::of(dir, &st).map_err(|err| err.to_string())?;
    make_owner_accessible(dir.as_raw_fd(), &st);
    remove_dir_contents(dir, mount, 0, STAGING_MAX_DEPTH)
}

/// The mount the staging directory is on. A directory that is on another mount is not entered:
/// its contents belong to something else, and emptying them would delete data outside the
/// tree. The device number catches a mount of another filesystem. The mount id also catches a
/// bind mount of the same filesystem, wherever the kernel reports one (see `mount_id`). On Linux
/// a mount whose id cannot be read is refused, because the device number alone cannot tell a
/// bind mount of the same filesystem apart (see `require_known_mount_id`).
#[derive(Clone, Copy)]
struct Mount {
    dev: libc::dev_t,
    id: Option<u64>,
}

impl Mount {
    fn of(fd: &OwnedFd, st: &libc::stat) -> io::Result<Self> {
        Ok(Self {
            dev: st.st_dev,
            id: require_known_mount_id(mount_id(fd.as_raw_fd())?)?,
        })
    }

    /// Whether a directory opened as `fd` is on another mount than this one. When the id is
    /// known for one side only, the answer is yes: a directory whose mount cannot be told apart
    /// from this one is not entered.
    fn is_crossed_by(&self, fd: &OwnedFd) -> io::Result<bool> {
        Ok(match (self.id, mount_id(fd.as_raw_fd())?) {
            (None, None) => false,
            (Some(root), Some(other)) => root != other,
            _ => true,
        })
    }
}

/// The id of the mount an open descriptor was reached through, or `None` where the system
/// reports none. `statx` gives it on Linux 5.8 and later. Before that, or where a filter denies
/// `statx`, `/proc/self/fdinfo` gives the same id (Linux 3.15 and later) while `/proc` is
/// readable. Other platforms report none, and the device number is all there is.
#[cfg(target_os = "linux")]
fn mount_id(fd: RawFd) -> io::Result<Option<u64>> {
    match statx_mount_id(fd)? {
        Some(id) => Ok(Some(id)),
        None => fdinfo_mount_id(fd),
    }
}

/// Linux has mount ids, so the device number alone is not enough to rule out a bind mount. When
/// no id can be read, the mount cannot be checked and the walk must not start.
fn require_known_mount_id(id: Option<u64>) -> io::Result<Option<u64>> {
    if cfg!(target_os = "linux") && id.is_none() {
        return Err(io::Error::other(
            "mount id could not be read, so mount boundaries cannot be checked",
        ));
    }
    Ok(id)
}

/// `statx` is called by syscall because the C library of an older sysroot may not export a
/// wrapper for it.
#[cfg(target_os = "linux")]
fn statx_mount_id(fd: RawFd) -> io::Result<Option<u64>> {
    // SAFETY: an all-zero `statx` is a valid value, and the kernel fills it in.
    let mut stx: libc::statx = unsafe { std::mem::zeroed() };
    loop {
        // SAFETY: the path is a NUL-terminated empty string, which with AT_EMPTY_PATH names
        // `fd` itself, and `stx` is a valid out pointer. Every argument is passed as a C long.
        let rc = unsafe {
            libc::syscall(
                libc::SYS_statx,
                fd as libc::c_long,
                c"".as_ptr() as libc::c_long,
                libc::AT_EMPTY_PATH as libc::c_long,
                libc::STATX_MNT_ID as libc::c_long,
                &mut stx as *mut libc::statx as libc::c_long,
            )
        };
        if rc == 0 {
            break;
        }
        let err = io::Error::last_os_error();
        return match err.raw_os_error() {
            Some(libc::EINTR) => continue,
            Some(libc::ENOSYS | libc::EPERM | libc::EINVAL) => Ok(None),
            _ => Err(err),
        };
    }
    Ok((stx.stx_mask & libc::STATX_MNT_ID != 0).then_some(stx.stx_mnt_id))
}

/// The `mnt_id:` line of `/proc/self/fdinfo/<fd>`. A `/proc` that is missing or closed to this
/// process means no id. Any other failure is reported.
#[cfg(target_os = "linux")]
fn fdinfo_mount_id(fd: RawFd) -> io::Result<Option<u64>> {
    let mut text = String::new();
    match std::fs::File::open(format!("/proc/self/fdinfo/{fd}")) {
        Ok(file) => {
            file.take(4096).read_to_string(&mut text)?;
        }
        Err(err)
            if matches!(
                err.raw_os_error(),
                Some(libc::ENOENT | libc::ENOTDIR | libc::EACCES)
            ) =>
        {
            return Ok(None);
        }
        Err(err) => return Err(err),
    }
    parse_fdinfo_mount_id(&text)
}

#[cfg(any(target_os = "linux", test))]
fn parse_fdinfo_mount_id(text: &str) -> io::Result<Option<u64>> {
    let Some(value) = text.lines().find_map(|line| line.strip_prefix("mnt_id:")) else {
        return Ok(None);
    };
    value
        .trim()
        .parse()
        .map(Some)
        .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "mnt_id is not a number"))
}

#[cfg(not(target_os = "linux"))]
fn mount_id(_fd: RawFd) -> io::Result<Option<u64>> {
    Ok(None)
}

#[allow(
    clippy::unnecessary_cast,
    reason = "mode_t is u16 on macOS and u32 on Linux"
)]
fn make_owner_accessible(fd: RawFd, st: &libc::stat) {
    let mode = st.st_mode as u32 & 0o7777;
    if mode & 0o700 != 0o700 {
        // SAFETY: `fd` is an open descriptor. A failure is left for the unlink to report.
        let _ = unsafe { libc::fchmod(fd, (mode | 0o700) as libc::mode_t) };
    }
}

fn remove_dir_contents(
    dir: &OwnedFd,
    root: Mount,
    depth: usize,
    max_depth: usize,
) -> Result<(), String> {
    let mut held = 0;
    remove_dir_contents_with(dir, root, depth, max_depth, &mut held, &mut |_| {})
}

/// `remove_dir_contents`, with `before_unlink` run for each nested directory after it is emptied
/// and before its name is checked again. The name is relative to `dir`. Tests use the hook to act
/// as a writer that replaces the name during the walk.
///
/// The name is checked against the emptied descriptor just before the unlink. That narrows the
/// window in which a replacement can be removed to the gap between that check and `unlinkat`. The
/// two calls are still separate, so a writer running as the same user can replace the name in
/// that gap. The unlink then removes only an empty directory, as with `unlink_staging_dir`.
fn remove_dir_contents_with(
    dir: &OwnedFd,
    root: Mount,
    depth: usize,
    max_depth: usize,
    held: &mut usize,
    before_unlink: &mut dyn FnMut(&CStr),
) -> Result<(), String> {
    // The listing stops at the smaller of the per-directory cap and what the walk may still hold,
    // so a refused directory never keeps a name past the total.
    let allowance = STAGING_MAX_HELD_ENTRIES.saturating_sub(*held);
    let limit = STAGING_MAX_ENTRIES.min(allowance);
    let names = match list_dir(dir, limit) {
        Ok(names) => names,
        Err(ListError::TooMany) if limit < STAGING_MAX_ENTRIES => {
            return Err(format!(
                "directory could not be listed: more than {STAGING_MAX_HELD_ENTRIES} entries are held at once"
            ));
        }
        Err(ListError::TooMany) => {
            return Err(format!(
                "directory could not be listed: more than {STAGING_MAX_ENTRIES} entries"
            ));
        }
        Err(ListError::Io(err)) => {
            return Err(format!("directory could not be listed: {err}"));
        }
    };
    let count = names.len();
    *held += count;
    let mut first_error: Option<String> = None;
    let mut note = |what: String| {
        first_error.get_or_insert(what);
    };
    for name in names {
        let shown = name.to_string_lossy().into_owned();
        let st = match fstatat_nofollow(dir.as_raw_fd(), &name) {
            Ok(st) => st,
            Err(err) if err.kind() == io::ErrorKind::NotFound => continue,
            Err(err) => {
                note(format!("{shown}: {err}"));
                continue;
            }
        };
        if !is_dir(&st) {
            if let Err(err) = unlink_entry(dir.as_raw_fd(), &name, 0) {
                note(format!("{shown}: {err}"));
            }
            continue;
        }
        if st.st_dev != root.dev {
            note(format!("{shown}: is a mount point"));
            continue;
        }
        if depth >= max_depth {
            note(format!("{shown}: directories are nested too deeply"));
            continue;
        }
        let child = match open_dir_at(dir.as_raw_fd(), &name, true) {
            Ok(child) => child,
            Err(err) if err.kind() == io::ErrorKind::NotFound => continue,
            Err(err) => {
                note(format!("{shown}: {err}"));
                continue;
            }
        };
        // The name can lead through a bind mount that `fstatat` could not tell from a plain
        // directory, so what was opened decides.
        match root.is_crossed_by(&child) {
            Ok(false) => {}
            Ok(true) => {
                note(format!("{shown}: is a mount point"));
                continue;
            }
            Err(err) => {
                note(format!("{shown}: {err}"));
                continue;
            }
        }
        let opened = match fstat(child.as_raw_fd()) {
            Ok(opened) if same_object(&st, &opened) => opened,
            Ok(_) => {
                note(format!("{shown}: was replaced while it was removed"));
                continue;
            }
            Err(err) => {
                note(format!("{shown}: {err}"));
                continue;
            }
        };
        make_owner_accessible(child.as_raw_fd(), &opened);
        if let Err(err) =
            remove_dir_contents_with(&child, root, depth + 1, max_depth, held, before_unlink)
        {
            note(format!("{shown}/{err}"));
        }
        before_unlink(name.as_c_str());
        // The name is checked again, against the descriptor that was emptied, because the
        // earlier check was made before the walk. A replaced name is left in place.
        match fstatat_nofollow(dir.as_raw_fd(), &name) {
            Ok(current) if same_object(&current, &opened) => {}
            Ok(_) => {
                note(format!("{shown}: was replaced while it was removed"));
                continue;
            }
            Err(err) if err.kind() == io::ErrorKind::NotFound => continue,
            Err(err) => {
                note(format!("{shown}: {err}"));
                continue;
            }
        }
        if let Err(err) = unlink_entry(dir.as_raw_fd(), &name, libc::AT_REMOVEDIR) {
            note(format!("{shown}: {err}"));
        }
    }
    *held -= count;
    first_error.map_or(Ok(()), Err)
}

/// `unlinkat`, where an entry that is already gone counts as removed.
fn unlink_entry(dirfd: RawFd, name: &CStr, flags: libc::c_int) -> io::Result<()> {
    // SAFETY: `name` is NUL-terminated. This unlinks the entry itself and never follows it.
    if unsafe { libc::unlinkat(dirfd, name.as_ptr(), flags) } == 0 {
        return Ok(());
    }
    let err = io::Error::last_os_error();
    if err.kind() == io::ErrorKind::NotFound {
        Ok(())
    } else {
        Err(err)
    }
}

/// Why a directory could not be listed.
#[derive(Debug)]
enum ListError {
    /// The directory holds more names than the limit allows.
    TooMany,
    Io(io::Error),
}

/// The entry names of an open directory, without `.` and `..`. A directory with more names than
/// `limit` is refused before the name past the limit is kept.
fn list_dir(dir: &OwnedFd, limit: usize) -> Result<Vec<CString>, ListError> {
    let dup = dir.try_clone().map_err(ListError::Io)?;
    let raw = dup.into_raw_fd();
    // SAFETY: `raw` is an open directory descriptor. `fdopendir` owns it on success.
    let stream = unsafe { libc::fdopendir(raw) };
    if stream.is_null() {
        let err = io::Error::last_os_error();
        // SAFETY: `fdopendir` failed, so `raw` is still ours to close.
        unsafe { libc::close(raw) };
        return Err(ListError::Io(err));
    }
    // The duplicate shares its offset with `dir`, so start from the beginning.
    // SAFETY: `stream` is a valid open directory stream.
    unsafe { libc::rewinddir(stream) };
    let mut names = Vec::new();
    let mut failure = None;
    let mut too_many = false;
    loop {
        // A null return is either the end or an error, and only errno tells them apart.
        nix::errno::Errno::clear();
        // SAFETY: `stream` is a valid open directory stream.
        let entry = unsafe { libc::readdir(stream) };
        if entry.is_null() {
            let err = io::Error::last_os_error();
            match err.raw_os_error() {
                Some(0) | None => {}
                Some(libc::EINTR) => continue,
                Some(_) => failure = Some(err),
            }
            break;
        }
        // SAFETY: `d_name` is a NUL-terminated name inside the entry that `readdir` returned.
        let name = unsafe { CStr::from_ptr((*entry).d_name.as_ptr()) };
        if name.to_bytes() != b"." && name.to_bytes() != b".." {
            if names.len() == limit {
                too_many = true;
                break;
            }
            names.push(name.to_owned());
        }
    }
    // SAFETY: `stream` is open, and this also closes the duplicated descriptor.
    let closed = unsafe { libc::closedir(stream) };
    if let Some(err) = failure {
        return Err(ListError::Io(err));
    }
    if too_many {
        return Err(ListError::TooMany);
    }
    if closed != 0 {
        return Err(ListError::Io(io::Error::last_os_error()));
    }
    Ok(names)
}

/// Unlink the emptied directory from the parent it was opened in, but only if the name still
/// refers to the directory that was checked and emptied. A replaced name is left alone.
///
/// The check and the unlink are two calls, so a writer to the parent can still replace the name
/// between them. `check_parent_is_private` refuses a parent that other users can write to, which
/// closes that window for other users. A writer running as the same user, or the parent's owner
/// (sticky does not restrict the owner), can still race it. The unlink then removes only an empty
/// directory, since `AT_REMOVEDIR` refuses a non-empty one.
fn unlink_staging_dir(staging: &OpenedStaging) -> Result<(), String> {
    unlink_staging_dir_with(staging, &mut || {})
}

/// `unlink_staging_dir`, with `before_unlink` run after the name was checked and before the
/// unlink. Tests use the hook to act as a writer that moves the name away in that gap.
fn unlink_staging_dir_with(
    staging: &OpenedStaging,
    before_unlink: &mut dyn FnMut(),
) -> Result<(), String> {
    let opened = fstat(staging.dir.as_raw_fd()).map_err(|err| err.to_string())?;
    match fstatat_nofollow(staging.parent.as_raw_fd(), &staging.name) {
        Ok(current) if same_object(&current, &opened) => {}
        Ok(_) => return Err("directory was replaced before it could be removed".into()),
        // The name is gone, so the directory was moved or removed by someone else. It is not
        // reported as removed here: a moved directory still exists under its new name.
        Err(err) if err.kind() == io::ErrorKind::NotFound => {
            return Err("the staging name disappeared before it could be removed".into());
        }
        Err(err) => return Err(err.to_string()),
    }
    before_unlink();
    // Called directly rather than through `unlink_entry`, which maps ENOENT to success. A rename
    // between the check above and this unlink must not be reported as removed.
    // SAFETY: `staging.name` is NUL-terminated. The call removes only this entry, never following
    // a link, and `AT_REMOVEDIR` refuses a non-empty directory.
    if unsafe {
        libc::unlinkat(
            staging.parent.as_raw_fd(),
            staging.name.as_ptr(),
            libc::AT_REMOVEDIR,
        )
    } == 0
    {
        return Ok(());
    }
    let err = io::Error::last_os_error();
    if err.kind() == io::ErrorKind::NotFound {
        return Err("the staging name disappeared before it could be removed".into());
    }
    Err(err.to_string())
}

#[cfg(all(test, unix))]
mod startup_staging_tests {
    use super::{
        ListError, Mount, STAGING_MAX_DEPTH, STAGING_MAX_ENTRIES, STAGING_MAX_HELD_ENTRIES,
        STAGING_TOKEN_FILE, STARTUP_STAGING_PREFIX, check_startup_staging_dir, fstat, list_dir,
        open_staging_dir, remove_checked_staging_dir, remove_dir_contents,
        remove_dir_contents_with, remove_staging_dir_contents, remove_staging_dir_within,
        require_known_mount_id, unlink_staging_dir_with,
    };
    use crate::platform::STAGING_CLEANUP_BUDGET;
    use std::fs;
    use std::os::fd::{AsRawFd, OwnedFd};
    use std::os::unix::fs::PermissionsExt;
    use std::path::Path;

    #[test]
    fn a_removal_with_no_time_left_never_starts() {
        let root = tempfile::tempdir().unwrap();
        make_private_root(root.path());
        let ours = root.path().join(staging_name());
        fs::create_dir_all(&ours).unwrap();
        let token = "0123456789abcdef0123456789abcdef";
        fs::write(ours.join(STAGING_TOKEN_FILE), format!("{token}\n")).unwrap();

        // Any removal that started would return "ran", not the zero-budget error.
        let err = remove_staging_dir_within(&ours, token, std::time::Duration::ZERO, |_| {
            Err("ran".into())
        })
        .unwrap_err();
        assert!(err.contains("no time left"), "{err}");
        assert!(
            ours.is_dir(),
            "a zero-budget removal must leave the directory alone"
        );
    }

    /// Create a test root that only its owner can write, whatever the caller's umask is. The
    /// parent check refuses a group-writable parent, so a 0775 root from a permissive umask
    /// would fail the removal tests for the wrong reason.
    fn make_private_root(path: &Path) {
        fs::create_dir_all(path).unwrap();
        fs::set_permissions(path, fs::Permissions::from_mode(0o700)).unwrap();
    }

    /// A removal that never returns must not hold the caller past the deadline, and the
    /// directory is left in place.
    #[test]
    fn a_stalled_removal_is_abandoned_at_the_deadline() {
        // `tempdir` takes its mode from the umask, so make the root private before the parent
        // check sees it. The directory is removed when the test ends.
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let ours = root.join(staging_name());
        fs::create_dir_all(&ours).unwrap();
        let token = "0123456789abcdef0123456789abcdef";
        fs::write(ours.join(STAGING_TOKEN_FILE), format!("{token}\n")).unwrap();

        // The removal waits until this sender is dropped at the end of the test, then fails so
        // the helper thread never unlinks anything after it was abandoned.
        let (release, blocked) = std::sync::mpsc::channel::<()>();
        let (finished, helper_done) = std::sync::mpsc::channel::<()>();
        let started = std::time::Instant::now();
        let result = remove_staging_dir_within(
            &ours,
            token,
            std::time::Duration::from_millis(100),
            move |_| {
                let _ = blocked.recv();
                let _ = finished.send(());
                Err("abandoned".into())
            },
        );
        assert!(started.elapsed() < std::time::Duration::from_secs(5));
        let err = result.expect_err("a removal past the deadline must fail");
        assert!(err.contains("did not finish"), "{err}");
        assert!(ours.exists());
        drop(release);
        helper_done
            .recv_timeout(std::time::Duration::from_secs(5))
            .expect("the helper thread ends once released");
    }

    fn staging_name() -> String {
        format!("{STARTUP_STAGING_PREFIX}{}", &uuid_like()[..6])
    }

    fn uuid_like() -> String {
        // Eight hex digits for any pid, so the six-character slice cannot panic.
        format!("{:08x}", std::process::id())
    }

    #[test]
    fn removes_only_the_named_staging_directory() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let ours = root.join(staging_name());
        let nested = ours.join("services").join("custom");
        fs::create_dir_all(&nested).unwrap();
        fs::write(nested.join("run"), b"#!/bin/sh\n").unwrap();
        fs::set_permissions(&nested, fs::Permissions::from_mode(0o555)).unwrap();
        let other = root.join("procmgr-processes.d");
        fs::create_dir_all(&other).unwrap();

        let token = "01234567-89ab-cdef-0123-456789abcdef";
        fs::write(ours.join(STAGING_TOKEN_FILE), format!("{token}\n")).unwrap();
        remove_checked_staging_dir(&ours, token, STAGING_CLEANUP_BUDGET).unwrap();
        assert!(!ours.exists());
        assert!(other.exists());
        assert!(check_startup_staging_dir(&other).is_err());
        assert!(check_startup_staging_dir(Path::new("procmgr-processes.d.abcdef")).is_err());
        assert!(
            check_startup_staging_dir(&root.join("procmgr-processes.d.abcdef").join("..")).is_err()
        );
    }

    /// Unlinking a file needs write and search access on its directory, not on the file. A file
    /// hard-linked into the tree shares its inode with the original, so a chmod on it would change
    /// the original too.
    #[test]
    fn removal_leaves_file_modes_and_hard_linked_files_alone() {
        use std::os::unix::fs::MetadataExt;
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let outside = root.join("outside");
        fs::write(&outside, b"x").unwrap();
        fs::set_permissions(&outside, fs::Permissions::from_mode(0o444)).unwrap();
        // A link inside the tree to a directory outside it must not be followed either.
        let outside_dir = root.join("outside-dir");
        fs::create_dir_all(&outside_dir).unwrap();
        fs::set_permissions(&outside_dir, fs::Permissions::from_mode(0o555)).unwrap();

        let ours = root.join(staging_name());
        let nested = ours.join("services").join("custom");
        fs::create_dir_all(&nested).unwrap();
        fs::hard_link(&outside, nested.join("linked")).unwrap();
        std::os::unix::fs::symlink(&outside_dir, nested.join("dir-link")).unwrap();
        fs::write(nested.join("read-only"), b"x").unwrap();
        fs::set_permissions(nested.join("read-only"), fs::Permissions::from_mode(0o444)).unwrap();
        fs::set_permissions(&nested, fs::Permissions::from_mode(0o555)).unwrap();

        let token = "01234567-89ab-cdef-0123-456789abcdef";
        fs::write(ours.join(STAGING_TOKEN_FILE), format!("{token}\n")).unwrap();
        remove_checked_staging_dir(&ours, token, STAGING_CLEANUP_BUDGET).unwrap();

        assert!(!ours.exists(), "a read-only file must not block removal");
        assert_eq!(
            fs::metadata(&outside).unwrap().mode() & 0o7777,
            0o444,
            "the hard-linked original must keep its mode"
        );
        assert_eq!(
            fs::metadata(&outside_dir).unwrap().mode() & 0o7777,
            0o555,
            "a link to a directory outside the tree must not be followed"
        );
        assert!(outside_dir.exists(), "removal must not follow the link");
        fs::set_permissions(&outside_dir, fs::Permissions::from_mode(0o755)).unwrap();
    }

    #[test]
    fn refuses_symlink_named_as_staging_dir_even_with_trailing_separator() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let target = root.join("target");
        fs::create_dir_all(&target).unwrap();
        fs::write(target.join("keep"), b"x").unwrap();
        let link = root.join(staging_name());
        std::os::unix::fs::symlink(&target, &link).unwrap();
        let token = "0123456789abcdef0123456789abcdef";
        fs::write(target.join(STAGING_TOKEN_FILE), format!("{token}\n")).unwrap();

        // The shape check does not look at the filesystem, so the open is what refuses it.
        assert!(check_startup_staging_dir(&link).is_ok());
        assert!(
            open_staging_dir(&link).is_err(),
            "the staging directory must be opened without following a link"
        );
        assert!(remove_checked_staging_dir(&link, token, STAGING_CLEANUP_BUDGET).is_err());
        for raw in [
            format!("{}/", link.display()),
            format!("{}/.", link.display()),
        ] {
            assert!(check_startup_staging_dir(Path::new(&raw)).is_err(), "{raw}");
            assert!(
                remove_checked_staging_dir(Path::new(&raw), token, STAGING_CLEANUP_BUDGET).is_err()
            );
        }
        assert!(target.join("keep").exists());
        assert!(target.join(STAGING_TOKEN_FILE).exists());
    }

    /// The checks and the removal act on the directory that was opened, not on the path. A path
    /// that is swapped for a link or another directory after the open must not redirect them,
    /// and the swapped-in name must survive the final unlink.
    #[test]
    fn removal_follows_the_opened_directory_not_the_path() {
        use std::os::unix::fs::MetadataExt;
        for replacement_is_link in [true, false] {
            let tmp = tempfile::tempdir().unwrap();
            let root = tmp.path();
            make_private_root(root);
            let outside = root.join("outside");
            fs::create_dir_all(outside.join("inner")).unwrap();
            fs::write(outside.join("precious"), b"x").unwrap();
            fs::set_permissions(outside.join("inner"), fs::Permissions::from_mode(0o555)).unwrap();

            let ours = root.join(staging_name());
            fs::create_dir_all(ours.join("services")).unwrap();
            fs::write(ours.join("services").join("run"), b"x").unwrap();
            let token = "01234567-89ab-cdef-0123-456789abcdef";
            fs::write(ours.join(STAGING_TOKEN_FILE), format!("{token}\n")).unwrap();
            let moved = root.join("moved");

            // The swap happens after the directory was opened and checked, as another process
            // sharing the parent could do it.
            let (ours_in, moved_in, outside_in) = (ours.clone(), moved.clone(), outside.clone());
            let err = remove_staging_dir_within(
                &ours,
                token,
                std::time::Duration::from_secs(10),
                move |dir| {
                    fs::rename(&ours_in, &moved_in).unwrap();
                    if replacement_is_link {
                        std::os::unix::fs::symlink(&outside_in, &ours_in).unwrap();
                    } else {
                        fs::create_dir_all(ours_in.join("other")).unwrap();
                        fs::write(ours_in.join("other").join("keep"), b"x").unwrap();
                    }
                    remove_staging_dir_contents(dir)
                },
            )
            .unwrap_err();
            assert!(err.contains("replaced"), "{err}");

            assert_eq!(
                fs::read_dir(&moved).unwrap().count(),
                0,
                "the opened directory is emptied"
            );
            assert!(
                moved.exists(),
                "the opened directory is not unlinked by a stale name"
            );
            assert!(outside.join("precious").exists());
            assert_eq!(
                fs::metadata(outside.join("inner")).unwrap().mode() & 0o7777,
                0o555
            );
            if replacement_is_link {
                assert!(
                    fs::symlink_metadata(&ours)
                        .unwrap()
                        .file_type()
                        .is_symlink()
                );
            } else {
                assert!(ours.join("other").join("keep").exists());
            }
            fs::set_permissions(outside.join("inner"), fs::Permissions::from_mode(0o755)).unwrap();
        }
    }

    /// A directory that cannot be removed does not stop the rest of the tree from going, and the
    /// failure is reported.
    #[test]
    fn a_blocked_entry_is_reported_and_the_rest_is_removed() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let ours = root.join(staging_name());
        let blocked = ours.join("blocked");
        fs::create_dir_all(&blocked).unwrap();
        fs::write(blocked.join("inner"), b"x").unwrap();
        fs::write(ours.join("sibling"), b"x").unwrap();
        // No owner bits at all: the directory cannot be opened to be repaired.
        fs::set_permissions(&blocked, fs::Permissions::from_mode(0o000)).unwrap();

        let opened = open_staging_dir(&ours).unwrap();
        let result = remove_staging_dir_contents(&opened.dir);
        if nix::unistd::Uid::effective().is_root() {
            // Root ignores directory modes, so nothing is blocked for it.
            result.unwrap();
            assert!(!ours.join("blocked").exists());
        } else {
            let err = result.unwrap_err();
            assert!(err.contains("blocked"), "{err}");
            assert!(
                ours.join("blocked").exists(),
                "a directory that cannot be opened stays"
            );
        }
        assert!(
            !ours.join("sibling").exists(),
            "other entries are still removed"
        );

        // Root removed it, so there may be nothing left to repair.
        let _ = fs::set_permissions(&blocked, fs::Permissions::from_mode(0o755));
    }

    /// A tree nested past the limit is reported and left in place. The walk holds one descriptor
    /// per level, so the test uses a small limit and does not depend on the fd limit.
    #[test]
    fn a_tree_nested_past_the_limit_is_reported_and_left_in_place() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let ours = root.join(staging_name());
        let deep = ours.join(["d"; 10].join("/"));
        fs::create_dir_all(&deep).unwrap();
        let opened = open_staging_dir(&ours).unwrap();
        let st = fstat(opened.dir.as_raw_fd()).unwrap();
        let mount = Mount::of(&opened.dir, &st).unwrap();

        let err = remove_dir_contents(&opened.dir, mount, 0, 8).unwrap_err();
        assert!(err.contains("nested too deeply"), "{err}");
        assert!(deep.exists(), "the deepest directory is left in place");

        // Within the limit, the same tree is removed.
        remove_dir_contents(&opened.dir, mount, 0, 16).unwrap();
        assert!(!ours.join("d").exists());
    }

    fn fill_dir(dir: &Path, entries: usize) {
        fs::create_dir_all(dir).unwrap();
        for i in 0..entries {
            fs::write(dir.join(format!("f{i}")), b"").unwrap();
        }
    }

    /// A directory at the entry cap is listed, and one more entry is refused before the name past
    /// the limit is kept, so the walk never holds more than the cap for one directory.
    #[test]
    fn a_directory_with_too_many_entries_is_not_listed() {
        let tmp = tempfile::tempdir().unwrap();
        let at_cap = tmp.path().join("at-cap");
        fill_dir(&at_cap, STAGING_MAX_ENTRIES);
        let at_cap_fd = OwnedFd::from(fs::File::open(&at_cap).unwrap());
        assert_eq!(
            list_dir(&at_cap_fd, STAGING_MAX_ENTRIES).unwrap().len(),
            STAGING_MAX_ENTRIES
        );
        // A smaller limit (the walk's remaining allowance) refuses the same directory.
        assert!(matches!(
            list_dir(&at_cap_fd, STAGING_MAX_ENTRIES - 1),
            Err(ListError::TooMany)
        ));

        let over = tmp.path().join("over");
        fill_dir(&over, STAGING_MAX_ENTRIES + 1);
        let over_fd = OwnedFd::from(fs::File::open(&over).unwrap());
        assert!(matches!(
            list_dir(&over_fd, STAGING_MAX_ENTRIES),
            Err(ListError::TooMany)
        ));
    }

    /// A nested directory over the entry cap is reported and left in place, and the rest of the
    /// staging directory is still walked.
    #[test]
    fn a_nested_directory_over_the_entry_cap_is_left_in_place() {
        let tmp = tempfile::tempdir().unwrap();
        make_private_root(tmp.path());
        let ours = tmp.path().join(staging_name());
        fs::create_dir(&ours).unwrap();
        let wide = ours.join("wide");
        fill_dir(&wide, STAGING_MAX_ENTRIES + 1);
        fs::create_dir(ours.join("narrow")).unwrap();

        let opened = open_staging_dir(&ours).unwrap();
        let st = fstat(opened.dir.as_raw_fd()).unwrap();
        let mount = Mount::of(&opened.dir, &st).unwrap();

        let err = remove_dir_contents(&opened.dir, mount, 0, STAGING_MAX_DEPTH).unwrap_err();
        assert!(err.contains("could not be listed"), "{err}");
        assert!(
            wide.join("f0").exists(),
            "the oversized directory is left in place"
        );
        assert!(
            !ours.join("narrow").exists(),
            "the other directory is still removed"
        );
    }

    /// The names held across the walk are bounded in total, not only per directory. Each level
    /// is under the per-directory cap, but the ancestors together would pass the total, so the
    /// deepest directory is left in place with its contents.
    #[test]
    fn a_chain_holding_too_many_names_at_once_is_left_in_place() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let ours = root.join(staging_name());
        fs::create_dir(&ours).unwrap();
        // Every level but the last holds `STAGING_MAX_ENTRIES` names: its files plus one subdirectory.
        let levels = STAGING_MAX_HELD_ENTRIES / STAGING_MAX_ENTRIES + 2;
        let mut dir = ours.clone();
        for level in 0..levels {
            for i in 0..STAGING_MAX_ENTRIES - 1 {
                fs::write(dir.join(format!("f{i}")), b"").unwrap();
            }
            dir = dir.join(format!("d{level}"));
            fs::create_dir(&dir).unwrap();
        }

        let opened = open_staging_dir(&ours).unwrap();
        let st = fstat(opened.dir.as_raw_fd()).unwrap();
        let mount = Mount::of(&opened.dir, &st).unwrap();

        let err = remove_dir_contents(&opened.dir, mount, 0, STAGING_MAX_DEPTH).unwrap_err();
        assert!(err.contains("held at once"), "{err}");
        // The directories above `refused_level` hold `STAGING_MAX_HELD_ENTRIES` names between
        // them (16 directories of `STAGING_MAX_ENTRIES` each), so the next one is the first that
        // would pass the total.
        let refused_level = STAGING_MAX_HELD_ENTRIES / STAGING_MAX_ENTRIES - 1;
        let mut refused = ours.clone();
        for level in 0..=refused_level {
            refused = refused.join(format!("d{level}"));
        }
        assert!(
            refused.join("f0").exists(),
            "the directory that would pass the total is left in place"
        );
    }

    /// Skips a bind-mount test. Set `PROCMGR_REQUIRE_BIND_MOUNT_TESTS=1` where bind mounts are
    /// permitted (for example a `--privileged` container), so a skip there fails instead.
    #[cfg(target_os = "linux")]
    fn skip_bind_mount_test(reason: &str) {
        if std::env::var_os("PROCMGR_REQUIRE_BIND_MOUNT_TESTS").is_some_and(|v| v == "1") {
            panic!(
                "PROCMGR_REQUIRE_BIND_MOUNT_TESTS=1 but the bind-mount test cannot run: {reason}"
            );
        }
        eprintln!("skipped: {reason}");
    }

    /// Unmounts a bind mount when dropped, so a failed assertion does not leave it behind.
    #[cfg(target_os = "linux")]
    struct BindMount {
        target: std::ffi::CString,
        mounted: bool,
    }

    #[cfg(target_os = "linux")]
    impl BindMount {
        fn new(source: &Path, target: &Path) -> std::io::Result<Self> {
            use std::os::unix::ffi::OsStrExt;
            let source = std::ffi::CString::new(source.as_os_str().as_bytes()).unwrap();
            let target = std::ffi::CString::new(target.as_os_str().as_bytes()).unwrap();
            // SAFETY: both paths are NUL-terminated, and the other arguments may be null.
            let rc = unsafe {
                nix::libc::mount(
                    source.as_ptr(),
                    target.as_ptr(),
                    std::ptr::null(),
                    nix::libc::MS_BIND,
                    std::ptr::null(),
                )
            };
            if rc != 0 {
                return Err(std::io::Error::last_os_error());
            }
            Ok(Self {
                target,
                mounted: true,
            })
        }

        /// Unmounts the target now. A failed unmount leaves `mounted` set, so `Drop` retries it.
        fn release(&mut self) {
            if self.mounted {
                // SAFETY: `target` is NUL-terminated.
                let rc = unsafe { nix::libc::umount2(self.target.as_ptr(), nix::libc::MNT_DETACH) };
                self.mounted = rc != 0;
            }
        }
    }

    #[cfg(target_os = "linux")]
    impl Drop for BindMount {
        fn drop(&mut self) {
            self.release();
        }
    }

    /// A bind mount of a directory on the same filesystem has the same device number, so only
    /// the mount id tells it apart. Needs root and permission to mount.
    #[cfg(target_os = "linux")]
    #[test]
    fn a_bind_mount_inside_the_tree_is_not_entered() {
        if !nix::unistd::Uid::effective().is_root() {
            skip_bind_mount_test("needs root to bind mount");
            return;
        }
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let outside = root.join("outside");
        fs::create_dir_all(&outside).unwrap();
        fs::write(outside.join("precious"), b"x").unwrap();
        let ours = root.join(staging_name());
        let mounted = ours.join("mounted");
        fs::create_dir_all(&mounted).unwrap();
        fs::write(ours.join("sibling"), b"x").unwrap();
        let mut bind = match BindMount::new(&outside, &mounted) {
            Ok(bind) => bind,
            Err(err) => {
                skip_bind_mount_test(&format!("bind mount failed: {err}"));
                return;
            }
        };

        let opened = open_staging_dir(&ours).unwrap();
        let result = remove_staging_dir_contents(&opened.dir);
        bind.release();

        let err = result.unwrap_err();
        assert!(err.contains("mount point"), "{err}");
        assert!(
            outside.join("precious").exists(),
            "the bind-mounted directory must not be emptied"
        );
        assert!(!ours.join("sibling").exists());
    }

    /// A bind mount placed exactly at the staging path is not the staging directory, so its
    /// contents are not emptied even though the token file in it matches.
    #[cfg(target_os = "linux")]
    #[test]
    fn a_bind_mount_at_the_staging_path_is_not_emptied() {
        if !nix::unistd::Uid::effective().is_root() {
            skip_bind_mount_test("needs root to bind mount");
            return;
        }
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let outside = root.join("outside");
        fs::create_dir_all(&outside).unwrap();
        fs::write(outside.join("precious"), b"x").unwrap();
        let token = "0123456789abcdef0123456789abcdef";
        fs::write(outside.join(STAGING_TOKEN_FILE), format!("{token}\n")).unwrap();
        let ours = root.join(staging_name());
        fs::create_dir_all(&ours).unwrap();
        let mut bind = match BindMount::new(&outside, &ours) {
            Ok(bind) => bind,
            Err(err) => {
                skip_bind_mount_test(&format!("bind mount failed: {err}"));
                return;
            }
        };

        let result = remove_checked_staging_dir(&ours, token, STAGING_CLEANUP_BUDGET);
        bind.release();

        let err = result.unwrap_err();
        assert!(err.contains("mount point"), "{err}");
        assert!(
            outside.join("precious").exists(),
            "a mount at the staging path must not be emptied"
        );
    }

    /// A parent that other users can write to can have the staging name replaced. A sticky
    /// parent keeps other users from replacing an entry that this user owns.
    #[test]
    fn a_parent_writable_by_others_is_refused_unless_sticky() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let ours = root.join(staging_name());
        fs::create_dir_all(&ours).unwrap();
        let token = "0123456789abcdef0123456789abcdef";
        fs::write(ours.join(STAGING_TOKEN_FILE), format!("{token}\n")).unwrap();

        // Group-writable is refused too, not only world-writable.
        fs::set_permissions(root, fs::Permissions::from_mode(0o775)).unwrap();
        let err = remove_checked_staging_dir(&ours, token, STAGING_CLEANUP_BUDGET).unwrap_err();
        assert!(err.contains("writable by other users"), "{err}");
        assert!(ours.exists());

        fs::set_permissions(root, fs::Permissions::from_mode(0o777)).unwrap();
        let err = remove_checked_staging_dir(&ours, token, STAGING_CLEANUP_BUDGET).unwrap_err();
        assert!(err.contains("writable by other users"), "{err}");
        assert!(ours.exists());

        fs::set_permissions(root, fs::Permissions::from_mode(0o1777)).unwrap();
        remove_checked_staging_dir(&ours, token, STAGING_CLEANUP_BUDGET).unwrap();
        assert!(!ours.exists());
    }

    /// The total budget is given back as each directory is finished, so siblings that would pass
    /// the total if their names were all held at once are each removed in turn.
    #[test]
    fn siblings_that_together_pass_the_total_are_all_removed() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let ours = root.join(staging_name());
        fs::create_dir(&ours).unwrap();
        // Seventeen siblings of 1023 names is more than the total, but only one is held at a time.
        let siblings = STAGING_MAX_HELD_ENTRIES / (STAGING_MAX_ENTRIES - 1) + 1;
        for i in 0..siblings {
            fill_dir(&ours.join(format!("s{i}")), STAGING_MAX_ENTRIES - 1);
        }

        let opened = open_staging_dir(&ours).unwrap();
        let st = fstat(opened.dir.as_raw_fd()).unwrap();
        let mount = Mount::of(&opened.dir, &st).unwrap();

        remove_dir_contents(&opened.dir, mount, 0, STAGING_MAX_DEPTH).unwrap();
        assert_eq!(fs::read_dir(&ours).unwrap().count(), 0);
    }

    /// On Linux a mount id that cannot be read refuses the walk. Elsewhere there are no mount ids,
    /// so the device number is all there is and an unknown id is not an error.
    #[test]
    fn an_unknown_mount_id_fails_closed_only_on_linux() {
        assert_eq!(require_known_mount_id(Some(7)).unwrap(), Some(7));
        if cfg!(target_os = "linux") {
            assert!(require_known_mount_id(None).is_err());
        } else {
            assert_eq!(require_known_mount_id(None).unwrap(), None);
        }
    }

    #[test]
    fn refuses_an_oversized_token_file() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let ours = root.join(staging_name());
        fs::create_dir_all(&ours).unwrap();
        let token = "0123456789abcdef0123456789abcdef";
        fs::write(
            ours.join(STAGING_TOKEN_FILE),
            format!("{token}{}", "x".repeat(4096)),
        )
        .unwrap();

        assert_eq!(
            remove_checked_staging_dir(&ours, token, STAGING_CLEANUP_BUDGET).unwrap_err(),
            "cleanup token file is too large"
        );
        assert!(ours.exists());
    }

    #[test]
    fn refuses_a_directory_without_this_launch_token() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path();
        make_private_root(root);
        let ours = root.join(staging_name());
        fs::create_dir_all(&ours).unwrap();
        let token = "0123456789abcdef0123456789abcdef";
        fs::write(ours.join(STAGING_TOKEN_FILE), format!("{token}\n")).unwrap();
        let wrong = "fedcba9876543210fedcba9876543210";

        assert!(remove_checked_staging_dir(&ours, wrong, STAGING_CLEANUP_BUDGET).is_err());
        assert!(ours.exists());
        assert!(remove_checked_staging_dir(&ours, "", STAGING_CLEANUP_BUDGET).is_err());
        assert!(ours.exists());
        fs::remove_file(ours.join(STAGING_TOKEN_FILE)).unwrap();
        assert!(remove_checked_staging_dir(&ours, token, STAGING_CLEANUP_BUDGET).is_err());
        assert!(ours.exists());

        let short = "short";
        fs::write(ours.join(STAGING_TOKEN_FILE), format!("{short}\n")).unwrap();
        assert!(remove_checked_staging_dir(&ours, short, STAGING_CLEANUP_BUDGET).is_err());
        assert!(ours.exists());

        fs::remove_file(ours.join(STAGING_TOKEN_FILE)).unwrap();
        let token_target = root.join("token-target");
        fs::write(&token_target, format!("{token}\n")).unwrap();
        std::os::unix::fs::symlink(&token_target, ours.join(STAGING_TOKEN_FILE)).unwrap();
        assert!(remove_checked_staging_dir(&ours, token, STAGING_CLEANUP_BUDGET).is_err());
        assert!(ours.exists());
        assert!(token_target.exists());

        fs::remove_file(ours.join(STAGING_TOKEN_FILE)).unwrap();
        fs::create_dir(ours.join(STAGING_TOKEN_FILE)).unwrap();
        assert_eq!(
            remove_checked_staging_dir(&ours, token, STAGING_CLEANUP_BUDGET).unwrap_err(),
            "cleanup token file is not a regular file"
        );
        assert!(ours.exists());
    }

    /// A nested directory that is replaced after it was emptied must survive the unlink. The
    /// replacement is empty, which is the case the unlink would otherwise remove. The name is
    /// swapped just before the walk checks it again, which is the window the check narrows.
    #[test]
    fn a_nested_directory_replaced_during_the_walk_survives() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path().to_path_buf();
        make_private_root(&root);
        let ours = root.join(staging_name());
        let services = ours.join("services");
        let victim = services.join("victim");
        let moved = services.join("victim-moved");
        fs::create_dir_all(&victim).unwrap();

        let opened = open_staging_dir(&ours).unwrap();
        let st = fstat(opened.dir.as_raw_fd()).unwrap();
        let mount = Mount::of(&opened.dir, &st).unwrap();
        let (victim_in, moved_in) = (victim.clone(), moved.clone());
        let result = remove_dir_contents_with(
            &opened.dir,
            mount,
            0,
            STAGING_MAX_DEPTH,
            &mut 0,
            &mut |name| {
                if name.to_bytes() == b"victim" {
                    fs::rename(&victim_in, &moved_in).unwrap();
                    fs::create_dir(&victim_in).unwrap();
                }
            },
        );

        let err = result.unwrap_err();
        assert!(err.contains("replaced"), "{err}");
        assert!(
            victim.is_dir(),
            "the replacement directory must survive the unlink"
        );
        assert!(
            moved.is_dir(),
            "the emptied original is still under its new name"
        );
    }

    /// A name that moves away after the check, and before the unlink, is reported as gone. The
    /// moved directory is not removed by a stale name.
    #[test]
    fn a_name_moved_between_the_check_and_the_unlink_is_not_reported_as_removed() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path().to_path_buf();
        make_private_root(&root);
        let ours = root.join(staging_name());
        fs::create_dir(&ours).unwrap();
        let moved = root.join("moved-in-the-gap");
        let staging = open_staging_dir(&ours).unwrap();

        let (ours_in, moved_in) = (ours.clone(), moved.clone());
        let err = unlink_staging_dir_with(&staging, &mut || {
            fs::rename(&ours_in, &moved_in).unwrap();
        })
        .unwrap_err();
        assert!(err.contains("disappeared"), "{err}");
        assert!(moved.is_dir(), "the moved directory is still there");
    }

    /// A staging name that disappears during the removal is not reported as removed. The removal
    /// empties the opened directory, which now lives under another name, so the error says it
    /// was not removed here.
    #[test]
    fn a_staging_name_that_vanishes_is_not_reported_as_removed() {
        let tmp = tempfile::tempdir().unwrap();
        let root = tmp.path().to_path_buf();
        make_private_root(&root);
        let ours = root.join(staging_name());
        fs::create_dir_all(&ours).unwrap();
        let moved = root.join("moved-away");
        let token = "0123456789abcdef0123456789abcdef";
        fs::write(ours.join(STAGING_TOKEN_FILE), format!("{token}\n")).unwrap();

        let (ours_in, moved_in) = (ours.clone(), moved.clone());
        let err = remove_staging_dir_within(
            &ours,
            token,
            std::time::Duration::from_secs(5),
            move |dir| {
                fs::rename(&ours_in, &moved_in).unwrap();
                remove_staging_dir_contents(dir)
            },
        )
        .unwrap_err();
        assert!(err.contains("disappeared"), "{err}");
        assert!(
            moved.is_dir(),
            "the directory is still there under its new name"
        );
    }

    #[test]
    fn parse_fdinfo_mount_id_handles_valid_missing_and_malformed() {
        assert_eq!(
            super::parse_fdinfo_mount_id("pos:\t0\nflags:\t02000000\nmnt_id:\t42\nino:\t7\n")
                .unwrap(),
            Some(42)
        );
        assert_eq!(
            super::parse_fdinfo_mount_id("pos:\t0\nflags:\t02000000\n").unwrap(),
            None
        );
        let err = super::parse_fdinfo_mount_id("mnt_id:\tnot-a-number\n").unwrap_err();
        assert_eq!(err.kind(), std::io::ErrorKind::InvalidData);
    }
}
