// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Shared `CreateProcess*` pipeline with create-time `PROC_THREAD_ATTRIBUTE_JOB_LIST`.

use std::mem;

use anyhow::{Result, bail};
use windows_sys::Win32::Foundation::{CloseHandle, HANDLE};
use windows_sys::Win32::System::Threading::{
    CREATE_NEW_PROCESS_GROUP, CREATE_NO_WINDOW, CREATE_UNICODE_ENVIRONMENT, CreateProcessAsUserW,
    CreateProcessW, EXTENDED_STARTUPINFO_PRESENT, PROCESS_INFORMATION,
};

use crate::handle::ProcessHandle;

use super::super::JobObject;
use super::super::process::terminate_process;
use super::inputs::SpawnInputs;
use super::sandbox_api::SandboxApi;
use super::startup_info_ex::StartupInfoEx;

enum CreationContext<'a> {
    Supervisor,
    PrimaryToken(HANDLE),
    Sandbox {
        identity: &'a [u16],
        specification: &'a [u8],
    },
}

/// Spawn a managed child in the supervisor's security context (`CreateProcessW`).
pub(super) fn spawn_managed_child(
    process_name: &str,
    inputs: &mut SpawnInputs,
    job: &JobObject,
) -> Result<ProcessHandle> {
    create_managed_child(process_name, inputs, job, CreationContext::Supervisor)
}

/// Spawn a managed child with a primary token (`CreateProcessAsUserW`).
pub(super) fn spawn_managed_child_as_user(
    process_name: &str,
    inputs: &mut SpawnInputs,
    job: &JobObject,
    primary_token: HANDLE,
) -> Result<ProcessHandle> {
    create_managed_child(
        process_name,
        inputs,
        job,
        CreationContext::PrimaryToken(primary_token),
    )
}

/// Spawn through the Windows sandbox API, with supervision attached at creation
/// time. A sandbox failure is terminal; this path never retries without it.
pub(super) fn spawn_managed_sandbox_child(
    process_name: &str,
    inputs: &mut SpawnInputs,
    job: &JobObject,
    identity: &[u16],
    specification: &[u8],
) -> Result<ProcessHandle> {
    create_managed_child(
        process_name,
        inputs,
        job,
        CreationContext::Sandbox {
            identity,
            specification,
        },
    )
}

fn create_managed_child(
    process_name: &str,
    inputs: &mut SpawnInputs,
    job: &JobObject,
    context: CreationContext<'_>,
) -> Result<ProcessHandle> {
    let mut startup_info = if matches!(context, CreationContext::Sandbox { .. }) {
        StartupInfoEx::with_job(job.raw_handle())?
    } else {
        StartupInfoEx::with_stdio_and_job(
            inputs.stdio.stdin(),
            inputs.stdio.stdout(),
            inputs.stdio.stderr(),
            job.raw_handle(),
        )?
    };
    let mut process_info: PROCESS_INFORMATION = unsafe { mem::zeroed() };
    // Console child with a hidden window and its own process group so
    // `GenerateConsoleCtrlEvent(CTRL_BREAK, pid)` reaches the child. Do not combine
    // `CREATE_NEW_CONSOLE` here: it is incompatible with `CREATE_NEW_PROCESS_GROUP` and
    // breaks graceful shutdown signaling.
    let creation_flags = CREATE_NEW_PROCESS_GROUP
        | CREATE_NO_WINDOW
        | CREATE_UNICODE_ENVIRONMENT
        | EXTENDED_STARTUPINFO_PRESENT;
    // Credential and profile setup before this can run long, so check right before the call.
    crate::stop::refuse_if_requested("starting the process")?;
    let (ok, api_name) = unsafe {
        match context {
            CreationContext::Supervisor => (
                CreateProcessW(
                    std::ptr::null(),
                    inputs.command_line_mut_ptr(),
                    std::ptr::null(),
                    std::ptr::null(),
                    1,
                    creation_flags,
                    inputs.env_ptr(),
                    inputs.cwd_ptr(),
                    startup_info.startup_info(),
                    &mut process_info,
                ),
                "CreateProcessW",
            ),
            CreationContext::PrimaryToken(token) => (
                CreateProcessAsUserW(
                    token,
                    std::ptr::null(),
                    inputs.command_line_mut_ptr(),
                    std::ptr::null(),
                    std::ptr::null(),
                    1,
                    creation_flags,
                    inputs.env_ptr(),
                    inputs.cwd_ptr(),
                    startup_info.startup_info(),
                    &mut process_info,
                ),
                "CreateProcessAsUserW",
            ),
            CreationContext::Sandbox {
                identity,
                specification,
            } => {
                process_info = SandboxApi::load()?.create(
                    inputs,
                    startup_info.startup_info(),
                    creation_flags,
                    identity,
                    specification,
                )?;
                (1, "Experimental_CreateProcessInSandbox")
            }
        }
    };
    if ok == 0 {
        bail!(
            "[{process_name}] {api_name} failed: {}",
            std::io::Error::last_os_error()
        );
    }

    let pid = process_info.dwProcessId;
    let handle = ProcessHandle::from_borrowed(pid, process_info.hProcess).inspect_err(|_| {
        let _ = terminate_process(process_info.hProcess);
    });
    unsafe {
        CloseHandle(process_info.hProcess);
        CloseHandle(process_info.hThread);
    }
    handle
}

