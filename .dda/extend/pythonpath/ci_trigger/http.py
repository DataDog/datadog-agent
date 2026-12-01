# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""HTTP plumbing shared by the ddci-api and GitLab clients: errors, transport and ddtool tokens."""

from __future__ import annotations

import subprocess
import urllib.error
import urllib.request
from collections.abc import Callable


class CiApiError(Exception):
    """Any failure talking to ddci-api or GitLab."""


class CiAuthError(CiApiError):
    """No token could be obtained, or the API refused it or the action."""


# (method, url, headers, timeout) -> (status code, body)
Transport = Callable[[str, str, dict[str, str], float], tuple[int, bytes]]


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """Never follow redirects: urllib would send the `Authorization` header to wherever they point."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: ARG002
        # Returning None makes urllib raise HTTPError with the 3xx status, which callers report as an error.
        return None


_OPENER = urllib.request.build_opener(_NoRedirect)


def urllib_transport(method: str, url: str, headers: dict[str, str], timeout: float) -> tuple[int, bytes]:
    request = urllib.request.Request(url, method=method, headers=headers, data=b"" if method == "POST" else None)
    try:
        with _OPENER.open(request, timeout=timeout) as response:
            return response.status, response.read()
    except urllib.error.HTTPError as e:
        return e.code, e.read()
    except (urllib.error.URLError, TimeoutError) as e:
        raise CiApiError(f"cannot reach {url}: {e}") from e


def ddtool_token(*args: str) -> str:
    """Run `ddtool auth <args>` and return the token it prints. Tokens are minted on demand, never stored."""
    command = ["ddtool", "auth", *args]
    try:
        result = subprocess.run(command, capture_output=True, text=True, check=False, timeout=120)
    except subprocess.TimeoutExpired as e:
        raise CiAuthError(f"`{' '.join(command)}` did not return a token within {e.timeout:.0f}s") from e
    except FileNotFoundError as e:
        raise CiAuthError("ddtool is not installed: https://github.com/DataDog/ddtool#installing-with-homebrew") from e
    token = result.stdout.strip()
    if result.returncode != 0 or not token:
        raise CiAuthError(f"`{' '.join(command)}` failed: {result.stderr.strip() or 'empty token'}")
    return token
