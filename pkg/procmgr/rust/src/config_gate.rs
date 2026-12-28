// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Optional `condition_config_any` and `condition_config_none` gates for processes.d
//! definitions.
//!
//! Mirrors the Windows legacy SCM startup checks in
//! `cmd/agent/subcommands/run/dependent_services_windows.go`: start only when any
//! configured key evaluates to true. A default install leaves those legacy SCM gates
//! open (their schema defaults keep at least one term true). Gates that copy an
//! Agent Data Plane check are open by default too, since `data_plane.enabled` defaults
//! to true (in a container, only when the entrypoint sets
//! `DOCKER_DD_DATA_PLANE_SUPERVISED=true`); such entries also carry `condition_path_exists` on the
//! ADP binary, which keeps them closed on installs that do not ship ADP.
//!
//! `condition_config_none` is the veto, for keys that have to be false rather than true.
//! It cannot be expressed as an any-of term, and it is per entry because the same key can
//! be a reason for one process to run and a reason for another not to.
//!
//! # Resolution order
//!
//! For each gated key, highest priority first (mirrors `pkg/config/model/types.go`):
//!
//! 1. The deprecated `process_config.enabled` transform, which writes at
//!    `SourceAgentRuntime` and so outranks fleet policy. See
//!    [`GatedKeySpec::legacy_transform_value`].
//! 2. Pre-fleet `ENC[...]` secret handles in `datadog.yaml` or its env binding, which
//!    Go resolves at `SourceSecret` before `MergeFleetPolicy` and so outrank fleet policy.
//! 3. Fleet policy (`<fleet_policies_dir>/{datadog,security-agent,system-probe}.yaml`, with
//!    `security-agent.yaml` overriding `datadog.yaml` for Security Agent gates; see
//!    [`GatedKeySpec::fleet_policy_files`]).
//! 4. Environment variables, resolved through [`env_bindings`].
//! 5. The gated YAML file itself.
//! 6. `infrastructure_mode: end_user_device`, which enables process collection and
//!    software inventory at `SourceInfraMode`.
//! 7. The Agent's schema default.
//!
//! An unresolved `ENC[...]` handle in `datadog.yaml` or its env binding stays unknown
//! (even if no secret backend is configured, a deliberate simplification over mirroring
//! Go's secret-backend settings). `condition_config_any` opens so the process can resolve
//! the secret, and `condition_config_none` fails closed. The same handle in a fleet policy
//! file (`MergeFleetPolicy` runs after `resolveSecrets` and never resolves secrets again)
//! or in system-probe config (`LoadSystemProbe` never calls `resolveSecrets`) reads as
//! false, matching Go's `GetBool`.
//!
//! Three keys do not follow that ladder directly. `system_probe_config.enabled` is
//! module-derived at runtime, so it resolves through [`system_probe::derived_enabled`]
//! instead. `process_config.enabled` is normalized by the transform to the resulting
//! process-collection value. `private_action_runner.split_enabled` reads only its env var,
//! as containerized PAR does in `pkg/privateactionrunner/deployment`.
//!
//! # Keeping parity with Go
//!
//! Gated keys and their defaults mirror `pkg/config/setup/process_settings.go` and
//! `pkg/config/setup/system_probe.go`. The transform mirrors `loadProcessTransforms`
//! in `pkg/config/setup/process.go`, which runs inside `LoadDatadog` before
//! `MergeFleetPolicy`: the deprecated key fills only replacement settings that
//! file or env did not already set. `applyInfrastructureModeOverrides` runs at the
//! same point and is not re-run after the fleet merge, so `infrastructure_mode` is
//! read from env and base YAML only.
//!
//! Platform differences are carried in [`HostOs`] rather than `cfg`, so every
//! platform's rules can be tested on one runner.
//!
//! # Files that do not answer
//!
//! Files are read under `stop::bounded`. A read that times out, is cut short by a stop, is
//! refused because earlier reads are still blocked, or fails with an error `read_error_holds`
//! accepts holds the gate: an any-of is unmet and a none-of vetoes. Terms are read left to
//! right, and a gate reads nothing more after a stall. Other read errors fall back to env and
//! defaults, as Go `ReadInConfig` does. On unix, `EIO`, `ESTALE`, and `ENOTCONN` hold. Windows
//! sharing and lock violations fall back like other read errors.

mod env_bindings;
mod system_probe;

use std::collections::HashMap;
use std::path::{Path, PathBuf};

use serde::Deserialize;
use serde_yaml::Value;

use crate::agent_yaml;
use crate::env::expand_env_vars;
#[cfg(test)]
use env_bindings::env_bool_for_key;
use env_bindings::{env_configured_for_key, env_string_for_key, env_tri_for_key};

#[cfg(any(test, feature = "test-helpers"))]
pub use env_bindings::{gate_env_var_names, set_test_agent_service_env};

/// A YAML file and dotted config keys; any key set to true satisfies the gate.
#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
pub struct ConditionConfigFile {
    pub path: String,
    #[serde(default)]
    pub keys: Vec<String>,
}

/// Host operating system, threaded through gate evaluation because several Agent
/// settings and system-probe modules only exist on some platforms.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum HostOs {
    Linux,
    MacOs,
    Windows,
    Other,
}

impl HostOs {
    pub(crate) const CURRENT: Self = if cfg!(windows) {
        Self::Windows
    } else if cfg!(target_os = "macos") {
        Self::MacOs
    } else if cfg!(target_os = "linux") {
        Self::Linux
    } else {
        Self::Other
    };
}

/// Keys a `condition_config_any` gate may name.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum GatedKey {
    /// Deprecated `process_config.enabled`.
    LegacyProcessEnabled,
    ProcessCollection,
    ContainerCollection,
    ProcessDiscovery,
    NetworkConfig,
    SystemProbeConfig,
    WindowsCrashDetection,
    RuntimeSecurity,
    SoftwareInventory,
    VdiEnabled,
    SystemProbeExternal,
    ApmEnabled,
    ApmErrorTrackingStandalone,
    DataPlaneEnabled,
    ComplianceConfig,
    OtelCollector,
    PrivateActionRunnerEnabled,
    PrivateActionRunnerSplitEnabled,
    FipsEnabled,
}

struct GatedKeySpec {
    kind: GatedKey,
    key: &'static str,
    default: bool,
    /// Default basename under `fleet_policies_dir` that can override this key when
    /// [`Self::fleet_policy_files`] does not return a custom policy list.
    fleet_policy_file: &'static str,
}

const AGENT_POLICY: &str = "datadog.yaml";
const SECURITY_AGENT_POLICY: &str = "security-agent.yaml";
const SYSPROBE_POLICY: &str = "system-probe.yaml";
/// Security Agent merges fleet `datadog.yaml` and then `security-agent.yaml` on top
/// (`comp/core/config/setup.go`), so `security-agent.yaml` has higher priority.
const SECURITY_AGENT_POLICIES: &[&str] = &[SECURITY_AGENT_POLICY, AGENT_POLICY];

const LEGACY_PROCESS_ENABLED_KEY: &str = "process_config.enabled";
const PROCESS_COLLECTION_KEY: &str = "process_config.process_collection.enabled";
const CONTAINER_COLLECTION_KEY: &str = "process_config.container_collection.enabled";
const PROCESS_DISCOVERY_KEY: &str = "process_config.process_discovery.enabled";
const NETWORK_CONFIG_KEY: &str = "network_config.enabled";
const SYSTEM_PROBE_CONFIG_KEY: &str = "system_probe_config.enabled";
const WINDOWS_CRASH_DETECTION_KEY: &str = "windows_crash_detection.enabled";
const RUNTIME_SECURITY_KEY: &str = "runtime_security_config.enabled";
const SOFTWARE_INVENTORY_KEY: &str = "software_inventory.enabled";
const VDI_ENABLED_KEY: &str = "vdi.enabled";
const SYSTEM_PROBE_EXTERNAL_KEY: &str = "system_probe_config.external";
const APM_ENABLED_KEY: &str = "apm_config.enabled";
const APM_ERROR_TRACKING_STANDALONE_KEY: &str = "apm_config.error_tracking_standalone.enabled";
const DATA_PLANE_ENABLED_KEY: &str = "data_plane.enabled";
const CONTAINERIZED_ENV: &str = "DOCKER_DD_AGENT";
const DATA_PLANE_SUPERVISED_ENV: &str = "DOCKER_DD_DATA_PLANE_SUPERVISED";
const COMPLIANCE_CONFIG_KEY: &str = "compliance_config.enabled";
const OTELCOLLECTOR_ENABLED_KEY: &str = "otelcollector.enabled";
const PRIVATE_ACTION_RUNNER_ENABLED_KEY: &str = "private_action_runner.enabled";
const PRIVATE_ACTION_RUNNER_SPLIT_ENABLED_KEY: &str = "private_action_runner.split_enabled";
const PRIVATE_ACTION_RUNNER_SPLIT_ENABLED_ENV: &str = "DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED";
const FIPS_ENABLED_KEY: &str = "fips.enabled";
const CONFIGSTREAM_CONSUMER_ENABLED_ENV: &str = "DD_REMOTE_AGENT_CONFIGSTREAM_CONSUMER_ENABLED";

/// Single source of truth for gated keys.
const GATED_KEY_SPECS: &[GatedKeySpec] = &[
    GatedKeySpec {
        kind: GatedKey::LegacyProcessEnabled,
        key: LEGACY_PROCESS_ENABLED_KEY,
        default: false,
        fleet_policy_file: AGENT_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::ProcessCollection,
        key: PROCESS_COLLECTION_KEY,
        default: false,
        fleet_policy_file: AGENT_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::ContainerCollection,
        key: CONTAINER_COLLECTION_KEY,
        default: true,
        fleet_policy_file: AGENT_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::ProcessDiscovery,
        key: PROCESS_DISCOVERY_KEY,
        default: true,
        fleet_policy_file: AGENT_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::NetworkConfig,
        key: NETWORK_CONFIG_KEY,
        default: false,
        fleet_policy_file: SYSPROBE_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::SystemProbeConfig,
        key: SYSTEM_PROBE_CONFIG_KEY,
        default: false,
        fleet_policy_file: SYSPROBE_POLICY,
    },
    // The four keys below are named by the system-probe processes.d entry, which
    // transcribes a six-key Servicedef. On Windows the derived
    // `system_probe_config.enabled` above already subsumes all four, so they never
    // change the result of that gate. They are evaluated rather than reported as unknown
    // keys so the transcription is real: a reviewer can diff the template against the
    // Servicedef line by line, and a future drift in the derived mirror does not silently
    // take a module with it.
    GatedKeySpec {
        kind: GatedKey::WindowsCrashDetection,
        key: WINDOWS_CRASH_DETECTION_KEY,
        default: false,
        fleet_policy_file: SYSPROBE_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::RuntimeSecurity,
        key: RUNTIME_SECURITY_KEY,
        default: false,
        fleet_policy_file: SYSPROBE_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::SoftwareInventory,
        key: SOFTWARE_INVENTORY_KEY,
        default: false,
        fleet_policy_file: AGENT_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::VdiEnabled,
        key: VDI_ENABLED_KEY,
        default: false,
        fleet_policy_file: AGENT_POLICY,
    },
    // Only ever named by a `condition_config_none`, since it has to be false for
    // system-probe to run. Nothing folds it into the derived key, which process-agent
    // reads too: a per-entry veto is the only shape that stops system-probe without
    // stopping the process-agent that talks to the external one.
    GatedKeySpec {
        kind: GatedKey::SystemProbeExternal,
        key: SYSTEM_PROBE_EXTERNAL_KEY,
        default: false,
        fleet_policy_file: SYSPROBE_POLICY,
    },
    // Named by the trace-agent processes.d entry. `apm_config.enabled` defaults true, so
    // an empty datadog.yaml opens the gate the way a default Windows install starts the
    // SCM service. The standalone key is the other half of Go `utils.IsAPMEnabled`;
    // unknown keys resolve false, so omitting it would drop Error Tracking standalone.
    GatedKeySpec {
        kind: GatedKey::ApmEnabled,
        key: APM_ENABLED_KEY,
        default: true,
        fleet_policy_file: AGENT_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::ApmErrorTrackingStandalone,
        key: APM_ERROR_TRACKING_STANDALONE_KEY,
        default: false,
        fleet_policy_file: AGENT_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::DataPlaneEnabled,
        key: DATA_PLANE_ENABLED_KEY,
        default: true,
        fleet_policy_file: AGENT_POLICY,
    },
    // The all-in-one security-agent also runs for compliance-only. Windows omits this key.
    GatedKeySpec {
        kind: GatedKey::ComplianceConfig,
        key: COMPLIANCE_CONFIG_KEY,
        default: false,
        fleet_policy_file: AGENT_POLICY,
    },
    // The all-in-one otel-agent. Absent from the Windows templates.
    GatedKeySpec {
        kind: GatedKey::OtelCollector,
        key: OTELCOLLECTOR_ENABLED_KEY,
        default: false,
        fleet_policy_file: AGENT_POLICY,
    },
    GatedKeySpec {
        kind: GatedKey::PrivateActionRunnerEnabled,
        key: PRIVATE_ACTION_RUNNER_ENABLED_KEY,
        default: false,
        fleet_policy_file: AGENT_POLICY,
    },
    // Container-only: `enabled` reads the env var, so `default` and `fleet_policy_file` are unused.
    GatedKeySpec {
        kind: GatedKey::PrivateActionRunnerSplitEnabled,
        key: PRIVATE_ACTION_RUNNER_SPLIT_ENABLED_KEY,
        default: false,
        fleet_policy_file: AGENT_POLICY,
    },
    // par-control veto. Schema default is false. No platform override.
    GatedKeySpec {
        kind: GatedKey::FipsEnabled,
        key: FIPS_ENABLED_KEY,
        default: false,
        fleet_policy_file: AGENT_POLICY,
    },
];

/// Every key a `condition_config_any` gate can evaluate.
///
/// A shipped template that names anything else takes the unknown-key branch in
/// [`gated_key_enabled`]: the term resolves false and warns on every evaluation, so the
/// gate reads like a transcription while part of it is dead. Exposed so a template test
/// can pin that without evaluating the gate.
#[cfg(all(test, windows))]
pub(crate) fn gated_key_names() -> Vec<&'static str> {
    GATED_KEY_SPECS.iter().map(|spec| spec.key).collect()
}

/// What a plain string setting resolved to.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) enum StringSetting {
    /// No source sets the key. The Agent's schema default is the caller's to apply.
    Unset,
    /// The value of the source that wins.
    Set(String),
    /// The winning source sets a mapping or a sequence, which is not a value. Lower-priority
    /// sources are not consulted for it.
    Malformed,
}

/// Resolves plain string settings of the Agent's `datadog.yaml` at `config_path`, the way
/// a gated key resolves: fleet policy, then environment, then the file.
///
/// The second value lists the files that could not be read or parsed. Non-hold read failures
/// and parse failures are logged here at `warn`. A read that stalls is logged here at `debug`
/// (timeouts are also logged at `error` by `stop::bounded`), so a caller that runs before its
/// logger is installed, or wants to report every problem itself, needs this list in hand.
pub(crate) fn resolve_agent_strings<const N: usize>(
    config_path: &str,
    keys: [&str; N],
) -> ([StringSetting; N], Vec<String>) {
    let mut yaml = YamlCache::without_stall_cutoff();
    let values = keys.map(|key| yaml.resolve_string_setting(config_path, key, AGENT_POLICY));
    (values, yaml.problems)
}

/// How a gate evaluation ended.
#[derive(Debug)]
pub(crate) enum GateOutcome {
    /// The gate is met.
    Open,
    /// The evaluation finished and the gate is not met.
    Closed,
    /// A consulted file did not answer, so the gate holds.
    Stalled(Stall),
}

/// The first consulted file that did not answer.
#[derive(Debug)]
pub(crate) struct Stall {
    pub(crate) path: String,
    pub(crate) kind: std::io::ErrorKind,
    pub(crate) detail: String,
}

/// Returns true when `conditions` is empty or any `(path, key)` pair is enabled.
pub fn condition_config_any_met(conditions: &[ConditionConfigFile]) -> bool {
    evaluate(conditions, HostOs::CURRENT)
}

/// [`condition_config_any_met`], reporting a stalled file instead of folding it into false.
pub(crate) fn condition_config_any_outcome(conditions: &[ConditionConfigFile]) -> GateOutcome {
    evaluate_conditions(conditions, HostOs::CURRENT, false)
}

/// Returns true when `conditions` is empty or every `(path, key)` pair is disabled.
///
/// The veto half of the gate. An any-of cannot express "this key must be false", and
/// such a key cannot be folded in beside keys that only have to be true: one term
/// enabling the entry would defeat it. Scoping the veto to the entry is the point, since
/// the same key may be read by another entry that has to keep running.
pub fn condition_config_none_met(conditions: &[ConditionConfigFile]) -> bool {
    evaluate_none(conditions, HostOs::CURRENT)
}

/// [`condition_config_none_met`], reporting a stalled file instead of folding it into a veto.
pub(crate) fn condition_config_none_outcome(conditions: &[ConditionConfigFile]) -> GateOutcome {
    evaluate_conditions(conditions, HostOs::CURRENT, true)
}

fn evaluate(conditions: &[ConditionConfigFile], os: HostOs) -> bool {
    matches!(
        evaluate_conditions(conditions, os, false),
        GateOutcome::Open
    )
}

fn evaluate_none(conditions: &[ConditionConfigFile], os: HostOs) -> bool {
    matches!(evaluate_conditions(conditions, os, true), GateOutcome::Open)
}

/// Evaluates an any-of, or a none-of when `veto` is set. A stall wins over the result.
fn evaluate_conditions(conditions: &[ConditionConfigFile], os: HostOs, veto: bool) -> GateOutcome {
    if conditions.is_empty() {
        return GateOutcome::Open;
    }

    let (label, no_keys) = if veto {
        (NONE_LABEL, "it vetoes nothing")
    } else {
        (ANY_LABEL, "it can never be satisfied")
    };
    let mut yaml = YamlCache::default();
    let mut enabled = false;
    for file in conditions {
        if yaml.has_stalled() {
            break;
        }
        let path = expand_env_vars(&file.path);
        if file.keys.is_empty() {
            log::warn!("{label}: {path} lists no keys, so {no_keys}");
        }
        for key in &file.keys {
            if yaml.has_stalled() {
                break;
            }
            if gated_key_enabled(label, &path, key, &mut yaml, os) {
                enabled = true;
                break;
            }
        }
        if enabled {
            break;
        }
    }
    match yaml.into_first_stall() {
        Some(stall) => GateOutcome::Stalled(stall),
        None if enabled != veto => GateOutcome::Open,
        None => GateOutcome::Closed,
    }
}

const ANY_LABEL: &str = "condition_config_any";
const NONE_LABEL: &str = "condition_config_none";

