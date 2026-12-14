"""Unit and real-binary end-to-end tests for the ast-grep linter task."""

from __future__ import annotations

import io
import json
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stderr
from pathlib import Path
from unittest import mock

from tasks.libs.linter.ast_grep import (
    AST_GREP_ALLOWLIST_DIR,
    AST_GREP_MULTITOOL_CWD_TARGET,
    AllowlistPolicy,
    AstGrepError,
    AstGrepFinding,
    evaluate_allowlists,
    load_allowlist_policies,
    load_allowlists,
    normalize_repo_path,
    run_ast_grep_scan,
)


def _finding(file: str, line: int, rule_id: str = "no-test-time-sleep") -> AstGrepFinding:
    return AstGrepFinding(
        file=file,
        start_line=line,
        rule_id=rule_id,
        severity="error",
        message="Avoid time.Sleep in tests",
    )


class TestLoadAllowlists(unittest.TestCase):
    def test_missing_directory_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(AstGrepError):
                load_allowlists(Path(tmp) / "missing")

    def test_valid_allowlist_loads(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "no-test-time-sleep.json").write_text('{"pkg/foo/foo_test.go": 2}\n', encoding="utf-8")
            self.assertEqual(load_allowlists(root), {"no-test-time-sleep": {"pkg/foo/foo_test.go": 2}})

    def test_non_positive_ceiling_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "no-test-time-sleep.json").write_text('{"pkg/foo/foo_test.go": 0}\n', encoding="utf-8")
            with self.assertRaises(AstGrepError):
                load_allowlists(root)

    def test_bool_or_malformed_allowlist_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "no-test-time-sleep.json").write_text('{"pkg/foo/foo_test.go": true}\n', encoding="utf-8")
            with self.assertRaises(AstGrepError):
                load_allowlists(root)


