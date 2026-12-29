// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

use clap::{Parser, Subcommand};
use dd_procmgr_client::proto;
use dd_procmgr_client::proto::process_manager_client::ProcessManagerClient;
use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::process::ExitCode;
use tonic::transport::Channel;

#[derive(Parser)]
#[command(name = "dd-procmgr", about = "CLI for dd-procmgrd process manager")]
struct Cli {
    /// Override the daemon socket path (default: DD_PM_SOCKET_PATH, else the platform
    /// default. On Unix, if the platform default is absent and the fallback socket
    /// /opt/datadog-agent/run/dd-procmgrd.sock exists, that socket is used instead)
    #[arg(long, global = true)]
    socket: Option<String>,

    /// Output JSON instead of human-readable format
    #[arg(long, global = true)]
    json: bool,

    #[command(subcommand)]
    command: Commands,
}

#[derive(Subcommand)]
#[allow(clippy::large_enum_variant)]
enum Commands {
    /// List all managed processes
    List,
    /// Show detailed information about a process
    Describe {
        /// Process name or UUID
        name_or_uuid: String,
    },
    /// Show daemon status summary
    Status,
    /// Show daemon configuration info
    Config,
    /// Start a process
    Start {
        /// Process name or UUID
        name_or_uuid: String,
    },
    /// Stop a process
    Stop {
        /// Process name or UUID
        name_or_uuid: String,
    },
    /// Create a new process definition
    Create {
        /// Process name
        #[arg(long)]
        name: String,
        /// Executable path
        #[arg(long)]
        command: String,
        /// Command arguments (repeatable)
        #[arg(long, num_args = 1..)]
        args: Vec<String>,
        /// Environment variable KEY=VALUE (repeatable)
        #[arg(long, value_name = "KEY=VALUE")]
        env: Vec<String>,
        /// Working directory
        #[arg(long)]
        working_dir: Option<String>,
        /// Stdout redirect (path or "inherit")
        #[arg(long)]
        stdout: Option<String>,
        /// Stderr redirect (path or "inherit")
        #[arg(long)]
        stderr: Option<String>,
        /// Restart policy: never, always, on-failure, on-success
        #[arg(long)]
        restart_policy: Option<String>,
        /// Human-readable description
        #[arg(long)]
        description: Option<String>,
        /// Start only if this path exists
        #[arg(long)]
        condition_path_exists: Option<String>,
        /// Start the process automatically (default)
        #[arg(long, default_value_t = true, overrides_with = "no_auto_start")]
        auto_start: bool,
        /// Do not start the process automatically
        #[arg(long)]
        no_auto_start: bool,
        /// Start after this process (repeatable). Shutdown stops this process before it.
        #[arg(long)]
        after: Vec<String>,
        /// Start before this process (repeatable). Shutdown stops this process after it.
        #[arg(long)]
        before: Vec<String>,
    },
    /// Reload daemon configuration from disk
    Reload,
}

#[tokio::main]
async fn main() -> ExitCode {
    let cli = Cli::parse();
    match run(cli).await {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("Error: {}", e.message);
            ExitCode::from(e.exit_code)
        }
    }
}

/// Exit code of `reload` when the daemon refused it and kept its current processes. Callers
/// tell a refused reload from other failures by this code, so it must not change.
const RELOAD_REFUSED_EXIT_CODE: u8 = 3;

const FAILURE_EXIT_CODE: u8 = 1;

struct CliError {
    message: String,
    exit_code: u8,
}

impl From<String> for CliError {
    fn from(message: String) -> Self {
        Self {
            message,
            exit_code: FAILURE_EXIT_CODE,
        }
    }
}

/// Fallback socket path when `/var/run/datadog-procmgrd/dd-procmgrd.sock` is absent.
/// Used by `docker exec` / `kubectl exec` when an entrypoint falls back to `/opt/datadog-agent/run`
/// (entrypoint-exported `DD_PM_SOCKET_PATH` is not inherited by exec sessions). Note that if
/// `/opt/datadog-agent/run` is shared across containers, a stale or foreign socket there can be
/// picked up while the container's own default socket is absent.
#[cfg(unix)]
const AIO_SOCKET_PATH: &str = "/opt/datadog-agent/run/dd-procmgrd.sock";

