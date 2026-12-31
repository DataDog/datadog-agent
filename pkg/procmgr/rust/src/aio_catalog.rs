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

#[cfg(unix)]
const ENTRYPOINT_AGENT_DATA_PLANE: &str =
    include_str!("../../../../Dockerfiles/agent/entrypoint.d/agent-data-plane");
const S6_DATA_PLANE_RUN: &str =
    include_str!("../../../../Dockerfiles/agent/s6-services/data-plane/run");
const ENTRYPOINT_DEFAULT: &str =
    include_str!("../../../../Dockerfiles/agent/entrypoint.d/_default");
const ENTRYPOINT_PRIVATE_ACTION_RUNNER: &str =
    include_str!("../../../../Dockerfiles/agent/entrypoint.d/privateactionrunner");
const ENTRYPOINT_PROCMGR_ALL_IN_ONE: &str =
    include_str!("../../../../Dockerfiles/agent/entrypoint.d/procmgr-all-in-one");
const ENTRYPOINT_S6_ALL_IN_ONE: &str =
    include_str!("../../../../Dockerfiles/agent/entrypoint.d/s6-all-in-one");
const AGENT_DOCKERFILE: &str = include_str!("../../../../Dockerfiles/agent/Dockerfile");
const AGENT_DDOT_DOCKERFILE: &str = include_str!("../../../../Dockerfiles/agent-ddot/Dockerfile");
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
    "datadog-agent-par",
];

