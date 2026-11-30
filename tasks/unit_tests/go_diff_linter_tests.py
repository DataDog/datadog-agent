"""Unit tests for diff-scoped Go lint discovery and the `linter.go-diff` task."""

from __future__ import annotations

import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from invoke import MockContext
from invoke.exceptions import Exit

from tasks.libs.linter.go import get_diff_lint_modules, validate_golangci_config
from tasks.linter import go_diff
from tasks.modules import GoModule


class TestGetDiffLintModules(unittest.TestCase):
    def test_uses_explicit_base_rev_and_preserves_nested_packages(self) -> None:
        fake_ctx = mock.Mock()
        diff_out = "pkg/foo/a_test.go\npkg/foo/bar/b_test.go\nREADME.md\n"

        def fake_run(cmd, **_kwargs):
            if cmd.startswith("git diff "):
                return mock.Mock(stdout=diff_out, stderr="")
            return mock.Mock(stdout="example/pkg", stderr="")

        fake_ctx.run.side_effect = fake_run
        root_module = GoModule(".", test_targets=["./pkg"], lint_targets=["./pkg"])

        with (
            mock.patch("tasks.libs.linter.go.os.path.isdir", return_value=True),
            mock.patch("tasks.libs.linter.go.get_go_module", return_value="."),
            mock.patch("tasks.libs.linter.go.get_module_by_path", return_value=root_module),
        ):
            modules = get_diff_lint_modules(fake_ctx, "HEAD~1", build_tags=["test"])

        # Must pass the exact resolved base_rev to git diff (not release.json's base branch).
        first_cmd = fake_ctx.run.call_args_list[0].args[0]
        self.assertIn("HEAD~1", first_cmd)
        # Both parent and child packages must be preserved for non-recursive linting.
        self.assertEqual(len(modules), 1)
        self.assertEqual(modules[0].lint_targets, ["./pkg/foo", "./pkg/foo/bar"])

    def test_nested_module_uses_posix_prefix_matching(self) -> None:
        fake_ctx = mock.Mock()

        def fake_run(cmd, **_kwargs):
            if cmd.startswith("git diff "):
                return mock.Mock(stdout="comp/core/config/config_test.go\n", stderr="")
            return mock.Mock(stdout="example/pkg", stderr="")

        fake_ctx.run.side_effect = fake_run
        nested_module = GoModule("comp/core/config", test_targets=["."], lint_targets=["."])

        with (
            mock.patch("tasks.libs.linter.go.os.path.isdir", return_value=True),
            mock.patch("tasks.libs.linter.go.get_go_module", return_value="comp/core/config"),
            mock.patch("tasks.libs.linter.go.get_module_by_path", return_value=nested_module),
        ):
            modules = get_diff_lint_modules(fake_ctx, "origin/main", build_tags=["test"])

        self.assertEqual(len(modules), 1)
        self.assertEqual(modules[0].path, "comp/core/config")
        self.assertEqual(modules[0].lint_targets, ["./."])

    def test_skips_packages_excluded_by_build_constraints(self) -> None:
        fake_ctx = mock.Mock()

        def fake_run(cmd, **_kwargs):
            if cmd.startswith("git diff "):
                return mock.Mock(stdout="pkg/winonly/win_test.go\n", stderr="")
            return mock.Mock(stdout="", stderr="build constraints exclude all Go files in ./pkg/winonly")

        fake_ctx.run.side_effect = fake_run
        root_module = GoModule(".", test_targets=["./pkg"], lint_targets=["./pkg"])

        with (
            mock.patch("tasks.libs.linter.go.os.path.isdir", return_value=True),
            mock.patch("tasks.libs.linter.go.get_go_module", return_value="."),
            mock.patch("tasks.libs.linter.go.get_module_by_path", return_value=root_module),
        ):
            modules = get_diff_lint_modules(fake_ctx, "origin/main", build_tags=["linux"])

        self.assertEqual(modules, [])


