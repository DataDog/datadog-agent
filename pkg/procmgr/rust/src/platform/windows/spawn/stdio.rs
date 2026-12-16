// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use anyhow::{Result, bail};
use log::warn;
use std::path::Path;
use std::ptr;
use windows_sys::Win32::Foundation::{
    CloseHandle, DUPLICATE_SAME_ACCESS, DuplicateHandle, HANDLE, HANDLE_FLAG_INHERIT,
    INVALID_HANDLE_VALUE, SetHandleInformation,
};
use windows_sys::Win32::Storage::FileSystem::{
    CreateFileW, FILE_APPEND_DATA, FILE_ATTRIBUTE_NORMAL, FILE_GENERIC_READ, FILE_GENERIC_WRITE,
    FILE_SHARE_DELETE, FILE_SHARE_READ, FILE_SHARE_WRITE, OPEN_ALWAYS, OPEN_EXISTING,
};
use windows_sys::Win32::System::Console::GetStdHandle;
use windows_sys::Win32::System::Threading::GetCurrentProcess;

use crate::spawn::StdioSetting;

use super::super::wide;
use super::credential::SpawnCredential;
use super::logon::{logon_user_credentials, logon_user_token, with_impersonated_token};

/// Map a processes.d stdio setting to an inheritable Win32 handle for the child.
///
/// On Windows, children inherit stdio via HANDLEs, not file descriptors. We impersonate the
/// spawn account when opening log paths so ACLs match that user. Refuses the spawn on a stop
/// (`ErrorKind::Interrupted`); any other bounded-call failure or open error warns and falls back
/// to inherit or NUL, as on Unix.
///
/// Returns the handle along with the path if a log file was actually opened.
pub(super) fn map_stdio_setting(
    process_name: &str,
    setting: &StdioSetting,
    kind: u32,
    credential: &SpawnCredential,
) -> Result<(MappedStdioHandle, Option<std::path::PathBuf>)> {
    match setting {
        StdioSetting::Null => Ok((MappedStdioHandle::nul()?, None)),
        StdioSetting::Inherit => Ok((map_stdio_inherit(kind)?, None)),
        StdioSetting::File(path) => {
            let path_str = path.to_string_lossy();
            match open_log_file(
                process_name,
                path_str.as_ref(),
                credential,
                open_stdio_file_as_account,
            )? {
                Some(handle) => Ok((handle, Some(path.clone()))),
                None => Ok((map_stdio_inherit(kind)?, None)),
            }
        }
    }
}

/// Opens a stdio log file through `open`. `None` means fall back to inherit. Refuses the spawn
/// only when [`crate::stop::bounded`] returns `ErrorKind::Interrupted` (a stop was requested).
/// Any other bounded failure (timeout, admission refusal, thread spawn failure, or helper panic)
/// or open error warns and falls back, as on Unix.
fn open_log_file(
    process_name: &str,
    path: &str,
    credential: &SpawnCredential,
    open: OpenFn,
) -> Result<Option<MappedStdioHandle>> {
    let process = process_name.to_owned();
    let owned_path = path.to_owned();
    let credential = credential.clone();
    let opened = match crate::stop::bounded(Path::new(path), move || {
        OpenOutcome(open(&process, &owned_path, credential))
    }) {
        Ok(outcome) => outcome.0,
        Err(e) if e.kind() == std::io::ErrorKind::Interrupted => {
            return Err(anyhow::Error::new(e).context(format!("[{process_name}] {path}")));
        }
        Err(e) => Err(anyhow::Error::new(e)),
    };
    match opened {
        Ok(handle) => Ok(Some(handle)),
        Err(e) => {
            warn!(
                "[{process_name}] failed to open stdio file {path}: {e:#}, falling back to inherit"
            );
            Ok(None)
        }
    }
}

/// Inherit duplicates the current standard handle; a service without one
/// retains the NUL fallback.
fn map_stdio_inherit(kind: u32) -> Result<MappedStdioHandle> {
    map_stdio_source(unsafe { GetStdHandle(kind) })
}

