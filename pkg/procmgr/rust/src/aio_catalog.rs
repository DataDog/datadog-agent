// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Parse tests for the all-in-one `processes.d/aio` catalog.
//!
//! Bazel does not keep symlink identity or git file mode, so the test does not check them.

use crate::config::{ProcessConfig, RestartPolicy, load_configs};
use std::collections::HashMap;
use std::fs;
use std::path::{Path, PathBuf};

// The only shipped processes that pin PATH: the split-mode Private Action Runner pair. The action
// executor runs user-supplied scripts, so their PATH leaves out /opt/datadog-agent/bin/agent, and
// par-control (the control plane) matches it. Every other process, including the datadog-agent-par
// monolith, inherits the container PATH, as under s6.
const NARROW_PATH_PROCESSES: &[&str] =
    &["datadog-agent-action-executor", "datadog-agent-par-control"];
const NARROW_PATH_ENV: &str =
    "/opt/datadog-agent/embedded/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin";

const AGENT_BIN: &str = "/opt/datadog-agent/bin/agent/agent";
const TRACE_LOADER: &str = "/opt/datadog-agent/embedded/bin/trace-loader";
const TRACE_AGENT: &str = "/opt/datadog-agent/embedded/bin/trace-agent";
const PROCESS_AGENT: &str = "/opt/datadog-agent/embedded/bin/process-agent";
const SYSTEM_PROBE: &str = "/opt/datadog-agent/embedded/bin/system-probe";
const SECURITY_AGENT: &str = "/opt/datadog-agent/embedded/bin/security-agent";
const OTEL_AGENT: &str = "/opt/datadog-agent/embedded/bin/otel-agent";
const DATA_PLANE: &str = "/opt/datadog-agent/embedded/bin/agent-data-plane";
const PAR_CONTROL: &str = "/opt/datadog-agent/embedded/bin/par-control";
const PRIVATE_ACTION_RUNNER: &str = "/opt/datadog-agent/embedded/bin/privateactionrunner";

const ENTRYPOINT_DEFAULT: &str =
    include_str!("../../../../Dockerfiles/agent/entrypoint.d/_default");
const ENTRYPOINT_PRIVATE_ACTION_RUNNER: &str =
    include_str!("../../../../Dockerfiles/agent/entrypoint.d/privateactionrunner");
const ENTRYPOINT_PROCMGR_ALL_IN_ONE: &str =
    include_str!("../../../../Dockerfiles/agent/entrypoint.d/procmgr-all-in-one");
const ENTRYPOINT_S6_ALL_IN_ONE: &str =
    include_str!("../../../../Dockerfiles/agent/entrypoint.d/s6-all-in-one");
const AGENT_DOCKERFILE: &str = include_str!("../../../../Dockerfiles/agent/Dockerfile");
const ENTRYPOINT_LAUNCHER: &str = include_str!("../../../../Dockerfiles/agent/entrypoint.sh");

const TOP_LEVEL_YAMLS: &[&str] = &[
    "datadog-agent-action-executor.yaml",
    "datadog-agent-par-control.yaml",
];

const AIO_YAMLS: &[&str] = &[
    "datadog-agent-action-executor.yaml",
    "datadog-agent-data-plane.yaml",
    "datadog-agent-otel.yaml",
    "datadog-agent-par-control.yaml",
    "datadog-agent-par.yaml",
    "datadog-agent-process.yaml",
    "datadog-agent-security.yaml",
    "datadog-agent-sysprobe.yaml",
    "datadog-agent-trace.yaml",
    "datadog-agent.yaml",
];

const CATALOG: &[(&str, &str)] = &[
    (
        "datadog-agent.yaml",
        include_str!("../../../../Dockerfiles/agent/processes.d/aio/datadog-agent.yaml"),
    ),
    (
        "datadog-agent-trace.yaml",
        include_str!("../../../../Dockerfiles/agent/processes.d/aio/datadog-agent-trace.yaml"),
    ),
    (
        "datadog-agent-process.yaml",
        include_str!("../../../../Dockerfiles/agent/processes.d/aio/datadog-agent-process.yaml"),
    ),
    (
        "datadog-agent-sysprobe.yaml",
        include_str!("../../../../Dockerfiles/agent/processes.d/aio/datadog-agent-sysprobe.yaml"),
    ),
    (
        "datadog-agent-security.yaml",
        include_str!("../../../../Dockerfiles/agent/processes.d/aio/datadog-agent-security.yaml"),
    ),
    (
        "datadog-agent-otel.yaml",
        include_str!("../../../../Dockerfiles/agent/processes.d/aio/datadog-agent-otel.yaml"),
    ),
    (
        "datadog-agent-data-plane.yaml",
        include_str!("../../../../Dockerfiles/agent/processes.d/aio/datadog-agent-data-plane.yaml"),
    ),
    (
        "datadog-agent-par-control.yaml",
        include_str!(
            "../../../../Dockerfiles/agent/processes.d/aio/datadog-agent-par-control.yaml"
        ),
    ),
    (
        "datadog-agent-par.yaml",
        include_str!("../../../../Dockerfiles/agent/processes.d/aio/datadog-agent-par.yaml"),
    ),
];

const AUXILIARIES: &[&str] = &[
    "datadog-agent-trace",
    "datadog-agent-process",
    "datadog-agent-sysprobe",
    "datadog-agent-security",
    "datadog-agent-otel",
    "datadog-agent-data-plane",
    "datadog-agent-par",
];

fn load_shipped_catalog() -> HashMap<String, ProcessConfig> {
    let dir = tempfile::tempdir().expect("tempdir");
    for (name, body) in CATALOG {
        fs::write(dir.path().join(name), body).unwrap_or_else(|err| {
            panic!("write {name}: {err}");
        });
    }
    let catalog = load_configs(dir.path()).expect("aio catalog parses");
    assert!(
        catalog.invalid.is_empty(),
        "invalid aio configs: {:?}",
        catalog
            .invalid
            .iter()
            .map(|entry| format!("{}: {}", entry.name, entry.error))
            .collect::<Vec<_>>()
    );
    catalog
        .processes
        .into_iter()
        .map(|process| (process.name, process.config))
        .collect()
}

fn assert_shared_stdio(config: &ProcessConfig) {
    assert_eq!(config.stdout, "inherit");
    assert_eq!(config.stderr, "inherit");
    assert!(config.after.is_empty(), "after: {:?}", config.after);
    assert!(config.before.is_empty(), "before: {:?}", config.before);
    assert_eq!(config.stop_timeout, None);
    assert!(config.auto_start);
}

#[test]
fn aio_catalog_parses_with_load_configs() {
    let configs = load_shipped_catalog();
    assert_eq!(configs.len(), CATALOG.len());
}

#[test]
fn aio_core_agent_is_the_critical_process() {
    let configs = load_shipped_catalog();
    let core = configs.get("datadog-agent").expect("datadog-agent");

    assert_eq!(core.restart, RestartPolicy::Never);
    assert!(core.exit_with_supervisor);
    assert_eq!(core.command, AGENT_BIN);
    assert_eq!(core.args, ["run"]);
    assert_eq!(core.condition_path_exists, None);
    assert!(core.condition_config_any.is_empty());
    assert!(core.condition_config_none.is_empty());
    assert_eq!(core.restart_sec, None);
    assert_shared_stdio(core);

    let critical: Vec<_> = configs
        .iter()
        .filter(|(_, config)| config.exit_with_supervisor)
        .map(|(name, _)| name.as_str())
        .collect();
    assert_eq!(critical, ["datadog-agent"]);
}

