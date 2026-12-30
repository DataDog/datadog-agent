// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

#![allow(clippy::result_large_err)]

use crate::command::{Command, CreateResult, ReloadResult, StartResult, StopResult};
use crate::config::{self, ConfigLoader, InvalidConfigEntry, ProcessDefinition};
use crate::grpc;
use crate::ordering;
use crate::platform;
use crate::process::{ExitEvent, ManagedProcess, ProcessOrigin, ReloadGateEval};
use crate::shutdown;
use crate::state::ProcessState;
use crate::uuid_gen::UuidGenerator;
use anyhow::Result;
use log::{debug, error, info, warn};
use std::collections::HashSet;
use std::future::Future;
use std::path::PathBuf;
use std::pin::Pin;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{Duration, Instant};
use tokio::sync::{RwLock, mpsc, oneshot};
use tonic::Status;

/// The least time worth starting a staging removal with. Less than this, the removal would be cut
/// off almost at once and could leave the directory partly removed, so it is skipped instead.
const MIN_STAGING_REMOVAL: Duration = Duration::from_millis(100);

/// Runs the staging cleanup after the children have stopped, within one `budget`. The check
/// comes first: if the directory would be refused, nothing waits on process groups. Otherwise it
/// waits for the process `groups` to empty and removes the staging directory with whatever time is
/// left. The wait is skipped when less than `MIN_STAGING_REMOVAL` remains after the check. The
/// removal runs only when the check passed, no group still has members, and at least
/// `MIN_STAGING_REMOVAL` remains. `clock` reads the time, so tests can drive the budget without
/// sleeping.
fn run_staging_cleanup(
    dir: &str,
    groups: &[u32],
    budget: Duration,
    clock: impl Fn() -> Instant,
    precheck: impl FnOnce(Duration) -> Option<String>,
    wait: impl FnOnce(&[u32], Duration) -> Vec<u32>,
    remove: impl FnOnce(Duration),
) {
    let started = clock();
    // With no group to wait for, the removal makes the same checks itself. Checking here too would
    // spend the budget twice, and on a slow volume the removal could then run out of time.
    if !groups.is_empty()
        && let Some(reason) = precheck(budget)
    {
        warn!("staging cleanup skipped for {dir}: {reason}");
        return;
    }
    let after_precheck = budget.saturating_sub(clock().duration_since(started));
    if after_precheck < MIN_STAGING_REMOVAL {
        warn!(
            "staging cleanup skipped for {dir}: the cleanup time budget ran out before the removal could start"
        );
        return;
    }
    let remaining = if groups.is_empty() {
        Vec::new()
    } else {
        info!(
            "staging cleanup waiting for {} process group(s) to empty",
            groups.len()
        );
        wait(groups, after_precheck)
    };
    let left = budget.saturating_sub(clock().duration_since(started));
    if !remaining.is_empty() {
        warn!(
            "staging cleanup skipped for {dir}: process group(s) {remaining:?} still had members after shutdown"
        );
    } else if left < MIN_STAGING_REMOVAL {
        warn!(
            "staging cleanup skipped for {dir}: the cleanup time budget ran out waiting for process groups"
        );
    } else {
        remove(left);
    }
}

#[cfg(test)]
mod staging_cleanup_budget_tests {
    use super::*;
    use std::cell::Cell;

    const BUDGET: Duration = Duration::from_secs(5);

    /// Runs the cleanup with a clock that moves only when a step advances it, so each step can
    /// stand for the time it would take.
    fn run(
        groups: &[u32],
        precheck: impl FnOnce(&Cell<Instant>, Duration) -> Option<String>,
        wait: impl FnOnce(&Cell<Instant>, &[u32], Duration) -> Vec<u32>,
        remove: impl FnOnce(Duration),
    ) {
        let now = Cell::new(Instant::now());
        run_staging_cleanup(
            "/tmp/staging",
            groups,
            BUDGET,
            || now.get(),
            |budget| precheck(&now, budget),
            |pids, deadline| wait(&now, pids, deadline),
            remove,
        );
    }

    #[test]
    fn removal_gets_the_budget_the_groups_left() {
        let removed = Cell::new(None);
        run(
            &[7],
            |_, _| None,
            |now, pids, deadline| {
                assert_eq!(pids, &[7][..]);
                assert_eq!(deadline, BUDGET);
                now.set(now.get() + Duration::from_secs(1));
                Vec::new()
            },
            |left| removed.set(Some(left)),
        );
        assert_eq!(removed.get(), Some(Duration::from_secs(4)));
    }

    #[test]
    fn no_groups_leaves_the_check_to_the_removal() {
        let removed = Cell::new(None);
        run(
            &[],
            |_, _| panic!("with no groups the removal makes the check itself"),
            |_, _, _| panic!("no group to wait for"),
            |left| removed.set(Some(left)),
        );
        assert_eq!(removed.get(), Some(BUDGET));
    }

    #[test]
    fn a_busy_group_always_skips_the_removal() {
        let removed = Cell::new(false);
        run(
            &[7],
            |_, _| None,
            |now, _, _| {
                now.set(now.get() + Duration::from_secs(1));
                vec![7]
            },
            |_| removed.set(true),
        );
        assert!(!removed.get(), "removal ran while a group was busy");
    }

    #[test]
    fn an_exhausted_budget_skips_the_removal() {
        let removed = Cell::new(false);
        run(
            &[7],
            |_, _| None,
            |now, _, _| {
                now.set(now.get() + BUDGET);
                Vec::new()
            },
            |_| removed.set(true),
        );
        assert!(!removed.get(), "removal ran with no budget left");
    }

    #[test]
    fn a_leftover_below_the_minimum_skips_the_removal() {
        let removed = Cell::new(false);
        run(
            &[7],
            |_, _| None,
            |now, _, _| {
                now.set(now.get() + BUDGET - Duration::from_millis(50));
                Vec::new()
            },
            |_| removed.set(true),
        );
        assert!(!removed.get(), "removal started with less than the minimum");
    }

    #[test]
    fn a_check_leaving_less_than_the_minimum_skips_the_wait() {
        let removed = Cell::new(false);
        run(
            &[7],
            |now, _| {
                now.set(now.get() + BUDGET - Duration::from_millis(50));
                None
            },
            |_, _, _| panic!("no time is left to wait on process groups"),
            |_| removed.set(true),
        );
        assert!(!removed.get(), "removal started with less than the minimum");
    }

    #[test]
    fn a_refused_check_skips_the_wait_and_the_removal() {
        let removed = Cell::new(false);
        run(
            &[7],
            |_, _| Some("parent directory is writable by other users and is not sticky".into()),
            |_, _, _| panic!("a refused directory must not wait on process groups"),
            |_| removed.set(true),
        );
        assert!(!removed.get(), "removal ran after a refused check");
    }

    #[test]
    fn the_check_time_comes_out_of_the_budget() {
        let waited = Cell::new(None);
        let removed = Cell::new(None);
        run(
            &[7],
            |now, _| {
                now.set(now.get() + Duration::from_secs(1));
                None
            },
            |_, _, deadline| {
                waited.set(Some(deadline));
                Vec::new()
            },
            |left| removed.set(Some(left)),
        );
        assert_eq!(waited.get(), Some(Duration::from_secs(4)));
        assert_eq!(removed.get(), Some(Duration::from_secs(4)));
    }
}

/// Catalog stub for a `processes.d` file that did not produce a `ProcessConfig`.
#[derive(Debug, Clone)]
pub(crate) struct InvalidProcess {
    pub uuid: String,
    pub name: String,
    pub path: PathBuf,
    pub error: String,
}

impl InvalidProcess {
    fn from_entry(entry: InvalidConfigEntry, uuid: String) -> Self {
        Self {
            uuid,
            name: entry.name,
            path: entry.path,
            error: entry.error,
        }
    }
}

#[derive(Clone)]
pub struct ProcessManager {
    processes: Arc<RwLock<Vec<ManagedProcess>>>,
    invalid: Arc<RwLock<Vec<InvalidProcess>>>,
    /// Indices into the `processes` Vec in dependency-resolved startup order.
    /// Recomputed on config reload so that indices stay in sync with the Vec.
    startup_order: Arc<RwLock<Vec<usize>>>,
    /// Per index, the indices that depend on it. Kept in sync with `startup_order`.
    startup_dependents: Arc<RwLock<Vec<Vec<usize>>>>,
    config_loader: Arc<dyn ConfigLoader>,
    uuid_gen: Arc<dyn UuidGenerator>,
    shutting_down: Arc<AtomicBool>,
    supervisor_exit: Arc<Mutex<Option<i32>>>,
    /// Process groups of every child launched, for shutdown to wait on before staged files are
    /// removed. It belongs to the manager so that no removal path can drop a group.
    launched_groups: Arc<platform::GroupLedger>,
    /// Whether staged cleanup was requested when the manager was built. It is read once here, so
    /// the launch path does not read the process environment, and tests can set it directly.
    staging_cleanup: bool,
}

impl ProcessManager {
    pub fn new(config_loader: Arc<dyn ConfigLoader>, uuid_gen: Arc<dyn UuidGenerator>) -> Self {
        let catalog = config_loader.load();
        let processes: Vec<ManagedProcess> = catalog
            .processes
            .into_iter()
            .map(|pd| ManagedProcess::new_config(pd.name, uuid_gen.generate(), pd.config))
            .collect();
        let invalid: Vec<InvalidProcess> = catalog
            .invalid
            .into_iter()
            .map(|entry| InvalidProcess::from_entry(entry, uuid_gen.generate()))
            .collect();
        let startup_result = recompute_startup_order(&processes);
        Self {
            processes: Arc::new(RwLock::new(processes)),
            invalid: Arc::new(RwLock::new(invalid)),
            startup_order: Arc::new(RwLock::new(startup_result.order)),
            startup_dependents: Arc::new(RwLock::new(startup_result.dependents)),
            config_loader,
            uuid_gen,
            shutting_down: Arc::new(AtomicBool::new(false)),
            supervisor_exit: Arc::new(Mutex::new(None)),
            launched_groups: Arc::new(platform::GroupLedger::default()),
            staging_cleanup: platform::staging_cleanup_requested(),
        }
    }

    #[cfg(test)]
    async fn start(&self, exit_tx: &mpsc::Sender<ExitEvent>) {
        let mut never = std::pin::pin!(std::future::pending::<()>());
        self.start_until(exit_tx, &mut never).await;
    }

    /// Starts auto-start processes. Returns true if a stop interrupted the pass.
    async fn start_until<F: Future<Output = ()>>(
        &self,
        exit_tx: &mpsc::Sender<ExitEvent>,
        shutdown: &mut Pin<&mut F>,
    ) -> bool {
        let order = self.startup_order.read().await;
        let mut procs = self.processes.write().await;
        let Some(decided) = self
            .run_start_pass(&mut procs, &order, exit_tx, |_| true, shutdown, true)
            .await
        else {
            return true;
        };
        finalize_start_holds(&mut procs, &order, &decided);
        false
    }

    fn spawn_process(
        &self,
        proc: &mut ManagedProcess,
        exit_tx: &mpsc::Sender<ExitEvent>,
    ) -> Result<()> {
        // A stop that arrived after the caller picked this process must not start it, whichever
        // path called, including reload restarts.
        if crate::stop::is_requested() {
            return Err(std::io::Error::new(
                std::io::ErrorKind::Interrupted,
                "stop requested before the process started",
            )
            .into());
        }
        match proc.spawn(exit_tx.clone()) {
            Ok(pid) => {
                // The ledger only matters when shutdown may wait on the groups. When cleanup is
                // off, skip the bookkeeping so startup does not probe every recorded group.
                if let Some(pid) = pid.filter(|_| self.staging_cleanup) {
                    self.launched_groups.record(pid);
                }
                Ok(())
            }
            Err(e) => {
                // A stop that refused the spawn, or interrupted a bounded read during it, is not a
                // start failure.
                if proc.config().exit_with_supervisor && !crate::stop::is_stop_refusal(&e) {
                    warn!("[{}] critical process failed to start", proc.name());
                    self.request_supervisor_exit(proc.name(), SPAWN_FAILURE_EXIT_CODE);
                }
                Err(e)
            }
        }
    }

    fn request_supervisor_exit(&self, name: &str, code: i32) {
        if self.is_shutting_down() {
            debug!("[{name}] critical process ended during shutdown, nothing to do");
            return;
        }
        let mut exit = self
            .supervisor_exit
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        if exit.is_none() {
            info!("[{name}] critical process ended, shutting down with exit code {code}");
            *exit = Some(code);
        }
    }

    pub(crate) fn supervisor_exit_code(&self) -> Option<i32> {
        *self
            .supervisor_exit
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
    }

    fn is_shutting_down(&self) -> bool {
        self.shutting_down.load(Ordering::SeqCst)
    }

    /// Builds a `ProcessManager` from the process environment and runs it until a stop request.
    ///
    /// On Unix, registers the shutdown signal before loading the catalog so a stop that arrives
    /// during the catalog load is recorded and logged even while the load blocks. On Windows, the
    /// stop request comes from the handlers `service::run_as_service` installs (SCM stop, console
    /// Ctrl+C or Ctrl+Break), so a caller that does not go through it must notify
    /// `platform::shutdown_notify` itself or use [`ProcessManager::run_with_shutdown`].
    pub async fn run_from_env() -> Result<i32> {
        let shutdown = platform::shutdown_signal();
        let loader = Arc::new(config::YamlConfigLoader::from_env());
        let mgr = Self::new(loader, Arc::new(crate::uuid_gen::V4UuidGenerator));
        mgr.run_with_shutdown(shutdown).await
    }

    /// Runs until `shutdown` resolves. Create `shutdown` before [`ProcessManager::new`] to keep
    /// a stop request that arrives while the catalog loads. On Windows that holds because the
    /// console and service control handlers are installed before the runtime exists. The stop
    /// flag is process-wide and never cleared, so a stop recorded by an earlier run also ends
    /// this one. Once a stop is requested, the start pass for create and reload skips spawning.
    /// During startup the flag itself ends the run. After startup only `shutdown` ends it, although
    /// the default `platform::shutdown_signal()` also resolves once the flag is set. A caller that
    /// passes its own future must watch for signals itself. When staging cleanup is requested, the
    /// normal shutdown path first waits, within one shared 5 second budget, for the launched
    /// process groups to empty, and then removes the startup staging directory. It keeps the
    /// directory when the eligibility check refuses it, when a group still has members, or when
    /// the budget runs out. The pre-startup early return launched nothing, so it only attempts the
    /// removal, within the same 5 seconds.
    pub async fn run_with_shutdown(&self, shutdown: impl Future<Output = ()>) -> Result<i32> {
        self.run_with_shutdown_inner(shutdown, true).await
    }

    async fn run_with_shutdown_inner(
        &self,
        shutdown: impl Future<Output = ()>,
        start_reaper: bool,
    ) -> Result<i32> {
        tokio::pin!(shutdown);

        // Poll once: a stop during the catalog load returns before anything is bound or spawned.
        if stop_requested(&mut shutdown, true).await {
            info!("stop requested before startup, not starting processes");
            let _ = tokio::task::spawn_blocking(|| {
                platform::remove_startup_staging_dir(platform::STAGING_CLEANUP_BUDGET)
            })
            .await;
            info!("dd-procmgrd stopped (exit code 0)");
            return Ok(0);
        }

        let _reaper = start_reaper.then(platform::start_reaper);
        let (cmd_tx, mut cmd_rx) = mpsc::channel::<Command>(64);
        let (grpc_shutdown_tx, grpc_shutdown_rx) = oneshot::channel::<()>();
        let grpc_server = tokio::spawn(grpc::server::run(self.clone(), cmd_tx, grpc_shutdown_rx));
        let grpc_handle = tokio::spawn(async move {
            let error = match grpc_server.await {
                Ok(Ok(cleanup)) => return Some(cleanup),
                Ok(Err(e)) => e,
                Err(e) => anyhow::Error::new(e),
            };
            // Logged here because the handle is only awaited at shutdown. The daemon keeps running,
            // so losing the control channel does not take down the supervised processes.
            error!("gRPC server failed, clients cannot reach this daemon: {error:#}");
            None
        });

        let (exit_tx, mut exit_rx) = mpsc::channel::<ExitEvent>(256);
        let (restart_tx, mut restart_rx) = mpsc::channel::<(String, u64)>(256);
        let stopped_in_startup = self.start_until(&exit_tx, &mut shutdown).await;
        if stopped_in_startup {
            info!("stop requested during startup, not starting the remaining processes");
        }
        while !stopped_in_startup && self.supervisor_exit_code().is_none() {
            tokio::select! {
                biased;
                _ = &mut shutdown => {
                    self.shutting_down.store(true, Ordering::SeqCst);
                    break;
                }
                Some(event) = exit_rx.recv() => {
                    self.handle_exit(event, &restart_tx).await;
                }
                Some((name, generation)) = restart_rx.recv() => {
                    self.complete_restart(&name, generation, &exit_tx).await;
                }
                Some(cmd) = cmd_rx.recv() => {
                    match cmd {
                        Command::Create { name, config, reply } => {
                            let _ = reply.send(self.handle_create(name, *config, &exit_tx).await);
                        }
                        Command::Start { name_or_uuid, reply } => {
                            let _ = reply.send(self.handle_start(&name_or_uuid, &exit_tx).await);
                        }
                        Command::Stop { name_or_uuid, reply } => {
                            let _ = reply.send(self.handle_stop(&name_or_uuid).await);
                        }
                        Command::ReloadConfig { reply } => {
                            let _ = reply.send(self.handle_reload_config(&exit_tx).await);
                        }
                    }
                }
            }
        }

        self.shutting_down.store(true, Ordering::SeqCst);
        info!("dd-procmgrd shutting down");

        // Unblock mutating RPCs awaiting oneshot replies before graceful gRPC stop.
        drop(cmd_rx);

        let _ = grpc_shutdown_tx.send(());
        let socket_cleanup = grpc_handle.await.unwrap_or_default();

        self.shutdown().await;
        if platform::staging_cleanup_requested() {
            // Taken after shutdown, so the groups are the ones still busy once every child has
            // stopped. No child is launched during shutdown, so nothing is missed. The ledger
            // belongs to the manager, not to each process, so a config reload that removed a
            // process cannot drop its group. A group's ID is its leader's PID, so a descendant
            // that stays in the group after its leader exits keeps the group, and the staged files
            // it may still read, alive.
            let groups = self.launched_groups.snapshot();
            // The path is the one directory this start created, never a glob of the volume. The
            // wait and the removal can block for their deadlines, so keep them off the runtime
            // workers. It is best effort: a panic in them must not stop the shutdown.
            let dir = std::env::var("DD_PM_CLEANUP_DIR").unwrap_or_default();
            let _ = tokio::task::spawn_blocking(move || {
                run_staging_cleanup(
                    &dir,
                    &groups,
                    platform::STAGING_CLEANUP_BUDGET,
                    Instant::now,
                    platform::staging_cleanup_refusal,
                    platform::remaining_process_groups,
                    platform::remove_startup_staging_dir,
                )
            })
            .await;
        } else {
            // If DD_PM_CLEANUP_DIR was set without DD_PM_CLEANUP_TOKEN, emit the missing-token
            // warning immediately without waiting on process groups.
            platform::remove_startup_staging_dir(platform::STAGING_CLEANUP_BUDGET);
        }
        if let Some(cleanup) = socket_cleanup {
            cleanup.wait().await;
        }
        // A stop during startup must keep a critical spawn failure recorded before it.
        let code = self.supervisor_exit_code().unwrap_or(0);
        info!("dd-procmgrd stopped (exit code {code})");
        Ok(code)
    }

