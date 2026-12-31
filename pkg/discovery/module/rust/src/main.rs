// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Correctness
#![deny(clippy::indexing_slicing)]
#![deny(clippy::string_slice)]
#![deny(clippy::cast_possible_wrap)]
#![deny(clippy::undocumented_unsafe_blocks)]
// Panicking code
#![deny(clippy::unwrap_used)]
#![deny(clippy::expect_used)]
#![deny(clippy::panic)]
#![deny(clippy::unimplemented)]
#![deny(clippy::todo)]
// Debug code that shouldn't be in production
#![deny(clippy::dbg_macro)]
#![deny(clippy::print_stdout)]
#![deny(clippy::print_stderr)]

use std::env;
use std::fs::Permissions;
use std::io::ErrorKind;
use std::os::unix::fs::{PermissionsExt, chown};
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, anyhow};
use dd_discovery::{Params, get_services};
use thiserror::Error;

use http_body_util::combinators::BoxBody;
use http_body_util::{BodyExt, Full};
use hyper::body::Bytes;
use hyper::header::CONTENT_TYPE;
use hyper::server::conn::http1;
use hyper::service::service_fn;
use hyper::{Method, Request, Response, StatusCode};
use hyper_util::rt::TokioIo;
use log::{debug, error, info, warn};
use serde_json::json;
use tokio::net::UnixListener;
use tokio::signal::unix::{SignalKind, signal};
use tokio::sync::Semaphore;

mod cli;

use cli::Args;

/// We choose 2 because one is for regular agent checks and another one is for manual troubleshooting.
/// This matches the Go system-probe's DefaultMaxConcurrentRequests.
static SERVICES_SEMAPHORE: Semaphore = Semaphore::const_new(2);

static BADREQUEST: &[u8] = b"Bad request";
static NOTFOUND: &[u8] = b"Not found";

#[derive(Debug, Error)]
enum PidFileError {
    /// Expected after drop_capabilities(), logged at info.
    #[error(
        "PID file at {} not removed ({source}); the service manager removes it, or the next start overwrites it",
        .path.display()
    )]
    NotPermitted {
        path: PathBuf,
        source: std::io::Error,
    },
    #[error("Failed to remove PID file: {0}")]
    Failed(#[source] std::io::Error),
}

fn remove_pid_file(path: &Path) -> Result<(), PidFileError> {
    std::fs::remove_file(path).map_err(|e| {
        // After drop_capabilities() we no longer hold CAP_DAC_OVERRIDE, so
        // unlinking fails when the parent directory is not writable by us (the
        // default run directory is owned by dd-agent). The service manager
        // removes the file (systemd PIDFile=, upstart post-stop), and otherwise
        // the next start overwrites it since the PID it holds is no longer
        // running. Do not fall back to writing through the path: the directory
        // owner could have replaced it with a symlink to a root-owned file.
        if e.kind() == ErrorKind::PermissionDenied {
            PidFileError::NotPermitted {
                path: path.to_path_buf(),
                source: e,
            }
        } else {
            PidFileError::Failed(e)
        }
    })
}

fn setup_socket(socket_path: &str) -> Result<UnixListener> {
    std::fs::remove_file(socket_path)
        .or_else(|error| {
            if error.kind() == ErrorKind::NotFound {
                Ok(())
            } else {
                Err(error)
            }
        })
        .context("failed to remove existing socket")?;

    let sock = UnixListener::bind(socket_path).context("could not create socket")?;
    std::fs::set_permissions(socket_path, Permissions::from_mode(0o720))
        .context("could not set socket permissions")?;

    // Try to chown to dd-agent user if it exists, skip if it doesn't
    if let Some(agent_user) = uzers::get_user_by_name("dd-agent") {
        if let Err(e) = chown(
            socket_path,
            Some(agent_user.uid()),
            Some(agent_user.primary_group_id()),
        ) {
            warn!("could not set socket ownership: {e}")
        }
    } else {
        info!("dd-agent user not found, skipping socket ownership change");
    }

    Ok(sock)
}

