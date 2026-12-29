// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use std::path::Path;

use anyhow::{Result, bail};
use windows_sys::Win32::Security::TOKEN_QUERY;

use crate::spawn::{SpawnRequest, StdioSetting};

use super::super::token_identity::{open_current_process_token, token_user_is_local_system};
use super::super::{install_root, program_data_root};

pub(super) fn validate_process_request(process_name: &str, request: &SpawnRequest) -> Result<()> {
    let install_root = install_root();
    let etc_root = program_data_root();

    let spec = privileged_process_spec(process_name, &install_root, &etc_root)?;

    validate_privileged_working_dir(process_name, &spec, request)?;
    validate_privileged_command_args(process_name, &spec, request)?;
    validate_privileged_env(process_name, request)?;
    validate_privileged_stdio(process_name, request)?;

    Ok(())
}

pub(super) fn validate_supervisor_is_local_system(process_name: &str) -> Result<()> {
    let process_token = open_current_process_token(TOKEN_QUERY).map_err(|e| {
        anyhow::anyhow!("[{process_name}] OpenProcessToken(GetCurrentProcess()) failed: {e}")
    })?;
    if !token_user_is_local_system(process_token.as_handle()).map_err(|e| {
        anyhow::anyhow!("[{process_name}] verify supervisor token is LocalSystem: {e}")
    })? {
        bail!("[{process_name}] privileged spawn requires dd-procmgrd to run as LocalSystem");
    }
    Ok(())
}

fn validate_privileged_working_dir(
    process_name: &str,
    spec: &PrivilegedProcessSpec,
    request: &SpawnRequest,
) -> Result<()> {
    if spec.disallow_working_dir && request.working_dir().is_some() {
        bail!("[{process_name}] refusing privileged spawn: working_dir is not allowed");
    }
    Ok(())
}

fn validate_privileged_command_args(
    process_name: &str,
    spec: &PrivilegedProcessSpec,
    request: &SpawnRequest,
) -> Result<()> {
    let norm_cmd = normalize_win_path(request.command());
    let expected_cmd = normalize_win_path(spec.expected_command.as_str());
    if norm_cmd != expected_cmd {
        bail!(
            "[{process_name}] refusing privileged spawn: unexpected command (got {}, expected {})",
            request.command(),
            spec.expected_command
        );
    }

    let norm_args: Vec<_> = request
        .args()
        .iter()
        .map(|a| normalize_win_path(a))
        .collect();
    let expected_args: Vec<_> = spec
        .expected_args
        .iter()
        .map(|a| normalize_win_path(a.as_str()))
        .collect();

    if norm_args != expected_args {
        bail!(
            "[{process_name}] refusing privileged spawn: unexpected args {:?} (expected {:?})",
            request.args(),
            spec.expected_args
        );
    }
    Ok(())
}

fn validate_privileged_env(process_name: &str, request: &SpawnRequest) -> Result<()> {
    // A privileged child runs as the supervisor (LocalSystem). The copied
    // supervisor environment is that process's own environment. YAML `env:`
    // and `environment_file` are still refused.
    let configured = if request.inherit_supervisor_env() {
        request.config_env()
    } else {
        request.env()
    };
    if configured.is_empty() {
        return Ok(());
    }

    let keys: Vec<&str> = configured.iter().map(|(k, _)| k.as_str()).collect();
    bail!(
        "[{process_name}] refusing privileged spawn: disallowed env vars for privileged process: {keys:?}"
    );
}

fn is_inherit_or_null(setting: &StdioSetting) -> bool {
    matches!(setting, StdioSetting::Inherit | StdioSetting::Null)
}

fn validate_privileged_stdio(process_name: &str, request: &SpawnRequest) -> Result<()> {
    if !is_inherit_or_null(request.stdout_setting())
        || !is_inherit_or_null(request.stderr_setting())
    {
        bail!("[{process_name}] refusing privileged spawn: stdout/stderr must be inherit or null");
    }
    Ok(())
}

struct PrivilegedProcessSpec {
    expected_command: String,
    expected_args: Vec<String>,
    disallow_working_dir: bool,
}