fn socket_candidates(socket_override: Option<&str>, env_socket: Option<String>) -> Vec<PathBuf> {
    if let Some(path) = socket_override.map(str::to_owned).or(env_socket) {
        return vec![PathBuf::from(path)];
    }
    #[cfg_attr(not(unix), allow(unused_mut))]
    let mut candidates = vec![dd_procmgr_client::default_ipc_path()];
    #[cfg(unix)]
    candidates.push(PathBuf::from(AIO_SOCKET_PATH));
    candidates
}

/// A single candidate is not probed, because probing a Windows named pipe opens it.
fn select_socket_path(candidates: &[PathBuf]) -> &Path {
    let first = &candidates[0];
    if candidates.len() == 1 {
        return first;
    }
    candidates
        .iter()
        .find(|path| path.exists())
        .unwrap_or(first)
}

fn connect_error(path: &Path, candidates: &[PathBuf], err: impl std::fmt::Display) -> String {
    let mut msg = format!("failed to connect to {}: {err}", path.display());
    if candidates.len() > 1 {
        let tried: Vec<String> = candidates.iter().map(|p| p.display().to_string()).collect();
        msg.push_str(&format!(
            " (looked for {}, pass --socket or set DD_PM_SOCKET_PATH to choose)",
            tried.join(" and ")
        ));
    }
    msg
}

async fn connect(socket_override: Option<&str>) -> Result<ProcessManagerClient<Channel>, String> {
    let candidates = socket_candidates(socket_override, std::env::var("DD_PM_SOCKET_PATH").ok());
    let path = select_socket_path(&candidates);
    let channel = dd_procmgr_client::connect(path)
        .await
        .map_err(|e| connect_error(path, &candidates, e))?;
    Ok(ProcessManagerClient::new(channel))
}

async fn run(cli: Cli) -> Result<(), CliError> {
    let mut client = connect(cli.socket.as_deref()).await?;
    let json = cli.json;

    let result = match cli.command {
        Commands::List => cmd_list(&mut client, json).await,
        Commands::Describe { name_or_uuid } => cmd_describe(&mut client, &name_or_uuid, json).await,
        Commands::Status => cmd_status(&mut client, json).await,
        Commands::Config => cmd_config(&mut client, json).await,
        Commands::Start { name_or_uuid } => cmd_start(&mut client, &name_or_uuid, json).await,
        Commands::Stop { name_or_uuid } => cmd_stop(&mut client, &name_or_uuid, json).await,
        Commands::Create {
            name,
            command,
            args,
            env,
            working_dir,
            stdout,
            stderr,
            restart_policy,
            description,
            condition_path_exists,
            auto_start,
            no_auto_start,
            after,
            before,
        } => {
            let env_map = parse_env_args(&env)?;
            let effective_auto_start = if no_auto_start { false } else { auto_start };
            cmd_create(
                &mut client,
                json,
                &name,
                &command,
                &args,
                env_map,
                working_dir.as_deref(),
                stdout.as_deref(),
                stderr.as_deref(),
                restart_policy.as_deref(),
                description.as_deref(),
                condition_path_exists.as_deref(),
                effective_auto_start,
                &after,
                &before,
            )
            .await
        }
        Commands::Reload => return cmd_reload(&mut client, json).await,
    };
    Ok(result?)
}

fn parse_env_args(args: &[String]) -> Result<HashMap<String, String>, String> {
    let mut map = HashMap::new();
    for arg in args {
        let (k, v) = arg
            .split_once('=')
            .ok_or_else(|| format!("invalid --env format '{arg}': expected KEY=VALUE"))?;
        map.insert(k.to_string(), v.to_string());
    }
    Ok(map)
}

fn grpc_err(e: tonic::Status) -> String {
    format!("{}: {}", e.code(), e.message())
}