/// Drops all Linux capabilities except CAP_SYS_PTRACE and CAP_DAC_READ_SEARCH
/// from every capability set.
///
/// Both capabilities are required for full service discovery:
/// - CAP_SYS_PTRACE: open /proc/<pid>/root and /proc/<pid>/{fd,maps,exe,environ}
/// - CAP_DAC_READ_SEARCH: traverse restricted directories (e.g. mode-750 home dirs,
///   container app directories) when reading files through /proc/<pid>/root/
///
/// Must be called after socket setup (which needs CAP_CHOWN for chown).
/// Failure is non-fatal: SPL logs a warning and continues with inherited capabilities
/// rather than refusing to start.
///
/// Sets modified:
/// - Effective:    {CAP_SYS_PTRACE, CAP_DAC_READ_SEARCH} (or subset if not in permitted)
/// - Permitted:    {CAP_SYS_PTRACE, CAP_DAC_READ_SEARCH} (or subset)
/// - Inheritable:  {} (empty — exec'd children get nothing)
/// - Ambient:      {} (empty — requires kernel ≥ 4.3, silently skipped otherwise)
/// - Bounding:     {CAP_SYS_PTRACE, CAP_DAC_READ_SEARCH} (prevents future escalation)
fn drop_capabilities() {
    match try_drop_capabilities() {
        Ok(true) => info!("Capabilities restricted to {{CAP_SYS_PTRACE, CAP_DAC_READ_SEARCH}}"),
        Ok(false) => {
            warn!("Not all required capabilities were available; service discovery may be impaired")
        }
        Err(e) => {
            warn!("Failed to restrict capabilities: {e:#}; continuing with inherited capabilities")
        }
    }
}

fn try_drop_capabilities() -> Result<bool> {
    use caps::{CapSet, Capability};

    let current_permitted = caps::read(None, CapSet::Permitted)?;

    // CAP_SYS_PTRACE: needed to follow /proc/<pid>/root and open /proc/<pid>/ files.
    // CAP_DAC_READ_SEARCH: needed to traverse restricted directories inside process
    // root filesystems (e.g. mode-750 home dirs on Ubuntu 22.04+, container app dirs).
    let has_ptrace = current_permitted.contains(&Capability::CAP_SYS_PTRACE);
    let has_dac = current_permitted.contains(&Capability::CAP_DAC_READ_SEARCH);

    if !has_ptrace {
        // Without CAP_SYS_PTRACE (e.g. the default `docker run` install), keep the
        // inherited capabilities instead of dropping to none:
        // - the kernel only lets us read /proc/<pid>/fd of a process with the same
        //   uid if our capabilities are a superset of its own, so root processes in
        //   other containers (Docker default capabilities) stay readable;
        // - CAP_SETUID/CAP_SETGID are needed to run the per-uid helper, see
        //   get_services_any_uid().
        warn!(
            "CAP_SYS_PTRACE is not in the permitted set; keeping inherited capabilities and scanning other uids through a helper process"
        );
        return Ok(false);
    }

    let mut keep = caps::CapsHashSet::new();
    if has_ptrace {
        keep.insert(Capability::CAP_SYS_PTRACE);
    } else {
        warn!(
            "CAP_SYS_PTRACE is not in the permitted set; /proc access for other processes will fail"
        );
    }
    if has_dac {
        keep.insert(Capability::CAP_DAC_READ_SEARCH);
    } else {
        warn!(
            "CAP_DAC_READ_SEARCH is not in the permitted set; reading files in restricted directories may fail"
        );
    }

    // Clear inheritable set (children cannot inherit capabilities).
    caps::clear(None, CapSet::Inheritable)?;

    // Clear ambient set (kernel ≥ 4.3; older kernels return EINVAL, which we ignore).
    let _ = caps::clear(None, CapSet::Ambient);

    // Lower the bounding set BEFORE restricting effective/permitted, because
    // CAP_SETPCAP (needed for bounding set drops) must still be in the effective
    // set at this point. Ignores errors for capabilities absent from the bounding set.
    for cap in caps::all() {
        if !keep.contains(&cap) {
            let _ = caps::drop(None, CapSet::Bounding, cap);
        }
    }

    // Restrict effective and permitted to {CAP_SYS_PTRACE, CAP_DAC_READ_SEARCH} (or subset).
    caps::set(None, CapSet::Effective, &keep)?;
    caps::set(None, CapSet::Permitted, &keep)?;

    Ok(has_ptrace && has_dac)
}

/// When set, the binary runs as a one-shot helper: read `Params` JSON on stdin,
/// write the `get_services()` response JSON on stdout, exit.
const HELPER_ENV: &str = "DD_SPL_DISCOVERY_HELPER";

fn run_helper() -> Result<()> {
    let params: Params = serde_json::from_reader(std::io::stdin())?;
    serde_json::to_writer(std::io::stdout(), &get_services(params))?;
    Ok(())
}

