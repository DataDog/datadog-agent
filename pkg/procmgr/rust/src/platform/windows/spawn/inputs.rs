// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use anyhow::Result;
use windows_sys::Win32::Foundation::HANDLE;
use windows_sys::Win32::System::Console::{STD_ERROR_HANDLE, STD_OUTPUT_HANDLE};

use std::path::{Path, PathBuf};

use crate::spawn::SpawnRequest;

use super::super::wide::{NullTerminatedWide, WideEnvBlock};
use super::credential::SpawnCredential;
use super::stdio::{
    MappedStdioHandle, discard_off_thread, map_stdio_handle_nul, map_stdio_setting,
};
use super::win32::{build_windows_command_line, env_block_from_baseline_plus_overrides};

/// Holds an opened `stdout` handle until `SpawnStdio` takes ownership, so a failure while opening
/// `stderr` still closes a log file handle off-thread.
struct PendingStdio {
    handle: Option<MappedStdioHandle>,
    file: Option<PathBuf>,
}

impl PendingStdio {
    fn new(handle: MappedStdioHandle, file: Option<PathBuf>) -> Self {
        Self {
            handle: Some(handle),
            file,
        }
    }

    fn take(mut self) -> (MappedStdioHandle, Option<PathBuf>) {
        (
            self.handle.take().expect("held until taken"),
            self.file.take(),
        )
    }
}

impl Drop for PendingStdio {
    fn drop(&mut self) {
        if let (Some(handle), Some(path)) = (self.handle.take(), self.file.take()) {
            discard_off_thread(vec![handle], &[path.as_path()]);
        }
    }
}

/// Inheritable stdio handles passed to `CreateProcess*`.
///
/// Owns the handles so they stay open until after `CreateProcess*` returns. Opened log file
/// handles are closed together in one detached discard (with deduplicated paths) whenever this
/// drops: on a failed `prepare`, on a spawn refused or failed after it, and after a successful
/// spawn. Null, inherited, and fallback handles close inline.
pub(crate) struct SpawnStdio {
    stdin: MappedStdioHandle,
    stdout: Option<MappedStdioHandle>,
    stderr: Option<MappedStdioHandle>,
    stdout_file: Option<PathBuf>,
    stderr_file: Option<PathBuf>,
}

impl SpawnStdio {
    pub(crate) fn stdin(&self) -> HANDLE {
        self.stdin.raw()
    }

    pub(crate) fn stdout(&self) -> HANDLE {
        self.stdout.as_ref().expect("held until dropped").raw()
    }

    pub(crate) fn stderr(&self) -> HANDLE {
        self.stderr.as_ref().expect("held until dropped").raw()
    }
}

impl Drop for SpawnStdio {
    fn drop(&mut self) {
        let mut handles = Vec::new();
        let mut files: Vec<&Path> = Vec::new();
        if let Some(path) = self.stdout_file.as_deref() {
            if let Some(handle) = self.stdout.take() {
                handles.push(handle);
            }
            files.push(path);
        }
        if let Some(path) = self.stderr_file.as_deref() {
            if let Some(handle) = self.stderr.take() {
                handles.push(handle);
            }
            if !files.contains(&path) {
                files.push(path);
            }
        }
        if !handles.is_empty() {
            discard_off_thread(handles, &files);
        }
    }
}

/// Win32-owned inputs for `CreateProcessW` / `CreateProcessAsUserW`.
///
/// Built from a [`SpawnRequest`] immediately before process creation. Pointers returned by
/// [`Self::command_line_mut_ptr`], [`Self::env_ptr`], and [`Self::cwd_ptr`] must remain valid
/// until the corresponding `CreateProcess*` call returns.
pub(crate) struct SpawnInputs {
    command_line: NullTerminatedWide,
    current_dir: Option<NullTerminatedWide>,
    env_block: WideEnvBlock,
    pub stdio: SpawnStdio,
}

impl SpawnInputs {
    pub(crate) fn prepare(
        process_name: &str,
        request: &SpawnRequest,
        credential: &SpawnCredential,
        env_token: HANDLE,
    ) -> Result<Self> {
        let stdin_handle = map_stdio_handle_nul()?;
        let (stdout_handle, stdout_file) = map_stdio_setting(
            process_name,
            request.stdout_setting(),
            STD_OUTPUT_HANDLE,
            credential,
        )?;
        let pending_stdout = PendingStdio::new(stdout_handle, stdout_file);
        let (stderr_handle, stderr_file) = map_stdio_setting(
            process_name,
            request.stderr_setting(),
            STD_ERROR_HANDLE,
            credential,
        )?;
        let (stdout_handle, stdout_file) = pending_stdout.take();
        let stdio = SpawnStdio {
            stdin: stdin_handle,
            stdout: Some(stdout_handle),
            stderr: Some(stderr_handle),
            stdout_file,
            stderr_file,
        };

        let command_line = build_windows_command_line(request.command(), request.args());
        let command_line = NullTerminatedWide::from_os_str(std::ffi::OsStr::new(&command_line));

        let current_dir = request
            .working_dir()
            .map(|d| NullTerminatedWide::from_os_str(d.as_os_str()));

        let env_block = env_block_from_baseline_plus_overrides(process_name, env_token, request)?;

        Ok(Self {
            command_line,
            current_dir,
            env_block,
            stdio,
        })
    }

    pub(crate) fn command_line_mut_ptr(&mut self) -> *mut u16 {
        self.command_line.as_mut_ptr()
    }

    pub(crate) fn env_ptr(&self) -> *const std::ffi::c_void {
        self.env_block.as_ptr()
    }

    pub(crate) fn cwd_ptr(&self) -> *const u16 {
        self.current_dir
            .as_ref()
            .map(NullTerminatedWide::as_ptr)
            .unwrap_or(std::ptr::null())
    }
}
