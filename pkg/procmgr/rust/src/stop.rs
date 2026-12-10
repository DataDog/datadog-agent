// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Early stop state and deadline-bounded filesystem calls used by catalog loading and process spawn
//! setup.
//!
//! These synchronous reads and opens run on helper threads so the caller can observe the deadline
//! and stop flag. Config-gate reads are not bounded here.
//!
//! Limits: a caller waits up to [`CALL_DEADLINE`] for an admitted call. Refusals are keyed by the
//! literal path, so a symlink to the same file is a different path. On Windows in console mode,
//! Ctrl+C is not seen until a bounded call returns or times out. A service stop is seen at once.
//! Config files are checked to be regular files before opening and again on the open handle, with
//! a nonblocking open on Unix so a FIFO or device is refused without blocking the helper thread.

use std::io;
use std::path::{Path, PathBuf};
#[cfg(test)]
use std::sync::Arc;
#[cfg(unix)]
use std::sync::atomic::AtomicI32;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Condvar, Mutex, MutexGuard, PoisonError, mpsc};
use std::thread;
use std::time::{Duration, Instant};

use log::{debug, error};

/// Set by the early stop handler, and on Windows by the service stop handler. Never cleared.
static STOP: AtomicBool = AtomicBool::new(false);

/// The stop signal number that set `STOP`, or 0. Stored before `STOP` is set.
#[cfg(unix)]
static STOP_SIGNAL: AtomicI32 = AtomicI32::new(0);

/// Records a stop request. Only lock-free atomic operations, so it is safe in a signal handler.
#[cfg(unix)]
pub(crate) fn request_stop(signal: i32) {
    // Keep the first signal, so the name matches the one that set the flag.
    let _ = STOP_SIGNAL.compare_exchange(0, signal, Ordering::SeqCst, Ordering::SeqCst);
    STOP.store(true, Ordering::SeqCst);
}

/// Records a stop request. Lock-free, so it is safe from the Windows service stop handler.
#[cfg(not(unix))]
pub(crate) fn request_stop() {
    STOP.store(true, Ordering::SeqCst);
}

/// Name of the recorded stop signal, or `None` if no stop was recorded.
#[cfg(unix)]
pub(crate) fn recorded_stop() -> Option<&'static str> {
    use nix::libc::{SIGINT, SIGTERM};
    // Read the flag before the name, since `request_stop` stores the name first.
    STOP.load(Ordering::SeqCst)
        .then(|| match STOP_SIGNAL.load(Ordering::SeqCst) {
            SIGTERM => "SIGTERM",
            SIGINT => "SIGINT",
            _ => "stop signal",
        })
}

/// Non-Unix stops reach startup through the shutdown future, so none is reported here.
#[cfg(not(unix))]
pub(crate) fn recorded_stop() -> Option<&'static str> {
    None
}

static LOGGED: std::sync::Once = std::sync::Once::new();

/// Logs `received <signal>` once per process. A second caller waits for the first to finish.
pub(crate) fn log_received(signal: &str) {
    LOGGED.call_once(|| log::info!("received {signal}"));
}

pub(crate) fn is_requested() -> bool {
    STOP.load(Ordering::SeqCst) || forced_stop()
}

/// Refuses with `Interrupted` once a stop is requested. Called at the end of setup and again right
/// before the OS spawn, so a stop that arrived during setup cannot reach `fork` or `CreateProcess`.
pub(crate) fn refuse_if_requested(before: &str) -> io::Result<()> {
    if is_requested() {
        return Err(io::Error::new(
            io::ErrorKind::Interrupted,
            format!("stop requested before {before}"),
        ));
    }
    Ok(())
}

#[cfg(test)]
fn forced_stop() -> bool {
    testing::forced_stop()
}

#[cfg(not(test))]
fn forced_stop() -> bool {
    false
}

/// Bound for one filesystem call. Reloads and creates run in the control loop, so an unbounded
/// call there would also block gRPC.
#[cfg(not(test))]
const CALL_DEADLINE: Duration = Duration::from_secs(30);
#[cfg(test)]
const CALL_DEADLINE: Duration = Duration::from_secs(2);

const RETRY_AFTER: Duration = Duration::from_secs(60);

/// Most admitted reads and discards for one path, running or blocked. A second reader exists so a
/// retry after [`RETRY_AFTER`] can read a replaced file while the first stays blocked on the old
/// inode.
const MAX_BLOCKED_PER_PATH: usize = 2;