/// Without CAP_SYS_PTRACE, the kernel only lets us read /proc/<pid>/{fd,environ,maps,root}
/// of processes running as our own uid and gid. So we scan our own uid in-process and,
/// for every other (uid, gid), re-exec ourselves as that uid/gid and let the child scan
/// its processes. The child loses all capabilities when it leaves uid 0.
///
/// We re-exec instead of forking: we are multi-threaded, and a forked child could
/// deadlock on a lock (allocator, logger) held by another thread at fork time.
/// `Command` only runs setgroups/setgid/setuid/exec between fork and exec.
fn get_services_any_uid(params: Params) -> serde_json::Value {
    use std::collections::BTreeMap;
    use std::os::unix::fs::MetadataExt;

    let has_ptrace = caps::has_cap(
        None,
        caps::CapSet::Effective,
        caps::Capability::CAP_SYS_PTRACE,
    )
    .unwrap_or(false);
    let me = (uzers::get_effective_uid(), uzers::get_effective_gid());

    // (uid, gid) -> (new_pids, heartbeat_pids). /proc/<pid> is owned by the process' euid/egid.
    let mut by_owner: BTreeMap<(u32, u32), (Vec<i32>, Vec<i32>)> = BTreeMap::new();
    let owner = |pid: i32| {
        if has_ptrace {
            return me;
        }
        std::fs::metadata(dd_discovery::procfs_root_path().join(pid.to_string()))
            .map(|m| (m.uid(), m.gid()))
            .unwrap_or(me)
    };
    for pid in params.new_pids.unwrap_or_default() {
        by_owner.entry(owner(pid)).or_default().0.push(pid);
    }
    for pid in params.heartbeat_pids.unwrap_or_default() {
        by_owner.entry(owner(pid)).or_default().1.push(pid);
    }

    let (local_new, local_heartbeat) = by_owner.remove(&me).unwrap_or_default();
    let local = get_services(Params {
        new_pids: Some(local_new),
        heartbeat_pids: Some(local_heartbeat),
    });
    let mut resp = serde_json::to_value(local).unwrap_or_else(|_| json!({}));

    for ((uid, gid), (new_pids, heartbeat_pids)) in by_owner {
        match run_helper_as(uid, gid, &new_pids, &heartbeat_pids) {
            Ok(other) => {
                for key in ["services", "injected_pids", "gpu_pids"] {
                    if let (Some(dst), Some(src)) = (
                        resp.get_mut(key).and_then(|v| v.as_array_mut()),
                        other.get(key).and_then(|v| v.as_array()),
                    ) {
                        dst.extend(src.iter().cloned());
                    }
                }
            }
            Err(e) => debug!("discovery helper for uid={uid} gid={gid} failed: {e:#}"),
        }
    }
    resp
}

fn run_helper_as(
    uid: u32,
    gid: u32,
    new_pids: &[i32],
    heartbeat_pids: &[i32],
) -> Result<serde_json::Value> {
    use std::io::Write;
    use std::os::unix::process::CommandExt;
    use std::process::{Command, Stdio};

    let mut child = Command::new("/proc/self/exe")
        .env(HELPER_ENV, "1")
        .uid(uid)
        .gid(gid)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()?;
    let input = json!({ "new_pids": new_pids, "heartbeat_pids": heartbeat_pids });
    // Dropping stdin after the write closes it, so the helper sees EOF.
    child
        .stdin
        .take()
        .context("helper stdin")?
        .write_all(&serde_json::to_vec(&input)?)?;
    let output = child.wait_with_output()?;
    Ok(serde_json::from_slice(&output.stdout)?)
}

async fn handle_services<B>(req: Request<B>) -> Result<Response<BoxBody<Bytes, std::io::Error>>>
where
    B: hyper::body::Body<Data = Bytes>,
    B::Error: std::fmt::Display,
{
    if req
        .headers()
        .get(CONTENT_TYPE)
        .is_none_or(|value| value != "application/json")
    {
        return bad_request();
    }

    let body = match req.collect().await {
        Ok(body) => body.to_bytes(),
        Err(e) => {
            error!("Failed to read request body: {e}");
            return bad_request();
        }
    };

    let params: Params = match serde_json::from_slice(&body) {
        Ok(params) => params,
        Err(e) => {
            error!("Failed to parse JSON params: {e}");
            return bad_request();
        }
    };

    let services = tokio::task::spawn_blocking(|| get_services_any_uid(params)).await?;

    Response::builder()
        .header("Content-Type", "application/json")
        .body(
            Full::new(
                serde_json::to_vec(&services)
                    .unwrap_or_else(|e| {
                        error!("Failed to serialize response: {e}");
                        b"Internal server error".to_vec()
                    })
                    .into(),
            )
            .map_err(|e| match e {})
            .boxed(),
        )
        .map_err(|e| anyhow!("Failed to build response: {}", e))
}