class TestLoadYamlAllowlists(unittest.TestCase):
    _YAML = (
        "# comments are the point of the YAML format\n"
        "stale: warn\n"
        "categories:\n"
        "  sockets:\n"
        "    pkg/a/a.go: 2 # two sockets\n"
        "  pending:\n"
        "    pkg/a/a.go: 1\n"
        "    pkg/b/b.go: 3\n"
    )

    def test_categories_sum_into_ceilings(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "no-paths.yaml").write_text(self._YAML, encoding="utf-8")
            self.assertEqual(load_allowlists(root), {"no-paths": {"pkg/a/a.go": 3, "pkg/b/b.go": 3}})
            policy = load_allowlist_policies(root)["no-paths"]
            self.assertFalse(policy.stale_is_error)
            self.assertEqual(policy.categories["pkg/a/a.go"], ("sockets", "pending"))
            self.assertEqual(policy.file_format, "yaml")

    def test_json_allowlist_keeps_default_policy(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "no-test-time-sleep.json").write_text('{"pkg/foo/foo_test.go": 2}\n', encoding="utf-8")
            self.assertEqual(load_allowlist_policies(root), {"no-test-time-sleep": AllowlistPolicy()})

    def test_invalid_stale_value_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "no-paths.yaml").write_text("stale: ignore\ncategories: {}\n", encoding="utf-8")
            with self.assertRaises(AstGrepError):
                load_allowlists(root)

    def test_unknown_top_level_key_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "no-paths.yaml").write_text("files:\n  pkg/a/a.go: 1\n", encoding="utf-8")
            with self.assertRaises(AstGrepError):
                load_allowlists(root)

    def test_non_positive_ceiling_in_category_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "no-paths.yaml").write_text("categories:\n  c:\n    pkg/a/a.go: 0\n", encoding="utf-8")
            with self.assertRaises(AstGrepError):
                load_allowlists(root)

    def test_json_and_yaml_for_same_rule_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "no-paths.json").write_text('{"pkg/a/a.go": 1}\n', encoding="utf-8")
            (root / "no-paths.yaml").write_text("categories:\n  c:\n    pkg/a/a.go: 1\n", encoding="utf-8")
            with self.assertRaises(AstGrepError):
                load_allowlists(root)

    def test_stale_entries_warn_instead_of_failing(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for rel in ("pkg/a/a.go", "pkg/b/b.go"):
                (root / rel).parent.mkdir(parents=True, exist_ok=True)
                (root / rel).write_text("package x\n", encoding="utf-8")
            policy = AllowlistPolicy(stale_is_error=False, categories={"pkg/b/b.go": ("pending",)}, file_format="yaml")
            warnings: list[str] = []
            errors = evaluate_allowlists(
                [_finding("pkg/a/a.go", 1, "no-paths")],
                {"no-paths": {"pkg/a/a.go": 2, "pkg/b/b.go": 1, "pkg/gone/gone.go": 1}},
                repo_root=root,
                policies={"no-paths": policy},
                warnings=warnings,
            )
            self.assertEqual(errors, [])
            self.assertEqual(len(warnings), 3)
            self.assertTrue(any("lower its allowlist ceiling to 1" in w for w in warnings))
            self.assertTrue(any("[pending]" in w and "pkg/b/b.go" in w for w in warnings))
            self.assertTrue(any("file no longer exists" in w for w in warnings))
            self.assertTrue(all("no-paths.yaml" in w for w in warnings))

    def test_warn_policy_still_fails_new_violations(self) -> None:
        policy = AllowlistPolicy(stale_is_error=False, file_format="yaml")
        findings = [_finding("pkg/a/a.go", 1, "no-paths"), _finding("pkg/a/a.go", 2, "no-paths")]
        errors = evaluate_allowlists(
            [*findings, _finding("pkg/new/new.go", 5, "no-paths")],
            {"no-paths": {"pkg/a/a.go": 1}},
            policies={"no-paths": policy},
            warnings=[],
        )
        self.assertTrue(any("exceeding legacy allowlist ceiling of 1" in e and "no-paths.yaml" in e for e in errors))
        self.assertTrue(any(e.startswith("pkg/new/new.go:5:") for e in errors))


class TestEvaluateAllowlists(unittest.TestCase):
    def test_unlisted_file_fails(self) -> None:
        errors = evaluate_allowlists([_finding("pkg/new/new_test.go", 10)], {"no-test-time-sleep": {}})
        self.assertEqual(len(errors), 1)
        self.assertIn("pkg/new/new_test.go:10:", errors[0])

    def test_legacy_file_at_ceiling_passes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "pkg/legacy").mkdir(parents=True)
            (root / "pkg/legacy/a_test.go").write_text("package legacy\n", encoding="utf-8")
            findings = [_finding("pkg/legacy/a_test.go", 10), _finding("pkg/legacy/a_test.go", 20)]
            errors = evaluate_allowlists(
                findings,
                {"no-test-time-sleep": {"pkg/legacy/a_test.go": 2}},
                repo_root=root,
            )
            self.assertEqual(errors, [])

    def test_legacy_file_exceeding_ceiling_fails(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "pkg/legacy").mkdir(parents=True)
            (root / "pkg/legacy/a_test.go").write_text("package legacy\n", encoding="utf-8")
            findings = [
                _finding("pkg/legacy/a_test.go", 10),
                _finding("pkg/legacy/a_test.go", 20),
                _finding("pkg/legacy/a_test.go", 30),
            ]
            errors = evaluate_allowlists(
                findings,
                {"no-test-time-sleep": {"pkg/legacy/a_test.go": 2}},
                repo_root=root,
            )
            self.assertTrue(any("exceeding legacy allowlist ceiling of 2" in e for e in errors))

    def test_stale_ceiling_when_count_drops_fails_monotone_ratchet(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "pkg/legacy").mkdir(parents=True)
            (root / "pkg/legacy/a_test.go").write_text("package legacy\n", encoding="utf-8")
            errors = evaluate_allowlists(
                [_finding("pkg/legacy/a_test.go", 10)],
                {"no-test-time-sleep": {"pkg/legacy/a_test.go": 2}},
                repo_root=root,
            )
            self.assertEqual(len(errors), 1)
            self.assertIn("lower its allowlist ceiling to 1", errors[0])

    def test_zero_remaining_violations_requires_removing_entry(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "pkg/legacy").mkdir(parents=True)
            (root / "pkg/legacy/a_test.go").write_text("package legacy\n", encoding="utf-8")
            errors = evaluate_allowlists(
                [],
                {"no-test-time-sleep": {"pkg/legacy/a_test.go": 2}},
                repo_root=root,
            )
            self.assertEqual(len(errors), 1)
            self.assertIn("remove it from the allowlist", errors[0])

    def test_deleted_allowlisted_file_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            errors = evaluate_allowlists(
                [],
                {"no-test-time-sleep": {"pkg/deleted/gone_test.go": 1}},
                repo_root=Path(tmp),
            )
            self.assertEqual(len(errors), 1)
            self.assertIn("file no longer exists", errors[0])

    def test_scoped_files_ignores_untouched_allowlist_entries(self) -> None:
        errors = evaluate_allowlists(
            [],
            {"no-test-time-sleep": {"pkg/other/other_test.go": 3}},
            scoped_files={"pkg/touched/clean_test.go"},
        )
        self.assertEqual(errors, [])