#[test]
fn aio_auxiliaries_restart_on_failure() {
    let configs = load_shipped_catalog();

    for name in AUXILIARIES {
        let config = configs
            .get(*name)
            .unwrap_or_else(|| panic!("missing {name}"));
        assert_eq!(config.restart, RestartPolicy::OnFailure, "{name} restart");
        assert_eq!(config.restart_sec, Some(2.0), "{name} restart_sec");
        assert_eq!(
            config.start_limit_interval_sec,
            Some(10),
            "{name} start_limit_interval_sec"
        );
        assert_eq!(
            config.start_limit_burst,
            Some(5),
            "{name} start_limit_burst"
        );
        assert!(
            !config.exit_with_supervisor,
            "{name} must not exit with the supervisor"
        );
        assert!(
            config.command.starts_with('/'),
            "{name} command is not absolute: {}",
            config.command
        );
        assert_shared_stdio(config);
    }
}

#[test]
fn aio_optional_binaries_require_condition_path_exists() {
    let configs = load_shipped_catalog();
    for (name, path) in [
        ("datadog-agent-otel", OTEL_AGENT),
        ("datadog-agent-data-plane", DATA_PLANE),
        ("datadog-agent-sysprobe", SYSTEM_PROBE),
    ] {
        let config = configs
            .get(name)
            .unwrap_or_else(|| panic!("missing {name}"));
        assert_eq!(
            config.condition_path_exists.as_deref(),
            Some(path),
            "{name} condition_path_exists"
        );
    }
}

#[test]
fn aio_par_control_skips_when_the_binary_is_absent() {
    let configs = load_shipped_catalog();
    let par_control = configs
        .get("datadog-agent-par-control")
        .expect("par-control");
    assert_eq!(
        par_control.condition_path_exists.as_deref(),
        Some(PAR_CONTROL)
    );
    assert_eq!(par_control.stop_timeout, Some(70));
    assert_eq!(
        par_control
            .condition_config_any
            .iter()
            .flat_map(|file| file.keys.iter().map(String::as_str))
            .collect::<Vec<_>>(),
        ["private_action_runner.split_enabled"]
    );
    assert_eq!(
        par_control
            .condition_config_none
            .iter()
            .flat_map(|file| file.keys.iter().map(String::as_str))
            .collect::<Vec<_>>(),
        ["fips.enabled"]
    );
    assert_eq!(
        par_control
            .env
            .get("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED")
            .map(String::as_str),
        Some("true")
    );
}

#[test]
fn aio_private_action_runner_monolith_is_gated_on_enabled() {
    let configs = load_shipped_catalog();
    let monolith = configs.get("datadog-agent-par").expect("par monolith");

    assert_eq!(monolith.command, PRIVATE_ACTION_RUNNER);
    assert_eq!(
        monolith.args,
        ["run", "--cfgpath=/etc/datadog-agent/datadog.yaml"]
    );
    assert_eq!(
        monolith.condition_path_exists.as_deref(),
        Some(PRIVATE_ACTION_RUNNER)
    );
    assert_eq!(
        monolith
            .condition_config_any
            .iter()
            .flat_map(|file| file.keys.iter().map(String::as_str))
            .collect::<Vec<_>>(),
        ["private_action_runner.enabled"]
    );
    assert!(
        monolith.condition_config_none.is_empty(),
        "the monolith starts whenever PAR is enabled and stands down itself in split mode"
    );
    assert!(!monolith.exit_with_supervisor);
    let enabled_gated = monolith.condition_config_any.iter().any(|file| {
        file.keys
            .iter()
            .any(|key| key == "private_action_runner.enabled")
    });
    assert!(
        monolith.auto_start && enabled_gated,
        "monolith is not auto_start unless private_action_runner.enabled is present"
    );
}

#[test]
fn aio_commands_match_s6_run_scripts() {
    let configs = load_shipped_catalog();

    let trace = configs.get("datadog-agent-trace").unwrap();
    assert_eq!(trace.command, TRACE_LOADER);
    assert_eq!(
        trace.args,
        [
            "/etc/datadog-agent/datadog.yaml",
            TRACE_AGENT,
            "--config=/etc/datadog-agent/datadog.yaml",
        ]
    );
    assert_eq!(trace.condition_path_exists.as_deref(), Some(TRACE_AGENT));

    let process = configs.get("datadog-agent-process").unwrap();
    assert_eq!(process.command, PROCESS_AGENT);
    assert_eq!(process.args, ["--cfgpath=/etc/datadog-agent/datadog.yaml"]);
    assert_eq!(
        process.condition_path_exists.as_deref(),
        Some(PROCESS_AGENT)
    );

    let sysprobe = configs.get("datadog-agent-sysprobe").unwrap();
    assert_eq!(sysprobe.command, SYSTEM_PROBE);
    assert_eq!(
        sysprobe.args,
        ["run", "--config=/etc/datadog-agent/system-probe.yaml"]
    );
    let sysprobe_keys: Vec<&str> = sysprobe
        .condition_config_any
        .iter()
        .flat_map(|file| file.keys.iter().map(String::as_str))
        .collect();
    assert!(
        !sysprobe_keys.contains(&"windows_crash_detection.enabled"),
        "windows_crash_detection.enabled is Windows-only: {sysprobe_keys:?}"
    );
    assert_eq!(
        sysprobe
            .condition_config_none
            .iter()
            .flat_map(|file| file.keys.iter().map(String::as_str))
            .collect::<Vec<_>>(),
        ["system_probe_config.external"]
    );

    let security = configs.get("datadog-agent-security").unwrap();
    assert_eq!(security.command, SECURITY_AGENT);
    assert_eq!(
        security.args,
        [
            "start",
            "-c=/etc/datadog-agent/datadog.yaml",
            "--sysprobe-config=/etc/datadog-agent/system-probe.yaml",
        ]
    );
    assert_eq!(
        security.condition_path_exists.as_deref(),
        Some(SECURITY_AGENT)
    );
    assert_eq!(
        security
            .condition_config_any
            .iter()
            .flat_map(|file| file.keys.iter().map(String::as_str))
            .collect::<Vec<_>>(),
        [
            "compliance_config.enabled",
            "runtime_security_config.enabled",
        ]
    );

    let otel = configs.get("datadog-agent-otel").unwrap();
    assert_eq!(otel.command, OTEL_AGENT);
    assert_eq!(
        otel.args,
        ["--config", "/etc/datadog-agent/otel-config.yaml"]
    );

    let data_plane = configs.get("datadog-agent-data-plane").unwrap();
    assert_eq!(data_plane.command, DATA_PLANE);
    assert_eq!(
        data_plane.args,
        ["--config", "/etc/datadog-agent/datadog.yaml", "run"]
    );
    assert!(
        !data_plane.args.iter().any(|arg| arg == "--pidfile"),
        "s6 does not pass --pidfile: {:?}",
        data_plane.args
    );
}

