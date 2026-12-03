"""Unit tests for tools/ci/bazel_lint.py.

Run: python3 -m unittest discover -s tools/ci/tests -p 'test_bazel_lint.py' -v
"""

from __future__ import annotations

import contextlib
import importlib.util
import io
import json
import os
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import threading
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


def _populate_runfiles_tree(exe: Path, rel: str, repo_name: str = "_main") -> Path:
    """Create a materialized runfiles tree and MANIFEST matching Bazel's --build_runfile_links layout."""
    runfiles = Path(f"{exe}.runfiles")
    link = runfiles / repo_name / rel
    link.parent.mkdir(parents=True, exist_ok=True)
    if not link.exists():
        link.symlink_to(exe)
    (runfiles / "MANIFEST").write_text(f"{repo_name}/{rel} {exe}\n", encoding="utf-8")
    return runfiles / repo_name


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

            # Bounded 5s loopback rendezvous: both buildifier:test and bazel query must
            # connect concurrently; if a regression serializes them, the socket times out
            # cleanly instead of deadlocking the test suite.
            rendezvous = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            rendezvous.bind(("127.0.0.1", 0))
            rendezvous.listen(2)
            rendezvous.settimeout(5.0)
            rendezvous_port = rendezvous.getsockname()[1]

            def _serve_rendezvous() -> None:
                clients: list[socket.socket] = []
                try:
                    for _ in range(2):
                        conn, _ = rendezvous.accept()
                        clients.append(conn)
                    for conn in clients:
                        conn.sendall(b"ok")
                except TimeoutError:
                    for conn in clients:
                        conn.sendall(b"timeout")
                finally:
                    for conn in clients:
                        conn.close()
                    rendezvous.close()

            rendezvous_thread = threading.Thread(target=_serve_rendezvous, daemon=True)
            rendezvous_thread.start()

            rendezvous_client = _write_executable(
                root / "rendezvous_client.py",
                f"""#!{sys.executable}
import socket
import sys

with socket.create_connection(("127.0.0.1", {rendezvous_port}), timeout=5) as sock:
    sock.settimeout(5)
    sys.exit(0 if sock.recv(16) == b"ok" else 98)
""",
            )

            def make_tool(rel: str, body: str) -> str:
                exe = _write_executable(execroot / rel, body)
                _populate_runfiles_tree(exe, rel)
                return str(exe)

            executables = {
                "//bazel/buildifier:test": make_tool(
                    "bin/buildifier_test",
                    f"""#!/usr/bin/env bash
# Blocks (max 5s) until bazel query connects concurrently, proving both lanes overlap.
{rendezvous_client} || {{ echo "TIMEOUT: bazel query did not run concurrently" >&2; exit 98; }}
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
  {rendezvous_client} || {{ echo "TIMEOUT: buildifier did not run concurrently" >&2; exit 98; }}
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
            rendezvous_thread.join(timeout=5.0)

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


class ToolBuildFailureTests(unittest.TestCase):
    def _init_repo(self, repo: Path, git_env: dict[str, str]) -> None:
        repo.mkdir()
        subprocess.run(["git", "init", "-b", "main"], cwd=repo, env=git_env, check=True, capture_output=True)
        (repo / "MODULE.bazel").write_text("# mod\n", encoding="utf-8")
        (repo / "MODULE.bazel.lock").write_text("{}\n", encoding="utf-8")
        (repo / "test/new-e2e/tests").mkdir(parents=True)
        (repo / "test/new-e2e/tests/test_binaries.bzl").write_text("TEST_BINARIES = {}\n", encoding="utf-8")
        (repo / "bazel/go_tags").mkdir(parents=True)
        (repo / "bazel/go_tags/closure_tags.bzl").write_text("CLOSURE_TAGS = {}\n", encoding="utf-8")
        subprocess.run(["git", "add", "."], cwd=repo, env=git_env, check=True, capture_output=True)
        subprocess.run(["git", "commit", "-m", "init"], cwd=repo, env=git_env, check=True, capture_output=True)

    def _run_main_with_build_outcomes(
        self,
        succeeded_targets: list[str],
        *,
        extra_bep_events: list[dict] | None = None,
        stale_targets_on_disk: list[str] | None = None,
    ) -> tuple[int, str, str]:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-buildfail-") as tmp:
            root = Path(tmp)
            repo = root / "repo"
            git_env = os.environ | {
                "GIT_CONFIG_GLOBAL": os.devnull,
                "GIT_CONFIG_NOSYSTEM": "1",
                "GIT_AUTHOR_NAME": "Test",
                "GIT_AUTHOR_EMAIL": "test@example.invalid",
                "GIT_COMMITTER_NAME": "Test",
                "GIT_COMMITTER_EMAIL": "test@example.invalid",
            }
            self._init_repo(repo, git_env)

            execroot = root / "execroot"
            events_log = root / "events.log"
            target_bins = {
                "//bazel/buildifier:test": "bin/buildifier_test",
                "//:gazelle": "bin/gazelle",
                "//:go_mod_tidy_all": "bin/go_mod_tidy_all",
                "//tasks:write_go_tag_manifest": "bin/write_go_tag_manifest",
            }
            on_disk = set(succeeded_targets) | set(stale_targets_on_disk or ())
            for target in on_disk:
                rel = target_bins[target]
                exe = _write_executable(
                    execroot / rel,
                    f'#!/usr/bin/env bash\necho "tool_ran:{target}" >> "{events_log}"\nexit 0\n',
                )
                _populate_runfiles_tree(exe, rel)

            bep_lines = [
                json.dumps({"id": {"targetCompleted": {"label": t}}, "completed": {"success": t in succeeded_targets}})
                for t in target_bins
            ] + [json.dumps(ev) for ev in (extra_bep_events or ())]
            # Return cquery lines for every target present on disk so a stale binary would
            # be resolved if BEP filtering mistakenly accepted it.
            cquery_lines = [f"@@{t}\t{target_bins[t]}" for t in on_disk]

            fake_bin = root / "fake_bin"
            _write_executable(
                fake_bin / "dda",
                f'#!/usr/bin/env bash\necho "dda_ran" >> "{events_log}"\nexit 0\n',
            )
            _write_executable(
                fake_bin / "bazel",
                f"""#!{sys.executable}
import sys
from pathlib import Path

args = sys.argv[1:]
cmd = args[0]
if cmd == "build":
    assert "--keep_going" in args, f"missing --keep_going in {{args}}"
    for a in args:
        if a.startswith("--build_event_json_file="):
            Path(a.split("=", 1)[1]).write_text({(chr(10).join(bep_lines) + chr(10))!r}, encoding="utf-8")
    print("ERROR: broken target //:gazelle", file=sys.stderr)
    sys.exit(1)
if cmd == "info":
    print({str(execroot)!r})
    sys.exit(0)
if cmd == "cquery":
    for line in {cquery_lines!r}:
        print(line)
    sys.exit(0)
with open({str(events_log)!r}, "a", encoding="utf-8") as f:
    print(f"bazel_ran:{{cmd}}:{{args[1] if len(args) > 1 else ''}}", file=f)
sys.exit(0)
""",
            )

            patched_env = git_env | {"PATH": f"{fake_bin}:{os.environ['PATH']}"}
            stdout = io.StringIO()
            old_cwd = os.getcwd()
            try:
                os.chdir(repo)
                with (
                    mock.patch.dict(os.environ, patched_env, clear=True),
                    contextlib.redirect_stdout(stdout),
                ):
                    rc = bazel_lint.main()
            finally:
                os.chdir(old_cwd)
            events = events_log.read_text(encoding="utf-8") if events_log.exists() else ""
            return rc, stdout.getvalue(), events

    def test_partial_tool_build_failure_runs_built_and_independent_checks(self) -> None:
        rc, out, events = self._run_main_with_build_outcomes(
            ["//bazel/buildifier:test", "//:go_mod_tidy_all", "//tasks:write_go_tag_manifest"]
        )
        self.assertEqual(rc, 1)
        # Other built tools and all 4 independent checks still executed.
        self.assertIn("tool_ran://bazel/buildifier:test", events)
        self.assertIn("tool_ran://:go_mod_tidy_all", events)
        self.assertIn("tool_ran://tasks:write_go_tag_manifest", events)
        self.assertIn("dda_ran", events)
        self.assertIn("bazel_ran:mod:deps", events)
        self.assertIn("bazel_ran:mod:tidy", events)
        self.assertIn("bazel_ran:query:", events)
        # Summary and remediation are still emitted, and only bazel:run-gazelle failed.
        self.assertIn("Bazel Lint Summary", out)
        self.assertIn("6/7 passed, 1 failed", out)
        self.assertIn("Blocked: failed to build //:gazelle.", out)
        self.assertEqual(out.count("ERROR: broken target //:gazelle"), 1)
        self.assertIn("bazel run //:gazelle && dda inv go.write-tag-manifest", out)

    def test_aspect_completion_does_not_authorize_stale_binary(self) -> None:
        # Base target //:gazelle fails while an aspect for //:gazelle succeeds and a
        # stale binary already exists in execroot; the runner must treat it as failed.
        rc, out, events = self._run_main_with_build_outcomes(
            ["//bazel/buildifier:test", "//:go_mod_tidy_all", "//tasks:write_go_tag_manifest"],
            extra_bep_events=[
                {
                    "id": {"targetCompleted": {"label": "//:gazelle", "aspect": "//tools:info.bzl%info_aspect"}},
                    "completed": {"success": True},
                }
            ],
            stale_targets_on_disk=["//:gazelle"],
        )
        self.assertEqual(rc, 1)
        self.assertNotIn("tool_ran://:gazelle", events)
        self.assertIn("Blocked: failed to build //:gazelle.", out)
        self.assertIn("6/7 passed, 1 failed", out)

    def test_complete_tool_build_failure_still_runs_independent_checks(self) -> None:
        rc, out, events = self._run_main_with_build_outcomes([])
        self.assertEqual(rc, 1)
        # All 4 independent checks still ran despite 0 tools building.
        self.assertIn("dda_ran", events)
        self.assertIn("bazel_ran:mod:deps", events)
        self.assertIn("bazel_ran:mod:tidy", events)
        self.assertIn("bazel_ran:query:", events)
        self.assertIn("Bazel Lint Summary", out)
        self.assertIn("4/7 passed, 3 failed", out)
        # Build diagnostics appear only once (in bazel_build_tools), not duplicated per blocked check.
        self.assertEqual(out.count("ERROR: broken target //:gazelle"), 1)
        self.assertIn("Blocked: failed to build //bazel/buildifier:test.", out)
        self.assertIn("Blocked: failed to build //:gazelle.", out)
        self.assertIn("Blocked: failed to build //:go_mod_tidy_all.", out)
        self.assertIn("bazel run //bazel/buildifier", out)
        self.assertIn("bazel run //:gazelle && dda inv go.write-tag-manifest", out)
        self.assertIn("bazel run //:go_mod_tidy_all", out)


class LinuxCpuAffinityTests(unittest.TestCase):
    def test_compute_linux_cpu_affinity_rotates_and_parses_limits(self) -> None:
        allowed = [0, 1, 2, 3, 4, 5, 6, 7]
        self.assertEqual(bazel_lint.compute_linux_cpu_affinity("4", allowed, 3, "max 100000\n"), [3, 4, 5, 6])
        # Wrap around from pivot near end.
        self.assertEqual(bazel_lint.compute_linux_cpu_affinity("4", allowed, 6, "max 100000\n"), [6, 7, 0, 1])
        # Millicores round up (1500m -> 2 CPUs).
        self.assertEqual(bazel_lint.compute_linux_cpu_affinity("1500m", allowed, 2, "max\n"), [2, 3])
        # Numeric cgroup quota means kernel already enforces CPU limit; do not pin.
        self.assertIsNone(bazel_lint.compute_linux_cpu_affinity("4", allowed, 0, "400000 100000\n"))
        self.assertIsNone(bazel_lint.compute_linux_cpu_affinity(None, allowed, 0, "max 100000\n"))

    def test_apply_linux_cpu_affinity_env_cgroup_and_platform(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-cpu-") as tmp:
            cgroup = Path(tmp) / "cpu.max"
            cgroup.write_text("max 100000\n", encoding="utf-8")

            applied: list[tuple[int, list[int]]] = []
            selected = bazel_lint.apply_linux_cpu_affinity(
                system="Linux",
                env={"KUBERNETES_CPU_LIMIT": "4"},
                cgroup_path=cgroup,
                get_affinity=lambda _pid: {0, 1, 2, 3, 4, 5},
                set_affinity=lambda pid, cpus: applied.append((pid, list(cpus))),
                get_pivot_cpu=lambda: 4,
            )
            self.assertEqual(selected, [4, 5, 0, 1])
            self.assertEqual(applied, [(0, [4, 5, 0, 1])])

            # Missing cgroup file falls back to "max" (matching tools/bazel).
            applied.clear()
            selected_missing = bazel_lint.apply_linux_cpu_affinity(
                system="Linux",
                env={"KUBERNETES_CPU_LIMIT": "2000m"},
                cgroup_path=Path(tmp) / "nonexistent",
                get_affinity=lambda _pid: {0, 1, 2, 3},
                set_affinity=lambda pid, cpus: applied.append((pid, list(cpus))),
                get_pivot_cpu=lambda: 1,
            )
            self.assertEqual(selected_missing, [1, 2])
            self.assertEqual(applied, [(0, [1, 2])])

            # Active cgroup quota skips pinning.
            cgroup.write_text("400000 100000\n", encoding="utf-8")
            applied.clear()
            self.assertIsNone(
                bazel_lint.apply_linux_cpu_affinity(
                    system="Linux",
                    env={"KUBERNETES_CPU_LIMIT": "4"},
                    cgroup_path=cgroup,
                    get_affinity=lambda _pid: {0, 1, 2, 3},
                    set_affinity=lambda pid, cpus: applied.append((pid, list(cpus))),
                    get_pivot_cpu=lambda: 0,
                )
            )
            self.assertEqual(applied, [])

            # Non-Linux skips pinning.
            cgroup.write_text("max 100000\n", encoding="utf-8")
            self.assertIsNone(
                bazel_lint.apply_linux_cpu_affinity(
                    system="Darwin",
                    env={"KUBERNETES_CPU_LIMIT": "4"},
                    cgroup_path=cgroup,
                    get_affinity=lambda _pid: {0, 1, 2, 3},
                    set_affinity=lambda pid, cpus: applied.append((pid, list(cpus))),
                    get_pivot_cpu=lambda: 0,
                )
            )
            self.assertEqual(applied, [])


class RunfilesCwdResolutionTests(unittest.TestCase):
    def _make_go_shim_launcher(self, path: Path) -> Path:
        """Create a launcher mirroring bazel/rules/go_shim/template.sh relative $OLDPWD resolution."""
        return _write_executable(
            path,
            """#!/usr/bin/env bash
set -euo pipefail
cd "$BUILD_WORKING_DIRECTORY"
GOROOT="$OLDPWD/../ext_go_sdk" PATH="$OLDPWD/../ext_go_sdk/bin:$PATH" exec "$OLDPWD/tools/inner_tool" "$@"
""",
        )

    def test_valid_non_main_runfiles_tree_runs_go_shim_detached(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-runfiles-") as tmp:
            root = Path(tmp)
            workspace = root / "workspace"
            workspace.mkdir()
            execroot = root / "execroot" / "custom_repo"
            exe = self._make_go_shim_launcher(execroot / "bin" / "go_mod_tidy_all.sh")

            runfiles = Path(f"{exe}.runfiles")
            repo_dir = runfiles / "custom_repo"
            # Materialize main repo executable, inner tool, and external Go SDK relative to repo_dir.
            exe_link = repo_dir / "bin" / "go_mod_tidy_all.sh"
            exe_link.parent.mkdir(parents=True)
            exe_link.symlink_to(exe)
            inner_tool = _write_executable(
                repo_dir / "tools" / "inner_tool",
                '#!/usr/bin/env bash\nset -euo pipefail\ngo_out=$(fake_go)\necho "DETACHED:$go_out:$*:$PWD"\n',
            )
            fake_go = _write_executable(
                runfiles / "ext_go_sdk" / "bin" / "fake_go",
                "#!/usr/bin/env bash\necho go1.25\n",
            )
            (runfiles / "MANIFEST").write_text(
                f"custom_repo/bin/go_mod_tidy_all.sh {exe}\n"
                f"custom_repo/tools/inner_tool {inner_tool}\n"
                f"ext_go_sdk/bin/fake_go {fake_go}\n",
                encoding="utf-8",
            )

            resolved = bazel_lint.resolve_runfiles_cwd(str(exe))
            self.assertEqual(resolved, str(repo_dir))

            log_path = root / "tool.log"
            with log_path.open("w", encoding="utf-8") as log_file:
                rc = bazel_lint.run_detached_binary(
                    str(exe),
                    ("-diff",),
                    workspace=str(workspace),
                    execroot=str(execroot),
                    log_file=log_file,
                    target="//:go_mod_tidy_all",
                )
            self.assertEqual(rc, 0)
            output = log_path.read_text(encoding="utf-8").strip()
            self.assertTrue(output.startswith("DETACHED:go1.25:-diff:"), output)
            self.assertEqual(os.path.realpath(output.split(":")[-1]), os.path.realpath(str(workspace)))

    def test_manifest_only_and_empty_or_incomplete_trees_fall_back_to_bazel_run(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-runfiles-fb-") as tmp:
            root = Path(tmp)
            workspace = root / "workspace"
            workspace.mkdir()
            bazel_invocations = root / "bazel_invocations.log"
            fake_bin = root / "fake_bin"
            _write_executable(
                fake_bin / "bazel",
                f"""#!/usr/bin/env bash
echo "BAZEL_FALLBACK:$*" >> "{bazel_invocations}"
exit 0
""",
            )
            patched_env = os.environ | {"PATH": f"{fake_bin}:{os.environ['PATH']}"}

            # Case 1: Manifest-only layout (no .runfiles directory, only .runfiles_manifest).
            execroot_1 = root / "execroot_1" / "_main"
            exe_1 = self._make_go_shim_launcher(execroot_1 / "bin" / "go_mod_tidy_all.sh")
            Path(f"{exe_1}.runfiles_manifest").write_text(
                f"_main/bin/go_mod_tidy_all.sh {exe_1}\n",
                encoding="utf-8",
            )
            self.assertIsNone(bazel_lint.resolve_runfiles_cwd(str(exe_1)))

            # Case 2: Empty .runfiles directory (no repo subtree, no manifest).
            execroot_2 = root / "execroot_2" / "_main"
            exe_2 = self._make_go_shim_launcher(execroot_2 / "bin" / "go_mod_tidy_all.sh")
            Path(f"{exe_2}.runfiles").mkdir(parents=True)
            self.assertIsNone(bazel_lint.resolve_runfiles_cwd(str(exe_2)))

            # Case 3: Non-empty but incomplete repo subtree inside .runfiles with no manifest
            # (launcher link exists, inner_tool is missing — detaching would exit 127).
            execroot_3 = root / "execroot_3" / "_main"
            exe_3 = self._make_go_shim_launcher(execroot_3 / "bin" / "go_mod_tidy_all.sh")
            link_3 = Path(f"{exe_3}.runfiles") / "_main" / "bin" / "go_mod_tidy_all.sh"
            link_3.parent.mkdir(parents=True)
            link_3.symlink_to(exe_3)
            self.assertIsNone(bazel_lint.resolve_runfiles_cwd(str(exe_3)))

            # Case 4: Manifest references external repo that is not materialized in .runfiles.
            execroot_4 = root / "execroot_4" / "custom_repo"
            exe_4 = self._make_go_shim_launcher(execroot_4 / "bin" / "go_mod_tidy_all.sh")
            rf_4 = Path(f"{exe_4}.runfiles")
            link_4 = rf_4 / "custom_repo" / "bin" / "go_mod_tidy_all.sh"
            link_4.parent.mkdir(parents=True)
            link_4.symlink_to(exe_4)
            (rf_4 / "MANIFEST").write_text(
                f"custom_repo/bin/go_mod_tidy_all.sh {exe_4}\next_go_sdk/bin/fake_go /nonexistent/fake_go\n",
                encoding="utf-8",
            )
            self.assertIsNone(bazel_lint.resolve_runfiles_cwd(str(exe_4)))

            # Case 5: Partially populated tree where launcher and first entry of every repo
            # ARE materialized, but a second required entry (inner_tool) in MANIFEST is missing.
            execroot_5 = root / "execroot_5" / "custom_repo"
            exe_5 = self._make_go_shim_launcher(execroot_5 / "bin" / "go_mod_tidy_all.sh")
            rf_5 = Path(f"{exe_5}.runfiles")
            link_5 = rf_5 / "custom_repo" / "bin" / "go_mod_tidy_all.sh"
            link_5.parent.mkdir(parents=True)
            link_5.symlink_to(exe_5)
            fake_go_5 = _write_executable(
                rf_5 / "ext_go_sdk" / "bin" / "fake_go",
                "#!/usr/bin/env bash\necho go1.25\n",
            )
            missing_inner_tool = execroot_5 / "tools" / "inner_tool"
            (rf_5 / "MANIFEST").write_text(
                f"custom_repo/bin/go_mod_tidy_all.sh {exe_5}\n"
                f"ext_go_sdk/bin/fake_go {fake_go_5}\n"
                f"custom_repo/tools/inner_tool {missing_inner_tool}\n",
                encoding="utf-8",
            )
            self.assertIsNone(bazel_lint.resolve_runfiles_cwd(str(exe_5)))

            # Every broken layout must fall back to bazel run instead of detaching and failing exit 127.
            with mock.patch.dict(os.environ, patched_env, clear=True):
                for idx, (exe, execroot) in enumerate(
                    (
                        (exe_1, execroot_1),
                        (exe_2, execroot_2),
                        (exe_3, execroot_3),
                        (exe_4, execroot_4),
                        (exe_5, execroot_5),
                    ),
                    start=1,
                ):
                    log_path = root / f"case_{idx}.log"
                    with log_path.open("w", encoding="utf-8") as log_file:
                        rc = bazel_lint.run_detached_binary(
                            str(exe),
                            ("-diff",),
                            workspace=str(workspace),
                            execroot=str(execroot),
                            log_file=log_file,
                            target="//:go_mod_tidy_all",
                        )
                    self.assertEqual(rc, 0, f"case {idx} failed: {log_path.read_text(encoding='utf-8')}")
                    self.assertIn("falling back to bazel run //:go_mod_tidy_all", log_path.read_text(encoding="utf-8"))

            invocations = bazel_invocations.read_text(encoding="utf-8").splitlines()
            self.assertEqual(invocations, ["BAZEL_FALLBACK:run //:go_mod_tidy_all -- -diff"] * 5)

    def test_run_all_checks_falls_back_to_serialized_bazel_run_without_deadlock(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-all-fb-") as tmp:
            root = Path(tmp)
            repo = root / "repo"
            git_env = os.environ | {
                "GIT_CONFIG_GLOBAL": os.devnull,
                "GIT_CONFIG_NOSYSTEM": "1",
                "GIT_AUTHOR_NAME": "Test",
                "GIT_AUTHOR_EMAIL": "test@example.invalid",
                "GIT_COMMITTER_NAME": "Test",
                "GIT_COMMITTER_EMAIL": "test@example.invalid",
            }
            repo.mkdir()
            subprocess.run(["git", "init", "-b", "main"], cwd=repo, env=git_env, check=True, capture_output=True)
            (repo / "MODULE.bazel").write_text("# mod\n", encoding="utf-8")
            (repo / "MODULE.bazel.lock").write_text("{}\n", encoding="utf-8")
            (repo / "test/new-e2e/tests").mkdir(parents=True)
            (repo / "test/new-e2e/tests/test_binaries.bzl").write_text("TEST_BINARIES = {}\n", encoding="utf-8")
            (repo / "bazel/go_tags").mkdir(parents=True)
            (repo / "bazel/go_tags/closure_tags.bzl").write_text("CLOSURE_TAGS = {}\n", encoding="utf-8")
            subprocess.run(["git", "add", "."], cwd=repo, env=git_env, check=True, capture_output=True)
            subprocess.run(["git", "commit", "-m", "init"], cwd=repo, env=git_env, check=True, capture_output=True)

            execroot = root / "execroot" / "_main"
            # All 4 binaries have empty .runfiles directories and would exit 127 if detached.
            executables = {}
            for target, rel in (
                ("//bazel/buildifier:test", "bin/buildifier_test"),
                ("//:gazelle", "bin/gazelle"),
                ("//:go_mod_tidy_all", "bin/go_mod_tidy_all.sh"),
                ("//tasks:write_go_tag_manifest", "bin/write_go_tag_manifest"),
            ):
                exe = self._make_go_shim_launcher(execroot / rel)
                Path(f"{exe}.runfiles").mkdir(parents=True)
                executables[target] = str(exe)

            bazel_log = root / "bazel.log"
            buildifier_marker = root / "buildifier.done"
            fake_bin = root / "fake_bin"
            _write_executable(
                fake_bin / "dda",
                f"""#!/usr/bin/env bash
if [[ ! -f "{buildifier_marker}" ]]; then
  echo "ERROR: dda ran before buildifier fallback finished" >&2
  exit 99
fi
exit 0
""",
            )
            _write_executable(
                fake_bin / "bazel",
                f"""#!/usr/bin/env bash
echo "$*" >> "{bazel_log}"
if [[ "$1" == "run" && "$2" == "//bazel/buildifier:test" ]]; then
  touch "{buildifier_marker}"
fi
exit 0
""",
            )

            patched_env = git_env | {"PATH": f"{fake_bin}:{os.environ['PATH']}"}
            logs_dir = root / "logs"
            logs_dir.mkdir()
            with mock.patch.dict(os.environ, patched_env, clear=True):
                results = bazel_lint.run_all_checks(str(repo), str(execroot), executables, logs_dir)

            self.assertEqual([r.name for r in results], list(bazel_lint.CHECK_ORDER))
            self.assertTrue(all(r.passed for r in results), [(r.name, r.returncode) for r in results])
            invocations = bazel_log.read_text(encoding="utf-8").splitlines()
            self.assertIn("run //bazel/buildifier:test", invocations)
            self.assertIn("run //:gazelle -- -mode=diff", invocations)
            self.assertIn("run //:go_mod_tidy_all -- -diff", invocations)
            self.assertIn("run //tasks:write_go_tag_manifest", invocations)


def _discover_prebuilt_buildifier(repo_root: Path) -> tuple[str, str] | None:
    """Locate a prebuilt //bazel/buildifier:test binary and its verified runfiles tree without invoking Bazel."""
    bin_dir = repo_root / "bazel-bin" / "bazel" / "buildifier"
    for name in ("test.bash", "test", "test.exe"):
        candidate = bin_dir / name
        if not candidate.is_file():
            continue
        real_exe = Path(os.path.realpath(candidate))
        if not real_exe.is_file() or bazel_lint.resolve_runfiles_cwd(str(real_exe)) is None:
            continue
        if "bazel-out" in real_exe.parts:
            idx = real_exe.parts.index("bazel-out")
            return str(Path(*real_exe.parts[:idx])), str(Path(*real_exe.parts[idx:]))
        return str(real_exe.parent), str(real_exe)
    return None


def _resolve_buildifier_for_integration(repo_root: Path) -> tuple[str, str]:
    """Return (execroot, buildifier_rel_or_abs_path) offline when prebuilt, or build only on explicit opt-in."""
    prebuilt = _discover_prebuilt_buildifier(repo_root)
    if prebuilt is not None:
        return prebuilt

    if os.environ.get("BAZEL_LINT_TEST_BUILD_BUILDIFIER") != "1":
        raise unittest.SkipTest(
            "Prebuilt //bazel/buildifier:test not found; set BAZEL_LINT_TEST_BUILD_BUILDIFIER=1 to build it"
        )
    if shutil.which("bazel") is None:
        raise unittest.SkipTest("bazel is not installed on PATH")
    if not (repo_root / "bazel" / "buildifier" / "BUILD.bazel").is_file():
        raise unittest.SkipTest("repository root with //bazel/buildifier:test not found")

    build_timeout_s = 120
    build = subprocess.run(
        ["bazel", "build", "--build_runfile_links", "//bazel/buildifier:test"],
        cwd=repo_root,
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        timeout=build_timeout_s,
        check=False,
    )
    if build.returncode != 0:
        raise AssertionError(
            f"Failed to build real //bazel/buildifier:test (rc={build.returncode}):\n{build.stdout}\n{build.stderr}"
        )

    info = subprocess.run(
        ["bazel", "info", "execution_root"],
        cwd=repo_root,
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        timeout=build_timeout_s,
        check=True,
    )
    real_execroot = info.stdout.strip()

    cquery = subprocess.run(
        [
            "bazel",
            "cquery",
            "//bazel/buildifier:test",
            "--output=starlark",
            "--starlark:expr=target.files_to_run.executable.path",
        ],
        cwd=repo_root,
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        timeout=build_timeout_s,
        check=True,
    )
    rel_lines = [line.strip() for line in cquery.stdout.splitlines() if line.strip()]
    if not rel_lines:
        raise AssertionError(f"cquery returned no executable path for //bazel/buildifier:test: {cquery.stderr}")
    return real_execroot, rel_lines[-1]


class RealBuildifierDiscoveryTests(unittest.TestCase):
    def test_unbuilt_checkout_skips_offline_without_invoking_bazel(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-unbuilt-") as tmp:
            empty_repo = Path(tmp)
            env_without_opt_in = {k: v for k, v in os.environ.items() if k != "BAZEL_LINT_TEST_BUILD_BUILDIFIER"}
            with (
                mock.patch.dict(os.environ, env_without_opt_in, clear=True),
                mock.patch.object(subprocess, "run", side_effect=AssertionError("must not invoke subprocess/bazel")),
                self.assertRaises(unittest.SkipTest) as ctx,
            ):
                _resolve_buildifier_for_integration(empty_repo)
            self.assertIn("BAZEL_LINT_TEST_BUILD_BUILDIFIER=1", str(ctx.exception))


class RealBuildifierIntegrationTests(unittest.TestCase):
    """End-to-end integration test executing tools/ci/bazel_lint.py with the real Buildifier binary."""

    repo_root: Path
    real_execroot: str
    real_buildifier_rel: str

    @classmethod
    def setUpClass(cls) -> None:
        cls.repo_root = Path(__file__).resolve().parents[3]
        cls.real_execroot, cls.real_buildifier_rel = _resolve_buildifier_for_integration(cls.repo_root)

    def test_entrypoint_catches_misformatted_build_bazel_with_real_buildifier(self) -> None:
        real_exe = os.path.join(self.real_execroot, self.real_buildifier_rel)
        self.assertTrue(os.path.exists(real_exe), f"missing built executable: {real_exe}")
        self.assertIsNotNone(
            bazel_lint.resolve_runfiles_cwd(real_exe),
            f"real //bazel/buildifier:test lacks a verified runfiles tree: {real_exe}",
        )

        with tempfile.TemporaryDirectory(prefix="bazel-lint-real-buildifier-") as tmp:
            root = Path(tmp)
            fixture_ws = root / "fixture_workspace"
            git_env = os.environ | {
                "GIT_CONFIG_GLOBAL": os.devnull,
                "GIT_CONFIG_NOSYSTEM": "1",
                "GIT_AUTHOR_NAME": "Test",
                "GIT_AUTHOR_EMAIL": "test@example.invalid",
                "GIT_COMMITTER_NAME": "Test",
                "GIT_COMMITTER_EMAIL": "test@example.invalid",
            }
            fixture_ws.mkdir()
            subprocess.run(["git", "init", "-b", "main"], cwd=fixture_ws, env=git_env, check=True, capture_output=True)
            (fixture_ws / "MODULE.bazel").write_text('module(name = "fixture")\n', encoding="utf-8")
            (fixture_ws / "MODULE.bazel.lock").write_text("{}\n", encoding="utf-8")
            (fixture_ws / "test/new-e2e/tests").mkdir(parents=True)
            (fixture_ws / "test/new-e2e/tests/test_binaries.bzl").write_text(
                '"""Fixture test binaries."""\n\nTEST_BINARIES = {}\n',
                encoding="utf-8",
            )
            (fixture_ws / "bazel/go_tags").mkdir(parents=True)
            (fixture_ws / "bazel/go_tags/closure_tags.bzl").write_text(
                '"""Fixture closure tags."""\n\nCLOSURE_TAGS = {}\n',
                encoding="utf-8",
            )
            # Deliberately misformatted BUILD.bazel (single-line, missing spaces, unsorted srcs).
            (fixture_ws / "BUILD.bazel").write_text(
                'filegroup(name="misformatted",srcs=["b.txt","a.txt"])\n',
                encoding="utf-8",
            )
            subprocess.run(["git", "add", "."], cwd=fixture_ws, env=git_env, check=True, capture_output=True)
            subprocess.run(
                ["git", "commit", "-m", "init"], cwd=fixture_ws, env=git_env, check=True, capture_output=True
            )

            # Lightweight passing stubs for the non-Buildifier tools so only real Buildifier
            # inspects the fixture workspace while exercising the real bazel_lint.py entry point.
            stub_dir = root / "stubs"
            stub_bins: dict[str, str] = {}
            for target, rel in (
                ("//:gazelle", "bin/gazelle"),
                ("//:go_mod_tidy_all", "bin/go_mod_tidy_all"),
                ("//tasks:write_go_tag_manifest", "bin/write_go_tag_manifest"),
            ):
                stub_exe = _write_executable(stub_dir / rel, "#!/usr/bin/env bash\nexit 0\n")
                _populate_runfiles_tree(stub_exe, rel)
                stub_bins[target] = str(stub_exe)

            bep_lines = [
                json.dumps({"id": {"targetCompleted": {"label": t}}, "completed": {"success": True}})
                for t in bazel_lint.TOOL_TARGETS
            ]
            cquery_lines = [
                f"@@//bazel/buildifier:test\t{self.real_buildifier_rel}",
                *(f"@@{t}\t{p}" for t, p in stub_bins.items()),
            ]
            fake_bin = root / "fake_bin"
            _write_executable(fake_bin / "dda", "#!/usr/bin/env bash\nexit 0\n")
            _write_executable(
                fake_bin / "bazel",
                f"""#!{sys.executable}
import sys
from pathlib import Path

args = sys.argv[1:]
cmd = args[0] if args else ""
if cmd == "build":
    for a in args:
        if a.startswith("--build_event_json_file="):
            Path(a.split("=", 1)[1]).write_text({(chr(10).join(bep_lines) + chr(10))!r}, encoding="utf-8")
    sys.exit(0)
if cmd == "info":
    print({self.real_execroot!r})
    sys.exit(0)
if cmd == "cquery":
    for line in {cquery_lines!r}:
        print(line)
    sys.exit(0)
if cmd == "run":
    print(f"ERROR: unexpected bazel run fallback: {{args}}", file=sys.stderr)
    sys.exit(97)
sys.exit(0)
""",
            )

            patched_env = git_env | {"PATH": f"{fake_bin}:{os.environ['PATH']}"}

            # Negative control: misformatted BUILD.bazel must fail via real detached Buildifier.
            fail_proc = subprocess.run(
                [sys.executable, str(SCRIPT)],
                cwd=fixture_ws,
                env=patched_env,
                capture_output=True,
                text=True,
                encoding="utf-8",
                errors="replace",
                check=False,
            )
            self.assertNotEqual(
                fail_proc.returncode,
                0,
                f"Expected nonzero exit for misformatted BUILD.bazel:\n{fail_proc.stdout}\n{fail_proc.stderr}",
            )
            self.assertNotIn("falling back to bazel run", fail_proc.stdout)
            self.assertIn(":bazel_run_buildifier_test\n", fail_proc.stdout)
            self.assertNotIn(":bazel_run_buildifier_test[collapsed=true]", fail_proc.stdout)
            self.assertIn("FAIL bazel:run-buildifier-test", fail_proc.stdout)
            self.assertIn("./BUILD.bazel", fail_proc.stdout)
            self.assertIn('name = "misformatted"', fail_proc.stdout)
            self.assertIn("bazel run //bazel/buildifier", fail_proc.stdout)

            # Positive control: fixing BUILD.bazel formatting makes the same entry point pass.
            (fixture_ws / "BUILD.bazel").write_text(
                'filegroup(\n    name = "misformatted",\n    srcs = [\n        "a.txt",\n        "b.txt",\n    ],\n)\n',
                encoding="utf-8",
            )
            pass_proc = subprocess.run(
                [sys.executable, str(SCRIPT)],
                cwd=fixture_ws,
                env=patched_env,
                capture_output=True,
                text=True,
                encoding="utf-8",
                errors="replace",
                check=False,
            )
            self.assertEqual(
                pass_proc.returncode,
                0,
                f"Expected exit 0 for properly formatted BUILD.bazel:\n{pass_proc.stdout}\n{pass_proc.stderr}",
            )
            self.assertNotIn("falling back to bazel run", pass_proc.stdout)
            self.assertIn("bazel_run_buildifier_test[collapsed=true]", pass_proc.stdout)
            self.assertIn("7/7 passed, 0 failed", pass_proc.stdout)


if __name__ == "__main__":
    unittest.main()
