// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use std::collections::HashMap;
use std::os::windows::ffi::OsStrExt;
use std::ptr;

use super::super::child_env::merge_legacy_scm_env;
use super::super::merge_env_overrides;
use super::super::wide::WideEnvBlock;
use crate::spawn::SpawnRequest;
use anyhow::{Result, bail};
use windows_sys::Win32::Foundation::HANDLE;
use windows_sys::Win32::Security::{DuplicateTokenEx, SecurityDelegation, TokenPrimary};
use windows_sys::Win32::System::SystemServices::MAXIMUM_ALLOWED;

fn build_child_env_vars(
    process_name: &str,
    mut vars: HashMap<String, String>,
    inherited: &[(String, String)],
    config_overrides: &[(String, String)],
    inherit_supervisor_env: bool,
) -> HashMap<String, String> {
    if inherit_supervisor_env {
        // Supervisor PATH is already a complete value. Apply it before the
        // legacy service block so that block appends to it instead of the
        // other way around.
        merge_env_overrides(&mut vars, inherited);
        merge_legacy_scm_env(process_name, &mut vars);
    } else {
        merge_legacy_scm_env(process_name, &mut vars);
        merge_env_overrides(&mut vars, inherited);
    }
    merge_env_overrides(&mut vars, config_overrides);
    vars
}

pub(crate) fn build_windows_command_line(command: &str, args: &[String]) -> String {
    let mut cmdline = windows_command_line_arg(command);
    for arg in args {
        cmdline.push(' ');
        cmdline.push_str(&windows_command_line_arg(arg));
    }
    cmdline
}

pub(crate) fn env_block_from_baseline_plus_overrides(
    process_name: &str,
    token: HANDLE,
    request: &SpawnRequest,
) -> Result<WideEnvBlock> {
    let inherit_supervisor_env = request.inherit_supervisor_env();
    // A same-user child already carries the supervisor environment in `inherited_env()`.
    // Starting from the account block as well would append that PATH a second time.
    let baseline = if inherit_supervisor_env {
        HashMap::new()
    } else {
        super::super::baseline_env_vars_for_spawn(process_name, token)
    };
    let vars = build_child_env_vars(
        process_name,
        baseline,
        request.inherited_env(),
        request.config_env(),
        inherit_supervisor_env,
    );
    Ok(env_vars_to_wide_block(&vars))
}

pub(crate) fn duplicate_primary_token(context: &str, token: HANDLE) -> Result<HANDLE> {
    let mut primary_token: HANDLE = ptr::null_mut();
    let ok = unsafe {
        DuplicateTokenEx(
            token,
            MAXIMUM_ALLOWED,
            ptr::null(),
            SecurityDelegation,
            TokenPrimary,
            &mut primary_token,
        )
    };
    if ok == 0 {
        bail!(
            "[{context}] DuplicateTokenEx failed: {}",
            std::io::Error::last_os_error()
        );
    }
    Ok(primary_token)
}

pub(crate) fn env_vars_to_wide_block(vars: &HashMap<String, String>) -> WideEnvBlock {
    let mut keys: Vec<&String> = vars.keys().collect();
    keys.sort_by(|a, b| {
        a.to_ascii_lowercase()
            .cmp(&b.to_ascii_lowercase())
            .then_with(|| a.cmp(b))
    });

    let mut block: Vec<u16> = Vec::new();
    for k in keys {
        let kv = format!("{k}={}", vars[k]);
        block.extend(std::ffi::OsStr::new(&kv).encode_wide());
        block.push(0);
    }
    // Even an empty environment needs two terminators. The sandbox API rejects
    // a block without both, and may otherwise read beyond its allocation.
    if block.is_empty() {
        block.push(0);
    }
    block.push(0);
    WideEnvBlock::new(block)
}

fn windows_command_line_arg(s: &str) -> String {
    if s.is_empty() {
        return "\"\"".to_string();
    }
    if !s.chars().any(|ch| ch.is_whitespace() || ch == '"') {
        return s.to_string();
    }

    let mut out = String::new();
    out.push('"');
    let mut backslashes = 0usize;
    for ch in s.chars() {
        match ch {
            '\\' => backslashes += 1,
            '"' => {
                out.push_str(&"\\".repeat(backslashes * 2 + 1));
                out.push('"');
                backslashes = 0;
            }
            _ => {
                out.push_str(&"\\".repeat(backslashes));
                out.push(ch);
                backslashes = 0;
            }
        }
    }
    out.push_str(&"\\".repeat(backslashes * 2));
    out.push('"');
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn empty_environment_is_double_null_terminated() {
        let environment = env_vars_to_wide_block(&HashMap::new());
        assert_eq!(environment.as_wide_slice(), &[0, 0]);
    }

    #[test]
    fn command_line_preserves_args_without_spaces() {
        let line = build_windows_command_line(
            "ping.exe",
            &["-n".to_string(), "61".to_string(), "127.0.0.1".to_string()],
        );
        assert_eq!(line, "ping.exe -n 61 127.0.0.1");
    }

    #[test]
    fn command_line_quotes_only_when_needed_for_cmd_c() {
        let line = build_windows_command_line("cmd.exe", &["/C".to_string(), "exit 1".to_string()]);
        assert_eq!(line, r#"cmd.exe /C "exit 1""#);
    }

    #[test]
    fn command_line_quotes_paths_with_spaces() {
        let line = build_windows_command_line(r"C:\Program Files\app.exe", &["--flag".to_string()]);
        assert_eq!(line, r#""C:\Program Files\app.exe" --flag"#);
    }

    #[test]
    fn env_block_is_sorted_case_insensitively() {
        let mut vars = HashMap::new();
        vars.insert("ZZZ".to_string(), "1".to_string());
        vars.insert("aaa".to_string(), "2".to_string());
        vars.insert("BBB".to_string(), "3".to_string());

        let block = env_vars_to_wide_block(&vars);
        let entries = wide_block_entries(block.as_wide_slice());
        assert_eq!(entries, ["aaa=2", "BBB=3", "ZZZ=1"]);
    }

    fn wide_block_entries(block: &[u16]) -> Vec<String> {
        let mut entries = Vec::new();
        let mut start = 0usize;
        for (i, &unit) in block.iter().enumerate() {
            if unit == 0 {
                if i == start {
                    break;
                }
                entries.push(String::from_utf16_lossy(&block[start..i]));
                start = i + 1;
            }
        }
        entries
    }
}
