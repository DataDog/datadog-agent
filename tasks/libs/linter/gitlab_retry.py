"""Checks that every GitLab CI job retried after its own failures is listed in the allowlist registry."""

from __future__ import annotations

from pathlib import Path

from tasks.libs.ciproviders.gitlab_api import is_leaf_job
from tasks.libs.linter.allowlist import ErrorKind, LintError, format_invalid_entry

REPO_ROOT = Path(__file__).resolve().parents[3]
REGISTRY_PATH = Path(".gitlab/retry.yaml")
POLICY_DOC = Path(".gitlab/codereview_guideline.md")
KEY_FIELDS = {"job": str}

# Failures that a job can't handle itself
INFRA_FAILURES = {
    "runner_system_failure",
    "stuck_or_timeout_failure",
    "unknown_failure",
    "api_failure",
    "scheduler_failure",
    "stale_schedule",
    "data_integrity_failure",
}
# Exit code with which a script explicitly asks for a retry
RETRY_EXIT_CODE = 42


# === Jobs === #


def _as_set(value) -> set:
    return set(value) if isinstance(value, list) else {value}


def retries_job_failures(retry: int | dict | None) -> bool:
    """Return whether the `retry` policy covers more than infrastructure failures and explicit requests from the script."""
    if not retry:
        return False
    if isinstance(retry, int):
        return True
    if retry.get("max") == 0:
        return False
    return not (
        _as_set(retry.get("when", "always")) <= INFRA_FAILURES
        and _as_set(retry.get("exit_codes", [])) <= {RETRY_EXIT_CODE}
    )


def _effective_retry(job: dict, default: dict) -> int | dict | None:
    inherited = job.get("inherit", {}).get("default", True)
    if isinstance(inherited, list):
        inherited = "retry" in inherited
    return job.get("retry", default.get("retry") if inherited else None)


def find_retried_jobs(configs: dict[str, dict]) -> set[str]:
    """Return the names of the jobs retried after their own failures in `configs`, a map of entry point to resolved configuration.

    Trigger jobs are ignored, as GitLab can't retry them.
    """
    jobs = [
        (name, _effective_retry(job, config.get("default", {})))
        for config in (configs or {}).values()
        for name, job in config.items()
        if is_leaf_job(name, job) and "trigger" not in job
    ]
    if not jobs:
        raise ValueError("no job found in the GitLab CI configuration")
    return {name for name, retry in jobs if retries_job_failures(retry)}


# === Output === #


def format_error(error: LintError) -> str:
    """Return the message to show to the user for `error`."""
    match error:
        case LintError(kind=ErrorKind.UNLISTED, key=(job,)):
            return (
                f"{job} is retried after its own failures but is not listed in {REGISTRY_PATH.as_posix()}.\n"
                f"Remove its retry, as infrastructure failures are retried by default (see {POLICY_DOC.as_posix()}):\n"
                f"- fix its flakiness,\n"
                f"- or retry the smallest flaky command in the job's script, for example with tools/ci/retry.sh.\n"
                f"Otherwise, request an exception from @DataDog/agent-devx by adding:\n"
                f"- job: {job}\n  status: justified\n  reason: <why the whole job must be retried>"
            )
        case LintError(kind=ErrorKind.STALE_ENTRY, key=(job,)):
            return (
                f"{REGISTRY_PATH.as_posix()}: stale entry {job} matches no job retried after its own failures; "
                f"remove it"
            )
    return format_invalid_entry(error, REGISTRY_PATH, KEY_FIELDS)