fn load_shipped_catalog() -> HashMap<String, ProcessConfig> {
    let dir = private_tempdir();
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
fn aio_otel_matches_the_s6_service() {
    let configs = load_shipped_catalog();
    let otel = configs.get("datadog-agent-otel").expect("otel");

    assert!(
        otel.condition_config_any.is_empty() && otel.condition_config_none.is_empty(),
        "otel-agent decides enablement itself, like the s6 service"
    );
    assert_eq!(otel.restart, RestartPolicy::OnFailure);
    assert_eq!(otel.restart_delay(), 2.0);
    assert_eq!(otel.max_restart_delay(), 2.0);
    assert_eq!(
        otel.start_limit_interval_sec,
        Some(0),
        "s6 restarts otel-agent without a limit"
    );
    assert!(!otel.exit_with_supervisor);
    assert_shared_stdio(otel);
}

#[test]
fn aio_data_plane_restarts_like_the_s6_service() {
    let configs = load_shipped_catalog();
    let data_plane = configs.get("datadog-agent-data-plane").expect("data-plane");

    assert_eq!(data_plane.restart, RestartPolicy::OnFailure);
    assert_eq!(data_plane.restart_delay(), 2.0);
    assert_eq!(data_plane.max_restart_delay(), 2.0);
    assert_eq!(
        data_plane.start_limit_interval_sec,
        Some(0),
        "s6 restarts agent-data-plane without a limit"
    );
    assert!(!data_plane.exit_with_supervisor);
    assert!(data_plane.command.starts_with('/'));
    assert_shared_stdio(data_plane);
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
    assert_eq!(security.condition_config_any.len(), 1);
    assert_eq!(
        security.condition_config_any[0].path,
        "/etc/datadog-agent/datadog.yaml"
    );
    assert_eq!(
        security.condition_config_any[0].keys,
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
    assert_eq!(data_plane.command, "/opt/entrypoints/agent-data-plane");
    assert!(data_plane.args.is_empty(), "args: {:?}", data_plane.args);
    assert_eq!(
        S6_DATA_PLANE_RUN.lines().last().map(str::trim),
        Some("/opt/entrypoints/agent-data-plane")
    );
}

#[cfg(unix)]
#[test]
fn data_plane_entrypoint_drops_only_the_agent_jemalloc_from_ld_preload() {
    use std::os::unix::fs::PermissionsExt;

    const JEMALLOC: &str = "/opt/datadog-agent/embedded/lib/libjemalloc.so.2";
    assert!(
        AGENT_DOCKERFILE.contains(&format!("ENV LD_PRELOAD=/opt/lib/nosys.so:{JEMALLOC}\n")),
        "the entrypoint must drop the jemalloc path that the image preloads"
    );

    let dir = private_tempdir();
    let binary = dir.path().join("agent-data-plane");
    fs::write(
        &binary,
        "#!/bin/sh\nprintf '%s\\n' \"$$\" \"${LD_PRELOAD-unset}\" \"$*\"\nexit 7\n",
    )
    .expect("stub");
    fs::set_permissions(&binary, fs::Permissions::from_mode(0o755)).expect("chmod");
    let script = ENTRYPOINT_AGENT_DATA_PLANE.replace(DATA_PLANE, binary.to_str().expect("utf8"));
    assert!(!script.contains(DATA_PLANE));

    let image_default = format!("/opt/lib/nosys.so:{JEMALLOC}");
    let cases = [
        (None, "unset"),
        (Some(""), ""),
        (Some(image_default.as_str()), "/opt/lib/nosys.so:"),
        (Some(JEMALLOC), ""),
        (Some("/opt/lib/nosys.so"), "/opt/lib/nosys.so"),
        (
            Some(&format!("/a.so:{image_default}:/b.so")),
            "/a.so:/opt/lib/nosys.so::/b.so",
        ),
        (
            Some(&format!("/a.so {JEMALLOC} {JEMALLOC}: /et*")),
            "/a.so  : /et*",
        ),
        (
            Some("/usr/lib/libjemalloc.so.2:libjemalloc.so.2"),
            "/usr/lib/libjemalloc.so.2:libjemalloc.so.2",
        ),
    ];
    for (preload, expected) in cases {
        let mut command = std::process::Command::new("bash");
        command
            .env_remove("BASH_ENV")
            .env_remove("ENV")
            .env_remove("LD_PRELOAD")
            .args(["-c", &script])
            .stdout(std::process::Stdio::piped());
        if let Some(preload) = preload {
            command.env("LD_PRELOAD", preload);
        }
        let child = command.spawn().expect("bash runs");
        let pid = child.id();
        let output = child.wait_with_output().expect("bash exits");
        assert_eq!(
            String::from_utf8_lossy(&output.stdout),
            format!("{pid}\n{expected}\n--config /etc/datadog-agent/datadog.yaml run\n"),
            "LD_PRELOAD={preload:?}"
        );
        assert_eq!(output.status.code(), Some(7), "LD_PRELOAD={preload:?}");
    }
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
    let dir = private_tempdir();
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
    // The name check sets LC_ALL in its own function scope, so the daemon never inherits it.
    let validator_line = "local LC_ALL=C";
    let lc_all: Vec<_> = code_lines
        .iter()
        .copied()
        .filter(|line| line.contains("LC_ALL"))
        .collect();
    assert_eq!(
        lc_all,
        [mapfile_line, validator_line],
        "LC_ALL is only the sort prefix and the function-local name check, so dd-procmgrd does not inherit it"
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
        r#"for parent in "${TMPDIR:-/tmp}" /var/run/datadog-procmgr-staging; do"#,
        r#"echo "cannot stage /etc/cont-init.d: no protected executable directory in ${TMPDIR:-/tmp} or /var/run/datadog-procmgr-staging" >&2"#,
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
        r#"for parent in "${TMPDIR:-/tmp}" /var/run/datadog-procmgr-staging; do"#,
        r#"if ! parent_dir=$(protected_chain "$parent"); then"#,
        "continue",
        "fi",
        r#"if ! cleanup_dir=$(mktemp -d -- "$parent_dir/procmgr-cont-init.d.XXXXXX" 2>/dev/null); then"#,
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
        script.contains(r#"chmod -R u+rwX -- "$stage""#),
        "the private copy must grant owner access recursively before find inspects nested directories"
    );
    assert!(
        script.contains(r#"cp -L --preserve=mode -- "$service_dir/run" "$stage/run""#),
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
    let socket_block = [
        r#"if [[ -z "${DD_PM_SOCKET_PATH:-}" ]]; then"#,
        "DD_PM_SOCKET_PATH=$(select_default_socket_path)",
        "fi",
        "export DD_PM_SOCKET_PATH",
    ];
    let socket_at = pos(socket_block[0]);
    assert_eq!(
        &code_lines[socket_at..socket_at + socket_block.len()],
        &socket_block[..],
        "DD_PM_SOCKET_PATH must default via select_default_socket_path only when unset"
    );
    assert!(script.contains(r#"local primary_dir="${1:-/var/run/datadog-procmgrd}""#));
    assert!(script.contains(r#"local fallback_dir="${2:-/opt/datadog-agent/run}""#));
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
        script.contains(r#"[[ -f "$catalog_yaml" ]] || continue"#),
        "an unmatched *.yml glob must not abort startup"
    );
    assert!(
        script.contains(
            r#"[[ -e "$processes_dir/$service_name.yaml" || -e "$processes_dir/$service_name.yml" ]]"#
        ),
        "a custom service must not replace a .yml catalog process of the same name"
    );
    // The parent is already resolved, so the path is absolute. Resolve it physically right after
    // mktemp. The raw path is registered for cleanup first, so a signal during the resolve cannot
    // leak it, and the absolute one replaces it afterwards, since the daemon only accepts absolute
    // paths.
    // The cont-init loop has the same lines earlier, so search from this loop's mktemp on.
    // The raw mktemp path is assigned straight to cleanup_dir, so it is registered from the start.
    let mktemp = script
        .find(r#"if ! cleanup_dir=$(mktemp -d -- "$parent_dir/procmgr-processes.d.XXXXXX""#)
        .expect("missing the custom-service mktemp");
    let after = &script[mktemp..];
    let at = |needle: &str, from: usize| {
        from + after[from..]
            .find(needle)
            .unwrap_or_else(|| panic!("missing `{needle}` in the custom-service loop"))
    };
    let resolve = at(
        r#"if ! candidate_abs=$(CDPATH='' cd -P -- "$candidate" 2>/dev/null && pwd -P); then"#,
        0,
    );
    let adopt = at("candidate=$candidate_abs", resolve);
    let second_track = at("cleanup_dir=$candidate", adopt);
    assert!(
        resolve < adopt && adopt < second_track,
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
    let header = r#"for parent in "${TMPDIR:-/tmp}" /var/run/datadog-procmgr-staging; do"#;
    assert_eq!(
        script.matches(header).count(),
        2,
        "cont-init and custom services both try ${{TMPDIR:-/tmp}} first, and --read-only falls back to /var/run/datadog-procmgr-staging"
    );
    let custom = &script[script
        .find("    processes_dir=\n")
        .expect("the custom-service section")..];
    assert!(
        custom.contains(header),
        "the custom-service directory tries ${{TMPDIR:-/tmp}} first, so a SIGKILL leaves no leftover on a shared volume"
    );
    assert!(
        custom.contains(r#"if stage_for_configs "$candidate"; then"#),
        "mktemp makes the directory 0700, so the custom-service directory must go through stage_for_configs"
    );
    assert!(
        script.contains(r#"stage_executes "$1" && chmod 0755 -- "$1" 2>/dev/null"#),
        "a service that drops privileges must be able to search the staged directory, after the exec probe completes"
    );
    assert!(
        script.contains(r#"chmod -R u+rwX,go+rX,go-w,ug-s -- "$stage""#),
        "staging must keep the copy owner-writable and strip setuid/setgid bits"
    );
    assert!(
        custom.contains(r#"mkdir -m 0755 "$processes_dir/services""#),
        "the services directory must stay searchable under a restrictive umask"
    );
}

/// Text of one shell function from the entrypoint, so the tests run the shipped code.
#[cfg(unix)]
fn entrypoint_function(name: &str) -> &'static str {
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE;
    let start = script
        .find(&format!("{name}() {{\n"))
        .unwrap_or_else(|| panic!("{name} is defined"));
    let end = start
        + script[start..]
            .find("\n}\n")
            .unwrap_or_else(|| panic!("{name} has a closing brace"))
        + "\n}\n".len();
    &script[start..end]
}

#[cfg(unix)]
fn protected_parent_function() -> &'static str {
    entrypoint_function("protected_parent")
}

// Runs protected_chain on a real path. It returns the resolved path it printed, or None when the
// chain is rejected. Real directories are needed for the resolution, so these tests are Linux-only.
#[cfg(target_os = "linux")]
fn run_protected_chain(path: &Path) -> Option<PathBuf> {
    let functions = format!(
        "{}\n{}",
        entrypoint_function("protected_parent"),
        entrypoint_function("protected_chain")
    );
    let output = std::process::Command::new("bash")
        .arg("-c")
        .arg(format!(
            "set -euo pipefail\n{functions}\nprotected_chain \"$1\""
        ))
        .arg("bash")
        .arg(path)
        .env_remove("BASH_ENV")
        .env_remove("ENV")
        .output()
        .expect("run bash");
    output.status.success().then(|| {
        let printed = String::from_utf8(output.stdout).expect("protected_chain prints UTF-8");
        PathBuf::from(printed.trim_end_matches('\n'))
    })
}

// Runs protected_parent on a real path and reports whether it accepted the path.
#[cfg(target_os = "linux")]
fn run_protected_parent(path: &Path) -> bool {
    let script = format!(
        "set -euo pipefail\n{}\nprotected_parent \"$1\"",
        protected_parent_function()
    );
    std::process::Command::new("bash")
        .arg("-c")
        .arg(script)
        .arg("bash")
        .arg(path)
        .env_remove("BASH_ENV")
        .env_remove("ENV")
        .status()
        .expect("run bash")
        .success()
}

#[cfg(target_os = "linux")]
fn set_mode(path: &Path, mode: u32) {
    use std::os::unix::fs::PermissionsExt;

    fs::set_permissions(path, fs::Permissions::from_mode(mode)).expect("chmod");
}

// Control for the rejection test below: the same staging parent under protected ancestors is
// accepted, and protected_chain prints its resolved path.
#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_staging_chain_accepts_protected_ancestors() {
    let root = private_tempdir();
    let safe = root.path().join("safe");
    let staging = safe.join("staging");
    fs::create_dir(&safe).expect("create safe ancestor");
    fs::create_dir(&staging).expect("create staging parent");
    set_mode(&safe, 0o755);
    set_mode(&staging, 0o700);

    let printed = run_protected_chain(&staging).expect("protected ancestors are accepted");
    assert_eq!(
        printed,
        fs::canonicalize(&staging).expect("canonicalize staging parent"),
        "protected_chain prints the resolved path"
    );
}

// The chain checks every directory up to /. The staging parent is private, but its ancestor is
// group-writable, so the chain must reject it.
#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_staging_chain_rejects_a_writable_ancestor() {
    let root = private_tempdir();
    let writable = root.path().join("writable");
    let staging = writable.join("staging");
    fs::create_dir(&writable).expect("create writable ancestor");
    fs::create_dir(&staging).expect("create staging parent");
    set_mode(&writable, 0o775);
    set_mode(&staging, 0o700);

    assert!(
        run_protected_chain(&staging).is_none(),
        "a candidate under a group-writable ancestor must be rejected"
    );
}

// A symlink in a group-writable directory can point at a protected directory. protected_chain must
// print the target, because the caller creates the staging directory under the printed path. Printing
// the symlink path would let another user retarget the link after the check. A real directory in the
// same group-writable parent is still rejected.
#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_staging_chain_prints_the_symlink_target() {
    let root = private_tempdir();
    let safe = root.path().join("safe");
    let target = safe.join("target");
    let open = root.path().join("open");
    fs::create_dir(&safe).expect("create safe ancestor");
    fs::create_dir(&target).expect("create link target");
    fs::create_dir(&open).expect("create group-writable directory");
    set_mode(&safe, 0o755);
    set_mode(&target, 0o700);
    set_mode(&open, 0o775);
    let link = open.join("link");
    std::os::unix::fs::symlink(&target, &link).expect("create symlink");
    let real = open.join("real");
    fs::create_dir(&real).expect("create real directory");
    set_mode(&real, 0o700);

    let printed = run_protected_chain(&link).expect("a link to a protected target is accepted");
    assert_eq!(
        printed,
        fs::canonicalize(&target).expect("canonicalize link target"),
        "protected_chain prints the target, not the symlink"
    );
    assert!(
        run_protected_chain(&real).is_none(),
        "a real directory under a group-writable parent must be rejected"
    );
}

// Runs the predicate on real directories. Needs GNU stat, which is why it is Linux-only: BSD stat
// on macOS rejects `-c`. The owner rule needs root-owned directories, so the stub test covers it.
#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_staging_parent_mode_rules_on_real_directories() {
    use std::os::unix::fs::PermissionsExt;

    let function = protected_parent_function();
    let root = private_tempdir();
    let cases = [
        (0o700, true),
        (0o755, true),
        (0o1777, true),
        (0o775, false),
        (0o777, false),
    ];
    for (mode, expected) in cases {
        let candidate = root.path().join(format!("parent-{mode:o}"));
        fs::create_dir(&candidate).expect("create candidate");
        fs::set_permissions(&candidate, fs::Permissions::from_mode(mode)).expect("chmod");
        let status = std::process::Command::new("bash")
            .arg("-c")
            .arg(format!(
                "set -euo pipefail\n{function}\nprotected_parent \"$1\""
            ))
            .arg("bash")
            .arg(&candidate)
            .env_remove("BASH_ENV")
            .env_remove("ENV")
            .status()
            .expect("run bash");
        assert_eq!(
            status.success(),
            expected,
            "protected_parent on mode {mode:o} returned the wrong answer"
        );
    }
}

// protected_parent must judge the entry itself, not the target of a symlink. A link owned by this
// user to a private (0700) directory must be rejected. With stat -L it would pass as the target.
#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_staging_parent_rejects_a_symlink_itself() {
    let root = private_tempdir();
    let target = root.path().join("target");
    let link = root.path().join("link");
    fs::create_dir(&target).expect("create target");
    set_mode(&target, 0o700);
    std::os::unix::fs::symlink(&target, &link).expect("create symlink");

    assert!(
        !run_protected_parent(&link),
        "a symlink must be rejected even when its target is protected"
    );
    assert!(
        run_protected_parent(&target),
        "the same directory without the link is accepted"
    );
}

// Replaces stat with a stub that reports the owner and mode from the environment. The test then
// covers the owner rule and the sticky bit on any host, including macOS, without root.
#[cfg(unix)]
#[test]
fn procmgr_all_in_one_staging_parent_owner_and_sticky_rules() {
    let function = protected_parent_function();
    let stat_stub = r#"stat() { printf '%s %s\n' "$OWNER" "$MODE"; }"#;
    // `$EUID` is this process's uid. `$((EUID + 1))` is always another user, even when the test runs
    // as root.
    let cases = [
        ("0", "755", true),
        ("0", "700", true),
        ("0", "1777", true),
        ("0", "1775", true),
        ("0", "775", false),
        ("0", "2775", false),
        ("0", "777", false),
        ("$EUID", "755", true),
        ("$EUID", "1777", true),
        ("$EUID", "775", false),
        ("$((EUID + 1))", "755", false),
        ("$((EUID + 1))", "1777", false),
    ];
    for (owner, mode, expected) in cases {
        let script = format!(
            "set -euo pipefail\n{function}\n{stat_stub}\nOWNER={owner} MODE={mode} protected_parent /unused\n"
        );
        let status = std::process::Command::new("bash")
            .arg("-c")
            .arg(&script)
            .env_remove("BASH_ENV")
            .env_remove("ENV")
            .status()
            .expect("run bash");
        assert_eq!(
            status.success(),
            expected,
            "protected_parent with owner {owner} and mode {mode} returned the wrong answer"
        );
    }
}

#[test]
fn procmgr_all_in_one_sets_sticky_bit_on_root_owned_staging_mount() {
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE;
    let sticky = script
        .find(r#"chmod +t -- "$dedicated_staging""#)
        .expect("root sets the sticky bit on the dedicated staging directory");
    let first_loop = script
        .find(r#"for parent in "${TMPDIR:-/tmp}" /var/run/datadog-procmgr-staging; do"#)
        .expect("cont-init staging loop");
    assert!(
        sticky < first_loop,
        "the sticky bit must be set before any staging directory is created"
    );
    assert!(
        script.contains(
            r#"if (( EUID == 0 )) && [[ "$(stat -L -c %u -- "$dedicated_staging" 2>/dev/null)" == 0 ]]; then"#
        ),
        "only root-owned dedicated directories get the sticky bit"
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
            "    for parent in \"${TMPDIR:-/tmp}\" /var/run/datadog-procmgr-staging; do\n\
             \x20       if ! parent_dir=$(protected_chain \"$parent\"); then\n\
             \x20           continue\n\
             \x20       fi\n\
             \x20       # Assign straight to cleanup_dir, so a signal that arrives once mktemp has returned\n\
             \x20       # removes this directory.\n\
             \x20       if ! cleanup_dir=$(mktemp -d -- \"$parent_dir/procmgr-processes.d.XXXXXX\" 2>/dev/null); then"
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
    let dir = private_tempdir();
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
    let dir = private_tempdir();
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
fn default_entrypoint_execs_procmgr_all_in_one() {
    assert!(
        ENTRYPOINT_DEFAULT
            .lines()
            .any(|line| line.trim() == "exec /opt/entrypoints/procmgr-all-in-one"),
        "_default must exec the procmgr all-in-one entrypoint"
    );
    assert!(
        ENTRYPOINT_DEFAULT.contains("-x /opt/datadog-agent/embedded/bin/dd-procmgrd"),
        "_default must check for dd-procmgrd before selecting it"
    );
    assert!(
        ENTRYPOINT_DEFAULT.contains("-f /opt/datadog-agent/processes.d/aio/.procmgr-default"),
        "_default must require the catalog marker before selecting procmgr"
    );
    // The marker is not YAML, so include it here to fail the build if it is removed.
    let _marker: &str =
        include_str!("../../../../Dockerfiles/agent/processes.d/aio/.procmgr-default");
    assert_eq!(
        ENTRYPOINT_DEFAULT.lines().last().map(str::trim),
        Some("exec /opt/entrypoints/s6-all-in-one"),
        "_default must fall back to s6 when dd-procmgrd or the catalog marker is missing"
    );
}

/// Runs the real `_default` under bash with stub entrypoints, across the `dd-procmgrd` binary and
/// catalog marker states. Only both together select procmgr.
#[cfg(unix)]
#[test]
fn default_entrypoint_selects_by_binary_and_marker() {
    use std::os::unix::fs::PermissionsExt;

    let root = tempfile::tempdir().expect("tempdir");
    // A space in the path makes sure sh_quote is exercised.
    let base = root.path().join("with space");
    let entries = base.join("entrypoints");
    let binary = base.join("embedded/bin/dd-procmgrd");
    let marker = base.join("processes.d/aio/.procmgr-default");
    std::fs::create_dir_all(&entries).expect("entrypoints dir");
    std::fs::create_dir_all(binary.parent().expect("bin dir")).expect("bin dir");
    std::fs::create_dir_all(marker.parent().expect("aio dir")).expect("aio dir");
    for name in ["procmgr-all-in-one", "s6-all-in-one"] {
        let stub = entries.join(name);
        std::fs::write(&stub, format!("#!/bin/sh\necho {name}\n")).expect("stub");
        std::fs::set_permissions(&stub, std::fs::Permissions::from_mode(0o755)).expect("chmod");
    }

    let sh_quote =
        |p: &std::path::Path| format!("'{}'", p.to_str().expect("utf8").replace('\'', "'\\''"));
    let script = ENTRYPOINT_DEFAULT
        .replace(
            "/opt/datadog-agent/embedded/bin/dd-procmgrd",
            &sh_quote(&binary),
        )
        .replace(
            "/opt/datadog-agent/processes.d/aio/.procmgr-default",
            &sh_quote(&marker),
        )
        .replace(
            "/opt/entrypoints/procmgr-all-in-one",
            &sh_quote(&entries.join("procmgr-all-in-one")),
        )
        .replace(
            "/opt/entrypoints/s6-all-in-one",
            &sh_quote(&entries.join("s6-all-in-one")),
        );
    assert!(
        !script.contains("/opt/entrypoints/"),
        "every /opt/entrypoints path in _default must be replaced, or the test would run the host entrypoint"
    );
    assert!(
        !script.contains("/opt/datadog-agent/"),
        "every /opt/datadog-agent path in _default must be replaced, or the test would probe the host"
    );
    let script_path = base.join("_default.sh");
    std::fs::write(&script_path, script).expect("write script");

    // A directory is executable (-x) but not a file (-f), so it must not select procmgr.
    #[derive(Debug)]
    enum Binary {
        File(u32),
        Dir,
        Absent,
    }
    // (binary kind, marker present, expected stdout)
    let cases = [
        (Binary::File(0o755), true, "procmgr-all-in-one"),
        (Binary::File(0o755), false, "s6-all-in-one"),
        (Binary::Dir, true, "s6-all-in-one"),
        (Binary::Absent, true, "s6-all-in-one"),
        (Binary::File(0o644), true, "s6-all-in-one"),
    ];
    for (binary_kind, has_marker, expected) in cases {
        let _ = std::fs::remove_file(&binary);
        let _ = std::fs::remove_dir(&binary);
        match binary_kind {
            Binary::File(mode) => {
                std::fs::write(&binary, "").expect("binary");
                std::fs::set_permissions(&binary, std::fs::Permissions::from_mode(mode))
                    .expect("chmod");
            }
            Binary::Dir => std::fs::create_dir(&binary).expect("binary dir"),
            Binary::Absent => {}
        }
        if has_marker {
            std::fs::write(&marker, "").expect("marker");
        } else {
            let _ = std::fs::remove_file(&marker);
        }
        let output = std::process::Command::new("bash")
            .env_remove("BASH_ENV")
            .env_remove("ENV")
            .arg(&script_path)
            .output()
            .expect("bash runs");
        assert!(
            output.status.success(),
            "_default failed with binary={binary_kind:?} marker={has_marker}: {}",
            String::from_utf8_lossy(&output.stderr)
        );
        assert_eq!(
            String::from_utf8_lossy(&output.stdout).trim(),
            expected,
            "binary={binary_kind:?} marker={has_marker}"
        );
    }
}

/// Runs `data_plane_supervised` from the real script and reports whether it succeeded.
#[cfg(unix)]
fn run_data_plane_supervised(binary: &Path, catalog: &Path, shipped_down: &[&str]) -> bool {
    std::process::Command::new("bash")
        .env_remove("BASH_ENV")
        .env_remove("ENV")
        .arg("-c")
        .arg(format!(
            "set -euo pipefail\n{}\nif data_plane_supervised \"$@\"; then exit 0; fi\nexit 3",
            entrypoint_function("data_plane_supervised")
        ))
        .arg("bash")
        .arg(binary)
        .arg(catalog)
        .args(shipped_down)
        .status()
        .expect("bash runs")
        .code()
        .map(|code| {
            assert!(code == 0 || code == 3, "unexpected exit code {code}");
            code == 0
        })
        .expect("bash exits normally")
}

#[cfg(unix)]
#[test]
fn procmgr_all_in_one_marks_data_plane_supervised_only_when_it_can_start() {
    use std::os::unix::fs::PermissionsExt;

    let dir = private_tempdir();
    let binary = dir.path().join("agent-data-plane");
    let catalog = dir.path().join("aio");
    fs::create_dir(&catalog).unwrap();

    let yaml = catalog.join("datadog-agent-data-plane.yaml");
    let (_, shipped) = CATALOG
        .iter()
        .find(|(name, _)| *name == "datadog-agent-data-plane.yaml")
        .expect("shipped data-plane entry");
    fs::write(&yaml, shipped).unwrap();
    assert!(
        !run_data_plane_supervised(&binary, &catalog, &[]),
        "missing binary"
    );

    fs::write(&binary, "").unwrap();
    fs::set_permissions(&binary, fs::Permissions::from_mode(0o644)).unwrap();
    assert!(
        !run_data_plane_supervised(&binary, &catalog, &[]),
        "binary is not executable"
    );

    fs::set_permissions(&binary, fs::Permissions::from_mode(0o755)).unwrap();
    assert!(run_data_plane_supervised(&binary, &catalog, &[]));
    assert!(run_data_plane_supervised(
        &binary,
        &catalog,
        &["trace", "otel"]
    ));
    assert!(
        !run_data_plane_supervised(&binary, &catalog, &["trace", "data-plane"]),
        "a down marker holds it"
    );
    assert!(
        !run_data_plane_supervised(&catalog, &catalog, &[]),
        "a directory is not a binary, although it passes -x"
    );
    for held in [
        "auto_start: false\n",
        "auto_start:  False # held\r\n",
        "auto_start : false\n",
        "auto_start: !!bool false\n",
        "auto_start: &held false\n",
        "\"auto_start\": false\n",
        "{command: /bin/true, auto_start: false}\n",
        // The true line is part of the description.
        "description: \"a\nauto_start: true\n\"\nauto_start : false\n",
    ] {
        fs::write(&yaml, held).unwrap();
        assert!(
            !run_data_plane_supervised(&binary, &catalog, &[]),
            "the catalog entry starts stopped: {held:?}"
        );
    }
    // A second key makes dd-procmgrd reject the file.
    for second in [
        "auto_start: false\n",
        "auto_start : false\n",
        "auto_start: true\n",
    ] {
        fs::write(&yaml, format!("{shipped}{second}")).unwrap();
        assert!(
            !run_data_plane_supervised(&binary, &catalog, &[]),
            "auto_start is set twice: {second:?}"
        );
    }
    // None of these sets auto_start to false, but the script does not recognize a true line, so
    // the core Agent keeps DogStatsD.
    for unrecognized in ["", "# auto_start: true\n", "auto_start : true\n"] {
        fs::write(&yaml, unrecognized).unwrap();
        assert!(
            !run_data_plane_supervised(&binary, &catalog, &[]),
            "no recognized auto_start: true line: {unrecognized:?}"
        );
    }
    for started in [
        "auto_start: true\n",
        "auto_start:  True # start\r\n",
        "# auto_start: false\nauto_start: true\n",
    ] {
        fs::write(&yaml, started).unwrap();
        assert!(
            run_data_plane_supervised(&binary, &catalog, &[]),
            "the catalog entry starts: {started:?}"
        );
    }

    let yml = catalog.join("datadog-agent-data-plane.yml");
    fs::write(&yml, "auto_start: false\n").unwrap();
    assert!(
        !run_data_plane_supervised(&binary, &catalog, &[]),
        "every catalog file has to start it"
    );
    fs::rename(&yaml, &yml).unwrap();
    assert!(run_data_plane_supervised(&binary, &catalog, &[]));
    fs::remove_file(catalog.join("datadog-agent-data-plane.yml")).unwrap();
    assert!(
        !run_data_plane_supervised(&binary, &catalog, &[]),
        "missing catalog entry"
    );
}

/// Runs the whole entrypoint: the marker has to reach dd-procmgrd's environment, a caller value
/// must not survive when ADP is held, and a down file created by a cont-init hook counts.
#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_exports_data_plane_marker_after_cont_init() {
    use std::os::unix::fs::PermissionsExt;

    for hook_creates_down in [false, true] {
        let root = private_tempdir();
        let staging = root.path().join("staging");
        let hooks = root.path().join("cont-init.d");
        let services = root.path().join("services.d");
        let catalog = root.path().join("aio");
        create_private_staging_parent(&staging);
        fs::create_dir(&hooks).unwrap();
        fs::create_dir_all(services.join("data-plane")).unwrap();
        fs::create_dir(&catalog).unwrap();
        fs::write(
            catalog.join("datadog-agent-data-plane.yaml"),
            "command: /bin/true\nauto_start: true\n",
        )
        .unwrap();
        let binary = root.path().join("adp");
        fs::write(&binary, "").unwrap();
        fs::set_permissions(&binary, fs::Permissions::from_mode(0o755)).unwrap();
        if hook_creates_down {
            fs::write(
                hooks.join("90-down"),
                format!(
                    "#!/bin/sh\ntouch '{}/data-plane/down'\n",
                    services.display()
                ),
            )
            .unwrap();
        }

        // The entrypoint also chmods the dedicated staging directory as root, and probes the
        // default socket directory with a write, so both are redirected into the temp tree.
        let dedicated_staging = root.path().join("dedicated-staging");
        let socket_primary = root.path().join("procmgrd");
        fs::create_dir(&socket_primary).unwrap();
        let socket_fallback = root.path().join("run");

        let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE
            .replace("/etc/cont-init.d", &hooks.to_string_lossy())
            .replace("/etc/services.d", &services.to_string_lossy())
            .replace(
                "/opt/datadog-agent/processes.d/aio",
                &catalog.to_string_lossy(),
            )
            .replace(
                "/opt/datadog-agent/embedded/bin/agent-data-plane",
                &binary.to_string_lossy(),
            )
            .replace(
                "/var/run/datadog-procmgr-staging",
                &dedicated_staging.to_string_lossy(),
            )
            .replace(
                "/var/run/datadog-procmgrd",
                &socket_primary.to_string_lossy(),
            )
            .replace("/opt/datadog-agent/run", &socket_fallback.to_string_lossy())
            .replace(
                "exec /opt/datadog-agent/embedded/bin/dd-procmgrd",
                "env; exit 0",
            );
        // A path that is not redirected would make the test read or write the host.
        for path in [
            "/etc/cont-init.d",
            "/etc/services.d",
            "/opt/datadog-agent/embedded/",
            "/opt/datadog-agent/processes.d/",
            "/var/run/datadog-procmgr-staging",
            "/var/run/datadog-procmgrd",
            "/opt/datadog-agent/run",
        ] {
            assert!(!script.contains(path), "{path} is not redirected");
        }
        let entrypoint = root.path().join("procmgr-all-in-one");
        fs::write(&entrypoint, script).unwrap();

        let mut command = std::process::Command::new("bash");
        command
            .arg(&entrypoint)
            .env_remove("BASH_ENV")
            .env_remove("ENV")
            .env_remove("DD_PM_SOCKET_PATH")
            // Always the opposite of the expected result, so the entrypoint has to replace it.
            .env(
                "DOCKER_DD_DATA_PLANE_SUPERVISED",
                if hook_creates_down { "true" } else { "false" },
            )
            .env("TMPDIR", &staging);
        let output = command.output().expect("run entrypoint");
        let stdout = String::from_utf8_lossy(&output.stdout);
        let stderr = String::from_utf8_lossy(&output.stderr);
        assert!(
            output.status.success(),
            "entrypoint failed\nstdout:\n{stdout}\nstderr:\n{stderr}"
        );
        let marker: Vec<&str> = stdout
            .lines()
            .filter(|line| line.starts_with("DOCKER_DD_DATA_PLANE_SUPERVISED="))
            .collect();
        let expected: &[&str] = if hook_creates_down {
            &[]
        } else {
            &["DOCKER_DD_DATA_PLANE_SUPERVISED=true"]
        };
        assert_eq!(
            marker, expected,
            "hook_creates_down={hook_creates_down}\nstdout:\n{stdout}\nstderr:\n{stderr}"
        );
    }
}

/// `_default` only dispatches, so each all-in-one entrypoint has to set the marker itself.
#[test]
fn all_in_one_entrypoints_own_the_data_plane_marker() {
    let export = "export DOCKER_DD_DATA_PLANE_SUPERVISED=true";
    assert!(ENTRYPOINT_PROCMGR_ALL_IN_ONE.contains(export));
    assert!(ENTRYPOINT_S6_ALL_IN_ONE.contains(export));
    assert!(!ENTRYPOINT_DEFAULT.contains("DOCKER_DD_DATA_PLANE_SUPERVISED"));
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
            line.trim()
                == r#"VOLUME ["/var/run/s6", "/var/run/datadog-procmgr-staging", "/var/run/datadog-procmgrd", "/opt/datadog-agent/run", "/var/log/datadog"]"#
        }),
        "Docker --read-only only writes VOLUME paths, and the all-in-one socket lives in /var/run/datadog-procmgrd"
    );
    assert!(
        AGENT_DOCKERFILE
            .lines()
            .any(|line| line.trim() == "&& chown root:root /var/run/datadog-procmgr-staging && chmod 01777 /var/run/datadog-procmgr-staging \\"),
        "the staging volume must stay root-owned and sticky so dd-agent cannot rename root's staged entries in it, while non-root containers can still stage there"
    );
    assert!(
        ENTRYPOINT_LAUNCHER.contains(r#"[[ -x "$ENTRYPOINT_PATH/$ENTRYPOINT" ]]"#),
        "entrypoint.sh must exec only an executable entrypoint"
    );
}

/// A temporary directory that other users cannot write to. tempfile uses the process umask, which is
/// 0002 on many hosts, and the entrypoint's ancestor check would reject a group-writable parent.
/// It prefers /tmp, because CI workspaces (Bazel TEST_TMPDIR, GitLab) can have group-writable
/// ancestors that the check would reject for reasons unrelated to the code under test.
fn private_tempdir() -> tempfile::TempDir {
    #[cfg(unix)]
    let dir = tempfile::tempdir_in("/tmp")
        .or_else(|_| tempfile::tempdir())
        .expect("tempdir");
    #[cfg(not(unix))]
    let dir = tempfile::tempdir().expect("tempdir");
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;

        fs::set_permissions(dir.path(), fs::Permissions::from_mode(0o700)).expect("chmod tempdir");
    }
    dir
}

/// Creates a staging parent that the entrypoint accepts. The mode is set explicitly, so the
/// process umask (0002 on many Linux hosts) cannot make it group-writable.
#[cfg(target_os = "linux")]
fn create_private_staging_parent(path: &Path) {
    use std::os::unix::fs::PermissionsExt;

    fs::create_dir(path).expect("create staging parent");
    fs::set_permissions(path, fs::Permissions::from_mode(0o700)).expect("chmod staging parent");
}

#[test]
fn agent_ddot_dockerfile_preserves_procmgrd_socket_dir() {
    let lines: Vec<&str> = AGENT_DDOT_DOCKERFILE.lines().map(str::trim).collect();
    assert!(
        lines
            .iter()
            .any(|l| l.contains("mkdir -p") && l.contains("/var/run/datadog-procmgrd")),
        "agent-ddot deletes /var/run and must recreate /var/run/datadog-procmgrd"
    );
    assert!(
        lines.iter().any(
            |l| l.contains("chown -R dd-agent:root") && l.contains("/var/run/datadog-procmgrd")
        ),
        "agent-ddot must chown /var/run/datadog-procmgrd to dd-agent:root for non-root runs"
    );
    assert!(
        lines
            .iter()
            .any(|l| l.contains("chmod g+r,g+w,g+X -R") && l.contains("/var/run/datadog-procmgrd")),
        "agent-ddot must keep /var/run/datadog-procmgrd group-writable for OpenShift random UIDs"
    );
}

#[cfg(unix)]
fn run_select_default_socket_path(
    prelude: &str,
    primary: &Path,
    fallback: &Path,
) -> (i32, String, String) {
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE;
    let start = script
        .find("select_default_socket_path() {\n")
        .expect("the entrypoint defines select_default_socket_path");
    let end = start + script[start..].find("\n}\n").expect("function end") + 3;
    let output = std::process::Command::new("bash")
        .env_remove("BASH_ENV")
        .env_remove("ENV")
        .arg("-c")
        .arg(format!(
            "set -euo pipefail\n{prelude}\n{}\nselect_default_socket_path \"$1\" \"$2\"",
            &script[start..end]
        ))
        .arg("bash")
        .arg(primary)
        .arg(fallback)
        .output()
        .expect("bash runs");
    (
        output.status.code().expect("bash exits normally"),
        String::from_utf8_lossy(&output.stdout).trim().to_string(),
        String::from_utf8_lossy(&output.stderr).trim().to_string(),
    )
}

#[cfg(unix)]
#[test]
fn procmgr_all_in_one_select_default_socket_path_uses_primary_when_writable() {
    let dir = tempfile::tempdir().expect("tempdir");
    let existing = dir.path().join("existing");
    let fallback = dir.path().join("fallback");
    fs::create_dir(&existing).unwrap();
    fs::create_dir(&fallback).unwrap();

    let (code, stdout, stderr) = run_select_default_socket_path("", &existing, &fallback);
    assert_eq!(code, 0);
    assert_eq!(
        stdout,
        existing.join("dd-procmgrd.sock").display().to_string()
    );
    assert_eq!(
        stderr, "",
        "writable primary must not log a fallback warning"
    );
    let leftover: Vec<_> = fs::read_dir(&existing).unwrap().collect();
    assert!(leftover.is_empty(), "write probe file must be removed");
}

#[cfg(unix)]
#[test]
fn procmgr_all_in_one_select_default_socket_path_falls_back_when_unwritable_or_missing() {
    use std::os::unix::fs::PermissionsExt;

    let dir = tempfile::tempdir().expect("tempdir");
    let missing = dir.path().join("missing");
    let blocked_primary = dir.path().join("blocked");
    let existing_stubbed = dir.path().join("existing-stubbed");
    let fallback = dir.path().join("fallback");
    fs::write(&blocked_primary, b"").unwrap();
    fs::create_dir(&existing_stubbed).unwrap();
    fs::create_dir(&fallback).unwrap();

    let expected_fallback = fallback.join("dd-procmgrd.sock").display().to_string();

    // Missing directory, non-directory, and an existing directory whose mktemp write probe fails
    // (stubbed so this branch is exercised even when tests run as root in CI).
    for (prelude, primary, expected_warning) in [
        (
            "",
            &missing,
            "does not exist or is not a directory; falling back to",
        ),
        (
            "",
            &blocked_primary,
            "does not exist or is not a directory; falling back to",
        ),
        (
            "mktemp() { return 1; }",
            &existing_stubbed,
            "is not writable; falling back to",
        ),
    ] {
        let (code, stdout, stderr) = run_select_default_socket_path(prelude, primary, &fallback);
        assert_eq!(code, 0);
        assert_eq!(stdout, expected_fallback);
        assert!(
            stderr.contains(expected_warning),
            "fallback must log expected warning ({expected_warning:?}) to stderr, got: {stderr:?}"
        );
    }

    // When non-root, also verify real mktemp fails cleanly against an existing 0555 directory.
    if !nix::unistd::Uid::effective().is_root() {
        struct RestoreMode(PathBuf);
        impl Drop for RestoreMode {
            fn drop(&mut self) {
                let _ = fs::set_permissions(&self.0, fs::Permissions::from_mode(0o755));
            }
        }
        let readonly_dir = dir.path().join("readonly");
        fs::create_dir(&readonly_dir).unwrap();
        fs::set_permissions(&readonly_dir, fs::Permissions::from_mode(0o555)).unwrap();
        let _restore = RestoreMode(readonly_dir.clone());

        let (code, stdout, stderr) = run_select_default_socket_path("", &readonly_dir, &fallback);
        assert_eq!(code, 0);
        assert_eq!(stdout, expected_fallback);
        assert!(
            stderr.contains("is not writable; falling back to"),
            "real mktemp failure on 0555 dir must log a warning to stderr, got: {stderr:?}"
        );
    }
}

#[cfg(unix)]
#[test]
fn procmgr_all_in_one_preserves_explicit_dd_pm_socket_path() {
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE;
    let start = script
        .find("if [[ -z \"${DD_PM_SOCKET_PATH:-}\" ]]; then\n")
        .expect("the entrypoint guards DD_PM_SOCKET_PATH");
    let end = start
        + script[start..]
            .find("export DD_PM_SOCKET_PATH\n")
            .expect("export DD_PM_SOCKET_PATH")
        + "export DD_PM_SOCKET_PATH\n".len();
    let output = std::process::Command::new("bash")
        .env_remove("BASH_ENV")
        .env_remove("ENV")
        .env("DD_PM_SOCKET_PATH", "/custom/shared/dd-procmgrd.sock")
        .arg("-c")
        .arg(format!(
            "set -euo pipefail\nselect_default_socket_path() {{ exit 99; }}\n{}\nprintf '%s\\n' \"$DD_PM_SOCKET_PATH\"",
            &script[start..end]
        ))
        .output()
        .expect("bash runs");
    assert_eq!(output.status.code(), Some(0));
    assert_eq!(
        String::from_utf8_lossy(&output.stdout).trim(),
        "/custom/shared/dd-procmgrd.sock"
    );
}

#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_entrypoint_cleans_up_staging_on_failing_hook() {
    use std::process::Command;

    let root = private_tempdir();
    let staging_parent = root.path().join("staging");
    let cont_init_dir = root.path().join("cont-init.d");
    create_private_staging_parent(&staging_parent);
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

    let root = private_tempdir();
    let staging_parent = root.path().join("staging");
    let cont_init_dir = root.path().join("cont-init.d");
    let child_pid_file = root.path().join("child.pid");
    create_private_staging_parent(&staging_parent);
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

#[test]
fn procmgr_all_in_one_generated_custom_service_yaml_loads_with_load_configs() {
    let heredoc_start = "cat >\"$processes_dir/$service_name.yaml\" <<EOF\n";
    let start = ENTRYPOINT_PROCMGR_ALL_IN_ONE
        .find(heredoc_start)
        .expect("missing custom-service YAML heredoc")
        + heredoc_start.len();
    let end = ENTRYPOINT_PROCMGR_ALL_IN_ONE[start..]
        .find("\nEOF\n")
        .expect("missing heredoc terminator");
    let template = &ENTRYPOINT_PROCMGR_ALL_IN_ONE[start..start + end];

    let dir = private_tempdir();
    for (name, auto_start, expected_auto_start) in
        [("custom-up", "true", true), ("custom-down", "false", false)]
    {
        // Emulate the unquoted bash heredoc: unescape \$ and substitute $service_name / $auto_start.
        let rendered = template
            .replace(r"\${DD_PM_CONFIG_DIR}", "${DD_PM_CONFIG_DIR}")
            .replace("$service_name", name)
            .replace("$auto_start", auto_start);
        fs::write(dir.path().join(format!("{name}.yaml")), rendered).expect("write generated yaml");

        let catalog = load_configs(dir.path()).expect("load generated custom-service catalog");
        assert!(
            catalog.invalid.is_empty(),
            "invalid configs: {:?}",
            catalog.invalid
        );
        let cfg = catalog
            .processes
            .iter()
            .find(|p| p.name == name)
            .map(|p| &p.config)
            .unwrap_or_else(|| panic!("missing loaded config for {name}"));
        assert_eq!(cfg.auto_start, expected_auto_start);
        assert_eq!(
            cfg.command,
            format!("${{DD_PM_CONFIG_DIR}}/services/{name}/run")
        );
        assert_eq!(
            cfg.working_dir.as_deref(),
            Some(format!("${{DD_PM_CONFIG_DIR}}/services/{name}").as_str())
        );
        assert_eq!(cfg.env.get("S6_KEEP_ENV").map(String::as_str), Some("1"));
    }
}

#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_skips_custom_services_with_owner_only_entries() {
    use std::os::unix::fs::{PermissionsExt, symlink};
    use std::process::Command;

    let root = private_tempdir();
    let services_d = root.path().join("services.d");
    let catalog_src = root.path().join("catalog");
    let staging_parent = root.path().join("staging");
    fs::create_dir(&services_d).expect("services.d");
    fs::create_dir(&catalog_src).expect("catalog");
    create_private_staging_parent(&staging_parent);
    // World-writable catalog YAML: the staged copy must be locked down to 0600 even under umask 0000.
    let shipped_yaml = catalog_src.join("shipped.yaml");
    fs::write(&shipped_yaml, "command: /bin/true\nauto_start: true\n").expect("shipped yaml");
    fs::set_permissions(&shipped_yaml, fs::Permissions::from_mode(0o666)).expect("chmod 0666");

    // Owner-only file (0600) inside an otherwise readable service.
    let private_file_svc = services_d.join("private-file");
    fs::create_dir(&private_file_svc).expect("private-file");
    fs::write(private_file_svc.join("run"), "#!/bin/sh\nexec /bin/true\n").expect("run");
    let secret = private_file_svc.join("secret.conf");
    fs::write(&secret, "k=v\n").expect("secret");
    fs::set_permissions(&secret, fs::Permissions::from_mode(0o600)).expect("chmod 0600");

    // Owner-only directory (0700) inside an otherwise readable service.
    let private_dir_svc = services_d.join("private-dir");
    fs::create_dir(&private_dir_svc).expect("private-dir");
    fs::write(private_dir_svc.join("run"), "#!/bin/sh\nexec /bin/true\n").expect("run");
    let state = private_dir_svc.join("state");
    fs::create_dir(&state).expect("state");
    fs::set_permissions(&state, fs::Permissions::from_mode(0o700)).expect("chmod 0700");

    // run is a symlink to an owner-only file outside the service directory.
    let private_run_link_svc = services_d.join("private-run-link");
    fs::create_dir(&private_run_link_svc).expect("private-run-link");
    let private_target = root.path().join("private-run-target");
    fs::write(&private_target, "#!/bin/sh\nexec /bin/true\n").expect("private run target");
    fs::set_permissions(&private_target, fs::Permissions::from_mode(0o600)).expect("chmod 0600");
    symlink(&private_target, private_run_link_svc.join("run")).expect("symlink run");

    // Service directory without the other-search bit (0754): readable, but not searchable by others.
    let no_search_svc = services_d.join("no-search-dir");
    fs::create_dir(&no_search_svc).expect("no-search-dir");
    fs::write(no_search_svc.join("run"), "#!/bin/sh\nexec /bin/true\n").expect("run");
    fs::set_permissions(&no_search_svc, fs::Permissions::from_mode(0o754)).expect("chmod 0754");

    // Readable service that must still be staged.
    let ok_svc = services_d.join("readable");
    fs::create_dir(&ok_svc).expect("readable");
    fs::write(ok_svc.join("run"), "#!/bin/sh\nexec /bin/true\n").expect("run");
    // Owner-executable helper with no other-execute bit: must become executable for group and others.
    let helper = ok_svc.join("helper.sh");
    fs::write(&helper, "#!/bin/sh\nexit 0\n").expect("helper");
    fs::set_permissions(&helper, fs::Permissions::from_mode(0o744)).expect("chmod 0744");
    // Other-readable but not group-readable file (mode 0704): group read must be added for gid 0.
    let group_sparse = ok_svc.join("group-sparse.conf");
    fs::write(&group_sparse, "k=v\n").expect("group sparse");
    fs::set_permissions(&group_sparse, fs::Permissions::from_mode(0o704)).expect("chmod 0704");
    // Group- and other-writable source entries (0777 directory, 0666 file): the staged copy must
    // not stay writable by anyone but its owner, or an unprivileged user could replace run.
    let writable_conf = ok_svc.join("writable.conf");
    fs::write(&writable_conf, "k=v\n").expect("writable conf");
    fs::set_permissions(&writable_conf, fs::Permissions::from_mode(0o666)).expect("chmod 0666");
    fs::set_permissions(&ok_svc, fs::Permissions::from_mode(0o777)).expect("chmod 0777");

    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE
        .replace("/etc/cont-init.d", "/nonexistent-cont-init-dir")
        .replace("/etc/services.d", &services_d.to_string_lossy())
        .replace(
            "/opt/datadog-agent/processes.d/aio",
            &catalog_src.to_string_lossy(),
        )
        .replace(
            "exec /opt/datadog-agent/embedded/bin/dd-procmgrd",
            "printf 'STAGED_DIR=%s\\n' \"$DD_PM_CONFIG_DIR\"; cleanup_dir=\"\"; exit 0",
        );
    let entrypoint = root.path().join("procmgr-all-in-one");
    fs::write(&entrypoint, script).expect("write entrypoint");

    // Run under a permissive umask (0000) to verify staged YAMLs stay 0600.
    let output = Command::new("bash")
        .args(["-c", "umask 0000; exec bash \"$1\"", "_"])
        .arg(&entrypoint)
        .env_remove("BASH_ENV")
        .env_remove("ENV")
        .env("DD_PM_SOCKET_PATH", root.path().join("dd-procmgrd.sock"))
        .env("TMPDIR", &staging_parent)
        .output()
        .expect("run entrypoint");
    let stdout = String::from_utf8_lossy(&output.stdout);
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        output.status.success(),
        "entrypoint failed: {:?}\nstdout:\n{stdout}\nstderr:\n{stderr}",
        output.status.code()
    );
    let staged_dir = stdout
        .lines()
        .find_map(|line| line.strip_prefix("STAGED_DIR="))
        .map(PathBuf::from)
        .unwrap_or_else(|| panic!("missing STAGED_DIR in stdout:\n{stdout}\nstderr:\n{stderr}"));

    for skipped in [
        "private-file",
        "private-dir",
        "private-run-link",
        "no-search-dir",
    ] {
        assert!(
            stderr.contains(&format!("services.d/{skipped}:")),
            "{skipped} must be skipped with a warning\nstderr:\n{stderr}"
        );
        assert!(
            !staged_dir.join(format!("services/{skipped}")).exists(),
            "{skipped} must not be staged"
        );
    }
    assert!(
        !stderr.contains("services.d/readable:"),
        "a readable service must not be skipped\nstderr:\n{stderr}"
    );
    assert!(
        staged_dir.join("services/readable/run").is_file(),
        "readable service must be staged"
    );

    // go+rX: a 0744 helper becomes executable for group and others, and a 0704 file gains group read.
    let staged_helper = fs::metadata(staged_dir.join("services/readable/helper.sh"))
        .expect("staged helper")
        .permissions()
        .mode();
    assert_eq!(
        staged_helper & 0o011,
        0o011,
        "helper must be executable by group and others, got {staged_helper:o}"
    );
    let staged_sparse = fs::metadata(staged_dir.join("services/readable/group-sparse.conf"))
        .expect("staged group-sparse")
        .permissions()
        .mode();
    assert_ne!(
        staged_sparse & 0o040,
        0,
        "group-sparse file must be group-readable, got {staged_sparse:o}"
    );

    // go-w: the 0777 directory and 0666 file must not be group- or other-writable once staged.
    let staged_service_dir = fs::metadata(staged_dir.join("services/readable"))
        .expect("staged service dir")
        .permissions()
        .mode();
    assert_eq!(
        staged_service_dir & 0o022,
        0,
        "staged service directory must not be group- or other-writable, got {staged_service_dir:o}"
    );
    let staged_writable = fs::metadata(staged_dir.join("services/readable/writable.conf"))
        .expect("staged writable conf")
        .permissions()
        .mode();
    assert_eq!(
        staged_writable & 0o022,
        0,
        "staged file must not be group- or other-writable, got {staged_writable:o}"
    );
    // Staged catalog YAMLs must be 0600 (no group or other access) even under umask 0000.
    for yaml_name in ["readable.yaml", "shipped.yaml"] {
        let yaml_mode = fs::metadata(staged_dir.join(yaml_name))
            .expect("staged yaml")
            .permissions()
            .mode();
        assert_eq!(
            yaml_mode & 0o077,
            0,
            "{yaml_name} must not grant group or other access, got {yaml_mode:o}"
        );
    }
}

#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_stages_custom_services_and_loads_catalog() {
    use std::os::unix::fs::{PermissionsExt, symlink};
    use std::process::Command;

    let root = private_tempdir();
    let services_d = root.path().join("services.d");
    let catalog_src = root.path().join("catalog");
    let staging_parent = root.path().join("staging");
    let external = root.path().join("external");
    fs::create_dir(&services_d).expect("services.d");
    fs::create_dir(&catalog_src).expect("catalog");
    create_private_staging_parent(&staging_parent);
    fs::create_dir(&external).expect("external");

    // Seed one shipped catalog YAML to verify collision detection.
    fs::write(
        catalog_src.join("existing-proc.yaml"),
        "description: Existing\ncommand: /bin/true\nauto_start: true\n",
    )
    .expect("existing catalog yaml");

    // 1. Custom service with symlinked non-executable run, inner symlink, finish file, and 0555 dir.
    let target_run = external.join("target-run");
    fs::write(&target_run, "#!/bin/sh\nexec /bin/sleep 60\n").expect("target run");
    fs::set_permissions(&target_run, fs::Permissions::from_mode(0o644)).expect("chmod 0644");
    let target_data = external.join("sibling.txt");
    fs::write(&target_data, "ok\n").expect("sibling");

    let custom_up = services_d.join("custom-up");
    fs::create_dir(&custom_up).expect("custom-up");
    symlink(&target_run, custom_up.join("run")).expect("symlink run");
    symlink(&target_data, custom_up.join("sibling")).expect("symlink sibling");
    fs::write(custom_up.join("finish"), "#!/bin/sh\nexit 0\n").expect("finish");
    // Setuid file and setgid directory: the staged copy must lose both bits.
    let suid_file = custom_up.join("suid-helper");
    fs::write(&suid_file, "#!/bin/sh\nexit 0\n").expect("suid file");
    fs::set_permissions(&suid_file, fs::Permissions::from_mode(0o4755)).expect("chmod 4755");
    let sgid_dir = custom_up.join("sgid-dir");
    fs::create_dir(&sgid_dir).expect("sgid dir");
    fs::set_permissions(&sgid_dir, fs::Permissions::from_mode(0o2755)).expect("chmod 2755");
    // The kernel can silently drop setgid on a group the user is not in. The strip check below
    // proves nothing unless the source bits were actually set.
    assert_ne!(
        fs::metadata(&suid_file)
            .expect("suid metadata")
            .permissions()
            .mode()
            & 0o4000,
        0,
        "the setuid source bit did not stick, so the strip check would pass vacuously"
    );
    assert_ne!(
        fs::metadata(&sgid_dir)
            .expect("sgid metadata")
            .permissions()
            .mode()
            & 0o2000,
        0,
        "the setgid source bit did not stick, so the strip check would pass vacuously"
    );

    // 2. Custom service with a down file.
    let custom_down = services_d.join("custom-down");
    fs::create_dir(&custom_down).expect("custom-down");
    fs::write(custom_down.join("run"), "#!/bin/sh\nexec /bin/true\n").expect("down run");
    fs::write(custom_down.join("down"), "").expect("down marker");

    // 3. Symlinked service directory (cp -RH must follow top-level link).
    let linked_target = external.join("linked-svc-target");
    fs::create_dir(&linked_target).expect("linked target");
    fs::write(linked_target.join("run"), "#!/bin/sh\nexec /bin/true\n").expect("linked run");
    symlink(&linked_target, services_d.join("custom-linked")).expect("symlink service dir");

    // 4. Invalid name and catalog collision (both must be skipped with warnings).
    let bad_name = services_d.join("bad name");
    fs::create_dir(&bad_name).expect("bad name");
    fs::write(bad_name.join("run"), "#!/bin/sh\n").expect("bad run");

    let collision = services_d.join("existing-proc");
    fs::create_dir(&collision).expect("collision");
    fs::write(collision.join("run"), "#!/bin/sh\n").expect("collision run");

    // Redirect /etc/services.d, /opt/datadog-agent/processes.d/aio, and the final exec.
    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE
        .replace("/etc/cont-init.d", "/nonexistent-cont-init-dir")
        .replace("/etc/services.d", &services_d.to_string_lossy())
        .replace(
            "/opt/datadog-agent/processes.d/aio",
            &catalog_src.to_string_lossy(),
        )
        .replace(
            "exec /opt/datadog-agent/embedded/bin/dd-procmgrd",
            "printf 'STAGED_DIR=%s\\n' \"$DD_PM_CONFIG_DIR\"; cleanup_dir=\"\"; exit 0",
        );
    let entrypoint = root.path().join("procmgr-all-in-one");
    fs::write(&entrypoint, script).expect("write entrypoint");

    // Only the script runs against the 0555 source, and the guard restores 0755 on every exit path,
    // including a panic, so tempdir cleanup can always remove the directory.
    struct RestoreMode<'a>(&'a Path);
    impl Drop for RestoreMode<'_> {
        fn drop(&mut self) {
            let _ = fs::set_permissions(self.0, fs::Permissions::from_mode(0o755));
        }
    }
    fs::set_permissions(&custom_up, fs::Permissions::from_mode(0o555)).expect("chmod 0555");
    let output = {
        let _restore = RestoreMode(&custom_up);
        Command::new("bash")
            .arg(&entrypoint)
            .env_remove("BASH_ENV")
            .env_remove("ENV")
            .env("DD_PM_SOCKET_PATH", root.path().join("dd-procmgrd.sock"))
            .env("TMPDIR", &staging_parent)
            .output()
            .expect("run entrypoint")
    };

    let stdout = String::from_utf8_lossy(&output.stdout);
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        output.status.success(),
        "entrypoint failed: {:?}\nstdout:\n{stdout}\nstderr:\n{stderr}",
        output.status.code()
    );

    let staged_dir = stdout
        .lines()
        .find_map(|line| line.strip_prefix("STAGED_DIR="))
        .map(PathBuf::from)
        .unwrap_or_else(|| panic!("missing STAGED_DIR in stdout:\n{stdout}\nstderr:\n{stderr}"));

    // Warnings for finish, invalid name, and catalog collision.
    assert!(
        stderr.contains("custom-up/finish is not run"),
        "stderr:\n{stderr}"
    );
    assert!(
        stderr.contains("bad name: the name cannot be a process name"),
        "stderr:\n{stderr}"
    );
    assert!(
        stderr.contains("existing-proc is already a catalog process"),
        "stderr:\n{stderr}"
    );

    // Staged run is a regular executable file (not a symlink), and source run mode is untouched.
    let staged_run = staged_dir.join("services/custom-up/run");
    let run_meta = fs::symlink_metadata(&staged_run).expect("staged run meta");
    assert!(
        run_meta.file_type().is_file(),
        "staged run must be a regular file"
    );
    assert_eq!(run_meta.permissions().mode() & 0o777, 0o755);
    assert_eq!(
        fs::metadata(&target_run)
            .expect("source run")
            .permissions()
            .mode()
            & 0o777,
        0o644,
        "source run permissions must not be modified"
    );

    // Inner symlink is preserved as a symlink.
    let staged_sibling = staged_dir.join("services/custom-up/sibling");
    assert!(
        fs::symlink_metadata(&staged_sibling)
            .expect("staged sibling")
            .file_type()
            .is_symlink(),
        "inner symlink must be preserved as a symlink"
    );

    // Setuid and setgid bits must be stripped from every staged entry.
    let services = staged_dir.join("services");
    for staged in [
        services.join("custom-up").join("suid-helper"),
        services.join("custom-up").join("sgid-dir"),
        services.join("custom-up"),
    ] {
        let mode = fs::metadata(&staged)
            .expect("staged metadata")
            .permissions()
            .mode();
        assert_eq!(
            mode & 0o6000,
            0,
            "{} keeps setuid/setgid bits (mode {mode:o})",
            staged.display()
        );
    }

    // All generated YAMLs parse cleanly with load_configs.
    let catalog = load_configs(&staged_dir).expect("load staged catalog");
    assert!(
        catalog.invalid.is_empty(),
        "invalid configs: {:?}",
        catalog.invalid
    );
    let by_name: std::collections::HashMap<_, _> = catalog
        .processes
        .into_iter()
        .map(|p| (p.name, p.config))
        .collect();
    assert!(by_name["custom-up"].auto_start);
    assert!(!by_name["custom-down"].auto_start);
    assert!(by_name["custom-linked"].auto_start);
    assert!(!by_name.contains_key("bad name"));
    // The placeholders stay unexpanded, so the daemon expands them at spawn.
    assert_eq!(
        by_name["custom-up"].command,
        "${DD_PM_CONFIG_DIR}/services/custom-up/run"
    );
    assert_eq!(
        by_name["custom-up"].working_dir.as_deref(),
        Some("${DD_PM_CONFIG_DIR}/services/custom-up")
    );
    // A colliding custom service must not replace the shipped catalog entry.
    assert_eq!(by_name["existing-proc"].command, "/bin/true");
}

#[cfg(target_os = "linux")]
#[test]
fn procmgr_all_in_one_stages_nested_other_only_dir_as_non_root() {
    use nix::unistd::Uid;
    use std::os::unix::fs::{PermissionsExt, chown};
    use std::os::unix::process::CommandExt;
    use std::process::Command;

    let is_root = Uid::effective().is_root();
    // Under Bazel's processwrapper-sandbox, TEST_TMPDIR can sit beneath a 0700 _bazel_root
    // ancestor that uid 65534 cannot traverse. Prefer /tmp when root so nobody can reach it.
    let root = if is_root {
        tempfile::tempdir_in("/tmp").unwrap_or_else(|_| private_tempdir())
    } else {
        private_tempdir()
    };
    fs::set_permissions(root.path(), fs::Permissions::from_mode(0o755)).expect("chmod root");
    let services_d = root.path().join("services.d");
    let catalog_src = root.path().join("catalog");
    let staging_parent = root.path().join("staging");
    fs::create_dir(&services_d).expect("services.d");
    fs::create_dir(&catalog_src).expect("catalog");
    create_private_staging_parent(&staging_parent);
    fs::set_permissions(&services_d, fs::Permissions::from_mode(0o755)).expect("chmod services.d");
    fs::set_permissions(&catalog_src, fs::Permissions::from_mode(0o755))
        .expect("chmod catalog_src");

    let svc = services_d.join("other-only-nested");
    fs::create_dir(&svc).expect("service dir");
    fs::write(svc.join("run"), "#!/bin/sh\nexec /bin/true\n").expect("run");
    fs::set_permissions(svc.join("run"), fs::Permissions::from_mode(0o755)).expect("chmod run");
    let nested = svc.join("nested");
    fs::create_dir(&nested).expect("nested dir");
    let data = nested.join("data.conf");
    fs::write(&data, "k=v\n").expect("data");

    // Restore owner permissions before tempdir drops, even if the test panics.
    struct RestoreTree<'a>(&'a Path, &'a Path, &'a Path);
    impl Drop for RestoreTree<'_> {
        fn drop(&mut self) {
            let _ = fs::set_permissions(self.0, fs::Permissions::from_mode(0o755));
            let _ = fs::set_permissions(self.1, fs::Permissions::from_mode(0o755));
            let _ = fs::set_permissions(self.2, fs::Permissions::from_mode(0o644));
        }
    }
    let _restore = RestoreTree(&svc, &nested, &data);

    // Single-UID user namespaces (such as Bazel's linux-sandbox) report uid 0 but reject
    // uid/gid 65534 with EINVAL, and a private TMPDIR ancestor can block traversal. Probe
    // before dropping privileges so the test only takes the nobody path where supported.
    let drop_to_nobody = is_root
        && Command::new("test")
            .arg("-x")
            .arg(root.path())
            .uid(65534)
            .gid(65534)
            .status()
            .is_ok_and(|status| status.success())
        && chown(&staging_parent, Some(65534), Some(65534)).is_ok();

    if drop_to_nobody {
        // Own the source as root with 0055/0044 (zero owner bits, readable/searchable via group
        // and other bits so inheriting supplementary gid 0 still allows cp to read the source)
        // and run the entrypoint as nobody (65534). cp --preserve=mode copies nested as owned
        // by 65534 with mode 0055; without recursive chmod u+rwX on the private copy, find
        // cannot descend into nested and skips the service.
        fs::set_permissions(&data, fs::Permissions::from_mode(0o044)).expect("chmod 0044");
        fs::set_permissions(&nested, fs::Permissions::from_mode(0o055)).expect("chmod 0055");
        fs::set_permissions(&staging_parent, fs::Permissions::from_mode(0o700))
            .expect("chmod staging_parent");
    } else {
        fs::set_permissions(&data, fs::Permissions::from_mode(0o444)).expect("chmod 0444");
        fs::set_permissions(&nested, fs::Permissions::from_mode(0o555)).expect("chmod 0555");
    }
    // Read-only 0555 service directory must still stage for a non-root caller.
    fs::set_permissions(&svc, fs::Permissions::from_mode(0o555)).expect("chmod 0555");

    let script = ENTRYPOINT_PROCMGR_ALL_IN_ONE
        .replace("/etc/cont-init.d", "/nonexistent-cont-init-dir")
        .replace("/etc/services.d", &services_d.to_string_lossy())
        .replace(
            "/opt/datadog-agent/processes.d/aio",
            &catalog_src.to_string_lossy(),
        )
        .replace(
            "exec /opt/datadog-agent/embedded/bin/dd-procmgrd",
            "printf 'STAGED_DIR=%s\\n' \"$DD_PM_CONFIG_DIR\"; cleanup_dir=\"\"; exit 0",
        );
    let entrypoint = root.path().join("procmgr-all-in-one");
    fs::write(&entrypoint, script).expect("write entrypoint");
    fs::set_permissions(&entrypoint, fs::Permissions::from_mode(0o755)).expect("chmod entrypoint");

    // Also set a restrictive umask (0077) to verify cp -L --preserve=mode keeps run readable.
    let mut cmd = Command::new("bash");
    cmd.args(["-c", "umask 0077; exec bash \"$1\"", "_"])
        .arg(&entrypoint)
        .env_remove("BASH_ENV")
        .env_remove("ENV")
        .env("DD_PM_SOCKET_PATH", root.path().join("dd-procmgrd.sock"))
        .env("TMPDIR", &staging_parent);
    if drop_to_nobody {
        cmd.uid(65534).gid(65534);
    }
    let output = cmd.output().expect("run entrypoint");
    let stdout = String::from_utf8_lossy(&output.stdout);
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        output.status.success(),
        "entrypoint failed: {:?}\nstdout:\n{stdout}\nstderr:\n{stderr}",
        output.status.code()
    );
    let staged_dir = stdout
        .lines()
        .find_map(|line| line.strip_prefix("STAGED_DIR="))
        .map(PathBuf::from)
        .unwrap_or_else(|| panic!("missing STAGED_DIR in stdout:\n{stdout}\nstderr:\n{stderr}"));

    assert!(
        !stderr.contains("services.d/other-only-nested:"),
        "service with other-readable/searchable nested dir must not be skipped\nstderr:\n{stderr}"
    );
    assert!(
        staged_dir.join("services/other-only-nested/run").is_file(),
        "service run file must be staged"
    );
    assert!(
        staged_dir
            .join("services/other-only-nested/nested/data.conf")
            .is_file(),
        "nested file must be staged"
    );
}