/// An unknown key resolves false, which is restrictive for an any-of (the term can never
/// open the gate) and permissive for a veto (it can never close it). Neither direction is
/// safe on its own, so the miss is not the remedy: it warns on every evaluation, and the
/// `fleet_*_template` tests assert the shipped templates name nothing outside
/// [`GATED_KEY_SPECS`].
fn gated_key_enabled(label: &str, path: &str, key: &str, yaml: &mut YamlCache, os: HostOs) -> bool {
    match GATED_KEY_SPECS.iter().find(|spec| spec.key == key) {
        Some(spec) => spec.enabled(path, yaml, os),
        None => {
            log::warn!("{label}: unknown config key {key} in {path}");
            false
        }
    }
}

/// Human-readable path for logs when a config gate blocks startup.
pub fn condition_config_summary(conditions: &[ConditionConfigFile]) -> String {
    conditions
        .iter()
        .flat_map(|file| {
            let path = expand_env_vars(&file.path);
            file.keys.iter().map(move |key| format!("{path}:{key}"))
        })
        .collect::<Vec<_>>()
        .join(", ")
}

impl GatedKeySpec {
    /// Resolves this key against `base_path`, following the order documented on the module.
    fn enabled(&self, base_path: &str, yaml: &mut YamlCache, os: HostOs) -> bool {
        if self.kind == GatedKey::PrivateActionRunnerSplitEnabled {
            // Exact match, as containerized PAR does in Go.
            return env_bindings::env_var_value(PRIVATE_ACTION_RUNNER_SPLIT_ENABLED_ENV).as_deref()
                == Some("true");
        }
        if let Some(enabled) = self.legacy_transform_value(base_path, yaml) {
            return enabled;
        }
        if self.kind == GatedKey::SystemProbeConfig {
            // Mirrors sysprobeConf.GetBool("system_probe_config.enabled") after load()+Adjust:
            // the runtime value is module-derived, not the literal YAML/env knob alone.
            return system_probe::derived_enabled(base_path, yaml, os);
        }
        let fleet_policies = self.fleet_policy_files(base_path, yaml, os);
        if let Some(enabled) = yaml.resolve_bool_with_policies(base_path, self.key, fleet_policies)
        {
            return enabled;
        }
        // `applyInfrastructureModeOverrides` turns both of these on for `end_user_device`
        // when no source set them.
        if matches!(
            self.kind,
            GatedKey::ProcessCollection | GatedKey::SoftwareInventory
        ) && yaml.end_user_device_at_load(base_path).possibly()
        {
            return true;
        }
        // Mirrors the container rule of defaultDataPlaneWhenNotRunnable in pkg/config/setup: the
        // default is on only when the entrypoint marks ADP as supervised. That function also turns
        // the default off when remote_agent.registry.enabled is false, which is not modeled here.
        if self.kind == GatedKey::DataPlaneEnabled
            && env_bindings::env_var_value(CONTAINERIZED_ENV).is_some()
            && env_bindings::env_var_value(DATA_PLANE_SUPERVISED_ENV).as_deref() != Some("true")
        {
            return false;
        }
        self.default
    }

    /// Fleet policy files to check in priority order (highest first) for `base_path`.
    ///
    /// Security Agent merges fleet `datadog.yaml` and then `security-agent.yaml` on top
    /// (`comp/core/config/setup.go`), so `compliance_config.enabled` and `datadog.yaml`
    /// `runtime_security_config.enabled` gates consult both. When configuration streaming is
    /// enabled (`comp/core/config/config.go:newConfig`), `setupConfig` is skipped and Security
    /// Agent inherits the core Agent snapshot (fleet `datadog.yaml` only), so `security-agent.yaml`
    /// is omitted. Any other `runtime_security_config.enabled` gate (such as `system-probe.yaml`
    /// or a custom system-probe config file) keeps consulting only `system-probe.yaml`.
    fn fleet_policy_files(
        &self,
        base_path: &str,
        yaml: &mut YamlCache,
        os: HostOs,
    ) -> &[&'static str] {
        let uses_security_agent_policies = match self.kind {
            GatedKey::ComplianceConfig => true,
            GatedKey::RuntimeSecurity => config_file_name_matches(base_path, AGENT_POLICY, os),
            _ => false,
        };
        if uses_security_agent_policies {
            if configstream_consumer_enabled(base_path, yaml) {
                std::slice::from_ref(&AGENT_POLICY)
            } else {
                SECURITY_AGENT_POLICIES
            }
        } else {
            std::slice::from_ref(&self.fleet_policy_file)
        }
    }

    /// `loadProcessTransforms`: the deprecated `process_config.enabled` fills collection
    /// keys that file or env did not set, then normalizes itself to the resulting
    /// process-collection value.
    ///
    /// Returns `None` when the transform does not apply, leaving the normal ladder to
    /// run. Fleet policy is deliberately not an input: the transform runs before
    /// `MergeFleetPolicy`, so a fleet-only `process_config.enabled` cannot rewrite
    /// collection keys, and a value the transform did write outranks fleet policy.
    fn legacy_transform_value(&self, base_path: &str, yaml: &mut YamlCache) -> Option<bool> {
        let filled = match self.kind {
            GatedKey::LegacyProcessEnabled | GatedKey::ProcessCollection => {
                GatedKey::ProcessCollection
            }
            GatedKey::ContainerCollection => GatedKey::ContainerCollection,
            _ => return None,
        };
        let mode = legacy_process_enabled_mode(base_path, yaml)?;

        if self.kind == GatedKey::LegacyProcessEnabled {
            let user_value = transform_time_bool(yaml, base_path, PROCESS_COLLECTION_KEY);
            return Some(user_value.unwrap_or(mode.enables(filled)));
        }
        if transform_time_configured(yaml, base_path, self.key) {
            return None;
        }
        Some(mode.enables(filled))
    }
}

/// Matches the basename of `base_path` against `expected`, honoring Windows path separators
/// and case-insensitivity under [`HostOs::Windows`].
fn config_file_name_matches(base_path: &str, expected: &str, os: HostOs) -> bool {
    match os {
        HostOs::Windows => base_path
            .rsplit(['/', '\\'])
            .next()
            .is_some_and(|name| name.eq_ignore_ascii_case(expected)),
        _ => Path::new(base_path).file_name().and_then(|n| n.to_str()) == Some(expected),
    }
}

/// Mirrors `comp/core/configstreamconsumer/impl/bootstrap.go:isEnabled`: checks
/// `DD_REMOTE_AGENT_CONFIGSTREAM_CONSUMER_ENABLED` via `strconv.ParseBool`, falling back
/// to the nested lowercase `remote_agent.configstream.consumer.enabled` field in
/// `base_path` as decoded by `go.yaml.in/yaml/v3` into `*bool` (default `false`).
fn configstream_consumer_enabled(base_path: &str, yaml: &mut YamlCache) -> bool {
    if let Some(raw) = env_bindings::env_var_value(CONFIGSTREAM_CONSUMER_ENABLED_ENV)
        && let Some(enabled) = agent_yaml::parse_bool_string(&raw)
    {
        return enabled;
    }
    let leaf = ["remote_agent", "configstream", "consumer", "enabled"]
        .iter()
        .try_fold(yaml.root_v3(base_path), |node, &segment| {
            node.as_mapping()?.get(Value::String(segment.to_owned()))
        });
    match leaf {
        Some(Value::Bool(enabled)) => *enabled,
        // `go.yaml.in/yaml/v3` (`decode.go`, `case reflect.Bool`) also accepts YAML 1.1
        // affirmative strings (even when quoted) for a typed `*bool`, but rejects quoted `"true"`.
        Some(Value::String(text)) => matches!(
            text.as_str(),
            "y" | "Y" | "yes" | "Yes" | "YES" | "on" | "On" | "ON"
        ),
        _ => false,
    }
}

/// Legacy `process_config.enabled` values, as interpreted by `loadProcessTransforms`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ProcessEnabledMode {
    Disabled,
    ProcessesOnly,
    ContainersOnly,
    /// Unresolved `ENC[...]` secret handle: could resolve to either process or container
    /// collection, so let both pass the gate and leave resolution to `process-agent`.
    SecretHandle,
}

impl ProcessEnabledMode {
    fn enables(self, key: GatedKey) -> bool {
        matches!(
            (self, key),
            (Self::ProcessesOnly, GatedKey::ProcessCollection)
                | (Self::ContainersOnly, GatedKey::ContainerCollection)
                | (
                    Self::SecretHandle,
                    GatedKey::ProcessCollection | GatedKey::ContainerCollection
                )
        )
    }

    /// Mirrors `loadProcessTransforms`: `ToLower` without trimming, exact `disabled`
    /// match, `ParseBool` for the true branch, everything else containers-only.
    /// Unresolved `ENC[...]` handles cannot be resolved by `dd-procmgrd` and are treated
    /// as [`Self::SecretHandle`] so `process-agent` can resolve the secret itself.
    fn parse(text: &str) -> Self {
        if agent_yaml::is_secret_handle(text) {
            log::warn!(
                "config gate: {LEGACY_PROCESS_ENABLED_KEY} is an unresolved secret handle; treating as unknown"
            );
            return Self::SecretHandle;
        }
        let lower = text.to_ascii_lowercase();
        if lower == "disabled" {
            Self::Disabled
        } else if agent_yaml::parse_bool_string(&lower).unwrap_or(false) {
            Self::ProcessesOnly
        } else {
            Self::ContainersOnly
        }
    }
}

/// Transform inputs are env and the base YAML only; it runs before `MergeFleetPolicy`.
fn legacy_process_enabled_mode(
    base_path: &str,
    yaml: &mut YamlCache,
) -> Option<ProcessEnabledMode> {
    if let Some(text) = env_string_for_key(LEGACY_PROCESS_ENABLED_KEY) {
        return Some(ProcessEnabledMode::parse(&text));
    }
    let value = yaml.value(base_path, LEGACY_PROCESS_ENABLED_KEY)?;
    // The transform keys off `IsConfigured`, so any value runs it, and a sequence or
    // mapping reaches it through `GetString` as "" once `cast.ToStringE` fails, which
    // selects containers-only. A valueless leaf is already absent here, matching
    // `loadYamlInto` dropping it rather than marking the key configured.
    Some(ProcessEnabledMode::parse(
        &agent_yaml::scalar_as_string(value).unwrap_or_default(),
    ))
}

/// Whether the user set `key` before the transform ran (`GetSource` > `SourceInfraMode`).
fn transform_time_configured(yaml: &mut YamlCache, base_path: &str, key: &str) -> bool {
    env_configured_for_key(key) || yaml.value(base_path, key).is_some()
}

fn transform_time_bool(yaml: &mut YamlCache, base_path: &str, key: &str) -> Option<bool> {
    let state = if env_configured_for_key(key) {
        env_tri_for_key(key)
    } else {
        yaml.tri_at(base_path, key)
    }?;
    if state == Tri::Unknown {
        log::warn!("config gate: {key} is an unresolved secret handle; treating as unknown");
    }
    Some(state.possibly())
}

/// A boolean read that may depend on a secret the process gate cannot resolve.
///
/// `Unknown` is an unresolved `ENC[...]` handle. The `&`, `|` and `!` operators are
/// Kleene logic: `Unknown` stays `Unknown` through a negation, and only a conjunction
/// with a definite `False` (or a disjunction with a definite `True`) settles the result.
/// A gate that needs the value to be possibly true uses [`Tri::possibly`].
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum Tri {
    True,
    False,
    Unknown,
}

impl Tri {
    pub(super) fn from_bool(value: bool) -> Self {
        if value { Self::True } else { Self::False }
    }

    /// Whether the value could be true under some resolution of the secrets. Unknown
    /// counts as true, so a gate opens to let the target binary resolve the secret.
    pub(super) fn possibly(self) -> bool {
        self != Self::False
    }
}

impl std::ops::Not for Tri {
    type Output = Tri;

    fn not(self) -> Tri {
        match self {
            Tri::True => Tri::False,
            Tri::False => Tri::True,
            Tri::Unknown => Tri::Unknown,
        }
    }
}

impl std::ops::BitAnd for Tri {
    type Output = Tri;

    fn bitand(self, rhs: Tri) -> Tri {
        match (self, rhs) {
            (Tri::False, _) | (_, Tri::False) => Tri::False,
            (Tri::True, Tri::True) => Tri::True,
            _ => Tri::Unknown,
        }
    }
}

impl std::ops::BitOr for Tri {
    type Output = Tri;

    fn bitor(self, rhs: Tri) -> Tri {
        match (self, rhs) {
            (Tri::True, _) | (_, Tri::True) => Tri::True,
            (Tri::False, Tri::False) => Tri::False,
            _ => Tri::Unknown,
        }
    }
}

/// `LoadSystemProbe` never calls `resolveSecrets`, so an unresolved handle in
/// system-probe config reads as `false` in Go (`GetBool`).
fn interpret_system_probe_secret(fleet_policy_files: &[&str], key: &str, state: Tri) -> Tri {
    if state == Tri::Unknown && fleet_policy_files.contains(&SYSPROBE_POLICY) {
        log::warn!(
            "config gate: {key} is an unresolved secret handle in system-probe config; treating as false"
        );
        Tri::False
    } else {
        state
    }
}

/// Lazily loaded YAML files, keyed by path. A missing, unreadable or malformed file sets
/// nothing, as Go `ReadInConfig` does (see `pkg/config/nodetreemodel/read_config_file.go`).
/// The first file that does not answer is recorded in `stall`. When `stop_on_stall` is true
/// (gate evaluations), no further file is read after a stall.
pub(super) struct YamlCache {
    /// Raw file contents read once per path, shared between the YAML v2 (`files`) and
    /// YAML v3 (`v3_files`) views so a single gate evaluation never sees two snapshots.
    raw_files: HashMap<String, Option<String>>,
    files: HashMap<String, Value>,
    /// Files parsed with YAML v3 merge-key (`<<`) precedence, used only by callers
    /// mirroring `go.yaml.in/yaml/v3` decoders (such as the configstream bootstrap check).
    v3_files: HashMap<String, Value>,
    /// What went wrong reading a file, for a caller that has no logger yet.
    problems: Vec<String>,
    stall: Option<Stall>,
    stop_on_stall: bool,
}

impl Default for YamlCache {
    fn default() -> Self {
        Self {
            raw_files: HashMap::new(),
            files: HashMap::new(),
            v3_files: HashMap::new(),
            problems: Vec::new(),
            stall: None,
            stop_on_stall: true,
        }
    }
}

impl YamlCache {
    fn without_stall_cutoff() -> Self {
        Self {
            stop_on_stall: false,
            ..Self::default()
        }
    }

    /// Reads `path` once under the bounded read. Returns `None` when the file is absent,
    /// unusable, or skipped because an earlier file stalled during a gate evaluation.
    fn read_raw(&mut self, path: &str) -> Option<&str> {
        if !self.raw_files.contains_key(path) {
            if self.stop_on_stall && self.stall.is_some() {
                return None;
            }
            let (contents, problem, stall) = read_raw_config_file(path);
            self.problems.extend(problem);
            if self.stall.is_none() {
                self.stall = stall;
            }
            self.raw_files.insert(path.to_owned(), contents);
        }
        self.raw_files.get(path).and_then(|c| c.as_deref())
    }

    fn root(&mut self, path: &str) -> &Value {
        if !self.files.contains_key(path) {
            let parsed = self
                .read_raw(path)
                .map(|contents| parse_config_file(path, contents));
            let value = match parsed {
                Some((value, problem)) => {
                    self.problems.extend(problem);
                    value
                }
                None => Value::Null,
            };
            self.files.insert(path.to_owned(), value);
        }
        self.files.get(path).expect("inserted above")
    }

    fn root_v3(&mut self, path: &str) -> &Value {
        if !self.v3_files.contains_key(path) {
            let value = self
                .read_raw(path)
                .and_then(|contents| agent_yaml::load_v3(contents).ok())
                .unwrap_or(Value::Null);
            self.v3_files.insert(path.to_owned(), value);
        }
        self.v3_files.get(path).expect("inserted above")
    }

    fn has_stalled(&self) -> bool {
        self.stall.is_some()
    }

    fn into_first_stall(self) -> Option<Stall> {
        self.stall
    }

    /// The raw node for `key`, or `None` when the file or key is absent.
    pub(super) fn value(&mut self, path: &str, key: &str) -> Option<&Value> {
        agent_yaml::lookup_dotted_key(self.root(path), key)
    }

    /// `GetBool` for a key present in `path` as a [`Tri`]; `None` when the key is not set there.
    ///
    /// An unresolved `ENC[...]` secret handle is [`Tri::Unknown`].
    pub(super) fn tri_at(&mut self, path: &str, key: &str) -> Option<Tri> {
        let value = self.value(path, key)?;
        if matches!(value, Value::String(text) if agent_yaml::is_secret_handle(text)) {
            return Some(Tri::Unknown);
        }
        // Malformed values (a mapping or sequence) coerce to false, like `cast.ToBoolE`.
        Some(Tri::from_bool(
            agent_yaml::value_as_bool(value).unwrap_or(false),
        ))
    }

    fn string_at(&mut self, path: &str, key: &str) -> Option<String> {
        self.value(path, key).and_then(agent_yaml::scalar_as_string)
    }

    /// The setting `path` holds for `key`. `None` when the key is absent or null, so the
    /// caller moves on to a lower-priority source; a mapping or sequence is `Malformed`.
    fn string_setting_at(&mut self, path: &str, key: &str) -> Option<StringSetting> {
        match self.value(path, key)? {
            Value::Null => None,
            value => Some(match agent_yaml::scalar_as_string(value) {
                Some(text) => StringSetting::Set(text),
                None => StringSetting::Malformed,
            }),
        }
    }

    /// Resolves `key` as a [`Tri`] in the Go priority order. `None` when no source sets `key`.
    ///
    /// For `datadog.yaml`, a winning pre-fleet `ENC[...]` handle (env, then the gated file)
    /// resolves at `SourceSecret` (priority 7) before `MergeFleetPolicy` (priority 5), so it
    /// outranks fleet policy and stays [`Tri::Unknown`] (even when no secret backend is
    /// configured; see the module doc). Handles inside a fleet policy file (`MergeFleetPolicy`
    /// never resolves secrets) or in system-probe config (`LoadSystemProbe` never calls
    /// `resolveSecrets`) read as [`Tri::False`].
    pub(super) fn resolve_tri(
        &mut self,
        base_path: &str,
        key: &str,
        fleet_policy_file: &str,
    ) -> Option<Tri> {
        self.resolve_tri_with_policies(base_path, key, &[fleet_policy_file])
    }