fn state_name(val: i32) -> &'static str {
    match proto::ProcessState::try_from(val) {
        Ok(proto::ProcessState::Unknown) => "Unknown",
        Ok(proto::ProcessState::Created) => "Created",
        Ok(proto::ProcessState::Starting) => "Starting",
        Ok(proto::ProcessState::Running) => "Running",
        Ok(proto::ProcessState::Stopping) => "Stopping",
        Ok(proto::ProcessState::Stopped) => "Stopped",
        Ok(proto::ProcessState::Crashed) => "Crashed",
        Ok(proto::ProcessState::Exited) => "Exited",
        Ok(proto::ProcessState::Failed) => "Failed",
        Ok(proto::ProcessState::InvalidConfig) => "InvalidConfig",
        Ok(proto::ProcessState::Skipped) => "Skipped",
        Err(_) => "Unknown",
    }
}

fn short_uuid(uuid: &str) -> &str {
    if uuid.len() >= 8 { &uuid[..8] } else { uuid }
}

/// Same rule as `platform::is_crash_exit` on Windows: `STATUS_SEVERITY_ERROR`,
/// plus the terminating codes below that severity (`STATUS_BREAKPOINT`,
/// `STATUS_SINGLE_STEP`, `STATUS_FATAL_APP_EXIT`). Repeated here because the CLI
/// binary does not link the daemon library, and because it must label a retained
/// exit code once the process has restarted out of `Crashed`. Change both together.
fn is_windows_crash_exit_code(code: i32) -> bool {
    let code = code as u32;
    code >> 30 == 0b11 || matches!(code, 0x8000_0003 | 0x8000_0004 | 0x4000_0015)
}

/// Classifies from the stored exit, not the current state: `spawn()` keeps the
/// last exit while moving back to `Starting` and `Running`, so a Windows crash
/// followed by a restart must still render as `exception 0xC0000005` rather
/// than `exit -1073741819`. Unix crashes carry a signal and render as
/// `signal 11`.
fn format_last_exit(exit_code: Option<i32>, signal: Option<i32>) -> String {
    if let Some(sig) = signal {
        format!("signal {sig}")
    } else if let Some(code) = exit_code {
        if cfg!(windows) && is_windows_crash_exit_code(code) {
            format!("exception {:#010X}", code as u32)
        } else {
            format!("exit {code}")
        }
    } else {
        "-".to_string()
    }
}

fn print_fixed_width_table(headers: &[&str], rows: &[Vec<String>]) {
    let widths: Vec<usize> = headers
        .iter()
        .enumerate()
        .map(|(col, header)| {
            rows.iter()
                .filter_map(|row| row.get(col))
                .map(String::len)
                .fold(header.len(), usize::max)
        })
        .collect();

    let format_row = |cells: &[&str]| {
        cells
            .iter()
            .zip(&widths)
            .map(|(cell, &width)| format!("{cell:<width$}"))
            .collect::<Vec<_>>()
            .join("  ")
    };

    println!("{}", format_row(headers));
    for row in rows {
        let cells: Vec<&str> = row.iter().map(String::as_str).collect();
        println!("{}", format_row(&cells));
    }
}

async fn cmd_list(client: &mut ProcessManagerClient<Channel>, json: bool) -> Result<(), String> {
    let resp = client
        .list(proto::ListRequest {})
        .await
        .map_err(grpc_err)?
        .into_inner();

    if json {
        let items: Vec<serde_json::Value> = resp
            .processes
            .iter()
            .map(|p| {
                serde_json::json!({
                    "uuid": p.uuid,
                    "name": p.name,
                    "state": state_name(p.state),
                    "pid": p.pid,
                    "profile": p.profile,
                    "user": p.user,
                    "command": p.command,
                    "args": p.args,
                    "restart_count": p.restart_count,
                    "last_exit_code": p.last_exit_code,
                    "last_signal": p.last_signal,
                    "config_error": p.config_error,
                    "skip_reasons": p.skip_reasons,
                })
            })
            .collect();
        println!("{}", serde_json::to_string_pretty(&items).unwrap());
        return Ok(());
    }

    if resp.processes.is_empty() {
        println!("No processes");
        return Ok(());
    }

    const HEADERS: &[&str] = &[
        "NAME",
        "UUID",
        "STATE",
        "PID",
        "PROFILE",
        "USER",
        "RESTARTS",
        "LAST EXIT",
        "COMMAND",
        "SKIP REASONS",
    ];

    let rows: Vec<Vec<String>> = resp
        .processes
        .iter()
        .map(|p| {
            vec![
                p.name.clone(),
                short_uuid(&p.uuid).to_string(),
                state_name(p.state).to_string(),
                if p.pid > 0 {
                    p.pid.to_string()
                } else {
                    "-".to_string()
                },
                p.profile.clone(),
                p.user.clone(),
                p.restart_count.to_string(),
                format_last_exit(p.last_exit_code, p.last_signal),
                p.command.clone(),
                if p.skip_reasons.is_empty() {
                    "-".to_string()
                } else {
                    p.skip_reasons.join(",")
                },
            ]
        })
        .collect();

    print_fixed_width_table(HEADERS, &rows);
    Ok(())
}

