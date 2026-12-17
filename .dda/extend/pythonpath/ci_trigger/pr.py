# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Resolve the pull request (and its head commit) the command acts on, through the `gh` CLI."""

from __future__ import annotations

import json
import re
import subprocess
from dataclasses import dataclass

_PR_URL = re.compile(r"^https://github\.com/(?P<owner>[\w.-]+)/(?P<repo>[\w.-]+)/pull/(?P<number>\d+)")
_PR_SHORT = re.compile(r"^(?P<owner>[\w.-]+)/(?P<repo>[\w.-]+)#(?P<number>\d+)$")


class PullRequestError(Exception):
    pass


@dataclass(frozen=True)
class PullRequest:
    owner: str
    repo: str
    number: int
    head_sha: str
    head_ref: str
    url: str
    state: str = "OPEN"
    base_ref: str = "main"

    @property
    def slug(self) -> str:
        return f"{self.owner}/{self.repo}"


def parse_pr_reference(reference: str) -> tuple[str | None, int]:
    """Accept `123`, `#123`, `owner/repo#123` or a PR URL. Returns (`owner/repo` or None, number)."""
    reference = reference.strip()
    if match := _PR_URL.match(reference) or _PR_SHORT.match(reference):
        return f"{match['owner']}/{match['repo']}", int(match["number"])
    if reference.lstrip("#").isdigit():
        return None, int(reference.lstrip("#"))
    raise PullRequestError(f"cannot parse pull request reference {reference!r} (use a number, owner/repo#N or a URL)")


def _gh(args: list[str], stdin: str | None = None) -> str:
    try:
        result = subprocess.run(["gh", *args], input=stdin, capture_output=True, text=True, check=False, timeout=120)
    except subprocess.TimeoutExpired as e:
        raise PullRequestError(f"`gh {' '.join(args)}` did not answer within {e.timeout:.0f}s") from e
    except FileNotFoundError as e:
        raise PullRequestError("the GitHub CLI `gh` is required: https://cli.github.com") from e
    if result.returncode != 0:
        raise PullRequestError(f"`gh {' '.join(args)}` failed: {result.stderr.strip()}")
    return result.stdout


def resolve_pull_request(reference: str | None = None, repo: str | None = None) -> PullRequest:
    """Resolve `reference`, or the PR of the current branch when it is None."""
    args = ["pr", "view"]
    if reference is not None:
        ref_repo, number = parse_pr_reference(reference)
        repo = ref_repo or repo
        args.append(str(number))
    if repo:
        args += ["--repo", repo]
    args += ["--json", "number,headRefOid,headRefName,baseRefName,url,state"]
    try:
        data = json.loads(_gh(args))
    except PullRequestError as e:
        if reference is None:
            raise PullRequestError(f"no pull request found for the current branch; pass --pr ({e})") from e
        raise
    match = _PR_URL.match(data["url"])
    if not match:
        raise PullRequestError(f"unexpected pull request URL {data['url']!r}")
    return PullRequest(
        owner=match["owner"],
        repo=match["repo"],
        number=int(data["number"]),
        head_sha=data["headRefOid"],
        head_ref=data["headRefName"],
        url=data["url"],
        state=data.get("state", "OPEN"),
        base_ref=data.get("baseRefName") or "main",
    )


# -- PR comments ------------------------------------------------------------------


@dataclass(frozen=True)
class Comment:
    id: int
    body: str
    author: str
    url: str


def current_user() -> str:
    return _gh(["api", "user", "--jq", ".login"]).strip()


def find_comment(pr: PullRequest, marker: str) -> Comment | None:
    """The newest comment of the PR whose body contains `marker`."""
    jq = ".[] | {id, body, user: .user.login, html_url} | @json"
    out = _gh(["api", "--paginate", f"repos/{pr.slug}/issues/{pr.number}/comments", "--jq", jq])
    found = None
    # One JSON document per line, oldest comment first
    for line in out.splitlines():
        if not line.strip():
            continue
        data = json.loads(line)
        if marker in (data.get("body") or ""):
            found = Comment(data["id"], data["body"], data.get("user") or "", data["html_url"])
    return found


def upsert_comment(pr: PullRequest, existing: Comment | None, body: str) -> str:
    """Edit `existing` or create a new comment; returns its URL.

    Editing another person's comment needs write access to the repository: when it is refused, a new
    comment is created (it carries the merged summary, so nothing is lost).
    """
    payload = json.dumps({"body": body})
    if existing is not None:
        try:
            out = _gh(["api", "-X", "PATCH", f"repos/{pr.slug}/issues/comments/{existing.id}", "--input", "-"], payload)
            return json.loads(out)["html_url"]
        except PullRequestError:
            pass
    out = _gh(["api", "-X", "POST", f"repos/{pr.slug}/issues/{pr.number}/comments", "--input", "-"], payload)
    return json.loads(out)["html_url"]