fn catalog_yaml_files() -> (Vec<PathBuf>, Vec<PathBuf>) {
    #[cfg(bazel)]
    {
        fn resolve(var: &str) -> Vec<PathBuf> {
            let raw = std::env::var(var).unwrap_or_else(|err| panic!("{var} must be set: {err}"));
            let runfiles = runfiles::Runfiles::create()
                .expect("catalog YAML is a runfile, so this test needs `bazel test`");
            let repo = option_env!("REPOSITORY_NAME").unwrap_or("");
            raw.split_whitespace()
                .map(|marker| {
                    runfiles
                        .rlocation_from(marker, repo)
                        .unwrap_or_else(|| panic!("no runfile for {marker}"))
                })
                .collect()
        }
        (resolve("DD_AIO_TOP_LEVEL_YAMLS"), resolve("DD_AIO_YAMLS"))
    }
    #[cfg(not(bazel))]
    {
        // rules_rust rejects CARGO_MANIFEST_DIR under --cfg=bazel, so it stays here.
        let processes_d = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
            .join("../../../Dockerfiles/agent/processes.d");
        fn yaml_files(dir: &PathBuf) -> Vec<PathBuf> {
            let mut files = Vec::new();
            for entry in
                fs::read_dir(dir).unwrap_or_else(|err| panic!("read {}: {err}", dir.display()))
            {
                let entry = entry.expect("dir entry");
                let path = entry.path();
                if path.extension().is_some_and(|ext| ext == "yaml") {
                    files.push(path);
                }
            }
            files
        }
        (
            yaml_files(&processes_d),
            yaml_files(&processes_d.join("aio")),
        )
    }
}

fn sorted_file_names(files: &[PathBuf]) -> Vec<String> {
    let mut names: Vec<_> = files
        .iter()
        .map(|path| {
            path.file_name()
                .unwrap_or_else(|| panic!("{} has no file name", path.display()))
                .to_string_lossy()
                .into_owned()
        })
        .collect();
    names.sort();
    names
}

fn file_name(path: &Path) -> String {
    path.file_name()
        .unwrap_or_else(|| panic!("{} has no file name", path.display()))
        .to_string_lossy()
        .into_owned()
}

fn read_by_name(files: &[PathBuf]) -> HashMap<String, Vec<u8>> {
    files
        .iter()
        .map(|path| {
            let bytes =
                fs::read(path).unwrap_or_else(|err| panic!("read {}: {err}", path.display()));
            (file_name(path), bytes)
        })
        .collect()
}

/// Windows checks a symlink out as a file holding its target path, `aio/<name>`.
fn symlink_checkout_bytes(
    bytes: &[u8],
    name: &str,
    aio_bytes: &HashMap<String, Vec<u8>>,
) -> Option<Vec<u8>> {
    let text = std::str::from_utf8(bytes).ok()?.trim();
    if text.contains('\n') || text.contains(':') {
        return None;
    }
    let forward = format!("aio/{name}");
    let backward = format!("aio\\{name}");
    if text != forward && text != backward {
        return None;
    }
    aio_bytes.get(name).cloned()
}

fn read_top_level(
    files: &[PathBuf],
    aio_bytes: &HashMap<String, Vec<u8>>,
) -> HashMap<String, Vec<u8>> {
    files
        .iter()
        .map(|path| {
            let name = file_name(path);
            let bytes =
                fs::read(path).unwrap_or_else(|err| panic!("read {}: {err}", path.display()));
            let bytes = symlink_checkout_bytes(&bytes, &name, aio_bytes).unwrap_or(bytes);
            (name, bytes)
        })
        .collect()
}

#[test]
fn symlink_checkout_text_resolves_to_the_aio_file() {
    let name = "datadog-agent-action-executor.yaml";
    let aio = HashMap::from([(name.to_string(), b"description: executor\n".to_vec())]);
    let link = format!("aio/{name}");
    assert_eq!(
        symlink_checkout_bytes(link.as_bytes(), name, &aio).as_deref(),
        Some(b"description: executor\n".as_slice())
    );
    let windows = format!("aio\\{name}");
    assert_eq!(
        symlink_checkout_bytes(windows.as_bytes(), name, &aio).as_deref(),
        Some(b"description: executor\n".as_slice())
    );
    assert!(symlink_checkout_bytes(b"description: executor\n", name, &aio).is_none());
    assert!(symlink_checkout_bytes(b"aio/other.yaml", name, &aio).is_none());
}

fn stage_named_bytes(files: &HashMap<String, Vec<u8>>) -> tempfile::TempDir {
    let dir = tempfile::tempdir().expect("tempdir");
    for (name, bytes) in files {
        fs::write(dir.path().join(name), bytes).unwrap_or_else(|err| panic!("write {name}: {err}"));
    }
    dir
}

#[test]
fn aio_directory_keeps_par_beside_the_new_catalog() {
    let (top_files, aio_files) = catalog_yaml_files();
    assert_eq!(sorted_file_names(&top_files), TOP_LEVEL_YAMLS);
    assert_eq!(sorted_file_names(&aio_files), AIO_YAMLS);

    let aio_bytes = read_by_name(&aio_files);
    let top_bytes = read_top_level(&top_files, &aio_bytes);
    for name in TOP_LEVEL_YAMLS {
        assert_eq!(
            top_bytes.get(*name),
            aio_bytes.get(*name),
            "{name} must match aio/{name}"
        );
    }

    let top_dir = stage_named_bytes(&top_bytes);
    let aio_dir = stage_named_bytes(&aio_bytes);

    let top = load_configs(top_dir.path()).expect("top-level processes.d parses");
    assert!(top.invalid.is_empty());
    let mut top_names: Vec<_> = top
        .processes
        .iter()
        .map(|process| process.name.as_str())
        .collect();
    top_names.sort_unstable();
    assert_eq!(
        top_names,
        ["datadog-agent-action-executor", "datadog-agent-par-control",]
    );
    let par_control = top
        .processes
        .iter()
        .find(|process| process.name == "datadog-agent-par-control")
        .expect("par-control");
    assert_eq!(
        par_control.config.condition_path_exists.as_deref(),
        Some(PAR_CONTROL),
        "par-control must be skipped when the FIPS image omits the binary"
    );

    let catalog = load_configs(aio_dir.path()).expect("aio directory parses");
    assert!(catalog.invalid.is_empty());
    for process in &catalog.processes {
        let path = process.config.env.get("PATH").map(String::as_str);
        if NARROW_PATH_PROCESSES.contains(&process.name.as_str()) {
            assert_eq!(
                path,
                Some(NARROW_PATH_ENV),
                "{} keeps its narrow PATH",
                process.name
            );
        } else {
            assert_eq!(
                path, None,
                "{} must not pin PATH: it inherits the container PATH",
                process.name
            );
        }
    }
    let mut names: Vec<_> = catalog
        .processes
        .iter()
        .map(|process| process.name.as_str())
        .collect();
    names.sort_unstable();
    assert_eq!(
        names,
        [
            "datadog-agent",
            "datadog-agent-action-executor",
            "datadog-agent-data-plane",
            "datadog-agent-otel",
            "datadog-agent-par",
            "datadog-agent-par-control",
            "datadog-agent-process",
            "datadog-agent-security",
            "datadog-agent-sysprobe",
            "datadog-agent-trace",
        ]
    );

    let executor = catalog
        .processes
        .iter()
        .find(|process| process.name == "datadog-agent-action-executor")
        .expect("action-executor");
    assert!(
        !executor.config.auto_start,
        "action-executor stays on demand"
    );

    // Both read the cert path from DD_PM_IPC_CERT_FILE_PATH, not the Agent setting.
    for name in ["datadog-agent-par-control", "datadog-agent-action-executor"] {
        let process = catalog
            .processes
            .iter()
            .find(|process| process.name == name)
            .unwrap_or_else(|| panic!("{name}"));
        let flag = process
            .config
            .args
            .iter()
            .position(|arg| arg == "--ipc-cert-file")
            .unwrap_or_else(|| panic!("{name} has no --ipc-cert-file"));
        assert_eq!(
            process.config.args.get(flag + 1).map(String::as_str),
            Some("${DD_PM_IPC_CERT_FILE_PATH}"),
            "{name} ipc cert argument"
        );
    }
    for (name, body) in &aio_bytes {
        assert!(
            !String::from_utf8_lossy(body).contains("${DD_IPC_CERT_FILE_PATH}"),
            "{name} must not read the Agent setting name"
        );
    }
}

