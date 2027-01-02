// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use anyhow::{Context, Result};
use log::info;
use std::ffi::OsString;
use std::io::ErrorKind;
use std::path::PathBuf;

use crate::config::ProcessConfig;
use crate::env::{expand_env_vars_checked, parse_environment_file, try_expand_env_vars_checked};

use super::stdio::{StdioSetting, parse_stdio_setting};

pub(crate) struct SpawnRequest {
    command: String,
    args: Vec<String>,
    env: Vec<(String, String)>,
    /// Index in `env` where `environment_file` and `env:` entries begin. Entries
    /// before it are the copied supervisor environment, or the allowlist.
    /// Read on Windows when the environment block is assembled.
    #[cfg_attr(not(windows), allow(dead_code))]
    config_env_start: usize,
    /// When set, `env` already contains the supervisor process environment (minus
    /// supervisor-only `DD_PM_*` names). Windows uses this to skip the account
    /// environment block, which would otherwise append a second copy of `PATH`.
    #[cfg_attr(not(windows), allow(dead_code))]
    inherit_supervisor_env: bool,
    working_dir: Option<PathBuf>,
    stdout_setting: StdioSetting,
    stderr_setting: StdioSetting,
}

impl SpawnRequest {
    pub(crate) fn command(&self) -> &str {
        &self.command
    }

    pub(crate) fn args(&self) -> &[String] {
        &self.args
    }

    pub(crate) fn env(&self) -> &[(String, String)] {
        &self.env
    }

    #[cfg(windows)]
    pub(crate) fn inherit_supervisor_env(&self) -> bool {
        self.inherit_supervisor_env
    }

    /// The copied supervisor environment, or the allowlisted vars, in front of
    /// `environment_file`/`env:` entries.
    #[cfg(windows)]
    pub(crate) fn inherited_env(&self) -> &[(String, String)] {
        &self.env[..self.config_env_boundary()]
    }

    #[cfg(windows)]
    fn config_env_boundary(&self) -> usize {
        self.config_env_start.min(self.env.len())
    }

    /// Only the `environment_file`/`env:` entries, excluding the copied supervisor
    /// environment or the allowlist.
    #[cfg(windows)]
    pub(crate) fn config_env(&self) -> &[(String, String)] {
        &self.env[self.config_env_boundary()..]
    }

    pub(crate) fn working_dir(&self) -> Option<&PathBuf> {
        self.working_dir.as_ref()
    }

    pub(crate) fn stdout_setting(&self) -> &StdioSetting {
        &self.stdout_setting
    }

    pub(crate) fn stderr_setting(&self) -> &StdioSetting {
        &self.stderr_setting
    }

    /// `inherit_supervisor_env` is set when the child runs as the same user as
    /// `dd-procmgrd`. The child then receives the supervisor environment, except
    /// supervisor-only `DD_PM_*` names, which belong to the process manager. A child
    /// that runs as another account does not receive that environment. It receives
    /// only the names selected by `DD_PM_INHERIT_ENV_PREFIXES` and
    /// `DD_PM_INHERIT_ENV_NAMES`.
    pub(crate) fn from_config(
        process_name: &str,
        config: &ProcessConfig,
        inherit_supervisor_env: bool,
    ) -> Result<Self> {
        let (env, config_env_start) = collect_env(process_name, config, inherit_supervisor_env)?;
        let expand = |input: &str| {
            expand_env_vars_checked(input)
                .with_context(|| format!("[{process_name}] cannot expand the process command line"))
        };
        let request = Self {
            command: expand(&config.command)?,
            args: config
                .args
                .iter()
                .map(|a| expand(a))
                .collect::<Result<_>>()?,
            env,
            config_env_start,
            inherit_supervisor_env,
            working_dir: config
                .working_dir
                .as_ref()
                .map(|dir| expand(dir).map(PathBuf::from))
                .transpose()?,
            stdout_setting: parse_stdio_setting(&config.stdout),
            stderr_setting: parse_stdio_setting(&config.stderr),
        };
        // Check again once the request is built, so a stop during setup cannot reach the spawn.
        crate::stop::refuse_if_requested("preparing the process")
            .with_context(|| format!("[{process_name}] failed to prepare the process"))?;
        Ok(request)
    }
}