class TestRunAstGrepScan(unittest.TestCase):
    def test_missing_config_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with self.assertRaises(AstGrepError):
                run_ast_grep_scan(root / "missing.yml", ["pkg/foo_test.go"], cwd=root)

    def test_nonzero_exit_without_findings_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            cfg = root / "sgconfig.yml"
            cfg.write_text("ruleDirs: []\n", encoding="utf-8")
            fake_proc = subprocess.CompletedProcess(
                ["bazel", "run"], returncode=6, stdout="", stderr="Error: Cannot read configuration."
            )
            with mock.patch("tasks.libs.build.bazel.bazel", return_value=fake_proc):
                with self.assertRaises(AstGrepError):
                    run_ast_grep_scan(cfg, ["pkg/foo_test.go"], cwd=root)

    def test_malformed_json_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            cfg = root / "sgconfig.yml"
            cfg.write_text("ruleDirs: []\n", encoding="utf-8")
            fake_proc = subprocess.CompletedProcess(["bazel", "run"], returncode=1, stdout="not-json\n", stderr="")
            with mock.patch("tasks.libs.build.bazel.bazel", return_value=fake_proc):
                with self.assertRaises(AstGrepError):
                    run_ast_grep_scan(cfg, ["pkg/foo_test.go"], cwd=root)

    def test_parses_stream_findings_on_exit_one(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            cfg = root / "sgconfig.yml"
            cfg.write_text("ruleDirs: []\n", encoding="utf-8")
            finding_json = json.dumps(
                {
                    "file": "pkg/foo/foo_test.go",
                    "ruleId": "no-test-time-sleep",
                    "severity": "error",
                    "message": "Avoid time.Sleep in tests",
                    "range": {"start": {"line": 8, "column": 1}, "end": {"line": 8, "column": 24}},
                }
            )
            fake_proc = subprocess.CompletedProcess(
                ["bazel", "run"], returncode=1, stdout=finding_json + "\n", stderr="Error: 1 error(s) found"
            )
            with mock.patch("tasks.libs.build.bazel.bazel", return_value=fake_proc) as mock_bazel:
                findings = run_ast_grep_scan(cfg, ["pkg/foo/foo_test.go"], cwd=root)
            self.assertEqual(len(findings), 1)
            self.assertEqual(findings[0].start_line, 9)
            mock_bazel.assert_called_once()
            self.assertIn(AST_GREP_MULTITOOL_CWD_TARGET, mock_bazel.call_args.args)

    def test_parses_stream_findings_on_exit_zero(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            cfg = root / "sgconfig.yml"
            cfg.write_text("ruleDirs: []\n", encoding="utf-8")
            finding_json = json.dumps(
                {
                    "file": "pkg/foo/foo_test.go",
                    "ruleId": "no-test-time-sleep",
                    "severity": "warning",
                    "message": "Avoid time.Sleep in tests",
                    "range": {"start": {"line": 3, "column": 1}, "end": {"line": 3, "column": 24}},
                }
            )
            fake_proc = subprocess.CompletedProcess(
                ["bazel", "run"], returncode=0, stdout=finding_json + "\n", stderr=""
            )
            with mock.patch("tasks.libs.build.bazel.bazel", return_value=fake_proc):
                findings = run_ast_grep_scan(cfg, ["pkg/foo/foo_test.go"], cwd=root)
            self.assertEqual(len(findings), 1)
            self.assertEqual(findings[0].start_line, 4)
            self.assertEqual(findings[0].rule_id, "no-test-time-sleep")

    def test_normalizes_absolute_in_repo_finding_paths(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            cfg = root / "sgconfig.yml"
            cfg.write_text("ruleDirs: []\n", encoding="utf-8")
            in_repo_abs = (root / "pkg/foo/foo_test.go").as_posix()
            finding_json = json.dumps(
                {
                    "file": in_repo_abs,
                    "ruleId": "no-test-time-sleep",
                    "severity": "error",
                    "message": "Avoid time.Sleep in tests",
                    "range": {"start": {"line": 5, "column": 1}, "end": {"line": 5, "column": 24}},
                }
            )
            fake_proc = subprocess.CompletedProcess(
                ["bazel", "run"], returncode=1, stdout=finding_json + "\n", stderr=""
            )
            with mock.patch("tasks.libs.build.bazel.bazel", return_value=fake_proc):
                findings = run_ast_grep_scan(cfg, [in_repo_abs], cwd=root)
            self.assertEqual(len(findings), 1)
            self.assertEqual(findings[0].file, "pkg/foo/foo_test.go")
            self.assertEqual(normalize_repo_path("./pkg/foo/../foo/foo_test.go", repo_root=root), "pkg/foo/foo_test.go")
            self.assertEqual(normalize_repo_path("/outside/other_test.go", repo_root=root), "/outside/other_test.go")


class TestAstGrepTask(unittest.TestCase):
    def test_missing_explicit_path_fails_closed(self) -> None:
        from invoke import MockContext
        from invoke.exceptions import Exit

        from tasks.linter import ast_grep

        fake_ctx = MockContext()
        with self.assertRaises(Exit) as ctx_exc:
            ast_grep(fake_ctx, path=["pkg/does_not_exist_test.go"])
        self.assertEqual(ctx_exc.exception.code, 1)

    def test_compliant_file_passes_through_task_with_real_binary(self) -> None:
        from invoke import MockContext

        from tasks.linter import ast_grep

        fake_ctx = MockContext()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            good = root / "good_test.go"
            good.write_text(
                'package pkg\n\nimport "testing"\n\nfunc TestOK(t *testing.T) {}\n',
                encoding="utf-8",
            )
            synctest_file = root / "synctest_test.go"
            synctest_file.write_text(
                "package pkg\n\n"
                'import (\n\t"testing"\n\t"testing/synctest"\n\t"time"\n)\n\n'
                "func TestVirtualSleep(t *testing.T) {\n"
                "\tsynctest.Test(t, func(t *testing.T) {\n"
                "\t\ttime.Sleep(time.Second)\n"
                "\t})\n"
                "}\n",
                encoding="utf-8",
            )
            ast_grep(fake_ctx, path=[good.as_posix(), synctest_file.as_posix()])

    def test_planted_sleep_fails_through_task_with_real_binary(self) -> None:
        from invoke import MockContext
        from invoke.exceptions import Exit

        from tasks.linter import ast_grep

        fake_ctx = MockContext()
        with tempfile.TemporaryDirectory() as tmp:
            bad = Path(tmp) / "bad_test.go"
            bad.write_text(
                'package pkg\n\nimport (\n\t"testing"\n\t"time"\n)\n\n'
                "func TestSleep(t *testing.T) {\n"
                "\ttime.Sleep(time.Millisecond)\n"
                "}\n",
                encoding="utf-8",
            )
            stderr = io.StringIO()
            with redirect_stderr(stderr):
                with self.assertRaises(Exit) as ctx_exc:
                    ast_grep(fake_ctx, path=[bad.as_posix()])
            self.assertEqual(ctx_exc.exception.code, 1)
            self.assertIn("no-test-time-sleep", stderr.getvalue())
            self.assertIn("bad_test.go", stderr.getvalue())

    def test_absolute_path_to_allowlisted_file_passes_through_task_with_real_binary(self) -> None:
        from invoke import MockContext

        from tasks.linter import ast_grep

        allowlisted = sorted(load_allowlists(AST_GREP_ALLOWLIST_DIR).get("no-test-time-sleep", {}))
        if not allowlisted:
            self.skipTest("no legacy allowlisted files remaining")
        abs_target = (Path.cwd() / allowlisted[0]).resolve().as_posix()
        fake_ctx = MockContext()
        ast_grep(fake_ctx, path=[abs_target])

    def test_e2e_registry_rules_through_task_with_real_binary(self) -> None:
        from invoke import MockContext
        from invoke.exceptions import Exit

        from tasks.linter import ast_grep

        fake_ctx = MockContext()
        with tempfile.TemporaryDirectory() as tmp:
            e2e_dir = Path(tmp) / "test" / "new-e2e" / "tests" / "sample"
            e2e_dir.mkdir(parents=True)

            # Compliant Go + YAML files (including annotated GCP-only mirror.gcr.io exceptions),
            # plus exempted internet-access.yaml and an outside-e2e file.
            good_go = e2e_dir / "good.go"
            good_go.write_text(
                "package sample\n\n"
                "// public.ecr.aws in comment\n"
                'const img = "ghcr.io/datadog/apps-dogstatsd:v0.0.10"\n'
                "// ast-grep-ignore: no-e2e-unproxied-registry-go -- GCP-only test\n"
                'const gcpImg = "mirror.gcr.io/library/busybox:1.37.0"\n',
                encoding="utf-8",
            )
            good_yaml = e2e_dir / "compose.yaml"
            good_yaml.write_text(
                "# 669783387624.dkr.ecr.us-east-1.amazonaws.com in comment\n"
                "services:\n"
                "  app:\n"
                "    image: ${DD_REGISTRY:-docker.io}/library/busybox:1.37.0\n"
                "  gcp:\n"
                "    # ast-grep-ignore: no-e2e-unproxied-registry-yaml -- GCP-only test\n"
                "    image: mirror.gcr.io/library/busybox:1.37.0\n",
                encoding="utf-8",
            )
            internet_access = Path(tmp) / "test" / "new-e2e" / "internet-access.yaml"
            internet_access.write_text(
                "entries:\n  - reason: pulls from public.ecr.aws and 669783387624.dkr.ecr.us-east-1.amazonaws.com\n",
                encoding="utf-8",
            )
            outside_e2e = Path(tmp) / "pkg" / "other.go"
            outside_e2e.parent.mkdir(parents=True)
            outside_e2e.write_text(
                'package pkg\n\nconst img = "public.ecr.aws/docker/library/busybox:1.37.0"\n',
                encoding="utf-8",
            )
            ast_grep(
                fake_ctx,
                path=[
                    good_go.as_posix(),
                    good_yaml.as_posix(),
                    internet_access.as_posix(),
                    outside_e2e.as_posix(),
                ],
            )
            # Planted violations across both Go and YAML for both registry rules.
            bad_go = e2e_dir / "bad.go"
            bad_go.write_text(
                'package sample\n\n'
                'const a = "public.ecr.aws/docker/library/busybox:1.37.0"\n'
                'const b = "669783387624.dkr.ecr.us-east-1.amazonaws.com/dockerhub/library/alpine:3.20"\n',
                encoding="utf-8",
            )
            bad_yaml = e2e_dir / "bad-compose.yaml"
            bad_yaml.write_text(
                "services:\n"
                "  a:\n"
                "    image: mirror.gcr.io/library/busybox:1.37.0\n"
                "  b:\n"
                '    image: "669783387624.dkr.ecr.us-east-1.amazonaws.com/dockerhub/library/alpine:3.20"\n',
                encoding="utf-8",
            )
            stderr = io.StringIO()
            with redirect_stderr(stderr):
                with self.assertRaises(Exit) as ctx_exc:
                    ast_grep(fake_ctx, path=[bad_go.as_posix(), bad_yaml.as_posix()])
            self.assertEqual(ctx_exc.exception.code, 1)
            err_text = stderr.getvalue()
            self.assertIn("no-e2e-unproxied-registry-go", err_text)
            self.assertIn("no-e2e-hardcoded-ecr-go", err_text)
            self.assertIn("no-e2e-unproxied-registry-yaml", err_text)
            self.assertIn("no-e2e-hardcoded-ecr-yaml", err_text)

    def test_hardcoded_default_path_rule_through_task_with_real_binary(self) -> None:
        from invoke import MockContext
        from invoke.exceptions import Exit

        from tasks.linter import ast_grep

        fake_ctx = MockContext()
        with tempfile.TemporaryDirectory() as tmp:
            pkg_dir = Path(tmp) / "pkg" / "sample"
            pkg_dir.mkdir(parents=True)
            good = pkg_dir / "good.go"
            good.write_text(
                "package sample\n\n"
                "// /etc/datadog-agent in a comment is fine\n"
                'const install = "/opt/datadog-agent/embedded"\n',
                encoding="utf-8",
            )
            # Test files and files pinned to another OS are out of the rule's scope.
            exempt_test = pkg_dir / "exempt_test.go"
            exempt_test.write_text('package sample\n\nconst a = "/etc/datadog-agent"\n', encoding="utf-8")
            exempt_windows = pkg_dir / "exempt_windows.go"
            exempt_windows.write_text('package sample\n\nconst b = "/var/log/datadog"\n', encoding="utf-8")
            ast_grep(fake_ctx, path=[good.as_posix(), exempt_test.as_posix(), exempt_windows.as_posix()])

            bad = pkg_dir / "bad.go"
            bad.write_text('package sample\n\nconst sock = "/var/run/datadog/dsd.socket"\n', encoding="utf-8")
            stderr = io.StringIO()
            with redirect_stderr(stderr):
                with self.assertRaises(Exit) as ctx_exc:
                    ast_grep(fake_ctx, path=[bad.as_posix()])
            self.assertEqual(ctx_exc.exception.code, 1)
            self.assertIn("no-hardcoded-default-paths-go", stderr.getvalue())
            self.assertIn("defaultpaths", stderr.getvalue())


if __name__ == "__main__":
    unittest.main(argv=[sys.argv[0]])