async fn cmd_describe(
    client: &mut ProcessManagerClient<Channel>,
    name_or_uuid: &str,
    json: bool,
) -> Result<(), String> {
    let resp = client
        .describe(proto::DescribeRequest {
            name_or_uuid: name_or_uuid.to_string(),
        })
        .await
        .map_err(grpc_err)?
        .into_inner();

    let detail = resp.detail.ok_or("no detail returned")?;

    if json {
        let val = serde_json::json!({
            "uuid": detail.uuid,
            "name": detail.name,
            "description": detail.description,
            "state": state_name(detail.state),
            "pid": detail.pid,
            "profile": detail.profile,
            "user": detail.user,
            "command": detail.command,
            "args": detail.args,
            "working_dir": detail.working_dir,
            "env": detail.env,
            "restart_policy": detail.restart_policy,
            "restart_count": detail.restart_count,
            "last_exit_code": detail.last_exit_code,
            "last_signal": detail.last_signal,
            "auto_start": detail.auto_start,
            "stdout": detail.stdout,
            "stderr": detail.stderr,
            "condition_path_exists": detail.condition_path_exists,
            "after": detail.after,
            "before": detail.before,
            "skip_reasons": detail.skip_reasons,
            "exit_with_supervisor": detail.exit_with_supervisor,
            "runtime_user": detail.runtime_user,
            "config_error": detail.config_error,
        });
        println!("{}", serde_json::to_string_pretty(&val).unwrap());
        return Ok(());
    }

    let pid_str = if detail.pid > 0 {
        detail.pid.to_string()
    } else {
        "-".to_string()
    };
    let args_str = if detail.args.is_empty() {
        "-".to_string()
    } else {
        detail.args.join(" ")
    };

    println!("Name:                {}", detail.name);
    println!("UUID:                {}", detail.uuid);
    println!("State:               {}", state_name(detail.state));
    println!("PID:                 {}", pid_str);
    println!("Profile:             {}", detail.profile);
    println!("User:                {}", detail.user);
    if !detail.runtime_user.is_empty() {
        println!("Runtime User:        {}", detail.runtime_user);
    }
    println!("Command:             {}", detail.command);
    println!("Args:                {}", args_str);
    if !detail.description.is_empty() {
        println!("Description:         {}", detail.description);
    }
    if !detail.working_dir.is_empty() {
        println!("Working Dir:         {}", detail.working_dir);
    }
    println!("Restart Policy:      {}", detail.restart_policy);
    println!("Restarts:            {}", detail.restart_count);
    let exit_str = format_last_exit(detail.last_exit_code, detail.last_signal);
    if exit_str != "-" {
        println!("Last Exit:           {}", exit_str);
    }
    println!("Auto Start:          {}", detail.auto_start);
    if detail.exit_with_supervisor {
        println!("Exit w/ Supervisor:  true");
    }
    println!("Stdout:              {}", detail.stdout);
    println!("Stderr:              {}", detail.stderr);
    if !detail.condition_path_exists.is_empty() {
        println!("Condition Path:      {}", detail.condition_path_exists);
    }
    if !detail.after.is_empty() {
        println!("After:               [{}]", detail.after.join(", "));
    }
    if !detail.before.is_empty() {
        println!("Before:              [{}]", detail.before.join(", "));
    }
    if !detail.skip_reasons.is_empty() {
        println!("Skip Reasons:        {}", detail.skip_reasons.join(", "));
    }
    if !detail.env.is_empty() {
        let mut keys: Vec<&String> = detail.env.keys().collect();
        keys.sort();
        println!("Environment:");
        for k in keys {
            println!("  {}={}", k, detail.env[k]);
        }
    }
    if !detail.config_error.is_empty() {
        println!("Config Error:        {}", detail.config_error);
    }
    Ok(())
}

