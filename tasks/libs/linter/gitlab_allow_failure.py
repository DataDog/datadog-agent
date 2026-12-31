"""Checks that every GitLab CI job that runs automatically and ignores its own failures is listed in the allowlist registry."""

from __future__ import annotations

from pathlib import Path

from tasks.libs.ciproviders.gitlab_api import is_leaf_job
from tasks.libs.linter.allowlist import ErrorKind, LintError, format_invalid_entry

REPO_ROOT = Path(__file__).resolve().parents[3]
REGISTRY_PATH = Path(".gitlab/allow-failure.yaml")
POLICY_DOC = Path(".gitlab/codereview_guideline.md")
KEY_FIELDS = {"job": str}


# === Jobs === #


def can_fail_silently(job: dict) -> bool:
    """Return whether the resolved `job` can run without a manual action and have its failure ignored.

    `when` and `allow_failure` set on a rule override those of the job.
    """
    return any(
        rule.get("when", job.get("when")) not in ("manual", "never")
        and rule.get("allow_failure", job.get("allow_failure")) not in (None, False)
        for rule in job.get("rules") or [{}]
    )


def find_silent_jobs(configs: dict[str, dict]) -> set[str]:
    """Return the names of the jobs that can fail silently in `configs`, a map of entry point to resolved configuration."""
    jobs = [
        (name, job) for config in (configs or {}).values() for name, job in config.items() if is_leaf_job(name, job)
    ]
    if not jobs:
        raise ValueError("no job found in the GitLab CI configuration")
    return {name for name, job in jobs if can_fail_silently(job)}


# === Output === #


def format_error(error: LintError) -> str:
    """Return the message to show to the user for `error`."""
    match error:
        case LintError(kind=ErrorKind.UNLISTED, key=(job,)):
            return (
                f"{job} can run automatically with allow_failure but is not listed in {REGISTRY_PATH.as_posix()}.\n"
                f"Remove allow_failure from its automatic runs (see {POLICY_DOC.as_posix()}):\n"
                f"- handle the expected failures or exit codes in the job's script,\n"
                f"- or only run it with `when: manual`,\n"
                f"- or fix its flakiness.\n"
                f"Otherwise, request an exception from @DataDog/agent-devx by adding:\n"
                f"- job: {job}\n  status: justified\n"
                f"  reason: <why this job must run automatically and ignore its failures>"
            )
        case LintError(kind=ErrorKind.STALE_ENTRY, key=(job,)):
            return (
                f"{REGISTRY_PATH.as_posix()}: stale entry {job} matches no job that runs automatically with "
                f"allow_failure; remove it"
            )
    return format_invalid_entry(error, REGISTRY_PATH, KEY_FIELDS)