fn map_stdio_source(source: HANDLE) -> Result<MappedStdioHandle> {
    // INVALID_HANDLE_VALUE is also a Win32 pseudo-handle for the current process.
    // Never let DuplicateHandle turn a missing standard stream into that object.
    if source.is_null() || source == INVALID_HANDLE_VALUE {
        return MappedStdioHandle::nul();
    }
    match duplicate_inheritable_handle(source) {
        Ok(handle) => Ok(MappedStdioHandle(handle)),
        Err(error) => {
            warn!("standard stream duplication failed: {error}; using NUL");
            MappedStdioHandle::nul()
        }
    }
}

pub(super) fn map_stdio_handle_nul() -> Result<MappedStdioHandle> {
    MappedStdioHandle::nul()
}

pub(crate) struct MappedStdioHandle(HANDLE);

impl MappedStdioHandle {
    pub(crate) fn raw(&self) -> HANDLE {
        self.0
    }

    fn nul() -> Result<Self> {
        Ok(Self(open_nul_handle(
            FILE_GENERIC_READ | FILE_GENERIC_WRITE,
        )?))
    }
}

impl Drop for MappedStdioHandle {
    fn drop(&mut self) {
        if !self.0.is_null() {
            unsafe {
                CloseHandle(self.0);
            }
        }
    }
}

/// Carries a handle to another thread. `HANDLE` is not `Send` on its own.
struct OpenOutcome(Result<MappedStdioHandle>);

// SAFETY: the handle is owned solely by this value.
unsafe impl Send for OpenOutcome {}

/// Carries handles to a discard thread. `HANDLE` is not `Send` on its own.
struct DiscardedHandles {
    _handles: Vec<MappedStdioHandle>,
}

// SAFETY: each handle is owned solely by this value.
unsafe impl Send for DiscardedHandles {}

/// Closes `handles` together on a detached thread, as the caller holds the process table write
/// lock. `files` names the deduplicated files the handles hold, so the discard counts toward each
/// file's per-path limit.
pub(super) fn discard_off_thread(handles: Vec<MappedStdioHandle>, files: &[&Path]) {
    crate::stop::drop_detached(files, DiscardedHandles { _handles: handles });
}

/// Takes the credential by value, so the open can drop it before it blocks.
type OpenFn = fn(&str, &str, SpawnCredential) -> Result<MappedStdioHandle>;

fn open_stdio_file_as_account(
    process_name: &str,
    path: &str,
    credential: SpawnCredential,
) -> Result<MappedStdioHandle> {
    if credential.reuses_supervisor_token() {
        // Zeroes a logon password before the open, which can block for good on a dead share.
        drop(credential);
        return Ok(MappedStdioHandle(open_append_file(path)?));
    }
    let token = {
        let creds = logon_user_credentials(credential.account());
        logon_user_token(process_name, &creds)?
    };
    // Zeroes a logon password before the open, which can block for good on a dead share.
    drop(credential);
    with_impersonated_token(process_name, token.raw(), || {
        Ok(MappedStdioHandle(open_append_file(path)?))
    })
}

fn open_append_file(path: &str) -> Result<HANDLE> {
    let path_w = wide::null_terminated(path);
    let h = unsafe {
        CreateFileW(
            path_w.as_ptr(),
            FILE_APPEND_DATA,
            FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE,
            ptr::null(),
            OPEN_ALWAYS,
            FILE_ATTRIBUTE_NORMAL,
            ptr::null_mut(),
        )
    };
    if h == INVALID_HANDLE_VALUE || h.is_null() {
        let error = std::io::Error::last_os_error();
        return Err(anyhow::Error::new(error).context(format!("CreateFileW({path}) failed")));
    }
    if let Err(e) = set_handle_inheritable(h) {
        unsafe {
            CloseHandle(h);
        }
        return Err(e);
    }
    Ok(h)
}