    pub(crate) async fn processes(&self) -> tokio::sync::RwLockReadGuard<'_, Vec<ManagedProcess>> {
        self.processes.read().await
    }

    pub(crate) async fn invalid_configs(
        &self,
    ) -> tokio::sync::RwLockReadGuard<'_, Vec<InvalidProcess>> {
        self.invalid.read().await
    }

    pub(crate) fn config_source(&self) -> &str {
        self.config_loader.source()
    }

    pub(crate) fn config_location(&self) -> String {
        self.config_loader.location()
    }

    /// Drops the recorded process groups that have emptied. A child's exit or stop calls this, so an
    /// emptied group does not stay recorded until the next launch or shutdown. Skipped when staging
    /// cleanup is off, the same as recording in `spawn_process`.
    fn prune_launched_groups(&self) {
        if self.staging_cleanup {
            self.launched_groups.prune_emptied();
        }
    }

    pub(crate) async fn handle_exit(
        &self,
        event: ExitEvent,
        restart_tx: &mpsc::Sender<(String, u64)>,
    ) {
        // The exit watcher sends this event only after the child is reaped, so its group can be
        // pruned here. Pruning before the early returns also covers a late exit after a stop
        // gave up at FORCE_KILL_TIMEOUT.
        self.prune_launched_groups();
        let mut procs = self.processes.write().await;
        let Some(proc) = procs.iter_mut().find(|p| p.name() == event.name) else {
            warn!("exit event for unknown process '{}'", event.name);
            return;
        };
        if proc.pid() != Some(event.pid) {
            debug!(
                "[{}] ignoring stale exit event for pid {} (current pid: {:?})",
                proc.name(),
                event.pid,
                proc.pid()
            );
            return;
        }
        if !proc.state().is_alive() {
            debug!(
                "[{}] exit event after stop, skipping restart (state: {})",
                proc.name(),
                proc.state()
            );
            return;
        }
        info!("[{}] exited with {}", proc.name(), event.status);
        proc.set_last_status(event.status);
        if self.is_shutting_down() {
            debug!("[{}] exited during shutdown, not restarting", proc.name());
            return;
        }
        if proc.config().exit_with_supervisor
            && matches!(
                proc.state(),
                ProcessState::Exited | ProcessState::Crashed | ProcessState::Failed
            )
        {
            self.request_supervisor_exit(proc.name(), exit_code_of(&event.status));
            return;
        }
        if let Some((delay, generation)) = proc.handle_restart() {
            let tx = restart_tx.clone();
            let name = event.name.clone();
            tokio::spawn(async move {
                tokio::time::sleep(delay).await;
                let _ = tx.send((name, generation)).await;
            });
        }
    }

    pub(crate) async fn complete_restart(
        &self,
        name: &str,
        generation: u64,
        exit_tx: &mpsc::Sender<ExitEvent>,
    ) {
        let mut procs = self.processes.write().await;
        let Some(proc) = procs.iter_mut().find(|p| p.name() == name) else {
            warn!("restart for unknown process '{name}'");
            return;
        };
        let Some(exit) = proc.take_fired_restart(generation) else {
            debug!("[{name}] restart timer superseded or cancelled, not restarting");
            return;
        };
        if proc.is_running() {
            info!("[{name}] already running, skipping queued restart");
            return;
        }
        if self.is_shutting_down() || crate::stop::is_requested() {
            debug!("[{name}] stop requested, skipping queued restart");
            return;
        }
        // A reload during the backoff can change the policy that queued this restart.
        if proc.policy_restarts(exit) != Some(true) {
            info!("[{name}] restart policy no longer restarts this exit, not restarting");
            return;
        }
        // `handle_restart` decided at exit time; the gate can close during the
        // backoff delay, so re-check it here.
        let holds = proc.evaluate_respawn();
        // A stop during the gate read makes `holds` nonempty. That is not a closed gate.
        if crate::stop::is_requested() {
            debug!("[{name}] stop requested, skipping queued restart");
            return;
        }
        if !holds.is_empty() {
            info!("[{name}] restart skipped: start conditions not met");
            proc.mark_restart_blocked_already_accounted();
            proc.record_start_hold(holds, &[]);
            return;
        }
        if let Err(e) = self.spawn_process(proc, exit_tx) {
            if crate::stop::is_stop_refusal(&e) {
                debug!("[{}] restart refused during shutdown: {e:#}", proc.name());
            } else {
                warn!("[{}] restart failed: {e:#}", proc.name());
            }
        }
    }

    pub(crate) async fn handle_create(
        &self,
        name: String,
        config: config::ProcessConfig,
        exit_tx: &mpsc::Sender<ExitEvent>,
    ) -> Result<CreateResult, Status> {
        if name.is_empty() {
            return Err(Status::invalid_argument("name must not be empty"));
        }
        if !name
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_' || c == '.')
        {
            return Err(Status::invalid_argument(
                "name must only contain ASCII alphanumeric characters, hyphens, underscores, or dots",
            ));
        }
        if config.command.is_empty() {
            return Err(Status::invalid_argument("command must not be empty"));
        }
        let uuid;
        {
            let mut procs = self.processes.write().await;
            let invalid = self.invalid.read().await;
            if procs.iter().any(|p| p.name() == name) || invalid.iter().any(|p| p.name == name) {
                return Err(Status::already_exists(format!(
                    "process '{name}' already exists"
                )));
            }
            let proc = ManagedProcess::new_runtime(name.clone(), self.uuid_gen.generate(), config);
            uuid = proc.uuid().to_owned();
            info!("[{name}] created via RPC (uuid={uuid})");
            procs.push(proc);
        }
        // The start pass runs on the resolved order, so a process whose `after`
        // forms a cycle rests in `Skipped` instead of starting.
        let warnings = self.update_startup_order().await;
        {
            let order = self.startup_order.read().await;
            let mut procs = self.processes.write().await;
            let decided = self
                .run_start_pass_uninterrupted(&mut procs, &order, exit_tx, |p| p.name() == name)
                .await;
            finalize_start_holds(&mut procs, &order, &decided);
        }
        Ok(CreateResult { uuid, warnings })
    }

    pub(crate) async fn handle_start(
        &self,
        name_or_uuid: &str,
        exit_tx: &mpsc::Sender<ExitEvent>,
    ) -> Result<StartResult, Status> {
        {
            let procs = self.processes.read().await;
            let invalid = self.invalid.read().await;
            if let Some(inv) = find_invalid(&invalid, &procs, name_or_uuid)? {
                return Err(Status::failed_precondition(format!(
                    "process '{}' has invalid config, cannot start: {}",
                    inv.name, inv.error
                )));
            }
        }
        let mut procs = self.processes.write().await;
        let invalid = self.invalid.read().await;
        let idx = resolve_index(&procs, &invalid, name_or_uuid)?;
        drop(invalid);
        let proc = &mut procs[idx];

        if proc.is_running() {
            return Err(Status::failed_precondition(format!(
                "process '{}' is already running",
                proc.name()
            )));
        }
        let name = proc.name().to_owned();
        self.spawn_process(proc, exit_tx).map_err(|e| {
            let msg = format!("failed to start '{name}': {e:#}");
            if crate::stop::is_stop_refusal(&e) {
                Status::unavailable(msg)
            } else {
                Status::internal(msg)
            }
        })?;
        let uuid = proc.uuid().to_owned();
        let pid = proc.pid();
        let state = proc.state();
        Ok(StartResult { uuid, pid, state })
    }

    /// Stop a process, holding the lock only to start and to record the stop.
    ///
    /// The wait in between runs for as long as `stop_timeout`, and `list`,
    /// `describe`, `status`, and `config` answer straight from the same lock
    /// rather than through this command channel, so holding it across the wait
    /// makes every read hang for the duration.
    pub(crate) async fn handle_stop(&self, name_or_uuid: &str) -> Result<StopResult, Status> {
        let (uuid, critical, wait) = {
            let mut procs = self.processes.write().await;
            let invalid = self.invalid.read().await;
            if let Some(inv) = find_invalid(&invalid, &procs, name_or_uuid)? {
                return Err(Status::failed_precondition(format!(
                    "process '{}' has invalid config, cannot stop",
                    inv.name
                )));
            }
            let idx = resolve_index(&procs, &invalid, name_or_uuid)?;
            drop(invalid);
            let proc = &mut procs[idx];

            if !proc.is_running() {
                // A stop cancels a restart queued after an exit.
                if proc.cancel_pending_restart() {
                    info!("[{}] queued restart cancelled by stop", proc.name());
                    return Ok(StopResult {
                        uuid: proc.uuid().to_owned(),
                        state: proc.state(),
                    });
                }
                return Err(Status::failed_precondition(format!(
                    "process '{}' is not running",
                    proc.name()
                )));
            }
            proc.request_stop();
            (
                proc.uuid().to_owned(),
                proc.config().exit_with_supervisor,
                proc.take_stop_wait(),
            )
        };

        if let Some(wait) = wait {
            wait.run().await;
        }

        // Re-resolved rather than kept as an index: nothing else may reorder
        // the list while the event loop is parked on this command, but only
        // the uuid says so at the point of use.
        let mut procs = self.processes.write().await;
        let invalid = self.invalid.read().await;
        let idx = resolve_index(&procs, &invalid, &uuid)?;
        drop(invalid);
        let proc = &mut procs[idx];
        proc.finish_stop();
        self.prune_launched_groups();
        let state = proc.state();
        if critical {
            self.request_supervisor_exit(proc.name(), 0);
        }
        Ok(StopResult { uuid, state })
    }

    pub(crate) async fn handle_reload_config(
        &self,
        exit_tx: &mpsc::Sender<ExitEvent>,
    ) -> Result<ReloadResult, Status> {
        // A catalog that could not be read keeps the current processes, not an empty catalog.
        let catalog = self.config_loader.try_load().map_err(|err| {
            // A read cut short by a stop is the daemon shutting down, not a refusal.
            if crate::stop::is_requested() {
                info!("config reload stopped by shutdown, keeping the current processes: {err:#}");
                return Status::unavailable("daemon is shutting down");
            }
            let message = format!("config reload refused, keeping the current processes: {err:#}");
            warn!("{message}");
            let mut status = Status::unavailable(message);
            status.metadata_mut().insert(
                dd_procmgr_client::RELOAD_REFUSED_METADATA_KEY,
                tonic::metadata::MetadataValue::from_static("1"),
            );
            status
        })?;
        let valid_order: Vec<String> = catalog.processes.iter().map(|pd| pd.name.clone()).collect();
        let invalid_order: Vec<String> = catalog.invalid.iter().map(|e| e.name.clone()).collect();
        let mut valid: std::collections::HashMap<String, config::ProcessConfig> = catalog
            .processes
            .into_iter()
            .map(|pd| (pd.name, pd.config))
            .collect();
        let mut incoming_invalid: std::collections::HashMap<String, InvalidConfigEntry> = catalog
            .invalid
            .into_iter()
            .map(|entry| (entry.name.clone(), entry))
            .collect();
        let catalog_names: std::collections::HashSet<String> = valid
            .keys()
            .cloned()
            .chain(incoming_invalid.keys().cloned())
            .collect();

        let mut removed = Vec::new();
        let mut stopped_procs = Vec::new();
        let mut valid_to_invalid = Vec::new();
        let mut critical_stopped: Vec<String> = Vec::new();
        {
            let mut procs = self.processes.write().await;
            // The catalog was read before this lock was taken, and a stop can arrive in between.
            // Refuse the commit so a reload cannot remove or replace running processes during
            // shutdown.
            if crate::stop::is_requested() {
                info!(
                    "config reload stopped by shutdown, keeping the current processes: stop requested"
                );
                return Err(Status::unavailable("daemon is shutting down"));
            }
            let mut i = 0;
            while i < procs.len() {
                if procs[i].origin() == ProcessOrigin::Config
                    && !catalog_names.contains(procs[i].name())
                {
                    let mut proc = procs.remove(i);
                    info!("[{}] config removed, stopping", proc.name());
                    if proc.is_running() {
                        if proc.config().exit_with_supervisor {
                            critical_stopped.push(proc.name().to_owned());
                        }
                        proc.request_stop();
                    }
                    removed.push(proc.name().to_owned());
                    stopped_procs.push(proc);
                } else {
                    i += 1;
                }
            }
        }

        // A previously valid file that no longer parses: stop the child, then
        // keep the name as InvalidConfig instead of treating it as removed. A
        // live child holds on to its `ManagedProcess` until the stop below
        // finishes, so reads taken meanwhile report `Stopping` with its real pid
        // rather than a pid-0 InvalidConfig row for a workload still up.
        let mut stopping_to_invalid: Vec<(String, InvalidConfigEntry)> = Vec::new();
        {
            let mut procs = self.processes.write().await;
            let mut invalid = self.invalid.write().await;
            let mut i = 0;
            while i < procs.len() {
                if procs[i].origin() != ProcessOrigin::Config
                    || !incoming_invalid.contains_key(procs[i].name())
                {
                    i += 1;
                    continue;
                }
                let name = procs[i].name().to_owned();
                let entry = incoming_invalid
                    .get(&name)
                    .cloned()
                    .expect("name was present");
                info!("[{name}] config is no longer valid, stopping");
                if procs[i].is_running() {
                    if procs[i].config().exit_with_supervisor {
                        critical_stopped.push(name.clone());
                    }
                    procs[i].request_stop();
                    stopping_to_invalid.push((name.clone(), entry));
                    valid_to_invalid.push(name);
                    i += 1;
                    continue;
                }
                // Nothing to wait for, so the name can change hands right here.
                let proc = procs.remove(i);
                invalid.retain(|e| e.name != name);
                invalid.push(InvalidProcess::from_entry(entry, proc.uuid().to_owned()));
                valid_to_invalid.push(name);
            }
        }

        for proc in &mut stopped_procs {
            proc.wait_for_stop().await;
        }
        self.prune_launched_groups();

        // The stub takes over the name once the child is down, keeping the uuid
        // so clients holding it can still describe the row. The lock goes back
        // between each one for the same reason as in `handle_stop`: reads must
        // not queue behind the wait.
        for (name, entry) in stopping_to_invalid {
            let wait = {
                let mut procs = self.processes.write().await;
                procs
                    .iter_mut()
                    .find(|p| p.name() == name)
                    .and_then(|proc| proc.take_stop_wait())
            };
            if let Some(wait) = wait {
                wait.run().await;
            }

            let mut procs = self.processes.write().await;
            let mut invalid = self.invalid.write().await;
            let Some(idx) = procs.iter().position(|p| p.name() == name) else {
                continue;
            };
            let mut proc = procs.remove(idx);
            proc.finish_stop();
            self.prune_launched_groups();
            invalid.retain(|e| e.name != name);
            invalid.push(InvalidProcess::from_entry(entry, proc.uuid().to_owned()));
        }

        let mut added = Vec::new();
        let mut modified = valid_to_invalid;
        let mut modified_running: Vec<String> = Vec::new();
        let mut unchanged = Vec::new();
        // Invalid→valid rows report as `modified` but still need the deferred
        // start pass used for newly added configs (ordering / cycle rules).
        let mut recovered_from_invalid: Vec<String> = Vec::new();

        {
            let mut procs = self.processes.write().await;
            let mut invalid = self.invalid.write().await;
            let mut i = 0;
            while i < invalid.len() {
                let name = invalid[i].name.clone();
                if let Some(config) = valid.remove(&name) {
                    let uuid = invalid.remove(i).uuid;
                    if procs.iter().any(|p| p.name() == name) {
                        warn!(
                            "[{name}] valid config not loaded as a new process: a process with this name already exists"
                        );
                        valid.insert(name, config);
                        continue;
                    }
                    info!("[{name}] config is valid again, loading");
                    // Started further down via start pass, once order is known.
                    let proc = ManagedProcess::new_config(name.clone(), uuid, config);
                    procs.push(proc);
                    modified.push(name.clone());
                    recovered_from_invalid.push(name);
                } else if let Some(entry) = incoming_invalid.remove(&name) {
                    if modified.iter().any(|n| n == &name) {
                        i += 1;
                        continue;
                    }
                    if invalid[i].error != entry.error || invalid[i].path != entry.path {
                        invalid[i].error = entry.error;
                        invalid[i].path = entry.path;
                        modified.push(name);
                    } else {
                        unchanged.push(name);
                    }
                    i += 1;
                } else {
                    invalid.remove(i);
                    removed.push(name);
                }
            }
        }

        {
            let mut procs = self.processes.write().await;
            for name in &valid_order {
                let Some(config) = valid.remove(name) else {
                    continue;
                };
                if let Some(existing) = procs.iter_mut().find(|p| p.name() == name) {
                    if *existing.config() != config {
                        info!("[{name}] config changed, updating");
                        if existing.is_running() {
                            if existing.config().exit_with_supervisor {
                                critical_stopped.push(name.clone());
                            }
                            existing.request_stop();
                            modified_running.push(name.clone());
                        }
                        existing.set_config(config);
                        modified.push(name.clone());
                    } else {
                        unchanged.push(name.clone());
                    }
                } else {
                    info!("[{name}] new config found, adding");
                    // Started further down, once the order is resolved: a
                    // dependency cycle this reload introduces must keep its
                    // members from starting, exactly as it does at boot.
                    let proc =
                        ManagedProcess::new_config(name.clone(), self.uuid_gen.generate(), config);
                    added.push(name.clone());
                    procs.push(proc);
                }
            }
        }

        {
            let procs = self.processes.read().await;
            let mut invalid = self.invalid.write().await;
            for name in &invalid_order {
                let Some(entry) = incoming_invalid.remove(name) else {
                    continue;
                };
                if procs.iter().any(|p| p.name() == name) {
                    warn!(
                        "[{name}] invalid config ignored: a process with this name already exists"
                    );
                    continue;
                }
                info!("[{name}] invalid config, not starting");
                invalid.push(InvalidProcess::from_entry(entry, self.uuid_gen.generate()));
                added.push(name.clone());
            }
        }

        // Stop modified running processes first; restart after order is known
        // so a new cycle or `after` edge cannot be bypassed. Drop the lock
        // across each wait so reads are not blocked (same as `handle_stop`).
        let mut held_by_decision: Vec<String> = Vec::new();
        let mut pending_restart: Vec<String> = Vec::new();
        for name in &modified_running {
            let wait = {
                let mut procs = self.processes.write().await;
                let Some(proc) = procs.iter_mut().find(|p| p.name() == *name) else {
                    continue;
                };
                proc.take_stop_wait()
            };
            if let Some(wait) = wait {
                wait.run().await;
            }

            let mut procs = self.processes.write().await;
            let Some(proc) = procs.iter_mut().find(|p| p.name() == *name) else {
                continue;
            };
            proc.finish_stop();
            self.prune_launched_groups();
            // A stop during the gate read makes `holds` nonempty. Neither that nor the
            // skipped read is a closed gate, so the row is left without a restart decision.
            if crate::stop::is_requested() {
                debug!("[{name}] stop requested, not restarting after reload");
                continue;
            }
            let holds = proc.evaluate_respawn();
            if crate::stop::is_requested() {
                debug!("[{name}] stop requested, not restarting after reload");
                continue;
            }
            if !holds.is_empty() {
                info!("[{name}] not restarting after reload: start conditions not met");
                proc.mark_restart_blocked_already_accounted();
                proc.record_start_hold(holds, &[]);
                held_by_decision.push(name.clone());
                continue;
            }
            pending_restart.push(name.clone());
        }

        if let Some(name) = critical_stopped.first() {
            self.update_startup_order().await;
            self.request_supervisor_exit(name, 0);
            return Ok(ReloadResult {
                added,
                removed,
                modified,
                unchanged,
            });
        }

        // Before start pass, deferred restarts, and gate re-eval (all walk order).
        self.update_startup_order().await;

        // Added rows: start pass. Pending modified: restart in order. Then
        // recover holds that have cleared. Loops walk `order`, so cycle
        // members stay out. `Skipped` recovers when its hold opens; bare
        // `Created` without conditions does not (never blocked). Terminal
        // rows recover only when `restart_blocked_by_conditions` (not state
        // alone): `evaluate_respawn` ignores `auto_start`. Burst is re-checked
        // only for exit-time skips.
        {
            let candidates: HashSet<&str> = unchanged
                .iter()
                .chain(modified.iter())
                .map(String::as_str)
                .collect();
            let added_names: HashSet<&str> = added.iter().map(String::as_str).collect();
            let recovered_names: HashSet<&str> =
                recovered_from_invalid.iter().map(String::as_str).collect();
            let held_names: HashSet<&str> = held_by_decision.iter().map(String::as_str).collect();
            let pending_restart_names: HashSet<&str> =
                pending_restart.iter().map(String::as_str).collect();
            let order = self.startup_order.read().await;
            let mut procs = self.processes.write().await;
            let mut decided = self
                .run_start_pass_uninterrupted(&mut procs, &order, exit_tx, |p| {
                    added_names.contains(p.name()) || recovered_names.contains(p.name())
                })
                .await;
            for &idx in order.iter() {
                let proc = &mut procs[idx];
                if !pending_restart_names.contains(proc.name()) {
                    continue;
                }
                let name = proc.name().to_owned();
                if crate::stop::is_requested() {
                    debug!("[{name}] stop requested, not restarting after reload");
                } else {
                    info!("[{name}] restarting with updated config");
                    if let Err(e) = self.spawn_process(proc, exit_tx) {
                        if crate::stop::is_stop_refusal(&e) {
                            debug!("[{name}] restart refused during shutdown: {e:#}");
                        } else {
                            warn!("[{name}] failed to restart: {e:#}");
                        }
                    }
                }
                decided.insert(idx);
            }
            // Not in `order`: cycle. Mark restart-blocked so a later reload
            // that breaks the cycle can recover via the gate path.
            for (idx, proc) in procs.iter_mut().enumerate() {
                if !pending_restart_names.contains(proc.name()) || decided.contains(&idx) {
                    continue;
                }
                info!(
                    "[{}] not restarting after reload: dependency cycle",
                    proc.name()
                );
                proc.mark_restart_blocked_already_accounted();
                proc.record_start_hold(Vec::new(), &[ManagedProcess::SKIP_REASON_ORDERING]);
                decided.insert(idx);
            }
            for (idx, proc) in procs.iter_mut().enumerate() {
                if !held_names.contains(proc.name()) {
                    continue;
                }
                // Keep condition labels; add `ordering` if also cycle-excluded.
                if !order.contains(&idx) {
                    let reasons = proc.skip_reasons().to_vec();
                    proc.record_start_hold(reasons, &[ManagedProcess::SKIP_REASON_ORDERING]);
                }
                decided.insert(idx);
            }
            for &idx in order.iter() {
                if decided.contains(&idx) {
                    continue;
                }
                let proc = &mut procs[idx];
                if !candidates.contains(proc.name()) {
                    continue;
                }
                let Some(eval) = proc.reload_gate_eval() else {
                    continue;
                };
                // Stop before evaluating so shutdown does not start another gate read.
                // The row stays decided so finalization does not read it either.
                if crate::stop::is_requested() {
                    debug!(
                        "[{}] stop requested, not re-evaluating start conditions after reload",
                        proc.name()
                    );
                    decided.insert(idx);
                    continue;
                }
                let holds = match eval {
                    // Same decision as the start pass, so a `Skipped` row logs its holds like
                    // other recovery candidates. A stalled read is reported, not silenced.
                    ReloadGateEval::StartPass => proc.evaluate_start_pass(),
                    ReloadGateEval::Respawn => proc.evaluate_respawn(),
                };
                // A stop during the read makes `holds` nonempty. Do not store that as a
                // closed gate, and do not start.
                if crate::stop::is_requested() {
                    debug!(
                        "[{}] stop requested, not starting after reload",
                        proc.name()
                    );
                    decided.insert(idx);
                    continue;
                }
                if !holds.is_empty() || proc.recovered_restart_exceeds_burst() {
                    proc.record_start_hold(holds, &[]);
                    decided.insert(idx);
                    continue;
                }
                let name = proc.name().to_owned();
                info!("[{name}] start conditions now met after reload, starting");
                // After burst check; before `spawn` (clears the skip reason).
                proc.record_recovered_restart();
                if let Err(e) = self.spawn_process(proc, exit_tx) {
                    if crate::stop::is_stop_refusal(&e) {
                        debug!("[{name}] start refused during shutdown: {e:#}");
                    } else {
                        warn!("[{name}] failed to start after gate re-eval: {e:#}");
                    }
                }
                // Decided even when a stop refused the spawn, so finalization does not
                // re-read this row's gates during shutdown.
                decided.insert(idx);
            }
            finalize_start_holds(&mut procs, &order, &decided);
        }

        Ok(ReloadResult {
            added,
            removed,
            modified,
            unchanged,
        })
    }

    async fn update_startup_order(&self) -> Vec<String> {
        let result = recompute_startup_order(&self.processes.read().await);
        *self.startup_order.write().await = result.order;
        *self.startup_dependents.write().await = result.dependents;
        result.warnings
    }

    async fn shutdown(&self) {
        let n = self.processes.read().await.len();
        let ordered = self.startup_order.read().await.clone();
        let dependents = self.startup_dependents.read().await.clone();
        // Reversed startup order, with cycle-excluded indices appended so a running
        // omittee is still stopped.
        let mut order: Vec<usize> = ordered.iter().copied().rev().collect();
        let in_order: HashSet<usize> = ordered.into_iter().collect();
        for idx in 0..n {
            if !in_order.contains(&idx) {
                order.push(idx);
            }
        }
        let mut procs = self.processes.write().await;
        shutdown::shutdown_ordered(&mut procs, &order, &dependents).await;
    }

    /// Evaluates each selected process's start gate and spawns it unless a hold applies. Returns
    /// `None` if `shutdown` resolves first or, when `interruptible`, the process-wide stop flag
    /// is set. It is polled before each process and again after the gate read, and after each
    /// spawn. Gate reads and path checks run under `stop::bounded`. A spawn is skipped once a stop
    /// is requested, even when not `interruptible`.
    async fn run_start_pass<F: Future<Output = ()>>(
        &self,
        procs: &mut [ManagedProcess],
        order: &[usize],
        exit_tx: &mpsc::Sender<ExitEvent>,
        selected: impl Fn(&ManagedProcess) -> bool,
        shutdown: &mut Pin<&mut F>,
        interruptible: bool,
    ) -> Option<HashSet<usize>> {
        let mut decided = HashSet::new();
        for &idx in order {
            if stop_requested(shutdown, interruptible).await {
                return None;
            }
            let proc = &mut procs[idx];
            if !selected(proc) {
                continue;
            }
            let holds = proc.evaluate_start_pass();
            // The gate read can block, so check again before acting on its result.
            if stop_requested(shutdown, interruptible).await {
                return None;
            }
            // Without `interruptible` the shutdown future is not polled, so the stop flag is the
            // only signal. A stop during the read leaves `holds` nonempty, and that is not a closed
            // gate, so nothing is recorded or spawned.
            if crate::stop::is_requested() {
                debug!("[{}] stop requested, not spawning", proc.name());
            } else if holds.is_empty() {
                if let Err(e) = self.spawn_process(proc, exit_tx) {
                    if crate::stop::is_stop_refusal(&e) {
                        debug!("[{}] spawn refused during shutdown: {e:#}", proc.name());
                    } else {
                        warn!("{e:#}");
                    }
                }
                // A spawn can block on a stdio or env file, so check once more.
                if stop_requested(shutdown, interruptible).await {
                    return None;
                }
            } else {
                proc.record_start_hold(holds, &[]);
            }
            decided.insert(idx);
        }
        Some(decided)
    }

    /// Start pass for create and reload, which does not end on a stop but skips spawning once one is
    /// requested.
    async fn run_start_pass_uninterrupted(
        &self,
        procs: &mut [ManagedProcess],
        order: &[usize],
        exit_tx: &mpsc::Sender<ExitEvent>,
        selected: impl Fn(&ManagedProcess) -> bool,
    ) -> HashSet<usize> {
        let mut never = std::pin::pin!(std::future::pending::<()>());
        self.run_start_pass(procs, order, exit_tx, selected, &mut never, false)
            .await
            .expect("a pending future never requests a stop")
    }
}