const MAX_BLOCKED_TOTAL: usize = 32;

const POLL_INTERVAL: Duration = Duration::from_millis(20);

/// An admitted read. `ticket` keeps [`Release`] from removing another call's entry for the same
/// path. `given_up` is `None` while the caller still waits for the result.
struct Admitted {
    path: PathBuf,
    ticket: u64,
    given_up: Option<Instant>,
}

/// Reads in flight, under one lock, so concurrent admissions see the same total.
struct Blocked {
    /// Reads from admission until the caller takes the result, or, for a read the caller gave up
    /// on, until its helper thread ends.
    reads: Vec<Admitted>,
    /// Notified, under the table lock, after each change to `reads`. A test waits on it for a
    /// count instead of polling. A condvar must only ever wait with one mutex, so each table owns
    /// its condvar and never shares the static one that `BLOCKED` waits on.
    changed: &'static Condvar,
}

static CHANGED: Condvar = Condvar::new();
static BLOCKED: Mutex<Blocked> = Mutex::new(Blocked {
    reads: Vec::new(),
    changed: &CHANGED,
});
static NEXT_TICKET: AtomicU64 = AtomicU64::new(0);

/// Removes the call's entry when its helper thread ends, including a panic in the call, or when
/// the thread never starts.
struct Release {
    state: &'static Mutex<Blocked>,
    ticket: u64,
}

impl Drop for Release {
    fn drop(&mut self) {
        let mut table = lock_blocked(self.state);
        table.reads.retain(|a| a.ticket != self.ticket);
        table.changed.notify_all();
    }
}

pub(crate) fn io_kinds(err: &anyhow::Error) -> impl Iterator<Item = io::ErrorKind> + '_ {
    err.chain()
        .filter_map(|cause| cause.downcast_ref::<io::Error>())
        .map(io::Error::kind)
}

/// True when `err` carries `ErrorKind::Interrupted` and a stop has been requested.
pub(crate) fn is_stop_refusal(err: &anyhow::Error) -> bool {
    is_requested() && io_kinds(err).any(|k| k == io::ErrorKind::Interrupted)
}

/// Runs `op` for `path` on a helper thread until it returns, [`CALL_DEADLINE`] passes or a stop is
/// requested. A call that gives up leaves its thread blocked and `path` refused for
/// [`RETRY_AFTER`]. A refusal or timeout is `TimedOut`, a stop is `Interrupted`, never `NotFound`.
/// A result that is ready when a stop is seen is discarded. The error does not name the path.
pub(crate) fn bounded<T: Send + 'static>(
    path: &Path,
    op: impl FnOnce() -> T + Send + 'static,
) -> io::Result<T> {
    if forced_stop() {
        return Err(io::Error::new(
            io::ErrorKind::Interrupted,
            "stop requested, not reading",
        ));
    }
    bounded_in(&BLOCKED, path, CALL_DEADLINE, RETRY_AFTER, &STOP, op)
}

fn lock_blocked(state: &'static Mutex<Blocked>) -> MutexGuard<'static, Blocked> {
    state.lock().unwrap_or_else(PoisonError::into_inner)
}

fn refusal(reads: &[Admitted], path: &Path, retry_after: Duration) -> Option<&'static str> {
    let mut for_path = 0;
    for entry in reads.iter().filter(|a| a.path == path) {
        if entry
            .given_up
            .is_some_and(|since| since.elapsed() < retry_after)
        {
            return Some("an earlier read is still blocked, not starting another");
        }
        for_path += 1;
    }
    if for_path >= MAX_BLOCKED_PER_PATH {
        return Some("earlier reads of this path are still in flight, not starting another");
    }
    if reads.len() >= MAX_BLOCKED_TOTAL {
        return Some("too many reads are in flight, not starting another");
    }
    None
}

/// Admits a read of `path` unless [`refusal`] refuses it. The check and the entry happen under one
/// lock, so concurrent reads cannot all pass the check and overfill the table.
fn admit(
    state: &'static Mutex<Blocked>,
    path: &Path,
    retry_after: Duration,
    ticket: u64,
) -> Result<(), &'static str> {
    let mut table = lock_blocked(state);
    if let Some(reason) = refusal(&table.reads, path, retry_after) {
        return Err(reason);
    }
    table.reads.push(Admitted {
        path: path.to_path_buf(),
        ticket,
        given_up: None,
    });
    table.changed.notify_all();
    Ok(())
}