async fn cmd_status(client: &mut ProcessManagerClient<Channel>, json: bool) -> Result<(), String> {
    let resp = client
        .get_status(proto::GetStatusRequest {})
        .await
        .map_err(grpc_err)?
        .into_inner();

    if json {
        let val = serde_json::json!({
            "version": resp.version,
            "ready": resp.ready,
            "uptime_seconds": resp.uptime_seconds,
            "total_processes": resp.total_processes,
            "running_processes": resp.running_processes,
            "stopped_processes": resp.stopped_processes,
            "created_processes": resp.created_processes,
            "crashed_processes": resp.crashed_processes,
            "failed_processes": resp.failed_processes,
            "exited_processes": resp.exited_processes,
            "starting_processes": resp.starting_processes,
            "stopping_processes": resp.stopping_processes,
            "invalid_config_processes": resp.invalid_config_processes,
            "skipped_processes": resp.skipped_processes,
        });
        println!("{}", serde_json::to_string_pretty(&val).unwrap());
        return Ok(());
    }

    let uptime = format_duration(resp.uptime_seconds);
    println!("Version:             {}", resp.version);
    println!("Ready:               {}", resp.ready);
    println!("Uptime:              {}", uptime);
    println!("Total Processes:     {}", resp.total_processes);
    println!("  Running:           {}", resp.running_processes);
    println!("  Stopped:           {}", resp.stopped_processes);
    println!("  Created:           {}", resp.created_processes);
    println!("  Skipped:           {}", resp.skipped_processes);
    println!("  Failed:            {}", resp.failed_processes);
    println!("  Crashed:           {}", resp.crashed_processes);
    println!("  Exited:            {}", resp.exited_processes);
    println!("  Invalid Config:    {}", resp.invalid_config_processes);
    if resp.starting_processes > 0 {
        println!("  Starting:          {}", resp.starting_processes);
    }
    if resp.stopping_processes > 0 {
        println!("  Stopping:          {}", resp.stopping_processes);
    }
    Ok(())
}

fn format_duration(secs: u64) -> String {
    let hours = secs / 3600;
    let mins = (secs % 3600) / 60;
    let s = secs % 60;
    if hours > 0 {
        format!("{hours}h {mins}m {s}s")
    } else if mins > 0 {
        format!("{mins}m {s}s")
    } else {
        format!("{s}s")
    }
}

async fn cmd_config(client: &mut ProcessManagerClient<Channel>, json: bool) -> Result<(), String> {
    let resp = client
        .get_config(proto::GetConfigRequest {})
        .await
        .map_err(grpc_err)?
        .into_inner();

    if json {
        let val = serde_json::json!({
            "source": resp.source,
            "location": resp.location,
            "loaded_processes": resp.loaded_processes,
            "runtime_processes": resp.runtime_processes,
        });
        println!("{}", serde_json::to_string_pretty(&val).unwrap());
        return Ok(());
    }

    println!("Source:              {}", resp.source);
    println!("Location:            {}", resp.location);
    println!("Loaded Processes:    {}", resp.loaded_processes);
    println!("Runtime Processes:   {}", resp.runtime_processes);
    Ok(())
}

async fn cmd_start(
    client: &mut ProcessManagerClient<Channel>,
    name_or_uuid: &str,
    json: bool,
) -> Result<(), String> {
    let resp = client
        .start(proto::StartRequest {
            name_or_uuid: name_or_uuid.to_string(),
        })
        .await
        .map_err(grpc_err)?
        .into_inner();

    if json {
        let val = serde_json::json!({
            "uuid": resp.uuid,
            "pid": resp.pid,
            "state": state_name(resp.state),
        });
        println!("{}", serde_json::to_string_pretty(&val).unwrap());
        return Ok(());
    }

    println!("{}", name_or_uuid);
    println!("  UUID:   {}", resp.uuid);
    println!("  State:  {}", state_name(resp.state));
    if resp.pid > 0 {
        println!("  PID:    {}", resp.pid);
    }
    Ok(())
}

