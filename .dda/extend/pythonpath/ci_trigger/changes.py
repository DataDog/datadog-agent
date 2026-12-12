# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""The files a pull request changes, as GitLab's `rules:changes` sees them."""

from __future__ import annotations

import subprocess
from pathlib import Path


class ChangesError(Exception):
    pass


def _git(root: Path, *args: str) -> str:
    result = subprocess.run(["git", *args], cwd=root, capture_output=True, text=True, check=False)
    if result.returncode != 0:
        raise ChangesError(f"`git {' '.join(args)}` failed: {result.stderr.strip()}")
    return result.stdout


def remote_ref(root: Path, branch: str, remote: str = "origin") -> str:
    """`origin/<branch>`, fetched so that it is current."""
    _git(root, "fetch", "--quiet", remote, f"+refs/heads/{branch}:refs/remotes/{remote}/{branch}")
    return f"{remote}/{branch}"


def changed_files(root: Path, head: str, compare_to: str) -> list[str]:
    """Files changed by `head` since it diverged from `compare_to`.

    GitLab compares from the merge base: this matched the jobs it created on real PR pipelines, while a
    direct diff against the tip of `compare_to` did not.
    """
    base = _git(root, "merge-base", compare_to, head).strip()
    # -z: paths as they are (no quoting of non-ASCII characters); --no-renames: a moved file is reported as a
    # deletion and an addition, so rules on its old directory match too
    out = _git(root, "diff", "--name-only", "-z", "--no-renames", base, head)
    return [path for path in out.split("\0") if path]


def commit_message(root: Path, commit: str) -> str:
    return _git(root, "log", "-1", "--format=%B", commit)
