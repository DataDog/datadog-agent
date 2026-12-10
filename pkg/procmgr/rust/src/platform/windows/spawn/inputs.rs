// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use anyhow::Result;
use windows_sys::Win32::Foundation::HANDLE;
use windows_sys::Win32::System::Console::{STD_ERROR_HANDLE, STD_OUTPUT_HANDLE};

use std::path::{Path, PathBuf};

use crate::spawn::{SpawnRequest, StdioSetting};

use super::super::wide::{NullTerminatedWide, WideEnvBlock};
use super::credential::SpawnCredential;
use super::stdio::{
    MappedStdioHandle, discard_off_thread, map_stdio_handle_nul, map_stdio_setting,
};
use super::win32::{build_windows_command_line, env_block_from_baseline_plus_overrides};

/// Hands a value and the files it holds to `discard` when dropped.
struct DiscardOnDrop<T> {
    value: Option<T>,
    files: Vec<PathBuf>,
    discard: fn(T, &[&Path]),
}

impl<T> DiscardOnDrop<T> {
    fn new(value: T, files: Vec<PathBuf>, discard: fn(T, &[&Path])) -> Self {
        Self {
            value: Some(value),
            files,
            discard,
        }
    }

    fn get(&self) -> &T {
        self.value.as_ref().expect("held until dropped")
    }
}

impl<T> Drop for DiscardOnDrop<T> {
    fn drop(&mut self) {
        if let Some(value) = self.value.take() {
            let files: Vec<&Path> = self.files.iter().map(PathBuf::as_path).collect();
            (self.discard)(value, &files);
        }
    }
}

/// Closes a stdio handle with the files it holds.
type Discard = fn(MappedStdioHandle, &[&Path]);

/// Closing the last handle to a remote log file can block, so a file setting's handle is closed
/// off-thread with its path. Other handles close normally.
fn discard_for(setting: &StdioSetting) -> (Vec<PathBuf>, Discard) {
    match setting {
        StdioSetting::File(path) => (vec![path.clone()], discard_off_thread),
        StdioSetting::Null | StdioSetting::Inherit => (Vec::new(), drop_handle),
    }
}

fn drop_handle(handle: MappedStdioHandle, _files: &[&Path]) {
    drop(handle);
}

/// Inheritable stdio handles passed to `CreateProcess*`.
///
/// Owns the handles so they stay open until after `CreateProcess*` returns. A log file handle is
/// closed off-thread whenever it is dropped: on a failed `prepare`, on a spawn refused or failed
/// after it, and after a successful spawn.
pub(crate) struct SpawnStdio {
    stdin: MappedStdioHandle,
    stdout: DiscardOnDrop<MappedStdioHandle>,
    stderr: DiscardOnDrop<MappedStdioHandle>,
}

impl SpawnStdio {
    pub(crate) fn stdin(&self) -> HANDLE {
        self.stdin.raw()
    }

    pub(crate) fn stdout(&self) -> HANDLE {
        self.stdout.get().raw()
    }

    pub(crate) fn stderr(&self) -> HANDLE {
        self.stderr.get().raw()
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
        let (stdout_files, stdout_discard) = discard_for(request.stdout_setting());
        let stdout_handle = DiscardOnDrop::new(
            map_stdio_setting(
                process_name,
                request.stdout_setting(),
                STD_OUTPUT_HANDLE,
                credential,
            )?,
            stdout_files,
            stdout_discard,
        );
        let (stderr_files, stderr_discard) = discard_for(request.stderr_setting());
        let stderr_handle = DiscardOnDrop::new(
            map_stdio_setting(
                process_name,
                request.stderr_setting(),
                STD_ERROR_HANDLE,
                credential,
            )?,
            stderr_files,
            stderr_discard,
        );
        let stdin_handle = map_stdio_handle_nul()?;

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
            stdio: SpawnStdio {
                stdin: stdin_handle,
                stdout: stdout_handle,
                stderr: stderr_handle,
            },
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

#[cfg(test)]
mod tests {
    use super::DiscardOnDrop;
    use std::path::Path;
    use std::sync::{Arc, Mutex};

    struct Probe(Arc<Mutex<Vec<&'static str>>>, &'static str);

    fn record(probe: Probe, _files: &[&Path]) {
        probe.0.lock().unwrap().push(probe.1);
    }

    #[test]
    fn a_failure_hands_off_stderr_before_stdout() {
        let seen = Arc::new(Mutex::new(Vec::new()));
        {
            let _stdout =
                DiscardOnDrop::new(Probe(Arc::clone(&seen), "stdout"), Vec::new(), record);
            let _stderr =
                DiscardOnDrop::new(Probe(Arc::clone(&seen), "stderr"), Vec::new(), record);
        }
        assert_eq!(*seen.lock().unwrap(), ["stderr", "stdout"]);
    }
}