fn privileged_process_spec(
    process_name: &str,
    install_root: &Path,
    etc_root: &Path,
) -> Result<PrivilegedProcessSpec> {
    use crate::spawn::{
        DATADOG_AGENT_ACTION_EXECUTOR, DATADOG_AGENT_PROCESS, DATADOG_AGENT_SYSPROBE,
    };

    match process_name {
        DATADOG_AGENT_ACTION_EXECUTOR => Ok(PrivilegedProcessSpec {
            expected_command: install_root
                .join(r"bin\agent\privateactionrunner.exe")
                .to_string_lossy()
                .into_owned(),
            expected_args: vec![
                "run-executor".to_string(),
                "--executor-socket".to_string(),
                r"\\.\pipe\dd-par-executor".to_string(),
                "--ipc-cert-file".to_string(),
                etc_root.join("ipc_cert.pem").to_string_lossy().into_owned(),
                "--cfgpath".to_string(),
                etc_root.join("datadog.yaml").to_string_lossy().into_owned(),
            ],
            disallow_working_dir: true,
        }),
        DATADOG_AGENT_PROCESS => Ok(PrivilegedProcessSpec {
            expected_command: install_root
                .join(r"bin\agent\process-agent.exe")
                .to_string_lossy()
                .into_owned(),
            expected_args: vec![
                "--cfgpath".to_string(),
                etc_root.join("datadog.yaml").to_string_lossy().into_owned(),
            ],
            disallow_working_dir: true,
        }),
        // No args, matching both the shipped template and the ImagePath the MSI
        // registers. The binary resolves system-probe.yaml from the default location.
        DATADOG_AGENT_SYSPROBE => Ok(PrivilegedProcessSpec {
            expected_command: install_root
                .join(r"bin\agent\system-probe.exe")
                .to_string_lossy()
                .into_owned(),
            expected_args: vec![],
            disallow_working_dir: true,
        }),
        other => bail!(
            "[{other}] refusing privileged spawn: no privileged catalog template (internal error?)"
        ),
    }
}

