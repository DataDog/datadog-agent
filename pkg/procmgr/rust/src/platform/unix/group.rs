// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//! Waiting for a child's process group to empty before staged files are removed.

use super::process_group_id;
use nix::sys::signal;
use std::sync::{Mutex, MutexGuard, PoisonError};
use std::time::{Duration, Instant};

/// Whether any process is still a member of the group led by `pid`. A zombie counts as a member
/// until it is reaped. An error other than ESRCH counts as present, so a caller never acts on a
/// guess. A group ID is reused only after its group is empty. A reused ID that later names a live
/// group can make the wait time out, which skips cleanup but never removes files early.
fn group_has_members(pid: u32) -> bool {
    match process_group_id(pid) {
        Ok(pgid) => !matches!(signal::kill(pgid, None), Err(nix::errno::Errno::ESRCH)),
        Err(_) => true,
    }
}

/// Wait until every process group in `pids` has no members, or until `deadline` passes. Returns
/// the group IDs that still had members when `deadline` expired (empty when all groups exited).
/// The shutdown path must not remove files that a surviving descendant may still read.
fn wait_for_groups_to_exit(pids: &[u32], deadline: Duration) -> Vec<u32> {
    let started = Instant::now();
    let mut busy = pids.to_vec();
    loop {
        busy.retain(|&pid| group_has_members(pid));
        let elapsed = started.elapsed();
        if busy.is_empty() || elapsed >= deadline {
            return busy;
        }
        // Never sleep past the deadline, so the wait returns on time.
        std::thread::sleep(Duration::from_millis(50).min(deadline - elapsed));
    }
}

/// Wait, for at most `deadline`, for the children's process groups to empty, as shutdown needs
/// before it removes staged files. A descendant that stays in the group after its leader exits
/// keeps it busy until then. A descendant that leaves the group, for example with `setsid`, is not
/// seen here. Returns any group IDs that still had members when the deadline expired.
pub(crate) fn remaining_process_groups(pids: &[u32], deadline: Duration) -> Vec<u32> {
    wait_for_groups_to_exit(pids, deadline)
}

/// The process groups this daemon has launched. The manager owns one ledger, so no removal path
/// (a config reload, or a process turning invalid) can drop a group before shutdown waits on it.
#[derive(Default)]
pub(crate) struct GroupLedger {
    groups: Mutex<Vec<u32>>,
}

impl GroupLedger {
    /// Record the group led by a newly launched child. Groups with no members left are dropped
    /// first, so the list stays short over a long run of restarts.
    pub(crate) fn record(&self, pid: u32) {
        let mut groups = self.lock();
        prune(&mut groups);
        // Defensive: prune has already dropped the emptied groups, and a busy group's ID is not
        // handed to a new child, so this only keeps one entry per group.
        if !groups.contains(&pid) {
            groups.push(pid);
        }
    }

    /// The groups that may still have members, for shutdown to wait on. Emptied groups are
    /// dropped first.
    pub(crate) fn snapshot(&self) -> Vec<u32> {
        let mut groups = self.lock();
        prune(&mut groups);
        groups.clone()
    }

    /// Drop the groups that have no members left. A child's exit or stop calls this, so an emptied
    /// group does not stay recorded until the next launch or shutdown, where its ID may by then name
    /// an unrelated group.
    pub(crate) fn prune_emptied(&self) {
        prune(&mut self.lock());
    }

    /// The recorded groups as they are, without pruning, so a test can tell a prune that ran
    /// from one that did not.
    #[cfg(test)]
    pub(crate) fn recorded(&self) -> Vec<u32> {
        self.lock().clone()
    }

    fn lock(&self) -> MutexGuard<'_, Vec<u32>> {
        self.groups.lock().unwrap_or_else(PoisonError::into_inner)
    }
}

/// Drop the groups that have no members left.
fn prune(groups: &mut Vec<u32>) {
    groups.retain(|&pgid| group_has_members(pgid));
}

#[cfg(test)]
mod tests {
    use super::super::send_force_kill;
    use super::*;
    use std::os::unix::process::CommandExt;
    use std::process::Stdio;