fn bounded_in<T: Send + 'static>(
    state: &'static Mutex<Blocked>,
    path: &Path,
    deadline: Duration,
    retry_after: Duration,
    stop: &AtomicBool,
    op: impl FnOnce() -> T + Send + 'static,
) -> io::Result<T> {
    bounded_on(
        state,
        path,
        deadline,
        retry_after,
        stop,
        spawn_named("fs-call"),
        op,
    )
}

/// Starts `job` on a detached thread named `name`.
fn spawn_named(name: &'static str) -> impl FnOnce(Job) -> io::Result<()> {
    move |job| {
        thread::Builder::new()
            .name(name.to_string())
            .spawn(job)
            .map(drop)
    }
}

/// The body of [`bounded_in`], with the helper spawn passed in, so tests can make it fail.
fn bounded_on<T: Send + 'static>(
    state: &'static Mutex<Blocked>,
    path: &Path,
    deadline: Duration,
    retry_after: Duration,
    stop: &AtomicBool,
    spawn: impl FnOnce(Job) -> io::Result<()>,
    op: impl FnOnce() -> T + Send + 'static,
) -> io::Result<T> {
    if stop.load(Ordering::SeqCst) {
        return Err(io::Error::new(
            io::ErrorKind::Interrupted,
            "stop requested, not reading",
        ));
    }
    let ticket = NEXT_TICKET.fetch_add(1, Ordering::SeqCst);
    if let Err(reason) = admit(state, path, retry_after, ticket) {
        return Err(io::Error::new(io::ErrorKind::TimedOut, reason));
    }
    // Moved into the helper, so a spawn that fails drops it with the job and frees the entry.
    let release = Release { state, ticket };

    let (tx, rx) = mpsc::channel();
    #[cfg(test)]
    let test_path = path.to_path_buf();
    spawn(Box::new(move || {
        let _release = release;
        // Declared after the guard, so a panic in `op` drops the sender first: a caller that
        // gives up then sees the disconnect and does not mark an entry that is going away.
        let tx = tx;
        #[cfg(test)]
        testing::park_if_stalled(&test_path);
        let result = op();
        // Held across the send: a caller giving up takes the same lock before marking its
        // entry, so it cannot mark one for a call that finished.
        let table = lock_blocked(state);
        let sent = tx.send(result);
        drop(table);
        // Dropped outside the lock, since closing a file can block.
        drop(sent);
        #[cfg(test)]
        testing::park_if_lingering(&test_path);
    }))?;

    // The caller frees its entry as soon as it knows the call ended, rather than when the
    // helper ends, so the next read sees the slot. Removal is by ticket, so the helper's
    // `Release` finding nothing to remove is fine.
    let free_entry = |table: &mut Blocked| {
        table.reads.retain(|a| a.ticket != ticket);
        table.changed.notify_all();
    };
    let started = Instant::now();
    loop {
        match rx.recv_timeout(POLL_INTERVAL) {
            Ok(result) => {
                free_entry(&mut lock_blocked(state));
                return stopped_or(result, stop);
            }
            Err(mpsc::RecvTimeoutError::Disconnected) => {
                free_entry(&mut lock_blocked(state));
                return Err(reader_ended());
            }
            Err(mpsc::RecvTimeoutError::Timeout) => {
                let stopping = stop.load(Ordering::SeqCst);
                if !stopping && started.elapsed() < deadline {
                    continue;
                }
                #[cfg(test)]
                testing::run_at_deadline(path);
                let mut table = lock_blocked(state);
                // A result sent since the last poll wins, and a dead reader is not marked.
                match rx.try_recv() {
                    Ok(result) => {
                        free_entry(&mut table);
                        drop(table);
                        return stopped_or(result, stop);
                    }
                    Err(mpsc::TryRecvError::Disconnected) => {
                        free_entry(&mut table);
                        return Err(reader_ended());
                    }
                    // Nothing is buffered, so closing the channel here drops nothing, and a late
                    // send fails inside the helper instead of leaving a result for this thread.
                    Err(mpsc::TryRecvError::Empty) => drop(rx),
                }
                // The helper has not sent, so it has not ended and its entry is still here.
                let entry = table.reads.iter_mut().find(|a| a.ticket == ticket);
                debug_assert!(entry.is_some(), "a running read lost its entry");
                if let Some(entry) = entry {
                    entry.given_up = Some(Instant::now());
                    table.changed.notify_all();
                }
                let blocked = table.reads.iter().filter(|a| a.given_up.is_some()).count();
                let running = table.reads.len() - blocked;
                drop(table);
                return Err(if stopping {
                    debug!("{}: stop requested while reading", path.display());
                    io::Error::new(io::ErrorKind::Interrupted, "stop requested while reading")
                } else {
                    error!(
                        "{}: no result within {deadline:?}, leaving the read blocked ({blocked} blocked reads, {running} running)",
                        path.display()
                    );
                    io::Error::new(
                        io::ErrorKind::TimedOut,
                        format!("no result within {deadline:?}"),
                    )
                });
            }
        }
    }
}