async fn cmd_stop(
    client: &mut ProcessManagerClient<Channel>,
    name_or_uuid: &str,
    json: bool,
) -> Result<(), String> {
    let resp = client
        .stop(proto::StopRequest {
            name_or_uuid: name_or_uuid.to_string(),
        })
        .await
        .map_err(grpc_err)?
        .into_inner();

    if json {
        let val = serde_json::json!({
            "uuid": resp.uuid,
            "state": state_name(resp.state),
        });
        println!("{}", serde_json::to_string_pretty(&val).unwrap());
        return Ok(());
    }

    println!("{}", name_or_uuid);
    println!("  UUID:   {}", resp.uuid);
    println!("  State:  {}", state_name(resp.state));
    Ok(())
}

#[allow(clippy::too_many_arguments)]
async fn cmd_create(
    client: &mut ProcessManagerClient<Channel>,
    json: bool,
    name: &str,
    command: &str,
    args: &[String],
    env: HashMap<String, String>,
    working_dir: Option<&str>,
    stdout: Option<&str>,
    stderr: Option<&str>,
    restart_policy: Option<&str>,
    description: Option<&str>,
    condition_path_exists: Option<&str>,
    auto_start: bool,
    after: &[String],
    before: &[String],
) -> Result<(), String> {
    let resp = client
        .create(proto::CreateRequest {
            name: name.to_string(),
            command: command.to_string(),
            args: args.to_vec(),
            env,
            working_dir: working_dir.unwrap_or_default().to_string(),
            stdout: stdout.unwrap_or_default().to_string(),
            stderr: stderr.unwrap_or_default().to_string(),
            restart_policy: restart_policy.unwrap_or_default().to_string(),
            description: description.unwrap_or_default().to_string(),
            condition_path_exists: condition_path_exists.unwrap_or_default().to_string(),
            auto_start: Some(auto_start),
            after: after.to_vec(),
            before: before.to_vec(),
        })
        .await
        .map_err(grpc_err)?
        .into_inner();

    if json {
        let val = serde_json::json!({
            "name": name,
            "uuid": resp.uuid,
            "warnings": resp.warnings,
        });
        println!("{}", serde_json::to_string_pretty(&val).unwrap());
        return Ok(());
    }

    println!("{}", name);
    println!("  UUID:   {}", resp.uuid);
    for w in &resp.warnings {
        eprintln!("Warning: {w}");
    }
    Ok(())
}

/// A reload the daemon refused has its own exit code. Only an `Unavailable` carrying the marker
/// counts, so an `Unavailable` raised by the transport stays an ordinary failure.
fn reload_error(status: tonic::Status) -> CliError {
    let refused = status.code() == tonic::Code::Unavailable
        && status
            .metadata()
            .contains_key(dd_procmgr_client::RELOAD_REFUSED_METADATA_KEY);
    CliError {
        message: grpc_err(status),
        exit_code: if refused {
            RELOAD_REFUSED_EXIT_CODE
        } else {
            FAILURE_EXIT_CODE
        },
    }
}

