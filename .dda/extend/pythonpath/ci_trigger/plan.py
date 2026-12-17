# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Select jobs, start them and the manual jobs they need, and wait until all are started.

ddci-api only lists a manual job once the jobs it `needs` are done, and does not list jobs that have
not started yet at all. So each selected job is tracked by its configuration name, and its `needs`
come from the local GitLab configuration (see `gitlab_config`).
"""

from __future__ import annotations

import fnmatch
import time
from collections import defaultdict
from collections.abc import Callable, Iterable
from dataclasses import asdict, dataclass, field
from enum import IntEnum
from typing import Protocol

from ci_trigger.ddci import DdciClient, DdciRequest, ExecutedTask, ManualJob, ManualJobList
from ci_trigger.gitlab_config import GitlabConfig, GitlabConfigError, base_job_name
from ci_trigger.http import CiApiError, CiAuthError

FINISHED_REQUEST_STATUSES = frozenset({"SUCCESS", "FAILED", "FAILURE", "CANCELED", "CANCELLED", "SKIPPED", "ERROR"})
ACTIVE_TASK_STATUSES = frozenset({"RUNNING", "PENDING", "CREATED", "SCHEDULED", "QUEUED", "WAITING", "PREPARING"})
FAILED_TASK_STATUSES = frozenset({"FAILED", "FAILURE", "CANCELED", "CANCELLED", "ERROR"})
# KMT jobs that create the metal instances and VMs that a `kmt_*_cleanup_*` job removes.
KMT_SETUP_PREFIX = "kmt_setup_env_"
# Consecutive polls with nothing left to wait on before a selected job is declared absent from the pipeline.
ABSENT_AFTER_IDLE_ROUNDS = 2


class ExitCode(IntEnum):
    OK = 0
    USAGE = 1
    # Some selected jobs are not started yet (--no-wait, or the timeout was hit); re-run later.
    PENDING = 2
    # ddtool/ddci-api failure, or ddci-api returned a partial job list.
    UNAVAILABLE = 3
    # A selection matches no job of the configuration, or a selected job is not on this pipeline.
    NO_MATCH = 4
    # ddci-api refused or failed to start at least one job.
    PLAY_FAILED = 5
    # A job needed by a selected job failed, so the selected job cannot run.
    BLOCKED = 6


class Starter(Protocol):
    def play(self, request_id: str, job: ManualJob) -> None: ...


def glob_match(name: str, pattern: str) -> bool:
    """`*` and `?` are wildcards; brackets are literal, since job names contain them (`job: [ubuntu_22.04, *]`)."""
    return fnmatch.fnmatchcase(name, pattern.replace("[", "[[]"))


@dataclass(frozen=True)
class Selector:
    """One selection criterion. `mode` is reported in the output and the telemetry.

    A `job` selector matches names with a pattern. Other modes (`team`, ...) resolve up front to the
    configuration jobs they select, in `jobs`.
    """

    mode: str
    value: str
    jobs: frozenset[str] | None = field(default=None, compare=False)

    def matches_name(self, name: str) -> bool:
        """Match a pipeline job name (`job: [matrix values]`) or a configuration job name."""
        if self.jobs is not None:
            return base_job_name(name) in self.jobs
        if self.mode == "job":
            return glob_match(name, self.value)
        raise ValueError(f"selection mode {self.mode!r} needs its jobs resolved")

    def __str__(self) -> str:
        return f"--{self.mode} {self.value}" if self.value else f"--{self.mode}"


@dataclass
class StartedJob:
    name: str
    stage: str
    native_id: str
    # "selected", "dependency" (a manual job a selected job needs) or "cleanup"
    role: str
    # played | failed | would_play (dry run)
    state: str
    error: str = ""
    project_path: str = ""
    # The selections that picked it (role "selected" only)
    selected_by: list[str] = field(default_factory=list)


@dataclass
class Target:
    """A configuration job selected by at least one selector."""

    name: str
    selectors: list[Selector]
    # waiting | started | would_start (dry run) | already_started | blocked | absent | failed
    state: str = "waiting"
    reason: str = ""
    idle_rounds: int = 0
    # Pipeline jobs (matrix instances) this target stands for, when the configuration tells; None otherwise
    expected: set[str] | None = None
    # Instances started by this run, and instances that had already started
    played: set[str] = field(default_factory=set)
    executed: set[str] = field(default_factory=set)

    @property
    def done(self) -> bool:
        return self.state != "waiting"

    def matches(self, pipeline_job_name: str) -> bool:
        return base_job_name(pipeline_job_name) == self.name and any(
            s.matches_name(pipeline_job_name) or s.matches_name(self.name) for s in self.selectors
        )


@dataclass
class Snapshot:
    request: DdciRequest
    manual: ManualJobList
    executed: dict[str, ExecutedTask]

    @property
    def request_finished(self) -> bool:
        return self.request.status.upper() in FINISHED_REQUEST_STATUSES


class Trigger:
    def __init__(
        self,
        client: DdciClient,
        config: GitlabConfig,
        selectors: Iterable[Selector],
        *,
        dry_run: bool = False,
        start_provisioning: bool = True,
        starter: Starter | None = None,
        on_event: Callable[[str, str], None] | None = None,
    ):
        self.client = client
        # Starts jobs; the command passes a `gitlab.JobStarter`. Defaults to the ddci-api client.
        self.starter = starter or client
        self.config = config
        self.selectors = list(selectors)
        self.dry_run = dry_run
        # False with --no-wait: a provisioning job started without the job that uses it would leave
        # its infrastructure running, since its cleanup job waits for the job that uses it.
        self.start_provisioning = start_provisioning
        self._cleanups = _cleanup_jobs(config)
        self._ancestors: dict[str, frozenset[str]] = {}
        self._on_event = on_event or (lambda kind, text: None)
        self.started: list[StartedJob] = []
        self._played_ids: set[str] = set()
        # Configuration names of the jobs started (or that would be, on a dry run), until ddci-api reports them.
        self._played_bases: set[str] = set()
        self.is_partial = False
        # Set when a job start fails on authorization: nothing else is started, results are kept.
        self.auth_error = ""
        self.submission_pending = False
        self.request: DdciRequest | None = None

        by_job: dict[str, list[Selector]] = defaultdict(list)
        self.unmatched: list[str] = []
        for selector in self.selectors:
            jobs = [name for name in config.job_names if selector.matches_name(name)]
            # A pattern on a matrix instance (`job: [ubuntu_22.04*`) matches no configuration name.
            if not jobs and selector.mode == "job":
                prefix = base_job_name(selector.value)
                jobs = [name for name in config.job_names if glob_match(name, prefix)]
            if not jobs:
                self.unmatched.append(str(selector))
            for name in jobs:
                by_job[name].append(selector)
        self.targets = [Target(name, sels) for name, sels in sorted(by_job.items())]
        for target in self.targets:
            try:
                expected = {n for n in config.instance_names(target.name) if target.matches(n)}
            except GitlabConfigError:
                expected = set()
            # Without a known list, a target is done once any matching instance starts
            target.expected = expected or None

    # -- one poll ---------------------------------------------------------------

    def step(self, snapshot: Snapshot) -> None:
        self.request = snapshot.request
        self.submission_pending = snapshot.manual.submission_pending
        if self.submission_pending:
            # The pipeline is still being created: its jobs are not listed yet, nothing to decide.
            for target in self.targets:
                if not target.done:
                    target.reason = "the pipeline is still being created"
            return
        # Sticky: a job marked started from a partial list may have had other matching instances missing.
        self.is_partial = self.is_partial or snapshot.manual.is_partial
        manual_by_base: dict[str, list[ManualJob]] = defaultdict(list)
        for job in snapshot.manual.jobs:
            if job.native_id not in self._played_ids:
                manual_by_base[base_job_name(job.name)].append(job)
        executed_by_base: dict[str, list[ExecutedTask]] = defaultdict(list)
        for task in snapshot.executed.values():
            executed_by_base[base_job_name(task.name)].append(task)

        memo: dict[str, str] = {}
        for target in self.targets:
            if target.done:
                continue
            instances = [j for j in manual_by_base.get(target.name, []) if target.matches(j.name)]
            if any(self._play(j, "selected", [str(s) for s in target.selectors]) for j in instances):
                target.state, target.reason = "failed", "it could not be started"
                continue
            progress = bool(instances)
            target.played.update(j.name for j in instances)
            target.executed.update(t.name for t in executed_by_base.get(target.name, []) if target.matches(t.name))
            target.executed -= target.played
            covered = target.played | target.executed
            if covered and (target.expected is None or target.expected <= covered):
                target.state = self._started_state(target)
                continue
            if covered:
                target.reason = f"{len(covered)} of {len(target.expected)} instances started"
            status, reason = self._unblock(target.name, manual_by_base, executed_by_base, snapshot, memo, ())
            if status == "blocked":
                target.state, target.reason = "blocked", reason
            elif status == "idle" and progress:
                target.idle_rounds = 0
            elif status == "idle":
                target.idle_rounds += 1
                if target.idle_rounds >= ABSENT_AFTER_IDLE_ROUNDS:
                    if covered:
                        # The other instances are not on this pipeline (rules can exclude some)
                        missing = len(target.expected) - len(covered)
                        target.state = self._started_state(target)
                        target.reason = f"{missing} matching instance(s) not on this pipeline"
                    else:
                        target.state, target.reason = "absent", "not on this pipeline (excluded by its rules)"
            else:
                target.idle_rounds = 0
                target.reason = reason

    def _started_state(self, target: Target) -> str:
        if not target.played:
            return "already_started"
        return "would_start" if self.dry_run else "started"

    def _unblock(self, name, manual_by_base, executed_by_base, snapshot, memo, stack) -> tuple[str, str]:
        """Start the manual jobs `name` needs. Returns (waiting | blocked | idle, reason)."""
        if name in memo:
            return memo[name], ""
        if name in stack or name not in self.config.raw:
            return "idle", ""
        needs = self.config.needs(name)
        if needs is None:
            # No `needs:`: the job waits for every earlier stage.
            result = ("idle", "") if snapshot.request_finished else ("waiting", "waiting for earlier stages")
            memo[name] = result[0]
            return result
        waiting_on: list[str] = []
        for need in needs:
            # Several selected jobs can need the same manual job: start it once.
            manual = [j for j in manual_by_base.get(need.job, []) if j.native_id not in self._played_ids]
            executed = executed_by_base.get(need.job, [])
            if manual:
                if self.start_provisioning or not self.provisions(need.job):
                    for job in manual:
                        self._play(job, "dependency")
                    waiting_on.append(need.job)
                else:
                    waiting_on.append(f"{need.job} (not started with --no-wait: it provisions infrastructure)")
            elif executed:
                if any(t.status.upper() in ACTIVE_TASK_STATUSES for t in executed):
                    waiting_on.append(need.job)
                elif any(t.status.upper() in FAILED_TASK_STATUSES and not t.allow_failure for t in executed):
                    memo[name] = "blocked"
                    return "blocked", f"needs {need.job}, which failed"
            elif need.job in self._played_bases:
                # Started by us, not reported as running yet.
                waiting_on.append(need.job)
            else:
                status, reason = self._unblock(
                    need.job, manual_by_base, executed_by_base, snapshot, memo, (*stack, name)
                )
                if status == "blocked":
                    memo[name] = "blocked"
                    return "blocked", reason
                if status == "waiting":
                    waiting_on.append(need.job)
        status = "waiting" if waiting_on else "idle"
        memo[name] = status
        return status, f"waiting for {', '.join(sorted(set(waiting_on)))}" if waiting_on else ""

    def _play(self, job: ManualJob, role: str, selected_by: list[str] | None = None) -> bool:
        """Start one job; returns True when it failed. Never retried: a lost response must not start it twice."""
        if self.auth_error:
            # The next plays would fail the same way.
            return True
        self._played_ids.add(job.native_id)
        self._played_bases.add(base_job_name(job.name))
        started = StartedJob(
            name=job.name,
            stage=job.stage,
            native_id=job.native_id,
            role=role,
            state="would_play",
            project_path=job.project_path,
            selected_by=list(selected_by or []),
        )
        self.started.append(started)
        if self.dry_run:
            self._on_event("would_play", f"{job.name} ({role})")
            return False
        try:
            self.starter.play(self.request.id, job)
            started.state = "played"
            self._on_event("played", f"{job.name} ({role})")
            return False
        except CiAuthError as e:
            started.state, started.error = "failed", str(e)
            self.auth_error = str(e)
            self._on_event("failed", f"{job.name}: {e}")
            return True
        except CiApiError as e:
            started.state, started.error = "failed", str(e)
            self._on_event("failed", f"{job.name}: {e}")
            return True

    # -- provisioning jobs --------------------------------------------------------

    def provisions(self, name: str) -> bool:
        """Whether `name` creates infrastructure: KMT environments (it has a manual cleanup job) or E2E stacks."""
        if name in self._cleanups:
            return True
        if name not in self.config.raw:
            return False
        variables = self.config.job(name).get("variables") or {}
        return str(variables.get("E2E_INIT_ONLY", "")).lower() == "true"

    def ancestors(self, name: str) -> frozenset[str]:
        if name not in self._ancestors:
            self._ancestors[name] = frozenset()  # cycle guard
            needs = self.config.needs(name) if name in self.config.raw else None
            found: set[str] = set()
            for need in needs or []:
                found.add(need.job)
                found |= self.ancestors(need.job)
            self._ancestors[name] = frozenset(found)
        return self._ancestors[name]

    def clean_up_abandoned(self, snapshot: Snapshot) -> None:
        """Start the cleanup of the infrastructure provisioned for selected jobs that were never started."""
        in_use = set()
        abandoned = set()
        for target in self.targets:
            using = target.state in ("started", "already_started", "would_start") or target.played or target.executed
            (in_use if using else abandoned).update(self.ancestors(target.name))
        started = {base_job_name(j.name) for j in self.started if j.role == "dependency" and j.state == "played"}
        manual = {j.name: j for j in snapshot.manual.jobs if j.native_id not in self._played_ids}
        for name in sorted(started & abandoned - in_use):
            if not self.provisions(name):
                continue
            cleanups = [manual[c] for c in self._cleanups.get(name, []) if c in manual]
            for job in cleanups:
                self._play(job, "cleanup")
            if not cleanups:
                self._on_event(
                    "warning",
                    f"{name} provisioned infrastructure for jobs that were not started; "
                    "it is removed by its cleanup job or the stack cleaner.",
                )

    # -- loop -------------------------------------------------------------------

    @property
    def done(self) -> bool:
        return all(t.done for t in self.targets)

    def snapshot(self, request: DdciRequest) -> Snapshot:
        return Snapshot(
            request=request,
            manual=self.client.get_manual_jobs(request.id),
            executed=self.client.get_executed_tasks(request.id),
        )

    def run(
        self,
        refresh_request: Callable[[DdciRequest | None], DdciRequest],
        *,
        wait: bool,
        timeout: float,
        interval: float,
        sleep: Callable[[float], None] = time.sleep,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        """Poll until every target is done, `wait` is off, or the timeout.

        `refresh_request(previous)` returns the current state of the request: called with None first, then with
        the request picked then, so that a newer request (a retry) can't take over halfway.
        """
        deadline = clock() + timeout
        request = refresh_request(None)
        while True:
            snapshot = self.snapshot(request)
            self.step(snapshot)
            # After an authorization error, starting a cleanup job would fail the same way.
            if self.dry_run or self.auth_error:
                return
            if self.done or not wait:
                if any(t.state in ("blocked", "absent", "failed") for t in self.targets):
                    self.clean_up_abandoned(snapshot)
                return
            if clock() + interval > deadline:
                self._on_event("warning", "timed out waiting for the selected jobs")
                self.clean_up_abandoned(self.snapshot(request))
                return
            waiting = [t for t in self.targets if not t.done]
            self._on_event("waiting", f"{len(waiting)} job(s) not started yet; next check in {int(interval)}s")
            sleep(interval)
            request = refresh_request(request)

    # -- result -----------------------------------------------------------------

    def exit_code(self) -> ExitCode:
        if self.auth_error:
            return ExitCode.UNAVAILABLE
        states = {t.state for t in self.targets}
        if "failed" in states or any(j.state == "failed" for j in self.started):
            return ExitCode.PLAY_FAILED
        if self.is_partial:
            return ExitCode.UNAVAILABLE
        if self.submission_pending:
            return ExitCode.PENDING
        if "blocked" in states:
            return ExitCode.BLOCKED
        if self.unmatched or "absent" in states or not self.targets:
            return ExitCode.NO_MATCH
        if "waiting" in states:
            return ExitCode.PENDING
        return ExitCode.OK

    def to_dict(self) -> dict:
        return {
            "request": asdict(self.request) if self.request else None,
            "is_partial": self.is_partial,
            "submission_pending": self.submission_pending,
            "dry_run": self.dry_run,
            "selected": [
                {"job": t.name, "state": t.state, "reason": t.reason, "selected_by": [str(s) for s in t.selectors]}
                for t in self.targets
            ],
            "started": [asdict(j) for j in self.started],
            "unmatched": self.unmatched,
            "error": self.auth_error,
            "exit_code": int(self.exit_code()),
        }


def _cleanup_jobs(config: GitlabConfig) -> dict[str, list[str]]:
    """Map each provisioning job to its manual cleanup jobs.

    A KMT cleanup job `X` (`when: always`) needs the setup job and the test jobs, so it never runs when the
    test jobs are never started; its `X_manual` twin needs nothing and is what can be started instead.
    """
    cleanups: dict[str, list[str]] = defaultdict(list)
    for name in config.job_names:
        if not name.endswith("_manual") or name[: -len("_manual")] not in config.raw:
            continue
        for need in config.needs(name[: -len("_manual")]) or []:
            # The cleanup also needs upload jobs; only the setup job creates instances.
            if need.job.startswith(KMT_SETUP_PREFIX):
                cleanups[need.job].append(name)
    return dict(cleanups)


def select_request(requests: list[DdciRequest]) -> DdciRequest | None:
    """Newest request first; ddci-api may return several for one commit (retries)."""
    return requests[0] if requests else None
