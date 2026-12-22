// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

#[cfg(any(test, windows))]
mod agent_password_logon;
mod identity;
mod profile;
mod request;
mod sandbox_policy;
mod stdio;

#[cfg(all(windows, not(test)))]
pub(crate) use agent_password_logon::{AgentSpawnLogon, resolve_agent_spawn_logon};
#[cfg(test)]
pub(crate) use identity::{Grant, RunAs};
pub(crate) use identity::{RequestedIdentity, translate};
pub(crate) use profile::SpawnProfile;
#[cfg(windows)]
pub(crate) use profile::{
    DATADOG_AGENT_ACTION_EXECUTOR, DATADOG_AGENT_PROCESS, DATADOG_AGENT_SYSPROBE,
};
pub(crate) use request::SpawnRequest;
pub(crate) use sandbox_policy::WindowsSandboxPolicy;
pub(crate) use stdio::StdioSetting;
#[cfg(all(test, unix))]
pub(crate) use stdio::parse_stdio_setting;