#[cfg(test)]
mod tests {
    use super::super::super::JobObject;
    use super::super::credential::SpawnCredential;
    use super::super::inherit_supervisor::spawn_inherit_supervisor;
    use crate::config::ProcessConfig;
    use crate::spawn::SpawnRequest;
    use std::io::ErrorKind;

    /// Run explicitly on an elevated Windows host with the experimental API:
    /// `bazel test //pkg/procmgr/rust:dd-procmgrd_test
    /// --test_arg=native_sandbox_preserves_service_control --test_arg=--ignored`.
    /// The probe opens service handles but never starts or stops a service.
    #[tokio::test]
    #[ignore = "requires an elevated Windows host with Experimental_CreateProcessInSandbox"]
    async fn native_sandbox_preserves_service_control() {
        use super::super::super::wide;
        use super::super::inputs::SpawnInputs;
        use crate::spawn::WindowsSandboxPolicy;

        let dir = tempfile::tempdir().unwrap();
        let script = dir.path().join("sandbox-probe.ps1");
        let output = dir.path().join("sandbox-probe-output.txt");
        std::fs::write(
            &script,
            include_str!(concat!(
                env!("CARGO_MANIFEST_DIR"),
                "/testdata/windows-sandbox-probe.ps1"
            )),
        )
        .unwrap();
        let config = ProcessConfig {
            command: "powershell.exe".to_string(),
            args: vec![
                "-NoProfile".to_string(),
                "-NonInteractive".to_string(),
                "-ExecutionPolicy".to_string(),
                "Bypass".to_string(),
                "-File".to_string(),
                script.display().to_string(),
                "-OutputPath".to_string(),
                output.display().to_string(),
            ],
            stdout: "null".to_string(),
            stderr: "null".to_string(),
            ..Default::default()
        };
        let request = SpawnRequest::from_config("sandbox-probe", &config, true).unwrap();
        let credential = SpawnCredential::privileged();
        let mut inputs =
            SpawnInputs::prepare("sandbox-probe", &request, &credential, std::ptr::null_mut())
                .unwrap();
        let job = JobObject::new().unwrap();
        let identity = wide::null_terminated(&format!("Datadog.PAR.Test.{}", uuid::Uuid::new_v4()));
        let policy = WindowsSandboxPolicy::default().compile().unwrap();
        let mut child = super::spawn_managed_sandbox_child(
            "sandbox-probe",
            &mut inputs,
            &job,
            &identity,
            &policy,
        )
        .unwrap();
        let status = tokio::time::timeout(std::time::Duration::from_secs(60), child.wait())
            .await
            .expect("sandboxed PowerShell must finish within one minute")
            .unwrap();
        let diagnostics = std::fs::read_to_string(&output).unwrap_or_default();
        assert!(
            status.success(),
            "sandboxed PowerShell failed: {status}; {diagnostics}"
        );
        assert!(
            diagnostics.contains("ServiceControl=available"),
            "{diagnostics}"
        );
    }

    #[test]
    fn a_stop_after_setup_refuses_the_spawn_before_create_process() {
        let config = ProcessConfig {
            command: "cmd.exe".to_string(),
            args: vec!["/C".to_string(), "exit 0".to_string()],
            stdout: "null".to_string(),
            stderr: "null".to_string(),
            ..Default::default()
        };
        let request = SpawnRequest::from_config("boundary", &config, true).unwrap();
        let credential = SpawnCredential::resolve_agent().unwrap();
        let job = JobObject::new().unwrap();
        let detached = crate::stop::testing::record_detached();

        // Setup has passed. Nothing before `CreateProcessW` reads through `bounded`, so the stop
        // is seen by the check right before the call.
        let _stop = crate::stop::testing::force_stop();
        let err = spawn_inherit_supervisor("boundary", &request, &credential, &job)
            .err()
            .expect("a stop before CreateProcessW must refuse it");
        assert!(
            handed_off_files(&detached).is_empty(),
            "null handles close inline: {:?}",
            detached.names()
        );

        assert!(
            crate::stop::io_kinds(&err).any(|k| k == ErrorKind::Interrupted),
            "{err:#}"
        );
        assert!(
            format!("{err:#}").contains("starting the process"),
            "{err:#}"
        );
    }

    fn logging_to_files(stdout: &std::path::Path, stderr: &std::path::Path) -> SpawnRequest {
        let config = ProcessConfig {
            command: "cmd.exe".to_string(),
            args: vec!["/C".to_string(), "exit 0".to_string()],
            stdout: stdout.display().to_string(),
            stderr: stderr.display().to_string(),
            ..Default::default()
        };
        SpawnRequest::from_config("log-files", &config, true).unwrap()
    }