    /// Fleet policies (highest priority first), then env, then the gated file itself, as a
    /// [`Tri`]. `None` when no source sets `key`.
    ///
    /// Pre-fleet ENC handles in `datadog.yaml` (or its env binding) resolve at `SourceSecret`,
    /// before fleet policy, so they stay [`Tri::Unknown`] and outrank fleet policy (even when
    /// no secret backend is configured; see the module doc). Reading `base_path` first means
    /// a stalled `base_path` holds the gate even when a fleet policy is readable, and a
    /// winning pre-fleet handle short-circuits before touching a stalled fleet file. An
    /// unresolved handle in a fleet policy, or in system-probe config, is [`Tri::False`].
    fn resolve_tri_with_policies(
        &mut self,
        base_path: &str,
        key: &str,
        fleet_policy_files: &[&str],
    ) -> Option<Tri> {
        if fleet_policy_files.contains(&AGENT_POLICY) {
            let pre_fleet = env_tri_for_key(key).or_else(|| self.tri_at(base_path, key));
            if pre_fleet == Some(Tri::Unknown) {
                log::warn!(
                    "config gate: {key} is an unresolved secret handle; treating as unknown"
                );
                return Some(Tri::Unknown);
            }
            for policy_file in fleet_policy_files {
                if let Some(path) = self.fleet_policy_path(policy_file, base_path)
                    && let Some(state) = self.tri_at(&path, key)
                {
                    return Some(if state == Tri::Unknown {
                        log::warn!(
                            "config gate: {key} in fleet policy {path} is an unresolved secret handle; treating as false"
                        );
                        Tri::False
                    } else {
                        state
                    });
                }
            }
            return pre_fleet;
        }

        let mut fleet = None;
        for policy_file in fleet_policy_files {
            if let Some(path) = self.fleet_policy_path(policy_file, base_path)
                && let Some(state) = self.tri_at(&path, key)
            {
                fleet = Some(state);
                break;
            }
        }
        let state = fleet
            .or_else(|| env_tri_for_key(key))
            .or_else(|| self.tri_at(base_path, key));
        state.map(|state| interpret_system_probe_secret(fleet_policy_files, key, state))
    }

    /// Fleet policies (highest priority first), then env, then the gated file itself.
    /// `None` when no source sets `key`.
    fn resolve_bool_with_policies(
        &mut self,
        base_path: &str,
        key: &str,
        fleet_policy_files: &[&str],
    ) -> Option<bool> {
        self.resolve_tri_with_policies(base_path, key, fleet_policy_files)
            .map(Tri::possibly)
    }

    /// [`Self::resolve_tri`] with `default` when no source sets `key`.
    pub(super) fn resolve_tri_or(
        &mut self,
        base_path: &str,
        key: &str,
        fleet_policy_file: &str,
        default: bool,
    ) -> Tri {
        self.resolve_tri(base_path, key, fleet_policy_file)
            .unwrap_or(Tri::from_bool(default))
    }

    /// Fleet policy, then env, then the gated file itself, as a [`StringSetting`]. A
    /// mapping or sequence that wins is reported as `Malformed` instead of being skipped
    /// in favor of a lower-priority source.
    pub(super) fn resolve_string_setting(
        &mut self,
        base_path: &str,
        key: &str,
        fleet_policy_file: &str,
    ) -> StringSetting {
        if let Some(path) = self.fleet_policy_path(fleet_policy_file, base_path)
            && let Some(setting) = self.string_setting_at(&path, key)
        {
            return setting;
        }
        if let Some(text) = env_string_for_key(key) {
            return StringSetting::Set(text);
        }
        self.string_setting_at(base_path, key)
            .unwrap_or(StringSetting::Unset)
    }

    /// Env, then base YAML. Used where Go override funcs run before `MergeFleetPolicy`.
    fn resolve_string_pre_fleet(&mut self, base_path: &str, key: &str) -> Option<String> {
        if let Some(text) = env_string_for_key(key) {
            return Some(text);
        }
        self.string_at(base_path, key)
    }

    /// Whether `infrastructure_mode` selected end-user-device at the point
    /// `applyInfrastructureModeOverrides` ran, which is what decides the settings it
    /// turned on.
    ///
    /// It runs inside `LoadDatadog` after `resolveSecrets` and before `MergeFleetPolicy`
    /// and is not re-run, so its writes survive a later fleet `infrastructure_mode` change.
    /// Contrast with [`Self::end_user_device_effective`].
    pub(super) fn end_user_device_at_load(&mut self, agent_path: &str) -> Tri {
        is_end_user_device(self.resolve_string_pre_fleet(agent_path, "infrastructure_mode"))
    }

    /// The effective `infrastructure_mode` after the fleet merge, as a plain runtime
    /// `GetString("infrastructure_mode")` would see it.
    ///
    /// A pre-fleet `ENC[...]` handle resolves at `SourceSecret` before `MergeFleetPolicy`,
    /// outranks fleet policy, and stays [`Tri::Unknown`] (even when no secret backend is
    /// configured; see the module doc). A handle inside the fleet policy file is never
    /// resolved and does not equal `"end_user_device"`.
    pub(super) fn end_user_device_effective(&mut self, agent_path: &str) -> Tri {
        let pre_fleet = self.resolve_string_pre_fleet(agent_path, "infrastructure_mode");
        if pre_fleet
            .as_deref()
            .is_some_and(agent_yaml::is_secret_handle)
        {
            log::warn!(
                "config gate: infrastructure_mode is an unresolved secret handle; treating as unknown"
            );
            return Tri::Unknown;
        }
        if let Some(path) = self.fleet_policy_path(AGENT_POLICY, agent_path)
            && let Some(text) = self.string_at(&path, "infrastructure_mode")
        {
            if agent_yaml::is_secret_handle(&text) {
                log::warn!(
                    "config gate: infrastructure_mode in fleet policy {path} is an unresolved secret handle; treating as false"
                );
                return Tri::False;
            }
            return Tri::from_bool(text == "end_user_device");
        }
        Tri::from_bool(pre_fleet.as_deref() == Some("end_user_device"))
    }

    /// Whether `key` is explicitly set by fleet policy, env, or the gated file.
    ///
    /// Mirrors Go `IsConfigured`, used for NPM back-compat in `adjust.go` and the legacy OOM
    /// key in `adjust_oom_kill.go`.
    pub(super) fn is_configured(
        &mut self,
        base_path: &str,
        key: &str,
        fleet_policy_file: &str,
    ) -> bool {
        if env_configured_for_key(key) {
            return true;
        }
        if let Some(path) = self.fleet_policy_path(fleet_policy_file, base_path)
            && self.value(&path, key).is_some()
        {
            return true;
        }
        self.value(base_path, key).is_some()
    }

    pub(super) fn fleet_policy_path(
        &mut self,
        filename: &str,
        config_path: &str,
    ) -> Option<String> {
        let dir = self.fleet_policies_dir(config_path)?;
        Some(
            Path::new(&dir)
                .join(filename)
                .to_string_lossy()
                .into_owned(),
        )
    }

    /// Mirrors Agent and system-probe fleet policy loading: env, then the gated config
    /// file, then the platform fallback.
    ///
    /// System-probe gates do not inherit `fleet_policies_dir` from a sibling
    /// `datadog.yaml`, matching `applyFleetPolicy` on the system-probe config object.
    fn fleet_policies_dir(&mut self, config_path: &str) -> Option<String> {
        let configured = env_bindings::env_var_value("DD_FLEET_POLICIES_DIR")
            .or_else(|| self.string_at(config_path, "fleet_policies_dir"));
        if let Some(dir) = configured {
            if agent_yaml::is_secret_handle(&dir) {
                log::warn!(
                    "config gate: fleet_policies_dir is an unresolved secret handle; skipping fleet policies"
                );
                return None;
            }
            // An explicit empty value disables fleet policies, as in Go. Joining it would
            // resolve `datadog.yaml` against the working directory instead.
            if dir.is_empty() {
                return None;
            }
            return Some(dir);
        }
        crate::platform::fleet_policies_dir_fallback().map(path_to_string)
    }

    #[cfg(test)]
    fn loaded_file_count(&self) -> usize {
        self.files.len()
    }
}

fn is_end_user_device(mode: Option<String>) -> Tri {
    match mode {
        Some(mode) if agent_yaml::is_secret_handle(&mode) => {
            log::warn!(
                "config gate: infrastructure_mode is an unresolved secret handle; treating as unknown"
            );
            Tri::Unknown
        }
        Some(mode) => Tri::from_bool(mode == "end_user_device"),
        None => Tri::False,
    }
}

fn path_to_string(path: PathBuf) -> String {
    path.to_string_lossy().into_owned()
}

/// Whether a read error means the file did not answer. On unix, `EIO`, `ESTALE`, and `ENOTCONN`
/// count, as a hung, stale, or disconnected network or FUSE mount reports them. Windows sharing
/// and lock violations fall back like other read errors.
fn read_error_holds(err: &std::io::Error) -> bool {
    if matches!(
        err.kind(),
        std::io::ErrorKind::TimedOut | std::io::ErrorKind::Interrupted
    ) {
        return true;
    }
    #[cfg(unix)]
    if matches!(
        err.raw_os_error(),
        Some(nix::libc::EIO | nix::libc::ESTALE | nix::libc::ENOTCONN)
    ) {
        return true;
    }
    false
}

/// Runs `op` on `path` under `stop::bounded`. The outer `Err` is a read that did not answer
/// and holds the gate. The inner result is `op`'s own, with no hold error left in it.
fn read_or_hold<T: Send + 'static>(
    path: &str,
    op: impl FnOnce(&Path) -> std::io::Result<T> + Send + 'static,
) -> std::io::Result<std::io::Result<T>> {
    let owned = PathBuf::from(path);
    match crate::stop::bounded(Path::new(path), move || op(&owned))? {
        Err(err) if read_error_holds(&err) => Err(err),
        result => Ok(result),
    }
}

fn stall_of(path: &str, err: &std::io::Error) -> Stall {
    Stall {
        path: path.to_owned(),
        kind: err.kind(),
        detail: err.to_string(),
    }
}

/// The outcome of `condition_path_exists`. Only a path that is missing, or that cannot be
/// checked for a reason other than not answering, is closed.
pub(crate) fn path_exists_outcome(path: &str) -> GateOutcome {
    match read_or_hold(path, |p| p.try_exists()) {
        Ok(Ok(true)) => GateOutcome::Open,
        Err(err) => GateOutcome::Stalled(stall_of(path, &err)),
        Ok(Ok(false) | Err(_)) => GateOutcome::Closed,
    }
}

/// Reads a config file under the bounded read. Returns the contents when the file was read,
/// a problem description when it exists but cannot be used (except when cut short by a
/// requested stop), and a [`Stall`] when the file did not answer. A missing file is normal
/// and is neither.
fn read_raw_config_file(path: &str) -> (Option<String>, Option<String>, Option<Stall>) {
    match read_or_hold(path, |p| std::fs::read_to_string(p)) {
        Err(err) => {
            log::debug!("config_gate: read {path} did not finish ({err})");
            let problem =
                if err.kind() == std::io::ErrorKind::Interrupted && crate::stop::is_requested() {
                    None
                } else {
                    Some(format!("read {path}: {err}"))
                };
            (None, problem, Some(stall_of(path, &err)))
        }
        Ok(Ok(contents)) => (Some(contents), None, None),
        Ok(Err(err)) if err.kind() == std::io::ErrorKind::NotFound => {
            log::debug!("config_gate: {path} not found; using env and defaults");
            (None, None, None)
        }
        Ok(Err(err)) => {
            let problem = format!("read {path}: {err:#}");
            log::warn!("config_gate: {problem}; using env and defaults");
            (None, Some(problem), None)
        }
    }
}

/// Parses a config file read by [`read_raw_config_file`].
fn parse_config_file(path: &str, contents: &str) -> (Value, Option<String>) {
    match agent_yaml::load(contents) {
        Ok(value) => (value, None),
        // Omit the parser error: datadog.yaml may hold secrets and dd-procmgr.log is
        // collected into flares without scrubbing.
        Err(_) => {
            let problem = format!("parse {path}: failed to parse");
            log::warn!("config_gate: {problem}; using env and defaults");
            (Value::Null, Some(problem))
        }
    }
}

/// Serializes and sanitizes every test that evaluates a gate.
///
/// Gate resolution reads the live process environment, and Cargo runs the lib tests as
/// threads in one process, so a test asserting that a gate stays closed has to exclude
/// the tests that set `DD_*` values even though it sets none itself. Bound variables are
/// cleared both on acquire and on drop, so tests neither inherit nor leak them.
///
/// Bind the guard to a named local, not `_`, or it drops immediately and isolates
/// nothing. Not reentrant: let one guard drop before taking another.
#[cfg(test)]
#[must_use]
pub(crate) fn test_env_guard() -> TestEnvGuard {
    static ENV_LOCK: std::sync::Mutex<()> = std::sync::Mutex::new(());

    let guard = TestEnvGuard {
        _lock: ENV_LOCK.lock().unwrap_or_else(|err| err.into_inner()),
    };
    reset_test_env();
    guard
}

#[cfg(test)]
pub(crate) struct TestEnvGuard {
    _lock: std::sync::MutexGuard<'static, ()>,
}

#[cfg(test)]
impl Drop for TestEnvGuard {
    fn drop(&mut self) {
        reset_test_env();
    }
}

#[cfg(test)]
fn reset_test_env() {
    // SAFETY: reached only through TestEnvGuard, which holds ENV_LOCK.
    unsafe {
        for name in gate_env_var_names() {
            std::env::remove_var(name);
        }
    }
    set_test_agent_service_env(None);
}

#[cfg(test)]
mod tests {
    use super::*;

    fn term(path: &str, key: &str) -> ConditionConfigFile {
        ConditionConfigFile {
            path: path.to_owned(),
            keys: vec![key.to_owned()],
        }
    }

    #[test]
    fn a_stalled_file_holds_any_of_and_none_of_on_every_platform() {
        let fx = Gate::new();
        let stalled = fx.write_in(
            fx.dir.path(),
            "stalled.yaml",
            "apm_config:\n  enabled: true\n",
        );
        let _stalled = crate::stop::testing::stall(Path::new(&stalled));

        let GateOutcome::Stalled(stall) =
            condition_config_any_outcome(&[term(&stalled, "apm_config.enabled")])
        else {
            panic!("a stalled file must be reported as a stall, not as a closed gate");
        };
        assert_eq!(stall.path, stalled);
        assert!(matches!(
            condition_config_none_outcome(&[term(&stalled, "system_probe_config.external")]),
            GateOutcome::Stalled(_)
        ));
    }

    #[test]
    fn a_stalled_fleet_policy_holds_on_every_platform() {
        let fx = Gate::new();
        let fleet = fx.fleet(AGENT_POLICY, "apm_config:\n  enabled: true\n");
        let _policy = crate::stop::testing::stall(&Path::new(&fleet).join(AGENT_POLICY));
        let enabled = fx.write_in(
            fx.dir.path(),
            "enabled.yaml",
            "apm_config:\n  enabled: true\n",
        );
        let disabled = fx.write_in(
            fx.dir.path(),
            "disabled.yaml",
            "apm_config:\n  enabled: false\n",
        );

        assert!(
            !fx.key(&enabled, "apm_config.enabled"),
            "a stalled policy must hold an any-of"
        );
        assert!(
            !fx.veto_clear_for(&disabled, "apm_config.enabled"),
            "a stalled policy must veto a none-of"
        );
    }

    #[test]
    fn nothing_is_read_after_a_file_has_stalled() {
        let fx = Gate::new();
        let stalled = fx.write_in(
            fx.dir.path(),
            "stalled.yaml",
            "apm_config:\n  enabled: true\n",
        );
        let _stalled = crate::stop::testing::stall(Path::new(&stalled));
        let readable = fx.write_in(
            fx.dir.path(),
            "readable.yaml",
            "apm_config:\n  enabled: false\n",
        );

        let mut yaml = YamlCache::default();
        assert!(yaml.value(&stalled, "apm_config.enabled").is_none());
        // The file sets the key, so reading it would give `Some(false)`.
        assert!(
            yaml.value(&readable, "apm_config.enabled").is_none(),
            "a file was read after the gate already held"
        );
        let stall = yaml.into_first_stall().expect("the stall is recorded");
        assert_eq!(stall.path, stalled);

        let enabling = fx.write_in(
            fx.dir.path(),
            "enabling.yaml",
            "data_plane:\n  enabled: true\n",
        );
        let outcome = condition_config_any_outcome(&[
            term(&stalled, "data_plane.enabled"),
            term(&enabling, "data_plane.enabled"),
        ]);
        assert!(
            matches!(&outcome, GateOutcome::Stalled(s) if s.path == stalled),
            "the stalled first term must hold the gate"
        );
        assert_eq!(
            crate::stop::testing::reads_of(Path::new(&enabling)),
            0,
            "a term after a stall must not be read"
        );
    }

    #[test]
    fn resolve_agent_strings_reads_local_config_when_fleet_policy_stalls() {
        let fx = Gate::new();
        let fleet = fx.fleet(AGENT_POLICY, "log_level: error\n");
        let policy = Path::new(&fleet).join(AGENT_POLICY);
        let _stalled = crate::stop::testing::stall(&policy);
        let agent = fx.agent("log_level: debug\n");

        let ([level], problems) = resolve_agent_strings(&agent, ["log_level"]);
        assert_eq!(
            level,
            StringSetting::Set("debug".to_string()),
            "a stalled fleet policy must not suppress readable local datadog.yaml"
        );
        assert_eq!(
            problems.len(),
            1,
            "expected only the stalled policy problem"
        );
        assert!(
            problems[0].contains(&policy.to_string_lossy().into_owned()),
            "{problems:?}"
        );
    }

    #[test]
    fn resolve_agent_strings_records_no_problem_when_stop_cuts_read_short() {
        let fx = Gate::new();
        let agent = fx.agent("log_level: debug\n");
        let _stop = crate::stop::testing::force_stop();

        let ([level], problems) = resolve_agent_strings(&agent, ["log_level"]);
        assert_eq!(level, StringSetting::Unset);
        assert!(
            problems.is_empty(),
            "a requested stop must not record a spurious read warning: {problems:?}"
        );
    }

    #[test]
    fn read_errors_hold_only_for_a_file_that_does_not_answer() {
        use std::io::{Error, ErrorKind};
        assert!(read_error_holds(&Error::from(ErrorKind::TimedOut)));
        assert!(read_error_holds(&Error::from(ErrorKind::Interrupted)));
        assert!(!read_error_holds(&Error::from(ErrorKind::InvalidData)));
        assert!(!read_error_holds(&Error::from(ErrorKind::PermissionDenied)));
        #[cfg(unix)]
        {
            for errno in [nix::libc::EIO, nix::libc::ESTALE, nix::libc::ENOTCONN] {
                assert!(
                    read_error_holds(&Error::from_raw_os_error(errno)),
                    "errno {errno} must hold"
                );
            }
            for errno in [nix::libc::ENOENT, nix::libc::EACCES, nix::libc::EISDIR] {
                assert!(
                    !read_error_holds(&Error::from_raw_os_error(errno)),
                    "errno {errno} must fall back"
                );
            }
        }
    }

