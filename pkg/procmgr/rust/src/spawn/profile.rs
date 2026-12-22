// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

pub const DATADOG_AGENT_PROCESS: &str = "datadog-agent-process";
pub const DATADOG_AGENT_SYSPROBE: &str = "datadog-agent-sysprobe";
pub const DATADOG_AGENT_ACTION_EXECUTOR: &str = "datadog-agent-action-executor";

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SpawnProfile {
    Agent,
    Privileged,
}

impl std::fmt::Display for SpawnProfile {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(match self {
            Self::Agent => "agent",
            Self::Privileged => "privileged",
        })
    }
}

impl SpawnProfile {
    #[cfg(any(windows, test))]
    pub(crate) fn uses_windows_sandbox(self, process_name: &str) -> bool {
        cfg!(windows) && self == Self::Privileged && process_name == DATADOG_AGENT_ACTION_EXECUTOR
    }

    pub fn profile_for(process_name: &str) -> Self {
        match process_name {
            DATADOG_AGENT_PROCESS | DATADOG_AGENT_SYSPROBE | DATADOG_AGENT_ACTION_EXECUTOR
                if cfg!(windows) =>
            {
                Self::Privileged
            }
            _ => Self::Agent,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn sandbox_is_reserved_for_the_privileged_executor_catalog() {
        for name in [
            DATADOG_AGENT_ACTION_EXECUTOR,
            DATADOG_AGENT_PROCESS,
            DATADOG_AGENT_SYSPROBE,
            "datadog-agent-par-control",
            "unknown-process",
        ] {
            assert!(!SpawnProfile::Agent.uses_windows_sandbox(name), "{name}");
            assert_eq!(
                SpawnProfile::Privileged.uses_windows_sandbox(name),
                cfg!(windows) && name == DATADOG_AGENT_ACTION_EXECUTOR,
                "{name}"
            );
        }
    }

    #[test]
    fn action_executor_profile_matches_platform() {
        let expected = if cfg!(windows) {
            SpawnProfile::Privileged
        } else {
            SpawnProfile::Agent
        };
        assert_eq!(
            SpawnProfile::profile_for("datadog-agent-action-executor"),
            expected
        );
    }

    #[cfg(windows)]
    #[test]
    fn datadog_agent_process_uses_privileged_profile_on_windows() {
        assert_eq!(
            SpawnProfile::profile_for("datadog-agent-process"),
            SpawnProfile::Privileged
        );
    }

    #[cfg(windows)]
    #[test]
    fn datadog_agent_sysprobe_uses_privileged_profile_on_windows() {
        assert_eq!(
            SpawnProfile::profile_for("datadog-agent-sysprobe"),
            SpawnProfile::Privileged
        );
    }

    #[cfg(not(windows))]
    #[test]
    fn datadog_agent_process_uses_agent_profile_on_unix() {
        assert_eq!(
            SpawnProfile::profile_for("datadog-agent-process"),
            SpawnProfile::Agent
        );
    }

    #[cfg(not(windows))]
    #[test]
    fn datadog_agent_sysprobe_uses_agent_profile_on_unix() {
        assert_eq!(
            SpawnProfile::profile_for("datadog-agent-sysprobe"),
            SpawnProfile::Agent
        );
    }

    #[test]
    fn other_process_names_use_agent_profile() {
        for name in [
            "datadog-agent-action",
            "datadog-agent-par-control",
            "datadog-agent-ddot",
            "datadog-agent-trace",
            "datadog-agent-security",
            "unknown-process",
        ] {
            assert_eq!(
                SpawnProfile::profile_for(name),
                SpawnProfile::Agent,
                "{name}"
            );
        }
    }
}
