// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

#[cfg(unix)]
mod staging;
#[cfg(unix)]
mod unix;
#[cfg(windows)]
mod windows;

#[cfg(unix)]
pub use self::staging::remove_startup_staging_dir;
#[cfg(unix)]
pub(crate) use self::staging::{staging_cleanup_refusal, staging_cleanup_requested};
#[cfg(unix)]
pub use self::unix::*;

#[cfg(windows)]
pub use self::windows::*;

use crate::spawn::SpawnProfile;
use std::time::Duration;

/// How long shutdown may spend on staging cleanup once the children have stopped. Draining the
/// process groups and removing the staging directory share this one budget, so cleanup adds at
/// most this long to shutdown.
pub(crate) const STAGING_CLEANUP_BUDGET: Duration = Duration::from_secs(5);

/// Initial status user for a managed process. On Windows, also returns a cached agent
/// spawn credential when the profile needs one.
#[cfg(unix)]
pub(crate) fn initial_spawn_identity(process_name: &str, profile: SpawnProfile) -> String {
    unix::intended_spawn_user(process_name, profile)
}

#[cfg(windows)]
pub(crate) fn initial_spawn_identity(
    process_name: &str,
    profile: SpawnProfile,
) -> (String, Option<windows::SpawnCredential>) {
    windows::resolve_initial_spawn_identity(process_name, profile)
}

#[cfg(not(unix))]
pub fn remove_startup_staging_dir(_deadline: Duration) {}

/// Windows has no staging cleanup and no process groups to wait for.
#[cfg(not(unix))]
pub(crate) fn staging_cleanup_requested() -> bool {
    false
}

/// Windows has no staging cleanup, so no directory can be refused.
#[cfg(not(unix))]
pub(crate) fn staging_cleanup_refusal(_deadline: Duration) -> Option<String> {
    None
}

/// Windows has no process groups to wait for, so there is nothing to hold cleanup back.
#[cfg(not(unix))]
pub(crate) fn remaining_process_groups(_pids: &[u32], _deadline: Duration) -> Vec<u32> {
    Vec::new()
}

/// Windows has no process groups, so the ledger records nothing and shutdown waits on nothing.
/// The braces matter: clippy rejects `default()` on a unit struct under `-D warnings`.
#[cfg(not(unix))]
#[derive(Default)]
pub(crate) struct GroupLedger {}

#[cfg(not(unix))]
impl GroupLedger {
    pub(crate) fn record(&self, _pid: u32) {}

    pub(crate) fn snapshot(&self) -> Vec<u32> {
        Vec::new()
    }

    pub(crate) fn prune_emptied(&self) {}
}
