# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Minimal ddci-api client: find a PR's DDCI request and list its manual jobs.

Authentication uses a ddtool token. The manual-job routes come from CIUX-1331/CIUX-1332; their
play route is only used for jobs that do not run on GitLab, see `gitlab.JobStarter`.
"""

from __future__ import annotations

import json
import time
import urllib.parse
from collections.abc import Callable
from dataclasses import dataclass, field

from ci_trigger.http import CiApiError, CiAuthError, Transport, ddtool_token, urllib_transport

DDCI_DATACENTER = "us1.ddbuild.io"
DDCI_API_URL = f"https://ddci-api.{DDCI_DATACENTER}"
DDCI_TOKEN_AUDIENCE = "rapid-devex-ci"
API_PREFIX = "/internal/api/v2"


@dataclass(frozen=True)
class ManualJob:
    engine: str
    native_id: str
    name: str
    stage: str
    status: str
    allow_failure: bool = False
    # GitLab project of the job, e.g. DataDog/datadog-agent (empty for other engines)
    project_path: str = ""

    @classmethod
    def from_api(cls, data: dict) -> ManualJob:
        return cls(
            engine=data["execution_engine"],
            native_id=str(data["native_id"]),
            name=data["name"],
            stage=data.get("stage", ""),
            status=data.get("status", ""),
            allow_failure=bool(data.get("allow_failure", False)),
            project_path=(data.get("gitlab") or {}).get("project_path", ""),
        )


@dataclass(frozen=True)
class ExecutedTask:
    name: str
    status: str
    allow_failure: bool = False


@dataclass(frozen=True)
class DdciRequest:
    id: str
    commit: str
    status: str
    pull_request_number: str = ""
    branch: str = ""
    started_at: str = ""
    ui_url: str = ""

    @classmethod
    def from_api(cls, data: dict) -> DdciRequest:
        return cls(
            id=str(data["id"]),
            commit=data.get("commit", ""),
            status=data.get("status", ""),
            pull_request_number=str(data.get("pull_request_number", "")),
            branch=data.get("branch", ""),
            started_at=data.get("started_at", ""),
            ui_url=data.get("ddci_ui_url", ""),
        )


@dataclass
class ManualJobList:
    jobs: list[ManualJob] = field(default_factory=list)
    is_partial: bool = False
    # Why the list is partial, e.g. "submission_pending" while the pipeline is still being created.
    incomplete_reason: str = ""

    @property
    def submission_pending(self) -> bool:
        return self.is_partial and self.incomplete_reason == "submission_pending"


class DdciClient:
    def __init__(
        self,
        token_provider: Callable[[], str] | None = None,
        transport: Transport = urllib_transport,
        timeout: float = 60.0,
    ):
        self.base_url = DDCI_API_URL
        self._token_provider = token_provider or (
            lambda: ddtool_token("token", DDCI_TOKEN_AUDIENCE, "--datacenter", DDCI_DATACENTER)
        )
        self._token: str | None = None
        self._transport = transport
        self._timeout = timeout

    def _call(self, method: str, path: str, params: dict[str, str] | None = None) -> dict:
        if self._token is None:
            self._token = self._token_provider()
        url = f"{self.base_url}{API_PREFIX}{path}"
        if params:
            url += "?" + urllib.parse.urlencode(params)
        headers = {"Authorization": f"Bearer {self._token}", "Accept": "application/json"}
        status, body = self._transport(method, url, headers, self._timeout)
        match status:
            case 401:
                raise CiAuthError(
                    f"ddci-api rejected the ddtool token for {method} {path} (HTTP 401); try: "
                    f"ddtool auth token {DDCI_TOKEN_AUDIENCE} --datacenter {DDCI_DATACENTER}"
                )
            case 403:
                # Reading and playing are authorized separately (CIUX-1331): a valid token can list jobs, not play them.
                raise CiAuthError(
                    f"ddci-api does not allow you to {method} {path} (HTTP 403). The token is valid; "
                    "this action needs a permission it does not grant. Ask in #ddci-interfaces."
                )
            case _ if status >= 300:
                raise CiApiError(
                    f"ddci-api {method} {path} failed with HTTP {status}: {body[:500].decode(errors='replace')}"
                )
        if not body:
            return {}
        try:
            return json.loads(body)
        except json.JSONDecodeError as e:
            raise CiApiError(f"ddci-api {method} {path} returned invalid JSON") from e

    def find_requests(
        self, *, organization: str, repository: str, commit: str | None = None, pull_request: int | None = None
    ) -> list[DdciRequest]:
        """Return the matching requests, newest first. `commit` must be a full SHA (ddci-api matches exactly)."""
        params = {"organization": organization, "repository": repository}
        if commit:
            params["commit"] = commit
        if pull_request is not None:
            params["pull_request"] = str(pull_request)
        data = self._call("GET", "/requests", params)
        requests = [DdciRequest.from_api(r) for r in data.get("data") or []]
        # The server filter on pull_request is exact today; keep a client-side guard anyway.
        if pull_request is not None:
            requests = [r for r in requests if r.pull_request_number == str(pull_request)]
        if commit:
            requests = [r for r in requests if r.commit == commit]
        return sorted(requests, key=lambda r: r.started_at, reverse=True)

    def get_manual_jobs(self, request_id: str) -> ManualJobList:
        """Jobs currently waiting for a manual play. A manual job whose `needs` are not done is not listed."""
        data = self._call("GET", f"/requests/{urllib.parse.quote(request_id)}/executions/manual")
        return ManualJobList(
            jobs=[ManualJob.from_api(j) for j in data.get("jobs") or []],
            is_partial=bool(data.get("is_partial", False)),
            incomplete_reason=data.get("incomplete_reason") or "",
        )

    def wait_for_manual_jobs(
        self,
        request_id: str,
        *,
        timeout: float = 300,
        interval: float = 10,
        sleep: Callable[[float], None] = time.sleep,
        clock: Callable[[], float] = time.monotonic,
    ) -> ManualJobList:
        """List the manual jobs, waiting while the pipeline is still being created (`submission_pending`)."""
        deadline = clock() + timeout
        manual = self.get_manual_jobs(request_id)
        while manual.submission_pending and clock() + interval <= deadline:
            sleep(interval)
            manual = self.get_manual_jobs(request_id)
        return manual

    def get_executed_tasks(self, request_id: str) -> dict[str, ExecutedTask]:
        """Jobs of the request that have started or finished, by pipeline job name. Created/manual jobs are absent."""
        data = self._call("GET", f"/requests/{urllib.parse.quote(request_id)}/stages/execution")
        tasks = data.get("tasks") or {}
        values = tasks.values() if isinstance(tasks, dict) else tasks
        return {
            t["name"]: ExecutedTask(
                name=t["name"], status=t.get("status", ""), allow_failure=bool(t.get("allow_failure"))
            )
            for t in values
            if t.get("name")
        }

    def play(self, request_id: str, job: ManualJob) -> None:
        """Play one manual job through ddci-api. Never retried: a lost response must not start it twice.

        ddci-api returns 403 to laptop callers for GitLab jobs; `gitlab.JobStarter` plays those through GitLab.
        """
        self._call(
            "POST",
            f"/requests/{urllib.parse.quote(request_id)}/executions/"
            f"{urllib.parse.quote(job.engine)}/{urllib.parse.quote(job.native_id)}/play",
        )