    #[test]
    fn a_term_that_decides_the_gate_does_not_read_a_later_stalled_file() {
        let fx = Gate::new();
        let stalled = fx.write_in(
            fx.dir.path(),
            "stalled.yaml",
            "apm_config:\n  enabled: true\n",
        );
        let stalled_path = Path::new(&stalled);
        let _stalled = crate::stop::testing::stall(stalled_path);
        let enabled = fx.write_in(
            fx.dir.path(),
            "enabled.yaml",
            "apm_config:\n  enabled: true\n",
        );
        let disabled = fx.write_in(
            fx.dir.path(),
            "disabled.yaml",
            "apm_config:\n  enabled: false\n",
        );
        let on = |path: &str| term(path, "apm_config.enabled");

        assert!(
            fx.met(&[on(&enabled), on(&stalled)]),
            "an enabled first term decides an any-of"
        );
        assert!(
            !fx.veto_clear(&[on(&enabled), on(&stalled)]),
            "an enabled first term vetoes a none-of"
        );
        assert_eq!(
            crate::stop::testing::reads_of(stalled_path),
            0,
            "the stalled file was read although the first term decided both gates"
        );
        assert!(
            !fx.met(&[on(&disabled), on(&stalled)]),
            "a term that does not decide reaches the stalled file, which holds the gate"
        );
        assert_eq!(
            crate::stop::testing::reads_of(stalled_path),
            1,
            "a term that does not decide must start exactly one read of the stalled file"
        );
    }

    /// Agent YAML with every process-agent gate key off, including the two that default on.
    const ALL_PROCESS_GATES_OFF: &str = "\
process_config:
  process_collection:
    enabled: false
  container_collection:
    enabled: false
  process_discovery:
    enabled: false
";

    /// [`ALL_PROCESS_GATES_OFF`] plus a deprecated `process_config.enabled` value.
    ///
    /// The value has to be merged into the same `process_config` mapping: a second
    /// top-level `process_config:` block would replace the first, since duplicate keys
    /// last-win.
    fn process_gates_off_with_legacy(value: &str) -> String {
        format!(
            "\
process_config:
  enabled: {value}
  process_collection:
    enabled: false
  container_collection:
    enabled: false
  process_discovery:
    enabled: false
"
        )
    }

    /// Test fixture: holds [`test_env_guard`], gives each test a scratch config directory,
    /// and evaluates gates against a chosen [`HostOs`].
    ///
    /// The guard is not reentrant: a test must let one fixture drop before building the
    /// next, so build fixtures inside a loop body or use one per test.
    struct Gate {
        _env: TestEnvGuard,
        dir: tempfile::TempDir,
        os: HostOs,
    }

    impl Gate {
        fn new() -> Self {
            Self {
                _env: test_env_guard(),
                dir: tempfile::tempdir().unwrap(),
                os: HostOs::CURRENT,
            }
        }

        fn on(os: HostOs) -> Self {
            let mut fixture = Self::new();
            fixture.os = os;
            fixture
        }

        fn write_in(&self, dir: &Path, name: &str, body: &str) -> String {
            std::fs::create_dir_all(dir).unwrap();
            let path = dir.join(name);
            std::fs::write(&path, body).unwrap();
            path_to_string(path)
        }

        /// Writes `datadog.yaml` in the config directory and returns its path.
        fn agent(&self, body: &str) -> String {
            self.write_in(self.dir.path(), AGENT_POLICY, body)
        }

        /// Writes `system-probe.yaml` in the config directory and returns its path.
        fn sysprobe(&self, body: &str) -> String {
            self.write_in(self.dir.path(), SYSPROBE_POLICY, body)
        }

        /// Path of a file that is deliberately not created.
        fn missing(&self, name: &str) -> String {
            path_to_string(self.dir.path().join(name))
        }

        /// Writes a policy file into a named policy directory and returns that directory.
        fn policy_dir(&self, dir_name: &str, file: &str, body: &str) -> String {
            let dir = self.dir.path().join(dir_name);
            self.write_in(&dir, file, body);
            path_to_string(dir)
        }

        /// Writes a fleet policy file and points `DD_FLEET_POLICIES_DIR` at it.
        fn fleet(&self, file: &str, body: &str) -> String {
            let dir = self.policy_dir("fleet", file, body);
            self.env("DD_FLEET_POLICIES_DIR", &dir);
            dir
        }

        fn env(&self, name: &str, value: &str) {
            // SAFETY: the fixture holds the env guard for its lifetime.
            unsafe { std::env::set_var(name, value) };
        }

        /// Replaces the Agent service environment (Windows SCM `Environment`) lookup.
        fn service_env(&self, vars: &[(&str, &str)]) {
            set_test_agent_service_env(Some(
                vars.iter()
                    .map(|(key, value)| ((*key).to_owned(), (*value).to_owned()))
                    .collect(),
            ));
        }

        fn met(&self, conditions: &[ConditionConfigFile]) -> bool {
            evaluate(conditions, self.os)
        }

        /// True when nothing in `conditions` vetoes the entry.
        fn veto_clear(&self, conditions: &[ConditionConfigFile]) -> bool {
            evaluate_none(conditions, self.os)
        }

        fn veto_clear_for(&self, path: &str, key: &str) -> bool {
            self.veto_clear(&[ConditionConfigFile {
                path: path.to_owned(),
                keys: vec![key.to_owned()],
            }])
        }

        fn key(&self, path: &str, key: &str) -> bool {
            self.met(&[ConditionConfigFile {
                path: path.to_owned(),
                keys: vec![key.to_owned()],
            }])
        }

        fn assert_key(&self, path: &str, key: &str, expected: bool) {
            assert_eq!(
                self.key(path, key),
                expected,
                "{key} on {:?} expected {expected}",
                self.os
            );
        }

        /// The four process-agent keys the Windows SCM check reads from `datadog.yaml`.
        fn process_gate(&self, agent: &str) -> bool {
            self.met(&[process_conditions(agent)])
        }

        /// The full process-agent gate: `datadog.yaml` keys plus system-probe keys.
        fn process_and_sysprobe_gate(&self, agent: &str, sysprobe: &str) -> bool {
            self.met(&[
                process_conditions(agent),
                ConditionConfigFile {
                    path: sysprobe.to_owned(),
                    keys: vec![NETWORK_CONFIG_KEY.into(), SYSTEM_PROBE_CONFIG_KEY.into()],
                },
            ])
        }
    }

    fn process_conditions(agent: &str) -> ConditionConfigFile {
        ConditionConfigFile {
            path: agent.to_owned(),
            keys: vec![
                LEGACY_PROCESS_ENABLED_KEY.into(),
                PROCESS_COLLECTION_KEY.into(),
                CONTAINER_COLLECTION_KEY.into(),
                PROCESS_DISCOVERY_KEY.into(),
            ],
        }
    }

    const EVERY_OS: [HostOs; 4] = [HostOs::Linux, HostOs::MacOs, HostOs::Windows, HostOs::Other];

    // ---------------------------------------------------------------- gate plumbing

    #[test]
    fn empty_conditions_are_met() {
        assert!(condition_config_any_met(&[]));
    }

    #[test]
    fn any_matching_key_enables_gate() {
        let fx = Gate::new();
        let agent = fx.agent(
            "process_config:\n  process_collection:\n    enabled: false\n  process_discovery:\n    enabled: true\n",
        );
        assert!(fx.met(&[ConditionConfigFile {
            path: agent,
            keys: vec![PROCESS_COLLECTION_KEY.into(), PROCESS_DISCOVERY_KEY.into()],
        }]));
    }

    #[test]
    fn condition_without_keys_blocks_gate() {
        let fx = Gate::new();
        let agent = fx.agent("# api_key: placeholder\n");
        assert!(!fx.met(&[ConditionConfigFile {
            path: agent,
            keys: vec![],
        }]));
    }

    #[test]
    fn unknown_key_blocks_gate() {
        let fx = Gate::new();
        let agent = fx.agent("not_a_gate:\n  enabled: true\n");
        fx.assert_key(&agent, "not_a_gate.enabled", false);
    }

    #[test]
    fn missing_file_falls_back_to_defaults() {
        let fx = Gate::new();
        let missing = fx.missing("datadog.yaml");
        fx.assert_key(&missing, LEGACY_PROCESS_ENABLED_KEY, false);
        fx.assert_key(&missing, PROCESS_COLLECTION_KEY, false);
        // Defaults that are on stay on when the file is absent.
        fx.assert_key(&missing, CONTAINER_COLLECTION_KEY, true);
    }