type Job = Box<dyn FnOnce() + Send>;

/// A ready result, unless a stop was requested, which discards it.
fn stopped_or<T>(result: T, stop: &AtomicBool) -> io::Result<T> {
    if stop.load(Ordering::SeqCst) {
        drop(result);
        return Err(io::Error::new(
            io::ErrorKind::Interrupted,
            "stop requested, discarding the result",
        ));
    }
    Ok(result)
}

fn reader_ended() -> io::Error {
    io::Error::other("reader thread ended without a result")
}

#[cfg(test)]
pub(crate) mod testing {
    use super::*;
    use std::cell::Cell;
    use std::marker::PhantomData;

    /// A stalled path and the gate its helper waits on. The gate opens when the [`Stall`] drops.
    static STALLED: Mutex<Vec<(PathBuf, Arc<Gate>)>> = Mutex::new(Vec::new());
    static LINGERING: Mutex<Vec<(PathBuf, mpsc::Sender<()>)>> = Mutex::new(Vec::new());
    type AtDeadline = (PathBuf, Box<dyn FnOnce() + Send>);
    static AT_DEADLINE: Mutex<Vec<AtDeadline>> = Mutex::new(Vec::new());

    thread_local! {
        /// `None`: no forced stop. `Some(n)`: the stop is seen by the check after `n` more checks.
        static FORCED_STOP: Cell<Option<u32>> = const { Cell::new(None) };
    }

    /// Ends the forced stop when dropped, restoring whatever was set before. The forced stop is
    /// thread-local, so the guard is not `Send`: it must drop on the thread that created it.
    #[must_use = "the forced stop ends when the guard drops"]
    pub(crate) struct ForcedStop {
        previous: Option<u32>,
        _not_send: PhantomData<*const ()>,
    }

    impl Drop for ForcedStop {
        fn drop(&mut self) {
            FORCED_STOP.with(|forced| forced.set(self.previous));
        }
    }

    /// Forces a stop on this thread until the guard drops. The process-wide flag is never cleared,
    /// so setting it here would fail the tests running beside this one.
    pub(crate) fn force_stop() -> ForcedStop {
        set(Some(0))
    }

    /// Forces a stop that the checks see only after `checks` more of them, so a test can let setup
    /// pass and stop before a later step. Each call to [`is_requested`] or [`bounded`] is one check.
    pub(crate) fn stop_after(checks: u32) -> ForcedStop {
        set(Some(checks))
    }

    fn set(value: Option<u32>) -> ForcedStop {
        let previous = FORCED_STOP.with(|forced| forced.replace(value));
        ForcedStop {
            previous,
            _not_send: PhantomData,
        }
    }

    pub(super) fn forced_stop() -> bool {
        FORCED_STOP.with(|forced| match forced.get() {
            None => false,
            Some(0) => true,
            Some(n) => {
                forced.set(Some(n - 1));
                false
            }
        })
    }

    /// A closed gate that the helper of a stalled read waits on until the [`Stall`] drops.
    struct Gate {
        open: Mutex<bool>,
        opened: Condvar,
    }

    /// Stalls reads of `path` until the guard drops. The helper thread of each read that starts
    /// meanwhile waits on the gate, so it ends when the guard drops and frees its table entry.
    #[must_use = "the stall ends when the guard drops"]
    pub(crate) struct Stall {
        gate: Arc<Gate>,
    }