fn open_nul_handle(access: u32) -> Result<HANDLE> {
    let nul = wide::null_terminated("NUL");
    let h = unsafe {
        CreateFileW(
            nul.as_ptr(),
            access,
            FILE_SHARE_READ | FILE_SHARE_WRITE,
            std::ptr::null(),
            OPEN_EXISTING,
            FILE_ATTRIBUTE_NORMAL,
            std::ptr::null_mut(),
        )
    };
    if h == INVALID_HANDLE_VALUE || h.is_null() {
        bail!(
            "CreateFileW(NUL) failed: {}",
            std::io::Error::last_os_error()
        );
    }
    if let Err(e) = set_handle_inheritable(h) {
        unsafe {
            CloseHandle(h);
        }
        return Err(e);
    }
    Ok(h)
}

fn set_handle_inheritable(handle: HANDLE) -> Result<()> {
    if handle.is_null() || handle == INVALID_HANDLE_VALUE {
        bail!("cannot mark invalid handle inheritable");
    }
    let ok = unsafe { SetHandleInformation(handle, HANDLE_FLAG_INHERIT, HANDLE_FLAG_INHERIT) };
    if ok == 0 {
        bail!(
            "SetHandleInformation(HANDLE_FLAG_INHERIT) failed: {}",
            std::io::Error::last_os_error()
        );
    }
    Ok(())
}