    /// `ReadInConfig` reports a parse failure as `ErrConfigFileNotFound`, which
    /// `comp/core/config/setup.go` swallows unless `-c` named the file. The core Agent
    /// service is registered without `-c`, so an unparseable `datadog.yaml` leaves the
    /// Agent running on env and defaults and the SCM check still starts process-agent.
    #[test]
    fn unparseable_file_falls_back_to_defaults() {
        // A top-level scalar is the Go TestReadInConfigExactError case; the unclosed flow
        // sequence fails in the event stream instead.
        for body in ["site:datadoghq.eu\n", "process_config: [unclosed\n"] {
            assert!(agent_yaml::load(body).is_err(), "{body:?} should not parse");
            let fx = Gate::new();
            let agent = fx.agent(body);
            fx.assert_key(&agent, PROCESS_COLLECTION_KEY, false);
            fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, true);
            assert!(
                fx.process_gate(&agent),
                "{body:?} should leave the gate open"
            );
        }
    }

    #[test]
    fn stock_config_uses_agent_defaults() {
        let fx = Gate::new();
        let agent = fx.agent("# api_key: placeholder\n");
        assert!(fx.process_gate(&agent));
    }

    #[test]
    fn all_false_keys_block_gate() {
        let fx = Gate::new();
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        assert!(!fx.process_gate(&agent));
    }

    #[test]
    fn yaml_cache_reads_each_path_once() {
        let fx = Gate::new();
        let path = fx.agent(ALL_PROCESS_GATES_OFF);

        let mut cache = YamlCache::default();
        for key in [PROCESS_COLLECTION_KEY, PROCESS_DISCOVERY_KEY] {
            cache.tri_at(&path, key);
        }
        assert_eq!(cache.loaded_file_count(), 1);
    }

    #[test]
    fn path_expands_env_vars() {
        let fx = Gate::new();
        let conf_dir = fx.policy_dir(
            "agent-conf",
            AGENT_POLICY,
            "process_config:\n  process_collection:\n    enabled: true\n",
        );
        fx.env("DD_CONF_DIR", &conf_dir);
        fx.assert_key("${DD_CONF_DIR}/datadog.yaml", PROCESS_COLLECTION_KEY, true);
    }

    #[test]
    fn empty_veto_is_clear() {
        assert!(condition_config_none_met(&[]));
    }

    #[test]
    fn veto_fires_when_its_key_is_true() {
        let fx = Gate::new();
        let sysprobe = fx.sysprobe("system_probe_config:\n  external: true\n");
        assert!(!fx.veto_clear_for(&sysprobe, SYSTEM_PROBE_EXTERNAL_KEY));
    }

    /// Both ways of not setting it: written false, and absent so the schema default of
    /// false applies. An install that never heard of the key must not be vetoed.
    #[test]
    fn veto_is_clear_when_its_key_is_false_or_absent() {
        for body in [
            "system_probe_config:\n  external: false\n",
            "# nothing set\n",
        ] {
            let fx = Gate::new();
            let sysprobe = fx.sysprobe(body);
            assert!(
                fx.veto_clear_for(&sysprobe, SYSTEM_PROBE_EXTERNAL_KEY),
                "vetoed on {body:?}"
            );
        }
    }

    /// An unknown key resolves false, so it cannot veto. That is the safe direction: a
    /// key the daemon does not understand must not be what stops a workload running.
    #[test]
    fn unknown_veto_key_leaves_the_veto_clear() {
        let fx = Gate::new();
        let sysprobe = fx.sysprobe("not_a_gate:\n  enabled: true\n");
        assert!(fx.veto_clear_for(&sysprobe, "not_a_gate.enabled"));
    }

    /// `external` leaves every key it sits beside alone, the derived one included, because
    /// `load()` never folds it into `system_probe_config.enabled`. Reading it here instead
    /// of through the veto would close process-agent's gate too, and process-agent has to
    /// keep running against an externally managed system-probe. That is also why the veto
    /// has to be per entry rather than per key.
    #[test]
    fn external_system_probe_leaves_the_keys_beside_it_open() {
        let fx = Gate::new();
        let sysprobe = fx
            .sysprobe("system_probe_config:\n  external: true\nnetwork_config:\n  enabled: true\n");
        fx.assert_key(&sysprobe, SYSTEM_PROBE_CONFIG_KEY, true);
        fx.assert_key(&sysprobe, NETWORK_CONFIG_KEY, true);
    }

    /// The veto resolves `external` through the same source ladder as every other key, so
    /// an env-only external system-probe is vetoed with nothing in the file.
    #[test]
    fn env_external_system_probe_fires_the_veto() {
        let fx = Gate::new();
        let sysprobe = fx.sysprobe("network_config:\n  enabled: true\n");
        fx.env("DD_SYSTEM_PROBE_EXTERNAL", "true");
        assert!(!fx.veto_clear_for(&sysprobe, SYSTEM_PROBE_EXTERNAL_KEY));
    }

    #[test]
    fn summary_lists_every_path_and_key() {
        assert_eq!(
            condition_config_summary(&[
                ConditionConfigFile {
                    path: "/etc/datadog-agent/datadog.yaml".into(),
                    keys: vec![
                        LEGACY_PROCESS_ENABLED_KEY.into(),
                        PROCESS_COLLECTION_KEY.into()
                    ],
                },
                ConditionConfigFile {
                    path: "/etc/datadog-agent/system-probe.yaml".into(),
                    keys: vec![NETWORK_CONFIG_KEY.into()],
                },
            ]),
            "/etc/datadog-agent/datadog.yaml:process_config.enabled, \
             /etc/datadog-agent/datadog.yaml:process_config.process_collection.enabled, \
             /etc/datadog-agent/system-probe.yaml:network_config.enabled"
        );
    }

    // --------------------------------------------------------------- YAML semantics

    #[test]
    fn yaml_scalar_spelling_decides_the_gate() {
        // Plain scalars resolve like Go yaml.v2, quoted ones go through ParseBool only.
        for (value, expected) in [
            ("true", true),
            ("yes", true),
            ("on", true),
            ("!!bool yes", true),
            ("!!str yes", false),
            ("\"yes\"", false),
            ("1.0", true),
            (".inf", true),
            ("18446744073709551615", true),
            ("0x1", true),
            ("\"1.0\"", false),
            ("\"0x1\"", false),
            ("not-a-bool", false),
            ("[]", false),
        ] {
            let fx = Gate::new();
            let agent = fx.agent(&format!(
                "process_config:\n  process_discovery:\n    enabled: {value}\n"
            ));
            fx.assert_key(&agent, PROCESS_DISCOVERY_KEY, expected);
        }
    }

    #[test]
    fn flattened_and_mixed_case_keys_enable_gate() {
        for body in [
            "process_config.process_collection.enabled: true\n",
            "process_config:\n  Process_Collection:\n    enabled: true\n",
            "process_config:\n  process_collection.enabled: true\n",
            "process_config.process_collection:\n  enabled: true\n",
        ] {
            let fx = Gate::new();
            let agent = fx.agent(body);
            fx.assert_key(&agent, PROCESS_COLLECTION_KEY, true);
        }
    }

    #[test]
    fn duplicate_key_last_value_wins() {
        let fx = Gate::new();
        let agent = fx.agent(
            "process_config:\n  process_collection:\n    enabled: false\nprocess_config:\n  process_collection:\n    enabled: true\n",
        );
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, true);
    }

    #[test]
    fn multi_document_yaml_uses_first_document() {
        let fx = Gate::new();
        let agent = fx.agent(
            "process_config:\n  process_collection:\n    enabled: true\n---\nprocess_config:\n  process_collection:\n    enabled: false\n",
        );
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, true);
    }

    #[test]
    fn invalid_yaml_falls_back_to_env_and_defaults() {
        let fx = Gate::new();
        let agent = fx.agent("{\n");
        fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, true);
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, false);

        fx.env("DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED", "true");
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, true);
    }

    // ------------------------------------------------- deprecated process_config.enabled

    /// `loadProcessTransforms` normalization, from YAML and from env.
    #[test]
    fn legacy_process_enabled_normalizes_collection_keys() {
        // (value, process collection, container collection)
        let cases = [
            ("true", true, false),
            ("false", false, true),
            ("disabled", false, false),
            ("1", true, false),
            ("0", false, true),
            // GetString("-0x1") is "-1", which ParseBool rejects, so containers-only.
            ("-0x1", false, true),
        ];

        for (value, process, container) in cases {
            let fx = Gate::new();
            let agent = fx.agent(&format!(
                "process_config:\n  enabled: {value}\n  process_discovery:\n    enabled: false\n"
            ));
            fx.assert_key(&agent, PROCESS_COLLECTION_KEY, process);
            fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, container);
            // The deprecated key itself is rewritten to the process-collection value.
            fx.assert_key(&agent, LEGACY_PROCESS_ENABLED_KEY, process);
        }

        for (value, process, container) in cases {
            let fx = Gate::new();
            let agent = fx.agent("process_config:\n  process_discovery:\n    enabled: false\n");
            fx.env("DD_PROCESS_CONFIG_ENABLED", value);
            fx.assert_key(&agent, PROCESS_COLLECTION_KEY, process);
            fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, container);
            fx.assert_key(&agent, LEGACY_PROCESS_ENABLED_KEY, process);
        }
    }

    /// Whitespace is not trimmed, so a padded value is neither `disabled` nor a bool,
    /// which lands on containers-only.
    #[test]
    fn legacy_process_enabled_yaml_does_not_trim_whitespace() {
        let fx = Gate::new();
        let agent = fx.agent(
            "process_config:\n  enabled: \" disabled \"\n  process_discovery:\n    enabled: false\n",
        );
        fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, true);
    }

    #[test]
    fn legacy_process_enabled_env_does_not_trim_whitespace() {
        let fx = Gate::new();
        let agent = fx.agent("process_config:\n  process_discovery:\n    enabled: false\n");
        fx.env("DD_PROCESS_CONFIG_ENABLED", " disabled ");
        fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, true);
    }

    /// The transform keys off `IsConfigured`, so a sequence or mapping runs it too, and
    /// reaches it through `GetString` as "", which is neither `disabled` nor a bool. The
    /// infrastructure mode is set so that skipping the transform would be visible: it
    /// would leave process collection unconfigured for `end_user_device` to enable.
    #[test]
    fn legacy_process_enabled_non_scalar_runs_the_transform() {
        for value in ["[1, 2]", "{a: b}"] {
            let fx = Gate::new();
            let agent = fx.agent(&format!(
                "infrastructure_mode: end_user_device\nprocess_config:\n  enabled: {value}\n  process_discovery:\n    enabled: false\n"
            ));
            fx.assert_key(&agent, PROCESS_COLLECTION_KEY, false);
            fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, true);
            fx.assert_key(&agent, LEGACY_PROCESS_ENABLED_KEY, false);
        }
    }

    /// Mirrors `TestProcConfigEnabledTransformPrecedence` in pkg/config/setup/process_test.go.
    #[test]
    fn explicit_collection_keys_win_over_legacy_process_enabled() {
        // (legacy, process collection env, container collection env, expected p/c/legacy)
        for (legacy, process_env, container_env, expected) in [
            ("false", None, Some("false"), (false, false, false)),
            ("true", Some("false"), None, (false, false, false)),
            ("disabled", Some("true"), Some("true"), (true, true, true)),
            // The deprecated key still fills a collection key the user left unset.
            ("false", Some("true"), None, (true, true, true)),
        ] {
            let fx = Gate::new();
            let agent = fx.agent("# api_key: placeholder\n");
            fx.env("DD_PROCESS_CONFIG_ENABLED", legacy);
            if let Some(value) = process_env {
                fx.env("DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED", value);
            }
            if let Some(value) = container_env {
                fx.env("DD_PROCESS_CONFIG_CONTAINER_COLLECTION_ENABLED", value);
            }

            let (process, container, normalized) = expected;
            fx.assert_key(&agent, PROCESS_COLLECTION_KEY, process);
            fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, container);
            fx.assert_key(&agent, LEGACY_PROCESS_ENABLED_KEY, normalized);
        }
    }

    #[test]
    fn explicit_yaml_collection_keys_win_over_legacy_process_enabled() {
        let fx = Gate::new();
        let agent = fx.agent(&process_gates_off_with_legacy("1"));
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, false);
        fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, false);
        assert!(
            !fx.process_gate(&agent),
            "explicit collection/discovery false must win over process_config.enabled"
        );
    }

    // ------------------------------------------------------------ infrastructure_mode

    #[test]
    fn end_user_device_enables_process_collection_when_unset() {
        for source in ["yaml", "env"] {
            let fx = Gate::new();
            let agent = match source {
                "yaml" => fx.agent(
                    "infrastructure_mode: end_user_device\nprocess_config:\n  container_collection:\n    enabled: false\n  process_discovery:\n    enabled: false\n",
                ),
                _ => {
                    let agent = fx.agent("# api_key: placeholder\n");
                    fx.env("DD_INFRASTRUCTURE_MODE", "end_user_device");
                    fx.env("DD_PROCESS_CONFIG_CONTAINER_COLLECTION_ENABLED", "false");
                    fx.env("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", "false");
                    agent
                }
            };
            fx.assert_key(&agent, PROCESS_COLLECTION_KEY, true);
        }
    }

    #[test]
    fn explicit_process_collection_wins_over_end_user_device() {
        let fx = Gate::new();
        let agent = fx.agent(&format!(
            "infrastructure_mode: end_user_device\n{ALL_PROCESS_GATES_OFF}"
        ));
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, false);
    }

    #[test]
    fn legacy_transform_overrides_end_user_device() {
        let fx = Gate::new();
        let agent = fx.agent(
            "infrastructure_mode: end_user_device\nprocess_config:\n  enabled: disabled\n  process_discovery:\n    enabled: false\n",
        );
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, false);
    }

    /// `applyInfrastructureModeOverrides` runs before the fleet merge, so a fleet-only
    /// mode never enables process collection.
    #[test]
    fn fleet_end_user_device_does_not_enable_process_collection() {
        let fx = Gate::new();
        fx.fleet(
            AGENT_POLICY,
            "infrastructure_mode: end_user_device\nprocess_config:\n  container_collection:\n    enabled: false\n  process_discovery:\n    enabled: false\n",
        );
        let agent = fx.agent(
            "process_config:\n  container_collection:\n    enabled: false\n  process_discovery:\n    enabled: false\n",
        );
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, false);
        assert!(!fx.process_gate(&agent));
    }

    // ------------------------------------------------------------------ env bindings

    #[test]
    fn env_can_flip_defaults_either_way() {
        let fx = Gate::new();
        let agent = fx.agent("# api_key: placeholder\n");
        fx.env("DD_PROCESS_CONFIG_CONTAINER_COLLECTION_ENABLED", "false");
        fx.env("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", "false");
        assert!(!fx.process_gate(&agent));

        fx.env("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", "true");
        assert!(fx.process_gate(&agent));
    }

    #[test]
    fn env_values_go_through_parse_bool_only() {
        for (value, expected) in [
            ("true", true),
            ("1", true),
            ("yes", false),
            (" true ", false),
        ] {
            let fx = Gate::new();
            let agent = fx.agent(ALL_PROCESS_GATES_OFF);
            fx.env("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", value);
            fx.assert_key(&agent, PROCESS_DISCOVERY_KEY, expected);
        }
    }

    #[test]
    fn empty_env_value_counts_as_unset() {
        // Matches `os.LookupEnv(..); ok && value != ""` in nodetreemodel.
        let fx = Gate::new();
        let agent = fx.agent("process_config:\n  enabled: disabled\n");
        fx.env("DD_PROCESS_CONFIG_ENABLED", "");
        fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, false);

        fx.env("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", "");
        assert_eq!(env_bool_for_key(PROCESS_DISCOVERY_KEY), None);
        assert!(!env_configured_for_key(PROCESS_DISCOVERY_KEY));
    }

    #[test]
    fn empty_env_value_falls_through_to_next_bound_var() {
        let fx = Gate::new();
        fx.env("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", "");
        fx.env("DD_PROCESS_CONFIG_DISCOVERY_ENABLED", "true");
        assert_eq!(env_bool_for_key(PROCESS_DISCOVERY_KEY), Some(true));
        assert!(env_configured_for_key(PROCESS_DISCOVERY_KEY));
    }

    #[test]
    fn empty_env_value_falls_through_for_the_legacy_transform() {
        let fx = Gate::new();
        let agent = fx.agent("process_config:\n  enabled: false\n");
        fx.env("DD_PROCESS_CONFIG_ENABLED", "");
        fx.env("DD_PROCESS_AGENT_ENABLED", "disabled");
        fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, false);
    }

    // ------------------------------------------- Agent service environment (Windows SCM)

    #[test]
    fn service_env_is_used_when_process_env_is_unset() {
        let fx = Gate::new();
        let agent = fx.agent("# api_key: placeholder\n");
        fx.service_env(&[
            ("DD_PROCESS_CONFIG_CONTAINER_COLLECTION_ENABLED", "false"),
            ("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", "false"),
        ]);
        assert!(!fx.process_gate(&agent));
    }

    #[test]
    fn service_env_wins_over_process_env() {
        let fx = Gate::new();
        fx.service_env(&[("DD_PROCESS_CONFIG_CONTAINER_COLLECTION_ENABLED", "false")]);
        fx.env("DD_PROCESS_CONFIG_CONTAINER_COLLECTION_ENABLED", "true");
        assert_eq!(env_bool_for_key(CONTAINER_COLLECTION_KEY), Some(false));
    }

    #[test]
    fn service_env_is_matched_case_insensitively_and_ignores_empty() {
        let fx = Gate::new();
        fx.service_env(&[
            ("dd_process_config_container_collection_enabled", "false"),
            ("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", ""),
        ]);
        assert_eq!(env_bool_for_key(CONTAINER_COLLECTION_KEY), Some(false));
        assert_eq!(env_bool_for_key(PROCESS_DISCOVERY_KEY), None);
    }

    /// The SCM merges the service block over the inherited environment, so clearing a
    /// machine-level `DD_*` there leaves the Agent with an empty value, which its env
    /// layer skips. procmgr must not reach past the cleared entry to the machine value.
    #[test]
    fn empty_service_env_shadows_the_process_env() {
        let fx = Gate::new();
        fx.service_env(&[("DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED", "")]);
        fx.env("DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED", "true");
        assert_eq!(env_bool_for_key(PROCESS_COLLECTION_KEY), None);

        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, false);
    }

    #[test]
    fn service_env_drives_the_legacy_transform() {
        let fx = Gate::new();
        let agent = fx.agent("# api_key: placeholder\n");
        fx.service_env(&[
            ("DD_PROCESS_CONFIG_ENABLED", "disabled"),
            ("DD_PROCESS_CONFIG_CONTAINER_COLLECTION_ENABLED", "false"),
            ("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", "false"),
        ]);
        assert!(!fx.process_gate(&agent));
    }

    #[test]
    fn service_env_can_name_the_fleet_policies_dir() {
        let fx = Gate::new();
        let dir = fx.policy_dir(
            "fleet",
            AGENT_POLICY,
            "process_config:\n  process_collection:\n    enabled: true\n",
        );
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        fx.service_env(&[("DD_FLEET_POLICIES_DIR", &dir)]);
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, true);
    }

    #[test]
    fn service_env_values_are_not_trimmed() {
        let fx = Gate::new();
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        fx.service_env(&[("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", " true ")]);
        assert!(!fx.process_gate(&agent));
    }

    // -------------------------------------------------------------------- fleet policy

    #[test]
    fn fleet_policy_overrides_file_and_env() {
        let fx = Gate::new();
        fx.fleet(
            AGENT_POLICY,
            "process_config:\n  process_discovery:\n    enabled: true\n",
        );
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        fx.env("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", "false");
        fx.assert_key(&agent, PROCESS_DISCOVERY_KEY, true);
    }

    #[test]
    fn fleet_policy_can_disable_a_default_enabled_key() {
        let fx = Gate::new();
        fx.fleet(
            AGENT_POLICY,
            "process_config:\n  container_collection:\n    enabled: false\n  process_discovery:\n    enabled: false\n",
        );
        let agent = fx.agent("# api_key: placeholder\n");
        assert!(!fx.process_gate(&agent));
    }

    #[test]
    fn fleet_policy_applies_when_the_local_file_is_missing() {
        for (policy, key) in [
            ("network_config:\n  enabled: true\n", NETWORK_CONFIG_KEY),
            (
                "system_probe_config:\n  enabled: true\n",
                SYSTEM_PROBE_CONFIG_KEY,
            ),
        ] {
            let fx = Gate::new();
            fx.fleet(SYSPROBE_POLICY, policy);
            let sysprobe = fx.missing(SYSPROBE_POLICY);
            fx.assert_key(&sysprobe, key, true);
        }
    }

    #[test]
    fn fleet_policies_dir_can_come_from_datadog_yaml() {
        let fx = Gate::new();
        let dir = fx.policy_dir(
            "fleet",
            AGENT_POLICY,
            "process_config:\n  process_collection:\n    enabled: true\n",
        );
        let agent = fx.agent(&format!(
            "fleet_policies_dir: {dir}\n{ALL_PROCESS_GATES_OFF}"
        ));
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, true);
    }

    #[test]
    fn empty_fleet_policies_dir_in_yaml_disables_fleet_policies() {
        let fx = Gate::new();
        let agent = fx.agent("fleet_policies_dir: \"\"\n");
        let mut yaml = YamlCache::default();
        assert_eq!(yaml.fleet_policies_dir(&agent), None);
    }

    #[test]
    fn fleet_policies_dir_can_come_from_system_probe_yaml() {
        let fx = Gate::new();
        let dir = fx.policy_dir(
            "fleet",
            SYSPROBE_POLICY,
            "network_config:\n  enabled: true\n",
        );
        let sysprobe = fx.sysprobe(&format!(
            "fleet_policies_dir: {dir}\nnetwork_config:\n  enabled: false\n"
        ));
        fx.assert_key(&sysprobe, NETWORK_CONFIG_KEY, true);
    }

    /// `applyFleetPolicy` reads `fleet_policies_dir` from the config object being
    /// loaded, so a system-probe gate ignores the sibling `datadog.yaml` value.
    #[test]
    fn system_probe_gate_ignores_fleet_policies_dir_from_datadog_yaml() {
        let fx = Gate::new();
        let sysprobe_dir = fx.policy_dir(
            "fleet",
            SYSPROBE_POLICY,
            "network_config:\n  enabled: true\n",
        );
        let agent_dir = fx.policy_dir(
            "other-fleet",
            SYSPROBE_POLICY,
            "network_config:\n  enabled: false\n",
        );
        fx.agent(&format!("fleet_policies_dir: {agent_dir}\n"));
        let sysprobe = fx.sysprobe(&format!(
            "fleet_policies_dir: {sysprobe_dir}\nnetwork_config:\n  enabled: false\n"
        ));
        fx.assert_key(&sysprobe, NETWORK_CONFIG_KEY, true);
    }

    /// Without the Windows registry fallback there is no other source for the directory.
    #[test]
    #[cfg(not(windows))]
    fn system_probe_gate_without_its_own_fleet_dir_has_no_policy() {
        let fx = Gate::new();
        let dir = fx.policy_dir(
            "fleet",
            SYSPROBE_POLICY,
            "network_config:\n  enabled: true\n",
        );
        fx.agent(&format!("fleet_policies_dir: {dir}\n"));
        let sysprobe = fx.sysprobe("network_config:\n  enabled: false\n");
        fx.assert_key(&sysprobe, NETWORK_CONFIG_KEY, false);
    }

    /// The transform runs before `MergeFleetPolicy`, so fleet cannot rewrite collection
    /// keys, and cannot restore a deprecated key the transform already normalized.
    #[test]
    fn fleet_legacy_process_enabled_does_not_run_the_transform() {
        let fx = Gate::new();
        fx.fleet(AGENT_POLICY, "process_config:\n  enabled: true\n");
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, false);
        fx.assert_key(&agent, CONTAINER_COLLECTION_KEY, false);
        // The deprecated key itself still honors fleet policy.
        fx.assert_key(&agent, LEGACY_PROCESS_ENABLED_KEY, true);
    }

    /// Once the transform normalizes the deprecated key, fleet policy cannot restore it:
    /// the transform writes at `SourceAgentRuntime`.
    #[test]
    fn fleet_cannot_restore_a_normalized_legacy_process_enabled() {
        let fx = Gate::new();
        fx.fleet(AGENT_POLICY, "process_config:\n  enabled: true\n");
        let agent = fx.agent(&process_gates_off_with_legacy("true"));
        fx.assert_key(&agent, LEGACY_PROCESS_ENABLED_KEY, false);
        assert!(!fx.process_gate(&agent));
    }

    /// Env still drives the transform, and the value it writes outranks fleet policy.
    #[test]
    fn env_legacy_transform_outranks_fleet_policy() {
        let fx = Gate::new();
        fx.fleet(AGENT_POLICY, "process_config:\n  enabled: true\n");
        let agent = fx.agent("process_config:\n  process_discovery:\n    enabled: false\n");
        fx.env("DD_PROCESS_CONFIG_ENABLED", "false");
        fx.assert_key(&agent, PROCESS_COLLECTION_KEY, false);
    }

    // ------------------------------------------------ derived system_probe_config.enabled

    #[test]
    fn system_probe_gate_needs_a_module_or_fleet_policy() {
        let fx = Gate::new();
        // The Linux schema default would otherwise enable discovery with no YAML at all.
        fx.env("DD_DISCOVERY_ENABLED", "false");
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe = fx.missing(SYSPROBE_POLICY);
        assert!(!fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    #[test]
    fn local_network_config_enables_system_probe_gate() {
        let fx = Gate::new();
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe = fx.sysprobe("network_config:\n  enabled: true\n");
        assert!(fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    #[test]
    fn env_network_config_enables_system_probe_gate_without_a_local_file() {
        let fx = Gate::new();
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe = fx.missing(SYSPROBE_POLICY);
        fx.env("DD_SYSTEM_PROBE_NETWORK_ENABLED", "true");
        assert!(fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    #[test]
    fn single_knob_modules_enable_system_probe_gate() {
        for body in [
            "system_probe_config:\n  enable_tcp_queue_length: true\n",
            // A module beats an explicit `system_probe_config.enabled: false`, because the
            // runtime value is derived from the enabled module set.
            "system_probe_config:\n  enabled: false\n  enable_oom_kill: true\n",
            "system_probe_config:\n  process_config:\n    enabled: true\n",
            "ebpf_check:\n  enabled: true\n",
            "ping:\n  enabled: true\n",
            "traceroute:\n  enabled: true\n",
            "privileged_logs:\n  enabled: true\n",
            "noisy_neighbor:\n  enabled: true\n",
            "windows_crash_detection:\n  enabled: true\n",
            "packet_capture:\n  enabled: true\n",
            "oom_kill:\n  enabled: true\n",
            "gpu_monitoring:\n  enabled: true\n",
            "dynamic_instrumentation:\n  enabled: true\n",
            "runtime_security_config:\n  enabled: true\n",
            "runtime_security_config:\n  fim_enabled: true\n",
            "compliance_config:\n  database_benchmarks:\n    enabled: true\n",
        ] {
            let fx = Gate::new();
            let agent = fx.agent(ALL_PROCESS_GATES_OFF);
            let sysprobe = fx.sysprobe(&format!("discovery:\n  enabled: false\n{body}"));
            assert!(
                fx.process_and_sysprobe_gate(&agent, &sysprobe),
                "expected system-probe gate open for:\n{body}"
            );
        }
    }

    /// `adjust_oom_kill.go`: `enable_oom_kill` wins over `oom_kill.enabled` once configured.
    #[test]
    fn legacy_oom_kill_key_decides_when_configured() {
        const LEGACY_ENV: &str = "DD_SYSTEM_PROBE_CONFIG_ENABLE_OOM_KILL";
        for (body, env, expected) in [
            (
                "oom_kill:\n  enabled: true\nsystem_probe_config:\n  enable_oom_kill: false\n",
                None,
                false,
            ),
            (
                "oom_kill:\n  enabled: false\nsystem_probe_config:\n  enable_oom_kill: true\n",
                None,
                true,
            ),
            (
                "oom_kill:\n  enabled: true\nsystem_probe_config:\n  enable_oom_kill:\n",
                None,
                true,
            ),
            (
                "oom_kill:\n  enabled: true\n",
                Some((LEGACY_ENV, "false")),
                false,
            ),
            (
                "system_probe_config:\n  enable_oom_kill: false\n",
                Some(("DD_OOM_KILL_ENABLED", "true")),
                false,
            ),
            (
                "oom_kill:\n  enabled: false\n",
                Some((LEGACY_ENV, "true")),
                true,
            ),
            ("oom_kill:\n  enabled: true\n", Some((LEGACY_ENV, "")), true),
        ] {
            let fx = Gate::new();
            let agent = fx.agent(ALL_PROCESS_GATES_OFF);
            let sysprobe = fx.sysprobe(&format!("discovery:\n  enabled: false\n{body}"));
            if let Some((name, value)) = env {
                fx.env(name, value);
            }
            assert_eq!(
                fx.process_and_sysprobe_gate(&agent, &sysprobe),
                expected,
                "legacy OOM key for:\n{body}\nenv: {env:?}"
            );
        }
    }

    /// A fleet `oom_kill.enabled` does not override a local legacy key.
    #[test]
    fn fleet_oom_kill_does_not_beat_local_legacy_key() {
        let fx = Gate::new();
        fx.fleet(SYSPROBE_POLICY, "oom_kill:\n  enabled: true\n");
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe = fx.sysprobe(
            "discovery:\n  enabled: false\nsystem_probe_config:\n  enable_oom_kill: false\n",
        );
        assert!(!fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    /// A fleet legacy `enable_oom_kill: false` closes the gate over a local `oom_kill.enabled`.
    #[test]
    fn fleet_legacy_oom_kill_key_decides_over_local_module_key() {
        let fx = Gate::new();
        fx.fleet(
            SYSPROBE_POLICY,
            "system_probe_config:\n  enable_oom_kill: false\n",
        );
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe = fx.sysprobe("discovery:\n  enabled: false\noom_kill:\n  enabled: true\n");
        assert!(!fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    #[test]
    fn env_module_setting_enables_system_probe_gate() {
        for var in ["DD_OOM_KILL_ENABLED", "DD_PACKET_CAPTURE_ENABLED"] {
            let fx = Gate::new();
            let agent = fx.agent(ALL_PROCESS_GATES_OFF);
            let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
            fx.env(var, "true");
            assert!(fx.process_and_sysprobe_gate(&agent, &sysprobe), "{var}");
        }
    }

    /// `adjust.go`: `system_probe_config.enabled: true` with no NPM or USM setting
    /// enables NPM for back-compat.
    #[test]
    fn system_probe_enabled_back_compat_enables_npm() {
        for (body, expected) in [
            ("system_probe_config:\n  enabled: true\n", true),
            (
                "system_probe_config:\n  enabled: true\nservice_monitoring_config:\n  enabled: false\n",
                true,
            ),
            // A valueless key is not configured, so back-compat still applies.
            (
                "system_probe_config:\n  enabled: true\nnetwork_config:\n  enabled:\nservice_monitoring_config:\n  enabled: false\n",
                true,
            ),
            // An explicit NPM value opts out of back-compat.
            (
                "system_probe_config:\n  enabled: true\nnetwork_config:\n  enabled: false\n",
                false,
            ),
        ] {
            let fx = Gate::new();
            let agent = fx.agent(ALL_PROCESS_GATES_OFF);
            let sysprobe = fx.sysprobe(&format!("discovery:\n  enabled: false\n{body}"));
            assert_eq!(
                fx.process_and_sysprobe_gate(&agent, &sysprobe),
                expected,
                "back-compat for:\n{body}"
            );
        }
    }

    #[test]
    fn env_npm_disable_blocks_back_compat() {
        let fx = Gate::new();
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe =
            fx.sysprobe("system_probe_config:\n  enabled: true\ndiscovery:\n  enabled: false\n");
        fx.env("DD_SYSTEM_PROBE_NETWORK_ENABLED", "false");
        assert!(!fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    #[test]
    fn fleet_npm_disable_blocks_back_compat() {
        let fx = Gate::new();
        fx.fleet(SYSPROBE_POLICY, "network_config:\n  enabled: false\n");
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe =
            fx.sysprobe("system_probe_config:\n  enabled: true\ndiscovery:\n  enabled: false\n");
        assert!(!fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    /// Env beats the local `service_monitoring_config.enabled: false`.
    #[test]
    fn env_usm_enables_system_probe_gate() {
        let fx = Gate::new();
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe = fx.sysprobe("service_monitoring_config:\n  enabled: false\n");
        fx.env("DD_SYSTEM_PROBE_SERVICE_MONITORING_ENABLED", "true");
        assert!(fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    /// adjust_npm.go: the sk tracer clears USM, so with nothing else on the gate closes.
    #[test]
    fn sk_tracer_clears_usm_for_the_system_probe_gate() {
        let fx = Gate::new();
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe = fx.sysprobe(
            "service_monitoring_config:\n  enabled: true\nnetwork_config:\n  enable_sk_tracer: true\ndiscovery:\n  enabled: false\n",
        );
        assert!(!fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    /// The sk tracer needs CO-RE and ring buffers, so disabling CO-RE keeps USM on.
    #[test]
    fn sk_tracer_without_co_re_keeps_usm() {
        let fx = Gate::new();
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe = fx.sysprobe(
            "service_monitoring_config:\n  enabled: true\nnetwork_config:\n  enable_sk_tracer: true\n",
        );
        fx.env("DD_ENABLE_CO_RE", "false");
        assert!(fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    #[test]
    fn fleet_policy_beats_env_for_a_module_toggle() {
        let fx = Gate::new();
        fx.fleet(
            SYSPROBE_POLICY,
            "service_monitoring_config:\n  enabled: false\n",
        );
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
        fx.env("DD_SYSTEM_PROBE_SERVICE_MONITORING_ENABLED", "true");
        assert!(!fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    /// adjust_discovery.go: full USM, the sk tracer, and ebpfless each make the discovery
    /// service map redundant.
    #[test]
    fn discovery_service_map_is_dropped_when_redundant() {
        for body in [
            "service_monitoring_config:\n  enabled: false\nnetwork_config:\n  enable_ebpfless: true\n",
            "service_monitoring_config:\n  enabled: false\nnetwork_config:\n  enable_sk_tracer: true\n",
        ] {
            let fx = Gate::new();
            let agent = fx.agent(ALL_PROCESS_GATES_OFF);
            let sysprobe = fx.sysprobe(&format!(
                "discovery:\n  enabled: false\n  service_map:\n    enabled: true\n{body}"
            ));
            assert!(
                !fx.process_and_sysprobe_gate(&agent, &sysprobe),
                "expected service map to be dropped for:\n{body}"
            );
        }
    }

    #[test]
    fn malformed_module_value_does_not_block_derivation() {
        let fx = Gate::new();
        let sysprobe = fx.sysprobe(
            "network_config:\n  enabled: []\nservice_monitoring_config:\n  enabled: true\n",
        );
        fx.assert_key(&sysprobe, SYSTEM_PROBE_CONFIG_KEY, true);
    }

    // ------------------------------------------------------- platform-specific modules

    /// `discovery.enabled` defaults on for Linux outside Fargate and off elsewhere.
    #[test]
    fn discovery_platform_default_decides_an_empty_system_probe_config() {
        for os in EVERY_OS {
            let fx = Gate::on(os);
            let agent = fx.agent(ALL_PROCESS_GATES_OFF);
            let sysprobe = fx.sysprobe("# empty\n");
            assert_eq!(
                fx.process_and_sysprobe_gate(&agent, &sysprobe),
                os == HostOs::Linux
            );
        }

        for (name, value) in [
            ("ECS_FARGATE", "true"),
            ("AWS_EXECUTION_ENV", "AWS_ECS_FARGATE"),
        ] {
            let fx = Gate::on(HostOs::Linux);
            let agent = fx.agent(ALL_PROCESS_GATES_OFF);
            let sysprobe = fx.sysprobe("# empty\n");
            fx.env(name, value);
            assert!(
                !fx.process_and_sysprobe_gate(&agent, &sysprobe),
                "Fargate ({name}) must not inherit the Linux discovery default"
            );
        }
    }

    #[test]
    fn explicit_discovery_disable_beats_the_linux_default() {
        for body in ["discovery:\n  enabled: false\n", "# empty\n"] {
            let fx = Gate::on(HostOs::Linux);
            let agent = fx.agent(ALL_PROCESS_GATES_OFF);
            let sysprobe = fx.sysprobe(body);
            if body.starts_with('#') {
                fx.env("DD_DISCOVERY_ENABLED", "false");
            }
            assert!(!fx.process_and_sysprobe_gate(&agent, &sysprobe));
        }
    }

    /// `logon_duration` and `notable_events` are macOS-only modules read from the core
    /// `datadog.yaml`, `software_inventory` is Windows and macOS only, and VDI is
    /// Windows only.
    #[test]
    fn core_agent_modules_follow_the_go_os_gates() {
        for (body, enabled_on) in [
            ("notable_events:\n  enabled: true\n", &[HostOs::MacOs][..]),
            ("logon_duration:\n  enabled: true\n", &[HostOs::MacOs][..]),
            (
                "software_inventory:\n  enabled: true\n",
                &[HostOs::MacOs, HostOs::Windows][..],
            ),
            ("vdi:\n  enabled: true\n", &[HostOs::Windows][..]),
        ] {
            for os in EVERY_OS {
                let fx = Gate::on(os);
                let agent = fx.agent(&format!("{ALL_PROCESS_GATES_OFF}{body}"));
                let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
                assert_eq!(
                    fx.process_and_sysprobe_gate(&agent, &sysprobe),
                    enabled_on.contains(&os),
                    "os={os:?} for:\n{body}"
                );
            }
        }
    }

    #[test]
    fn macos_core_agent_modules_are_ignored_in_system_probe_yaml() {
        let fx = Gate::on(HostOs::MacOs);
        let agent = fx.agent(ALL_PROCESS_GATES_OFF);
        let sysprobe =
            fx.sysprobe("discovery:\n  enabled: false\nlogon_duration:\n  enabled: true\n");
        assert!(!fx.process_and_sysprobe_gate(&agent, &sysprobe));
    }

    /// `applyInfrastructureModeOverrides` runs before the fleet merge and is not re-run,
    /// so the settings it enabled survive a fleet `infrastructure_mode` change, while a
    /// fleet value for one of those settings still wins.
    #[test]
    fn end_user_device_module_defaults_survive_a_fleet_mode_change() {
        for os in EVERY_OS {
            let fx = Gate::on(os);
            fx.fleet(AGENT_POLICY, "infrastructure_mode: full\n");
            let agent = fx.agent(&format!(
                "infrastructure_mode: end_user_device\n{ALL_PROCESS_GATES_OFF}"
            ));
            let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
            assert_eq!(
                fx.process_and_sysprobe_gate(&agent, &sysprobe),
                matches!(os, HostOs::MacOs | HostOs::Windows),
                "os={os:?}"
            );
        }

        for (os, expected) in [
            // macOS keeps the gate open through notable_events.
            (HostOs::MacOs, true),
            (HostOs::Windows, false),
            (HostOs::Linux, false),
        ] {
            let fx = Gate::on(os);
            fx.fleet(
                AGENT_POLICY,
                "infrastructure_mode: full\nsoftware_inventory:\n  enabled: false\n",
            );
            let agent = fx.agent(&format!(
                "infrastructure_mode: end_user_device\n{ALL_PROCESS_GATES_OFF}"
            ));
            let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
            assert_eq!(
                fx.process_and_sysprobe_gate(&agent, &sysprobe),
                expected,
                "os={os:?}"
            );
        }
    }

    /// config.go reads `infrastructure_mode` at runtime, so a fleet policy that moves the
    /// host out of end-user-device mode also drops the network tracer that mode implied.
    /// The settings the mode wrote at load time are unaffected, which is why this differs
    /// from [`end_user_device_module_defaults_survive_a_fleet_mode_change`].
    #[test]
    fn fleet_mode_change_drops_the_end_user_device_network_tracer() {
        let fx = Gate::on(HostOs::Linux);
        fx.fleet(AGENT_POLICY, "infrastructure_mode: full\n");
        fx.agent(&format!(
            "infrastructure_mode: end_user_device\n{ALL_PROCESS_GATES_OFF}"
        ));
        let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
        fx.assert_key(&sysprobe, SYSTEM_PROBE_CONFIG_KEY, false);
    }

    /// End-user-device mode enables NPM through the network tracer module.
    #[test]
    fn end_user_device_enables_system_probe_gate() {
        for os in EVERY_OS {
            let fx = Gate::on(os);
            let agent = fx.agent(&format!(
                "infrastructure_mode: end_user_device\n{ALL_PROCESS_GATES_OFF}"
            ));
            let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
            fx.assert_key(&sysprobe, SYSTEM_PROBE_CONFIG_KEY, true);
            assert!(fx.process_and_sysprobe_gate(&agent, &sysprobe));
        }
    }

    // --------------------------------------------- system-probe catalog entry keys

    /// The three keys the system-probe processes.d entry adds beyond the process-agent
    /// ones must resolve, not fall through to the unknown-key branch, which returns false
    /// and warns on every evaluation.
    #[test]
    fn system_probe_catalog_keys_resolve() {
        for (body, key, in_sysprobe) in [
            (
                "windows_crash_detection:\n  enabled: true\n",
                WINDOWS_CRASH_DETECTION_KEY,
                true,
            ),
            (
                "runtime_security_config:\n  enabled: true\n",
                RUNTIME_SECURITY_KEY,
                true,
            ),
            (
                "software_inventory:\n  enabled: true\n",
                SOFTWARE_INVENTORY_KEY,
                false,
            ),
            ("vdi:\n  enabled: true\n", VDI_ENABLED_KEY, false),
        ] {
            let fx = Gate::new();
            let path = if in_sysprobe {
                fx.sysprobe(body)
            } else {
                fx.agent(body)
            };
            fx.assert_key(&path, key, true);
        }
    }

    #[test]
    fn system_probe_catalog_keys_default_off() {
        let fx = Gate::new();
        let sysprobe = fx.sysprobe("# empty\n");
        let agent = fx.agent("# empty\n");
        fx.assert_key(&sysprobe, WINDOWS_CRASH_DETECTION_KEY, false);
        fx.assert_key(&sysprobe, RUNTIME_SECURITY_KEY, false);
        fx.assert_key(&agent, SOFTWARE_INVENTORY_KEY, false);
        fx.assert_key(&agent, VDI_ENABLED_KEY, false);
    }

    /// `software_inventory.enabled` is one of the settings
    /// `applyInfrastructureModeOverrides` turns on, so the key follows the mode when no
    /// source sets it, exactly as the derived key already does.
    #[test]
    fn end_user_device_enables_the_software_inventory_key() {
        // One fixture at a time: the env guard is not reentrant, and two live in the same
        // scope would deadlock rather than fail.
        for (body, expected) in [
            ("infrastructure_mode: end_user_device\n", true),
            (
                "infrastructure_mode: end_user_device\nsoftware_inventory:\n  enabled: false\n",
                false,
            ),
        ] {
            let fx = Gate::new();
            let agent = fx.agent(body);
            fx.assert_key(&agent, SOFTWARE_INVENTORY_KEY, expected);
        }
    }

    #[test]
    fn fleet_policy_drives_the_system_probe_catalog_keys() {
        let fx = Gate::new();
        fx.fleet(
            SYSPROBE_POLICY,
            "runtime_security_config:\n  enabled: true\n",
        );
        let sysprobe = fx.sysprobe("runtime_security_config:\n  enabled: false\n");
        fx.assert_key(&sysprobe, RUNTIME_SECURITY_KEY, true);
    }

    // -------------------------------------------------------- APM / trace-agent keys

    #[test]
    fn apm_enabled_defaults_on() {
        let fx = Gate::new();
        let agent = fx.agent("# empty\n");
        fx.assert_key(&agent, APM_ENABLED_KEY, true);
        fx.assert_key(&agent, APM_ERROR_TRACKING_STANDALONE_KEY, false);
    }

    #[test]
    fn apm_enabled_resolves_from_yaml() {
        let fx = Gate::new();
        let agent = fx.agent("apm_config:\n  enabled: false\n");
        fx.assert_key(&agent, APM_ENABLED_KEY, false);
    }

    #[test]
    fn apm_enabled_resolves_from_env() {
        let fx = Gate::new();
        let agent = fx.agent("apm_config:\n  enabled: true\n");
        fx.env("DD_APM_ENABLED", "false");
        fx.assert_key(&agent, APM_ENABLED_KEY, false);
    }

    #[test]
    fn apm_error_tracking_standalone_resolves_from_yaml() {
        let fx = Gate::new();
        let agent = fx.agent("apm_config:\n  error_tracking_standalone:\n    enabled: true\n");
        fx.assert_key(&agent, APM_ERROR_TRACKING_STANDALONE_KEY, true);
    }

    #[test]
    fn apm_error_tracking_standalone_resolves_from_env() {
        let fx = Gate::new();
        let agent = fx.agent("apm_config:\n  error_tracking_standalone:\n    enabled: false\n");
        fx.env("DD_APM_ERROR_TRACKING_STANDALONE_ENABLED", "true");
        fx.assert_key(&agent, APM_ERROR_TRACKING_STANDALONE_KEY, true);
    }

    #[test]
    fn fleet_policy_drives_apm_enabled() {
        let fx = Gate::new();
        fx.fleet(AGENT_POLICY, "apm_config:\n  enabled: false\n");
        let agent = fx.agent("apm_config:\n  enabled: true\n");
        fx.assert_key(&agent, APM_ENABLED_KEY, false);
    }

    // -------------------------------------------------------- Agent Data Plane keys

    #[test]
    fn data_plane_enabled_defaults_on() {
        let fx = Gate::new();
        let agent = fx.agent("# empty\n");
        fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, true);
    }

    #[test]
    fn data_plane_enabled_defaults_off_in_containers() {
        let fx = Gate::new();
        fx.env(CONTAINERIZED_ENV, "true");
        let agent = fx.agent("# empty\n");
        fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, false);
    }

    #[test]
    fn data_plane_enabled_defaults_on_in_supervised_containers() {
        let fx = Gate::new();
        fx.env(CONTAINERIZED_ENV, "true");
        fx.env(DATA_PLANE_SUPERVISED_ENV, "true");
        let agent = fx.agent("# empty\n");
        fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, true);
    }

    // Go compares the marker with "true" exactly.
    #[test]
    fn data_plane_supervised_marker_must_be_exactly_true() {
        for value in ["1", "TRUE", "false", ""] {
            let fx = Gate::new();
            fx.env(CONTAINERIZED_ENV, "true");
            fx.env(DATA_PLANE_SUPERVISED_ENV, value);
            let agent = fx.agent("# empty\n");
            fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, false);
        }
    }

    #[test]
    fn data_plane_enabled_explicit_false_wins_in_supervised_containers() {
        {
            let fx = Gate::new();
            fx.env(CONTAINERIZED_ENV, "true");
            fx.env(DATA_PLANE_SUPERVISED_ENV, "true");
            let agent = fx.agent("data_plane:\n  enabled: false\n");
            fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, false);
        }
        {
            let fx = Gate::new();
            fx.env(CONTAINERIZED_ENV, "true");
            fx.env(DATA_PLANE_SUPERVISED_ENV, "true");
            fx.env("DD_DATA_PLANE_ENABLED", "false");
            let agent = fx.agent("# empty\n");
            fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, false);
        }
    }

    #[test]
    fn fleet_policy_outranks_the_container_data_plane_default() {
        for enabled in [true, false] {
            let fx = Gate::new();
            fx.env(CONTAINERIZED_ENV, "true");
            // The marker gives the opposite default.
            fx.env(
                DATA_PLANE_SUPERVISED_ENV,
                if enabled { "false" } else { "true" },
            );
            fx.fleet(
                AGENT_POLICY,
                &format!("data_plane:\n  enabled: {enabled}\n"),
            );
            let agent = fx.agent("# empty\n");
            fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, enabled);
        }
    }

    // Go treats an empty DOCKER_DD_AGENT as not containerized.
    #[test]
    fn data_plane_enabled_defaults_on_with_an_empty_container_marker() {
        let fx = Gate::new();
        fx.env(CONTAINERIZED_ENV, "");
        let agent = fx.agent("# empty\n");
        fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, true);
    }

    #[test]
    fn data_plane_enabled_explicit_true_wins_in_containers() {
        let fx = Gate::new();
        fx.env(CONTAINERIZED_ENV, "true");
        let agent = fx.agent("data_plane:\n  enabled: true\n");
        fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, true);
    }

    #[test]
    fn data_plane_enabled_resolves_false_from_yaml() {
        let fx = Gate::new();
        let agent = fx.agent("data_plane:\n  enabled: false\n");
        fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, false);
    }

    #[test]
    fn data_plane_enabled_resolves_from_yaml() {
        let fx = Gate::new();
        let agent = fx.agent("data_plane:\n  enabled: true\n");
        fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, true);
    }

    #[test]
    fn data_plane_enabled_resolves_from_env() {
        let fx = Gate::new();
        let agent = fx.agent("data_plane:\n  enabled: false\n");
        fx.env("DD_DATA_PLANE_ENABLED", "true");
        fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, true);
    }

    #[test]
    fn fleet_policy_drives_data_plane_enabled() {
        let fx = Gate::new();
        fx.fleet(AGENT_POLICY, "data_plane:\n  enabled: true\n");
        let agent = fx.agent("data_plane:\n  enabled: false\n");
        fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, true);
    }

    #[test]
    fn agent_service_env_drives_data_plane_enabled() {
        let fx = Gate::new();
        let agent = fx.agent("# empty\n");
        fx.service_env(&[("DD_DATA_PLANE_ENABLED", "false")]);
        fx.assert_key(&agent, DATA_PLANE_ENABLED_KEY, false);
    }

    // -------------------------------- all-in-one compliance and OTel keys

    #[test]
    fn compliance_config_enabled_defaults_off() {
        let fx = Gate::new();
        let agent = fx.agent("# empty\n");
        fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, false);
    }

    #[test]
    fn compliance_config_enabled_resolves_from_yaml() {
        let fx = Gate::new();
        let agent = fx.agent("compliance_config:\n  enabled: true\n");
        fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
    }

    #[test]
    fn compliance_config_enabled_resolves_from_env() {
        let fx = Gate::new();
        let agent = fx.agent("compliance_config:\n  enabled: false\n");
        fx.env("DD_COMPLIANCE_CONFIG_ENABLED", "true");
        fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
    }

    #[test]
    fn compliance_config_enabled_resolves_from_security_agent_fleet_policy() {
        {
            let fx = Gate::new();
            let agent = fx.agent("compliance_config:\n  enabled: false\n");
            fx.fleet(AGENT_POLICY, "compliance_config:\n  enabled: false\n");
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: true\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
        }

        // security-agent.yaml is merged after datadog.yaml, so false there wins too.
        {
            let fx = Gate::new();
            let agent = fx.agent("compliance_config:\n  enabled: true\n");
            fx.fleet(AGENT_POLICY, "compliance_config:\n  enabled: true\n");
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, false);
        }
    }

    #[test]
    fn runtime_security_enabled_resolves_from_agent_yaml() {
        let fx = Gate::new();
        let agent = fx.agent("runtime_security_config:\n  enabled: true\n");
        fx.assert_key(&agent, RUNTIME_SECURITY_KEY, true);
    }

    #[test]
    fn runtime_security_enabled_resolves_from_agent_and_security_agent_fleet_policies() {
        {
            let fx = Gate::new();
            let agent = fx.agent("runtime_security_config:\n  enabled: false\n");
            fx.fleet(AGENT_POLICY, "runtime_security_config:\n  enabled: true\n");
            fx.assert_key(&agent, RUNTIME_SECURITY_KEY, true);
        }

        {
            let fx = Gate::new();
            let agent = fx.agent("runtime_security_config:\n  enabled: false\n");
            fx.fleet(AGENT_POLICY, "runtime_security_config:\n  enabled: false\n");
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "runtime_security_config:\n  enabled: true\n",
            );
            fx.assert_key(&agent, RUNTIME_SECURITY_KEY, true);
        }

        // security-agent.yaml overrides datadog.yaml in fleet_policies_dir.
        {
            let fx = Gate::new();
            let agent = fx.agent("runtime_security_config:\n  enabled: true\n");
            fx.fleet(AGENT_POLICY, "runtime_security_config:\n  enabled: true\n");
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "runtime_security_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, RUNTIME_SECURITY_KEY, false);
        }
    }

    #[test]
    fn runtime_security_on_sysprobe_yaml_ignores_security_agent_fleet_policy() {
        let fx = Gate::new();
        let sysprobe = fx.sysprobe("runtime_security_config:\n  enabled: false\n");
        fx.fleet(AGENT_POLICY, "runtime_security_config:\n  enabled: true\n");
        fx.fleet(
            SECURITY_AGENT_POLICY,
            "runtime_security_config:\n  enabled: true\n",
        );
        fx.assert_key(&sysprobe, RUNTIME_SECURITY_KEY, false);
    }

    #[test]
    fn runtime_security_fleet_policy_routing_uses_positive_agent_basename_and_os_rules() {
        // Pure basename/OS matching on arbitrary paths without touching the host filesystem.
        assert!(config_file_name_matches(
            "/etc/datadog-agent/datadog.yaml",
            AGENT_POLICY,
            HostOs::Linux
        ));
        assert!(!config_file_name_matches(
            "/etc/datadog-agent/system-probe.yaml",
            AGENT_POLICY,
            HostOs::Linux
        ));
        assert!(!config_file_name_matches(
            "/etc/datadog-agent/custom-probe.yaml",
            AGENT_POLICY,
            HostOs::Linux
        ));
        assert!(config_file_name_matches(
            r"C:\ProgramData\Datadog\Datadog.YAML",
            AGENT_POLICY,
            HostOs::Windows
        ));
        assert!(!config_file_name_matches(
            r"C:\ProgramData\Datadog\System-Probe.yaml",
            AGENT_POLICY,
            HostOs::Windows
        ));

        // Hermetic tempdir paths for `fleet_policy_files` (which reads `base_path`).
        let fx = Gate::new();
        let spec = GATED_KEY_SPECS
            .iter()
            .find(|spec| spec.key == RUNTIME_SECURITY_KEY)
            .expect("runtime security spec");
        let mut yaml = YamlCache::default();

        let agent = fx.missing(AGENT_POLICY);
        let sysprobe = fx.missing(SYSPROBE_POLICY);
        let custom = fx.missing("custom-probe.yaml");
        let win_agent = fx.missing("Datadog.YAML");
        let win_sysprobe = fx.missing("System-Probe.yaml");

        assert_eq!(
            spec.fleet_policy_files(&agent, &mut yaml, HostOs::Linux),
            SECURITY_AGENT_POLICIES
        );
        assert_eq!(
            spec.fleet_policy_files(&sysprobe, &mut yaml, HostOs::Linux),
            &[SYSPROBE_POLICY]
        );
        assert_eq!(
            spec.fleet_policy_files(&custom, &mut yaml, HostOs::Linux),
            &[SYSPROBE_POLICY]
        );
        assert_eq!(
            spec.fleet_policy_files(&win_agent, &mut yaml, HostOs::Windows),
            SECURITY_AGENT_POLICIES
        );
        assert_eq!(
            spec.fleet_policy_files(&win_sysprobe, &mut yaml, HostOs::Windows),
            &[SYSPROBE_POLICY]
        );
    }

    #[test]
    fn configstream_active_ignores_security_agent_fleet_policy() {
        // Streaming enabled in datadog.yaml: compliance stays enabled despite fleet
        // security-agent.yaml setting it false, while fleet datadog.yaml still applies.
        {
            let fx = Gate::new();
            let agent = fx.agent(
                "remote_agent:\n  configstream:\n    consumer:\n      enabled: true\ncompliance_config:\n  enabled: true\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
        }

        {
            let fx = Gate::new();
            let agent = fx.agent(
                "remote_agent:\n  configstream:\n    consumer:\n      enabled: true\ncompliance_config:\n  enabled: false\n",
            );
            fx.fleet(AGENT_POLICY, "compliance_config:\n  enabled: true\n");
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
        }

        // Runtime security follows the same rule when streaming is enabled.
        {
            let fx = Gate::new();
            let agent = fx.agent(
                "remote_agent:\n  configstream:\n    consumer:\n      enabled: true\nruntime_security_config:\n  enabled: false\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "runtime_security_config:\n  enabled: true\n",
            );
            fx.assert_key(&agent, RUNTIME_SECURITY_KEY, false);
        }

        // Env DD_REMOTE_AGENT_CONFIGSTREAM_CONSUMER_ENABLED=true overrides YAML false.
        {
            let fx = Gate::new();
            fx.env(CONFIGSTREAM_CONSUMER_ENABLED_ENV, "true");
            let agent = fx.agent(
                "remote_agent:\n  configstream:\n    consumer:\n      enabled: false\ncompliance_config:\n  enabled: true\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
        }

        // Env DD_REMOTE_AGENT_CONFIGSTREAM_CONSUMER_ENABLED=false overrides YAML true.
        {
            let fx = Gate::new();
            fx.env(CONFIGSTREAM_CONSUMER_ENABLED_ENV, "false");
            let agent = fx.agent(
                "remote_agent:\n  configstream:\n    consumer:\n      enabled: true\ncompliance_config:\n  enabled: true\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, false);
        }

        // Unparseable env value falls through to YAML (matching strconv.ParseBool).
        {
            let fx = Gate::new();
            fx.env(CONFIGSTREAM_CONSUMER_ENABLED_ENV, "notabool");
            let agent = fx.agent(
                "remote_agent:\n  configstream:\n    consumer:\n      enabled: true\ncompliance_config:\n  enabled: true\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
        }

        // Typed `go.yaml.in/yaml/v3` struct decoding parity:
        // - Flattened dotted keys and non-lowercase keys are ignored by Go's struct tags.
        for yaml_body in [
            "remote_agent.configstream.consumer.enabled: true\ncompliance_config:\n  enabled: true\n",
            "Remote_Agent:\n  configstream:\n    consumer:\n      enabled: true\ncompliance_config:\n  enabled: true\n",
            "remote_agent:\n  configstream:\n    consumer:\n      enabled: \"true\"\ncompliance_config:\n  enabled: true\n",
        ] {
            let fx = Gate::new();
            let agent = fx.agent(yaml_body);
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, false);
        }

        // - Quoted YAML 1.1 affirmative ("yes") is accepted by `go.yaml.in/yaml/v3` for `*bool`.
        {
            let fx = Gate::new();
            let agent = fx.agent(
                "remote_agent:\n  configstream:\n    consumer:\n      enabled: \"yes\"\ncompliance_config:\n  enabled: true\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
        }

        // - YAML v3 merge precedence: explicit `enabled: false` before `<<: {enabled: true}`
        //   keeps streaming disabled, so fleet security-agent.yaml still applies.
        {
            let fx = Gate::new();
            let agent = fx.agent(
                "remote_agent: {configstream: {consumer: {enabled: false, <<: {enabled: true}}}}\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: true\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
        }

        // - When `enabled` is only provided via `<<: {enabled: true}`, streaming is enabled
        //   and fleet security-agent.yaml is ignored.
        {
            let fx = Gate::new();
            let agent = fx.agent(
                "remote_agent: {configstream: {consumer: {<<: {enabled: true}}}}\ncompliance_config:\n  enabled: true\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
        }

        // - Repeated `<<` keys are rejected by yaml/v3 (`uniqueKeys: true`), leaving
        //   streaming disabled so fleet security-agent.yaml still applies.
        {
            let fx = Gate::new();
            let agent = fx.agent(
                "remote_agent: {configstream: {consumer: {<<: {enabled: true}, <<: {enabled: false}}}}\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: true\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
        }
    }

    #[test]
    fn otelcollector_enabled_defaults_off() {
        let fx = Gate::new();
        let agent = fx.agent("# empty\n");
        fx.assert_key(&agent, OTELCOLLECTOR_ENABLED_KEY, false);
    }

    #[test]
    fn otelcollector_enabled_resolves_from_yaml() {
        let fx = Gate::new();
        let agent = fx.agent("otelcollector:\n  enabled: true\n");
        fx.assert_key(&agent, OTELCOLLECTOR_ENABLED_KEY, true);
    }

    #[test]
    fn otelcollector_enabled_resolves_from_env() {
        let fx = Gate::new();
        let agent = fx.agent("otelcollector:\n  enabled: false\n");
        fx.env("DD_OTELCOLLECTOR_ENABLED", "true");
        fx.assert_key(&agent, OTELCOLLECTOR_ENABLED_KEY, true);
    }

    fn par_key(path: &str, key: &str) -> ConditionConfigFile {
        ConditionConfigFile {
            path: path.to_owned(),
            keys: vec![key.to_owned()],
        }
    }

    fn par_control_would_start(fx: &Gate, agent: &str) -> bool {
        fx.met(&[par_key(agent, PRIVATE_ACTION_RUNNER_SPLIT_ENABLED_KEY)])
            && fx.veto_clear(&[par_key(agent, FIPS_ENABLED_KEY)])
    }

    /// The monolith starts whenever PAR is enabled. Go stands it down in split mode.
    fn par_monolith_would_start(fx: &Gate, agent: &str) -> bool {
        fx.met(&[par_key(agent, PRIVATE_ACTION_RUNNER_ENABLED_KEY)])
    }

    #[test]
    fn private_action_runner_empty_yaml_starts_neither_process() {
        let fx = Gate::new();
        let agent = fx.agent("# empty\n");
        fx.assert_key(&agent, PRIVATE_ACTION_RUNNER_ENABLED_KEY, false);
        fx.assert_key(&agent, PRIVATE_ACTION_RUNNER_SPLIT_ENABLED_KEY, false);
        assert!(
            !par_control_would_start(&fx, &agent),
            "missing split_enabled is false, so par-control stays down"
        );
        assert!(
            !par_monolith_would_start(&fx, &agent),
            "missing enabled is false, so the monolith stays down"
        );
    }

    #[test]
    fn private_action_runner_split_yaml_alone_starts_monolith() {
        let fx = Gate::new();
        let agent = fx.agent("private_action_runner:\n  enabled: true\n  split_enabled: true\n");
        assert!(
            !par_control_would_start(&fx, &agent),
            "containerized PAR ignores split_enabled in YAML"
        );
        assert!(par_monolith_would_start(&fx, &agent));
    }

    #[test]
    fn private_action_runner_split_fleet_alone_starts_monolith() {
        let fx = Gate::new();
        let agent = fx.agent("private_action_runner:\n  enabled: true\n");
        fx.fleet(
            AGENT_POLICY,
            "private_action_runner:\n  split_enabled: true\n",
        );
        assert!(
            !par_control_would_start(&fx, &agent),
            "containerized PAR ignores split_enabled in fleet policy"
        );
        assert!(par_monolith_would_start(&fx, &agent));
    }

    #[test]
    fn private_action_runner_split_env_beats_fleet_false() {
        let fx = Gate::new();
        let agent = fx.agent("# empty\n");
        fx.fleet(
            AGENT_POLICY,
            "private_action_runner:\n  split_enabled: false\n",
        );
        fx.env("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED", "true");
        assert!(par_control_would_start(&fx, &agent));
        assert!(!par_monolith_would_start(&fx, &agent));
    }

    /// Host PAR also reads `split_enabled` from YAML and fleet policy, which this gate
    /// ignores, so a host catalog must not gate on it.
    #[test]
    fn private_action_runner_split_gate_is_not_used_by_host_catalogs() {
        let host_templates = [
            include_str!(
                "../../../../pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-action-executor.yaml.tmpl"
            ),
            include_str!(
                "../../../../pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-action-executor-windows.yaml.tmpl"
            ),
            include_str!(
                "../../../../pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-action-windows.yaml.tmpl"
            ),
            include_str!(
                "../../../../pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-data-plane-windows.yaml.tmpl"
            ),
            include_str!(
                "../../../../pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-par-control.yaml.tmpl"
            ),
            include_str!(
                "../../../../pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-par-control-windows.yaml.tmpl"
            ),
            include_str!(
                "../../../../pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-process-windows.yaml.tmpl"
            ),
            include_str!(
                "../../../../pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-security-windows.yaml.tmpl"
            ),
            include_str!(
                "../../../../pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-sysprobe-windows.yaml.tmpl"
            ),
            include_str!(
                "../../../../pkg/fleet/installer/packages/embedded/tmpl/datadog-agent-trace-windows.yaml.tmpl"
            ),
        ];
        for template in host_templates {
            assert!(!template.contains(PRIVATE_ACTION_RUNNER_SPLIT_ENABLED_KEY));
        }
    }

    #[test]
    fn private_action_runner_split_env_must_be_exactly_true() {
        for value in ["TRUE", "True", "1", "yes", " true"] {
            let fx = Gate::new();
            let agent = fx.agent("private_action_runner:\n  enabled: true\n");
            fx.env("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED", value);
            assert!(
                !par_control_would_start(&fx, &agent),
                "{value:?} is not split for containerized PAR"
            );
            assert!(par_monolith_would_start(&fx, &agent), "{value:?}");
        }
    }

    #[test]
    fn private_action_runner_enabled_true_split_false_starts_monolith() {
        let fx = Gate::new();
        let agent = fx.agent("private_action_runner:\n  enabled: true\n  split_enabled: false\n");
        assert!(!par_control_would_start(&fx, &agent));
        assert!(par_monolith_would_start(&fx, &agent));
    }

    #[test]
    fn private_action_runner_split_env_selects_control() {
        let fx = Gate::new();
        let agent = fx.agent("private_action_runner:\n  enabled: false\n  split_enabled: false\n");
        fx.env("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED", "true");
        assert!(par_control_would_start(&fx, &agent));
        assert!(!par_monolith_would_start(&fx, &agent));
    }

    #[test]
    fn private_action_runner_split_env_with_enabled_starts_both() {
        let fx = Gate::new();
        let agent = fx.agent("private_action_runner:\n  enabled: true\n");
        fx.env("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED", "true");
        assert!(par_control_would_start(&fx, &agent));
        assert!(
            par_monolith_would_start(&fx, &agent),
            "the monolith starts and stands down itself when split is supported"
        );
    }

    #[test]
    fn private_action_runner_fips_keeps_the_monolith() {
        for label in ["yaml", "env", "fleet"] {
            let fx = Gate::new();
            let agent = if label == "yaml" {
                fx.agent("private_action_runner:\n  enabled: true\nfips:\n  enabled: true\n")
            } else {
                fx.agent("private_action_runner:\n  enabled: true\n")
            };
            match label {
                "env" => fx.env("DD_FIPS_ENABLED", "true"),
                "fleet" => {
                    fx.fleet(AGENT_POLICY, "fips:\n  enabled: true\n");
                }
                _ => {}
            }
            fx.env("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED", "true");
            assert!(
                !par_control_would_start(&fx, &agent),
                "{label}: fips.enabled vetoes par-control"
            );
            assert!(par_monolith_would_start(&fx, &agent), "{label}");
        }
    }

    #[test]
    fn private_action_runner_enabled_env_selects_monolith() {
        let fx = Gate::new();
        let agent = fx.agent("# empty\n");
        fx.env("DD_PRIVATE_ACTION_RUNNER_ENABLED", "true");
        assert!(!par_control_would_start(&fx, &agent));
        assert!(par_monolith_would_start(&fx, &agent));
    }

    #[test]
    fn enc_secret_handle_opens_any_gate_from_yaml_and_env() {
        // YAML value (plain and whitespace-padded)
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: ENC[apm-enabled]\n");
            assert!(fx.key(&agent, "apm_config.enabled"));
        }
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: '  ENC[apm-enabled]\t'\n");
            assert!(fx.key(&agent, "apm_config.enabled"));
        }
        // Env var
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: false\n");
            fx.env("DD_APM_ENABLED", "ENC[apm-enabled]");
            assert!(fx.key(&agent, "apm_config.enabled"));
        }
        // Pre-fleet env false shadows YAML ENC[...] before resolveSecrets runs
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: ENC[apm-enabled]\n");
            fx.env("DD_APM_ENABLED", "false");
            assert!(!fx.key(&agent, "apm_config.enabled"));
        }
        // Non-handle malformed strings still coerce to false
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: 'ENC[unclosed'\n");
            assert!(!fx.key(&agent, "apm_config.enabled"));
        }
    }

    #[test]
    fn enc_secret_handle_precedence_with_fleet_policy() {
        // Pre-fleet ENC[...] in YAML resolves at SourceSecret (priority 7) >
        // SourceFleetPolicies (priority 5), so fleet false does not shadow it.
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: ENC[apm-enabled]\n");
            fx.fleet(AGENT_POLICY, "apm_config:\n  enabled: false\n");
            assert!(fx.key(&agent, "apm_config.enabled"));
        }
        // Same for pre-fleet ENC[...] in env
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: false\n");
            fx.env("DD_APM_ENABLED", "ENC[apm-enabled]");
            fx.fleet(AGENT_POLICY, "apm_config:\n  enabled: false\n");
            assert!(fx.key(&agent, "apm_config.enabled"));
        }
        // Pre-fleet fips.enabled ENC[...] still vetoes par-control even when fleet sets false
        {
            let fx = Gate::new();
            let agent = fx.agent("fips:\n  enabled: ENC[fips-mode]\n");
            fx.fleet(AGENT_POLICY, "fips:\n  enabled: false\n");
            fx.env("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED", "true");
            assert!(!par_control_would_start(&fx, &agent));
        }
        // Fleet policy merges after resolveSecrets and never resolves ENC[...], so a
        // fleet-side handle reads as false (both on any-gates and vetoes).
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: false\n");
            fx.fleet(AGENT_POLICY, "apm_config:\n  enabled: ENC[apm-enabled]\n");
            assert!(!fx.key(&agent, "apm_config.enabled"));
        }
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: true\n");
            fx.fleet(AGENT_POLICY, "apm_config:\n  enabled: ENC[apm-enabled]\n");
            assert!(!fx.key(&agent, "apm_config.enabled"));
        }
        {
            let fx = Gate::new();
            let agent = fx.agent("# empty\n");
            fx.fleet(AGENT_POLICY, "fips:\n  enabled: ENC[fips-mode]\n");
            fx.env("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED", "true");
            assert!(par_control_would_start(&fx, &agent));
        }
    }

    #[test]
    fn enc_secret_handle_on_infrastructure_mode_opens_dependent_gates() {
        // Pre-fleet infrastructure_mode: ENC[...] could resolve to end_user_device, so
        // software_inventory and system-probe gates open.
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
            let agent = fx.agent("infrastructure_mode: ENC[infra-mode]\n");
            assert!(fx.key(&agent, "software_inventory.enabled"));
            assert!(fx.key(&sysprobe, "system_probe_config.enabled"));
        }
        // Pre-fleet ENC[...] outranks a fleet infrastructure_mode override (SourceSecret >
        // SourceFleetPolicies).
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
            fx.agent("infrastructure_mode: ENC[infra-mode]\n");
            fx.fleet(AGENT_POLICY, "infrastructure_mode: basic\n");
            assert!(fx.key(&sysprobe, "system_probe_config.enabled"));
        }
        // Fleet-only infrastructure_mode: ENC[...] is never resolved by Go, so it stays a
        // literal string != "end_user_device" and does not open the gate.
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
            fx.agent("infrastructure_mode: basic\n");
            fx.fleet(AGENT_POLICY, "infrastructure_mode: ENC[infra-mode]\n");
            assert!(!fx.key(&sysprobe, "system_probe_config.enabled"));
        }
    }

    #[test]
    fn enc_secret_handle_in_system_probe_yaml_does_not_open_derived_gate() {
        // discovery is off so the derived gate depends on the ENC handle alone. system-probe
        // does not resolve secrets, so the handle is false and the gate stays closed.
        let fx = Gate::on(HostOs::Linux);
        let sysprobe = fx.sysprobe(
            "discovery:\n  enabled: false\nnetwork_config:\n  enabled: ENC[npm-enabled]\n",
        );
        assert!(!fx.key(&sysprobe, "system_probe_config.enabled"));
    }

    #[test]
    fn enc_secret_handle_in_datadog_yaml_still_opens_derived_gate() {
        // A core-agent key is resolved by the Agent, so an unresolved handle stays unknown
        // and can still open the derived gate.
        let fx = Gate::on(HostOs::Linux);
        let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
        fx.agent("compliance_config:\n  enabled: ENC[compliance]\n  run_in_system_probe: true\n");
        assert!(fx.key(&sysprobe, "system_probe_config.enabled"));
    }

    #[test]
    fn enc_secret_handle_under_negation_keeps_system_probe_derived_gate_open() {
        // `usm_enabled` is `!enable_sk_tracer && service_monitoring_config.enabled`.
        // system-probe reads the handle as false, so the negation stays true and USM keeps
        // the gate open. Treating the handle as true would close it.
        let fx = Gate::on(HostOs::Linux);
        let sysprobe = fx.sysprobe(
            "discovery:\n  enabled: false\nservice_monitoring_config:\n  enabled: true\nnetwork_config:\n  enable_sk_tracer: ENC[sk]\n",
        );
        assert!(fx.key(&sysprobe, "system_probe_config.enabled"));

        // Same for the service map, which is `!enable_ebpfless` among its negations.
        let sysprobe = fx.sysprobe(
            "discovery:\n  enabled: false\n  service_map:\n    enabled: true\nnetwork_config:\n  enable_ebpfless: ENC[ebpfless]\n",
        );
        assert!(fx.key(&sysprobe, "system_probe_config.enabled"));
    }

    #[test]
    fn enc_secret_handle_closes_derived_gate_when_the_other_term_is_off() {
        // With USM off, `!sk && usm` is false whichever way the handle is read. Nothing
        // else enables a module, so the gate stays closed.
        let fx = Gate::on(HostOs::Linux);
        let sysprobe = fx.sysprobe(
            "discovery:\n  enabled: false\nservice_monitoring_config:\n  enabled: false\nnetwork_config:\n  enable_sk_tracer: ENC[sk]\n",
        );
        assert!(!fx.key(&sysprobe, "system_probe_config.enabled"));
    }

    #[test]
    fn enc_secret_handle_on_legacy_process_enabled_opens_collection_gates() {
        {
            let fx = Gate::new();
            let agent = fx.agent("process_config:\n  enabled: ENC[proc-mode]\n");
            assert!(fx.key(&agent, "process_config.process_collection.enabled"));
            assert!(fx.key(&agent, "process_config.container_collection.enabled"));
            assert!(fx.key(&agent, "process_config.enabled"));
        }
        // Explicit per-collection override still wins over the legacy transform.
        {
            let fx = Gate::new();
            let agent = fx.agent(
                "process_config:\n  enabled: ENC[proc-mode]\n  process_collection:\n    enabled: false\n",
            );
            assert!(!fx.key(&agent, "process_config.process_collection.enabled"));
            assert!(fx.key(&agent, "process_config.container_collection.enabled"));
        }
    }

    #[test]
    fn enc_secret_handle_fails_closed_on_veto_gates() {
        // fips.enabled: ENC[...] vetoes par-control
        {
            let fx = Gate::new();
            let agent = fx.agent("fips:\n  enabled: ENC[fips-mode]\n");
            fx.env("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED", "true");
            assert!(!par_control_would_start(&fx, &agent));
        }
    }

    #[test]
    fn enc_secret_handle_on_system_probe_external_does_not_veto() {
        // system-probe reads ENC[...] as false, so the handle must not block a probe that
        // a real module setting would start. A literal true still vetoes.
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe(
                "network_config:\n  enabled: true\nsystem_probe_config:\n  external: ENC[sp-ext]\n",
            );
            assert!(fx.key(&sysprobe, "network_config.enabled"));
            assert!(fx.veto_clear_for(&sysprobe, "system_probe_config.external"));
        }
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe("network_config:\n  enabled: true\n");
            fx.env("DD_SYSTEM_PROBE_EXTERNAL", "ENC[sp-ext]");
            assert!(fx.veto_clear_for(&sysprobe, "system_probe_config.external"));
        }
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe("network_config:\n  enabled: true\n");
            fx.fleet(
                SYSPROBE_POLICY,
                "system_probe_config:\n  external: ENC[sp-ext]\n",
            );
            assert!(fx.veto_clear_for(&sysprobe, "system_probe_config.external"));
        }
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe("system_probe_config:\n  external: true\n");
            assert!(!fx.veto_clear_for(&sysprobe, "system_probe_config.external"));
        }
    }

    #[test]
    fn enc_secret_handle_precedence_with_security_agent_policies() {
        // Pre-fleet ENC[...] in datadog.yaml outranks false in both security-agent.yaml
        // and datadog.yaml fleet policies (SourceSecret > SourceFleetPolicies).
        for (yaml, key) in [
            (
                "compliance_config:\n  enabled: ENC[compliance]\n",
                COMPLIANCE_CONFIG_KEY,
            ),
            (
                "runtime_security_config:\n  enabled: ENC[cws]\n",
                RUNTIME_SECURITY_KEY,
            ),
        ] {
            let fx = Gate::new();
            let agent = fx.agent(yaml);
            let off = yaml
                .replace("ENC[compliance]", "false")
                .replace("ENC[cws]", "false");
            fx.fleet(AGENT_POLICY, &off);
            fx.fleet(SECURITY_AGENT_POLICY, &off);
            fx.assert_key(&agent, key, true);
        }

        // Pre-fleet ENC[...] in env outranks fleet security-agent.yaml: false.
        for (env_var, fleet_yaml, key) in [
            (
                "DD_COMPLIANCE_CONFIG_ENABLED",
                "compliance_config:\n  enabled: false\n",
                COMPLIANCE_CONFIG_KEY,
            ),
            (
                "DD_RUNTIME_SECURITY_CONFIG_ENABLED",
                "runtime_security_config:\n  enabled: false\n",
                RUNTIME_SECURITY_KEY,
            ),
        ] {
            let fx = Gate::new();
            let agent = fx.agent("# empty\n");
            fx.env(env_var, "ENC[sec-enabled]");
            fx.fleet(SECURITY_AGENT_POLICY, fleet_yaml);
            fx.assert_key(&agent, key, true);
        }

        // Explicit env false masks a local YAML ENC[...] before resolveSecrets, so the
        // pre-fleet handle does not win over fleet policy.
        {
            let fx = Gate::new();
            let agent = fx.agent("compliance_config:\n  enabled: ENC[compliance]\n");
            fx.env("DD_COMPLIANCE_CONFIG_ENABLED", "false");
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: false\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, false);
        }

        // Fleet security-agent.yaml: ENC[...] resolves to false and shadows fleet
        // datadog.yaml: true (higher-priority fleet file does not fall through).
        for (fleet_true, fleet_enc, key) in [
            (
                "compliance_config:\n  enabled: true\n",
                "compliance_config:\n  enabled: ENC[compliance]\n",
                COMPLIANCE_CONFIG_KEY,
            ),
            (
                "runtime_security_config:\n  enabled: true\n",
                "runtime_security_config:\n  enabled: ENC[cws]\n",
                RUNTIME_SECURITY_KEY,
            ),
        ] {
            let fx = Gate::new();
            let agent = fx.agent("# empty\n");
            fx.fleet(AGENT_POLICY, fleet_true);
            fx.fleet(SECURITY_AGENT_POLICY, fleet_enc);
            fx.assert_key(&agent, key, false);
        }

        // Fleet security-agent.yaml: true overrides fleet datadog.yaml: ENC[...].
        {
            let fx = Gate::new();
            let agent = fx.agent("# empty\n");
            fx.fleet(
                AGENT_POLICY,
                "runtime_security_config:\n  enabled: ENC[cws]\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "runtime_security_config:\n  enabled: true\n",
            );
            fx.assert_key(&agent, RUNTIME_SECURITY_KEY, true);
        }

        // runtime_security_config.enabled gated on system-probe.yaml routes to
        // SYSPROBE_POLICY, so ENC[...] in YAML or env resolves to false.
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe("runtime_security_config:\n  enabled: ENC[cws]\n");
            fx.assert_key(&sysprobe, RUNTIME_SECURITY_KEY, false);
        }
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe("# empty\n");
            fx.env("DD_RUNTIME_SECURITY_CONFIG_ENABLED", "ENC[cws]");
            fx.assert_key(&sysprobe, RUNTIME_SECURITY_KEY, false);
        }

        // With configstream consumer enabled, security-agent.yaml fleet policy is ignored,
        // so an ENC[...] there does not shadow local datadog.yaml: true.
        {
            let fx = Gate::new();
            let agent = fx.agent(
                "remote_agent:\n  configstream:\n    consumer:\n      enabled: true\ncompliance_config:\n  enabled: true\n",
            );
            fx.fleet(
                SECURITY_AGENT_POLICY,
                "compliance_config:\n  enabled: ENC[compliance]\n",
            );
            fx.assert_key(&agent, COMPLIANCE_CONFIG_KEY, true);
        }
    }

    #[test]
    fn enc_secret_handle_additional_gate_branches() {
        // transform_time_bool: process_config.enabled: disabled does not shadow an explicit
        // process_collection.enabled: ENC[...] when evaluating process_config.enabled.
        {
            let fx = Gate::new();
            let agent = fx.agent(
                "process_config:\n  enabled: disabled\n  process_collection:\n    enabled: ENC[proc-coll]\n",
            );
            assert!(fx.key(&agent, "process_config.enabled"));
        }

        // Kleene conjunction Unknown & False == False: compliance_config.enabled: ENC[...]
        // does not open system-probe when run_in_system_probe is explicitly false.
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
            fx.agent(
                "compliance_config:\n  enabled: ENC[compliance]\n  run_in_system_probe: false\n",
            );
            assert!(!fx.key(&sysprobe, "system_probe_config.enabled"));
        }

        // Windows VDI module: vdi.enabled: ENC[...] opens system-probe on Windows, not Linux.
        {
            let fx = Gate::on(HostOs::Windows);
            let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
            fx.agent("vdi:\n  enabled: ENC[vdi]\n");
            assert!(fx.key(&sysprobe, "system_probe_config.enabled"));
        }
        {
            let fx = Gate::on(HostOs::Linux);
            let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
            fx.agent("vdi:\n  enabled: ENC[vdi]\n");
            assert!(!fx.key(&sysprobe, "system_probe_config.enabled"));
        }

        // macOS logon_duration / notable_events: ENC[...] opens system-probe on macOS, not Linux.
        for yaml in [
            "logon_duration:\n  enabled: ENC[logon]\n",
            "notable_events:\n  enabled: ENC[notable]\n",
        ] {
            {
                let fx = Gate::on(HostOs::MacOs);
                let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
                fx.agent(yaml);
                assert!(fx.key(&sysprobe, "system_probe_config.enabled"));
            }
            {
                let fx = Gate::on(HostOs::Linux);
                let sysprobe = fx.sysprobe("discovery:\n  enabled: false\n");
                fx.agent(yaml);
                assert!(!fx.key(&sysprobe, "system_probe_config.enabled"));
            }
        }
    }

    #[test]
    fn tri_kleene_truth_tables() {
        use Tri::{False as F, True as T, Unknown as U};

        assert_eq!(!T, F);
        assert_eq!(!F, T);
        assert_eq!(!U, U);

        assert_eq!(T & T, T);
        assert_eq!(T & F, F);
        assert_eq!(T & U, U);
        assert_eq!(F & T, F);
        assert_eq!(F & F, F);
        assert_eq!(F & U, F);
        assert_eq!(U & T, U);
        assert_eq!(U & F, F);
        assert_eq!(U & U, U);

        assert_eq!(T | T, T);
        assert_eq!(T | F, T);
        assert_eq!(T | U, T);
        assert_eq!(F | T, T);
        assert_eq!(F | F, F);
        assert_eq!(F | U, U);
        assert_eq!(U | T, T);
        assert_eq!(U | F, U);
        assert_eq!(U | U, U);

        assert!(T.possibly());
        assert!(U.possibly());
        assert!(!F.possibly());
    }

    #[test]
    fn enc_secret_handle_on_fleet_policies_dir_skips_fleet_policies() {
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: true\n");
            fx.env("DD_FLEET_POLICIES_DIR", "ENC[fleet-dir]");
            let mut cache = YamlCache::default();
            assert_eq!(cache.fleet_policies_dir(&agent), None);
            assert!(fx.key(&agent, "apm_config.enabled"));
        }
        {
            let fx = Gate::new();
            let agent =
                fx.agent("fleet_policies_dir: ENC[fleet-dir]\napm_config:\n  enabled: true\n");
            let mut cache = YamlCache::default();
            assert_eq!(cache.fleet_policies_dir(&agent), None);
            assert!(fx.key(&agent, "apm_config.enabled"));
        }
    }

    #[test]
    fn enc_secret_handle_and_stall_ordering() {
        // Pre-fleet ENC[...] short-circuits before reading a stalled fleet policy file.
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: ENC[apm-enabled]\n");
            let fleet = fx.fleet(AGENT_POLICY, "apm_config:\n  enabled: false\n");
            let _policy = crate::stop::testing::stall(&Path::new(&fleet).join(AGENT_POLICY));
            assert!(matches!(
                condition_config_any_outcome(&[term(&agent, "apm_config.enabled")]),
                GateOutcome::Open
            ));
            assert!(matches!(
                condition_config_none_outcome(&[term(&agent, "apm_config.enabled")]),
                GateOutcome::Closed
            ));
        }

        // Reading base_path first to detect pre-fleet ENC[...] means a stalled base_path
        // holds the gate even when a fleet policy is readable.
        {
            let fx = Gate::new();
            let agent = fx.agent("apm_config:\n  enabled: false\n");
            let _fleet = fx.fleet(AGENT_POLICY, "apm_config:\n  enabled: true\n");
            let _stalled = crate::stop::testing::stall(Path::new(&agent));
            assert!(matches!(
                condition_config_any_outcome(&[term(&agent, "apm_config.enabled")]),
                GateOutcome::Stalled(_)
            ));
        }
    }
}