    impl Drop for Stall {
        fn drop(&mut self) {
            STALLED
                .lock()
                .unwrap_or_else(PoisonError::into_inner)
                .retain(|(_, gate)| !Arc::ptr_eq(gate, &self.gate));
            *self
                .gate
                .open
                .lock()
                .unwrap_or_else(PoisonError::into_inner) = true;
            self.gate.opened.notify_all();
        }
    }

    pub(crate) fn stall(path: &Path) -> Stall {
        let gate = Arc::new(Gate {
            open: Mutex::new(false),
            opened: Condvar::new(),
        });
        STALLED
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .push((path.to_path_buf(), Arc::clone(&gate)));
        Stall { gate }
    }

    /// Whether a [`Stall`] of `path` is alive.
    pub(crate) fn is_stalled(path: &Path) -> bool {
        STALLED
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .iter()
            .any(|(p, _)| p == path)
    }

    pub(super) fn park_if_stalled(path: &Path) {
        let gate = STALLED
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .iter()
            .find(|(p, _)| p == path)
            .map(|(_, gate)| Arc::clone(gate));
        if let Some(gate) = gate {
            let mut open = gate.open.lock().unwrap_or_else(PoisonError::into_inner);
            while !*open {
                open = gate
                    .opened
                    .wait(open)
                    .unwrap_or_else(PoisonError::into_inner);
            }
        }
    }

    /// Keeps the helper thread of every later read of `path` alive after it sends its result, so a
    /// test can see what the caller freed without waiting on the helper. The receiver gets one
    /// message per helper once its result is sent.
    pub(super) fn linger(path: &Path) -> mpsc::Receiver<()> {
        let (sent_tx, sent_rx) = mpsc::channel();
        LINGERING
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .push((path.to_path_buf(), sent_tx));
        sent_rx
    }

    pub(super) fn park_if_lingering(path: &Path) {
        let sent = LINGERING
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .iter()
            .find(|(p, _)| p == path)
            .map(|(_, sent)| sent.clone());
        if let Some(sent) = sent {
            let _ = sent.send(());
            park_forever();
        }
    }

    /// Runs `hook` once, when a caller reading `path` has seen its deadline or a stop and has not
    /// yet taken the table lock to check for a late result.
    pub(super) fn at_deadline(path: &Path, hook: impl FnOnce() + Send + 'static) {
        AT_DEADLINE
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .push((path.to_path_buf(), Box::new(hook)));
    }

    pub(super) fn run_at_deadline(path: &Path) {
        let hook = {
            let mut hooks = AT_DEADLINE.lock().unwrap_or_else(PoisonError::into_inner);
            hooks
                .iter()
                .position(|(p, _)| p == path)
                .map(|i| hooks.remove(i).1)
        };
        if let Some(hook) = hook {
            hook();
        }
    }