    fn handed_off_files(
        detached: &crate::stop::testing::DetachedValues,
    ) -> Vec<Vec<std::path::PathBuf>> {
        detached
            .values()
            .into_iter()
            .filter(|v| v.name.ends_with("DiscardedHandles"))
            .map(|v| v.files)
            .collect()
    }

    #[test]
    fn a_refused_spawn_closes_its_log_files_off_thread() {
        let dir = tempfile::tempdir().unwrap();
        let out = dir.path().join("out.log");
        let err_path = dir.path().join("err.log");
        let request = logging_to_files(&out, &err_path);
        let credential = SpawnCredential::resolve_agent().unwrap();
        let job = JobObject::new().unwrap();
        let detached = crate::stop::testing::record_detached();

        // The stdout and stderr opens are the two checks that pass, so the stop is seen right
        // before `CreateProcessW`, with both log files open.
        let _stop = crate::stop::testing::stop_after(2);
        let err = spawn_inherit_supervisor("log-files", &request, &credential, &job)
            .err()
            .expect("a stop before CreateProcessW must refuse it");

        assert!(
            format!("{err:#}").contains("starting the process"),
            "{err:#}"
        );
        assert_eq!(handed_off_files(&detached), vec![vec![out, err_path]]);
    }

    #[test]
    fn a_failed_stderr_open_detaches_only_a_stdout_file() {
        let dir = tempfile::tempdir().unwrap();
        let stdout_file = dir.path().join("out.log");
        let unopenable_stdout = dir.path().join("missing").join("out.log");
        let err_path = dir.path().join("err.log");
        let credential = SpawnCredential::resolve_agent().unwrap();
        let job = JobObject::new().unwrap();
        // (stdout setting, bounded checks before stderr open, expected detached count)
        let cases = [
            (stdout_file.display().to_string(), 1u32, 1usize),
            (unopenable_stdout.display().to_string(), 1u32, 0usize),
            ("null".to_string(), 0u32, 0usize),
            ("inherit".to_string(), 0u32, 0usize),
        ];
        for (stdout, checks, expected) in cases {
            let config = ProcessConfig {
                command: "cmd.exe".to_string(),
                args: vec!["/C".to_string(), "exit 0".to_string()],
                stdout: stdout.clone(),
                stderr: err_path.display().to_string(),
                ..Default::default()
            };
            let request = SpawnRequest::from_config("two-stream", &config, true).unwrap();

            // A file stdout takes one check to open (whether it opens or falls back), so the stop
            // is seen by the stderr open, exercising PendingStdio::drop.
            let _stop = crate::stop::testing::stop_after(checks);
            let detached = crate::stop::testing::record_detached();
            let err = spawn_inherit_supervisor("two-stream", &request, &credential, &job)
                .err()
                .expect("a stop during stderr open must refuse the spawn");
            assert!(
                crate::stop::io_kinds(&err).any(|k| k == ErrorKind::Interrupted),
                "{stdout}: {err:#}"
            );
            assert_eq!(
                handed_off_files(&detached),
                vec![vec![stdout_file.clone()]; expected],
                "stdout {stdout}"
            );
        }
    }

    #[test]
    fn a_started_child_leaves_its_log_files_to_close_off_thread() {
        let dir = tempfile::tempdir().unwrap();
        let out = dir.path().join("out.log");
        let err_path = dir.path().join("err.log");
        let request = logging_to_files(&out, &err_path);
        let credential = SpawnCredential::resolve_agent().unwrap();
        let job = JobObject::new().unwrap();
        let detached = crate::stop::testing::record_detached();

        let _child = spawn_inherit_supervisor("log-files", &request, &credential, &job).unwrap();
        let _ = job.terminate();

        assert_eq!(handed_off_files(&detached), vec![vec![out, err_path]]);
    }

    #[test]
    fn shared_stdout_and_stderr_file_is_detached_once() {
        let dir = tempfile::tempdir().unwrap();
        let shared = dir.path().join("shared.log");
        let request = logging_to_files(&shared, &shared);
        let credential = SpawnCredential::resolve_agent().unwrap();
        let job = JobObject::new().unwrap();
        let detached = crate::stop::testing::record_detached();

        let _child = spawn_inherit_supervisor("log-files", &request, &credential, &job).unwrap();
        let _ = job.terminate();

        assert_eq!(handed_off_files(&detached), vec![vec![shared]]);
    }

    #[test]
    fn fallback_stdio_handles_close_inline() {
        let missing = std::path::PathBuf::from(r"C:\nonexistent_pmgr_stdio_dir\out.log");
        let request = logging_to_files(&missing, &missing);
        let credential = SpawnCredential::resolve_agent().unwrap();
        let job = JobObject::new().unwrap();
        let detached = crate::stop::testing::record_detached();

        let _child = spawn_inherit_supervisor("log-files", &request, &credential, &job).unwrap();
        let _ = job.terminate();

        assert!(
            handed_off_files(&detached).is_empty(),
            "fallback handles must close inline: {:?}",
            handed_off_files(&detached)
        );
    }
}