/// Polls `shutdown` once without waiting. With `honor_flag`, a recorded stop also counts.
/// Create and reload pass `false`.
async fn stop_requested<F: Future<Output = ()>>(
    shutdown: &mut Pin<&mut F>,
    honor_flag: bool,
) -> bool {
    if honor_flag && let Some(name) = crate::stop::recorded_stop() {
        // The main thread may see the stop before the watcher logs it, so log it here too.
        crate::stop::log_received(name);
        return true;
    }
    tokio::select! {
        biased;
        _ = shutdown.as_mut() => true,
        _ = std::future::ready(()) => false,
    }
}

fn exit_code_of(status: &std::process::ExitStatus) -> i32 {
    status
        .code()
        .or_else(|| platform::last_signal(status).map(|sig| 128 + sig))
        .unwrap_or(1)
}

const SPAWN_FAILURE_EXIT_CODE: i32 = 1;

pub fn looks_like_uuid_prefix(s: &str) -> bool {
    s.len() >= 8 && s.chars().all(|c| c.is_ascii_hexdigit() || c == '-')
}

fn ambiguous_uuid_prefix(prefix: &str, matches: usize) -> Status {
    Status::invalid_argument(format!(
        "UUID prefix '{prefix}' is ambiguous ({matches} matches)"
    ))
}

/// Indices into the valid and invalid halves for a unique UUID prefix match.
type UuidCatalogIndices = (Option<usize>, Option<usize>);
type UuidCatalogPrefixResolve = Option<Result<UuidCatalogIndices, Status>>;

fn resolve_uuid_prefix_across_catalog(
    procs: &[ManagedProcess],
    invalid: &[InvalidProcess],
    prefix: &str,
) -> UuidCatalogPrefixResolve {
    let proc_matches: Vec<usize> = procs
        .iter()
        .enumerate()
        .filter(|(_, p)| p.uuid().starts_with(prefix))
        .map(|(i, _)| i)
        .collect();
    let inv_matches: Vec<usize> = invalid
        .iter()
        .enumerate()
        .filter(|(_, p)| p.uuid.starts_with(prefix))
        .map(|(i, _)| i)
        .collect();
    let total = proc_matches.len() + inv_matches.len();
    match total {
        0 => None,
        1 => Some(Ok((
            proc_matches.first().copied(),
            inv_matches.first().copied(),
        ))),
        _ => Some(Err(ambiguous_uuid_prefix(prefix, total))),
    }
}

pub(crate) fn find_invalid<'a>(
    invalid: &'a [InvalidProcess],
    procs: &[ManagedProcess],
    name_or_uuid: &str,
) -> Result<Option<&'a InvalidProcess>, Status> {
    if looks_like_uuid_prefix(name_or_uuid) {
        match resolve_uuid_prefix_across_catalog(procs, invalid, name_or_uuid) {
            Some(Ok((_, Some(i)))) => return Ok(Some(&invalid[i])),
            Some(Ok((_, None))) => return Ok(None),
            Some(Err(status)) => return Err(status),
            None => {}
        }
    }
    Ok(invalid.iter().find(|p| p.name == name_or_uuid))
}

fn resolve_index(
    procs: &[ManagedProcess],
    invalid: &[InvalidProcess],
    name_or_uuid: &str,
) -> Result<usize, Status> {
    if looks_like_uuid_prefix(name_or_uuid) {
        match resolve_uuid_prefix_across_catalog(procs, invalid, name_or_uuid) {
            Some(Ok((Some(i), None))) => return Ok(i),
            Some(Ok((None, Some(_)))) => {
                return Err(Status::not_found(format!(
                    "process '{name_or_uuid}' not found"
                )));
            }
            Some(Err(status)) => return Err(status),
            None => {}
            Some(Ok(_)) => return Err(ambiguous_uuid_prefix(name_or_uuid, 2)),
        }
    }
    procs
        .iter()
        .position(|p| p.name() == name_or_uuid)
        .ok_or_else(|| Status::not_found(format!("process '{name_or_uuid}' not found")))
}

/// After a start pass, never-spawned rows that were declined (or excluded for
/// a dependency cycle) rest in `Skipped` with every applying reason label.
///
/// `decided` names the rows this pass just ruled on. Their labels come from the
/// evaluation that made the decision and are left untouched, so a hold that
/// opens right after cannot erase the reason the row was skipped for.
///
/// Every other held row has its labels rebuilt, including cleared, so a
/// runtime-only process whose hold later opens cannot keep a stale reason after
/// reload excludes it from the candidate set. Terminal rows stranded by a
/// closed condition keep their state, but labels are rebuilt the same way.
fn finalize_start_holds(procs: &mut [ManagedProcess], order: &[usize], decided: &HashSet<usize>) {
    let in_order: HashSet<usize> = order.iter().copied().collect();
    for (idx, proc) in procs.iter_mut().enumerate() {
        if decided.contains(&idx) {
            continue;
        }
        // Shutdown must not start more gate reads. Rows keep the labels they have.
        if crate::stop::is_requested() {
            return;
        }
        let cycle = !in_order.contains(&idx);
        let extra: &[&str] = if cycle {
            &[ManagedProcess::SKIP_REASON_ORDERING]
        } else {
            &[]
        };
        match proc.state() {
            ProcessState::Created => {
                proc.apply_start_hold(extra);
            }
            ProcessState::Skipped => {
                proc.apply_start_hold(extra);
            }
            ProcessState::Exited
            | ProcessState::Crashed
            | ProcessState::Failed
            | ProcessState::Stopped => {
                if proc.restart_blocked_by_conditions() {
                    proc.apply_start_hold(extra);
                }
            }
            _ => {}
        }
    }
}

