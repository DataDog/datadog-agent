// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! The sub tasks of the `new-e2e-data-security` scan scenarios, so each engine's unit tests can
//! check that it accepts their connections without a database, before the e2e job runs.

use std::collections::HashMap;
use std::path::{Path, PathBuf};

use anyhow::Result;
use serde_yaml::Value;

use crate::config::SubTask;

/// This crate's directory, from the repository root.
const CRATE_DIR: &str = "pkg/collector/sharedlibrary/rustchecks/checks/datasecurity";

/// The e2e fixtures (`:scan_scenarios` in its `BUILD.bazel`), from the repository root.
const FIXTURES: &str = "test/new-e2e/tests/data-security/fixtures";

/// Root certificate of this crate's tests, used in place of the e2e host's.
const TEST_ROOT_CERT: &str = "testdata/root.crt";

/// Fails the test for each scenario sub task whose connection `check` refuses, unless the
/// scenario expects that refusal as the sub task's `failureReason`.
pub(super) fn assert_connections_accepted(engine: &str, check: impl Fn(&SubTask) -> Result<()>) {
    let refused: Vec<String> = sub_tasks(engine)
        .into_iter()
        .filter_map(|(file, sub_task, failure_reason)| {
            let err = format!("{:#}", check(&sub_task).err()?);
            if failure_reason.is_some_and(|reason| reason.contains(&err)) {
                return None;
            }
            Some(format!("{file} {}: {err}", sub_task.sub_task_id))
        })
        .collect();
    assert!(
        refused.is_empty(),
        "{engine} refuses these e2e scenario connections: {refused:#?}"
    );
}

/// Each sub task of `fixtures/<engine>/scenarios/*.yaml`, read as the check reads `scan_data`,
/// with its file name and the `failureReason` the scenario expects for it.
fn sub_tasks(engine: &str) -> Vec<(String, SubTask, Option<String>)> {
    // Absolute under cargo; relative to the runfiles root, the working directory, under Bazel.
    let crate_dir = std::env::var("CARGO_MANIFEST_DIR").unwrap();
    let repo_root = crate_dir
        .strip_suffix(CRATE_DIR)
        .unwrap_or_else(|| panic!("CARGO_MANIFEST_DIR {crate_dir} doesn't end with {CRATE_DIR}"));
    let dir = Path::new(repo_root)
        .join(FIXTURES)
        .join(engine)
        .join("scenarios");
    let mut paths: Vec<PathBuf> = std::fs::read_dir(&dir)
        .unwrap_or_else(|err| panic!("{}: {err}", dir.display()))
        .map(|entry| entry.unwrap().path())
        .filter(|path| path.extension().is_some_and(|ext| ext == "yaml"))
        .collect();
    paths.sort();
    assert!(!paths.is_empty(), "no scenario in {}", dir.display());

    let root_cert = Path::new(&crate_dir).join(TEST_ROOT_CERT);
    let mut sub_tasks = Vec::new();
    for path in paths {
        let file = path.file_name().unwrap().to_string_lossy().into_owned();
        let raw = std::fs::read_to_string(&path).unwrap();
        let doc: Value = serde_yaml::from_str(&raw).unwrap_or_else(|err| panic!("{file}: {err}"));
        // Same as `CheckConfig::from_instance`: a YAML value, then `from_value`.
        let scan_data: Vec<SubTask> = serde_yaml::from_value(doc["scan_data"].clone())
            .unwrap_or_else(|err| panic!("{file}: scan_data: {err}"));
        assert!(!scan_data.is_empty(), "{file}: no scan_data");
        let mut failure_reasons = failure_reasons(&doc);
        for mut sub_task in scan_data {
            // Only the e2e host has its files; whether they exist is for the e2e to check.
            if let Some(path) = sub_task.connection.ssl_root_cert.as_mut()
                && Path::new(path).is_absolute()
                && !Path::new(path).exists()
            {
                *path = root_cert.to_string_lossy().into_owned();
            }
            let failure_reason = failure_reasons.remove(&sub_task.sub_task_id);
            sub_tasks.push((file.clone(), sub_task, failure_reason));
        }
    }
    sub_tasks
}

/// The expected `failureReason` of each sub task, by sub task ID.
fn failure_reasons(doc: &Value) -> HashMap<String, String> {
    let mut reasons = HashMap::new();
    for result in doc["expected"].as_sequence().into_iter().flatten() {
        for scan in result["scanResults"].as_sequence().into_iter().flatten() {
            let metadata = &scan["scanMetadata"]["scanTaskMetadata"];
            if let (Some(id), Some(reason)) = (
                metadata["subTaskId"].as_str(),
                metadata["failureReason"].as_str(),
            ) {
                reasons.insert(id.to_string(), reason.to_string());
            }
        }
    }
    reasons
}
