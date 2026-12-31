import contextlib
import io
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import yaml
from invoke import MockContext
from invoke.exceptions import Exit

from tasks.libs.linter.allowlist import ErrorKind, LintError, Registry
from tasks.libs.linter.gitlab_allow_failure import (
    KEY_FIELDS,
    REGISTRY_PATH,
    REPO_ROOT,
    can_fail_silently,
    find_silent_jobs,
    format_error,
)
from tasks.linter import gitlab_ci_allow_failure


class TestCanFailSilently(unittest.TestCase):
    def assert_silent(self, expected, cases):
        for name, job in cases.items():
            with self.subTest(name):
                self.assertEqual(can_fail_silently(job), expected)

    def test_without_rules(self):
        self.assert_silent(
            True,
            {
                "allow_failure": {"allow_failure": True},
                "exit_codes list": {"allow_failure": {"exit_codes": [100]}},
                "exit_codes scalar": {"allow_failure": {"exit_codes": 1}},
                "always": {"when": "always", "allow_failure": True},
                "on_failure": {"when": "on_failure", "allow_failure": True},
                "delayed": {"when": "delayed", "start_in": "1 hour", "allow_failure": True},
            },
        )
        self.assert_silent(
            False,
            {
                "default": {},
                "disabled": {"allow_failure": False},
                "manual": {"when": "manual", "allow_failure": True},
                "manual by default": {"when": "manual"},
                "never": {"when": "never", "allow_failure": True},
            },
        )

    def test_rules_inherit_from_the_job(self):
        self.assert_silent(
            True,
            {
                "allow_failure": {"allow_failure": True, "rules": [{"if": "$A"}]},
                "when": {"when": "always", "rules": [{"if": "$A", "allow_failure": True}]},
            },
        )
        self.assert_silent(
            False,
            {"manual": {"when": "manual", "allow_failure": True, "rules": [{"if": "$A"}]}},
        )

    def test_rules_override_the_job(self):
        self.assert_silent(
            True,
            {
                "allow_failure": {"allow_failure": False, "rules": [{"when": "on_success", "allow_failure": True}]},
                "when": {"when": "manual", "allow_failure": True, "rules": [{"when": "on_success"}]},
            },
        )
        self.assert_silent(
            False,
            {
                "allow_failure": {"allow_failure": True, "rules": [{"if": "$A", "allow_failure": False}]},
                "when": {"allow_failure": True, "rules": [{"if": "$A", "when": "manual"}]},
            },
        )

    def test_one_automatic_rule_is_enough(self):
        manual = {"when": "manual", "allow_failure": True}
        never = {"if": "$B", "when": "never"}
        self.assertTrue(can_fail_silently({"rules": [never, {"if": "$MAIN", "allow_failure": True}, manual]}))
        self.assertFalse(can_fail_silently({"rules": [never, {"if": "$MAIN"}, manual]}))
        self.assertFalse(can_fail_silently({"allow_failure": True, "rules": [never]}))


class TestFindSilentJobs(unittest.TestCase):
    def test_find(self):
        silent = {"script": ["true"], "allow_failure": True}
        configs = {
            ".gitlab-ci.yml": {
                "stages": ["test"],
                "default": {"retry": 1},
                ".template": silent,
                "silent": silent,
                "silent_steps": {"run": [{"name": "a", "script": "true"}], "allow_failure": True},
                "loud": {"script": ["true"]},
            },
            "child.yml": {"trigger_job": {"trigger": {"project": "p"}, "allow_failure": True}},
        }
        self.assertEqual(find_silent_jobs(configs), {"silent", "silent_steps", "trigger_job"})

    def test_config_without_jobs_is_rejected(self):
        for configs in (None, {}, {".gitlab-ci.yml": {"stages": ["test"]}}):
            with self.subTest(configs=configs), self.assertRaises(ValueError):
                find_silent_jobs(configs)


class TestRegistry(unittest.TestCase):
    def test_repository_registry_is_valid(self):
        registry = Registry.parse((REPO_ROOT / REGISTRY_PATH).read_text(encoding="utf-8"), KEY_FIELDS)
        self.assertEqual(registry.errors, [])


class TestFormatError(unittest.TestCase):
    def test_unlisted_job_suggests_alternatives_and_entry(self):
        message = format_error(LintError(ErrorKind.UNLISTED, ("a",)))
        for expected in ("exit codes", "when: manual", "flak", "@DataDog/agent-devx", "- job: a\n"):
            self.assertIn(expected, message)

    def test_invalid_entry(self):
        self.assertIn(REGISTRY_PATH.as_posix(), format_error(LintError(ErrorKind.INVALID_VALUE, entry=1)))


class TestTask(unittest.TestCase):
    def run_task(self, jobs: dict, allowed: list[str]) -> tuple[int, str]:
        """Run the linter task on `jobs` with an allowlist of `allowed` jobs, and return its exit code and output."""
        entries = [{"job": job, "status": "debt", "reason": "x"} for job in allowed]
        output = io.StringIO()
        with tempfile.TemporaryDirectory() as tmp:
            registry, configs = Path(tmp) / "allow-failure.yaml", Path(tmp) / "configs.yml"
            registry.write_text(yaml.safe_dump({"entries": entries}))
            configs.write_text(yaml.safe_dump({".gitlab-ci.yml": jobs}))
            with (
                patch("tasks.libs.linter.gitlab_allow_failure.REGISTRY_PATH", registry),
                contextlib.redirect_stdout(output),
                contextlib.redirect_stderr(output),
            ):
                try:
                    gitlab_ci_allow_failure(MockContext(), configs_file=str(configs))
                except Exit as e:
                    return e.code, output.getvalue()
        return 0, output.getvalue()

    def test_accepts_listed_and_compliant_jobs(self):
        jobs = {
            "listed": {"script": ["true"], "allow_failure": True},
            "manual": {"script": ["true"], "allow_failure": True, "when": "manual"},
            "blocking": {"script": ["true"]},
        }
        code, output = self.run_task(jobs, ["listed"])
        self.assertEqual(code, 0, output)

    def test_rejects_unlisted_job(self):
        code, output = self.run_task({"new": {"script": ["true"], "allow_failure": True}}, [])
        self.assertEqual(code, 1)
        self.assertIn("- job: new\n", output)

    def test_rejects_stale_entry(self):
        code, output = self.run_task({"fixed": {"script": ["true"]}}, ["fixed"])
        self.assertEqual(code, 1)
        self.assertIn("stale entry fixed", output)