#[test]
fn procmgr_all_in_one_entrypoint_runs_cont_init_then_dd_procmgrd() {
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE;
    assert!(script.contains("set -euo pipefail"));
    // The entrypoint stages executable copies, since shipped scripts are mode 0644.
    assert!(
        !script.contains("/*.sh"),
        "a .sh-only glob skips customer scripts that have another suffix"
    );
    let code_lines: Vec<&str> = script
        .lines()
        .map(str::trim)
        .filter(|line| !line.is_empty() && !line.starts_with('#'))
        .collect();
    assert!(
        code_lines
            .iter()
            .all(|line| !line.split_whitespace().any(|word| word == "bash")),
        "run every regular file by its own shebang, not bash"
    );
    let pos = |needle: &str| {
        code_lines
            .iter()
            .position(|line| *line == needle)
            .unwrap_or_else(|| panic!("missing line: {needle}"))
    };
    let mapfile_line =
        r#"mapfile -d '' inits < <(printf '%s\0' /etc/cont-init.d/* | LC_ALL=C sort -z)"#;
    let lc_all: Vec<_> = code_lines
        .iter()
        .copied()
        .filter(|line| line.contains("LC_ALL"))
        .collect();
    assert_eq!(
        lc_all,
        [mapfile_line],
        "LC_ALL is only the sort prefix, so dd-procmgrd does not inherit it"
    );
    // Compare each loop as one contiguous slice, so generic `fi` and `done` lines stay attached.
    let staging_cleanup = [
        r#"if ! remove_tree "$copy_dir"; then"#,
        r#"echo "warning: could not remove $copy_dir" >&2"#,
        "fi",
        r#"cleanup_dir="""#,
    ];
    // Use unique lines only: pos() returns the first match.
    let steps = [
        "stage_executes() {",
        r#"local probe="$1/.procmgr-exec-probe" status=1"#,
        r#"if printf '#!/bin/sh\nexit 0\n' >"$probe" && chmod 0755 "$probe" && "$probe" 2>/dev/null; then"#,
        "status=0",
        r#"rm -f "$probe""#,
        r#"return "$status""#,
        "cont_init_pid=",
        "launching=",
        "stop_requested=",
        "cleanup_dir=",
        "on_term() {",
        "trap on_term TERM INT",
        r#"trap 'trap "" TERM INT; if [[ -n "$cleanup_dir" ]]; then remove_tree "$cleanup_dir" 2>/dev/null || true; fi' EXIT"#,
        "copy_dir=",
        r#"for parent in "${TMPDIR:-/tmp}" /var/run/s6 /opt/datadog-agent/run; do"#,
        r#"echo "cannot stage /etc/cont-init.d: no writable executable directory in ${TMPDIR:-/tmp}, /var/run/s6, or /opt/datadog-agent/run" >&2"#,
        r#"printf '===== STAGING cont-init in %s =====\n' "$copy_dir""#,
        mapfile_line,
        r#"wait "$!""#,
        "selected=()",
    ];
    let positions: Vec<_> = steps.iter().map(|needle| pos(needle)).collect();
    for (index, pair) in positions.windows(2).enumerate() {
        assert!(
            pair[0] < pair[1],
            "`{}` must come before `{}`",
            steps[index],
            steps[index + 1]
        );
    }
    // The staging loop is one slice too, since `continue`, `fi` and `cleanup_dir=` repeat in it.
    let staging_loop = [
        r#"for parent in "${TMPDIR:-/tmp}" /var/run/s6 /opt/datadog-agent/run; do"#,
        r#"if ! cleanup_dir=$(mktemp -d -- "$parent/procmgr-cont-init.d.XXXXXX" 2>/dev/null); then"#,
        r#"cleanup_dir="""#,
        "continue",
        "fi",
        "candidate=$cleanup_dir",
        r#"if ! candidate_abs=$(CDPATH='' cd -P -- "$candidate" 2>/dev/null && pwd -P); then"#,
        r#"remove_tree "$candidate" 2>/dev/null || true"#,
        r#"cleanup_dir="""#,
        "continue",
        "fi",
        "candidate=$candidate_abs",
        "cleanup_dir=$candidate",
        "copy_dir=$candidate",
        r#"if chmod 0750 -- "$candidate" 2>/dev/null && stage_executes "$candidate"; then"#,
        "break",
        "fi",
        r#"remove_tree "$candidate" 2>/dev/null || true"#,
        r#"cleanup_dir="""#,
        r#"copy_dir="""#,
        "done",
    ];
    let staging_loop_at = pos(staging_loop[0]);
    assert_eq!(
        &code_lines[staging_loop_at..staging_loop_at + staging_loop.len()],
        &staging_loop[..],
        "cont-init gets its own directory per launch, resolved to an absolute path and registered for cleanup first"
    );
    // The handler is one slice, since its `fi` and `)` lines are not unique.
    let on_term_block = [
        "on_term() {",
        r#"if [[ -n "$launching" ]]; then"#,
        "stop_requested=1",
        "return",
        "fi",
        r#"trap "" TERM INT"#,
        r#"if [[ -n "$cont_init_pid" ]]; then"#,
        r#"kill -TERM -"$cont_init_pid" 2>/dev/null || kill -TERM "$cont_init_pid" 2>/dev/null || true"#,
        "(",
        "sleep 5",
        r#"kill -KILL -"$cont_init_pid" 2>/dev/null || true"#,
        r#") </dev/null >/dev/null 2>&1 &"#,
        "watchdog=$!",
        "drain_deadline=$((SECONDS + 7))",
        r#"wait "$cont_init_pid" 2>/dev/null || true"#,
        r#"while kill -0 -"$cont_init_pid" 2>/dev/null && [[ $SECONDS -lt $drain_deadline ]]; do"#,
        "sleep 0.2",
        "done",
        r#"kill -KILL "$watchdog" 2>/dev/null || true"#,
        r#"wait "$watchdog" 2>/dev/null || true"#,
        "fi",
        "exit 143",
        "}",
    ];
    let on_term_at = pos(on_term_block[0]);
    assert_eq!(
        &code_lines[on_term_at..on_term_at + on_term_block.len()],
        &on_term_block[..],
        "the TERM handler is compared as one block, so its generic lines stay in place"
    );
    let loops = [
        r#"for init in "${inits[@]}"; do"#,
        r#"if [[ -f "$init" ]]; then"#,
        r#"copy="$copy_dir/${init##*/}""#,
        r#"cp -L -- "$init" "$copy""#,
        r#"chmod 0755 "$copy""#,
        r#"selected+=("$init")"#,
        "fi",
        "done",
        r#"for init in "${selected[@]}"; do"#,
        r#"printf '===== RUNNING %s =====\n' "$init""#,
        "launching=1",
        r#"S6_KEEP_ENV=1 setsid env --default-signal=INT,QUIT /bin/sh -c 'exec "$0"' "$copy_dir/${init##*/}" <&0 &"#,
        "cont_init_pid=$!",
        "launching=",
        r#"if [[ -n "$stop_requested" ]]; then"#,
        "on_term",
        "fi",
        "status=0",
        r#"wait "$cont_init_pid" || status=$?"#,
        "cont_init_pid=",
        r#"if [[ $status -ne 0 ]]; then"#,
        r#"exit "$status""#,
        "fi",
        "done",
    ];
    let stage_at = pos(loops[0]);
    let loops_end = stage_at + loops.len();
    assert!(
        positions.last().copied().unwrap() < stage_at,
        "pick the copy dir before either loop"
    );
    assert_eq!(
        &code_lines[stage_at..loops_end],
        &loops[..],
        "the copy loop, including fi and done, must finish before the run loop"
    );
    assert_eq!(
        &code_lines[loops_end..loops_end + staging_cleanup.len()],
        &staging_cleanup[..],
        "remove the cont-init copy dir right after the run loop, because exec skips the EXIT trap"
    );
    assert!(
        !script.contains("/var/run/s6/procmgr-cont-init.d") && !script.contains("primary="),
        "the cont-init directory must not have a fixed name on the /var/run/s6 volume"
    );
    assert!(
        loops_end < pos("exec /opt/datadog-agent/embedded/bin/dd-procmgrd"),
        "both loops and the cleanup must finish before dd-procmgrd"
    );
    assert!(
        !script.contains("mkdir -p"),
        "mkdir -p would accept a leftover directory this UID cannot clean"
    );
    assert!(
        !script.contains("procmgr-cont-init.d.*"),
        "a glob would delete another container's live staging directory on a shared mount"
    );
    assert!(
        !script.contains("procmgr-processes.d.*"),
        "a glob would delete another container's live custom-service directory on a shared mount"
    );
    // A failed exec must return so the EXIT trap can remove the staging directory.
    let expected_tail = [
        "set +e",
        "shopt -s execfail",
        "exec /opt/datadog-agent/embedded/bin/dd-procmgrd",
        "status=$?",
        r#"exit "$status""#,
    ];
    assert_eq!(
        &code_lines[code_lines.len() - expected_tail.len()..],
        &expected_tail[..],
        "the script must end with set +e, execfail, exec, status, exit"
    );
    assert!(
        script.contains(r#"cp -RH --preserve=mode -- "$service_dir" "$stage""#),
        "a custom service runs from a staged copy of its directory that keeps inner links and source modes"
    );
    assert!(
        script.contains(r#"cp -L -- "$service_dir/run" "$stage/run""#),
        "run is a real copy, so its chmod never follows a link into the source"
    );
    assert!(script.contains(r#"[[ -L "$1" ]] || chmod -R u+rwX -- "$1" 2>/dev/null || true"#));
    assert!(script.contains("DD_PM_CONFIG_DIR=/opt/datadog-agent/processes.d/aio"));
    assert!(
        script.contains(
            "shipped_s6_services=\" agent data-plane otel privateactionrunner process security sysprobe trace \""
        ),
        "custom /etc/services.d directories are started, and these shipped ones are already in the catalog"
    );
    assert!(
        script.contains("restart: always") && script.contains("restart_sec: 1"),
        "a custom service restarts one second after it exits, so a failing run cannot spin"
    );
    assert!(script.contains(
        r#"DD_PM_SOCKET_PATH="${DD_PM_SOCKET_PATH:-/opt/datadog-agent/run/dd-procmgrd.sock}""#
    ));
    let cleanup_block = [
        "unset DD_PM_CLEANUP_DIR",
        "unset DD_PM_CLEANUP_TOKEN",
        r#"if [[ -n "$cleanup_dir" ]]; then"#,
        r#"if token=$(cat /proc/sys/kernel/random/uuid 2>/dev/null) && [[ -n "$token" ]]; then"#,
        r#"(umask 077 && printf '%s\n' "$token" >"$cleanup_dir/.dd-procmgr-cleanup")"#,
        r#"chmod 0600 "$cleanup_dir/.dd-procmgr-cleanup""#,
        "export DD_PM_CLEANUP_DIR=$cleanup_dir",
        "export DD_PM_CLEANUP_TOKEN=$token",
        "else",
        r#"echo "warning: could not read /proc/sys/kernel/random/uuid; leaving staging cleanup disabled" >&2"#,
        "fi",
        "fi",
    ];
    let cleanup_at = pos(cleanup_block[0]);
    assert_eq!(
        &code_lines[cleanup_at..cleanup_at + cleanup_block.len()],
        &cleanup_block[..],
        "unset both variables before the cleanup check, and export both only inside it"
    );
    assert!(
        !script.contains("IPC_CERT_FILE_PATH"),
        "an exported DD_IPC_CERT_FILE_PATH would override ipc_cert_file_path in datadog.yaml, \
         dd-procmgrd resolves the certificate path itself"
    );
    assert!(
        !script.contains("DD_PM_INHERIT_ENV"),
        "the entrypoint must not set DD_PM_INHERIT_ENV"
    );
}

#[test]
fn split_entrypoint_leaves_the_ipc_cert_path_to_dd_procmgrd() {
    let script = ENTRYPOINT_PRIVATE_ACTION_RUNNER;
    assert!(
        !script.contains("IPC_CERT_FILE_PATH"),
        "an exported DD_IPC_CERT_FILE_PATH would override ipc_cert_file_path in datadog.yaml, \
         dd-procmgrd resolves the certificate path itself"
    );
    assert!(script.contains(r#"export DD_PM_CONFIG_DIR="${processes_dir}""#));
    assert!(script.contains(r#"exec "${procmgrd}""#));
}

#[test]
fn procmgr_all_in_one_custom_services_keep_the_config_dir_placeholder() {
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE;
    // The heredoc is unquoted, so the backslash keeps the placeholder literal in the file.
    assert!(
        script.contains(r"command: '\${DD_PM_CONFIG_DIR}/services/$service_name/run'"),
        "the generated command must keep the escaped placeholder"
    );
    assert!(
        script.contains(r"working_dir: '\${DD_PM_CONFIG_DIR}/services/$service_name'"),
        "the generated working_dir must keep the escaped placeholder"
    );
    assert!(
        !script.contains("command_path") && !script.contains("workdir_path"),
        "the staging path must not be written into the generated YAML"
    );
    // A quoted heredoc would keep the backslash and leave $service_name unexpanded.
    assert!(
        script.contains(r#"cat >"$processes_dir/$service_name.yaml" <<EOF"#),
        "the custom-service heredoc must stay unquoted"
    );
    assert!(
        script.contains(
            r#"for catalog_yaml in /opt/datadog-agent/processes.d/aio/*.yaml /opt/datadog-agent/processes.d/aio/*.yml; do"#
        ),
        "staging must copy both catalog extensions"
    );
    assert!(
        script.contains(r#"[[ -e "$catalog_yaml" ]] || continue"#),
        "an unmatched *.yml glob must not abort startup"
    );
    assert!(
        script.contains(
            r#"[[ -e "$processes_dir/$service_name.yaml" || -e "$processes_dir/$service_name.yml" ]]"#
        ),
        "a custom service must not replace a .yml catalog process of the same name"
    );
    // A relative TMPDIR gives a relative path, so resolve it physically right after mktemp. The
    // raw path is registered for cleanup first, so a signal during the resolve cannot leak it,
    // and the absolute one replaces it afterwards, since the daemon only accepts absolute paths.
    // The cont-init loop has the same lines earlier, so search from this loop's mktemp on.
    let mktemp = script
        .find(r#"mktemp -d -- "$parent/procmgr-processes.d.XXXXXX""#)
        .expect("missing the custom-service mktemp");
    let after = &script[mktemp..];
    let at = |needle: &str, from: usize| {
        from + after[from..]
            .find(needle)
            .unwrap_or_else(|| panic!("missing `{needle}` in the custom-service loop"))
    };
    let first_track = at("cleanup_dir=$candidate", 0);
    let resolve = at(
        r#"if ! candidate_abs=$(CDPATH='' cd -P -- "$candidate" 2>/dev/null && pwd -P); then"#,
        first_track,
    );
    let adopt = at("candidate=$candidate_abs", resolve);
    let second_track = at("cleanup_dir=$candidate", adopt);
    assert!(
        first_track < resolve && resolve < adopt && adopt < second_track,
        "register the raw path, resolve it, then register the absolute path"
    );
    assert!(
        after[resolve..adopt].contains("cleanup_dir=\"\""),
        "a failed resolve must clear cleanup_dir after removing the directory"
    );
    // Set S6_KEEP_ENV on the service only. An export before dd-procmgrd affects every process.
    assert!(
        script.contains("stderr: inherit\nenv:\n  S6_KEEP_ENV: \"1\"\nEOF\n"),
        "the generated custom-service YAML must set S6_KEEP_ENV to the string \"1\""
    );
    assert!(
        !script.contains("export S6_KEEP_ENV"),
        "S6_KEEP_ENV must stay out of the supervisor environment"
    );
}

#[test]
fn procmgr_all_in_one_custom_service_dir_is_unique_per_launch() {
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE;
    // The directory stays in use until the daemon exits, since restarts and reloads read it.
    // A fixed name on a shared /var/run/s6 would let a second container wipe the first one's.
    assert!(
        !script.contains("/var/run/s6/procmgr-processes.d"),
        "the custom-service directory must not have a fixed name on the /var/run/s6 volume"
    );
    assert!(
        !script.contains("processes_primary"),
        "no fixed primary directory: every candidate comes from mktemp"
    );
    // The cont-init loop has the same header, so look at the custom-service section only.
    let header = r#"for parent in "${TMPDIR:-/tmp}" /var/run/s6 /opt/datadog-agent/run; do"#;
    assert_eq!(
        script.matches(header).count(),
        2,
        "cont-init and custom services both try ${{TMPDIR:-/tmp}} first, and --read-only falls back to /var/run/s6"
    );
    let custom = &script[script
        .find("    processes_dir=\n")
        .expect("the custom-service section")..];
    assert!(
        custom.contains(header),
        "the custom-service directory tries ${{TMPDIR:-/tmp}} first, so a SIGKILL leaves no leftover on a shared volume"
    );
    assert!(
        custom.contains(r#"if chmod 0755 -- "$candidate" && stage_for_configs "$candidate"; then"#),
        "mktemp makes the directory 0700, and a service that drops privileges must still search it"
    );
    assert!(
        custom.contains(r#"mkdir -m 0755 "$processes_dir/services""#),
        "the services directory must stay searchable under a restrictive umask"
    );
}

#[test]
fn procmgr_all_in_one_keeps_shipped_down_markers() {
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE;
    // The staged catalog copy is the only place a shipped down marker can take effect.
    assert!(script.contains("shipped_down+=(\"$service_name\")"));
    assert!(script.contains("${#shipped_down[@]} -gt 0"));
    assert!(
        script.contains(
            "    for parent in \"${TMPDIR:-/tmp}\" /var/run/s6 /opt/datadog-agent/run; do\n\
             \x20       # Assign straight to cleanup_dir, so a signal that arrives once mktemp has returned\n\
             \x20       # removes this directory.\n\
             \x20       if ! cleanup_dir=$(mktemp -d -- \"$parent/procmgr-processes.d.XXXXXX\" 2>/dev/null); then"
        ),
        "processes.d staging must try TMPDIR/tmp first and assign mktemp straight to cleanup_dir"
    );
    assert!(script.contains("trace) echo datadog-agent-trace ;;"));
    assert!(
        script.contains(
            "privateactionrunner) echo \"datadog-agent-par datadog-agent-par-control\" ;;"
        )
    );
    assert!(script.contains("for ext in yaml yml; do"));
    assert!(script.contains(r#"outcome=$(disable_auto_start "$target") || status=$?"#));
    // The Agent cannot be stopped this way, so its marker is ignored with a warning.
    assert!(script.contains("ignoring /etc/services.d/agent/down"));
}

/// Runs `disable_auto_start` from the real script on `file`, under the entrypoint's shell options
/// and with its status-capture pattern, after `prelude` (shell that may replace a command).
/// Returns its exit code and stdout.
#[cfg(unix)]
fn run_disable_auto_start_on(prelude: &str, file: &Path) -> (i32, String) {
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE;
    let start = script
        .find("disable_auto_start() {\n")
        .expect("the entrypoint defines disable_auto_start");
    let end = start + script[start..].find("\n}\n").expect("function end") + 3;
    let output = std::process::Command::new("bash")
        .env_remove("BASH_ENV")
        .env_remove("ENV")
        .arg("-c")
        .arg(format!(
            "set -euo pipefail\n{prelude}\n{}\nstatus=0\noutcome=$(disable_auto_start \"$1\") || status=$?\n\
             [ -n \"$outcome\" ] && echo \"$outcome\"\nexit \"$status\"",
            &script[start..end]
        ))
        .arg("bash")
        .arg(file)
        .output()
        .expect("bash runs");
    (
        output.status.code().expect("bash exits normally"),
        String::from_utf8_lossy(&output.stdout).trim().to_string(),
    )
}

/// The same on a fresh file with the given content. Also returns the file afterwards.
#[cfg(unix)]
fn run_disable_auto_start(prelude: &str, content: &str) -> (i32, String, String) {
    let dir = tempfile::tempdir().expect("tempdir");
    let file = dir.path().join("catalog.yaml");
    fs::write(&file, content).unwrap();
    let (code, out) = run_disable_auto_start_on(prelude, &file);
    (code, out, fs::read_to_string(&file).unwrap())
}

#[cfg(unix)]
#[test]
fn procmgr_all_in_one_down_marker_on_an_already_stopped_process_is_a_no_op() {
    for content in [
        "name: x\nauto_start: false\n",
        "name: x\nauto_start: false # held\n",
        "name: x\nauto_start:  false\r\n",
        "name: x\nauto_start: FALSE # x\n",
        "name: x\nauto_start: False\n",
    ] {
        let (code, out, after) = run_disable_auto_start("", content);
        assert_eq!(code, 0, "{content:?} must not abort startup");
        assert_eq!(out, "already starts stopped");
        assert_eq!(after, content);
    }
}

#[cfg(unix)]
#[test]
fn procmgr_all_in_one_down_marker_fails_on_a_file_it_cannot_edit() {
    for content in [
        "name: x\n",
        "auto_start: yes\n",
        "auto_start: true#x\n",
        "auto_start: falsey\n",
        "auto_start: tRue\n",
        "  auto_start: true\n",
    ] {
        let (code, out, after) = run_disable_auto_start("", content);
        assert_eq!(
            code, 1,
            "{content:?} must fail instead of starting the process"
        );
        assert_eq!(out, "");
        assert_eq!(after, content, "a failed edit must not touch the file");
    }
}

/// A failed rewrite must not be reported as a held process. The entrypoint calls the function
/// where errexit is off, so the function has to return the failure itself. A `sed` that exits 0
/// without editing is caught by the re-check.
#[cfg(unix)]
#[test]
fn procmgr_all_in_one_down_marker_reports_a_failed_rewrite() {
    let content = "name: x\nauto_start: true\n";
    for stub in ["sed() { return 1; }", "sed() { :; }"] {
        let (code, out, after) = run_disable_auto_start(stub, content);
        assert_eq!(code, 2, "{stub}");
        assert_eq!(
            out, "",
            "{stub}: a failed rewrite must not print a success outcome"
        );
        assert_eq!(after, content, "{stub}");
    }
}

/// A file the script cannot read is an I/O failure, not a catalog without an `auto_start` line.
#[cfg(unix)]
#[test]
fn procmgr_all_in_one_down_marker_reports_an_unreadable_file() {
    let dir = tempfile::tempdir().expect("tempdir");
    let (code, out) = run_disable_auto_start_on("", &dir.path().join("missing.yaml"));
    assert_eq!(code, 2);
    assert_eq!(out, "");
}

// The image has GNU sed, whose `-i` takes no suffix argument. BSD sed needs one.
#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_down_marker_disables_a_started_process() {
    for (content, expected) in [
        (
            "name: x\nauto_start: true\n",
            "name: x\nauto_start: false\n",
        ),
        (
            "name: x\nauto_start: true # keep\n",
            "name: x\nauto_start: false # keep\n",
        ),
        (
            "name: x\nauto_start:  true\r\n",
            "name: x\nauto_start:  false\r\n",
        ),
        (
            "name: x\nauto_start: True\n",
            "name: x\nauto_start: false\n",
        ),
    ] {
        let (code, out, after) = run_disable_auto_start("", content);
        assert_eq!(code, 0, "{content:?}");
        assert_eq!(out, "starts stopped");
        assert_eq!(after, expected);
    }
}

#[test]
fn procmgr_all_in_one_shipped_down_mappings_match_catalog() {
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE;
    let shipped = script
        .lines()
        .find_map(|line| {
            line.strip_prefix("shipped_s6_services=\" ")?
                .strip_suffix(" \"")
        })
        .expect("shipped_s6_services is defined with leading and trailing spaces");
    // Each shipped service except the Agent needs an arm, and each mapped file needs one plain auto_start line.
    for name in shipped.split_whitespace().filter(|name| *name != "agent") {
        let arm = script
            .lines()
            .map(str::trim_start)
            .find_map(|line| line.strip_prefix(&format!("{name}) echo ")))
            .unwrap_or_else(|| panic!("no shipped_catalog_stems arm for {name}"));
        let stems = arm.trim_end_matches(";;").trim().trim_matches('"');
        for stem in stems.split_whitespace() {
            let file = format!("{stem}.yaml");
            let (_, yaml) = CATALOG
                .iter()
                .find(|(catalog_name, _)| *catalog_name == file)
                .unwrap_or_else(|| panic!("{file} is mapped for {name} but not in CATALOG"));
            let count = yaml
                .lines()
                .filter(|line| *line == "auto_start: true")
                .count();
            assert_eq!(
                count, 1,
                "{file} needs exactly one plain `auto_start: true` line for the down edit"
            );
        }
    }
    // The other direction: a catalog file no arm maps would ignore its service's down marker.
    // The Agent cannot be stopped this way, and the action executor ships stopped.
    let mapped: Vec<String> = shipped
        .split_whitespace()
        .filter(|name| *name != "agent")
        .flat_map(|name| {
            let arm = script
                .lines()
                .map(str::trim_start)
                .find_map(|line| line.strip_prefix(&format!("{name}) echo ")))
                .expect("arm checked above");
            arm.trim_end_matches(";;")
                .trim()
                .trim_matches('"')
                .split_whitespace()
                .map(|stem| format!("{stem}.yaml"))
                .collect::<Vec<_>>()
        })
        .collect();
    for file in AIO_YAMLS.iter() {
        if matches!(
            *file,
            "datadog-agent.yaml" | "datadog-agent-action-executor.yaml"
        ) {
            continue;
        }
        assert!(
            mapped.iter().any(|m| m == file),
            "{file} is shipped but no shipped_catalog_stems arm maps it, so a down marker would skip it"
        );
    }
}

#[test]
fn default_entrypoint_still_execs_init() {
    assert!(ENTRYPOINT_DEFAULT.contains("exec /init"));
    assert!(
        !ENTRYPOINT_DEFAULT.contains("dd-procmgrd"),
        "_default must keep exec /init and must not exec dd-procmgrd"
    );
}

#[test]
fn s6_all_in_one_entrypoint_execs_init() {
    assert!(ENTRYPOINT_S6_ALL_IN_ONE.contains("exec /init"));
    assert!(
        !ENTRYPOINT_S6_ALL_IN_ONE.contains("dd-procmgrd"),
        "s6-all-in-one pins s6 and must not exec dd-procmgrd"
    );
}

#[test]
fn procmgr_all_in_one_entrypoint_is_installed_executable() {
    assert!(
        AGENT_DOCKERFILE
            .lines()
            .any(|line| { line.trim() == "COPY --chmod=755 entrypoint.d /opt/entrypoints" })
    );
    assert!(
        AGENT_DOCKERFILE.lines().any(|line| {
            line.trim() == r#"VOLUME ["/var/run/s6", "/opt/datadog-agent/run", "/var/log/datadog"]"#
        }),
        "Docker --read-only only writes VOLUME paths, and the all-in-one socket lives in /opt/datadog-agent/run"
    );
    assert!(
        ENTRYPOINT_LAUNCHER.contains(r#"[[ -x "$ENTRYPOINT_PATH/$ENTRYPOINT" ]]"#),
        "entrypoint.sh must exec only an executable entrypoint"
    );
}

#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_entrypoint_cleans_up_staging_on_failing_hook() {
    use std::process::Command;

    let root = tempfile::tempdir().expect("tempdir");
    let staging_parent = root.path().join("staging");
    let cont_init_dir = root.path().join("cont-init.d");
    fs::create_dir(&staging_parent).expect("create staging parent");
    fs::create_dir(&cont_init_dir).expect("create cont-init.d");

    let entrypoint = write_entrypoint_copy(root.path());

    // Non-executable on purpose: the entrypoint must stage an executable copy before running it.
    let hook = cont_init_dir.join("90-fail");
    fs::write(&hook, "#!/bin/sh\nexit 42\n").expect("write failing hook");

    let output = Command::new("bash")
        .arg(&entrypoint)
        .env_remove("BASH_ENV")
        .env_remove("ENV")
        .env("TMPDIR", &staging_parent)
        .env("TEST_CONT_INIT_DIR", &cont_init_dir)
        .output()
        .expect("run procmgr-all-in-one");

    let stdout = String::from_utf8_lossy(&output.stdout);
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert_eq!(
        output.status.code(),
        Some(42),
        "expected failing hook exit status 42, got {:?}\nstdout:\n{stdout}\nstderr:\n{stderr}",
        output.status.code()
    );
    let staging_parent_canon = fs::canonicalize(&staging_parent).expect("canonicalize staging");
    assert!(
        stdout.contains(&format!(
            "===== STAGING cont-init in {}/procmgr-cont-init.d.",
            staging_parent_canon.display()
        )),
        "entrypoint must stage inside TMPDIR\nstdout:\n{stdout}\nstderr:\n{stderr}"
    );
    assert!(
        stdout.contains(&format!("===== RUNNING {} =====", hook.display())),
        "entrypoint must run the failing hook\nstdout:\n{stdout}\nstderr:\n{stderr}"
    );
    assert!(
        !stdout.contains("===== STARTING dd-procmgrd ====="),
        "failing hook must stop before dd-procmgrd\nstdout:\n{stdout}\nstderr:\n{stderr}"
    );

    let leftovers: Vec<_> = fs::read_dir(&staging_parent)
        .expect("read staging parent")
        .collect::<Result<Vec<_>, _>>()
        .expect("collect staging entries");
    assert!(
        leftovers.is_empty(),
        "staging directory must be removed after a failing hook, found: {leftovers:?}"
    );
}

/// Writes a copy of the entrypoint that reads hooks from the directory named by the
/// `TEST_CONT_INIT_DIR` environment variable. Only the hook glob changes, so the rest of the
/// script runs as shipped. The variable keeps path text out of the script.
#[cfg(target_os = "linux")]
fn write_entrypoint_copy(dir: &Path) -> PathBuf {
    let shipped_glob = "printf '%s\\0' /etc/cont-init.d/*";
    assert_eq!(
        ENTRYPOINT_PROCMGR_ALL_IN_ONE.matches(shipped_glob).count(),
        1,
        "the hook glob must appear exactly once for the test to redirect it"
    );
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE
        .replace(shipped_glob, "printf '%s\\0' \"$TEST_CONT_INIT_DIR\"/*");
    let entrypoint = dir.join("procmgr-all-in-one");
    fs::write(&entrypoint, script).expect("write entrypoint");
    entrypoint
}

/// Reports whether `pid` has exited. A zombie has exited and is only waiting to be reaped, so it
/// counts as gone.
#[cfg(target_os = "linux")]
fn process_is_gone(pid: u32) -> bool {
    let stat = match fs::read_to_string(format!("/proc/{pid}/stat")) {
        Ok(stat) => stat,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return true,
        // A process reaped between open and read fails with ESRCH instead.
        Err(e) if e.raw_os_error() == Some(nix::errno::Errno::ESRCH as i32) => return true,
        // Any other error means the state is unknown, so it must not pass as "gone".
        Err(e) => panic!("cannot read /proc/{pid}/stat: {e}"),
    };
    // The state field follows the last ')', because the command name can contain spaces or ')'.
    let state = stat
        .rsplit(')')
        .next()
        .and_then(|rest| rest.trim_start().chars().next());
    matches!(state, Some('Z' | 'X'))
}

#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_entrypoint_kills_term_ignoring_child_on_stop() {
    use nix::sys::signal::{Signal, kill};
    use nix::unistd::Pid;
    use std::process::{Command, Stdio};
    use std::thread;
    use std::time::{Duration, Instant};

    let root = tempfile::tempdir().expect("tempdir");
    let staging_parent = root.path().join("staging");
    let cont_init_dir = root.path().join("cont-init.d");
    let child_pid_file = root.path().join("child.pid");
    fs::create_dir(&staging_parent).expect("create staging parent");
    fs::create_dir(&cont_init_dir).expect("create cont-init.d");
    let entrypoint = write_entrypoint_copy(root.path());

    // The hook dies on TERM, but the child it starts ignores TERM and keeps the process group
    // alive. Only the entrypoint's watchdog SIGKILL can end that child before the drain deadline.
    // The child publishes its own pid only after it ignores TERM, so the test cannot signal it
    // before the disposition is set. The pid file is renamed into place, so a read sees all or
    // nothing. The child's streams go to /dev/null, so it does not hold the test's output pipes
    // open after the entrypoint exits.
    let hook = cont_init_dir.join("90-term-ignoring-child");
    fs::write(
        &hook,
        "#!/bin/sh\nsh -c 'trap \"\" TERM; echo $$ > \"$PROCMGR_TEST_CHILD_PID.tmp\" && mv \"$PROCMGR_TEST_CHILD_PID.tmp\" \"$PROCMGR_TEST_CHILD_PID\"; exec sleep 300' </dev/null >/dev/null 2>&1 &\nwait\n",
    )
    .expect("write hook");

    let mut child = Command::new("bash")
        .arg(&entrypoint)
        .env_remove("BASH_ENV")
        .env_remove("ENV")
        .env("TMPDIR", &staging_parent)
        .env("TEST_CONT_INIT_DIR", &cont_init_dir)
        .env("PROCMGR_TEST_CHILD_PID", &child_pid_file)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .expect("spawn procmgr-all-in-one");

    // Wait until the child has published its pid, so the TERM below arrives while the hook blocks
    // and after the child ignores TERM.
    let deadline = Instant::now() + Duration::from_secs(10);
    let child_pid: u32 = loop {
        let pid = fs::read_to_string(&child_pid_file)
            .ok()
            .and_then(|text| text.trim().parse().ok());
        if let Some(pid) = pid {
            break pid;
        }
        if Instant::now() >= deadline {
            // Stop the entrypoint as Docker would, so its handler also stops the hook's process
            // group. Force-kill it if it does not exit in time.
            let _ = kill(Pid::from_raw(child.id() as i32), Signal::SIGTERM);
            let stop_deadline = Instant::now() + Duration::from_secs(15);
            while child.try_wait().ok().flatten().is_none() && Instant::now() < stop_deadline {
                thread::sleep(Duration::from_millis(50));
            }
            let _ = child.kill();
            let _ = child.wait();
            panic!("the hook never published its child pid");
        }
        thread::sleep(Duration::from_millis(20));
    };

    kill(Pid::from_raw(child.id() as i32), Signal::SIGTERM).expect("send TERM to the entrypoint");

    // Bounded, so a regression that keeps the entrypoint alive fails the test instead of hanging.
    let exit_deadline = Instant::now() + Duration::from_secs(20);
    while child.try_wait().expect("poll procmgr-all-in-one").is_none() {
        if Instant::now() >= exit_deadline {
            let _ = kill(Pid::from_raw(child_pid as i32), Signal::SIGKILL);
            let _ = child.kill();
            let _ = child.wait();
            panic!("procmgr-all-in-one did not exit within 20 seconds of TERM");
        }
        thread::sleep(Duration::from_millis(50));
    }
    let output = child
        .wait_with_output()
        .expect("wait for procmgr-all-in-one");
    let stdout = String::from_utf8_lossy(&output.stdout);
    let stderr = String::from_utf8_lossy(&output.stderr);
    // Checked after the entrypoint exited, so a pass cannot come from the child still running
    // when the entrypoint's own deadline fired. Cleanup runs before the assertions, so a failed
    // assertion does not leave the child running.
    let gone = process_is_gone(child_pid);
    if !gone {
        let _ = kill(Pid::from_raw(child_pid as i32), Signal::SIGKILL);
    }
    assert_eq!(
        output.status.code(),
        Some(143),
        "expected exit status 143 after TERM, got {:?}\nstdout:\n{stdout}\nstderr:\n{stderr}",
        output.status.code()
    );
    assert!(
        gone,
        "TERM-ignoring child {child_pid} still running after the entrypoint exited\nstdout:\n{stdout}\nstderr:\n{stderr}"
    );
}