fn normalize_win_path(s: &str) -> String {
    let s = s
        .strip_prefix(r"\\?\UNC\")
        .map(|rest| format!(r"\\{rest}"))
        .or_else(|| s.strip_prefix(r"\\?\").map(str::to_string))
        .unwrap_or_else(|| s.to_string());
    s.replace('/', "\\").to_ascii_lowercase()
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::ProcessConfig;
    use crate::fleet_template_support::{INSTALL_DIR, load_template};
    use crate::spawn::{
        DATADOG_AGENT_ACTION_EXECUTOR, DATADOG_AGENT_PROCESS, DATADOG_AGENT_SYSPROBE,
    };

    /// Resolves relative to the manifest rather than to this file, which sits deep enough
    /// that a counted path is easy to get wrong and says nothing about where it aims.
    macro_rules! shipped_template {
        ($name:literal) => {
            include_str!(concat!(
                env!("CARGO_MANIFEST_DIR"),
                "/../../../pkg/fleet/installer/packages/embedded/tmpl/",
                $name
            ))
        };
    }

    const PROCESS_TEMPLATE: &str = shipped_template!("datadog-agent-process-windows.yaml.tmpl");
    const SYSPROBE_TEMPLATE: &str = shipped_template!("datadog-agent-sysprobe-windows.yaml.tmpl");
    const EXECUTOR_TEMPLATE: &str =
        shipped_template!("datadog-agent-action-executor-windows.yaml.tmpl");

    /// The spawn a shipped template asks for has to be one the validator accepts.
    ///
    /// Nothing else connects the two: the template is data the installer writes and the
    /// catalog here is code, so a drift in either shows up only as a refused spawn on a
    /// real host, where the process simply never starts. The templates also write paths
    /// with forward slashes while the catalog joins backslashes, so this doubles as the
    /// check that normalization bridges the two conventions.
    #[test]
    fn shipped_templates_pass_the_privileged_catalog() {
        for (name, template) in [
            (DATADOG_AGENT_ACTION_EXECUTOR, EXECUTOR_TEMPLATE),
            (DATADOG_AGENT_PROCESS, PROCESS_TEMPLATE),
            (DATADOG_AGENT_SYSPROBE, SYSPROBE_TEMPLATE),
        ] {
            let etc = tempfile::tempdir().expect("tempdir");
            let config = load_template(template, name, etc.path());
            // Production privileged spawn copies the supervisor environment.
            let request = SpawnRequest::from_config(name, &config, true).expect("request");

            let spec = privileged_process_spec(name, Path::new(INSTALL_DIR), etc.path())
                .unwrap_or_else(|e| panic!("{name} has no privileged catalog entry: {e}"));

            validate_privileged_working_dir(name, &spec, &request)
                .unwrap_or_else(|e| panic!("{name}: {e}"));
            validate_privileged_command_args(name, &spec, &request)
                .unwrap_or_else(|e| panic!("{name}: {e}"));
            validate_privileged_stdio(name, &request).unwrap_or_else(|e| panic!("{name}: {e}"));
            validate_privileged_env(name, &request).unwrap_or_else(|e| panic!("{name}: {e}"));

            assert!(
                config.env.is_empty() && config.environment_file.is_none(),
                "{name} declares env the privileged validator rejects: {:?} {:?}",
                config.env,
                config.environment_file
            );
        }
    }

    #[test]
    fn normalize_win_path_strips_verbatim_prefix() {
        assert_eq!(
            normalize_win_path(
                r"\\?\C:\Program Files\Datadog\Datadog Agent\bin\agent\process-agent.exe"
            ),
            r"c:\program files\datadog\datadog agent\bin\agent\process-agent.exe"
        );
    }

    #[test]
    fn privileged_command_matches_resolved_install_root() {
        let temp = tempfile::tempdir().expect("tempdir");
        let install_root = temp.path().join("Datadog Agent");
        std::fs::create_dir_all(install_root.join(r"bin\agent")).expect("mkdir");
        let exe = install_root.join(r"bin\agent\process-agent.exe");
        std::fs::write(&exe, b"").expect("touch exe");

        let etc_root = temp.path().join("Datadog");
        std::fs::create_dir_all(&etc_root).expect("mkdir etc");
        std::fs::write(etc_root.join("datadog.yaml"), b"").expect("touch yaml");

        let spec =
            privileged_process_spec(DATADOG_AGENT_PROCESS, &install_root, &etc_root).expect("spec");

        let request = SpawnRequest::from_config(
            DATADOG_AGENT_PROCESS,
            &ProcessConfig {
                command: exe.to_string_lossy().into_owned(),
                args: vec![
                    "--cfgpath".to_string(),
                    etc_root.join("datadog.yaml").to_string_lossy().into_owned(),
                ],
                stdout: "inherit".to_string(),
                stderr: "inherit".to_string(),
                ..Default::default()
            },
            false,
        )
        .expect("request");

        validate_privileged_command_args(DATADOG_AGENT_PROCESS, &spec, &request)
            .expect("resolved install root command should match");
    }

    #[test]
    fn privileged_env_allows_copied_supervisor_env() {
        let request =
            SpawnRequest::from_config(DATADOG_AGENT_PROCESS, &ProcessConfig::default(), true)
                .expect("request");

        validate_privileged_env(DATADOG_AGENT_PROCESS, &request)
            .expect("copied supervisor env is the LocalSystem environment");
    }

    #[test]
    fn privileged_env_rejects_yaml_env() {
        // inherit_supervisor_env: true also copies the real test-process
        // environment (PATH, HOME, ...). The validator must report only
        // DD_FOO, the entry that came from `env:`, not the copied part.
        let request = SpawnRequest::from_config(
            DATADOG_AGENT_PROCESS,
            &ProcessConfig {
                env: [("DD_FOO".to_string(), "bar".to_string())]
                    .into_iter()
                    .collect(),
                ..Default::default()
            },
            true,
        )
        .expect("request");

        let err = validate_privileged_env(DATADOG_AGENT_PROCESS, &request).unwrap_err();
        assert!(
            err.to_string()
                .ends_with("disallowed env vars for privileged process: [\"DD_FOO\"]"),
            "{err}"
        );
    }

    #[test]
    fn privileged_stdio_rejects_file_paths() {
        let request = SpawnRequest::from_config(
            DATADOG_AGENT_PROCESS,
            &ProcessConfig {
                command: r"C:\Program Files\Datadog\Datadog Agent\bin\agent\process-agent.exe"
                    .to_string(),
                args: vec![
                    "--cfgpath".to_string(),
                    r"C:\ProgramData\Datadog\datadog.yaml".to_string(),
                ],
                stdout: r"C:\logs\out.log".to_string(),
                stderr: "inherit".to_string(),
                ..Default::default()
            },
            false,
        )
        .expect("request");

        let err = validate_privileged_stdio(DATADOG_AGENT_PROCESS, &request).unwrap_err();
        assert!(
            err.to_string()
                .contains("stdout/stderr must be inherit or null")
        );
    }
}
