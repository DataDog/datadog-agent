// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Windows child spawn.
//!
//! Entry: `ManagedProcess::spawn_child_handle` in `managed.rs` (from `try_spawn`).
//! Routing lives in `managed.rs`; shared `CreateProcess*` job attach and resume logic
//! in `create_process.rs`.
//!
//! Two profiles, four routing paths (see `managed.rs`):
//! - **Privileged PAR executor**: `Experimental_CreateProcessInSandbox` via
//!   `inherit_supervisor`, with inherited integrity, Win32k lockdown and UI restrictions
//! - **Other privileged processes**: `CreateProcessW` via `inherit_supervisor`
//! - **Agent inherit** (supervisor already runs as the target account): `CreateProcessW` via
//!   `inherit_supervisor`
//! - **Agent logon** (cross-account): `LogonUser` + `CreateProcessAsUserW` via `primary_token`

mod create_process;
mod credential;
mod inherit_supervisor;
mod inputs;
mod logon;
mod managed;
mod primary_token;
mod privileged;
mod sandbox_api;
mod startup_info_ex;
mod stdio;
#[cfg(test)]
mod test_harness;
pub(crate) mod user_profile;
pub(crate) mod win32;

pub(crate) use credential::{SpawnCredential, resolve_initial_spawn_identity};
pub(super) use startup_info_ex::StartupInfoEx;