async fn cmd_reload(
    client: &mut ProcessManagerClient<Channel>,
    json: bool,
) -> Result<(), CliError> {
    let resp = client
        .reload_config(proto::ReloadConfigRequest {})
        .await
        .map_err(reload_error)?
        .into_inner();

    if json {
        let val = serde_json::json!({
            "added": resp.added,
            "removed": resp.removed,
            "modified": resp.modified,
            "unchanged": resp.unchanged,
        });
        println!("{}", serde_json::to_string_pretty(&val).unwrap());
        return Ok(());
    }

    if !resp.added.is_empty() {
        println!("Added:     {}", resp.added.join(", "));
    }
    if !resp.removed.is_empty() {
        println!("Removed:   {}", resp.removed.join(", "));
    }
    if !resp.modified.is_empty() {
        println!("Modified:  {}", resp.modified.join(", "));
    }
    if !resp.unchanged.is_empty() {
        println!("Unchanged: {}", resp.unchanged.join(", "));
    }
    if resp.added.is_empty()
        && resp.removed.is_empty()
        && resp.modified.is_empty()
        && resp.unchanged.is_empty()
    {
        println!("No changes");
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn refused_status(code: tonic::Code) -> tonic::Status {
        let mut status = tonic::Status::new(code, "config reload refused");
        status.metadata_mut().insert(
            dd_procmgr_client::RELOAD_REFUSED_METADATA_KEY,
            tonic::metadata::MetadataValue::from_static("1"),
        );
        status
    }

    #[test]
    fn test_reload_refused_exit_code_is_the_installer_contract() {
        assert_eq!(RELOAD_REFUSED_EXIT_CODE, 3);
    }

    #[test]
    fn test_reload_error_exit_codes() {
        let marked = refused_status(tonic::Code::Unavailable);
        assert_eq!(reload_error(marked).exit_code, RELOAD_REFUSED_EXIT_CODE);

        let unmarked = tonic::Status::unavailable("transport closed");
        assert_eq!(reload_error(unmarked).exit_code, FAILURE_EXIT_CODE);

        let marked_other = refused_status(tonic::Code::Internal);
        assert_eq!(reload_error(marked_other).exit_code, FAILURE_EXIT_CODE);

        let denied = tonic::Status::permission_denied("no");
        assert_eq!(reload_error(denied).exit_code, FAILURE_EXIT_CODE);
    }

    #[test]
    fn test_state_name_all_variants() {
        assert_eq!(state_name(proto::ProcessState::Unknown as i32), "Unknown");
        assert_eq!(state_name(proto::ProcessState::Created as i32), "Created");
        assert_eq!(state_name(proto::ProcessState::Starting as i32), "Starting");
        assert_eq!(state_name(proto::ProcessState::Running as i32), "Running");
        assert_eq!(state_name(proto::ProcessState::Stopping as i32), "Stopping");
        assert_eq!(state_name(proto::ProcessState::Stopped as i32), "Stopped");
        assert_eq!(state_name(proto::ProcessState::Crashed as i32), "Crashed");
        assert_eq!(state_name(proto::ProcessState::Exited as i32), "Exited");
        assert_eq!(state_name(proto::ProcessState::Failed as i32), "Failed");
        assert_eq!(
            state_name(proto::ProcessState::InvalidConfig as i32),
            "InvalidConfig"
        );
        assert_eq!(state_name(proto::ProcessState::Skipped as i32), "Skipped");
    }

    #[test]
    fn test_state_name_invalid() {
        assert_eq!(state_name(9999), "Unknown");
        assert_eq!(state_name(-1), "Unknown");
    }

    #[test]
    fn test_format_last_exit_signal() {
        assert_eq!(format_last_exit(None, Some(11)), "signal 11");
    }

    /// A Windows crash has no signal and reports the fatal exception code as
    /// the exit code, which `exit -1073741819` renders unreadably. No state is
    /// passed, so this also holds once the process has restarted.
    #[cfg(windows)]
    #[test]
    fn test_format_last_exit_crash_exit_code_is_hex() {
        assert_eq!(
            format_last_exit(Some(0xC0000005u32 as i32), None),
            "exception 0xC0000005"
        );
        assert_eq!(
            format_last_exit(Some(0x80000003u32 as i32), None),
            "exception 0x80000003"
        );
    }

    #[test]
    fn test_format_last_exit_failed_stays_decimal() {
        assert_eq!(format_last_exit(Some(1), None), "exit 1");
        assert_eq!(format_last_exit(Some(0), None), "exit 0");
    }

    #[test]
    fn test_format_last_exit_never_ran() {
        assert_eq!(format_last_exit(None, None), "-");
    }

    #[test]
    fn test_short_uuid_normal() {
        let uuid = "550e8400-e29b-41d4-a716-446655440000";
        assert_eq!(short_uuid(uuid), "550e8400");
    }

    #[test]
    fn test_short_uuid_exactly_8() {
        assert_eq!(short_uuid("abcdefgh"), "abcdefgh");
    }

    #[test]
    fn test_short_uuid_shorter_than_8() {
        assert_eq!(short_uuid("abc"), "abc");
    }

    #[test]
    fn test_short_uuid_empty() {
        assert_eq!(short_uuid(""), "");
    }

    #[test]
    fn test_format_duration_hours_mins_secs() {
        assert_eq!(format_duration(3 * 3600 + 24 * 60 + 15), "3h 24m 15s");
    }

    #[test]
    fn test_format_duration_mins_secs() {
        assert_eq!(format_duration(5 * 60 + 30), "5m 30s");
    }

    #[test]
    fn test_format_duration_secs_only() {
        assert_eq!(format_duration(42), "42s");
    }

    #[test]
    fn test_format_duration_zero() {
        assert_eq!(format_duration(0), "0s");
    }

    #[test]
    fn test_format_duration_exact_hour() {
        assert_eq!(format_duration(3600), "1h 0m 0s");
    }

    #[test]
    fn test_parse_env_args_valid() {
        let args = vec!["KEY=value".to_string(), "FOO=bar".to_string()];
        let map = parse_env_args(&args).unwrap();
        assert_eq!(map.get("KEY").unwrap(), "value");
        assert_eq!(map.get("FOO").unwrap(), "bar");
    }

    #[test]
    fn test_parse_env_args_value_with_equals() {
        let args = vec!["PATH=/usr/bin:/usr/local/bin".to_string()];
        let map = parse_env_args(&args).unwrap();
        assert_eq!(map.get("PATH").unwrap(), "/usr/bin:/usr/local/bin");
    }

    #[test]
    fn test_parse_env_args_empty() {
        let args: Vec<String> = vec![];
        let map = parse_env_args(&args).unwrap();
        assert!(map.is_empty());
    }

    #[test]
    fn test_socket_candidates_explicit_path_wins() {
        assert_eq!(
            socket_candidates(Some("/flag.sock"), Some("/env.sock".to_string())),
            [PathBuf::from("/flag.sock")]
        );
        assert_eq!(
            socket_candidates(None, Some("/env.sock".to_string())),
            [PathBuf::from("/env.sock")]
        );
    }

    #[cfg(unix)]
    #[test]
    fn test_socket_candidates_default_then_aio() {
        assert_eq!(
            socket_candidates(None, None),
            [
                dd_procmgr_client::default_ipc_path(),
                PathBuf::from(AIO_SOCKET_PATH)
            ]
        );
    }

    #[test]
    fn test_select_socket_path_prefers_first_existing() {
        let dir = tempfile::tempdir().unwrap();
        let primary = dir.path().join("primary.sock");
        let fallback = dir.path().join("fallback.sock");
        let candidates = [primary.clone(), fallback.clone()];

        assert_eq!(select_socket_path(&candidates), primary, "neither exists");

        std::fs::write(&fallback, b"").unwrap();
        assert_eq!(select_socket_path(&candidates), fallback, "only fallback");

        std::fs::write(&primary, b"").unwrap();
        assert_eq!(select_socket_path(&candidates), primary, "both exist");

        std::fs::remove_file(&fallback).unwrap();
        assert_eq!(select_socket_path(&candidates), primary, "only primary");
    }

    #[test]
    fn test_select_socket_path_single_candidate_is_not_probed() {
        let dir = tempfile::tempdir().unwrap();
        let missing = dir.path().join("missing.sock");
        assert_eq!(select_socket_path(std::slice::from_ref(&missing)), missing);
    }

    #[test]
    fn test_connect_error_names_every_candidate() {
        let primary = PathBuf::from("/a/dd-procmgrd.sock");
        let fallback = PathBuf::from("/b/dd-procmgrd.sock");
        let msg = connect_error(&fallback, &[primary.clone(), fallback.clone()], "refused");
        assert!(msg.starts_with("failed to connect to /b/dd-procmgrd.sock: refused"));
        assert!(msg.contains("/a/dd-procmgrd.sock and /b/dd-procmgrd.sock"));

        let explicit = connect_error(&primary, std::slice::from_ref(&primary), "refused");
        assert_eq!(
            explicit,
            "failed to connect to /a/dd-procmgrd.sock: refused"
        );
    }

    #[test]
    fn test_parse_env_args_missing_equals() {
        let args = vec!["INVALID".to_string()];
        let err = parse_env_args(&args).unwrap_err();
        assert!(err.contains("INVALID"));
        assert!(err.contains("KEY=VALUE"));
    }
}
