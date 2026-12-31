import contextlib
import io
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import yaml
from invoke import MockContext
from invoke.exceptions import Exit

from tasks.libs.ciproviders.gitlab_api import read_content
from tasks.libs.linter.allowlist import ErrorKind, LintError, Registry
from tasks.libs.linter.gitlab_retry import (
    KEY_FIELDS,
    REGISTRY_PATH,
    REPO_ROOT,
    find_retried_jobs,
    format_error,
    retries_job_failures,
)
from tasks.linter import gitlab_ci_retry

INFRA = {"max": 2, "when": ["runner_system_failure", "stuck_or_timeout_failure"]}


class TestRetriesJobFailures(unittest.TestCase):
    def test_forbidden(self):
        for retry in (
            1,
            2,
            {"max": 1},
            {"max": 1, "when": "always"},
            {"max": 1, "when": ["always"]},
            {"max": 1, "when": "script_failure"},
            {"max": 2, "when": ["runner_system_failure", "job_execution_timeout"]},
            {"max": 1, "exit_codes": 42},
            INFRA | {"exit_codes": 1},
            INFRA | {"exit_codes": [42, 1]},
        ):
            with self.subTest(retry=retry):
                self.assertTrue(retries_job_failures(retry))

    def test_allowed(self):
        for retry in (
            None,
            0,
            {},
            {"max": 0},
            {"max": 0, "when": "always"},
            {"max": 1, "when": "runner_system_failure"},
            INFRA,
            INFRA | {"exit_codes": 42},
            INFRA | {"exit_codes": [42]},
        ):
            with self.subTest(retry=retry):
                self.assertFalse(retries_job_failures(retry))

    def test_repository_infra_policy_is_allowed(self):
        config = read_content(MockContext(), str(REPO_ROOT / ".gitlab-ci.yml"))
        self.assertFalse(retries_job_failures(config[".retry_only_infra_failure"]["retry"]))


class TestFindRetriedJobs(unittest.TestCase):
    def test_own_retry(self):
        configs = {
            "main.yml": {
                "stages": ["test"],
                ".template": {"script": ["true"], "retry": 1},
                "retried": {"script": ["true"], "retry": 1},
                "steps": {"run": [{"name": "a", "script": "true"}], "retry": 1},
                "infra": {"script": ["true"], "retry": INFRA},
                "unset": {"script": ["true"]},
            },
        }
        self.assertEqual(find_retried_jobs(configs), {"retried", "steps"})

    def test_default_retry(self):
        configs = {
            "main.yml": {
                "default": {"retry": 1},
                "inherits": {"script": ["true"]},
                "inherits_all": {"script": ["true"], "inherit": {"default": True}},
                "inherits_retry": {"script": ["true"], "inherit": {"default": ["retry"]}},
                "inherits_variables": {"script": ["true"], "inherit": {"variables": False}},
                "overrides": {"script": ["true"], "retry": 0},
                "opts_out": {"script": ["true"], "inherit": {"default": False}},
                "inherits_image": {"script": ["true"], "inherit": {"default": ["image"]}},
                "trigger": {"trigger": {"project": "p"}},
            },
            "child.yml": {"other_pipeline": {"script": ["true"]}},
        }
        self.assertEqual(
            find_retried_jobs(configs), {"inherits", "inherits_all", "inherits_retry", "inherits_variables"}
        )

    def test_config_without_jobs_is_rejected(self):
        for configs in (None, {}, {"main.yml": {"stages": ["test"]}}):
            with self.subTest(configs=configs), self.assertRaises(ValueError):
                find_retried_jobs(configs)


class TestRegistry(unittest.TestCase):
    def test_repository_registry_is_valid(self):
        registry = Registry.parse((REPO_ROOT / REGISTRY_PATH).read_text(encoding="utf-8"), KEY_FIELDS)
        self.assertEqual(registry.errors, [])


class TestFormatError(unittest.TestCase):
    def test_unlisted_job_suggests_alternatives_and_entry(self):
        message = format_error(LintError(ErrorKind.UNLISTED, ("a",)))
        for expected in ("flak", "tools/ci/retry.sh", "@DataDog/agent-devx", "- job: a\n"):
            self.assertIn(expected, message)

    def test_invalid_entry(self):
        self.assertIn(REGISTRY_PATH.as_posix(), format_error(LintError(ErrorKind.INVALID_VALUE, entry=1)))


class TestTask(unittest.TestCase):
    def run_task(self, jobs: dict, allowed: list[str]) -> tuple[int, str]:
        """Run the linter task on `jobs` with an allowlist of `allowed` jobs, and return its exit code and output."""
        entries = [{"job": job, "status": "debt", "reason": "x"} for job in allowed]
        output = io.StringIO()
        with tempfile.TemporaryDirectory() as tmp:
            registry, configs = Path(tmp) / "retry.yaml", Path(tmp) / "configs.yml"
            registry.write_text(yaml.safe_dump({"entries": entries}))
            configs.write_text(yaml.safe_dump({".gitlab-ci.yml": jobs}))
            with (
                patch("tasks.libs.linter.gitlab_retry.REGISTRY_PATH", registry),
                contextlib.redirect_stdout(output),
                contextlib.redirect_stderr(output),
            ):
                try:
                    gitlab_ci_retry(MockContext(), configs_file=str(configs))
                except Exit as e:
                    return e.code, output.getvalue()
        return 0, output.getvalue()

    def test_accepts_listed_and_compliant_jobs(self):
        jobs = {"listed": {"script": ["true"], "retry": 1}, "infra": {"script": ["true"], "retry": INFRA}}
        code, output = self.run_task(jobs, ["listed"])
        self.assertEqual(code, 0, output)

    def test_rejects_unlisted_job(self):
        code, output = self.run_task({"new": {"script": ["true"], "retry": 1}}, [])
        self.assertEqual(code, 1)
        self.assertIn("- job: new\n", output)

    def test_rejects_stale_entry(self):
        code, output = self.run_task({"fixed": {"script": ["true"]}}, ["fixed"])
        self.assertEqual(code, 1)
        self.assertIn("stale entry fixed", output)
