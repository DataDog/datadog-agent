// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Process-manager daemon entry point.
//!
//! On Windows this binary doubles as the SCM service: normal daemon startup calls
//! `StartServiceCtrlDispatcherW` first and, if SCM is not the launcher,
//! falls back to console mode. The internal signaling-helper mode bypasses SCM
//! initialization. On Unix it runs as a plain console daemon.

fn main() {
    // Must stay the first action in main: Unix installs early stop handlers and Windows
    // dispatches the internal console-signal helper inside `dd_procmgrd::run()`.
    match dd_procmgrd::run() {
        Ok(0) => {}
        Ok(code) => std::process::exit(code),
        Err(e) => {
            eprintln!("dd-procmgrd failed: {e:#}");
            std::process::exit(1);
        }
    }
}