fn collect_env(
    process_name: &str,
    config: &ProcessConfig,
    inherit_supervisor_env: bool,
) -> Result<(Vec<(String, String)>, usize)> {
    let mut env = if inherit_supervisor_env {
        collect_same_user_env(std::env::vars_os())
    } else {
        let prefixes = env_list("DD_PM_INHERIT_ENV_PREFIXES");
        let exact_names = env_list("DD_PM_INHERIT_ENV_NAMES");
        if prefixes.is_empty() && exact_names.is_empty() {
            Vec::new()
        } else {
            collect_inherited_env(std::env::vars_os(), &prefixes, &exact_names)
        }
    };
    let config_env_start = env.len();

    if let Some(ref raw_path) = config.environment_file {
        let raw_path = expand_env_vars_checked(raw_path).with_context(|| {
            format!("[{process_name}] failed to resolve environment_file path: {raw_path}")
        })?;
        let (optional, path) = if let Some(stripped) = raw_path.strip_prefix('-') {
            (true, stripped)
        } else {
            (false, raw_path.as_str())
        };

        // Only NotFound skips an optional file: an EIO or a timeout must not start the process
        // without its variables.
        match parse_environment_file(path) {
            Ok(vars) => env.extend(vars),
            Err(err)
                if optional && crate::stop::io_kinds(&err).any(|k| k == ErrorKind::NotFound) =>
            {
                info!("[{process_name}] optional environment file not found, skipping: {path}");
            }
            Err(err) => {
                return Err(err.context(format!(
                    "[{process_name}] failed to read environment file: {path}"
                )));
            }
        }
    }

    for (k, v) in &config.env {
        match v.strip_prefix('-') {
            Some(template) => match try_expand_env_vars_checked(template)
                .with_context(|| format!("[{process_name}] failed to expand env var {k}"))?
            {
                Some(val) => env.push((k.clone(), val)),
                None => info!(
                    "[{process_name}] optional env var {k} references an unset variable, omitting"
                ),
            },
            None => env.push((
                k.clone(),
                expand_env_vars_checked(v)
                    .with_context(|| format!("[{process_name}] failed to expand env var {k}"))?,
            )),
        }
    }

    Ok((env, config_env_start))
}

/// `DD_PM_*` names a same-user child still receives.
const CHILD_VISIBLE_CONTROL_VARS: &[&str] = &["DD_PM_SOCKET_PATH"];

/// Supervisor control variables. A same-user child receives the rest of the
/// supervisor environment. The prefix match is case-insensitive so a Windows
/// environment block cannot keep `dd_pm_*` under a different spelling.
fn is_supervisor_control_var(name: &str) -> bool {
    const PREFIX: &str = "DD_PM_";
    let has_prefix = name.len() >= PREFIX.len()
        && name.as_bytes()[..PREFIX.len()].eq_ignore_ascii_case(PREFIX.as_bytes());
    has_prefix
        && !CHILD_VISIBLE_CONTROL_VARS
            .iter()
            .any(|allowed| name.eq_ignore_ascii_case(allowed))
}

fn collect_same_user_env(
    vars: impl IntoIterator<Item = (OsString, OsString)>,
) -> Vec<(String, String)> {
    vars.into_iter()
        .filter_map(|(name, value)| {
            let name = name.into_string().ok()?;
            if is_supervisor_control_var(&name) {
                return None;
            }
            Some((name, value.into_string().ok()?))
        })
        .collect()
}

fn collect_inherited_env(
    vars: impl IntoIterator<Item = (OsString, OsString)>,
    prefixes: &[String],
    exact_names: &[String],
) -> Vec<(String, String)> {
    vars.into_iter()
        .filter_map(|(name, value)| {
            let name = name.into_string().ok()?;
            let matches = prefixes.iter().any(|prefix| name.starts_with(prefix))
                || exact_names.contains(&name);
            if !matches {
                return None;
            }
            Some((name, value.into_string().ok()?))
        })
        .collect()
}