    /// Kills the group and reaps the member when the test ends, even if an assertion panics.
    struct Member {
        pid: u32,
        child: std::process::Child,
    }

    impl Drop for Member {
        fn drop(&mut self) {
            let _ = send_force_kill(self.pid);
            let _ = self.child.wait();
        }
    }

    /// A `sleep` that leads its own process group, so the group stays busy until the test ends.
    fn busy_group() -> Member {
        let child = std::process::Command::new("sleep")
            .arg("30")
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .process_group(0)
            .spawn()
            .unwrap();
        Member {
            pid: child.id(),
            child,
        }
    }

    /// A leader that exits while a member in its group keeps running must keep the group busy.
    /// Otherwise shutdown would remove staged files that the member still reads. The test is the
    /// member's parent, so it reaps the member itself and does not depend on PID 1.
    #[test]
    fn a_live_descendant_keeps_the_group_busy_after_the_leader_exits() {
        // The leader waits on a pipe, so the member can join its group while the leader lives.
        let mut leader = std::process::Command::new("sh")
            .args(["-c", "read _"])
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .process_group(0)
            .spawn()
            .unwrap();
        let pid = leader.id();
        let member = Member {
            pid,
            child: std::process::Command::new("sleep")
                .arg("30")
                .stdin(Stdio::null())
                .stdout(Stdio::null())
                .stderr(Stdio::null())
                .process_group(pid as i32)
                .spawn()
                .unwrap(),
        };
        drop(leader.stdin.take());
        leader.wait().unwrap();

        assert_eq!(
            wait_for_groups_to_exit(&[pid], Duration::from_millis(200)),
            vec![pid],
            "the group must stay busy while the member runs"
        );

        drop(member);
        assert!(
            wait_for_groups_to_exit(&[pid], Duration::from_secs(5)).is_empty(),
            "the group should empty once the member is killed"
        );
    }

    /// Recording a group drops the groups that have emptied and keeps the ones still busy, so a
    /// later launch never forgets a group that may still have members.
    #[test]
    fn recording_a_group_drops_emptied_groups_and_keeps_busy_ones() {
        let mut finished = std::process::Command::new("sh")
            .args(["-c", "exit 0"])
            .process_group(0)
            .spawn()
            .unwrap();
        let finished_pid = finished.id();
        finished.wait().unwrap();

        let busy = busy_group();
        let busy_pid = busy.pid;
        let new = busy_group();
        let ledger = GroupLedger::default();
        *ledger.lock() = vec![finished_pid, busy_pid];

        ledger.record(new.pid);
        // `record` must drop the emptied group itself, not leave that to `snapshot`.
        assert_eq!(*ledger.lock(), vec![busy_pid, new.pid]);
        // A PID that is already listed is kept once.
        ledger.record(new.pid);
        assert_eq!(*ledger.lock(), vec![busy_pid, new.pid]);

        // Once the busy group empties, `snapshot` drops it.
        drop(busy);
        assert_eq!(ledger.snapshot(), vec![new.pid]);
    }

    /// Pruning on a child's exit drops the group that has emptied and keeps the one still busy, so
    /// the list does not wait for the next launch or shutdown to shed an emptied group.
    #[test]
    fn prune_emptied_drops_emptied_groups_and_keeps_busy_ones() {
        let mut finished = std::process::Command::new("sh")
            .args(["-c", "exit 0"])
            .process_group(0)
            .spawn()
            .unwrap();
        let finished_pid = finished.id();
        finished.wait().unwrap();

        let busy = busy_group();
        let ledger = GroupLedger::default();
        *ledger.lock() = vec![finished_pid, busy.pid];

        ledger.prune_emptied();
        assert_eq!(*ledger.lock(), vec![busy.pid]);
    }

    /// A group with no members at all reports exited straight away.
    #[test]
    fn a_group_with_no_members_has_exited() {
        let mut leader = std::process::Command::new("sh")
            .args(["-c", "exit 0"])
            .process_group(0)
            .spawn()
            .unwrap();
        let pid = leader.id();
        leader.wait().unwrap();

        assert!(wait_for_groups_to_exit(&[pid], Duration::from_millis(200)).is_empty());
    }
}