async fn handle_state() -> Result<Response<BoxBody<Bytes, std::io::Error>>> {
    Response::builder()
        .header("Content-Type", "application/json")
        .body(
            Full::new(
                serde_json::to_vec(&json!({
                    "implementation": "system-probe-lite",
                }))
                .unwrap_or_else(|e| {
                    error!("Failed to serialize response: {e}");
                    b"Internal server error".to_vec()
                })
                .into(),
            )
            .map_err(|e| match e {})
            .boxed(),
        )
        .map_err(|e| anyhow!("Failed to build response: {}", e))
}

async fn handle_config() -> Result<Response<BoxBody<Bytes, std::io::Error>>> {
    // SPL only runs when discovery.enabled and discovery.use_system_probe_lite are both true,
    // so we can hardcode these values.
    let yaml_config = "discovery:\n  enabled: true\n  use_system_probe_lite: true\n";
    Response::builder()
        .body(
            Full::new(Bytes::from(yaml_config))
                .map_err(|e| match e {})
                .boxed(),
        )
        .map_err(|e| anyhow!("Failed to build response: {}", e))
}

async fn handle_config_by_source() -> Result<Response<BoxBody<Bytes, std::io::Error>>> {
    Response::builder()
        .header("Content-Type", "application/json")
        .body(
            Full::new(
                serde_json::to_vec(&json!({
                    "default": {
                        "discovery": {
                            "enabled": true,
                            "use_system_probe_lite": true
                        }
                    }
                }))
                .unwrap_or_else(|e| {
                    error!("Failed to serialize response: {e}");
                    b"Internal server error".to_vec()
                })
                .into(),
            )
            .map_err(|e| match e {})
            .boxed(),
        )
        .map_err(|e| anyhow!("Failed to build response: {}", e))
}

async fn handle_debug_stats() -> Result<Response<BoxBody<Bytes, std::io::Error>>> {
    Response::builder()
        .header("Content-Type", "application/json")
        .body(
            Full::new(
                serde_json::to_vec(&json!({}))
                    .unwrap_or_else(|e| {
                        error!("Failed to serialize response: {e}");
                        b"Internal server error".to_vec()
                    })
                    .into(),
            )
            .map_err(|e| match e {})
            .boxed(),
        )
        .map_err(|e| anyhow!("Failed to build response: {}", e))
}

fn bad_request() -> Result<Response<BoxBody<Bytes, std::io::Error>>> {
    Response::builder()
        .status(StatusCode::BAD_REQUEST)
        .body(Full::new(BADREQUEST.into()).map_err(|e| match e {}).boxed())
        .map_err(|e| anyhow!("Failed to build bad request response: {}", e))
}

fn not_found() -> Result<Response<BoxBody<Bytes, std::io::Error>>> {
    Response::builder()
        .status(StatusCode::NOT_FOUND)
        .body(Full::new(NOTFOUND.into()).map_err(|e| match e {}).boxed())
        .map_err(|e| anyhow!("Failed to build not found response: {}", e))
}

fn too_many_requests() -> Result<Response<BoxBody<Bytes, std::io::Error>>> {
    Response::builder()
        .status(StatusCode::TOO_MANY_REQUESTS)
        .body(
            Full::new(Bytes::from("Too many requests"))
                .map_err(|e| match e {})
                .boxed(),
        )
        .map_err(|e| anyhow!("Failed to build too many requests response: {}", e))
}

async fn handle_request<B>(req: Request<B>) -> Result<Response<BoxBody<Bytes, std::io::Error>>>
where
    B: hyper::body::Body<Data = Bytes>,
    B::Error: std::fmt::Display,
{
    match (req.method(), req.uri().path()) {
        (&Method::POST, "/discovery/services") => {
            debug!("Handling /discovery/services request");
            let _permit = match SERVICES_SEMAPHORE.try_acquire() {
                Ok(permit) => permit,
                Err(_) => {
                    warn!("rejecting request for path=/discovery/services concurrency_limit=2");
                    return too_many_requests();
                }
            };
            handle_services(req).await
        }
        (&Method::GET, "/discovery/state") => handle_state().await,
        (&Method::GET, "/config") => handle_config().await,
        (&Method::GET, "/config/by-source") => handle_config_by_source().await,
        (&Method::GET, "/debug/stats") => handle_debug_stats().await,
        _ => {
            debug!(
                "{} Request to unknown endpoint: {}",
                req.method(),
                req.uri().path()
            );
            not_found()
        }
    }
}