    fn park_forever() -> ! {
        loop {
            thread::park();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Gives up on a call that blocks until the returned sender is used or dropped, and then runs
    /// `after_release`. Returns once the call is running.
    fn abandon(
        state: &'static Mutex<Blocked>,
        path: &Path,
        retry_after: Duration,
        stop: &AtomicBool,
        after_release: impl FnOnce() + Send + 'static,
    ) -> mpsc::Sender<()> {
        let (started_tx, started_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel::<()>();
        let err = bounded_in(
            state,
            path,
            Duration::from_millis(100),
            retry_after,
            stop,
            move || {
                let _ = started_tx.send(());
                let _ = release_rx.recv();
                after_release();
            },
        )
        .unwrap_err();
        started_rx.recv().unwrap();
        assert_eq!(err.kind(), io::ErrorKind::TimedOut, "{err}");
        release_tx
    }

    fn blocked_entries(state: &'static Mutex<Blocked>, path: &Path) -> usize {
        lock_blocked(state)
            .reads
            .iter()
            .filter(|a| a.path == path)
            .count()
    }

    /// Waits until `ready` holds for `state`, rechecking after each change to the table. Fails
    /// with `what` after ten seconds.
    fn wait_until(state: &'static Mutex<Blocked>, what: String, ready: impl Fn(&Blocked) -> bool) {
        let deadline = Instant::now() + Duration::from_secs(10);
        let mut table = lock_blocked(state);
        while !ready(&table) {
            let remaining = deadline.saturating_duration_since(Instant::now());
            assert!(!remaining.is_zero(), "{what}");
            let changed = table.changed;
            table = changed
                .wait_timeout(table, remaining)
                .unwrap_or_else(PoisonError::into_inner)
                .0;
        }
    }

    fn wait_cleared(state: &'static Mutex<Blocked>, path: &Path) {
        wait_until(
            state,
            format!("{} was never cleared", path.display()),
            |table| !table.reads.iter().any(|a| a.path == path),
        );
    }

    /// Reports over its channel whether the test's table was free when it dropped.
    struct DropProbe(&'static Mutex<Blocked>, mpsc::Sender<bool>);

    impl Drop for DropProbe {
        fn drop(&mut self) {
            // The table belongs to one test whose caller has already returned, so only a drop
            // under the lock sees it held.
            let held = matches!(self.0.try_lock(), Err(std::sync::TryLockError::WouldBlock));
            let _ = self.1.send(!held);
        }
    }

    #[test]
    fn a_result_nobody_receives_is_dropped_outside_the_table_lock() {
        let state = table(0);
        let path = Path::new("/unused/late-drop");
        let stop = AtomicBool::new(false);
        let (probe_tx, probe_rx) = mpsc::channel();
        let (started_tx, started_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel();
        let err = bounded_in(
            state,
            path,
            Duration::from_millis(100),
            RETRY_AFTER,
            &stop,
            move || {
                let _ = started_tx.send(());
                let _ = release_rx.recv();
                DropProbe(state, probe_tx)
            },
        )
        .err()
        .unwrap();
        assert_eq!(err.kind(), io::ErrorKind::TimedOut, "{err}");
        started_rx.recv().unwrap();
        release_tx.send(()).unwrap();
        let free = probe_rx.recv_timeout(Duration::from_secs(10)).unwrap();
        assert!(
            free,
            "a result that nobody received dropped under the table lock"
        );
        wait_cleared(state, path);
    }

    #[test]
    fn dropping_a_stall_ends_it() {
        let path = Path::new("/stall-guard");
        let stall = testing::stall(path);
        assert!(testing::is_stalled(path));
        drop(stall);
        assert!(!testing::is_stalled(path), "the stall outlived its guard");
    }

    #[test]
    fn a_stop_already_requested_starts_no_call() {
        let state = table(0);
        let stop = AtomicBool::new(true);
        let ran = Arc::new(AtomicBool::new(false));
        let ran_in_call = Arc::clone(&ran);
        let err = bounded_in(
            state,
            Path::new("/unused"),
            Duration::from_secs(5),
            RETRY_AFTER,
            &stop,
            move || ran_in_call.store(true, Ordering::SeqCst),
        )
        .unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::Interrupted, "{err}");
        assert!(!ran.load(Ordering::SeqCst), "the call must not run");
    }

    #[test]
    fn a_stop_interrupts_a_blocked_call() {
        let state = table(0);
        let path = Path::new("/unused/interrupt");
        let stop = Arc::new(AtomicBool::new(false));
        let (started_tx, started_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel::<()>();
        let raiser = Arc::clone(&stop);
        let raise = thread::spawn(move || {
            started_rx.recv().unwrap();
            raiser.store(true, Ordering::SeqCst);
        });
        let started = Instant::now();
        let err = bounded_in(
            state,
            path,
            Duration::from_secs(30),
            RETRY_AFTER,
            &stop,
            move || {
                let _ = started_tx.send(());
                let _ = release_rx.recv();
            },
        )
        .unwrap_err();
        raise.join().unwrap();
        assert_eq!(err.kind(), io::ErrorKind::Interrupted, "{err}");
        assert!(started.elapsed() < Duration::from_secs(10));
        assert_eq!(
            blocked_entries(state, path),
            1,
            "the blocked call stays recorded"
        );
        release_tx.send(()).unwrap();
        wait_cleared(state, path);
    }

    #[test]
    fn a_result_that_is_ready_when_a_stop_is_seen_is_discarded() {
        let state = table(0);
        let stop = Arc::new(AtomicBool::new(false));
        let raised_by_call = Arc::clone(&stop);
        let err = bounded_in(
            state,
            Path::new("/unused"),
            Duration::from_secs(30),
            RETRY_AFTER,
            &stop,
            move || raised_by_call.store(true, Ordering::SeqCst),
        )
        .unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::Interrupted, "{err}");
    }

    #[test]
    fn a_call_that_panics_clears_its_entry() {
        let state = table(0);
        let path = Path::new("/unused/panics");
        let stop = AtomicBool::new(false);
        let release = abandon(state, path, RETRY_AFTER, &stop, || {
            panic!("the call fails after it was given up")
        });
        assert_eq!(blocked_entries(state, path), 1);
        release.send(()).unwrap();
        wait_cleared(state, path);
    }

    #[test]
    fn a_path_is_refused_while_blocked_and_read_again_once_the_interval_passed() {
        let state = table(0);
        let path = Path::new("/unused/retry");
        let stop = AtomicBool::new(false);
        let release = abandon(state, path, RETRY_AFTER, &stop, || ());

        let err = bounded_in(
            state,
            path,
            Duration::from_secs(30),
            RETRY_AFTER,
            &stop,
            || (),
        )
        .unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::TimedOut, "{err}");
        assert!(err.to_string().contains("still blocked"), "{err}");

        let value = bounded_in(
            state,
            path,
            Duration::from_secs(5),
            Duration::ZERO,
            &stop,
            || 5,
        )
        .unwrap();
        assert_eq!(value, 5);

        release.send(()).unwrap();
        wait_cleared(state, path);
    }

    #[test]
    fn a_path_with_two_blocked_readers_is_refused_until_one_returns() {
        let state = table(0);
        let path = Path::new("/unused/cap");
        let stop = AtomicBool::new(false);
        let releases: Vec<_> = (0..MAX_BLOCKED_PER_PATH)
            .map(|_| abandon(state, path, Duration::ZERO, &stop, || ()))
            .collect();
        assert_eq!(blocked_entries(state, path), MAX_BLOCKED_PER_PATH);

        let err = bounded_in(
            state,
            path,
            Duration::from_secs(30),
            Duration::ZERO,
            &stop,
            || (),
        )
        .unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::TimedOut, "{err}");
        assert!(err.to_string().contains("this path"), "{err}");

        for release in releases {
            release.send(()).unwrap();
        }
        wait_cleared(state, path);
        assert_eq!(
            bounded_in(
                state,
                path,
                Duration::from_secs(5),
                RETRY_AFTER,
                &stop,
                || 1
            )
            .unwrap(),
            1,
            "a path is readable again once its readers returned"
        );
    }

    #[test]
    fn too_many_blocked_readers_refuse_any_path() {
        let blocked = |count: usize| -> Vec<Admitted> {
            (0..count)
                .map(|i| Admitted {
                    path: PathBuf::from(format!("/blocked/{i}")),
                    ticket: u64::MAX,
                    given_up: Some(Instant::now()),
                })
                .collect()
        };
        let other = Path::new("/other");
        assert!(refusal(&blocked(MAX_BLOCKED_TOTAL - 1), other, RETRY_AFTER).is_none());
        let reason = refusal(&blocked(MAX_BLOCKED_TOTAL), other, RETRY_AFTER).unwrap();
        assert!(reason.contains("too many"), "{reason}");
    }

    /// A table holding `reads` blocked reads in flight. Each test makes its own, so its counts are
    /// exact while other tests use the process-wide table. The entries use a ticket no real call
    /// gets, so no [`Release`] removes them.
    fn table(reads: usize) -> &'static Mutex<Blocked> {
        let reads = (0..reads)
            .map(|i| Admitted {
                path: PathBuf::from(format!("/table/{i}")),
                ticket: u64::MAX,
                given_up: Some(Instant::now()),
            })
            .collect();
        // A condvar must only ever wait with one mutex, so the table gets its own rather than the
        // process-wide one that `BLOCKED` waits on.
        Box::leak(Box::new(Mutex::new(Blocked {
            reads,
            changed: Box::leak(Box::new(Condvar::new())),
        })))
    }

    #[test]
    fn a_read_whose_helper_cannot_start_frees_its_slot() {
        let state = table(MAX_BLOCKED_TOTAL - 1);
        let ran = Arc::new(AtomicBool::new(false));
        let flag = Arc::clone(&ran);
        let err = bounded_on(
            state,
            Path::new("/unused/no-helper"),
            Duration::from_secs(5),
            RETRY_AFTER,
            &AtomicBool::new(false),
            |_job| Err(io::Error::other("no threads left")),
            move || flag.store(true, Ordering::SeqCst),
        )
        .unwrap_err();
        assert!(err.to_string().contains("no threads left"), "{err}");
        assert!(!ran.load(Ordering::SeqCst), "the call ran without a helper");
        assert_eq!(
            lock_blocked(state).reads.len(),
            MAX_BLOCKED_TOTAL - 1,
            "a read whose helper never started kept its slot"
        );
    }

    #[test]
    fn a_result_that_lands_at_the_deadline_frees_its_slot_before_it_returns() {
        let state = table(MAX_BLOCKED_TOTAL - 1);
        let path = Path::new("/unused/at-deadline");
        // The helper never ends, so only the caller can free the slot.
        let sent = testing::linger(path);
        let (release_tx, release_rx) = mpsc::channel::<()>();
        // The call returns only once the caller has seen the deadline, and the caller checks for
        // a result only once it is sent, so the caller takes it from the check under the lock.
        testing::at_deadline(path, move || {
            release_tx.send(()).unwrap();
            sent.recv_timeout(Duration::from_secs(10)).unwrap();
        });
        let value = bounded_in(
            state,
            path,
            Duration::from_millis(50),
            RETRY_AFTER,
            &AtomicBool::new(false),
            move || {
                let _ = release_rx.recv();
                7
            },
        )
        .unwrap();
        assert_eq!(value, 7);
        assert_eq!(
            lock_blocked(state).reads.len(),
            MAX_BLOCKED_TOTAL - 1,
            "a result taken at the deadline kept its slot"
        );
    }

    #[test]
    fn running_reads_count_toward_the_path_and_total_limits() {
        let state = table(MAX_BLOCKED_TOTAL - MAX_BLOCKED_PER_PATH);
        let path = Path::new("/unused/running");
        let (started_tx, started_rx) = mpsc::channel();
        let mut releases = Vec::new();
        let mut readers = Vec::new();
        for _ in 0..MAX_BLOCKED_PER_PATH {
            let (release_tx, release_rx) = mpsc::channel::<()>();
            let started_tx = started_tx.clone();
            readers.push(thread::spawn(move || {
                bounded_in(
                    state,
                    path,
                    Duration::from_secs(30),
                    RETRY_AFTER,
                    &AtomicBool::new(false),
                    move || {
                        let _ = started_tx.send(());
                        let _ = release_rx.recv();
                    },
                )
            }));
            releases.push(release_tx);
        }
        for _ in 0..MAX_BLOCKED_PER_PATH {
            started_rx.recv_timeout(Duration::from_secs(10)).unwrap();
        }

        for (other, reason) in [
            (path, "this path"),
            (Path::new("/unused/other"), "too many"),
        ] {
            let ran = Arc::new(AtomicBool::new(false));
            let flag = Arc::clone(&ran);
            let err = bounded_in(
                state,
                other,
                Duration::from_secs(30),
                RETRY_AFTER,
                &AtomicBool::new(false),
                move || flag.store(true, Ordering::SeqCst),
            )
            .unwrap_err();
            assert_eq!(err.kind(), io::ErrorKind::TimedOut, "{err}");
            assert!(err.to_string().contains(reason), "{err}");
            assert!(
                !ran.load(Ordering::SeqCst),
                "a read ran past the running ones"
            );
        }

        drop(releases);
        for reader in readers {
            reader.join().unwrap().unwrap();
        }
        assert_eq!(
            lock_blocked(state).reads.len(),
            MAX_BLOCKED_TOTAL - MAX_BLOCKED_PER_PATH
        );
    }

    #[test]
    fn a_finished_read_frees_its_slot_before_it_returns() {
        let state = table(MAX_BLOCKED_TOTAL - 1);
        let path = Path::new("/unused/lingering");
        // The helper never ends, so only the caller can free the slot.
        testing::linger(path);
        let value = bounded_in(
            state,
            path,
            Duration::from_secs(5),
            RETRY_AFTER,
            &AtomicBool::new(false),
            || 7,
        )
        .unwrap();
        assert_eq!(value, 7);
        assert_eq!(
            lock_blocked(state).reads.len(),
            MAX_BLOCKED_TOTAL - 1,
            "the finished read kept its slot"
        );
        assert_eq!(
            bounded_in(
                state,
                Path::new("/unused/after-lingering"),
                Duration::from_secs(5),
                RETRY_AFTER,
                &AtomicBool::new(false),
                || 8,
            )
            .unwrap(),
            8,
            "the next read must fit in the freed slot"
        );
    }
}
