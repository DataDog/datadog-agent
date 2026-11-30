# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Minimal ddci-api client for listing and playing the manual jobs of a DDCI request.

Authentication uses a ddtool token, so no GitLab credentials are needed on the laptop.
The routes come from CIUX-1331/CIUX-1332.
"""

from __future__ import annotations

import json
import subprocess
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Callable
from dataclasses import dataclass, field

DDCI_API_URLS = {
    "prod": "https://ddci-api.us1.ddbuild.io",
    "staging": "https://ddci-api.us1.ddbuild.staging.dog",
}
DDCI_DATACENTERS = {"prod": "us1.ddbuild.io", "staging": "us1.ddbuild.staging.dog"}
DDCI_TOKEN_AUDIENCE = "rapid-devex-ci"
API_PREFIX = "/internal/api/v2"


class DdciError(Exception):
    """Any failure talking to ddci-api."""


class DdciAuthError(DdciError):
    """ddtool could not produce a token, or ddci-api rejected it."""


@dataclass(frozen=True)
class ManualJob:
    engine: str
    native_id: str
    name: str
    stage: str
    status: str
    allow_failure: bool = False

    @classmethod
    def from_api(cls, data: dict) -> ManualJob:
        return cls(
            engine=data["execution_engine"],
            native_id=str(data["native_id"]),
            name=data["name"],
            stage=data.get("stage", ""),
            status=data.get("status", ""),
            allow_failure=bool(data.get("allow_failure", False)),
        )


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


# (method, url, headers, timeout) -> (status code, body)
Transport = Callable[[str, str, dict[str, str], float], tuple[int, bytes]]


def urllib_transport(method: str, url: str, headers: dict[str, str], timeout: float) -> tuple[int, bytes]:
    request = urllib.request.Request(url, method=method, headers=headers, data=b"" if method == "POST" else None)
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:  # noqa: S310 - fixed https hosts
            return response.status, response.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()
    except (urllib.error.URLError, TimeoutError) as e:
        raise DdciError(f"cannot reach ddci-api ({url}): {e}") from e


def ddtool_token(env: str = "prod") -> str:
    datacenter = DDCI_DATACENTERS[env]
    command = ["ddtool", "auth", "token", DDCI_TOKEN_AUDIENCE, "--datacenter", datacenter]
    try:
        result = subprocess.run(command, capture_output=True, text=True, check=False, timeout=120)
    except FileNotFoundError as e:
        raise DdciAuthError(
            "ddtool is not installed: https://github.com/DataDog/ddtool#installing-with-homebrew"
        ) from e
    token = result.stdout.strip()
    if result.returncode != 0 or not token:
        raise DdciAuthError(f"`{' '.join(command)}` failed: {result.stderr.strip() or 'empty token'}")
    return token


class DdciClient:
    def __init__(
        self,
        env: str = "prod",
        token_provider: Callable[[], str] | None = None,
        transport: Transport = urllib_transport,
        timeout: float = 60.0,
    ):
        if env not in DDCI_API_URLS:
            raise ValueError(f"unknown ddci environment {env!r}, expected one of {sorted(DDCI_API_URLS)}")
        self.env = env
        self.base_url = DDCI_API_URLS[env]
        self._token_provider = token_provider or (lambda: ddtool_token(env))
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
        if status == 401:
            raise DdciAuthError(
                f"ddci-api rejected the ddtool token for {method} {path} (HTTP 401); try: "
                f"ddtool auth token {DDCI_TOKEN_AUDIENCE} --datacenter {DDCI_DATACENTERS[self.env]}"
            )
        if status == 403:
            # Reading and playing are authorized separately (CIUX-1331): a valid token can list jobs but not play them.
            raise DdciAuthError(
                f"ddci-api does not allow you to {method} {path} (HTTP 403). The token is valid; "
                "this action needs a permission it does not grant. Ask in #ddci-interfaces."
            )
        if status >= 300:
            raise DdciError(
                f"ddci-api {method} {path} failed with HTTP {status}: {body[:500].decode(errors='replace')}"
            )
        if not body:
            return {}
        try:
            return json.loads(body)
        except json.JSONDecodeError as e:
            raise DdciError(f"ddci-api {method} {path} returned invalid JSON") from e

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

    def manual_jobs(self, request_id: str) -> ManualJobList:
        """Jobs currently waiting for a manual play. A manual job whose `needs` are not done is not listed."""
        data = self._call("GET", f"/requests/{urllib.parse.quote(request_id)}/executions/manual")
        return ManualJobList(
            jobs=[ManualJob.from_api(j) for j in data.get("jobs") or []],
            is_partial=bool(data.get("is_partial", False)),
        )

    def play(self, request_id: str, job: ManualJob) -> None:
        """Play one manual job. Never retried automatically: a lost response must not start it twice."""
        self._call(
            "POST",
            f"/requests/{urllib.parse.quote(request_id)}/executions/"
            f"{urllib.parse.quote(job.engine)}/{urllib.parse.quote(job.native_id)}/play",
        )
