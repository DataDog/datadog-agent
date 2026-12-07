# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Start (play) manual GitLab jobs.

ddci-api lists the manual jobs of a request, but does not let laptop callers play them (HTTP 403).
GitLab's own play route does, with the short-lived token `ddtool auth gitlab token` mints, the
same one `ddgl` uses: nothing is stored on the laptop, and the job is started under the caller's
name.
"""

from __future__ import annotations

import json
import urllib.parse
from collections.abc import Callable

from ci_trigger.ddci import DdciClient, ManualJob
from ci_trigger.http import CiApiError, CiAuthError, Transport, ddtool_token, urllib_transport

GITLAB_URL = "https://gitlab.ddbuild.io"


class GitlabClient:
    def __init__(
        self,
        token_provider: Callable[[], str] | None = None,
        transport: Transport = urllib_transport,
        timeout: float = 60.0,
        base_url: str = GITLAB_URL,
    ):
        self._token_provider = token_provider or (lambda: ddtool_token("gitlab", "token"))
        self._token: str | None = None
        self._transport = transport
        self._timeout = timeout
        self.base_url = base_url

    def play(self, project_path: str, job_id: str) -> None:
        """Play one manual job. Never retried: a lost response must not start it twice."""
        if self._token is None:
            self._token = self._token_provider()
        project = urllib.parse.quote(project_path, safe="")
        url = f"{self.base_url}/api/v4/projects/{project}/jobs/{urllib.parse.quote(job_id)}/play"
        headers = {"Authorization": f"Bearer {self._token}", "Accept": "application/json"}
        status, body = self._transport("POST", url, headers, self._timeout)
        if status < 300:
            return
        message = _message(body)
        if status == 401:
            raise CiAuthError(f"GitLab rejected the token (HTTP 401: {message}); check `ddtool auth gitlab token`")
        if status == 403:
            raise CiAuthError(
                f"GitLab does not allow you to start job {job_id} of {project_path} (HTTP 403: {message})"
            )
        # 400 "Unplayable Job": it was started or canceled since it was listed.
        raise CiApiError(f"GitLab did not start job {job_id} (HTTP {status}: {message})")


class JobStarter:
    """Start a listed manual job: GitLab jobs through GitLab, other engines (DDCI Run) through ddci-api."""

    def __init__(self, ddci: DdciClient, gitlab: GitlabClient):
        self.ddci = ddci
        self.gitlab = gitlab

    def play(self, request_id: str, job: ManualJob) -> None:
        if job.engine == "gitlab" and job.project_path:
            self.gitlab.play(job.project_path, job.native_id)
        else:
            self.ddci.play(request_id, job)


def _message(body: bytes) -> str:
    try:
        data = json.loads(body)
    except (json.JSONDecodeError, UnicodeDecodeError):
        return body[:200].decode(errors="replace") or "no details"
    if isinstance(data, dict):
        return str(data.get("message") or data.get("error") or data)
    return str(data)