fn duplicate_inheritable_handle(source: HANDLE) -> Result<HANDLE> {
    let mut dup: HANDLE = std::ptr::null_mut();
    let ok = unsafe {
        DuplicateHandle(
            GetCurrentProcess(),
            source,
            GetCurrentProcess(),
            &mut dup,
            0,
            1,
            DUPLICATE_SAME_ACCESS,
        )
    };
    if ok == 0 {
        bail!(
            "DuplicateHandle failed: {}",
            std::io::Error::last_os_error()
        );
    }
    if let Err(e) = set_handle_inheritable(dup) {
        unsafe {
            CloseHandle(dup);
        }
        return Err(e);
    }
    Ok(dup)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::{Mutex, mpsc};
    use windows_sys::Win32::System::Console::STD_OUTPUT_HANDLE;

    fn system_credential() -> SpawnCredential {
        SpawnCredential::from_account(
            crate::platform::windows::local_agent_account::AgentAccount::LocalSystem,
        )
        .expect("build credential")
    }

    /// Released by the stall test. An opener is a plain function, so this is a static.
    static OPEN_RELEASE: Mutex<Option<mpsc::Receiver<()>>> = Mutex::new(None);
    /// Set by the stalled opener, so the stall test can tell that the opener actually ran.
    static OPENER_STARTED: AtomicBool = AtomicBool::new(false);

    #[test]
    fn a_stalled_stdio_open_falls_back_to_inherit() {
        fn stalled_open(_: &str, _: &str, _: SpawnCredential) -> Result<MappedStdioHandle> {
            OPENER_STARTED.store(true, Ordering::SeqCst);
            let release = OPEN_RELEASE.lock().unwrap().take().unwrap();
            let _ = release.recv();
            bail!("opener returned after the deadline")
        }
        let (release_tx, release_rx) = mpsc::channel::<()>();
        *OPEN_RELEASE.lock().unwrap() = Some(release_rx);
        let path = r"C:\unused\stalled-stdio.log";
        let credential = system_credential();
        let timed_out = open_log_file("test-proc", path, &credential, stalled_open);
        assert!(
            matches!(timed_out, Ok(None)),
            "a stalled open falls back to inherit"
        );
        assert!(
            OPENER_STARTED.load(Ordering::SeqCst),
            "the stall test must run the opener, or it proves nothing about the deadline"
        );

        let refused = open_log_file("test-proc", path, &credential, |_, _, _| {
            panic!("refused path must not run the opener")
        });
        assert!(
            matches!(refused, Ok(None)),
            "a refused open falls back to inherit"
        );
        let _ = release_tx.send(());
    }

    #[test]
    fn a_stop_refuses_the_stdio_open() {
        let credential = system_credential();
        let _stop = crate::stop::testing::force_stop();
        let err = match open_log_file(
            "test-proc",
            r"C:\unused\stopped-stdio.log",
            &credential,
            |_, _, _| panic!("stopped call must not run the opener"),
        ) {
            Ok(_) => panic!("a stop must refuse the stdio open"),
            Err(err) => err,
        };
        assert!(
            crate::stop::io_kinds(&err).any(|k| k == std::io::ErrorKind::Interrupted),
            "{err:#}"
        );
        assert!(format!("{err:#}").contains("stopped-stdio.log"), "{err:#}");
    }

    #[test]
    fn an_open_error_falls_back_to_inherit() {
        let credential = system_credential();
        let cases: &[(&str, OpenFn)] = &[
            ("timed out", |_, _, _| {
                Err(
                    anyhow::Error::new(std::io::Error::from(std::io::ErrorKind::TimedOut))
                        .context("CreateFileW failed"),
                )
            }),
            ("interrupted", |_, _, _| {
                Err(
                    anyhow::Error::new(std::io::Error::from(std::io::ErrorKind::Interrupted))
                        .context("CreateFileW failed"),
                )
            }),
            ("permission denied", |_, _, _| {
                Err(
                    anyhow::Error::new(std::io::Error::from(std::io::ErrorKind::PermissionDenied))
                        .context("CreateFileW failed"),
                )
            }),
            ("untyped", |_, _, _| bail!("logon failed")),
        ];
        for (label, open) in cases {
            let res = open_log_file(
                "test-proc",
                r"C:\unused\failed-stdio.log",
                &credential,
                *open,
            );
            assert!(
                matches!(res, Ok(None)),
                "{label} error from the opener falls back to inherit"
            );
        }
    }

    #[test]
    fn unusable_inheritance_source_falls_back_to_nul() {
        assert!(
            !map_stdio_source(std::ptr::null_mut())
                .unwrap()
                .raw()
                .is_null()
        );
        assert!(
            !map_stdio_source(INVALID_HANDLE_VALUE)
                .unwrap()
                .raw()
                .is_null()
        );
    }

    #[test]
    fn unopenable_file_path_falls_back_to_inherit() {
        let bad_path = StdioSetting::File(PathBuf::from(r"C:\nonexistent_pmgr_stdio_dir\out.log"));
        let credential = SpawnCredential::from_account(
            crate::platform::windows::local_agent_account::AgentAccount::LocalSystem,
        )
        .expect("build credential");
        let (handle, opened_file) =
            map_stdio_setting("test-proc", &bad_path, STD_OUTPUT_HANDLE, &credential)
                .expect("map_stdio_setting should fall back instead of failing spawn");
        assert!(!handle.raw().is_null());
        assert!(
            opened_file.is_none(),
            "fallback handle must not record an opened log file"
        );
    }

    #[test]
    fn a_discarded_handle_is_closed() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("discard.log");
        let path_w = wide::null_terminated(path.to_str().unwrap());
        // Share mode 0: a second open succeeds only once the first handle is closed.
        let open_exclusive = || unsafe {
            CreateFileW(
                path_w.as_ptr(),
                FILE_GENERIC_WRITE,
                0,
                ptr::null(),
                OPEN_ALWAYS,
                FILE_ATTRIBUTE_NORMAL,
                ptr::null_mut(),
            )
        };
        let handle = open_exclusive();
        assert_ne!(handle, INVALID_HANDLE_VALUE);
        assert_eq!(open_exclusive(), INVALID_HANDLE_VALUE, "still held");

        discard_off_thread(vec![MappedStdioHandle(handle)], &[path.as_path()]);

        let deadline = std::time::Instant::now() + std::time::Duration::from_secs(10);
        loop {
            let reopened = open_exclusive();
            if reopened != INVALID_HANDLE_VALUE {
                unsafe {
                    CloseHandle(reopened);
                }
                break;
            }
            assert!(std::time::Instant::now() < deadline, "handle never closed");
            std::thread::sleep(std::time::Duration::from_millis(5));
        }
    }
}
