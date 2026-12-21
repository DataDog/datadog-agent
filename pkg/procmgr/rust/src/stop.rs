// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Early stop state and deadline-bounded filesystem calls. The calls run on helper threads so the
//! caller can observe the deadline and stop flag. Config-gate reads and path conditions use them
//! too.
//!
//! Refusals are keyed by the literal path, so a symlink to the same file is a different path.
//! Stdio files opened for a spawn are closed through the detached discard path (or leaked if
//! capacity is full or no thread can start), so closing them never blocks the manager thread.

use std::io;
use std::path::{Path, PathBuf};
#[cfg(unix)]
use std::sync::atomic::AtomicI32;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Condvar, Mutex, MutexGuard, PoisonError, mpsc};
use std::thread;
use std::time::{Duration, Instant};

use log::{debug, error};

/// Set by the early SIGTERM and SIGINT handler, which tokio's handler chains to (on Unix), and by
/// the Windows service stop and console control handlers. Never cleared, so it outlives any one
/// `ProcessManager` run.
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

/// Records a stop request and returns whether this call was the first. Only an atomic swap, so
/// it is safe inside a service stop or console control handler.
#[cfg(not(unix))]
pub(crate) fn request_stop() -> bool {
    !STOP.swap(true, Ordering::SeqCst)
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

/// Name of the recorded stop request, or `None` if no stop was recorded.
#[cfg(not(unix))]
pub(crate) fn recorded_stop() -> Option<&'static str> {
    STOP.load(Ordering::SeqCst).then_some("stop request")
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

/// How long a read waits for a discard of its own path to finish before it is refused. Only a
/// same-path discard in flight earns this wait. Every other refusal is immediate.
const ADMIT_WAIT: Duration = Duration::from_millis(100);

/// Refusal for a path that already has reads or discards in flight.
const PATH_IN_FLIGHT: &str =
    "earlier reads or discards of this path are still in flight, not starting another";

/// An admitted read. `ticket` keeps [`Release`] from removing another call's entry for the same
/// path. `given_up` is `None` while the caller still waits for the result.
struct Admitted {
    path: PathBuf,
    ticket: u64,
    given_up: Option<Instant>,
}

#[cfg_attr(test, derive(Clone))]
struct Discard {
    ticket: u64,
    files: Vec<PathBuf>,
}

/// Reads and discards in flight, under one lock, so concurrent admissions see the same total.
struct Blocked {
    /// Reads from admission until the caller takes the result, or, for a read the caller gave up
    /// on, until its helper thread ends.
    reads: Vec<Admitted>,
    discards: Vec<Discard>,
    /// Notified after each change to `reads` or `discards`. `admit` and tests wait on it instead
    /// of polling. Each table owns its condvar, since a condvar must only wait with one mutex.
    changed: &'static Condvar,
}

static CHANGED: Condvar = Condvar::new();
static BLOCKED: Mutex<Blocked> = Mutex::new(Blocked {
    reads: Vec::new(),
    discards: Vec::new(),
    changed: &CHANGED,
});
static NEXT_TICKET: AtomicU64 = AtomicU64::new(0);

/// Removes the call's entry when its helper thread ends without delivering a result (panic,
/// caller timeout, or failed spawn). Disarmed on a successful send so the caller keeps the slot
/// until `stopped_or` frees or converts it.
struct Release {
    state: &'static Mutex<Blocked>,
    ticket: u64,
    armed: bool,
}

impl Drop for Release {
    fn drop(&mut self) {
        if !self.armed {
            return;
        }
        let mut table = lock_blocked(self.state);
        table.reads.retain(|a| a.ticket != self.ticket);
        table.changed.notify_all();
    }
}

/// Reads a regular file under [`bounded`]. A FIFO, device, or directory is refused without
/// waiting for a writer, so it cannot stall a spawn or hold a helper thread.
pub(crate) fn read_to_string(path: &Path) -> io::Result<String> {
    let owned = path.to_path_buf();
    bounded(path, move || read_regular_file(&owned))?
}

/// Reads `path` only when it is a regular file, checked by path and again on the open handle.
pub(crate) fn read_regular_file(path: &Path) -> io::Result<String> {
    if !std::fs::metadata(path)?.is_file() {
        return Err(not_regular_file());
    }
    read_open_file(path)
}

/// Opens `path` and reads it if the opened handle is a regular file.
pub(crate) fn read_open_file(path: &Path) -> io::Result<String> {
    use std::io::Read;
    let mut file = open_regular_file(path)?;
    if !file.metadata()?.is_file() {
        return Err(not_regular_file());
    }
    #[cfg(unix)]
    crate::platform::clear_nonblock(&file)?;
    let mut contents = String::new();
    file.read_to_string(&mut contents)?;
    Ok(contents)
}

fn not_regular_file() -> io::Error {
    io::Error::new(io::ErrorKind::InvalidInput, "not a regular file")
}

/// On Unix the open is nonblocking, so a FIFO is refused without waiting for a writer. `O_NOCTTY`
/// keeps a terminal from becoming the controlling terminal. A file under another process's lease
/// fails with `EWOULDBLOCK`.
#[cfg(unix)]
fn open_regular_file(path: &Path) -> io::Result<std::fs::File> {
    use std::os::unix::fs::OpenOptionsExt;
    std::fs::OpenOptions::new()
        .read(true)
        .custom_flags(nix::libc::O_NONBLOCK | nix::libc::O_NOCTTY)
        .open(path)
}

#[cfg(not(unix))]
fn open_regular_file(path: &Path) -> io::Result<std::fs::File> {
    std::fs::File::open(path)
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
/// A result that is ready when a stop is seen is closed on a detached thread that counts against
/// the same limits, or leaked if the limits are full or the thread cannot start. The error does
/// not name the path.
pub(crate) fn bounded<T: Send + 'static>(
    path: &Path,
    op: impl FnOnce() -> T + Send + 'static,
) -> io::Result<T> {
    // Recorded before any check, so an attempt that a stop refuses still counts. A test can then
    // see that code tried to read a gate, not only that a read completed.
    #[cfg(test)]
    testing::record_read(path);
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

fn total_full(reads: usize, discards: usize) -> bool {
    reads + discards >= MAX_BLOCKED_TOTAL
}

fn discards_for(discards: &[Discard], path: &Path) -> usize {
    discards
        .iter()
        .filter(|discard| discard.files.iter().any(|file| file == path))
        .count()
}

fn refusal(
    reads: &[Admitted],
    path: &Path,
    retry_after: Duration,
    discards: &[Discard],
) -> Option<&'static str> {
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
    if for_path + discards_for(discards, path) >= MAX_BLOCKED_PER_PATH {
        return Some(PATH_IN_FLIGHT);
    }
    if total_full(reads.len(), discards.len()) {
        return Some("too many reads and discards are in flight, not starting another");
    }
    None
}

struct Timing {
    deadline: Duration,
    retry_after: Duration,
    admit_wait: Duration,
}

/// Admits a read of `path` unless [`refusal`] refuses it. The check and the entry happen under one
/// lock, so concurrent reads and discards cannot all pass the check and overfill the table.
///
/// A refusal caused by a discard of the same path waits up to `admit_wait` for that discard to
/// finish, since a close on a healthy mount finishes in microseconds. The wait ends early on a stop.
/// Every other refusal returns at once. `on_wait` runs while the table lock is held, so it must not
/// lock the table.
fn admit(
    state: &'static Mutex<Blocked>,
    path: &Path,
    retry_after: Duration,
    admit_wait: Duration,
    ticket: u64,
    stop: &AtomicBool,
    mut on_wait: impl FnMut(),
) -> Result<(), &'static str> {
    let started = Instant::now();
    let mut table = lock_blocked(state);
    while let Some(reason) = refusal(&table.reads, path, retry_after, &table.discards) {
        let waits_for_discard = reason == PATH_IN_FLIGHT && discards_for(&table.discards, path) > 0;
        let Some(remaining) = admit_wait.checked_sub(started.elapsed()) else {
            return Err(reason);
        };
        if !waits_for_discard || remaining.is_zero() || stop.load(Ordering::SeqCst) {
            return Err(reason);
        }
        on_wait();
        // `release_discard` notifies `changed`, so a finishing close wakes this wait. The poll
        // interval bounds how long a stop waits to be seen.
        let changed = table.changed;
        table = changed
            .wait_timeout(table, POLL_INTERVAL.min(remaining))
            .unwrap_or_else(PoisonError::into_inner)
            .0;
    }
    if stop.load(Ordering::SeqCst) {
        return Err("stop requested, not reading");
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
        Timing {
            deadline,
            retry_after,
            admit_wait: ADMIT_WAIT,
        },
        stop,
        spawn_named("fs-call"),
        || (),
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

/// The body of [`bounded_in`], with the helper spawn and admit-wait hook passed in for tests.
fn bounded_on<T: Send + 'static>(
    state: &'static Mutex<Blocked>,
    path: &Path,
    timing: Timing,
    stop: &AtomicBool,
    spawn: impl FnOnce(Job) -> io::Result<()>,
    on_wait: impl FnMut(),
    op: impl FnOnce() -> T + Send + 'static,
) -> io::Result<T> {
    if stop.load(Ordering::SeqCst) {
        return Err(io::Error::new(
            io::ErrorKind::Interrupted,
            "stop requested, not reading",
        ));
    }
    let ticket = NEXT_TICKET.fetch_add(1, Ordering::SeqCst);
    if let Err(reason) = admit(
        state,
        path,
        timing.retry_after,
        timing.admit_wait,
        ticket,
        stop,
        on_wait,
    ) {
        if stop.load(Ordering::SeqCst) {
            return Err(io::Error::new(
                io::ErrorKind::Interrupted,
                "stop requested, not reading",
            ));
        }
        return Err(io::Error::new(io::ErrorKind::TimedOut, reason));
    }
    // Moved into the helper, so a spawn that fails drops it with the job and frees the entry.
    let release = Release {
        state,
        ticket,
        armed: true,
    };

    let (tx, rx) = mpsc::channel();
    #[cfg(test)]
    let test_path = path.to_path_buf();
    spawn(Box::new(move || {
        let mut release = release;
        // Declared after the guard, so a panic in `op` drops the sender first.
        let tx = tx;
        #[cfg(test)]
        testing::park_if_stalled(&test_path);
        let result = op();
        // Held across the send, so a caller giving up cannot mark an entry for a finished call.
        let table = lock_blocked(state);
        let sent = tx.send(result);
        if sent.is_ok() {
            release.armed = false;
        }
        drop(table);
        // Dropped outside the lock, since closing a file can block.
        drop(sent);
        #[cfg(test)]
        testing::park_if_lingering(&test_path);
    }))?;

    // Frees the entry when the helper disconnects without delivering a result. On `Ok(result)`,
    // the helper disarmed `Release` and `stopped_or` frees or converts the slot under the lock.
    let free_entry = |table: &mut Blocked| {
        table.reads.retain(|a| a.ticket != ticket);
        table.changed.notify_all();
    };
    let deadline = timing.deadline;
    let started = Instant::now();
    loop {
        match rx.recv_timeout(POLL_INTERVAL) {
            Ok(result) => {
                return stopped_or(
                    state,
                    lock_blocked(state),
                    ticket,
                    path,
                    result,
                    stop,
                    spawn_named("fs-discard"),
                );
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
                let mut table = lock_blocked(state);
                // A result sent since the last poll wins, and a dead reader is not marked.
                match rx.try_recv() {
                    Ok(result) => {
                        return stopped_or(
                            state,
                            table,
                            ticket,
                            path,
                            result,
                            stop,
                            spawn_named("fs-discard"),
                        );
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
                let discards = table.discards.len();
                drop(table);
                return Err(if stopping {
                    debug!("{}: stop requested while reading", path.display());
                    io::Error::new(io::ErrorKind::Interrupted, "stop requested while reading")
                } else {
                    error!(
                        "{}: no result within {deadline:?}, leaving the read blocked ({blocked} blocked reads, {running} running, {discards} discards in flight)",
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

/// Drops `value` on a detached thread, for a value whose drop can block (stdio files on a stalled
/// mount). The caller never runs the drop itself. When reads and discards already fill
/// [`MAX_BLOCKED_TOTAL`], the reads and discards of one of its files already fill
/// [`MAX_BLOCKED_PER_PATH`], or no thread can start, the value is leaked instead, which keeps its
/// descriptor or handle open until the process exits.
///
/// `files` names the files the value holds, so a discard counts toward [`MAX_BLOCKED_PER_PATH`] for
/// each of them, the same as a read of that path.
pub(crate) fn drop_detached<T: Send + 'static>(files: &[&Path], value: T) {
    #[cfg(test)]
    testing::note_detached(std::any::type_name::<T>(), files);
    let files: Vec<PathBuf> = files.iter().map(|file| file.to_path_buf()).collect();
    let reserved = reserve_discard_locked(&mut lock_blocked(&BLOCKED), &files);
    detach_with(&BLOCKED, files, value, reserved, spawn_named("fs-discard"));
}

fn reserve_discard_locked(table: &mut Blocked, files: &[PathBuf]) -> Result<u64, &'static str> {
    if total_full(table.reads.len(), table.discards.len()) {
        return Err("too many reads and discards are in flight");
    }
    let path_full = files.iter().any(|file| {
        let reads = table.reads.iter().filter(|a| a.path == *file).count();
        reads + discards_for(&table.discards, file) >= MAX_BLOCKED_PER_PATH
    });
    if path_full {
        return Err("earlier reads or discards of this path are still in flight");
    }
    let ticket = NEXT_TICKET.fetch_add(1, Ordering::SeqCst);
    table.discards.push(Discard {
        ticket,
        files: files.to_vec(),
    });
    table.changed.notify_all();
    Ok(ticket)
}

fn release_discard(state: &'static Mutex<Blocked>, ticket: u64) {
    let mut table = lock_blocked(state);
    match table.discards.iter().position(|held| held.ticket == ticket) {
        Some(index) => {
            table.discards.swap_remove(index);
        }
        None => debug_assert!(false, "a discard slot was released twice"),
    }
    table.changed.notify_all();
}

struct DiscardRelease(&'static Mutex<Blocked>, u64);

impl Drop for DiscardRelease {
    fn drop(&mut self) {
        release_discard(self.0, self.1);
    }
}

type Job = Box<dyn FnOnce() + Send>;

fn detach_with<T: Send + 'static>(
    state: &'static Mutex<Blocked>,
    files: Vec<PathBuf>,
    value: T,
    reserved: Result<u64, &'static str>,
    spawn: impl FnOnce(Job) -> io::Result<()>,
) {
    let ticket = match reserved {
        Ok(ticket) => ticket,
        Err(reason) => {
            std::mem::forget(value);
            let paths: Vec<_> = files
                .iter()
                .map(|file| file.display().to_string())
                .collect();
            error!(
                "{reason} ({}), leaking a value instead of closing it here",
                paths.join(", ")
            );
            return;
        }
    };
    let release = DiscardRelease(state, ticket);
    let slot = Arc::new(Mutex::new(Some(value)));
    let job_slot = Arc::clone(&slot);
    let job: Job = Box::new(move || {
        let _release = release;
        let value = job_slot
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .take();
        drop(value);
    });
    if let Err(err) = spawn(job) {
        let value = slot.lock().unwrap_or_else(PoisonError::into_inner).take();
        if let Some(value) = value {
            std::mem::forget(value);
            let paths: Vec<_> = files
                .iter()
                .map(|file| file.display().to_string())
                .collect();
            error!(
                "could not start a thread to close a value ({}): {err}, leaking it instead",
                paths.join(", ")
            );
        }
    }
}

/// Frees the read's entry and returns `result`, unless a stop was requested, which converts the
/// slot into a discard reservation and closes `result` off this thread.
fn stopped_or<T: Send + 'static>(
    state: &'static Mutex<Blocked>,
    mut table: MutexGuard<'static, Blocked>,
    ticket: u64,
    path: &Path,
    result: T,
    stop: &AtomicBool,
    spawn: impl FnOnce(Job) -> io::Result<()>,
) -> io::Result<T> {
    table.reads.retain(|a| a.ticket != ticket);
    if stop.load(Ordering::SeqCst) {
        let files = vec![path.to_path_buf()];
        let reserved = reserve_discard_locked(&mut table, &files);
        table.changed.notify_all();
        drop(table);
        detach_with(state, files, result, reserved, spawn);
        return Err(io::Error::new(
            io::ErrorKind::Interrupted,
            "stop requested, discarding the result",
        ));
    }
    table.changed.notify_all();
    drop(table);
    Ok(result)
}

fn reader_ended() -> io::Error {
    io::Error::other("reader thread ended without a result")
}

#[cfg(test)]
pub(crate) mod testing {
    use super::*;
    use std::cell::Cell;
    use std::cell::RefCell;
    use std::marker::PhantomData;

    /// A stalled path and the gate its helper waits on. The gate opens when the [`Stall`] drops.
    static STALLED: Mutex<Vec<(PathBuf, Arc<Gate>)>> = Mutex::new(Vec::new());
    static READS: Mutex<Vec<PathBuf>> = Mutex::new(Vec::new());
    static LINGERING: Mutex<Vec<(PathBuf, mpsc::Sender<()>)>> = Mutex::new(Vec::new());

    thread_local! {
        /// `None`: no forced stop. `Some(n)`: the stop is seen by the check after `n` more checks.
        static FORCED_STOP: Cell<Option<u32>> = const { Cell::new(None) };
        /// The type name and files of each value passed to [`drop_detached`] on this thread
        /// (including values that are leaked instead of closed on a thread), while a
        /// [`DetachedValues`] guard is alive. [`stopped_or`] does not pass through here.
        static DETACHED: RefCell<Option<Vec<Detached>>> = const { RefCell::new(None) };
    }

    /// One value passed to [`drop_detached`]: its type name and the files it holds.
    #[derive(Clone)]
    pub(crate) struct Detached {
        pub(crate) name: &'static str,
        pub(crate) files: Vec<PathBuf>,
    }

    /// Records every value this thread passes to [`drop_detached`] (including values that end
    /// up leaked) until it drops. Thread-local, so tests running beside this one do not add to it.
    #[must_use = "recording stops when the guard drops"]
    pub(crate) struct DetachedValues {
        previous: Option<Vec<Detached>>,
        _not_send: PhantomData<*const ()>,
    }

    impl DetachedValues {
        /// Values detached so far, in order.
        pub(crate) fn values(&self) -> Vec<Detached> {
            DETACHED.with(|detached| detached.borrow().clone().unwrap_or_default())
        }

        /// Type names of the values detached so far, in order.
        pub(crate) fn names(&self) -> Vec<&'static str> {
            self.values().into_iter().map(|value| value.name).collect()
        }
    }

    /// Restores whatever recording was set before, like [`ForcedStop`].
    impl Drop for DetachedValues {
        fn drop(&mut self) {
            let previous = self.previous.take();
            DETACHED.with(|detached| *detached.borrow_mut() = previous);
        }
    }

    pub(crate) fn record_detached() -> DetachedValues {
        let previous = DETACHED.with(|detached| detached.borrow_mut().replace(Vec::new()));
        DetachedValues {
            previous,
            _not_send: PhantomData,
        }
    }

    pub(super) fn note_detached(name: &'static str, files: &[&Path]) {
        DETACHED.with(|detached| {
            if let Some(values) = detached.borrow_mut().as_mut() {
                values.push(Detached {
                    name,
                    files: files.iter().map(|file| file.to_path_buf()).collect(),
                });
            }
        });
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
    /// The last guard for a path waits up to 10 s for readers of the path to leave the global
    /// table and panics if any remain.
    #[must_use = "the stall ends when the guard drops"]
    pub(crate) struct Stall {
        path: PathBuf,
        gate: Arc<Gate>,
    }

    impl Drop for Stall {
        fn drop(&mut self) {
            let still_stalled = {
                let mut stalled = STALLED.lock().unwrap_or_else(PoisonError::into_inner);
                stalled.retain(|(_, gate)| !Arc::ptr_eq(gate, &self.gate));
                stalled.iter().any(|(p, _)| *p == self.path)
            };
            *self
                .gate
                .open
                .lock()
                .unwrap_or_else(PoisonError::into_inner) = true;
            self.gate.opened.notify_all();
            if still_stalled {
                return;
            }
            let leaked = CHANGED
                .wait_timeout_while(lock_blocked(&BLOCKED), Duration::from_secs(10), |blocked| {
                    blocked.reads.iter().any(|a| a.path == self.path)
                })
                .unwrap_or_else(PoisonError::into_inner)
                .0
                .reads
                .iter()
                .any(|a| a.path == self.path);
            assert!(
                !leaked || thread::panicking(),
                "a stalled read of {} did not return within 10 s and is still blocked",
                self.path.display()
            );
        }
    }

    /// True while `BLOCKED` holds a given-up read for `path`, showing that a stalled call timed out
    /// rather than failing normally.
    pub(crate) fn has_given_up_read(path: &Path) -> bool {
        lock_blocked(&BLOCKED)
            .reads
            .iter()
            .any(|admitted| admitted.path == path && admitted.given_up.is_some())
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
        Stall {
            path: path.to_path_buf(),
            gate,
        }
    }

    /// Number of reads of `path` recorded by [`record_read`].
    pub(crate) fn reads_of(path: &Path) -> usize {
        READS
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .iter()
            .filter(|p| p.as_path() == path)
            .count()
    }

    /// Records a read of `path`, on the caller's thread, before the read thread starts.
    pub(super) fn record_read(path: &Path) {
        READS
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .push(path.to_path_buf());
    }

    /// Parks the calling thread while `path` is stalled.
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

    fn park_forever() -> ! {
        loop {
            thread::park();
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn reserve_discard(
        state: &'static Mutex<Blocked>,
        files: &[PathBuf],
    ) -> Result<u64, &'static str> {
        reserve_discard_locked(&mut lock_blocked(state), files)
    }

    fn detach<T: Send + 'static>(
        files: &[&Path],
        value: T,
        state: &'static Mutex<Blocked>,
        spawn: impl FnOnce(Job) -> io::Result<()>,
    ) {
        let files: Vec<PathBuf> = files.iter().map(|file| file.to_path_buf()).collect();
        let reserved = reserve_discard(state, &files);
        detach_with(state, files, value, reserved, spawn);
    }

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

    #[test]
    fn a_stopped_result_is_counted_against_the_table_it_runs_on() {
        let state = table(0, MAX_BLOCKED_TOTAL);
        let closed = Arc::new(AtomicBool::new(false));
        let err = stopped_or(
            state,
            lock_blocked(state),
            u64::MAX - 1,
            Path::new("/probe"),
            Closed(Arc::clone(&closed)),
            &AtomicBool::new(true),
            |_job| panic!("a full table must not start a discard thread"),
        )
        .err()
        .unwrap();
        assert_eq!(err.kind(), io::ErrorKind::Interrupted, "{err}");
        assert!(
            !closed.load(Ordering::SeqCst),
            "a refused discard closed the value"
        );
        assert_eq!(lock_blocked(state).discards.len(), MAX_BLOCKED_TOTAL);
    }

    #[test]
    fn a_stop_already_requested_starts_no_call() {
        let state = table(0, 0);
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

    #[cfg(unix)]
    #[test]
    fn read_to_string_refuses_a_fifo_without_waiting_for_a_writer() {
        let dir = tempfile::tempdir().unwrap();
        let fifo = dir.path().join("env.fifo");
        crate::test_helpers::make_fifo(&fifo);
        let (tx, rx) = std::sync::mpsc::channel();
        std::thread::spawn(move || {
            let _ = tx.send(read_to_string(&fifo));
        });
        let err = rx
            .recv_timeout(std::time::Duration::from_secs(5))
            .expect("reading a FIFO must not wait for a writer")
            .unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidInput, "{err}");
    }

    #[test]
    fn a_stop_interrupts_a_blocked_call() {
        let state = table(0, 0);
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
        let state = table(0, 0);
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
        wait_until(
            state,
            "the stopped read never released its slots".into(),
            |table| table.reads.is_empty() && table.discards.is_empty(),
        );
    }

    #[test]
    fn a_call_that_panics_clears_its_entry() {
        let state = table(0, 0);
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
        let state = table(0, 0);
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
    fn discards_count_toward_the_same_total_as_reads() {
        let blocked = |count: usize| -> Vec<Admitted> {
            (0..count)
                .map(|i| Admitted {
                    path: PathBuf::from(format!("/blocked/{i}")),
                    ticket: u64::MAX,
                    given_up: Some(Instant::now()),
                })
                .collect()
        };
        let one_discard = vec![Discard {
            ticket: u64::MAX,
            files: vec![PathBuf::from("/discarded/0")],
        }];
        let other = Path::new("/other");
        assert!(total_full(MAX_BLOCKED_TOTAL - 1, 1));
        assert!(!total_full(MAX_BLOCKED_TOTAL - 2, 1));
        assert!(total_full(0, MAX_BLOCKED_TOTAL));
        assert!(
            refusal(
                &blocked(MAX_BLOCKED_TOTAL - 1),
                other,
                RETRY_AFTER,
                &one_discard
            )
            .is_some()
        );
        assert!(
            refusal(
                &blocked(MAX_BLOCKED_TOTAL - 2),
                other,
                RETRY_AFTER,
                &one_discard
            )
            .is_none()
        );
    }

    #[test]
    fn discards_share_the_per_path_limit_with_reads() {
        let path = Path::new("/shared");
        let discard = |files: &[&str]| Discard {
            ticket: u64::MAX,
            files: files.iter().map(PathBuf::from).collect(),
        };
        let one_read = vec![Admitted {
            path: path.to_path_buf(),
            ticket: u64::MAX,
            given_up: None,
        }];
        let one_discard = vec![discard(&["/shared"])];
        assert!(refusal(&one_read, path, RETRY_AFTER, &one_discard).is_some());
        assert!(refusal(&[], path, RETRY_AFTER, &one_discard).is_none());
        let two_files = vec![discard(&["/other", "/shared"])];
        assert!(refusal(&[], path, RETRY_AFTER, &two_files).is_none());
        assert!(refusal(&[], Path::new("/other"), RETRY_AFTER, &two_files).is_none());
        let two_discards = vec![discard(&["/shared"]), discard(&["/shared", "/other"])];
        assert!(refusal(&[], path, RETRY_AFTER, &two_discards).is_some());
        assert!(refusal(&[], Path::new("/other"), RETRY_AFTER, &two_discards).is_none());
    }

    /// Holds a discard of `path` in the table, as a stalled close would, and returns its ticket.
    fn push_discard(state: &'static Mutex<Blocked>, path: &Path) -> u64 {
        let ticket = NEXT_TICKET.fetch_add(1, Ordering::SeqCst);
        lock_blocked(state).discards.push(Discard {
            ticket,
            files: vec![path.to_path_buf()],
        });
        ticket
    }

    /// A table holding `reads` blocked reads and `discards` discards in flight.
    fn table(reads: usize, discards: usize) -> &'static Mutex<Blocked> {
        let reads = (0..reads)
            .map(|i| Admitted {
                path: PathBuf::from(format!("/table/{i}")),
                ticket: u64::MAX,
                given_up: Some(Instant::now()),
            })
            .collect();
        let discards = (0..discards)
            .map(|i| Discard {
                ticket: u64::MAX,
                files: vec![PathBuf::from(format!("/table-discard/{i}"))],
            })
            .collect();
        // A condvar must only ever wait with one mutex, so the table gets its own rather than the
        // process-wide one that `BLOCKED` waits on.
        Box::leak(Box::new(Mutex::new(Blocked {
            reads,
            discards,
            changed: Box::leak(Box::new(Condvar::new())),
        })))
    }

    fn wait_for_reads(state: &'static Mutex<Blocked>, count: usize) {
        wait_until(
            state,
            format!("the table never held {count} reads"),
            |table| table.reads.len() == count,
        );
    }

    #[test]
    fn a_running_read_holds_its_slot_so_a_discard_cannot_take_it() {
        let state = table(MAX_BLOCKED_TOTAL - 1, 0);
        let closed = Arc::new(AtomicBool::new(false));
        let started = Arc::new(AtomicBool::new(false));
        let (closed_in_call, started_in_call) = (Arc::clone(&closed), Arc::clone(&started));
        let (tried_tx, tried_rx) = mpsc::channel();
        let (release_tx, release_rx) = mpsc::channel::<()>();
        let stop = Arc::new(AtomicBool::new(false));
        let stop_for_reader = Arc::clone(&stop);
        let reader = thread::spawn(move || {
            bounded_in(
                state,
                Path::new("/unused/held-slot"),
                Duration::from_secs(30),
                RETRY_AFTER,
                &stop_for_reader,
                move || {
                    detach(
                        &[Path::new("/discard")],
                        Closed(closed_in_call),
                        state,
                        |job| {
                            started_in_call.store(true, Ordering::SeqCst);
                            job();
                            Ok(())
                        },
                    );
                    let _ = tried_tx.send(());
                    let _ = release_rx.recv();
                },
            )
        });
        tried_rx.recv_timeout(Duration::from_secs(10)).unwrap();
        {
            let table = lock_blocked(state);
            assert_eq!(table.reads.len(), MAX_BLOCKED_TOTAL);
            assert!(
                table.reads.iter().any(|a| a.given_up.is_none()),
                "the read was given up before the discard was tried"
            );
            assert_eq!(table.discards.len(), 0);
        }
        assert!(
            !started.load(Ordering::SeqCst),
            "a discard took the slot of a running read"
        );
        assert!(
            !closed.load(Ordering::SeqCst),
            "the refused value was closed"
        );

        stop.store(true, Ordering::SeqCst);
        let err = reader.join().unwrap().unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::Interrupted, "{err}");
        assert_eq!(lock_blocked(state).reads.len(), MAX_BLOCKED_TOTAL);
        drop(release_tx);
        wait_for_reads(state, MAX_BLOCKED_TOTAL - 1);
    }

    #[test]
    fn a_read_whose_helper_cannot_start_frees_its_slot() {
        let state = table(MAX_BLOCKED_TOTAL - 1, 0);
        let ran = Arc::new(AtomicBool::new(false));
        let flag = Arc::clone(&ran);
        let err = bounded_on(
            state,
            Path::new("/unused/no-helper"),
            Timing {
                deadline: Duration::from_secs(5),
                retry_after: RETRY_AFTER,
                admit_wait: ADMIT_WAIT,
            },
            &AtomicBool::new(false),
            |_job| Err(io::Error::other("no threads left")),
            || (),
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
    fn running_reads_count_toward_the_path_and_total_limits() {
        let state = table(MAX_BLOCKED_TOTAL - MAX_BLOCKED_PER_PATH, 0);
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
        let state = table(MAX_BLOCKED_TOTAL - 1, 0);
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

    #[test]
    fn a_read_is_refused_when_reads_and_discards_fill_the_total() {
        for state in [table(0, MAX_BLOCKED_TOTAL), table(MAX_BLOCKED_TOTAL, 0)] {
            let ran = Arc::new(AtomicBool::new(false));
            let flag = Arc::clone(&ran);
            let err = bounded_in(
                state,
                Path::new("/unused/total-wiring"),
                CALL_DEADLINE,
                RETRY_AFTER,
                &AtomicBool::new(false),
                move || flag.store(true, Ordering::SeqCst),
            )
            .unwrap_err();
            assert_eq!(err.kind(), io::ErrorKind::TimedOut, "{err}");
            assert!(err.to_string().contains("too many"), "{err}");
            assert!(!ran.load(Ordering::SeqCst), "the read ran past the total");
        }
    }

    struct Closed(Arc<AtomicBool>);

    impl Drop for Closed {
        fn drop(&mut self) {
            self.0.store(true, Ordering::SeqCst);
        }
    }

    struct StalledClose(mpsc::Receiver<()>);

    impl Drop for StalledClose {
        fn drop(&mut self) {
            let _ = self.0.recv();
        }
    }

    struct PanicOnClose;

    impl Drop for PanicOnClose {
        fn drop(&mut self) {
            panic!("close failed");
        }
    }

    #[test]
    fn a_discard_is_refused_once_reads_and_discards_fill_the_total() {
        let state = table(MAX_BLOCKED_TOTAL - 1, 0);
        let mut running = Vec::new();
        let first = Arc::new(AtomicBool::new(false));
        detach(
            &[Path::new("/discard")],
            Closed(Arc::clone(&first)),
            state,
            |job| {
                running.push(job);
                Ok(())
            },
        );
        assert_eq!(
            lock_blocked(state).discards.len(),
            1,
            "the first discard fits"
        );

        let second = Arc::new(AtomicBool::new(false));
        detach(
            &[Path::new("/discard")],
            Closed(Arc::clone(&second)),
            state,
            |_job| panic!("no thread may start over the total"),
        );
        assert!(
            !second.load(Ordering::SeqCst),
            "the second value was closed"
        );
        assert_eq!(
            lock_blocked(state).discards.len(),
            1,
            "a refused discard took a slot"
        );

        for job in running {
            job();
        }
        assert!(
            first.load(Ordering::SeqCst),
            "the first value was not closed"
        );
        assert_eq!(
            lock_blocked(state).discards.len(),
            0,
            "the finished discard kept its slot"
        );
    }

    #[test]
    fn repeated_discards_of_one_path_stop_at_the_per_path_limit() {
        let state = table(0, 0);
        let mut running = Vec::new();
        let mut spawns = 0;
        let closed: Vec<Arc<AtomicBool>> = (0..=MAX_BLOCKED_PER_PATH)
            .map(|_| Arc::new(AtomicBool::new(false)))
            .collect();
        for flag in &closed {
            detach(
                &[Path::new("/busy")],
                Closed(Arc::clone(flag)),
                state,
                |job| {
                    spawns += 1;
                    running.push(job);
                    Ok(())
                },
            );
        }
        assert_eq!(
            spawns, MAX_BLOCKED_PER_PATH,
            "a discard past the per-path limit started a thread"
        );
        assert!(
            !closed[MAX_BLOCKED_PER_PATH].load(Ordering::SeqCst),
            "the refused value was closed"
        );
        assert_eq!(lock_blocked(state).discards.len(), MAX_BLOCKED_PER_PATH);

        let held = lock_blocked(state).discards.clone();
        assert!(refusal(&[], Path::new("/other"), RETRY_AFTER, &held).is_none());

        for job in running {
            job();
        }
        assert!(
            closed[..MAX_BLOCKED_PER_PATH]
                .iter()
                .all(|flag| flag.load(Ordering::SeqCst))
        );
        assert!(
            lock_blocked(state).discards.is_empty(),
            "the finished discards kept their slots"
        );
    }

    #[test]
    fn a_discard_is_refused_when_reads_of_its_path_fill_the_limit() {
        let reads = (0..MAX_BLOCKED_PER_PATH)
            .map(|_| Admitted {
                path: PathBuf::from("/busy"),
                ticket: u64::MAX,
                given_up: Some(Instant::now()),
            })
            .collect();
        let state: &'static Mutex<Blocked> = Box::leak(Box::new(Mutex::new(Blocked {
            reads,
            discards: Vec::new(),
            changed: Box::leak(Box::new(Condvar::new())),
        })));
        let closed = Arc::new(AtomicBool::new(false));
        detach(
            &[Path::new("/busy")],
            Closed(Arc::clone(&closed)),
            state,
            |_job| panic!("no thread may start over the per-path limit"),
        );
        assert!(!closed.load(Ordering::SeqCst), "the value was closed");
        assert!(
            lock_blocked(state).discards.is_empty(),
            "a refused discard took a slot"
        );
    }

    #[test]
    fn a_discard_over_the_total_leaks_the_value_without_closing_it() {
        let state = table(0, MAX_BLOCKED_TOTAL);
        let closed = Arc::new(AtomicBool::new(false));
        detach(
            &[Path::new("/discard")],
            Closed(Arc::clone(&closed)),
            state,
            |_job| panic!("no thread may start over the total"),
        );
        assert!(!closed.load(Ordering::SeqCst), "the value was closed");
        assert_eq!(lock_blocked(state).discards.len(), MAX_BLOCKED_TOTAL);
    }

    #[test]
    fn a_stalled_close_over_the_total_does_not_block_the_caller() {
        let state = table(0, MAX_BLOCKED_TOTAL);
        let (release_tx, release_rx) = mpsc::channel::<()>();
        let (done_tx, done_rx) = mpsc::channel();
        thread::spawn(move || {
            detach(
                &[Path::new("/discard")],
                StalledClose(release_rx),
                state,
                |_job| panic!("no thread may start over the total"),
            );
            let _ = done_tx.send(());
        });
        done_rx
            .recv_timeout(Duration::from_secs(10))
            .expect("the caller waited for a close it should not run");
        drop(release_tx);
    }

    #[test]
    fn a_discard_whose_thread_cannot_start_leaks_the_value_and_releases_the_slot() {
        let state = table(0, 0);
        let closed = Arc::new(AtomicBool::new(false));
        detach(
            &[Path::new("/discard")],
            Closed(Arc::clone(&closed)),
            state,
            |_job| Err(io::Error::other("no threads left")),
        );
        assert!(
            !closed.load(Ordering::SeqCst),
            "the caller closed the value"
        );
        assert_eq!(
            lock_blocked(state).discards.len(),
            0,
            "the failed spawn kept its slot"
        );
    }

    #[test]
    fn a_discard_runs_its_close_and_releases_the_slot_when_the_job_runs() {
        let state = table(0, 0);
        let closed = Arc::new(AtomicBool::new(false));
        detach(
            &[Path::new("/discard")],
            Closed(Arc::clone(&closed)),
            state,
            |job| {
                job();
                Ok(())
            },
        );
        assert!(closed.load(Ordering::SeqCst), "the value was not closed");
        assert_eq!(
            lock_blocked(state).discards.len(),
            0,
            "the finished discard kept its slot"
        );
    }

    #[test]
    fn a_discard_whose_close_panics_still_releases_its_slot() {
        let state = table(0, 0);
        detach(&[Path::new("/discard")], PanicOnClose, state, |job| {
            assert!(
                std::panic::catch_unwind(std::panic::AssertUnwindSafe(job)).is_err(),
                "closing PanicOnClose did not panic"
            );
            Ok(())
        });
        assert_eq!(
            lock_blocked(state).discards.len(),
            0,
            "a panicking close kept its slot"
        );
    }

    #[test]
    fn a_stopped_stalled_close_runs_off_thread_and_frees_its_slot() {
        let state = table(MAX_BLOCKED_TOTAL - 1, 0);
        let stop = Arc::new(AtomicBool::new(false));
        let stop_in_call = Arc::clone(&stop);
        let (release_tx, release_rx) = mpsc::channel::<()>();
        let (done_tx, done_rx) = mpsc::channel();
        thread::spawn(move || {
            let err = bounded_on(
                state,
                Path::new("/stalled-close"),
                Timing {
                    deadline: Duration::from_secs(30),
                    retry_after: RETRY_AFTER,
                    admit_wait: ADMIT_WAIT,
                },
                &stop,
                |job| {
                    job();
                    Ok(())
                },
                || (),
                move || {
                    stop_in_call.store(true, Ordering::SeqCst);
                    StalledClose(release_rx)
                },
            )
            .err()
            .unwrap();
            let _ = done_tx.send(err);
        });
        let err = done_rx
            .recv_timeout(Duration::from_secs(10))
            .expect("the caller waited for a stalled close");
        assert_eq!(err.kind(), io::ErrorKind::Interrupted, "{err}");
        assert_eq!(
            lock_blocked(state).discards.len(),
            1,
            "the stalled close must hold its discard slot"
        );
        drop(release_tx);
        wait_until(
            state,
            "the finished discard never released its slot".into(),
            |table| table.discards.is_empty(),
        );
    }

    #[test]
    fn a_read_waits_for_a_same_path_discard_to_finish() {
        let state = table(0, 0);
        let path = PathBuf::from("/admit-wait/finishing");
        // Two discards of the path fill `MAX_BLOCKED_PER_PATH`, so a read is refused until one of
        // them finishes.
        let finishing = push_discard(state, &path);
        push_discard(state, &path);
        // Release one discard only after `admit` enters its wait loop. `release_discard` acquires
        // `state`, so it runs after `wait_timeout` releases the lock.
        let (entered_tx, entered_rx) = mpsc::channel();
        let mut entered_tx = Some(entered_tx);
        let releaser = thread::spawn(move || {
            if entered_rx.recv().is_ok() {
                release_discard(state, finishing);
            }
        });
        let result = bounded_on(
            state,
            &path,
            Timing {
                deadline: Duration::from_secs(5),
                retry_after: RETRY_AFTER,
                admit_wait: Duration::from_secs(5),
            },
            &AtomicBool::new(false),
            spawn_named("fs-call"),
            || {
                if let Some(tx) = entered_tx.take() {
                    let _ = tx.send(());
                }
            },
            || (),
        );
        drop(entered_tx);
        releaser.join().unwrap();
        assert!(result.is_ok(), "the read was refused: {result:?}");
    }

    #[test]
    fn a_read_behind_a_given_up_read_is_refused_without_waiting() {
        let state = table(0, 0);
        let path = PathBuf::from("/admit-wait/given-up");
        lock_blocked(state).reads.push(Admitted {
            path: path.clone(),
            ticket: u64::MAX,
            given_up: Some(Instant::now()),
        });
        let mut waited = false;
        let result = bounded_on(
            state,
            &path,
            Timing {
                deadline: Duration::from_secs(5),
                retry_after: RETRY_AFTER,
                admit_wait: ADMIT_WAIT,
            },
            &AtomicBool::new(false),
            spawn_named("fs-call"),
            || waited = true,
            || (),
        );
        assert_eq!(result.unwrap_err().kind(), io::ErrorKind::TimedOut);
        assert!(!waited, "a read behind a given-up read must not wait");
    }

    #[test]
    fn a_multi_path_discard_is_refused_when_any_path_is_at_the_limit() {
        let reads = (0..MAX_BLOCKED_PER_PATH)
            .map(|_| Admitted {
                path: PathBuf::from("/busy"),
                ticket: u64::MAX,
                given_up: Some(Instant::now()),
            })
            .collect();
        let state: &'static Mutex<Blocked> = Box::leak(Box::new(Mutex::new(Blocked {
            reads,
            discards: Vec::new(),
            changed: Box::leak(Box::new(Condvar::new())),
        })));
        let closed = Arc::new(AtomicBool::new(false));
        detach(
            &[Path::new("/free"), Path::new("/busy")],
            Closed(Arc::clone(&closed)),
            state,
            |_job| panic!("no thread may start when any path is at the limit"),
        );
        assert!(!closed.load(Ordering::SeqCst), "the value was closed");
        assert!(
            lock_blocked(state).discards.is_empty(),
            "a refused multi-path discard took a slot"
        );
    }

    #[test]
    fn a_read_refused_by_a_full_table_does_not_wait() {
        let state = table(MAX_BLOCKED_TOTAL, 0);
        let mut waited = false;
        let result = bounded_on(
            state,
            Path::new("/admit-wait/other-path"),
            Timing {
                deadline: Duration::from_secs(5),
                retry_after: RETRY_AFTER,
                admit_wait: ADMIT_WAIT,
            },
            &AtomicBool::new(false),
            spawn_named("fs-call"),
            || waited = true,
            || (),
        );
        assert_eq!(result.unwrap_err().kind(), io::ErrorKind::TimedOut);
        assert!(
            !waited,
            "a read refused by other paths' table fill must not wait"
        );
    }

    #[test]
    fn a_read_behind_a_discard_that_stays_in_flight_waits_the_full_wait() {
        let state = table(0, 0);
        let path = PathBuf::from("/admit-wait/stuck");
        let first = push_discard(state, &path);
        let second = push_discard(state, &path);
        let started = Instant::now();
        let mut waited = false;
        let result = bounded_on(
            state,
            &path,
            Timing {
                deadline: Duration::from_secs(5),
                retry_after: RETRY_AFTER,
                admit_wait: ADMIT_WAIT,
            },
            &AtomicBool::new(false),
            spawn_named("fs-call"),
            || waited = true,
            || (),
        );
        assert_eq!(result.unwrap_err().kind(), io::ErrorKind::TimedOut);
        assert!(waited, "the read did not wait for the in-flight discard");
        assert!(
            started.elapsed() >= ADMIT_WAIT,
            "the read gave up before the wait ended"
        );
        release_discard(state, first);
        release_discard(state, second);
    }

    #[test]
    fn a_stop_during_the_admit_wait_refuses_even_if_the_discard_finishes() {
        let state = table(0, 0);
        let path = PathBuf::from("/admit-wait/stop-and-release");
        let finishing = push_discard(state, &path);
        let remaining = push_discard(state, &path);
        let stop = Arc::new(AtomicBool::new(false));
        let (entered_tx, entered_rx) = mpsc::channel();
        let mut entered_tx = Some(entered_tx);
        let stopper_stop = Arc::clone(&stop);
        let stopper = thread::spawn(move || {
            if entered_rx.recv().is_ok() {
                stopper_stop.store(true, Ordering::SeqCst);
                release_discard(state, finishing);
            }
        });
        let mut spawned = false;
        let result = bounded_on(
            state,
            &path,
            Timing {
                deadline: Duration::from_secs(5),
                retry_after: RETRY_AFTER,
                admit_wait: Duration::from_secs(5),
            },
            &stop,
            |job| {
                spawned = true;
                spawn_named("fs-call")(job)
            },
            || {
                if let Some(tx) = entered_tx.take() {
                    let _ = tx.send(());
                }
            },
            || (),
        );
        drop(entered_tx);
        stopper.join().unwrap();
        assert_eq!(result.unwrap_err().kind(), io::ErrorKind::Interrupted);
        assert!(
            !spawned,
            "a stop during the admit wait must not spawn a helper thread"
        );
        release_discard(state, remaining);
    }

    #[test]
    fn a_stop_cuts_the_admit_wait_short() {
        let state = table(0, 0);
        let path = PathBuf::from("/admit-wait/stop-cuts-short");
        let first = push_discard(state, &path);
        let second = push_discard(state, &path);
        let stop = Arc::new(AtomicBool::new(false));
        let (entered_tx, entered_rx) = mpsc::channel();
        let mut entered_tx = Some(entered_tx);
        let stopper_stop = Arc::clone(&stop);
        let stopper = thread::spawn(move || {
            if entered_rx.recv().is_ok() {
                stopper_stop.store(true, Ordering::SeqCst);
            }
        });
        let started = Instant::now();
        let mut spawned = false;
        let result = bounded_on(
            state,
            &path,
            Timing {
                deadline: Duration::from_secs(5),
                retry_after: RETRY_AFTER,
                admit_wait: Duration::from_secs(5),
            },
            &stop,
            |job| {
                spawned = true;
                spawn_named("fs-call")(job)
            },
            || {
                if let Some(tx) = entered_tx.take() {
                    let _ = tx.send(());
                }
            },
            || (),
        );
        drop(entered_tx);
        stopper.join().unwrap();
        assert_eq!(result.unwrap_err().kind(), io::ErrorKind::Interrupted);
        assert!(!spawned, "a stopped read must not spawn a helper thread");
        assert!(
            started.elapsed() < Duration::from_secs(2),
            "stop did not cut the admit wait short"
        );
        release_discard(state, first);
        release_discard(state, second);
    }
}
