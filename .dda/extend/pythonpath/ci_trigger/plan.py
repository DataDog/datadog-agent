# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Select manual jobs, play them, and report the result in a form scripts and agents can read."""

from __future__ import annotations

import fnmatch
from collections.abc import Callable, Iterable
from dataclasses import asdict, dataclass, field
from enum import IntEnum
from typing import Protocol

from ci_trigger.ddci import DdciRequest, ManualJob, ManualJobList
from ci_trigger.http import CiApiError, CiAuthError

FINISHED_REQUEST_STATUSES = frozenset({"SUCCESS", "FAILED", "FAILURE", "CANCELED", "CANCELLED", "SKIPPED", "ERROR"})


class ExitCode(IntEnum):
    OK = 0
    USAGE = 1
    # Some selected jobs are not playable yet (their pipeline is still running); re-run later.
    PENDING = 2
    # ddtool/ddci-api failure, or ddci-api returned a partial job list.
    UNAVAILABLE = 3
    # Some selection matched no manual job on a pipeline that has finished.
    NO_MATCH = 4
    # ddci-api refused or failed to play at least one job.
    PLAY_FAILED = 5


def glob_match(name: str, pattern: str) -> bool:
    """`*` and `?` are wildcards; brackets are literal, since job names contain them (`job: [ubuntu_22.04, *]`)."""
    return fnmatch.fnmatchcase(name, pattern.replace("[", "[[]"))


class Starter(Protocol):
    def play(self, request_id: str, job: ManualJob) -> None: ...


@dataclass(frozen=True)
class Selector:
    """One selection criterion. `mode` is reported in the output and the telemetry."""

    mode: str
    value: str

    def matches(self, job: ManualJob) -> bool:
        if self.mode == "job":
            return glob_match(job.name, self.value)
        raise ValueError(f"unsupported selection mode {self.mode!r}")

    def __str__(self) -> str:
        return f"--{self.mode} {self.value}"


@dataclass
class PlannedJob:
    name: str
    stage: str
    native_id: str
    engine: str
    selected_by: list[str]
    project_path: str = ""
    # planned -> played | failed | not_attempted (stays planned on --dry-run)
    state: str = "planned"
    error: str = ""


@dataclass
class Plan:
    request: DdciRequest
    jobs: list[PlannedJob] = field(default_factory=list)
    unmatched: list[str] = field(default_factory=list)
    is_partial: bool = False
    # Set when starting jobs stopped on an authorization error; later jobs were not attempted.
    auth_error: str = ""

    @property
    def request_finished(self) -> bool:
        return self.request.status.upper() in FINISHED_REQUEST_STATUSES

    def exit_code(self) -> ExitCode:
        if self.auth_error:
            return ExitCode.UNAVAILABLE
        if any(job.state == "failed" for job in self.jobs):
            return ExitCode.PLAY_FAILED
        # A partial list can miss jobs a selector would match, even when it matched others.
        if self.is_partial:
            return ExitCode.UNAVAILABLE
        if self.unmatched:
            return ExitCode.NO_MATCH if self.request_finished else ExitCode.PENDING
        if not self.jobs:
            return ExitCode.NO_MATCH
        return ExitCode.OK

    def to_dict(self) -> dict:
        return {
            "request": asdict(self.request),
            "is_partial": self.is_partial,
            "jobs": [asdict(job) for job in self.jobs],
            "unmatched": self.unmatched,
            "error": self.auth_error,
            "exit_code": int(self.exit_code()),
        }


def build_plan(request: DdciRequest, manual: ManualJobList, selectors: Iterable[Selector]) -> Plan:
    selectors = list(selectors)
    plan = Plan(request=request, is_partial=manual.is_partial)
    matched_selectors: set[Selector] = set()
    for job in sorted(manual.jobs, key=lambda j: (j.stage, j.name)):
        selected_by = [s for s in selectors if s.matches(job)]
        if not selected_by:
            continue
        matched_selectors.update(selected_by)
        plan.jobs.append(
            PlannedJob(
                name=job.name,
                stage=job.stage,
                native_id=job.native_id,
                engine=job.engine,
                selected_by=[str(s) for s in selected_by],
                project_path=job.project_path,
            )
        )
    plan.unmatched = [str(s) for s in selectors if s not in matched_selectors]
    return plan


def execute_plan(starter: Starter, plan: Plan, on_progress: Callable[[PlannedJob], None] | None = None) -> Plan:
    """Play each planned job once. A failed play is recorded, never retried.

    An authorization error stops the run, since the next plays would fail the same way: the remaining jobs
    are marked `not_attempted`, and every job keeps its result so the caller can still report them.
    """
    for planned in plan.jobs:
        if plan.auth_error:
            planned.state = "not_attempted"
            continue
        job = ManualJob(
            engine=planned.engine,
            native_id=planned.native_id,
            name=planned.name,
            stage=planned.stage,
            status="manual",
            project_path=planned.project_path,
        )
        try:
            starter.play(plan.request.id, job)
            planned.state = "played"
        except CiAuthError as e:
            planned.state, planned.error = "failed", str(e)
            plan.auth_error = str(e)
        except CiApiError as e:
            planned.state = "failed"
            planned.error = str(e)
        if on_progress:
            on_progress(planned)
    return plan


def select_request(requests: list[DdciRequest]) -> DdciRequest | None:
    """Newest request first; ddci-api may return several for one commit (retries)."""
    return requests[0] if requests else None
