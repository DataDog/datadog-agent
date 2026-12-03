"""Unit tests for tools/ci/bazel_lint.py.

Run: python3 -m unittest discover -s tools/ci/tests -p 'test_bazel_lint.py' -v
"""

from __future__ import annotations

import importlib.util
import io
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

SCRIPT = Path(__file__).resolve().parents[1] / "bazel_lint.py"


def _load_module():
    spec = importlib.util.spec_from_file_location("bazel_lint", SCRIPT)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


bazel_lint = _load_module()


def _write_executable(path: Path, body: str) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(body, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
    return path


class ReportFormattingTests(unittest.TestCase):
    def test_passing_collapsed_before_failing_expanded_and_remediations(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-report-") as tmp:
            tmp_dir = Path(tmp)
            pass_log = tmp_dir / "pass.log"
            pass_log.write_text("all good without trailing newline", encoding="utf-8")
            fail_log = tmp_dir / "fail.log"
            fail_log.write_text("diff --git a/BUILD.bazel b/BUILD.bazel\n+broken\n", encoding="utf-8")

            results = [
                bazel_lint.CheckResult(
                    name="bazel:mod-deps",
                    remediation="bazel mod deps",
                    returncode=1,
                    duration_s=4.2,
                    start_ts=100,
                    end_ts=104,
                    log_path=fail_log,
                ),
                bazel_lint.CheckResult(
                    name="bazel:run-buildifier-test",
                    remediation="bazel run //bazel/buildifier",
                    returncode=0,
                    duration_s=2.5,
                    start_ts=100,
                    end_ts=103,
                    log_path=pass_log,
                ),
            ]

            buf = io.StringIO()
            rc = bazel_lint.emit_report(buf, results, total_wall_s=6.7)
            out = buf.getvalue()

        self.assertEqual(rc, 1)
        pass_start = "\x1b[0Ksection_start:100:bazel_run_buildifier_test[collapsed=true]\r\x1b[0KPASS bazel:run-buildifier-test (2.5s)\n"
        pass_end = "\x1b[0Ksection_end:103:bazel_run_buildifier_test\r\x1b[0K\n"
        fail_start = "\x1b[0Ksection_start:100:bazel_mod_deps\r\x1b[0KFAIL bazel:mod-deps (4.2s) [exit 1]\n"
        fail_end = "\x1b[0Ksection_end:104:bazel_mod_deps\r\x1b[0K\n"

        self.assertIn(pass_start, out)
        # Missing trailing newline in pass_log must be repaired so section_end starts on a new line.
        self.assertIn("all good without trailing newline\n" + pass_end, out)
        self.assertIn(fail_start, out)
        self.assertIn(fail_end, out)
        self.assertNotIn("bazel_mod_deps[collapsed=true]", out)

        # Passing sections appear before failing sections so failures sit at the bottom.
        self.assertLess(out.index(pass_end), out.index(fail_start))
        self.assertIn("1/2 passed, 1 failed (wall-clock: 6.7s)", out)
        self.assertIn("bazel mod deps", out)
        self.assertNotIn("bazel run //bazel/buildifier", out)

    def test_all_passing_returns_zero_and_omits_remediation(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-pass-") as tmp:
            log = Path(tmp) / "ok.log"
            log.write_text("ok\n", encoding="utf-8")
            results = [
                bazel_lint.CheckResult(
                    name="bazel:mod-tidy",
                    remediation="bazel mod tidy",
                    returncode=0,
                    duration_s=1.0,
                    start_ts=200,
                    end_ts=201,
                    log_path=log,
                ),
            ]
            buf = io.StringIO()
            rc = bazel_lint.emit_report(buf, results, total_wall_s=1.0)
            out = buf.getvalue()

        self.assertEqual(rc, 0)
        self.assertIn("1/1 passed, 0 failed", out)
        self.assertNotIn("remediation", out)


class GitDiffAndEnvTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory(prefix="bazel-lint-git-")
        self.addCleanup(self.tmp.cleanup)
        self.repo = Path(self.tmp.name)
        self.git_env = os.environ | {
            "GIT_CONFIG_GLOBAL": os.devnull,
            "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_AUTHOR_NAME": "Test",
            "GIT_AUTHOR_EMAIL": "test@example.invalid",
            "GIT_COMMITTER_NAME": "Test",
            "GIT_COMMITTER_EMAIL": "test@example.invalid",
        }
        self._git("init", "-b", "main")
        (self.repo / "MODULE.bazel").write_text("# module\n", encoding="utf-8")
        (self.repo / "MODULE.bazel.lock").write_text("{}\n", encoding="utf-8")
        (self.repo / "deps").mkdir()
        (self.repo / "deps" / "foo.MODULE.bazel").write_text("# foo\n", encoding="utf-8")
        self._git("add", ".")
        self._git("commit", "-m", "init")

    def _git(self, *args: str) -> None:
        subprocess.run(["git", *args], cwd=self.repo, env=self.git_env, check=True, capture_output=True)

    def test_scoped_diff_ignores_unrelated_dirty_files_and_catches_glob_matches(self) -> None:
        # Dirty MODULE.bazel.lock (owned by mod-deps), then verify mod-tidy's scoped diff still passes.
        (self.repo / "MODULE.bazel.lock").write_text('{"dirty": true}\n', encoding="utf-8")
        log_path = self.repo / "check.log"
        with log_path.open("w", encoding="utf-8") as log_file:
            rc_clean = bazel_lint.run_cmd_and_diff(
                ["true"],
                ["MODULE.bazel", ":(glob)**/*.MODULE.bazel"],
                cwd=str(self.repo),
                env=self.git_env,
                log_file=log_file,
            )
        self.assertEqual(rc_clean, 0)

        # Now modify a nested .MODULE.bazel file and verify the glob catches it.
        (self.repo / "deps" / "foo.MODULE.bazel").write_text("# changed\n", encoding="utf-8")
        with log_path.open("w", encoding="utf-8") as log_file:
            rc_dirty = bazel_lint.run_cmd_and_diff(
                ["true"],
                ["MODULE.bazel", ":(glob)**/*.MODULE.bazel"],
                cwd=str(self.repo),
                env=self.git_env,
                log_file=log_file,
            )
        self.assertNotEqual(rc_dirty, 0)
        self.assertIn("deps/foo.MODULE.bazel", log_path.read_text(encoding="utf-8"))

    def test_command_failure_is_not_masked_by_clean_diff(self) -> None:
        log_path = self.repo / "fail.log"
        with log_path.open("w", encoding="utf-8") as log_file:
            rc = bazel_lint.run_cmd_and_diff(
                ["false"],
                ["MODULE.bazel.lock"],
                cwd=str(self.repo),
                env=self.git_env,
                log_file=log_file,
            )
        self.assertNotEqual(rc, 0)

    def test_detached_env_sets_required_vars_and_clears_conflicts(self) -> None:
        env = bazel_lint.detached_env(
            {
                "PATH": "/usr/bin",
                "TEST_WORKSPACE": "_main",
                "BAZEL_REAL": "/usr/bin/bazel-real",
                "BAZELISK_SKIP_WRAPPER": "true",
                "XDG_CACHE_HOME": "/ci/.cache",
                "GOMODCACHE": "/image/go/pkg/mod",
            },
            workspace="/ws",
            execroot="/exec",
            runfiles_dir="/exec/bin.runfiles",
        )
        self.assertNotIn("TEST_WORKSPACE", env)
        self.assertNotIn("BAZEL_REAL", env)
        self.assertNotIn("BAZELISK_SKIP_WRAPPER", env)
        self.assertEqual(env["BUILD_WORKSPACE_DIRECTORY"], "/ws")
        self.assertEqual(env["BUILD_WORKING_DIRECTORY"], "/ws")
        self.assertEqual(env["BUILD_EXECROOT"], "/exec")
        self.assertEqual(env["RUNFILES_DIR"], "/exec/bin.runfiles")
        self.assertEqual(env["GOTOOLCHAIN"], "local")
        self.assertEqual(env["RULES_PYTHON_ADDITIONAL_INTERPRETER_ARGS"], "-I")
        self.assertEqual(env["GOCACHE"], "/ci/.cache/go-build")
        self.assertEqual(env["GOMODCACHE"], "/ci/.cache/go/mod")


class QueryAndParallelExecutionTests(unittest.TestCase):
    def test_query_missing_manual_tags_outcomes(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-query-") as tmp:
            root = Path(tmp)
            fake_bin = root / "bin"
            fake_bazel = _write_executable(
                fake_bin / "bazel",
                """#!/usr/bin/env bash
echo "INFO: Loading..." >&2
case "$FAKE_MODE" in
  clean) exit 0 ;;
  missing) echo "test/new-e2e/tests/foo/BUILD.bazel:10:1: go_test rule //test/new-e2e/tests/foo:foo_test"; exit 0 ;;
  error) echo "ERROR: query failed" >&2; exit 2 ;;
esac
""",
            )
            self.assertTrue(fake_bazel.exists())
            base_env = os.environ | {"PATH": f"{fake_bin}:{os.environ['PATH']}"}

            for mode, expected_rc, expected_text in [
                ("clean", 0, "INFO: Loading..."),
                ("missing", 1, 'Found missing "manual" tags in e2e test targets:'),
                ("error", 2, "ERROR: query failed"),
            ]:
                log_path = root / f"{mode}.log"
                with log_path.open("w", encoding="utf-8") as log_file:
                    rc = bazel_lint.run_query_missing_manual_tags(
                        workspace=str(root),
                        env=base_env | {"FAKE_MODE": mode},
                        log_file=log_file,
                    )
                self.assertEqual(rc, expected_rc, mode)
                self.assertIn(expected_text, log_path.read_text(encoding="utf-8"))

    def test_run_all_checks_runs_all_to_completion_and_respects_buildifier_barrier(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-e2e-") as tmp:
            root = Path(tmp)
            repo = root / "repo"
            repo.mkdir()
            git_env = os.environ | {
                "GIT_CONFIG_GLOBAL": os.devnull,
                "GIT_CONFIG_NOSYSTEM": "1",
                "GIT_AUTHOR_NAME": "Test",
                "GIT_AUTHOR_EMAIL": "test@example.invalid",
                "GIT_COMMITTER_NAME": "Test",
                "GIT_COMMITTER_EMAIL": "test@example.invalid",
            }
            subprocess.run(["git", "init", "-b", "main"], cwd=repo, env=git_env, check=True, capture_output=True)
            (repo / "MODULE.bazel").write_text("# mod\n", encoding="utf-8")
            (repo / "MODULE.bazel.lock").write_text("{}\n", encoding="utf-8")
            (repo / "test/new-e2e/tests").mkdir(parents=True)
            (repo / "test/new-e2e/tests/test_binaries.bzl").write_text("TEST_BINARIES = {}\n", encoding="utf-8")
            (repo / "bazel/go_tags").mkdir(parents=True)
            (repo / "bazel/go_tags/closure_tags.bzl").write_text("CLOSURE_TAGS = {}\n", encoding="utf-8")
            subprocess.run(["git", "add", "."], cwd=repo, env=git_env, check=True, capture_output=True)
            subprocess.run(["git", "commit", "-m", "init"], cwd=repo, env=git_env, check=True, capture_output=True)

            execroot = root / "execroot"
            marker = root / "buildifier.done"
            events_log = root / "events.log"
            sync_fifo = root / "query_started.fifo"
            os.mkfifo(sync_fifo)

            def make_tool(rel: str, body: str) -> str:
                exe = _write_executable(execroot / rel, body)
                (Path(f"{exe}.runfiles") / "_main").mkdir(parents=True, exist_ok=True)
                return str(exe)

            executables = {
                "//bazel/buildifier:test": make_tool(
                    "bin/buildifier_test",
                    f"""#!/usr/bin/env bash
# Blocks until bazel query runs concurrently, proving both lanes overlap before the barrier.
read -r _ < "{sync_fifo}"
echo "buildifier_finished" >> "{events_log}"
touch "{marker}"
echo "formatting diff found" >&2
exit 1
""",
                ),
                "//:gazelle": make_tool(
                    "bin/gazelle",
                    f"""#!/usr/bin/env bash
echo "gazelle_ran:$*" >> "{events_log}"
exit 0
""",
                ),
                "//:go_mod_tidy_all": make_tool(
                    "bin/go_mod_tidy_all",
                    f"""#!/usr/bin/env bash
echo "go_mod_tidy_ran:$*" >> "{events_log}"
exit 0
""",
                ),
                "//tasks:write_go_tag_manifest": make_tool(
                    "bin/write_go_tag_manifest",
                    f"""#!/usr/bin/env bash
test -f "{marker}" || {{ echo "RACE: write_go_tag_manifest ran before buildifier finished" >&2; exit 99; }}
echo "write_tag_manifest_ran" >> "{events_log}"
exit 0
""",
                ),
            }

            fake_bin = root / "fake_bin"
            _write_executable(
                fake_bin / "dda",
                f"""#!/usr/bin/env bash
test -f "{marker}" || {{ echo "RACE: write-test-binaries-bzl ran before buildifier finished" >&2; exit 99; }}
echo "dda_ran:$*" >> "{events_log}"
exit 0
""",
            )
            _write_executable(
                fake_bin / "bazel",
                f"""#!/usr/bin/env bash
echo "bazel_ran:$1:$2" >> "{events_log}"
if [[ "$1" == "query" ]]; then
  echo "started" > "{sync_fifo}"
  exit 0
fi
if [[ "$1" == "mod" && "$2" == "deps" ]]; then
  echo '{{"stale": true}}' > "{repo}/MODULE.bazel.lock"
  exit 0
fi
if [[ "$1" == "mod" && "$2" == "tidy" ]]; then
  test -f "{marker}" || {{ echo "RACE: mod-tidy ran before buildifier finished" >&2; exit 99; }}
  exit 0
fi
exit 0
""",
            )

            logs_dir = root / "logs"
            logs_dir.mkdir()
            patched_env = git_env | {"PATH": f"{fake_bin}:{os.environ['PATH']}"}
            with mock.patch.dict(os.environ, patched_env, clear=True):
                results = bazel_lint.run_all_checks(str(repo), str(execroot), executables, logs_dir)
                buf = io.StringIO()
                rc = bazel_lint.emit_report(buf, results, total_wall_s=1.0)

            out = buf.getvalue()
            by_name = {r.name: r for r in results}
            self.assertEqual(rc, 1)
            self.assertEqual(len(results), 7)
            # Only buildifier:test and mod-deps failed; dirty MODULE.bazel.lock did not break mod-tidy.
            self.assertEqual(
                {name for name, r in by_name.items() if not r.passed},
                {"bazel:run-buildifier-test", "bazel:mod-deps"},
            )
            # Every check ran to completion despite failures.
            events = events_log.read_text(encoding="utf-8")
            self.assertIn("gazelle_ran:-mode=diff", events)
            self.assertIn("go_mod_tidy_ran:-diff", events)
            self.assertIn("write_tag_manifest_ran", events)
            self.assertIn("dda_ran:inv -- -e new-e2e-tests.write-test-binaries-bzl", events)
            self.assertIn("bazel_ran:mod:deps", events)
            self.assertIn("bazel_ran:mod:tidy", events)
            # Failing sections appear after passing sections and remediation lists both failures only.
            self.assertIn("5/7 passed, 2 failed", out)
            self.assertIn("bazel run //bazel/buildifier", out)
            self.assertIn("bazel mod deps", out)
            self.assertNotIn("bazel mod tidy", out)


if __name__ == "__main__":
    unittest.main()