/// Build `ProcessDefinition`s from the live processes Vec and resolve their
/// dependency order. Because the definitions are built in the same index order
/// as the Vec, the returned indices can be used directly for indexing into it.
fn recompute_startup_order(procs: &[ManagedProcess]) -> ordering::ResolvedOrder {
    let defs: Vec<ProcessDefinition> = procs
        .iter()
        .map(|p| ProcessDefinition {
            name: p.name().to_string(),
            config: p.config().clone(),
        })
        .collect();
    let result = ordering::resolve_order(&defs);
    if !result.skipped.is_empty() {
        warn!(
            "dependency cycle detected, skipping processes: {}",
            result.skipped.join(", ")
        );
    }
    let names: Vec<&str> = result.order.iter().map(|&i| procs[i].name()).collect();
    debug!("startup order: {}", names.join(" -> "));
    result
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::{
        InvalidConfigEntry, LoadedCatalog, MutableConfigLoader, ProcessConfig, StaticConfigLoader,
    };
    use crate::process::ExitEvent;
    use crate::test_helpers;
    use crate::uuid_gen::{SequentialUuidGenerator, V4UuidGenerator};

    fn loader(defs: Vec<ProcessDefinition>) -> Arc<dyn ConfigLoader> {
        Arc::new(StaticConfigLoader::new(defs))
    }

    fn uuid_gen() -> Arc<dyn UuidGenerator> {
        Arc::new(V4UuidGenerator)
    }

    fn sleep_def(name: &str) -> ProcessDefinition {
        sleep_def_secs(name, test_helpers::TEST_SLEEP_SECS)
    }

    fn sleep_def_secs(name: &str, secs: u32) -> ProcessDefinition {
        ProcessDefinition {
            name: name.to_string(),
            config: test_helpers::sleep_test_config(secs),
        }
    }

    fn true_def(name: &str) -> ProcessDefinition {
        let (cmd, args) = test_helpers::true_cmd();
        ProcessDefinition {
            name: name.to_string(),
            config: test_helpers::make_config(cmd, args),
        }
    }

    #[test]
    fn test_resolve_index_ambiguous_uuid_prefix() {
        let mk = |name: &str, uuid: &str| {
            ManagedProcess::new_config(
                name.to_string(),
                uuid.to_string(),
                test_helpers::make_config("true", vec![]),
            )
        };
        let procs = vec![
            mk("svc-a", "aabbccdd-1111-0000-0000-000000000000"),
            mk("svc-b", "aabbccdd-2222-0000-0000-000000000000"),
        ];

        let err = resolve_index(&procs, &[], "aabbccdd").unwrap_err();
        assert_eq!(err.code(), tonic::Code::InvalidArgument);
        assert!(
            err.message().contains("ambiguous"),
            "error should mention ambiguity: {}",
            err.message()
        );
        assert_eq!(resolve_index(&procs, &[], "aabbccdd-1").unwrap(), 0);
        assert_eq!(resolve_index(&procs, &[], "aabbccdd-2").unwrap(), 1);
    }

    #[test]
    fn test_uuid_prefix_ambiguous_across_valid_and_invalid() {
        let proc = ManagedProcess::new_config(
            "svc-a".to_string(),
            "aabbccdd-1111-0000-0000-000000000000".to_string(),
            test_helpers::make_config("true", vec![]),
        );
        let inv = InvalidProcess {
            uuid: "aabbccdd-2222-0000-0000-000000000000".to_string(),
            name: "svc-b".to_string(),
            path: PathBuf::from("/tmp/svc-b.yaml"),
            error: "parse failed".to_string(),
        };
        let procs = vec![proc];
        let invalid = vec![inv];

        let err = find_invalid(&invalid, &procs, "aabbccdd").unwrap_err();
        assert_eq!(err.code(), tonic::Code::InvalidArgument);
        assert!(
            err.message().contains("ambiguous"),
            "shared prefix across catalog sides must be ambiguous: {}",
            err.message()
        );
        assert!(
            err.message().contains("2 matches"),
            "error should count both sides: {}",
            err.message()
        );

        let err = resolve_index(&procs, &invalid, "aabbccdd").unwrap_err();
        assert_eq!(err.code(), tonic::Code::InvalidArgument);

        assert_eq!(
            find_invalid(&invalid, &procs, "aabbccdd-2")
                .unwrap()
                .map(|e| e.name.as_str()),
            Some("svc-b")
        );
        assert_eq!(resolve_index(&procs, &invalid, "aabbccdd-1").unwrap(), 0);
    }

    /// A child that ignores the graceful stop, so the stop runs for the whole
    /// `stop_timeout` rather than returning at once. It creates `ready` once it
    /// is safe to signal.
    #[cfg(unix)]
    fn ignores_stop_def(
        name: &str,
        stop_timeout_secs: u64,
        ready: &std::path::Path,
    ) -> ProcessDefinition {
        let (cmd, args) = test_helpers::trap_term_sleep_ready(ready);
        let mut config = test_helpers::make_config(cmd, args);
        config.stop_timeout = Some(stop_timeout_secs);
        ProcessDefinition {
            name: name.to_string(),
            config,
        }
    }

    /// `list`, `describe`, `status`, and `config` read the process table
    /// directly rather than through the command channel, so a stop that holds
    /// the write lock while it waits takes all of them down with it: the daemon
    /// is alive and answers nothing (AGENTRUN-1507).
    ///
    /// Unix-only for want of a portable child, not because the lock scope is
    /// platform-specific: `handle_stop` is the same code everywhere. The test
    /// needs one that provably ignores its graceful stop, so the stop outlasts
    /// the reads taken around it.
    #[cfg(unix)]
    #[tokio::test]
    async fn test_stop_leaves_reads_answerable() -> anyhow::Result<()> {
        use std::time::{Duration, Instant};

        let dir = tempfile::tempdir()?;
        let ready = dir.path().join("ready");
        let mgr = ProcessManager::new(
            loader(vec![ignores_stop_def("svc", 60, &ready)]),
            uuid_gen(),
        );
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.handle_start("svc", &exit_tx).await?;
        let pid = mgr.processes().await[0].pid().expect("spawned pid");
        test_helpers::wait_for_file(&ready, Duration::from_secs(10)).await;

        let stopping = tokio::spawn({
            let mgr = mgr.clone();
            async move { mgr.handle_stop("svc").await }
        });

        // Reads before the stop takes the lock still see Running, so poll for
        // the state the stop sets. Each read is bounded on its own: under the
        // old lock scope the first read after the stop started would hang for
        // the whole 60s timeout.
        let started = Instant::now();
        loop {
            let read = tokio::time::timeout(Duration::from_secs(5), mgr.processes()).await;
            let procs =
                read.map_err(|_| anyhow::anyhow!("a read queued behind an in-flight stop"))?;
            if procs[0].state() == ProcessState::Stopping {
                break;
            }
            assert!(
                started.elapsed() < Duration::from_secs(10),
                "a read taken mid-stop should report Stopping, got {}",
                procs[0].state()
            );
            drop(procs);
            tokio::time::sleep(Duration::from_millis(10)).await;
        }

        stopping.abort();
        test_helpers::cleanup_process(pid);
        Ok(())
    }

    /// Resolves on its `n`th poll, so a start pass stops at its `n`th stop check.
    fn resolves_on_poll(n: usize) -> impl Future<Output = ()> {
        let mut polls = 0;
        std::future::poll_fn(move |_cx| {
            polls += 1;
            if polls >= n {
                std::task::Poll::Ready(())
            } else {
                std::task::Poll::Pending
            }
        })
    }

    #[tokio::test]
    async fn test_start_until_checks_stop_before_gate_and_after_spawn() -> anyhow::Result<()> {
        // One process has three checks: before it, after its gate read, after its spawn.
        for (poll, spawned) in [(1, false), (2, false), (3, true)] {
            let mgr = ProcessManager::new(loader(vec![sleep_def("svc")]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let mut shutdown = std::pin::pin!(resolves_on_poll(poll));

            let stopped = mgr.start_until(&exit_tx, &mut shutdown).await;
            let procs = mgr.processes().await;
            let running = procs[0].is_running();
            if let Some(pid) = procs[0].pid() {
                test_helpers::cleanup_process(pid);
            }
            assert!(stopped, "poll {poll}: start_until should report the stop");
            assert_eq!(running, spawned, "poll {poll}: wrong spawn state");
        }
        Ok(())
    }

    #[tokio::test]
    async fn test_complete_restart_skips_already_running() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![sleep_def("svc")]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        mgr.handle_start("svc", &exit_tx).await?;
        {
            let procs = mgr.processes().await;
            assert!(procs[0].is_running());
        }

        // No restart timer was queued, so no generation is live and the call is a no-op.
        mgr.complete_restart("svc", 0, &exit_tx).await;

        let procs = mgr.processes().await;
        assert_eq!(procs.len(), 1);
        assert!(procs[0].is_running());

        test_helpers::cleanup_process(procs[0].pid().unwrap());
        Ok(())
    }

    fn restarting_def(name: &str) -> ProcessDefinition {
        let mut def = sleep_def(name);
        def.config.restart = config::RestartPolicy::Always;
        def.config.restart_sec = Some(0.0);
        def
    }

    #[tokio::test]
    async fn test_stop_during_restart_backoff_cancels_the_restart() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![restarting_def("svc")]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        let mut first = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;

        let stopped = mgr
            .handle_stop("svc")
            .await
            .expect("a stop during the restart backoff must be accepted");
        assert_eq!(stopped.state, ProcessState::Failed);
        let err = mgr
            .handle_stop("svc")
            .await
            .expect_err("the second stop has no restart left to cancel");
        assert_eq!(err.code(), tonic::Code::FailedPrecondition);

        let (name, generation) = next_restart(&mut first).await;
        assert_eq!(name, "svc");
        mgr.complete_restart(&name, generation, &exit_tx).await;
        assert!(
            !mgr.processes().await[0].is_running(),
            "the cancelled restart must not respawn the process"
        );
        assert_eq!(mgr.processes().await[0].state(), ProcessState::Failed);

        // An operator start is a spawn, which ends the cancellation. A later crash must be
        // restarted normally, so the earlier cancel cannot swallow it.
        mgr.handle_start("svc", &exit_tx).await?;
        assert!(mgr.processes().await[0].is_running());
        let mut second = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;
        let (name, generation) = next_restart(&mut second).await;
        assert_eq!(name, "svc");
        mgr.complete_restart(&name, generation, &exit_tx).await;
        assert!(
            mgr.processes().await[0].is_running(),
            "a crash after the cancelled restart must be restarted"
        );
        cleanup_first_process(&mgr).await;
        Ok(())
    }

    /// Only the newest restart timer is live: one queued before a manual start is stale, and a
    /// stop cancels the newest one without letting an older timer consume the cancellation.
    #[tokio::test]
    async fn test_only_the_newest_restart_timer_is_live() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![restarting_def("svc")]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        let mut first = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;
        mgr.handle_start("svc", &exit_tx).await?;
        let mut second = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;

        let (name, generation) = next_restart(&mut first).await;
        mgr.complete_restart(&name, generation, &exit_tx).await;
        assert!(
            !mgr.processes().await[0].is_running(),
            "the timer queued before the start must be stale"
        );
        let (name, generation) = next_restart(&mut second).await;
        mgr.complete_restart(&name, generation, &exit_tx).await;
        assert!(
            mgr.processes().await[0].is_running(),
            "the newer restart fires on its own timer"
        );

        let mut third = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;
        mgr.handle_start("svc", &exit_tx).await?;
        let mut fourth = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;
        mgr.handle_stop("svc")
            .await
            .expect("a stop during the restart backoff must be accepted");
        for (label, timer) in [("stale", &mut third), ("cancelled", &mut fourth)] {
            let (name, generation) = next_restart(timer).await;
            mgr.complete_restart(&name, generation, &exit_tx).await;
            assert!(
                !mgr.processes().await[0].is_running(),
                "the {label} restart must not respawn the process after a stop"
            );
        }
        Ok(())
    }

    /// A stop of the running process after a manual start leaves the earlier timer stale.
    #[tokio::test]
    async fn test_stop_of_running_process_makes_earlier_timer_stale() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![restarting_def("svc")]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        let mut first = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;
        mgr.handle_start("svc", &exit_tx).await?;
        assert!(mgr.processes().await[0].is_running());
        mgr.handle_stop("svc").await?;

        let (name, generation) = next_restart(&mut first).await;
        mgr.complete_restart(&name, generation, &exit_tx).await;
        assert!(
            !mgr.processes().await[0].is_running(),
            "the timer from before the start must not respawn after the stop"
        );
        Ok(())
    }

    /// A process removed by a reload and added back under the same name must not be respawned
    /// by the timer its predecessor queued. Generations come from a process-wide counter, so no
    /// timer of the removed process can match a restart the re-added one queues.
    #[tokio::test]
    async fn test_removed_then_readded_process_ignores_its_predecessors_timer() -> anyhow::Result<()>
    {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![restarting_def("svc")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        let mut old_timer = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;

        // Removed while it is backing off, then added back under the same name.
        config_loader.set(vec![]);
        mgr.handle_reload_config(&exit_tx).await?;
        assert!(mgr.processes().await.is_empty());
        config_loader.set(vec![restarting_def("svc")]);
        mgr.handle_reload_config(&exit_tx).await?;
        assert!(mgr.processes().await[0].is_running());

        // The re-added process crashes too, so it queues a timer of its own.
        let mut new_timer = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;

        let (name, generation) = next_restart(&mut old_timer).await;
        mgr.complete_restart(&name, generation, &exit_tx).await;
        assert!(
            !mgr.processes().await[0].is_running(),
            "the timer of the removed process must not respawn the re-added one"
        );

        let (name, generation) = next_restart(&mut new_timer).await;
        mgr.complete_restart(&name, generation, &exit_tx).await;
        assert!(
            mgr.processes().await[0].is_running(),
            "the re-added process must restart on its own timer"
        );
        cleanup_first_process(&mgr).await;
        Ok(())
    }

    /// Reloads `svc` while it backs off from a failed exit, then fires the restart queued before
    /// the reload. Returns whether that restart respawned the process.
    async fn restart_after_reload_to(def: ProcessDefinition) -> anyhow::Result<bool> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![restarting_def("svc")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        let mut timer = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;

        config_loader.set(vec![def]);
        mgr.handle_reload_config(&exit_tx).await?;
        assert!(!mgr.processes().await[0].is_running());

        let (name, generation) = next_restart(&mut timer).await;
        mgr.complete_restart(&name, generation, &exit_tx).await;
        let respawned = mgr.processes().await[0].is_running();
        if respawned {
            cleanup_first_process(&mgr).await;
        }
        Ok(respawned)
    }

    #[tokio::test]
    async fn a_reload_to_restart_never_keeps_the_queued_restart_from_respawning()
    -> anyhow::Result<()> {
        let mut never = restarting_def("svc");
        never.config.restart = config::RestartPolicy::Never;
        let logs = test_helpers::capture_logs();
        assert!(
            !restart_after_reload_to(never).await?,
            "a restart queued before the reload must follow the new `restart: never`"
        );
        let skips: Vec<String> = logs
            .at(log::Level::Info)
            .into_iter()
            .filter(|message| message.contains("restart policy no longer restarts this exit"))
            .collect();
        assert_eq!(skips.len(), 1, "the skip must be logged at info: {skips:?}");
        Ok(())
    }

    #[tokio::test]
    async fn a_reload_that_keeps_the_restart_policy_keeps_the_queued_restart() -> anyhow::Result<()>
    {
        let mut changed = restarting_def("svc");
        changed
            .config
            .env
            .insert("RELOADED".to_string(), "1".to_string());
        assert!(
            restart_after_reload_to(changed).await?,
            "a reload that still restarts the exit must not drop the queued restart"
        );
        Ok(())
    }

    /// A failed manual start during a restart backoff keeps the queued restart, so it still
    /// brings the process back. A stop after the failed start cancels that restart.
    #[cfg(unix)]
    #[tokio::test]
    async fn test_failed_manual_start_keeps_the_queued_restart_until_a_stop() -> anyhow::Result<()>
    {
        for stop_after_failed_start in [false, true] {
            let dir = tempfile::tempdir()?;
            let script = dir.path().join("svc.sh");
            config_gate::write_late_binary(&script);
            let mut def = restarting_def("svc");
            def.config.command = script.display().to_string();
            def.config.args = vec![];
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            mgr.start(&exit_tx).await;
            let mut restart_rx = exit_with(&mgr, "svc", test_helpers::exit_status(1)).await;

            // The binary is gone, so the operator's start cannot spawn.
            std::fs::remove_file(&script)?;
            assert!(mgr.handle_start("svc", &exit_tx).await.is_err());
            assert_eq!(mgr.processes().await[0].state(), ProcessState::Failed);
            if stop_after_failed_start {
                mgr.handle_stop("svc")
                    .await
                    .expect("the stop cancels the restart that is still queued");
            }

            // The binary is back before the queued restart fires.
            config_gate::write_late_binary(&script);
            let (name, generation) = next_restart(&mut restart_rx).await;
            mgr.complete_restart(&name, generation, &exit_tx).await;
            assert_eq!(
                mgr.processes().await[0].is_running(),
                !stop_after_failed_start,
                "the restart queued before the failed start fires unless a stop cancelled it"
            );
            if !stop_after_failed_start {
                cleanup_first_process(&mgr).await;
            }
        }
        Ok(())
    }

    /// The queued restart is checked against the exit that queued it, not against the `Failed`
    /// state a failed manual start leaves behind.
    #[cfg(unix)]
    #[tokio::test]
    async fn test_failed_manual_start_keeps_an_on_success_restart() -> anyhow::Result<()> {
        let dir = tempfile::tempdir()?;
        let script = dir.path().join("svc.sh");
        config_gate::write_late_binary(&script);
        let mut def = restarting_def("svc");
        def.config.restart = config::RestartPolicy::OnSuccess;
        def.config.command = script.display().to_string();
        def.config.args = vec![];
        let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        let mut restart_rx = exit_with(&mgr, "svc", test_helpers::exit_status(0)).await;

        std::fs::remove_file(&script)?;
        assert!(mgr.handle_start("svc", &exit_tx).await.is_err());
        assert_eq!(mgr.processes().await[0].state(), ProcessState::Failed);

        config_gate::write_late_binary(&script);
        let (name, generation) = next_restart(&mut restart_rx).await;
        mgr.complete_restart(&name, generation, &exit_tx).await;
        assert!(
            mgr.processes().await[0].is_running(),
            "the restart queued by a clean exit must fire after a failed manual start"
        );
        cleanup_first_process(&mgr).await;
        Ok(())
    }

    fn critical_def(name: &str) -> ProcessDefinition {
        let mut def = sleep_def(name);
        def.config.exit_with_supervisor = true;
        def.config.restart = config::RestartPolicy::Always;
        def.config.restart_sec = Some(0.0);
        def
    }

    fn critical_missing_binary_def(name: &str) -> ProcessDefinition {
        let mut def = ProcessDefinition {
            name: name.to_string(),
            config: test_helpers::make_config("/nonexistent/binary", vec![]),
        };
        def.config.exit_with_supervisor = true;
        def
    }

    async fn exit_with(
        mgr: &ProcessManager,
        name: &str,
        status: std::process::ExitStatus,
    ) -> mpsc::Receiver<(String, u64)> {
        let (restart_tx, restart_rx) = mpsc::channel::<(String, u64)>(8);
        let pid = mgr
            .processes()
            .await
            .iter()
            .find(|p| p.name() == name)
            .and_then(|p| p.pid())
            .expect("process should be running");
        test_helpers::cleanup_process(pid);
        mgr.handle_exit(
            ExitEvent {
                name: name.to_string(),
                pid,
                status,
            },
            &restart_tx,
        )
        .await;
        restart_rx
    }

    async fn next_restart(restart_rx: &mut mpsc::Receiver<(String, u64)>) -> (String, u64) {
        restart_rx
            .recv()
            .await
            .expect("a restart timer should have been queued")
    }

    async fn assert_nothing_queued(restart_rx: &mut mpsc::Receiver<(String, u64)>) {
        tokio::time::sleep(std::time::Duration::from_millis(200)).await;
        assert!(
            restart_rx.try_recv().is_err(),
            "no restart should have been queued"
        );
    }

    #[tokio::test]
    async fn test_critical_exit_requests_supervisor_exit_with_child_code() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![critical_def("crit")]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        assert_eq!(mgr.supervisor_exit_code(), None);

        let mut restart_rx = exit_with(&mgr, "crit", test_helpers::exit_status(7)).await;

        assert_eq!(mgr.supervisor_exit_code(), Some(7));
        assert_eq!(mgr.processes().await[0].state(), ProcessState::Failed);
        assert_nothing_queued(&mut restart_rx).await;
        Ok(())
    }

    #[tokio::test]
    async fn test_critical_clean_exit_propagates_zero() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![critical_def("crit")]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;

        let mut restart_rx = exit_with(&mgr, "crit", test_helpers::exit_status(0)).await;

        assert_eq!(mgr.supervisor_exit_code(), Some(0));
        assert_eq!(mgr.processes().await[0].state(), ProcessState::Exited);
        assert_nothing_queued(&mut restart_rx).await;
        Ok(())
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn test_critical_signal_death_exits_128_plus_signal() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![critical_def("crit")]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;

        exit_with(&mgr, "crit", test_helpers::signal_exit_status(9)).await;

        assert_eq!(mgr.supervisor_exit_code(), Some(128 + 9));
        assert_eq!(mgr.processes().await[0].state(), ProcessState::Crashed);
        Ok(())
    }

    #[tokio::test]
    async fn test_non_critical_exit_does_not_request_supervisor_exit() -> anyhow::Result<()> {
        let mut def = sleep_def("aux");
        def.config.restart = config::RestartPolicy::Always;
        def.config.restart_sec = Some(0.0);
        let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;

        let mut restart_rx = exit_with(&mgr, "aux", test_helpers::exit_status(1)).await;

        assert_eq!(mgr.supervisor_exit_code(), None);
        assert_eq!(
            restart_rx.recv().await.map(|(name, _)| name).as_deref(),
            Some("aux"),
            "the restart policy still applies to a non-critical process"
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_critical_exit_during_shutdown_is_ignored() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![critical_def("crit")]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        mgr.shutting_down.store(true, Ordering::SeqCst);

        let mut restart_rx = exit_with(&mgr, "crit", test_helpers::exit_status(3)).await;

        assert_eq!(
            mgr.supervisor_exit_code(),
            None,
            "the daemon's own shutdown must not fire the critical logic"
        );
        assert_nothing_queued(&mut restart_rx).await;
        Ok(())
    }

    #[tokio::test]
    async fn test_first_supervisor_exit_request_wins() {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        mgr.request_supervisor_exit("a", 5);
        mgr.request_supervisor_exit("b", 9);
        assert_eq!(mgr.supervisor_exit_code(), Some(5));
    }

    #[tokio::test]
    async fn test_stop_of_critical_requests_supervisor_exit() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(
            loader(vec![critical_def("crit"), sleep_def("aux")]),
            uuid_gen(),
        );
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;

        mgr.handle_stop("aux").await?;
        assert_eq!(
            mgr.supervisor_exit_code(),
            None,
            "stopping a non-critical process leaves the supervisor alone"
        );

        let result = mgr.handle_stop("crit").await?;
        assert_eq!(result.state, ProcessState::Stopped);
        assert_eq!(mgr.supervisor_exit_code(), Some(0));
        Ok(())
    }

    struct FlakyCatalog {
        inner: Arc<MutableConfigLoader>,
        fail: std::sync::atomic::AtomicBool,
    }

    impl ConfigLoader for FlakyCatalog {
        fn load(&self) -> LoadedCatalog {
            self.inner.load()
        }
        fn try_load(&self) -> anyhow::Result<LoadedCatalog> {
            if self.fail.load(std::sync::atomic::Ordering::SeqCst) {
                anyhow::bail!("catalog read stalled");
            }
            Ok(self.inner.load())
        }
        fn source(&self) -> &str {
            self.inner.source()
        }
        fn location(&self) -> String {
            self.inner.location()
        }
    }

    /// A loader whose reload read fails, as an unreadable config directory does.
    struct RefusedReloads(StaticConfigLoader);

    impl ConfigLoader for RefusedReloads {
        fn load(&self) -> LoadedCatalog {
            self.0.load()
        }

        fn try_load(&self) -> anyhow::Result<LoadedCatalog> {
            Err(anyhow::anyhow!("config directory unreadable"))
        }

        fn source(&self) -> &str {
            "refused"
        }

        fn location(&self) -> String {
            "refused".to_string()
        }
    }

    #[tokio::test]
    async fn a_refused_reload_keeps_the_running_catalog() {
        let catalog = LoadedCatalog {
            processes: vec![sleep_def("svc-a")],
            invalid: vec![InvalidConfigEntry {
                name: "broken".to_string(),
                path: PathBuf::from("/tmp/broken.yaml"),
                error: "bad yaml".to_string(),
            }],
        };
        let loader = Arc::new(RefusedReloads(StaticConfigLoader::with_catalog(catalog)));
        let mgr = ProcessManager::new(loader, uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;

        let (pid_before, uuid_before) = {
            let processes = mgr.processes().await;
            (
                processes[0].pid().expect("running process has a pid"),
                processes[0].uuid().to_owned(),
            )
        };
        let invalid_uuid_before = mgr.invalid_configs().await[0].uuid.clone();

        let status = mgr
            .handle_reload_config(&exit_tx)
            .await
            .err()
            .expect("a refused reload must fail");

        assert_eq!(status.code(), tonic::Code::Unavailable);
        assert!(
            status.message().contains("config reload refused"),
            "{}",
            status.message()
        );
        let processes = mgr.processes().await;
        assert_eq!(processes.len(), 1, "the catalog must be kept");
        assert_eq!(processes[0].state(), ProcessState::Running);
        assert_eq!(processes[0].pid(), Some(pid_before));
        assert_eq!(processes[0].uuid(), uuid_before);
        drop(processes);
        let invalid = mgr.invalid_configs().await;
        assert_eq!(invalid.len(), 1, "invalid entries must be kept");
        assert_eq!(invalid[0].name, "broken");
        assert_eq!(invalid[0].uuid, invalid_uuid_before);
        drop(invalid);
        cleanup_first_process(&mgr).await;
    }

    #[tokio::test]
    async fn a_stop_before_a_reload_commit_keeps_the_running_catalog() {
        let loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        // The reload would remove `svc-a` if it were committed, so the catalog check below fails
        // without the commit check.
        loader.set(vec![]);

        // The loader reads fine, so only the check right before the commit can refuse the reload.
        let stop = crate::stop::testing::force_stop();
        let status = mgr
            .handle_reload_config(&exit_tx)
            .await
            .err()
            .expect("a stop before the commit must refuse the reload");
        drop(stop);

        assert_shutting_down(&status);
        let processes = mgr.processes().await;
        assert_eq!(processes.len(), 1, "the catalog must be kept");
        assert_eq!(processes[0].state(), ProcessState::Running);
        drop(processes);
        cleanup_first_process(&mgr).await;
    }

    /// A reload ended by shutdown is not a refusal, so the client must not report it as one.
    fn assert_shutting_down(status: &Status) {
        assert_eq!(status.code(), tonic::Code::Unavailable);
        assert_eq!(status.message(), "daemon is shutting down");
        assert!(
            !status
                .metadata()
                .contains_key(dd_procmgr_client::RELOAD_REFUSED_METADATA_KEY),
            "a reload ended by shutdown must not be marked as refused"
        );
    }

    #[tokio::test]
    async fn a_read_failing_during_shutdown_is_not_a_refused_reload() {
        let inner = Arc::new(MutableConfigLoader::new(vec![sleep_def("keep")]));
        let loader = Arc::new(FlakyCatalog {
            inner: inner.clone(),
            fail: std::sync::atomic::AtomicBool::new(false),
        });
        let mgr = ProcessManager::new(loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;

        inner.set(vec![]);
        loader.fail.store(true, std::sync::atomic::Ordering::SeqCst);
        let stop = crate::stop::testing::force_stop();
        let status = mgr
            .handle_reload_config(&exit_tx)
            .await
            .err()
            .expect("a failed read must not apply the reload");
        drop(stop);

        assert_shutting_down(&status);
        let processes = mgr.processes().await;
        assert_eq!(processes.len(), 1, "the current set must be kept");
        assert!(processes[0].is_running());
        drop(processes);
        cleanup_first_process(&mgr).await;
    }

    #[tokio::test]
    async fn a_stop_that_refuses_a_critical_spawn_is_not_a_start_failure() {
        let loader = Arc::new(StaticConfigLoader::new(vec![critical_def("crit")]));
        let mgr = ProcessManager::new(loader, uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        // The manager's own check passes, so the stop is seen inside the spawn, by the request's
        // check.
        let _stop = crate::stop::testing::stop_after(1);
        let mut procs = mgr.processes.write().await;
        let err = mgr
            .spawn_process(&mut procs[0], &exit_tx)
            .expect_err("a stop during setup must refuse the spawn");
        drop(procs);

        assert!(
            crate::stop::io_kinds(&err).any(|k| k == std::io::ErrorKind::Interrupted),
            "{err:#}"
        );
        assert_eq!(
            mgr.supervisor_exit_code(),
            None,
            "a refused spawn must not end the supervisor"
        );
    }

    #[tokio::test]
    async fn a_stop_refuses_manual_start_with_unavailable() {
        let loader = Arc::new(StaticConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(loader, uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        let stop = crate::stop::testing::force_stop();
        let status = mgr
            .handle_start("svc-a", &exit_tx)
            .await
            .expect_err("a stop must refuse a manual start");
        drop(stop);

        assert_eq!(status.code(), tonic::Code::Unavailable);
        assert!(
            status.message().contains("stop requested"),
            "{}",
            status.message()
        );
    }

    #[tokio::test]
    async fn test_reload_with_a_stalled_catalog_keeps_the_current_set() -> anyhow::Result<()> {
        let inner = Arc::new(MutableConfigLoader::new(vec![sleep_def("keep")]));
        let loader = Arc::new(FlakyCatalog {
            inner: inner.clone(),
            fail: std::sync::atomic::AtomicBool::new(false),
        });
        let mgr = ProcessManager::new(loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;

        inner.set(vec![]);
        loader.fail.store(true, std::sync::atomic::Ordering::SeqCst);
        let err = mgr
            .handle_reload_config(&exit_tx)
            .await
            .err()
            .expect("a stalled read must refuse the reload");
        assert_eq!(err.code(), tonic::Code::Unavailable);
        assert!(
            err.metadata()
                .contains_key(dd_procmgr_client::RELOAD_REFUSED_METADATA_KEY),
            "a refusal must be marked, to tell it from a transport failure"
        );
        let procs = mgr.processes().await;
        assert_eq!(procs.len(), 1, "the current set must be kept");
        assert!(
            procs[0].is_running(),
            "the kept process must still be running"
        );
        // The reload and shutdown below take the write lock.
        drop(procs);

        // Once the catalog reads again, the reload applies it.
        loader
            .fail
            .store(false, std::sync::atomic::Ordering::SeqCst);
        let result = mgr
            .handle_reload_config(&exit_tx)
            .await
            .expect("the reload must apply once the read recovers");
        assert!(result.removed.contains(&"keep".to_string()));

        mgr.shutdown().await;
        Ok(())
    }

    #[tokio::test]
    async fn test_reload_replacing_critical_requests_supervisor_exit() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![critical_def("crit")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        let mut changed = critical_def("crit");
        changed.config.args = alt_sleep_args();
        config_loader.set(vec![changed]);

        let result = mgr.handle_reload_config(&exit_tx).await?;

        assert_eq!(result.modified, vec!["crit".to_string()]);
        assert_eq!(mgr.supervisor_exit_code(), Some(0));
        assert_eq!(
            mgr.processes().await[0].state(),
            ProcessState::Stopped,
            "the replacement must not be started on the way out"
        );
        Ok(())
    }

    /// A reload that removes a running process drops its group from the ledger once the stop has
    /// finished, not at the next launch or shutdown.
    #[cfg(unix)]
    #[tokio::test]
    async fn test_reload_removal_prunes_the_removed_group() -> anyhow::Result<()> {
        let _env = crate::config_gate::test_env_guard();

        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc")]));
        let mut mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        mgr.staging_cleanup = true;
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        let pid = mgr.processes().await[0].pid().expect("spawned pid");
        assert!(
            mgr.launched_groups.recorded().contains(&pid),
            "the launch should record the child's group"
        );

        config_loader.set(vec![]);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(result.removed.contains(&"svc".to_string()));
        assert!(
            !mgr.launched_groups.recorded().contains(&pid),
            "the reload should prune the removed child's group"
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_shutdown_after_reload_removes_critical() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![
            critical_def("crit"),
            sleep_def("sibling"),
        ]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;

        config_loader.set(vec![sleep_def("sibling")]);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(result.removed.contains(&"crit".to_string()));
        assert_eq!(mgr.supervisor_exit_code(), Some(0));

        mgr.shutdown().await;

        let procs = mgr.processes().await;
        assert!(procs.iter().all(|p| !p.is_running()));
        Ok(())
    }

    #[tokio::test]
    async fn test_reload_unchanged_critical_leaves_supervisor_running() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![critical_def("crit")]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;

        mgr.handle_reload_config(&exit_tx).await?;

        assert_eq!(mgr.supervisor_exit_code(), None);
        let procs = mgr.processes().await;
        assert!(procs[0].is_running());
        test_helpers::cleanup_process(procs[0].pid().unwrap());
        Ok(())
    }

    #[tokio::test]
    async fn test_critical_spawn_failure_requests_supervisor_exit() {
        let mgr = ProcessManager::new(
            loader(vec![critical_missing_binary_def("crit")]),
            uuid_gen(),
        );
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        mgr.start(&exit_tx).await;

        assert_eq!(mgr.supervisor_exit_code(), Some(SPAWN_FAILURE_EXIT_CODE));
    }

    #[tokio::test]
    async fn test_reload_adds_critical_spawn_failure_requests_supervisor_exit() -> anyhow::Result<()>
    {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("sibling")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        assert_eq!(mgr.supervisor_exit_code(), None);

        config_loader.set(vec![
            sleep_def("sibling"),
            critical_missing_binary_def("crit"),
        ]);
        mgr.handle_reload_config(&exit_tx).await?;

        assert_eq!(mgr.supervisor_exit_code(), Some(SPAWN_FAILURE_EXIT_CODE));
        let procs = mgr.processes().await;
        assert_eq!(
            procs.iter().find(|p| p.name() == "crit").map(|p| p.state()),
            Some(ProcessState::Failed)
        );
        if let Some(pid) = procs
            .iter()
            .find(|p| p.name() == "sibling")
            .and_then(|p| p.pid())
        {
            test_helpers::cleanup_process(pid);
        }
        Ok(())
    }

    #[tokio::test]
    async fn test_handle_start_critical_spawn_failure_requests_supervisor_exit() {
        let mut def = critical_missing_binary_def("crit");
        def.config.auto_start = false;
        let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        assert_eq!(mgr.supervisor_exit_code(), None);

        let err = mgr.handle_start("crit", &exit_tx).await.unwrap_err();
        assert_eq!(err.code(), tonic::Code::Internal);
        assert_eq!(mgr.supervisor_exit_code(), Some(SPAWN_FAILURE_EXIT_CODE));
    }

    #[tokio::test]
    async fn test_create_critical_spawn_failure_requests_supervisor_exit() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        let mut cfg = test_helpers::make_config("/nonexistent/binary", vec![]);
        cfg.exit_with_supervisor = true;

        mgr.handle_create("crit".to_string(), cfg, &exit_tx).await?;

        assert_eq!(mgr.supervisor_exit_code(), Some(SPAWN_FAILURE_EXIT_CODE));
        Ok(())
    }

    #[test]
    fn test_exit_code_of_plain_exit() {
        assert_eq!(exit_code_of(&test_helpers::exit_status(0)), 0);
        assert_eq!(exit_code_of(&test_helpers::exit_status(42)), 42);
    }

    async fn reload_modified_running_svc_a(
        mgr: &ProcessManager,
        config_loader: &MutableConfigLoader,
        exit_tx: &mpsc::Sender<ExitEvent>,
    ) -> anyhow::Result<ReloadResult> {
        mgr.handle_start("svc-a", exit_tx).await?;
        config_loader.set(vec![sleep_def_secs(
            "svc-a",
            test_helpers::ALT_TEST_SLEEP_SECS,
        )]);
        mgr.handle_reload_config(exit_tx).await.map_err(Into::into)
    }

    fn alt_sleep_args() -> Vec<String> {
        sleep_def_secs("_", test_helpers::ALT_TEST_SLEEP_SECS)
            .config
            .args
    }

    async fn cleanup_first_process(mgr: &ProcessManager) {
        let procs = mgr.processes().await;
        if let Some(pid) = procs.first().and_then(|p| p.pid()) {
            test_helpers::cleanup_process(pid);
        }
    }

    #[tokio::test]
    async fn test_reload_modified_01_result_contains_service() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        let result = reload_modified_running_svc_a(&mgr, &config_loader, &exit_tx).await?;

        assert!(
            result.modified.contains(&"svc-a".to_string()),
            "modified: {:?}",
            result.modified
        );
        assert!(result.added.is_empty(), "added: {:?}", result.added);
        assert!(result.removed.is_empty(), "removed: {:?}", result.removed);
        assert!(
            result.unchanged.is_empty(),
            "unchanged: {:?}",
            result.unchanged
        );

        cleanup_first_process(&mgr).await;
        Ok(())
    }

    #[tokio::test]
    async fn test_reload_modified_02_updates_stored_config() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        reload_modified_running_svc_a(&mgr, &config_loader, &exit_tx).await?;

        let procs = mgr.processes().await;
        assert_eq!(
            procs[0].config().args,
            alt_sleep_args(),
            "stored config args after reload"
        );

        cleanup_first_process(&mgr).await;
        Ok(())
    }

    #[tokio::test]
    async fn test_reload_modified_03_restarts_running_process() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        reload_modified_running_svc_a(&mgr, &config_loader, &exit_tx).await?;

        let procs = mgr.processes().await;
        assert!(
            procs[0].is_running(),
            "modified running process should be restarted (state={})",
            procs[0].state()
        );
        let pid = procs[0].pid().expect("restarted process should have a PID");
        test_helpers::cleanup_process(pid);
        Ok(())
    }

    #[tokio::test]
    async fn test_reload_modified_not_running_stays_stopped() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        // Don't start svc-a — leave it in Created state
        config_loader.set(vec![sleep_def_secs(
            "svc-a",
            test_helpers::ALT_TEST_SLEEP_SECS,
        )]);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(result.modified.contains(&"svc-a".to_string()));

        let procs = mgr.processes().await;
        let expected_args = sleep_def_secs("_", test_helpers::ALT_TEST_SLEEP_SECS)
            .config
            .args;
        assert_eq!(procs[0].config().args, expected_args);
        assert!(
            !procs[0].is_running(),
            "non-running modified process should not be started"
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_reload_unchanged_config_not_modified() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        // Reload with the exact same config
        config_loader.set(vec![sleep_def("svc-a")]);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(result.unchanged.contains(&"svc-a".to_string()));
        assert!(result.modified.is_empty());
        Ok(())
    }

    #[tokio::test]
    async fn test_invalid_config_is_catalogued_not_spawned() {
        let catalog = LoadedCatalog {
            processes: vec![],
            invalid: vec![InvalidConfigEntry {
                name: "broken".to_string(),
                path: PathBuf::from("/tmp/broken.yaml"),
                error: "parsing /tmp/broken.yaml: missing field `command`".to_string(),
            }],
        };
        let mgr = ProcessManager::new(
            Arc::new(StaticConfigLoader::with_catalog(catalog)),
            uuid_gen(),
        );
        assert!(mgr.processes().await.is_empty());
        let invalid = mgr.invalid_configs().await;
        assert_eq!(invalid.len(), 1);
        assert_eq!(invalid[0].name, "broken");
        assert!(!invalid[0].error.is_empty());
        assert!(!invalid[0].uuid.is_empty());
    }

    #[tokio::test]
    async fn test_start_and_stop_reject_invalid_config() {
        let catalog = LoadedCatalog {
            processes: vec![],
            invalid: vec![InvalidConfigEntry {
                name: "broken".to_string(),
                path: PathBuf::from("/tmp/broken.yaml"),
                error: "bad yaml".to_string(),
            }],
        };
        let mgr = ProcessManager::new(
            Arc::new(StaticConfigLoader::with_catalog(catalog)),
            uuid_gen(),
        );
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let start_err = mgr.handle_start("broken", &exit_tx).await.unwrap_err();
        assert_eq!(start_err.code(), tonic::Code::FailedPrecondition);
        assert!(start_err.message().contains("invalid config"));
        let stop_err = mgr.handle_stop("broken").await.unwrap_err();
        assert_eq!(stop_err.code(), tonic::Code::FailedPrecondition);
    }

    #[tokio::test]
    async fn test_reload_created_to_invalid_drops_managed_process() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![ProcessDefinition {
            name: "svc-a".to_string(),
            config: ProcessConfig {
                auto_start: false,
                command: "/bin/true".to_string(),
                ..Default::default()
            },
        }]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let uuid = mgr.processes().await[0].uuid().to_owned();
        config_loader.set_catalog(LoadedCatalog {
            processes: vec![],
            invalid: vec![InvalidConfigEntry {
                name: "svc-a".to_string(),
                path: PathBuf::from("/tmp/svc-a.yaml"),
                error: "parse failed".to_string(),
            }],
        });
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert_eq!(result.modified, vec!["svc-a".to_string()]);
        assert!(mgr.processes().await.is_empty());
        let invalid = mgr.invalid_configs().await;
        assert_eq!(invalid[0].name, "svc-a");
        assert_eq!(
            invalid[0].uuid, uuid,
            "a uuid a client already holds must keep resolving across the transition"
        );
        Ok(())
    }

    /// The stub must not take over the name while the child is still shutting
    /// down: consumers read InvalidConfig as "nothing is running under it", so
    /// publishing it early reports a live workload as gone.
    #[cfg(unix)]
    #[tokio::test]
    async fn test_reload_to_invalid_publishes_only_once_the_child_is_down() -> anyhow::Result<()> {
        use std::time::{Duration, Instant};

        let dir = tempfile::tempdir()?;
        let ready = dir.path().join("ready");
        let config_loader = Arc::new(MutableConfigLoader::new(vec![ignores_stop_def(
            "svc", 60, &ready,
        )]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.handle_start("svc", &exit_tx).await?;
        let (pid, uuid) = {
            let procs = mgr.processes().await;
            (
                procs[0].pid().expect("spawned pid"),
                procs[0].uuid().to_owned(),
            )
        };
        test_helpers::wait_for_file(&ready, Duration::from_secs(10)).await;

        config_loader.set_catalog(LoadedCatalog {
            processes: vec![],
            invalid: vec![InvalidConfigEntry {
                name: "svc".to_string(),
                path: PathBuf::from("/tmp/svc.yaml"),
                error: "parse failed".to_string(),
            }],
        });
        let reloading = tokio::spawn({
            let mgr = mgr.clone();
            let exit_tx = exit_tx.clone();
            async move { mgr.handle_reload_config(&exit_tx).await }
        });

        // The child ignores its graceful stop, so the reload sits in the stop
        // wait long enough to read the state it publishes meanwhile.
        let started = Instant::now();
        loop {
            let procs = tokio::time::timeout(Duration::from_secs(5), mgr.processes())
                .await
                .map_err(|_| anyhow::anyhow!("a read queued behind an in-flight reload"))?;
            if procs[0].state() == ProcessState::Stopping {
                assert_eq!(procs[0].uuid(), uuid);
                assert!(
                    mgr.invalid_configs().await.is_empty(),
                    "InvalidConfig must wait for the child it replaces"
                );
                break;
            }
            assert!(
                started.elapsed() < Duration::from_secs(10),
                "a read taken mid-reload should report Stopping, got {}",
                procs[0].state()
            );
            drop(procs);
            tokio::time::sleep(Duration::from_millis(10)).await;
        }

        reloading.abort();
        test_helpers::cleanup_process(pid);
        Ok(())
    }

    #[tokio::test]
    async fn test_reload_invalid_to_valid_loads_process() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![]));
        config_loader.set_catalog(LoadedCatalog {
            processes: vec![],
            invalid: vec![InvalidConfigEntry {
                name: "svc-a".to_string(),
                path: PathBuf::from("/tmp/svc-a.yaml"),
                error: "parse failed".to_string(),
            }],
        });
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        assert_eq!(mgr.invalid_configs().await.len(), 1);
        config_loader.set(vec![ProcessDefinition {
            name: "svc-a".to_string(),
            config: ProcessConfig {
                auto_start: false,
                command: "/bin/true".to_string(),
                ..Default::default()
            },
        }]);
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert_eq!(result.modified, vec!["svc-a".to_string()]);
        assert!(mgr.invalid_configs().await.is_empty());
        assert_eq!(mgr.processes().await[0].name(), "svc-a");
        Ok(())
    }

    #[tokio::test]
    async fn test_reload_invalid_config_does_not_collide_with_runtime() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let mut config = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
        config.auto_start = false;
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.handle_create("svc".to_string(), config, &exit_tx)
            .await?;
        mgr.handle_start("svc", &exit_tx).await?;

        config_loader.set_catalog(LoadedCatalog {
            processes: vec![],
            invalid: vec![InvalidConfigEntry {
                name: "svc".to_string(),
                path: PathBuf::from("/tmp/svc.yaml"),
                error: "parse failed".to_string(),
            }],
        });
        mgr.handle_reload_config(&exit_tx).await?;
        assert!(
            mgr.invalid_configs().await.is_empty(),
            "invalid yaml must not hide a runtime process of the same name"
        );
        assert_eq!(mgr.processes().await.len(), 1);
        mgr.handle_stop("svc").await?;

        config_loader.set(vec![ProcessDefinition {
            name: "svc".to_string(),
            config: ProcessConfig {
                auto_start: false,
                command: "/bin/true".to_string(),
                ..Default::default()
            },
        }]);
        mgr.handle_reload_config(&exit_tx).await?;
        assert_eq!(
            mgr.processes().await.len(),
            1,
            "recovered yaml must not spawn a second process with the runtime name"
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_reload_adds_catalog_entries_in_load_order() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        config_loader.set_catalog(LoadedCatalog {
            processes: vec![
                ProcessDefinition {
                    name: "alpha".to_string(),
                    config: ProcessConfig {
                        auto_start: false,
                        command: "/bin/true".to_string(),
                        ..Default::default()
                    },
                },
                ProcessDefinition {
                    name: "bravo".to_string(),
                    config: ProcessConfig {
                        auto_start: false,
                        command: "/bin/true".to_string(),
                        ..Default::default()
                    },
                },
            ],
            invalid: vec![
                InvalidConfigEntry {
                    name: "charlie".to_string(),
                    path: PathBuf::from("/tmp/charlie.yaml"),
                    error: "parse failed".to_string(),
                },
                InvalidConfigEntry {
                    name: "delta".to_string(),
                    path: PathBuf::from("/tmp/delta.yaml"),
                    error: "parse failed".to_string(),
                },
            ],
        });
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert_eq!(
            result.added,
            vec![
                "alpha".to_string(),
                "bravo".to_string(),
                "charlie".to_string(),
                "delta".to_string()
            ]
        );
        let procs = mgr.processes().await;
        let proc_names: Vec<String> = procs.iter().map(|p| p.name().to_owned()).collect();
        assert_eq!(proc_names, vec!["alpha", "bravo"]);
        let invalid = mgr.invalid_configs().await;
        let invalid_names: Vec<String> = invalid.iter().map(|p| p.name.clone()).collect();
        assert_eq!(invalid_names, vec!["charlie", "delta"]);
        Ok(())
    }

    #[tokio::test]
    async fn test_create_rejects_empty_name() {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (cmd, args) = test_helpers::true_cmd();
        let config = ProcessConfig {
            command: cmd.to_string(),
            args,
            ..Default::default()
        };
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let err = mgr
            .handle_create("".to_string(), config, &exit_tx)
            .await
            .unwrap_err();
        assert_eq!(err.code(), tonic::Code::InvalidArgument);
    }

    #[tokio::test]
    async fn test_create_rejects_invalid_name() {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (cmd, args) = test_helpers::true_cmd();
        let config = ProcessConfig {
            command: cmd.to_string(),
            args,
            ..Default::default()
        };
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let err = mgr
            .handle_create("bad name!".to_string(), config, &exit_tx)
            .await
            .unwrap_err();
        assert_eq!(err.code(), tonic::Code::InvalidArgument);
    }

    #[tokio::test]
    async fn test_create_accepts_valid_name() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (cmd, args) = test_helpers::true_cmd();
        let config = ProcessConfig {
            command: cmd.to_string(),
            args,
            ..Default::default()
        };
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        mgr.handle_create("my-svc_v2.0".to_string(), config, &exit_tx)
            .await?;
        let procs = mgr.processes().await;
        assert_eq!(procs[0].name(), "my-svc_v2.0");
        Ok(())
    }

    #[tokio::test]
    async fn test_reload_preserves_runtime_created_processes() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (cmd, args) = test_helpers::true_cmd();
        let config = ProcessConfig {
            command: cmd.to_string(),
            args,
            ..Default::default()
        };
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.handle_create("runtime-svc".to_string(), config, &exit_tx)
            .await?;

        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(
            !result.removed.contains(&"runtime-svc".to_string()),
            "runtime-created process should not be removed by reload"
        );

        let procs = mgr.processes().await;
        assert_eq!(procs.len(), 1);
        assert_eq!(procs[0].name(), "runtime-svc");
        Ok(())
    }

    #[tokio::test]
    async fn test_shutdown_after_reload_removes_process() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![
            sleep_def("svc-a"),
            sleep_def("svc-b"),
        ]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        mgr.handle_start("svc-a", &exit_tx).await?;
        mgr.handle_start("svc-b", &exit_tx).await?;

        // Reload removes svc-b
        config_loader.set(vec![sleep_def("svc-a")]);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(result.removed.contains(&"svc-b".to_string()));

        // Shutdown must not panic despite svc-b being gone from the Vec
        mgr.shutdown().await;

        let procs = mgr.processes().await;
        assert!(
            procs.iter().all(|p| !p.is_running()),
            "all remaining processes should be stopped"
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_shutdown_after_reload_adds_process() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        mgr.handle_start("svc-a", &exit_tx).await?;

        // Reload adds svc-b
        config_loader.set(vec![sleep_def("svc-a"), sleep_def("svc-b")]);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(result.added.contains(&"svc-b".to_string()));

        // svc-b auto-started by reload; start svc-a again is already running
        mgr.shutdown().await;

        let procs = mgr.processes().await;
        assert!(
            procs.iter().all(|p| !p.is_running()),
            "all processes (including reload-added) should be stopped"
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_shutdown_after_reload_with_runtime_process() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        mgr.handle_start("svc-a", &exit_tx).await?;

        // Create a runtime process
        let mut cfg = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
        cfg.auto_start = false;
        mgr.handle_create("runtime-svc".to_string(), cfg, &exit_tx)
            .await?;
        mgr.handle_start("runtime-svc", &exit_tx).await?;

        // Reload removes svc-a but preserves runtime-svc
        config_loader.set(vec![]);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(result.removed.contains(&"svc-a".to_string()));

        mgr.shutdown().await;

        let procs = mgr.processes().await;
        assert!(
            procs.iter().all(|p| !p.is_running()),
            "runtime-created process should also be shut down"
        );
        Ok(())
    }

    /// An unchanged running process pulled into a cycle is omitted from
    /// `startup_order`. Shutdown must still stop it.
    #[tokio::test]
    async fn test_shutdown_stops_cycle_excluded_running_process() -> anyhow::Result<()> {
        let mut a = sleep_def("svc-a");
        a.config.after = vec!["svc-b".to_string()];
        let config_loader = Arc::new(MutableConfigLoader::new(vec![a, sleep_def("svc-b")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        mgr.start(&exit_tx).await;
        assert!(
            mgr.processes().await.iter().all(|p| p.is_running()),
            "both should be running before the cycle reload"
        );

        let mut a = sleep_def("svc-a");
        a.config.after = vec!["svc-b".to_string()];
        let mut b = sleep_def_secs("svc-b", test_helpers::ALT_TEST_SLEEP_SECS);
        b.config.after = vec!["svc-a".to_string()];
        config_loader.set(vec![a, b]);
        mgr.handle_reload_config(&exit_tx).await?;

        {
            let order = mgr.startup_order.read().await;
            assert!(
                order.is_empty(),
                "cycle members must be excluded from startup order, got {order:?}"
            );
            let procs = mgr.processes().await;
            let a = procs.iter().find(|p| p.name() == "svc-a").unwrap();
            assert!(
                a.is_running(),
                "unchanged svc-a stays running while excluded from order"
            );
        }

        mgr.shutdown().await;

        let procs = mgr.processes().await;
        assert!(
            procs.iter().all(|p| !p.is_running()),
            "cycle-excluded running processes must still be stopped"
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_startup_order_indices_match_processes() {
        let mgr = ProcessManager::new(
            loader(vec![
                sleep_def("alpha"),
                sleep_def("bravo"),
                sleep_def("charlie"),
            ]),
            uuid_gen(),
        );

        let order = mgr.startup_order.read().await;
        let procs = mgr.processes().await;
        let names: Vec<&str> = order.iter().map(|&i| procs[i].name()).collect();
        assert_eq!(names, vec!["alpha", "bravo", "charlie"]);
    }

    #[tokio::test]
    async fn test_create_includes_runtime_process_in_startup_order() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![sleep_def("svc-a")]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let mut cfg = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
        cfg.after = vec!["svc-a".to_string()];
        cfg.auto_start = false;
        mgr.handle_create("svc-b".to_string(), cfg, &exit_tx)
            .await?;

        let order = mgr.startup_order.read().await;
        let procs = mgr.processes().await;
        let names: Vec<&str> = order.iter().map(|&i| procs[i].name()).collect();
        assert_eq!(
            names,
            vec!["svc-a", "svc-b"],
            "runtime process with after-dep should appear in startup order"
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_create_auto_start_spawns_process() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        let mut cfg = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
        cfg.auto_start = true;
        mgr.handle_create("auto-svc".to_string(), cfg, &exit_tx)
            .await?;

        let pid = {
            let procs = mgr.processes().await;
            assert_eq!(procs.len(), 1);
            assert!(
                procs[0].is_running(),
                "process with auto_start=true should be running after create"
            );
            procs[0].pid().expect("running process should have a PID")
        };
        test_helpers::cleanup_process(pid);
        Ok(())
    }

    #[tokio::test]
    async fn test_create_auto_start_false_is_skipped() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let mut cfg = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
        cfg.auto_start = false;
        mgr.handle_create("manual-svc".to_string(), cfg, &exit_tx)
            .await?;

        let procs = mgr.processes().await;
        assert_eq!(procs.len(), 1);
        assert!(
            !procs[0].is_running(),
            "process with auto_start=false should not be running after create"
        );
        assert_eq!(procs[0].state(), ProcessState::Skipped);
        assert!(
            procs[0]
                .skip_reasons()
                .iter()
                .any(|r| r == ManagedProcess::SKIP_REASON_AUTO_START_FALSE)
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_create_auto_start_bad_command_still_created() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let result = mgr
            .handle_create(
                "bad-cmd".to_string(),
                ProcessConfig {
                    command: "/nonexistent/binary".to_string(),
                    auto_start: true,
                    ..Default::default()
                },
                &exit_tx,
            )
            .await;

        assert!(result.is_ok(), "create should succeed even if spawn fails");
        let procs = mgr.processes().await;
        assert_eq!(procs.len(), 1);
        assert_eq!(procs[0].name(), "bad-cmd");
        assert!(
            !procs[0].is_running(),
            "process with bad command should not be running"
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_create_auto_start_condition_not_met() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let mut cfg = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
        cfg.auto_start = true;
        cfg.condition_path_exists = Some("/nonexistent/path/that/should/not/exist".to_string());
        mgr.handle_create("cond-svc".to_string(), cfg, &exit_tx)
            .await?;

        let procs = mgr.processes().await;
        assert_eq!(procs.len(), 1);
        assert!(
            !procs[0].is_running(),
            "process should not start when condition_path_exists is not met"
        );
        Ok(())
    }

    /// Runtime-created rows are not reload candidates. When their path hold
    /// opens, reload must still clear the stale `path_missing` label.
    #[tokio::test]
    async fn test_reload_clears_skip_reasons_on_runtime_skipped_process() -> anyhow::Result<()> {
        let dir = tempfile::tempdir()?;
        let gate = dir.path().join("ready");
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let mut cfg = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
        cfg.auto_start = true;
        cfg.condition_path_exists = Some(gate.to_string_lossy().into_owned());
        mgr.handle_create("runtime-cond".to_string(), cfg, &exit_tx)
            .await?;

        {
            let procs = mgr.processes().await;
            assert_eq!(procs[0].state(), ProcessState::Skipped);
            assert_eq!(
                procs[0].skip_reasons(),
                &[ManagedProcess::SKIP_REASON_PATH_MISSING.to_string()]
            );
        }

        std::fs::write(&gate, b"")?;
        mgr.handle_reload_config(&exit_tx).await?;

        let procs = mgr.processes().await;
        assert_eq!(
            procs[0].state(),
            ProcessState::Skipped,
            "runtime-only rows stay Skipped: reload does not auto-start them"
        );
        assert!(
            procs[0].skip_reasons().is_empty(),
            "cleared holds must not keep a stale path_missing label"
        );
        Ok(())
    }

    /// A cycle introduced by reload must keep its members from starting, the
    /// same way one present at boot does. The start pass therefore runs after
    /// the order is resolved, since the resolver is what excludes them.
    #[tokio::test]
    async fn test_reload_does_not_start_added_processes_in_a_cycle() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        let mut b = sleep_def("svc-b");
        let mut c = sleep_def("svc-c");
        b.config.after = vec!["svc-c".to_string()];
        c.config.after = vec!["svc-b".to_string()];
        config_loader.set(vec![sleep_def("svc-a"), b, c]);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(
            result.added.contains(&"svc-b".to_string())
                && result.added.contains(&"svc-c".to_string()),
            "added: {:?}",
            result.added
        );

        let procs = mgr.processes().await;
        for proc in procs.iter().filter(|p| p.name() != "svc-a") {
            assert!(
                !proc.is_running(),
                "{} is in a cycle, so reload must not start it",
                proc.name()
            );
            assert_eq!(proc.state(), ProcessState::Skipped);
            assert!(
                proc.skip_reasons()
                    .iter()
                    .any(|r| r == ManagedProcess::SKIP_REASON_ORDERING),
                "{} should carry ordering, got {:?}",
                proc.name(),
                proc.skip_reasons()
            );
        }
        Ok(())
    }

    /// Modified running processes pulled into a cycle must not restart.
    #[tokio::test]
    async fn test_reload_does_not_restart_modified_process_in_a_cycle() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        mgr.handle_start("svc-a", &exit_tx).await?;
        assert!(mgr.processes().await[0].is_running());

        let mut a = sleep_def_secs("svc-a", test_helpers::ALT_TEST_SLEEP_SECS);
        let mut b = sleep_def("svc-b");
        a.config.after = vec!["svc-b".to_string()];
        b.config.after = vec!["svc-a".to_string()];
        config_loader.set(vec![a, b]);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(
            result.modified.contains(&"svc-a".to_string()),
            "modified: {:?}",
            result.modified
        );
        assert!(
            result.added.contains(&"svc-b".to_string()),
            "added: {:?}",
            result.added
        );

        let procs = mgr.processes().await;
        for proc in procs.iter() {
            assert!(
                !proc.is_running(),
                "{} is in a cycle, so reload must not (re)start it",
                proc.name()
            );
            assert!(
                proc.skip_reasons()
                    .iter()
                    .any(|r| r == ManagedProcess::SKIP_REASON_ORDERING),
                "{} should carry ordering, got {:?}",
                proc.name(),
                proc.skip_reasons()
            );
        }
        assert_eq!(
            procs.iter().find(|p| p.name() == "svc-a").unwrap().state(),
            ProcessState::Stopped,
            "svc-a was running, so the cycle hold keeps it Stopped with labels"
        );
        assert_eq!(
            procs.iter().find(|p| p.name() == "svc-b").unwrap().state(),
            ProcessState::Skipped,
            "svc-b never started, so the cycle hold rests in Skipped"
        );
        Ok(())
    }

    /// Modified restart waits for a newly added `after` predecessor.
    #[tokio::test]
    async fn test_reload_restarts_modified_process_after_new_predecessor() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        mgr.handle_start("svc-a", &exit_tx).await?;
        assert!(mgr.processes().await[0].is_running());

        let mut a = sleep_def_secs("svc-a", test_helpers::ALT_TEST_SLEEP_SECS);
        a.config.after = vec!["svc-b".to_string()];
        config_loader.set(vec![a, sleep_def("svc-b")]);
        let result = mgr.handle_reload_config(&exit_tx).await?;
        assert!(result.modified.contains(&"svc-a".to_string()));
        assert!(result.added.contains(&"svc-b".to_string()));

        let procs = mgr.processes().await;
        let a = procs.iter().find(|p| p.name() == "svc-a").unwrap();
        let b = procs.iter().find(|p| p.name() == "svc-b").unwrap();
        assert!(
            b.is_running(),
            "new predecessor must start before the modified restart"
        );
        assert!(
            a.is_running(),
            "modified process must restart once its predecessor is in order"
        );

        for proc in procs.iter() {
            if let Some(pid) = proc.pid() {
                test_helpers::cleanup_process(pid);
            }
        }
        Ok(())
    }

    /// `handle_create` resolves the order before its start pass for the same
    /// reason, so a runtime process whose `after` cannot be satisfied rests in
    /// `Skipped` rather than starting.
    #[tokio::test]
    async fn test_create_in_a_dependency_cycle_is_skipped() -> anyhow::Result<()> {
        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(1);
        let mut cfg = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
        cfg.after = vec!["self-dep".to_string()];
        mgr.handle_create("self-dep".to_string(), cfg, &exit_tx)
            .await?;

        let procs = mgr.processes().await;
        assert!(
            !procs[0].is_running(),
            "a self-dependency is a cycle, so the create must not start it"
        );
        assert_eq!(procs[0].state(), ProcessState::Skipped);
        assert_eq!(
            procs[0].skip_reasons(),
            &[ManagedProcess::SKIP_REASON_ORDERING.to_string()]
        );
        Ok(())
    }

    /// Finalization must leave the labels of a row the start pass just ruled on
    /// alone: a hold that opens right after the decision would otherwise erase
    /// the reason the row was skipped for. Rows nobody decided are still
    /// refreshed, so a stale reason cannot outlive its hold.
    #[test]
    fn test_finalize_keeps_decided_labels_and_refreshes_the_rest() {
        let dir = tempfile::tempdir().unwrap();
        let gate = dir.path().join("ready");
        let uuids = uuid_gen();
        let mut procs: Vec<ManagedProcess> = ["decided", "untouched"]
            .iter()
            .map(|name| {
                let mut cfg = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
                cfg.condition_path_exists = Some(gate.to_string_lossy().into_owned());
                ManagedProcess::new_config((*name).to_string(), uuids.generate(), cfg)
            })
            .collect();
        for proc in &mut procs {
            let holds = proc.evaluate_start_pass();
            proc.record_start_hold(holds, &[]);
        }

        // The hold opens after both decisions, as it could between a start
        // pass and its finalizer.
        std::fs::write(&gate, b"").unwrap();
        finalize_start_holds(&mut procs, &[0, 1], &HashSet::from([0]));

        assert_eq!(procs[0].state(), ProcessState::Skipped);
        assert_eq!(
            procs[0].skip_reasons(),
            &[ManagedProcess::SKIP_REASON_PATH_MISSING.to_string()],
            "the decision owns the labels of the row it declined"
        );
        assert_eq!(procs[1].state(), ProcessState::Skipped);
        assert!(
            procs[1].skip_reasons().is_empty(),
            "a row no decision claimed is refreshed, got {:?}",
            procs[1].skip_reasons()
        );
    }

    #[tokio::test]
    async fn test_reload_recomputes_startup_order() -> anyhow::Result<()> {
        let config_loader = Arc::new(MutableConfigLoader::new(vec![sleep_def("svc-a")]));
        let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        {
            let order = mgr.startup_order.read().await;
            assert_eq!(*order, vec![0], "single process at index 0");
        }

        // Reload with a new process that has an after-dependency, which
        // forces a non-alphabetical order (svc-b before svc-api).
        let mut cfg = test_helpers::sleep_test_config(test_helpers::TEST_SLEEP_SECS);
        cfg.after = vec!["svc-b".to_string()];
        config_loader.set(vec![
            ProcessDefinition {
                name: "svc-api".to_string(),
                config: cfg,
            },
            sleep_def("svc-b"),
        ]);
        mgr.handle_reload_config(&exit_tx).await?;

        let order = mgr.startup_order.read().await;
        let procs = mgr.processes().await;
        let names: Vec<&str> = order.iter().map(|&i| procs[i].name()).collect();
        assert_eq!(
            names,
            vec!["svc-b", "svc-api"],
            "startup order should be recomputed with dependency constraints"
        );

        let dependents = mgr.startup_dependents.read().await;
        let idx = |name: &str| procs.iter().position(|p| p.name() == name).unwrap();
        assert_eq!(
            dependents[idx("svc-b")],
            vec![idx("svc-api")],
            "svc-api should be the dependent of svc-b after the reload"
        );
        assert!(dependents[idx("svc-api")].is_empty());
        Ok(())
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn test_shutdown_stops_dependency_after_dependent() -> anyhow::Result<()> {
        let dir = tempfile::tempdir()?;
        let app_done = dir.path().join("app.done").display().to_string();
        let db_ordered = dir.path().join("db.ordered");
        let db_ready = dir.path().join("db.ready");
        let app_ready = dir.path().join("app.ready");

        let db_script = format!(
            "trap 'if [ -e \"{app_done}\" ]; then touch \"{}\"; fi; exit 0' TERM; touch \"{}\"; while :; do sleep 0.05; done",
            db_ordered.display(),
            db_ready.display()
        );
        let app_script = format!(
            "trap 'sleep 0.3; touch \"{app_done}\"; exit 0' TERM; touch \"{}\"; while :; do sleep 0.05; done",
            app_ready.display()
        );
        let db = ProcessDefinition {
            name: "svc-db".to_string(),
            config: test_helpers::make_config("/bin/sh", vec!["-c".into(), db_script]),
        };
        let mut app_config = test_helpers::make_config("/bin/sh", vec!["-c".into(), app_script]);
        app_config.after = vec!["svc-db".to_string()];
        let app = ProcessDefinition {
            name: "svc-app".to_string(),
            config: app_config,
        };

        let mgr = ProcessManager::new(loader(vec![db, app]), uuid_gen());
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
        mgr.start(&exit_tx).await;
        let timeout = std::time::Duration::from_secs(10);
        test_helpers::wait_for_file(&db_ready, timeout).await;
        test_helpers::wait_for_file(&app_ready, timeout).await;

        mgr.shutdown().await;

        assert!(
            db_ordered.exists(),
            "svc-db was stopped before its dependent svc-app had finished stopping"
        );
        Ok(())
    }

    #[tokio::test]
    async fn test_ambiguous_uuid_prefix_returns_error() {
        // Both UUIDs share the first 8 characters ("aabbccdd"), which is the
        // length shown by `dd-procmgr list`.
        let uuid_gen: Arc<dyn UuidGenerator> = Arc::new(SequentialUuidGenerator::new(vec![
            "aabbccdd-1111-0000-0000-000000000000",
            "aabbccdd-2222-0000-0000-000000000000",
        ]));
        let mgr = ProcessManager::new(loader(vec![true_def("svc-a"), true_def("svc-b")]), uuid_gen);
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

        let err: Status = mgr.handle_start("aabbccdd", &exit_tx).await.unwrap_err();
        assert_eq!(err.code(), tonic::Code::InvalidArgument);
        assert!(
            err.message().contains("ambiguous"),
            "error should mention ambiguity: {}",
            err.message()
        );

        // A longer, unambiguous prefix should resolve through handle_start.
        // Use an immediate-exit child so this test does not depend on ping stop
        // behavior on Windows (see test_resolve_index_ambiguous_uuid_prefix).
        let start = mgr
            .handle_start("aabbccdd-1", &exit_tx)
            .await
            .expect("unambiguous prefix should resolve");
        assert_eq!(start.uuid, "aabbccdd-1111-0000-0000-000000000000");
    }

    #[cfg(not(windows))]
    mod config_gate {
        use super::*;
        use crate::config::RestartPolicy;
        use crate::config_gate::{ConditionConfigFile, TestEnvGuard, test_env_guard};
        use std::io::Write;

        /// Every test in this module evaluates gates, which read the live process
        /// environment, so each one needs the shared guard that excludes the
        /// `config_gate` tests mutating `DD_*` values.
        fn gate_env() -> (TestEnvGuard, tempfile::TempDir) {
            (test_env_guard(), tempfile::tempdir().unwrap())
        }

        fn gate_on_process_collection(agent_yaml: &str) -> Vec<ConditionConfigFile> {
            vec![ConditionConfigFile {
                path: agent_yaml.to_string(),
                keys: vec!["process_config.process_collection.enabled".into()],
            }]
        }

        fn gated_sleep_def(name: &str, agent_yaml: &str) -> ProcessDefinition {
            gated_sleep_def_secs(name, agent_yaml, test_helpers::TEST_SLEEP_SECS)
        }

        fn gated_sleep_def_secs(name: &str, agent_yaml: &str, secs: u32) -> ProcessDefinition {
            let (cmd, args) = test_helpers::sleep_cmd(secs);
            ProcessDefinition {
                name: name.to_string(),
                config: ProcessConfig {
                    command: cmd.to_string(),
                    args,
                    condition_config_any: gate_on_process_collection(agent_yaml),
                    ..Default::default()
                },
            }
        }

        fn gated_on_failure_sleep_def(name: &str, agent_yaml: &str) -> ProcessDefinition {
            let (cmd, args) = test_helpers::sleep_cmd(test_helpers::TEST_SLEEP_SECS);
            ProcessDefinition {
                name: name.to_string(),
                config: ProcessConfig {
                    command: cmd.to_string(),
                    args,
                    restart: RestartPolicy::OnFailure,
                    restart_sec: Some(2.0),
                    condition_config_any: gate_on_process_collection(agent_yaml),
                    ..Default::default()
                },
            }
        }

        /// `container_collection` and `process_discovery` both default to true
        /// and both enable process collection, so they have to be pinned false
        /// or the gate is open regardless of the key under test.
        fn write_agent_yaml(dir: &std::path::Path, process_collection_enabled: bool) -> String {
            let path = dir.join("datadog.yaml");
            let body = format!(
                "process_config:\n  process_collection:\n    enabled: {process_collection_enabled}\n  container_collection:\n    enabled: false\n  process_discovery:\n    enabled: false\n"
            );
            let mut file = std::fs::File::create(&path).unwrap();
            file.write_all(body.as_bytes()).unwrap();
            path.to_string_lossy().into_owned()
        }

        fn exit_status(success: bool) -> std::process::ExitStatus {
            let (cmd, args) = if success {
                test_helpers::true_cmd()
            } else {
                test_helpers::false_cmd()
            };
            std::process::Command::new(cmd)
                .args(args)
                .status()
                .expect("shell builtin should run")
        }

        /// Kills the child and reports an unsuccessful exit to the manager,
        /// which is what a dead child looks like from `run`'s point of view.
        ///
        /// The reported status is a plain non-zero exit, so these tests land in
        /// `Failed`, not `Crashed`. The gate accounting under test is the same
        /// for both, and keeping the synthetic status decoupled from how the
        /// child actually died is what makes the result identical on Windows.
        async fn crash(mgr: &ProcessManager, name: &str, restart_tx: &mpsc::Sender<(String, u64)>) {
            let pid = mgr.processes().await[0]
                .pid()
                .expect("process should be running");
            test_helpers::cleanup_process(pid);
            let event = ExitEvent {
                name: name.to_string(),
                pid,
                status: exit_status(false),
            };
            mgr.handle_exit(event, restart_tx).await;
        }

        async fn assert_stranded_by_gate(mgr: &ProcessManager, expected: ProcessState) {
            let procs = mgr.processes().await;
            assert_eq!(procs[0].state(), expected);
            assert!(
                procs[0].restart_blocked_by_conditions(),
                "the closed gate is the reason the respawn was skipped, and reload needs it recorded"
            );
        }

        #[tokio::test]
        async fn test_auto_start_runs_when_config_gate_open() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let mgr = ProcessManager::new(
                loader(vec![gated_sleep_def("gated-svc", &yaml)]),
                uuid_gen(),
            );
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            mgr.start(&exit_tx).await;
            assert!(
                mgr.processes().await[0].is_running(),
                "process should auto-start when condition_config_any is met"
            );

            cleanup_first_process(&mgr).await;
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_holds_stalled_gate_then_starts_once_it_answers() -> anyhow::Result<()>
        {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let stalled = crate::stop::testing::stall(std::path::Path::new(&yaml));
            let mgr = ProcessManager::new(
                loader(vec![gated_sleep_def("gated-svc", &yaml)]),
                uuid_gen(),
            );
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            mgr.start(&exit_tx).await;
            {
                let procs = mgr.processes().await;
                assert!(
                    !procs[0].is_running(),
                    "a gate file that stalls must hold the auto-start"
                );
                assert_eq!(procs[0].state(), ProcessState::Skipped);
                assert_eq!(
                    procs[0].skip_reasons(),
                    &[ManagedProcess::SKIP_REASON_CONFIG_GATE.to_string()]
                );
            }

            mgr.handle_reload_config(&exit_tx).await?;
            assert!(
                !mgr.processes().await[0].is_running(),
                "a reload while the gate file still stalls must keep the hold"
            );

            drop(stalled);
            mgr.handle_reload_config(&exit_tx).await?;
            assert!(
                mgr.processes().await[0].is_running(),
                "a reload after the gate file answers must start the process"
            );
            cleanup_first_process(&mgr).await;
            Ok(())
        }

        #[tokio::test]
        async fn test_explicit_start_bypasses_stalled_gate() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let path = std::path::Path::new(&yaml);
            let _stalled = crate::stop::testing::stall(path);
            let mgr = ProcessManager::new(
                loader(vec![gated_sleep_def("gated-svc", &yaml)]),
                uuid_gen(),
            );
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            mgr.start(&exit_tx).await;
            assert!(!mgr.processes().await[0].is_running());

            mgr.handle_start("gated-svc", &exit_tx).await?;

            assert!(
                mgr.processes().await[0].is_running(),
                "an explicit start bypasses the gate"
            );
            cleanup_first_process(&mgr).await;
            Ok(())
        }

        #[tokio::test]
        async fn test_auto_start_skips_when_config_gate_closed() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), false);
            let mgr = ProcessManager::new(
                loader(vec![gated_sleep_def("gated-svc", &yaml)]),
                uuid_gen(),
            );
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            mgr.start(&exit_tx).await;
            let procs = mgr.processes().await;
            assert!(
                !procs[0].is_running(),
                "process should not auto-start when condition_config_any is not met"
            );
            assert_eq!(
                procs[0].state(),
                ProcessState::Skipped,
                "a gated process that never started is Skipped"
            );
            assert!(
                procs[0]
                    .skip_reasons()
                    .iter()
                    .any(|r| r == ManagedProcess::SKIP_REASON_CONFIG_GATE)
            );
            Ok(())
        }

        #[tokio::test]
        async fn test_on_failure_restart_skips_when_config_gate_closes() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let mut def = gated_on_failure_sleep_def("gated-svc", &yaml);
            def.config.restart_sec = Some(0.0);
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            let (restart_tx, mut restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;
            assert!(mgr.processes().await[0].is_running());

            // The gate is open when the exit is handled, so the restart is queued.
            crash(&mgr, "gated-svc", &restart_tx).await;
            // The gate closes between the exit and the queued restart firing.
            write_agent_yaml(dir.path(), false);
            let (name, generation) = next_restart(&mut restart_rx).await;
            mgr.complete_restart(&name, generation, &exit_tx).await;
            assert!(
                !mgr.processes().await[0].is_running(),
                "on-failure restart should skip when the config gate is closed"
            );
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_starts_created_process_when_gate_opens() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), false);
            let config_loader = Arc::new(MutableConfigLoader::new(vec![gated_sleep_def(
                "gated-svc",
                &yaml,
            )]));
            let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            mgr.start(&exit_tx).await;
            assert!(!mgr.processes().await[0].is_running());

            // Only the gated yaml changes; the process config is untouched.
            write_agent_yaml(dir.path(), true);
            let result = mgr.handle_reload_config(&exit_tx).await?;

            assert!(
                result.unchanged.contains(&"gated-svc".to_string()),
                "process config did not change, so reload should report it unchanged (modified: {:?})",
                result.modified
            );
            assert!(
                mgr.processes().await[0].is_running(),
                "reload should start a Skipped process whose gate has opened"
            );

            cleanup_first_process(&mgr).await;
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_does_not_start_cycle_skipped_process() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), false);
            let mut a = gated_sleep_def("svc-a", &yaml);
            let mut b = gated_sleep_def("svc-b", &yaml);
            a.config.after = vec!["svc-b".to_string()];
            b.config.after = vec!["svc-a".to_string()];
            let config_loader = Arc::new(MutableConfigLoader::new(vec![a, b]));
            let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            mgr.start(&exit_tx).await;
            write_agent_yaml(dir.path(), true);
            mgr.handle_reload_config(&exit_tx).await?;

            let procs = mgr.processes().await;
            assert!(
                procs.iter().all(|p| !p.is_running()),
                "reload must not start processes the dependency resolver excluded for a cycle"
            );
            for proc in procs.iter() {
                assert_eq!(proc.state(), ProcessState::Skipped);
                assert!(
                    proc.skip_reasons()
                        .iter()
                        .any(|r| r == ManagedProcess::SKIP_REASON_ORDERING),
                    "{} should carry ordering, got {:?}",
                    proc.name(),
                    proc.skip_reasons()
                );
            }
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_does_not_restart_stopped_process() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let config_loader = Arc::new(MutableConfigLoader::new(vec![gated_sleep_def(
                "gated-svc",
                &yaml,
            )]));
            let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            mgr.start(&exit_tx).await;
            assert!(mgr.processes().await[0].is_running());
            mgr.handle_stop("gated-svc").await?;

            let result = mgr.handle_reload_config(&exit_tx).await?;

            assert!(result.unchanged.contains(&"gated-svc".to_string()));
            let procs = mgr.processes().await;
            assert!(
                !procs[0].is_running(),
                "reload must not resurrect a process an operator stopped (state={})",
                procs[0].state()
            );
            Ok(())
        }

        #[tokio::test]
        async fn test_manual_start_bypasses_closed_gate() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), false);
            let mgr = ProcessManager::new(
                loader(vec![gated_sleep_def("gated-svc", &yaml)]),
                uuid_gen(),
            );
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            mgr.start(&exit_tx).await;
            assert!(!mgr.processes().await[0].is_running());

            // An explicit operator command is not a boot-time policy decision.
            mgr.handle_start("gated-svc", &exit_tx).await?;
            assert!(
                mgr.processes().await[0].is_running(),
                "an explicit start should run even with a closed gate"
            );

            cleanup_first_process(&mgr).await;
            Ok(())
        }

        // Recovery: a gate that closes while the process is restarting strands
        // it outside `Created`, and reopening the gate has to bring it back.
        // One test per site that can skip the respawn.

        #[tokio::test]
        async fn test_reload_restarts_process_stranded_at_exit() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let path = std::path::Path::new(&yaml);
            let mgr = ProcessManager::new(
                loader(vec![gated_on_failure_sleep_def("gated-svc", &yaml)]),
                uuid_gen(),
            );
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, mut restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;
            assert!(mgr.processes().await[0].is_running());

            // The gate closes before the crash is handled, so `handle_restart`
            // skips without queueing a backoff or recording the restart.
            write_agent_yaml(dir.path(), false);
            crash(&mgr, "gated-svc", &restart_tx).await;
            assert!(
                restart_rx.try_recv().is_err(),
                "a closed gate must not queue a restart"
            );
            assert_stranded_by_gate(&mgr, ProcessState::Failed).await;
            assert_eq!(
                mgr.processes().await[0].restart_count(),
                0,
                "a skipped restart must not consume burst budget"
            );

            let before = crate::stop::testing::reads_of(path);
            mgr.handle_reload_config(&exit_tx).await?;
            assert_eq!(
                crate::stop::testing::reads_of(path) - before,
                1,
                "the reload decision and the recorded labels must come from one evaluation"
            );
            assert_eq!(
                mgr.processes().await[0].skip_reasons(),
                &[ManagedProcess::SKIP_REASON_CONFIG_GATE.to_string()]
            );

            write_agent_yaml(dir.path(), true);
            let result = mgr.handle_reload_config(&exit_tx).await?;

            assert!(result.unchanged.contains(&"gated-svc".to_string()));
            assert!(
                mgr.processes().await[0].is_running(),
                "reload must restart a process the closed gate stranded at exit"
            );
            assert_eq!(
                mgr.processes().await[0].restart_count(),
                1,
                "recovering an exit-time skip owes the restart accounting the gate deferred"
            );

            cleanup_first_process(&mgr).await;
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_restarts_process_stalled_at_exit() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let mgr = ProcessManager::new(
                loader(vec![gated_on_failure_sleep_def("gated-svc", &yaml)]),
                uuid_gen(),
            );
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, mut restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;
            assert!(mgr.processes().await[0].is_running());

            let stalled = crate::stop::testing::stall(std::path::Path::new(&yaml));
            crash(&mgr, "gated-svc", &restart_tx).await;
            assert!(
                restart_rx.try_recv().is_err(),
                "a gate file that stalls at exit must not queue a restart"
            );
            assert_stranded_by_gate(&mgr, ProcessState::Failed).await;
            assert_eq!(
                mgr.processes().await[0].skip_reasons(),
                &[ManagedProcess::SKIP_REASON_CONFIG_GATE.to_string()]
            );

            drop(stalled);
            mgr.handle_reload_config(&exit_tx).await?;
            assert!(
                mgr.processes().await[0].is_running(),
                "a reload after the gate file answers must restart the process"
            );

            cleanup_first_process(&mgr).await;
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_refreshes_skip_reasons_on_stranded_process() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let config_loader =
                Arc::new(MutableConfigLoader::new(vec![gated_on_failure_sleep_def(
                    "gated-svc",
                    &yaml,
                )]));
            let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, mut restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;
            write_agent_yaml(dir.path(), false);
            crash(&mgr, "gated-svc", &restart_tx).await;
            assert!(restart_rx.try_recv().is_err());
            assert_stranded_by_gate(&mgr, ProcessState::Failed).await;
            assert_eq!(
                mgr.processes().await[0].skip_reasons(),
                &[ManagedProcess::SKIP_REASON_CONFIG_GATE.to_string()]
            );

            // The gate opens, but the process YAML now requires a missing path.
            // Reload must not respawn, and must not keep reporting config_gate.
            write_agent_yaml(dir.path(), true);
            let mut next = gated_on_failure_sleep_def("gated-svc", &yaml);
            next.config.condition_config_any.clear();
            next.config.condition_path_exists =
                Some("/nonexistent/path/that/should/not/exist".to_string());
            config_loader.set(vec![next]);
            let result = mgr.handle_reload_config(&exit_tx).await?;

            assert!(result.modified.contains(&"gated-svc".to_string()));
            let procs = mgr.processes().await;
            assert_eq!(procs[0].state(), ProcessState::Failed);
            assert!(
                !procs[0].is_running(),
                "a missing path must still decline the recovered spawn"
            );
            assert_eq!(
                procs[0].skip_reasons(),
                &[ManagedProcess::SKIP_REASON_PATH_MISSING.to_string()]
            );
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_restarts_process_stranded_during_backoff() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let mut def = gated_on_failure_sleep_def("gated-svc", &yaml);
            def.config.restart_sec = Some(0.0);
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, mut restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;

            // The crash is handled with the gate still open, so `handle_restart`
            // records the restart and queues it. The gate then closes before the
            // backoff fires.
            crash(&mgr, "gated-svc", &restart_tx).await;
            assert_eq!(
                mgr.processes().await[0].restart_count(),
                1,
                "the exit-time decision recorded this restart"
            );
            write_agent_yaml(dir.path(), false);
            let (name, generation) = next_restart(&mut restart_rx).await;
            mgr.complete_restart(&name, generation, &exit_tx).await;
            assert_stranded_by_gate(&mgr, ProcessState::Failed).await;

            write_agent_yaml(dir.path(), true);
            mgr.handle_reload_config(&exit_tx).await?;

            assert!(
                mgr.processes().await[0].is_running(),
                "reload must restart a process whose gate closed during the backoff"
            );
            assert_eq!(
                mgr.processes().await[0].restart_count(),
                1,
                "this restart was already accounted for at exit, so recovery must not count it twice"
            );

            // The queued restart is dropped rather than delivered, which is the
            // condition this recovery exists to undo.
            let _ = restart_rx.try_recv();
            cleanup_first_process(&mgr).await;
            Ok(())
        }

        /// The restart that fills the burst window is recorded before the backoff
        /// runs. Closing the gate during that delay must not turn the admission
        /// into a refusal: the slot was spent on this restart, and `is_burst_limited`
        /// is true the moment it is recorded.
        #[tokio::test]
        async fn test_reload_restarts_backoff_skip_that_filled_the_burst() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let mut def = gated_on_failure_sleep_def("gated-svc", &yaml);
            def.config.restart_sec = Some(0.0);
            def.config.start_limit_burst = Some(1);
            def.config.start_limit_interval_sec = Some(3600);
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, mut restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;

            crash(&mgr, "gated-svc", &restart_tx).await;
            assert_eq!(
                mgr.processes().await[0].restart_count(),
                1,
                "this crash is the one restart the burst allows, so it is recorded"
            );
            write_agent_yaml(dir.path(), false);
            let (name, generation) = next_restart(&mut restart_rx).await;
            mgr.complete_restart(&name, generation, &exit_tx).await;
            assert_stranded_by_gate(&mgr, ProcessState::Failed).await;

            write_agent_yaml(dir.path(), true);
            mgr.handle_reload_config(&exit_tx).await?;

            assert!(
                mgr.processes().await[0].is_running(),
                "recovery must spawn a restart the burst limit already admitted"
            );
            assert_eq!(
                mgr.processes().await[0].restart_count(),
                1,
                "the restart was recorded at exit, so recovery must not count it again"
            );

            let _ = restart_rx.try_recv();
            cleanup_first_process(&mgr).await;
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_restarts_process_stranded_by_its_own_reload() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let path = std::path::Path::new(&yaml);
            let config_loader = Arc::new(MutableConfigLoader::new(vec![gated_sleep_def(
                "gated-svc",
                &yaml,
            )]));
            let mgr = ProcessManager::new(config_loader.clone(), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            mgr.start(&exit_tx).await;
            assert!(mgr.processes().await[0].is_running());

            // A config change and a gate close land in the same reload: the
            // process is stopped for the restart, then the gate blocks it.
            write_agent_yaml(dir.path(), false);
            config_loader.set(vec![gated_sleep_def_secs(
                "gated-svc",
                &yaml,
                test_helpers::ALT_TEST_SLEEP_SECS,
            )]);
            let before = crate::stop::testing::reads_of(path);
            let result = mgr.handle_reload_config(&exit_tx).await?;
            assert!(result.modified.contains(&"gated-svc".to_string()));
            assert_eq!(
                crate::stop::testing::reads_of(path) - before,
                1,
                "a row held earlier in the reload must not be evaluated again by recovery"
            );
            assert_stranded_by_gate(&mgr, ProcessState::Stopped).await;
            assert_eq!(
                mgr.processes().await[0].skip_reasons(),
                &[ManagedProcess::SKIP_REASON_CONFIG_GATE.to_string()]
            );

            write_agent_yaml(dir.path(), true);
            mgr.handle_reload_config(&exit_tx).await?;

            assert!(
                mgr.processes().await[0].is_running(),
                "reload must restart a process its own earlier reload left Stopped behind a gate"
            );

            cleanup_first_process(&mgr).await;
            Ok(())
        }

        #[tokio::test]
        async fn test_gate_flap_recovers_manually_started_no_auto_start_process()
        -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let mut def = gated_on_failure_sleep_def("manual-svc", &yaml);
            def.config.auto_start = false;
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, _restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;
            assert_eq!(mgr.processes().await[0].state(), ProcessState::Skipped);

            mgr.handle_start("manual-svc", &exit_tx).await?;
            write_agent_yaml(dir.path(), false);
            crash(&mgr, "manual-svc", &restart_tx).await;
            assert_stranded_by_gate(&mgr, ProcessState::Failed).await;
            assert_eq!(
                mgr.processes().await[0].skip_reasons(),
                &[ManagedProcess::SKIP_REASON_CONFIG_GATE.to_string()],
                "auto_start_false is a start-pass label, not why this respawn was declined"
            );

            write_agent_yaml(dir.path(), true);
            mgr.handle_reload_config(&exit_tx).await?;

            assert!(
                mgr.processes().await[0].is_running(),
                "recovery must use evaluate_respawn, so auto_start=false cannot strand a process an operator started"
            );

            cleanup_first_process(&mgr).await;
            Ok(())
        }

        // Negatives: the other routes into a terminal state reach the same
        // guard, and reload must leave every one of them alone. Together with
        // `test_reload_does_not_restart_stopped_process` above, which covers an
        // operator stop, these are what keep the recovery narrow.

        #[tokio::test]
        async fn test_reload_does_not_rerun_completed_one_shot() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let (cmd, args) = test_helpers::true_cmd();
            let mut config = test_helpers::make_config(cmd, args);
            config.condition_config_any = gate_on_process_collection(&yaml);
            let mgr = ProcessManager::new(
                loader(vec![ProcessDefinition {
                    name: "one-shot".to_string(),
                    config,
                }]),
                uuid_gen(),
            );
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, _restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;
            let pid = mgr.processes().await[0].pid().unwrap();
            let event = ExitEvent {
                name: "one-shot".to_string(),
                pid,
                status: exit_status(true),
            };
            mgr.handle_exit(event, &restart_tx).await;
            assert_eq!(mgr.processes().await[0].state(), ProcessState::Exited);

            mgr.handle_reload_config(&exit_tx).await?;

            let procs = mgr.processes().await;
            assert_eq!(
                procs[0].state(),
                ProcessState::Exited,
                "a restart=never one-shot that ran to completion must not re-run on reload"
            );
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_does_not_bypass_burst_limit() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let mut def = gated_on_failure_sleep_def("crasher", &yaml);
            def.config.start_limit_burst = Some(1);
            def.config.start_limit_interval_sec = Some(3600);
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, _restart_rx) = mpsc::channel::<(String, u64)>(8);

            // The gate stays open throughout: the burst limit is the only
            // reason the second crash does not restart.
            mgr.start(&exit_tx).await;
            crash(&mgr, "crasher", &restart_tx).await;
            mgr.handle_start("crasher", &exit_tx).await?;
            crash(&mgr, "crasher", &restart_tx).await;

            {
                let procs = mgr.processes().await;
                assert_eq!(procs[0].state(), ProcessState::Failed);
                assert!(
                    !procs[0].restart_blocked_by_conditions(),
                    "the burst limit is not a condition skip"
                );
            }

            mgr.handle_reload_config(&exit_tx).await?;

            assert!(
                !mgr.processes().await[0].is_running(),
                "reload must not restart a crash loop the burst limit stopped"
            );
            Ok(())
        }

        /// A binary that spawns only once it is written, so that a reload
        /// retrying the spawn is visible as a `Running` process. Asserting
        /// only that the process is not running would pass either way: a
        /// retried bad spawn lands back in `Failed`.
        pub(super) fn write_late_binary(path: &std::path::Path) {
            use std::os::unix::fs::PermissionsExt;
            let (cmd, args) = test_helpers::sleep_cmd(test_helpers::TEST_SLEEP_SECS);
            std::fs::write(path, format!("#!/bin/sh\nexec {cmd} {}\n", args.join(" "))).unwrap();
            std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o755)).unwrap();
        }

        /// A stop after the backoff hold has been recorded has nothing to cancel, so it is
        /// refused, and the reload that opens the gate still recovers the process.
        #[tokio::test]
        async fn test_stop_after_backoff_hold_is_refused_and_reload_still_recovers()
        -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let mut def = gated_on_failure_sleep_def("gated-svc", &yaml);
            def.config.restart_sec = Some(0.0);
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, mut restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;
            crash(&mgr, "gated-svc", &restart_tx).await;
            write_agent_yaml(dir.path(), false);
            let (name, generation) = next_restart(&mut restart_rx).await;
            mgr.complete_restart(&name, generation, &exit_tx).await;
            assert_stranded_by_gate(&mgr, ProcessState::Failed).await;

            let err = mgr
                .handle_stop("gated-svc")
                .await
                .expect_err("the hold left no queued restart to cancel");
            assert_eq!(err.code(), tonic::Code::FailedPrecondition);

            write_agent_yaml(dir.path(), true);
            mgr.handle_reload_config(&exit_tx).await?;
            assert!(
                mgr.processes().await[0].is_running(),
                "reload must still recover a process the closed gate stranded"
            );
            cleanup_first_process(&mgr).await;
            Ok(())
        }

        /// The gate check runs before the burst limit, so a crash behind a closed
        /// gate consumes no budget and records no restart. Recovery must therefore
        /// re-check the budget itself, or a gate flap hands back a restart the
        /// burst limit had already spent.
        #[tokio::test]
        async fn test_reload_does_not_bypass_burst_limit_after_gate_flap() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let mut def = gated_on_failure_sleep_def("crasher", &yaml);
            def.config.start_limit_burst = Some(1);
            def.config.start_limit_interval_sec = Some(3600);
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, _restart_rx) = mpsc::channel::<(String, u64)>(8);

            // One crash with the gate open spends the whole budget.
            mgr.start(&exit_tx).await;
            crash(&mgr, "crasher", &restart_tx).await;
            assert_eq!(mgr.processes().await[0].restart_count(), 1);

            // The next crash finds the gate closed, so it is attributed to the
            // gate and leaves the spent budget untouched.
            mgr.handle_start("crasher", &exit_tx).await?;
            write_agent_yaml(dir.path(), false);
            crash(&mgr, "crasher", &restart_tx).await;
            assert_stranded_by_gate(&mgr, ProcessState::Failed).await;

            write_agent_yaml(dir.path(), true);
            let path = std::path::Path::new(&yaml);
            let before = crate::stop::testing::reads_of(path);
            mgr.handle_reload_config(&exit_tx).await?;

            let procs = mgr.processes().await;
            assert!(
                !procs[0].is_running(),
                "recovery must not hand back a restart the burst limit already refused"
            );
            assert_eq!(
                crate::stop::testing::reads_of(path) - before,
                1,
                "the burst refusal must be recorded from the evaluation that preceded it"
            );
            assert!(procs[0].skip_reasons().is_empty());
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_does_not_restart_after_spawn_failure() -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let binary = dir.path().join("late-binary");
            let mut def = gated_on_failure_sleep_def("broken", &yaml);
            def.config.command = binary.to_string_lossy().into_owned();
            def.config.args = vec![];
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            // The gate is open, so the failure is the spawn itself.
            mgr.start(&exit_tx).await;
            {
                let procs = mgr.processes().await;
                assert_eq!(procs[0].state(), ProcessState::Failed);
                assert!(!procs[0].restart_blocked_by_conditions());
            }

            write_late_binary(&binary);
            mgr.handle_reload_config(&exit_tx).await?;

            let procs = mgr.processes().await;
            assert!(
                !procs[0].is_running(),
                "reload must not hot-loop a binary that cannot be spawned"
            );
            Ok(())
        }

        #[tokio::test]
        async fn test_reload_under_stop_does_not_read_gates_or_clobber_labels() -> anyhow::Result<()>
        {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), false);
            let gate = dir.path().join("gate");
            std::fs::write(&gate, b"").unwrap();
            let mut def = gated_on_failure_sleep_def("gated", &yaml);
            // The path condition is open, so the config gate is the label under test. It is also
            // a read that an unguarded evaluation would make under the stop.
            def.config.condition_path_exists = Some(gate.to_string_lossy().into_owned());
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            mgr.start(&exit_tx).await;
            {
                let procs = mgr.processes().await;
                assert_eq!(procs[0].state(), ProcessState::Skipped);
                assert_eq!(procs[0].skip_reasons(), &["config_gate"]);
            }

            // The gate opens on disk, so a re-evaluation would clear the label. The first check is
            // the commit check, which passes. The second is the recovery loop's check before it
            // evaluates the row, so the stop lands exactly there.
            write_agent_yaml(dir.path(), true);
            let _stop = crate::stop::testing::stop_after(1);
            let path = std::path::Path::new(&yaml);
            let gate_path = gate.as_path();
            let before = crate::stop::testing::reads_of(path);
            let gate_before = crate::stop::testing::reads_of(gate_path);
            mgr.handle_reload_config(&exit_tx).await?;

            assert_eq!(
                crate::stop::testing::reads_of(path) - before,
                0,
                "reload that a stop reaches must not read gate files"
            );
            assert_eq!(
                crate::stop::testing::reads_of(gate_path) - gate_before,
                0,
                "reload that a stop reaches must not read path conditions"
            );
            let procs = mgr.processes().await;
            assert_eq!(procs[0].state(), ProcessState::Skipped);
            assert_eq!(procs[0].skip_reasons(), &["config_gate"]);
            Ok(())
        }

        #[tokio::test]
        async fn test_finalize_start_holds_under_stop_keeps_labels_without_reading()
        -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), false);
            let gate = dir.path().join("gate");
            std::fs::write(&gate, b"").unwrap();
            let mut def = gated_on_failure_sleep_def("gated", &yaml);
            def.config.condition_path_exists = Some(gate.to_string_lossy().into_owned());
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);

            mgr.start(&exit_tx).await;
            write_agent_yaml(dir.path(), true);

            let path = std::path::Path::new(&yaml);
            let gate_path = gate.as_path();
            let before = crate::stop::testing::reads_of(path);
            let gate_before = crate::stop::testing::reads_of(gate_path);
            let _stop = crate::stop::testing::force_stop();
            {
                let mut procs = mgr.processes.write().await;
                finalize_start_holds(&mut procs, &[0], &HashSet::new());
            }

            assert_eq!(
                crate::stop::testing::reads_of(path) - before,
                0,
                "finalization during shutdown must not read gate files"
            );
            assert_eq!(
                crate::stop::testing::reads_of(gate_path) - gate_before,
                0,
                "finalization during shutdown must not read path conditions"
            );
            let procs = mgr.processes().await;
            assert_eq!(procs[0].state(), ProcessState::Skipped);
            assert_eq!(procs[0].skip_reasons(), &["config_gate"]);
            Ok(())
        }

        #[tokio::test]
        async fn test_complete_restart_under_stop_does_not_read_gates_or_mark_blocked()
        -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let gate = dir.path().join("gate");
            std::fs::write(&gate, b"").unwrap();
            let mut def = gated_on_failure_sleep_def("crasher", &yaml);
            def.config.restart_sec = Some(0.0);
            // Open path condition, so an unguarded restart reaches the path read.
            def.config.condition_path_exists = Some(gate.to_string_lossy().into_owned());
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, mut restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;
            crash(&mgr, "crasher", &restart_tx).await;
            // The restart is sent after its backoff delay, so wait for the timer.
            let (_, generation) = restart_rx
                .recv()
                .await
                .expect("the crash must queue a restart");

            let _stop = crate::stop::testing::force_stop();
            let path = std::path::Path::new(&yaml);
            let gate_path = gate.as_path();
            let before = crate::stop::testing::reads_of(path);
            let gate_before = crate::stop::testing::reads_of(gate_path);
            mgr.complete_restart("crasher", generation, &exit_tx).await;

            assert_eq!(
                crate::stop::testing::reads_of(path) - before,
                0,
                "queued restart during shutdown must not read gate files"
            );
            assert_eq!(
                crate::stop::testing::reads_of(gate_path) - gate_before,
                0,
                "queued restart during shutdown must not read path conditions"
            );
            let procs = mgr.processes().await;
            assert!(!procs[0].is_running());
            assert!(!procs[0].restart_blocked_by_conditions());
            assert!(procs[0].skip_reasons().is_empty());
            Ok(())
        }

        /// A stop that lands during the gate read of a queued restart makes the
        /// read come back interrupted. That is not a closed gate, so the row must
        /// not be marked blocked by a condition.
        #[tokio::test]
        async fn test_complete_restart_stop_during_gate_read_is_not_a_closed_gate()
        -> anyhow::Result<()> {
            let (_env, dir) = gate_env();
            let yaml = write_agent_yaml(dir.path(), true);
            let gate = dir.path().join("gate");
            std::fs::write(&gate, b"").unwrap();
            let mut def = gated_on_failure_sleep_def("crasher", &yaml);
            def.config.restart_sec = Some(0.0);
            def.config.condition_path_exists = Some(gate.to_string_lossy().into_owned());
            let mgr = ProcessManager::new(loader(vec![def]), uuid_gen());
            let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(256);
            let (restart_tx, mut restart_rx) = mpsc::channel::<(String, u64)>(8);

            mgr.start(&exit_tx).await;
            crash(&mgr, "crasher", &restart_tx).await;
            let (_, generation) = next_restart(&mut restart_rx).await;

            // The first check passes, and the stop lands on the gate read.
            let _stop = crate::stop::testing::stop_after(1);
            let before = crate::stop::testing::reads_of(&gate);
            mgr.complete_restart("crasher", generation, &exit_tx).await;
            assert_eq!(
                crate::stop::testing::reads_of(&gate) - before,
                1,
                "the stop must land on the gate read"
            );

            let procs = mgr.processes().await;
            assert!(!procs[0].is_running());
            assert!(
                !procs[0].restart_blocked_by_conditions(),
                "a read interrupted by a stop must not block the queued restart"
            );
            assert!(procs[0].skip_reasons().is_empty());
            Ok(())
        }
    }

    /// A child's exit drops its group from the ledger when the exit is handled, not at the next
    /// launch or shutdown.
    #[cfg(unix)]
    #[tokio::test]
    async fn test_exit_prunes_the_emptied_group() -> anyhow::Result<()> {
        let _env = crate::config_gate::test_env_guard();
        // The ledger is recorded and pruned only when staging cleanup is requested, and the
        // directory itself is never touched by these paths.
        let mut mgr = ProcessManager::new(loader(vec![true_def("svc")]), uuid_gen());
        mgr.staging_cleanup = true;
        let (exit_tx, mut exit_rx) = mpsc::channel::<ExitEvent>(8);
        mgr.handle_start("svc", &exit_tx).await?;
        let event = tokio::time::timeout(std::time::Duration::from_secs(10), exit_rx.recv())
            .await?
            .expect("exit event for the child");
        let pid = event.pid;
        assert!(
            mgr.launched_groups.recorded().contains(&pid),
            "the launch should record the child's group"
        );

        let (restart_tx, _restart_rx) = mpsc::channel::<(String, u64)>(8);
        mgr.handle_exit(event, &restart_tx).await;
        assert!(
            !mgr.launched_groups.recorded().contains(&pid),
            "the exit should prune the child's emptied group"
        );
        Ok(())
    }

    /// A stop drops the stopped child's group from the ledger once the stop has finished, not at
    /// the next launch or shutdown.
    #[cfg(unix)]
    #[tokio::test]
    async fn test_stop_prunes_the_stopped_group() -> anyhow::Result<()> {
        let _env = crate::config_gate::test_env_guard();
        let mut mgr = ProcessManager::new(loader(vec![sleep_def_secs("svc", 30)]), uuid_gen());
        mgr.staging_cleanup = true;
        let (exit_tx, _exit_rx) = mpsc::channel::<ExitEvent>(8);
        mgr.handle_start("svc", &exit_tx).await?;
        let pid = mgr.processes().await[0].pid().expect("spawned pid");
        assert!(
            mgr.launched_groups.recorded().contains(&pid),
            "the launch should record the child's group"
        );

        mgr.handle_stop("svc").await?;
        assert!(
            !mgr.launched_groups.recorded().contains(&pid),
            "the stop should prune the stopped child's group"
        );
        Ok(())
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn test_pre_startup_stop_removes_staging_dir() -> anyhow::Result<()> {
        use std::os::unix::fs::PermissionsExt;

        struct StagingEnvGuard {
            _env: crate::config_gate::TestEnvGuard,
        }
        impl Drop for StagingEnvGuard {
            fn drop(&mut self) {
                // SAFETY: serialized by TestEnvGuard's process-wide ENV_LOCK.
                unsafe {
                    std::env::remove_var("DD_PM_CLEANUP_DIR");
                    std::env::remove_var("DD_PM_CLEANUP_TOKEN");
                }
            }
        }

        let _guard = StagingEnvGuard {
            _env: crate::config_gate::test_env_guard(),
        };
        let parent = tempfile::tempdir()?;
        std::fs::set_permissions(parent.path(), std::fs::Permissions::from_mode(0o700))?;
        let staged = parent
            .path()
            .canonicalize()?
            .join("procmgr-processes.d.test01");
        std::fs::create_dir(&staged)?;
        let token = "0123456789abcdef0123456789abcdef";
        std::fs::write(staged.join(".dd-procmgr-cleanup"), format!("{token}\n"))?;
        std::fs::write(staged.join("unit.yaml"), "name: x\n")?;

        // SAFETY: serialized by TestEnvGuard's process-wide ENV_LOCK.
        unsafe {
            std::env::set_var("DD_PM_CLEANUP_DIR", &staged);
            std::env::set_var("DD_PM_CLEANUP_TOKEN", token);
        }

        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let code = mgr.run_with_shutdown(std::future::ready(())).await?;
        assert_eq!(code, 0);
        assert!(
            !staged.exists(),
            "staging dir should be removed when stop is requested before startup"
        );
        Ok(())
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn test_post_startup_stop_removes_staging_dir() -> anyhow::Result<()> {
        use std::os::unix::fs::PermissionsExt;

        struct StagingEnvGuard {
            _env: crate::config_gate::TestEnvGuard,
        }
        impl Drop for StagingEnvGuard {
            fn drop(&mut self) {
                // SAFETY: serialized by TestEnvGuard's process-wide ENV_LOCK.
                unsafe {
                    std::env::remove_var("DD_PM_CLEANUP_DIR");
                    std::env::remove_var("DD_PM_CLEANUP_TOKEN");
                    std::env::remove_var("DD_PM_SOCKET_PATH");
                }
            }
        }

        let _guard = StagingEnvGuard {
            _env: crate::config_gate::test_env_guard(),
        };
        let parent = tempfile::tempdir()?;
        std::fs::set_permissions(parent.path(), std::fs::Permissions::from_mode(0o700))?;
        let canonical = parent.path().canonicalize()?;
        let staged = canonical.join("procmgr-processes.d.test02");
        let sock = canonical.join("daemon.sock");
        std::fs::create_dir(&staged)?;
        let token = "0123456789abcdef0123456789abcdef";
        std::fs::write(staged.join(".dd-procmgr-cleanup"), format!("{token}\n"))?;
        std::fs::write(staged.join("unit.yaml"), "name: x\n")?;

        // SAFETY: serialized by TestEnvGuard's process-wide ENV_LOCK.
        unsafe {
            std::env::set_var("DD_PM_CLEANUP_DIR", &staged);
            std::env::set_var("DD_PM_CLEANUP_TOKEN", token);
            std::env::set_var("DD_PM_SOCKET_PATH", &sock);
        }

        let mgr = ProcessManager::new(loader(vec![]), uuid_gen());
        let probe = mgr.clone();
        let (tx, rx) = oneshot::channel::<()>();
        let run_task = tokio::spawn(async move {
            mgr.run_with_shutdown_inner(
                async move {
                    let _ = rx.await;
                },
                false,
            )
            .await
        });
        tokio::task::yield_now().await;
        let _ = tx.send(());
        let code = run_task.await??;
        assert_eq!(code, 0);
        assert!(
            probe.is_shutting_down(),
            "the run must have passed startup before the stop"
        );
        assert!(
            !staged.exists(),
            "staging dir should be removed when stop is requested after startup"
        );
        Ok(())
    }
}