async fn run_system_probe_lite(socket_path: &str) -> Result<()> {
    info!("Using sysprobe socket path: {}", socket_path);
    let sock = setup_socket(socket_path).context("Failed to setup Unix socket")?;

    drop_capabilities();

    // Setup signal handlers
    let mut sigterm = signal(SignalKind::terminate()).context("Failed to setup SIGTERM handler")?;
    let mut sigint = signal(SignalKind::interrupt()).context("Failed to setup SIGINT handler")?;

    loop {
        tokio::select! {
            // Handle incoming connections
            accept_result = sock.accept() => {
                let (stream, _) = accept_result?;

                // Use an adapter to access something implementing `tokio::io` traits as if they
                // implement `hyper::rt` IO traits.
                let io = TokioIo::new(stream);

                // Spawn a tokio task to serve multiple connections concurrently
                tokio::task::spawn(async move {
                    if let Err(err) = http1::Builder::new()
                        // `service_fn` converts our function in a `Service`
                        .serve_connection(
                            io,
                            service_fn(|req| async {
                                Ok::<_, anyhow::Error>(handle_request(req).await.unwrap_or_else(|e| {
                                    error!("Request handling failed: {e:#}");
                                    // Return an internal server error response
                                    Response::builder()
                                        .status(StatusCode::INTERNAL_SERVER_ERROR)
                                        .body(
                                            Full::new(Bytes::from(&b"Internal Server Error"[..]))
                                                .map_err(|e| match e {})
                                                .boxed(),
                                        )
                                        .unwrap_or_else(|_| {
                                            // Last resort if even error response building fails
                                            Response::new(
                                                Full::new(Bytes::from(&b"Error"[..]))
                                                    .map_err(|e| match e {})
                                                    .boxed(),
                                            )
                                        })
                                }))
                            }),
                        )
                        .await
                    {
                        error!("Error serving connection: {:#}", anyhow::Error::new(err));
                    }
                });
            }
            // Handle SIGTERM
            _ = sigterm.recv() => {
                info!("Received SIGTERM, shutting down");
                return Ok(());
            }
            // Handle SIGINT
            _ = sigint.recv() => {
                info!("Received SIGINT, shutting down");
                return Ok(());
            }
        }
    }
}

#[tokio::main(flavor = "current_thread")]
async fn main() -> Result<()> {
    if env::var_os(HELPER_ENV).is_some() {
        return run_helper();
    }
    let args = Args::parse(env::args())?;
    dd_agent_log::init(dd_agent_log::LogConfig {
        logger_name: "SYS-PROBE-LITE",
        level: args.log_level,
        log_file: args.log_file.clone(),
        rotation: None,
        console: true,
    })?;
    info!("Starting system-probe-lite");
    for arg in &args.unknown_args {
        warn!("unknown argument: {arg}");
    }

    let result = run_system_probe_lite(&args.socket_path).await;

    // Cleanup PID file on exit (defer pattern)
    // This ensures cleanup happens regardless of how we exit (signal, error, or normal completion)
    if let Some(path) = args.pid_path {
        match remove_pid_file(&path) {
            Ok(()) => info!("Removed PID file at {}", path.display()),
            Err(e @ PidFileError::NotPermitted { .. }) => info!("{e}"),
            Err(e) => error!("{e}"),
        }
    }

    result
}

#[cfg(test)]
#[allow(clippy::panic)] // Tests are allowed to use panic for test failures
mod tests {
    use super::*;
    use std::fs;
    use tempfile::TempDir;

    fn services_request() -> Request<Full<Bytes>> {
        Request::builder()
            .method(Method::POST)
            .uri("/discovery/services")
            .header(CONTENT_TYPE, "application/json")
            .body(Full::new(Bytes::from("{}")))
            .unwrap_or_else(|e| panic!("Failed to build request: {e}"))
    }