fn env_list(name: &str) -> Vec<String> {
    std::env::var(name)
        .unwrap_or_default()
        .split(',')
        .map(str::trim)
        .filter(|value| !value.is_empty())
        .map(str::to_string)
        .collect()
}

#[cfg(all(test, unix))]
mod inherited_env_tests {
    use super::collect_inherited_env;
    use std::ffi::OsString;
    use std::os::unix::ffi::OsStringExt;

    #[test]
    fn inherited_env_skips_non_unicode_entries() {
        let vars = [
            (OsString::from_vec(vec![0xff]), OsString::from("value")),
            (OsString::from("DD_BAD"), OsString::from_vec(vec![0xff])),
            (OsString::from("DD_GOOD"), OsString::from("value")),
        ];

        assert_eq!(
            collect_inherited_env(vars, &["DD_".to_string()], &[]),
            vec![("DD_GOOD".to_string(), "value".to_string())]
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::ProcessConfig;
    use std::ffi::OsString;

    #[test]
    fn same_user_env_drops_supervisor_control_vars() {
        let vars = [
            (OsString::from("AWS_ROLE_ARN"), OsString::from("role")),
            (OsString::from("DD_PM_CONFIG_DIR"), OsString::from("/etc")),
            (
                OsString::from("dd_pm_socket_path"),
                OsString::from("/tmp/sock"),
            ),
            (OsString::from("SSL_CERT_DIR"), OsString::from("/certs")),
        ];

        assert_eq!(
            collect_same_user_env(vars),
            vec![
                ("AWS_ROLE_ARN".to_string(), "role".to_string()),
                ("dd_pm_socket_path".to_string(), "/tmp/sock".to_string()),
                ("SSL_CERT_DIR".to_string(), "/certs".to_string()),
            ]
        );
    }

    #[test]
    fn from_config_collects_environment_file_vars() {
        let dir = tempfile::tempdir().unwrap();
        let env_file = dir.path().join("env");
        std::fs::write(&env_file, "EXIT_CODE=42\n").unwrap();

        let config = ProcessConfig {
            environment_file: Some(env_file.to_str().unwrap().to_string()),
            ..Default::default()
        };

        let request = SpawnRequest::from_config("envfile", &config, false).unwrap();
        assert!(
            request
                .env
                .iter()
                .any(|(k, v)| k == "EXIT_CODE" && v == "42"),
            "environment_file vars must be included in spawn env: {:?}",
            request.env
        );
    }

    #[test]
    fn a_stop_during_setup_refuses_the_request() {
        let config = ProcessConfig {
            command: "/bin/true".to_string(),
            ..Default::default()
        };

        let _stop = crate::stop::testing::force_stop();
        let result = SpawnRequest::from_config("stopped", &config, false);

        let Err(err) = result else {
            panic!("a stop during setup must refuse the spawn");
        };
        assert!(
            crate::stop::io_kinds(&err).any(|k| k == ErrorKind::Interrupted),
            "{err:#}"
        );
        assert!(
            format!("{err:#}").contains("preparing the process"),
            "{err:#}"
        );
    }

    #[test]
    fn from_config_fails_when_env_references_unresolvable_ipc_cert_path() {
        // Relies on no test in the crate filling the process-wide cache through the real resolver.
        let _env = IpcCertEnv::set(None, Some("ENC[cert_path]"));

        let cases = [
            (
                ProcessConfig {
                    command: "/bin/true".to_string(),
                    environment_file: Some("${DD_PM_IPC_CERT_FILE_PATH}".to_string()),
                    ..Default::default()
                },
                "failed to resolve environment_file path",
            ),
            (
                ProcessConfig {
                    command: "/bin/true".to_string(),
                    environment_file: Some("-${DD_PM_IPC_CERT_FILE_PATH}".to_string()),
                    ..Default::default()
                },
                "failed to resolve environment_file path",
            ),
            (
                ProcessConfig {
                    command: "/bin/true".to_string(),
                    env: [("K".to_string(), "${DD_PM_IPC_CERT_FILE_PATH}".to_string())]
                        .into_iter()
                        .collect(),
                    ..Default::default()
                },
                "failed to expand env var K",
            ),
            (
                ProcessConfig {
                    command: "/bin/true".to_string(),
                    env: [(
                        "OPT".to_string(),
                        "-${DD_PM_IPC_CERT_FILE_PATH}".to_string(),
                    )]
                    .into_iter()
                    .collect(),
                    ..Default::default()
                },
                "failed to expand env var OPT",
            ),
        ];

        for (config, expected) in cases {
            let Err(err) = SpawnRequest::from_config("svc", &config, false) else {
                panic!("expected spawn failure for {expected}");
            };
            let message = format!("{err:#}");
            assert!(
                message.contains(expected),
                "expected {expected:?} in: {message}"
            );
            assert!(
                message.contains("secret handle"),
                "expected secret handle cause in: {message}"
            );
        }
    }

    #[test]
    fn an_unreadable_optional_environment_file_fails_the_spawn() {
        let dir = tempfile::tempdir().unwrap();
        let config = ProcessConfig {
            environment_file: Some(format!("-{}", dir.path().display())),
            ..Default::default()
        };
        let Err(err) = SpawnRequest::from_config("opt", &config, false) else {
            panic!("an unreadable optional file must fail the spawn");
        };
        assert!(
            format!("{err:#}").contains("failed to read environment file"),
            "{err:#}"
        );

        #[cfg(unix)]
        {
            // A symlink loop makes Path::exists() return false even as root, so it verifies that
            // only ErrorKind::NotFound skips an optional environment file.
            let a = dir.path().join("a");
            let b = dir.path().join("b");
            std::os::unix::fs::symlink(&b, &a).unwrap();
            std::os::unix::fs::symlink(&a, &b).unwrap();
            let config = ProcessConfig {
                environment_file: Some(format!("-{}", a.display())),
                ..Default::default()
            };
            let Err(err) = SpawnRequest::from_config("opt-loop", &config, false) else {
                panic!("a symlink loop in an optional file must fail the spawn");
            };
            assert!(
                format!("{err:#}").contains("failed to read environment file"),
                "{err:#}"
            );
        }
    }

    #[cfg(unix)]
    #[test]
    fn a_fifo_environment_file_fails_the_spawn_without_waiting_for_a_writer() {
        let dir = tempfile::tempdir().unwrap();
        let fifo = dir.path().join("env.fifo");
        crate::test_helpers::make_fifo(&fifo);
        for raw in [fifo.display().to_string(), format!("-{}", fifo.display())] {
            let config = ProcessConfig {
                command: "/bin/true".to_string(),
                environment_file: Some(raw.clone()),
                ..Default::default()
            };
            let (tx, rx) = std::sync::mpsc::channel();
            std::thread::spawn(move || {
                let _ = tx.send(SpawnRequest::from_config("fifo", &config, false).map(|_| ()));
            });
            let result = rx
                .recv_timeout(std::time::Duration::from_secs(5))
                .unwrap_or_else(|_| panic!("{raw}: a FIFO must not wait for a writer"));
            let err = result.expect_err("a FIFO environment file must fail the spawn");
            assert!(
                format!("{err:#}").contains("failed to read environment file"),
                "{raw}: {err:#}"
            );
        }
    }

    #[test]
    fn a_stalled_optional_environment_file_fails_the_spawn() {
        let path = std::path::Path::new("/unused/stalled-env");
        let _stall = crate::stop::testing::stall(path);
        let config = ProcessConfig {
            environment_file: Some(format!("-{}", path.display())),
            ..Default::default()
        };
        let Err(err) = SpawnRequest::from_config("stalled", &config, false) else {
            panic!("a stalled read must fail the spawn");
        };
        assert!(
            crate::stop::io_kinds(&err).any(|k| k == ErrorKind::TimedOut),
            "{err:#}"
        );
        let message = format!("{err:#}");
        assert!(
            message.contains("failed to read environment file"),
            "{message}"
        );
        assert!(message.contains("no result within"), "{message}");
    }

    fn par_config() -> ProcessConfig {
        ProcessConfig {
            command: "/bin/true".to_string(),
            args: vec![
                "--ipc-cert-file".to_string(),
                "${DD_PM_IPC_CERT_FILE_PATH}".to_string(),
            ],
            ..Default::default()
        }
    }

    /// Sets the two IPC cert path variables for one test and restores the originals on
    /// drop, even when the test panics. Holds `test_env_guard`'s lock for the duration.
    struct IpcCertEnv {
        saved: [(&'static str, Option<OsString>); 2],
        _guard: crate::config_gate::TestEnvGuard,
    }

    impl IpcCertEnv {
        const SUPERVISOR: &'static str = "DD_PM_IPC_CERT_FILE_PATH";
        const AGENT: &'static str = "DD_IPC_CERT_FILE_PATH";

        fn set(supervisor: Option<&str>, agent: Option<&str>) -> Self {
            let guard = crate::config_gate::test_env_guard();
            let saved = [Self::SUPERVISOR, Self::AGENT].map(|name| (name, std::env::var_os(name)));
            for (name, value) in [(Self::SUPERVISOR, supervisor), (Self::AGENT, agent)] {
                // SAFETY: test_env_guard holds the lock that serializes env changes.
                unsafe {
                    match value {
                        Some(value) => std::env::set_var(name, value),
                        None => std::env::remove_var(name),
                    }
                }
            }
            Self {
                saved,
                _guard: guard,
            }
        }
    }

    impl Drop for IpcCertEnv {
        fn drop(&mut self) {
            for (name, value) in &self.saved {
                // SAFETY: `_guard` is dropped after this, so its lock is still held.
                unsafe {
                    match value {
                        Some(value) => std::env::set_var(name, value),
                        None => std::env::remove_var(name),
                    }
                }
            }
        }
    }

    #[test]
    fn from_config_expands_the_ipc_cert_path() {
        let _env = IpcCertEnv::set(Some("/etc/datadog-agent/cert.pem"), None);
        let request = SpawnRequest::from_config("par", &par_config(), false).unwrap();
        assert_eq!(
            request.args(),
            ["--ipc-cert-file", "/etc/datadog-agent/cert.pem"]
        );
    }

    #[test]
    fn from_config_fails_when_the_ipc_cert_path_is_a_secret_handle() {
        // An ENC[...] handle makes the resolver refuse to guess. This relies on no test in
        // the crate filling the process-wide cache through the real resolver.
        let _env = IpcCertEnv::set(None, Some("ENC[cert_path]"));
        let Err(err) = SpawnRequest::from_config("par", &par_config(), false) else {
            panic!("an unresolved cert path must fail the spawn");
        };
        let message = format!("{err:#}");
        assert!(
            message.contains("[par] cannot expand the process command line"),
            "the error must name the process: {message}"
        );
        assert!(
            message.contains("secret handle"),
            "unexpected error: {message}"
        );
    }

    #[test]
    fn from_config_env_overrides_environment_file() {
        let dir = tempfile::tempdir().unwrap();
        let env_file = dir.path().join("env");
        std::fs::write(&env_file, "MY_VAR=from_file\n").unwrap();

        let config = ProcessConfig {
            environment_file: Some(env_file.to_str().unwrap().to_string()),
            env: [("MY_VAR".to_string(), "overridden".to_string())]
                .into_iter()
                .collect(),
            ..Default::default()
        };

        let request = SpawnRequest::from_config("override", &config, false).unwrap();
        assert_eq!(
            request
                .env
                .iter()
                .rev()
                .find(|(k, _)| k == "MY_VAR")
                .map(|(_, v)| v.as_str()),
            Some("overridden")
        );
    }
}