class TestValidateGolangciConfig(unittest.TestCase):
    def test_missing_config_fails_closed(self) -> None:
        with self.assertRaises(Exit) as ctx_exc:
            validate_golangci_config(Path("nonexistent/golangci-diff.yml"))
        self.assertEqual(ctx_exc.exception.code, 1)

    def test_valid_config_runs_verify_and_linters(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cfg = Path(tmp) / "golangci-diff.yml"
            cfg.write_text('version: "2"\n', encoding="utf-8")
            ok = subprocess.CompletedProcess(["bazel"], 0, "", "")
            with mock.patch("tasks.libs.linter.go.bazel", return_value=ok) as mock_bazel:
                validate_golangci_config(cfg)

        self.assertEqual(mock_bazel.call_count, 2)
        self.assertEqual(
            mock_bazel.call_args_list[0].args[:5], ("run", "//internal/tools:golangci-lint", "--", "config", "verify")
        )
        self.assertEqual(
            mock_bazel.call_args_list[1].args[:4], ("run", "//internal/tools:golangci-lint", "--", "linters")
        )

    def test_invalid_schema_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cfg = Path(tmp) / "golangci-diff.yml"
            cfg.write_text("bad: true\n", encoding="utf-8")
            bad = subprocess.CompletedProcess(["bazel"], 3, "", "jsonschema: additional properties not allowed")
            with mock.patch("tasks.libs.linter.go.bazel", return_value=bad):
                with self.assertRaises(Exit) as ctx_exc:
                    validate_golangci_config(cfg)
            self.assertEqual(ctx_exc.exception.code, 1)

    def test_unknown_linter_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cfg = Path(tmp) / "golangci-diff.yml"
            cfg.write_text("version: \"2\"\n", encoding="utf-8")
            ok = subprocess.CompletedProcess(["bazel"], 0, "", "")
            bad = subprocess.CompletedProcess(["bazel"], 3, "", "unknown linters: 'bogus'")
            with mock.patch("tasks.libs.linter.go.bazel", side_effect=[ok, bad]):
                with self.assertRaises(Exit) as ctx_exc:
                    validate_golangci_config(cfg)
            self.assertEqual(ctx_exc.exception.code, 1)


class TestGoDiffTask(unittest.TestCase):
    def test_forwards_base_rev_and_non_recursive_modules_and_exits_nonzero_on_failure(self) -> None:
        fake_ctx = MockContext()
        discovered = [GoModule(".", test_targets=["./pkg/a", "./pkg/a/b"], lint_targets=["./pkg/a", "./pkg/a/b"])]

        with (
            mock.patch("tasks.linter.validate_golangci_config") as mock_validate,
            mock.patch("tasks.linter.check_tools_version"),
            mock.patch("tasks.linter.compute_build_tags_for_flavor", return_value=["linux"]),
            mock.patch("tasks.linter.get_diff_lint_modules", return_value=discovered) as mock_discover,
            mock.patch("tasks.linter.run_lint_go", return_value=(mock.Mock(), [])) as mock_lint,
            mock.patch("tasks.linter.process_result", return_value=False),
        ):
            with self.assertRaises(Exit) as ctx_exc:
                go_diff(fake_ctx, base_rev="HEAD~1", headless_mode=True)
            self.assertEqual(ctx_exc.exception.code, 1)

        mock_validate.assert_called_once()
        mock_discover.assert_called_once()
        self.assertEqual(mock_discover.call_args.args[1], "HEAD~1")
        self.assertFalse(mock_lint.call_args.kwargs["recursive"])
        self.assertEqual(
            mock_lint.call_args.kwargs["golangci_lint_kwargs"],
            "-c internal/tools/lint-controls/golangci-diff.yml --new-from-rev=HEAD~1",
        )

    def test_invalid_config_fails_closed_even_when_no_go_modules_changed(self) -> None:
        fake_ctx = MockContext()
        with (
            mock.patch(
                "tasks.linter.validate_golangci_config", side_effect=Exit("invalid config", code=1)
            ) as mock_validate,
            mock.patch("tasks.linter.get_diff_lint_modules", return_value=[]),
        ):
            with self.assertRaises(Exit) as ctx_exc:
                go_diff(fake_ctx, base_rev="HEAD~1", headless_mode=True)
            self.assertEqual(ctx_exc.exception.code, 1)
        mock_validate.assert_called_once()

    def test_missing_config_fails_closed(self) -> None:
        fake_ctx = MockContext()
        with mock.patch("tasks.linter.GO_DIFF_LINT_CONFIG", Path("nonexistent/golangci-diff.yml")):
            with self.assertRaises(Exit) as ctx_exc:
                go_diff(fake_ctx, base_rev="HEAD~1", headless_mode=True)
            self.assertEqual(ctx_exc.exception.code, 1)


if __name__ == "__main__":
    unittest.main(argv=[sys.argv[0]])
