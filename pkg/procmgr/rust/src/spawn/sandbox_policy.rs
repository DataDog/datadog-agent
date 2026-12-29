// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! The PAR executor's Windows sandbox policy. Keep the inherited service token
//! and integrity level so native PowerShell service control remains available.
//! AppContainer's filesystem/network policies cannot be combined with that
//! requirement; this policy applies Win32k lockdown and job UI restrictions.

use anyhow::{Result, ensure};
use serde::Deserialize;

// JOB_OBJECT_UILIMIT_ALL: handles, clipboard read/write, system parameters,
// display settings, global atoms, desktops, and ExitWindows.
pub(crate) const ALL_UI_RESTRICTIONS: u64 = 0xff;

#[derive(Debug, Clone, PartialEq, Deserialize)]
#[serde(default, deny_unknown_fields)]
pub(crate) struct WindowsSandboxPolicy {
    pub(crate) disallow_win32k_system_calls: bool,
    pub(crate) ui_restrictions: u64,
}

impl Default for WindowsSandboxPolicy {
    fn default() -> Self {
        Self {
            disallow_win32k_system_calls: true,
            ui_restrictions: ALL_UI_RESTRICTIONS,
        }
    }
}

impl WindowsSandboxPolicy {
    pub(crate) fn validate(&self) -> Result<()> {
        ensure!(
            self.ui_restrictions & !ALL_UI_RESTRICTIONS == 0,
            "windows_sandbox.ui_restrictions contains unsupported JOB_OBJECT_UILIMIT bits"
        );
        Ok(())
    }

    #[cfg(any(windows, test))]
    pub(crate) fn compile(&self) -> Result<Vec<u8>> {
        self.validate()?;
        let mut builder = flatbuffers::FlatBufferBuilder::new();
        let version = builder.create_string("0.1.0");
        let table = builder.start_table();
        // SandboxSpec.fbs vtable slots are part of the OS ABI, including the
        // deprecated integrity_level field at index 2. Do not compact them.
        // Source: microsoft/mxc, c47ab4f1db7215ca7305ba32a0996ea243806b76,
        // external/windows-sdk/BaseContainerSpecification.fbs.
        builder.push_slot_always(4, version); // version, field 0 (required)
        builder.push_slot(10, self.disallow_win32k_system_calls, false); // field 3
        builder.push_slot(12, self.ui_restrictions, 0u64); // field 4
        builder.push_slot(24, 1i8, 0i8); // integrity, field 10: inherit
        // app_container (field 1) stays false. Fields 6-9 (capabilities,
        // filesystem grants, network policy) require AppContainer and stay absent.
        let table = builder.end_table(table);
        builder.finish(table, Some("SBOX"));
        Ok(builder.finished_data().to_vec())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use flatbuffers::{ForwardsUOffset, Table};

    fn root(bytes: &[u8]) -> Table<'_> {
        assert_eq!(&bytes[4..8], b"SBOX");
        let offset = u32::from_le_bytes(bytes[..4].try_into().unwrap()) as usize;
        // SAFETY: the buffer was just built by FlatBufferBuilder in this module.
        unsafe { Table::new(bytes, offset) }
    }

    #[test]
    fn default_policy_encodes_all_compatible_restrictions() {
        let bytes = WindowsSandboxPolicy::default().compile().unwrap();
        let table = root(&bytes);
        // Read the public OS schema slots, rather than comparing Rust structs.
        unsafe {
            assert_eq!(table.get::<ForwardsUOffset<&str>>(4, None), Some("0.1.0"));
            assert_eq!(table.get::<bool>(6, Some(false)), Some(false));
            assert_eq!(table.get::<bool>(10, Some(false)), Some(true));
            assert_eq!(table.get::<u64>(12, Some(0)), Some(0xff));
            assert_eq!(table.get::<i8>(24, Some(0)), Some(1));
            for slot in [16, 18, 20, 22] {
                assert_eq!(table.vtable().get(slot), 0, "AppContainer-only slot {slot}");
            }
        }
    }

    #[test]
    fn configured_restrictions_are_encoded() {
        let policy: WindowsSandboxPolicy =
            serde_yaml::from_str("disallow_win32k_system_calls: false\nui_restrictions: 192\n")
                .unwrap();
        let bytes = policy.compile().unwrap();
        let table = root(&bytes);
        unsafe {
            assert_eq!(table.get::<bool>(10, Some(false)), Some(false));
            assert_eq!(table.get::<u64>(12, Some(0)), Some(192));
            assert_eq!(table.get::<i8>(24, Some(0)), Some(1));
        }
    }

    #[test]
    fn policy_typos_and_unsupported_flags_fail_closed() {
        for yaml in [
            "ui_restrictons: 255",
            "app_container: true",
            "capabilities: internetClient",
            "ui_restrictions: -1",
            "ui_restrictions: invalid",
        ] {
            assert!(
                serde_yaml::from_str::<WindowsSandboxPolicy>(yaml).is_err(),
                "accepted unsupported policy: {yaml}"
            );
        }
        let policy: WindowsSandboxPolicy = serde_yaml::from_str("ui_restrictions: 256").unwrap();
        assert!(policy.compile().is_err(), "unsupported UI bit must fail");
    }
}
