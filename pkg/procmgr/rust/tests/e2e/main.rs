// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

#[path = "../helpers/mod.rs"]
mod helpers;

mod cli_contracts;
mod config_gates;
mod config_status;
mod crashed_state;
mod create;
#[cfg(unix)]
mod critical_exit;
mod daemon_shutdown;
mod daemon_startup;
mod ddot;
mod describe;
mod env_files;
mod fixtures;
mod identity;
mod list;
#[cfg(windows)]
mod privileged_allowlist;
mod process_control;
#[cfg(target_os = "linux")]
mod reaper;
mod reload;
mod restart_burst;
mod skipped;