    #[tokio::test]
    async fn test_concurrency_limit() {
        // Acquire both permits to saturate the semaphore (limit=2).
        let permit1 = SERVICES_SEMAPHORE
            .try_acquire()
            .unwrap_or_else(|e| panic!("Failed to acquire first permit: {e}"));
        let permit2 = SERVICES_SEMAPHORE
            .try_acquire()
            .unwrap_or_else(|e| panic!("Failed to acquire second permit: {e}"));

        // With both permits held, handle_request should return 429.
        let resp = handle_request(services_request())
            .await
            .unwrap_or_else(|e| panic!("handle_request failed: {e}"));
        assert_eq!(
            resp.status(),
            StatusCode::TOO_MANY_REQUESTS,
            "Expected 429 when semaphore is exhausted"
        );

        // Other endpoints should still work even with both permits held.
        for path in [
            "/discovery/state",
            "/config",
            "/config/by-source",
            "/debug/stats",
        ] {
            let req = Request::builder()
                .method(Method::GET)
                .uri(path)
                .body(Full::new(Bytes::new()))
                .unwrap_or_else(|e| panic!("Failed to build request: {e}"));
            let resp = handle_request(req)
                .await
                .unwrap_or_else(|e| panic!("handle_request failed for {path}: {e}"));
            assert_eq!(
                resp.status(),
                StatusCode::OK,
                "Expected 200 for {path} even when semaphore is exhausted"
            );
        }

        // Release one permit — request should now get through (not 429).
        drop(permit1);
        let resp = handle_request(services_request())
            .await
            .unwrap_or_else(|e| panic!("handle_request failed: {e}"));
        assert_ne!(
            resp.status(),
            StatusCode::TOO_MANY_REQUESTS,
            "Should not get 429 when a permit is available"
        );

        drop(permit2);
    }

    #[test]
    fn test_remove_pid_file_deletes_file() {
        let temp_dir =
            TempDir::new().unwrap_or_else(|e| panic!("Failed to create temp dir: {}", e));
        let pid_path = temp_dir.path().join("test.pid");

        // Create a PID file
        fs::write(&pid_path, "12345")
            .unwrap_or_else(|e| panic!("Failed to create test file: {}", e));
        assert!(pid_path.exists(), "Test file should exist before removal");

        // Remove it
        assert!(remove_pid_file(&pid_path).is_ok());

        assert!(!pid_path.exists(), "PID file should be deleted");
    }

    #[test]
    fn test_remove_pid_file_handles_nonexistent() {
        let temp_dir =
            TempDir::new().unwrap_or_else(|e| panic!("Failed to create temp dir: {}", e));
        let nonexistent_path = temp_dir.path().join("nonexistent.pid");

        // Should not panic
        assert!(matches!(
            remove_pid_file(&nonexistent_path),
            Err(PidFileError::Failed(_))
        ));

        // Should still not exist
        assert!(
            !nonexistent_path.exists(),
            "Nonexistent file should remain nonexistent"
        );
    }

    #[test]
    fn test_remove_pid_file_leaves_file_when_dir_not_writable() {
        // Root (with CAP_DAC_OVERRIDE) can unlink regardless of directory
        // permissions, so this scenario cannot be reproduced.
        if uzers::get_effective_uid() == 0 {
            return;
        }

        let temp_dir =
            TempDir::new().unwrap_or_else(|e| panic!("Failed to create temp dir: {}", e));
        let pid_path = temp_dir.path().join("test.pid");
        fs::write(&pid_path, "12345")
            .unwrap_or_else(|e| panic!("Failed to create test file: {}", e));

        // Make the directory read-only so the file cannot be unlinked, as
        // happens after dropping capabilities in a dd-agent owned run dir.
        fs::set_permissions(temp_dir.path(), Permissions::from_mode(0o555))
            .unwrap_or_else(|e| panic!("Failed to chmod temp dir: {}", e));

        let outcome = remove_pid_file(&pid_path);

        let contents = fs::read_to_string(&pid_path)
            .unwrap_or_else(|e| panic!("PID file should still exist: {}", e));

        // Restore permissions so TempDir can clean up.
        fs::set_permissions(temp_dir.path(), Permissions::from_mode(0o755))
            .unwrap_or_else(|e| panic!("Failed to restore temp dir permissions: {}", e));

        // Must not take the error path: this is the expected case after the
        // capability drop.
        assert!(matches!(outcome, Err(PidFileError::NotPermitted { .. })));
        assert_eq!(contents, "12345", "PID file should be left untouched");
    }
}
