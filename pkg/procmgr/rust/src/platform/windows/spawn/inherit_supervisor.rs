// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use anyhow::Result;
use windows_sys::Win32::Security::{TOKEN_DUPLICATE, TOKEN_QUERY};

use crate::handle::ProcessHandle;
use crate::spawn::SpawnRequest;
use crate::spawn::WindowsSandboxPolicy;

use super::super::JobObject;
use super::super::token_identity::open_current_process_token;
use super::create_process::{spawn_managed_child, spawn_managed_sandbox_child};
use super::credential::SpawnCredential;
use super::inputs::SpawnInputs;

/// Spawns a child in the supervisor's security context (`CreateProcessW`).
///
/// `CreateProcessAsUserW` is not used here: the child matches dd-procmgrd's identity, and that
/// API requires `SeIncreaseQuotaPrivilege` that the installed agent account does not hold.
///
/// Used for privileged spawn and for agent-profile spawn when the supervisor already
/// runs as the target account.
///
/// The child joins `job` at create time via `PROC_THREAD_ATTRIBUTE_JOB_LIST`.
pub(super) fn spawn_inherit_supervisor(
    process_name: &str,
    request: &SpawnRequest,
    credential: &SpawnCredential,
    job: &JobObject,
) -> Result<ProcessHandle> {
    spawn_inherit_supervisor_with_policy(process_name, request, credential, job, None)
}

pub(super) fn spawn_sandboxed_executor(
    process_name: &str,
    request: &SpawnRequest,
    credential: &SpawnCredential,
    job: &JobObject,
    policy: &WindowsSandboxPolicy,
) -> Result<ProcessHandle> {
    spawn_inherit_supervisor_with_policy(process_name, request, credential, job, Some(policy))
}

fn spawn_inherit_supervisor_with_policy(
    process_name: &str,
    request: &SpawnRequest,
    credential: &SpawnCredential,
    job: &JobObject,
    policy: Option<&WindowsSandboxPolicy>,
) -> Result<ProcessHandle> {
    let supervisor_token =
        open_current_process_token(TOKEN_QUERY | TOKEN_DUPLICATE).map_err(|e| {
            anyhow::anyhow!("[{process_name}] OpenProcessToken(GetCurrentProcess()) failed: {e}")
        })?;
    let mut inputs = SpawnInputs::prepare(
        process_name,
        request,
        credential,
        supervisor_token.as_handle(),
    )?;

    match policy {
        Some(policy) => {
            let specification = policy.compile()?;
            let identity = super::super::wide::null_terminated(&format!(
                "Datadog.PAR.Executor.{}",
                uuid::Uuid::new_v4()
            ));
            log::info!(
                "[{process_name}] Windows sandbox: disallow_win32k_system_calls={}, ui_restrictions={:#x}, integrity=inherit",
                policy.disallow_win32k_system_calls,
                policy.ui_restrictions
            );
            spawn_managed_sandbox_child(process_name, &mut inputs, job, &identity, &specification)
        }
        None => spawn_managed_child(process_name, &mut inputs, job),
    }
}
