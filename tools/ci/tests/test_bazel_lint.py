"""Unit tests for tools/ci/bazel_lint.py.

Run: python3 -m unittest discover -s tools/ci/tests -p 'test_bazel_lint.py' -v
"""

from __future__ import annotations

import contextlib
import importlib.util
import io
import json
import os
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
                (Path(f"{exe}.runfiles") / "_main").mkdir(parents=True, exist_ok=True)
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
                (Path(f"{exe}.runfiles") / "_main").mkdir(parents=True, exist_ok=True)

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
    def test_resolves_non_main_repo_dir_from_manifest_and_runs_detached_binary(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-runfiles-") as tmp:
            root = Path(tmp)
            workspace = root / "workspace"
            workspace.mkdir()
            execroot = root / "execroot" / "custom_repo"
            exe = _write_executable(
                execroot / "bin" / "fake_linter",
                "#!/usr/bin/env bash\npwd\nexit 0\n",
            )
            runfiles = Path(f"{exe}.runfiles")
            repo_dir = runfiles / "custom_repo"
            repo_dir.mkdir(parents=True)
            (runfiles / "MANIFEST").write_text(
                f"custom_repo/bin/fake_linter {exe}\n",
                encoding="utf-8",
            )

            resolved = bazel_lint.resolve_runfiles_cwd(str(exe), str(execroot), str(workspace))
            self.assertEqual(resolved, str(repo_dir))

            log_path = root / "tool.log"
            with log_path.open("w", encoding="utf-8") as log_file:
                rc = bazel_lint.run_detached_binary(
                    str(exe),
                    (),
                    workspace=str(workspace),
                    execroot=str(execroot),
                    log_file=log_file,
                )
            self.assertEqual(rc, 0)
            self.assertEqual(
                os.path.realpath(log_path.read_text(encoding="utf-8").strip()),
                os.path.realpath(str(repo_dir)),
            )

    def test_resolves_from_sibling_runfiles_manifest_and_fallbacks(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-runfiles-fb-") as tmp:
            root = Path(tmp)
            workspace = root / "workspace"
            workspace.mkdir()

            # 1. Sibling <exe>.runfiles_manifest when <exe>.runfiles/MANIFEST is absent.
            execroot_a = root / "execroot_a" / "different_name"
            exe_a = _write_executable(execroot_a / "bin" / "tool_a", "#!/usr/bin/env bash\nexit 0\n")
            repo_a = Path(f"{exe_a}.runfiles") / "manifest_repo"
            repo_a.mkdir(parents=True)
            Path(f"{exe_a}.runfiles_manifest").write_text(
                f"manifest_repo/bin/tool_a {exe_a}\n",
                encoding="utf-8",
            )
            self.assertEqual(
                bazel_lint.resolve_runfiles_cwd(str(exe_a), str(execroot_a), str(workspace)),
                str(repo_a),
            )

            # 2. Execroot basename fallback when no manifest exists.
            execroot_b = root / "execroot_b" / "dd_agent_repo"
            exe_b = _write_executable(execroot_b / "bin" / "tool_b", "#!/usr/bin/env bash\nexit 0\n")
            repo_b = Path(f"{exe_b}.runfiles") / "dd_agent_repo"
            repo_b.mkdir(parents=True)
            self.assertEqual(
                bazel_lint.resolve_runfiles_cwd(str(exe_b), str(execroot_b), str(workspace)),
                str(repo_b),
            )

            # 3. Fallback to runfiles_dir (and workspace when runfiles_dir is absent) never fails cwd.
            execroot_c = root / "execroot_c" / "other"
            exe_c = _write_executable(execroot_c / "bin" / "tool_c", "#!/usr/bin/env bash\nexit 0\n")
            rf_c = Path(f"{exe_c}.runfiles")
            rf_c.mkdir(parents=True)
            self.assertEqual(
                bazel_lint.resolve_runfiles_cwd(str(exe_c), str(execroot_c), str(workspace)),
                str(rf_c),
            )
            rf_c.rmdir()
            self.assertEqual(
                bazel_lint.resolve_runfiles_cwd(str(exe_c), str(execroot_c), str(workspace)),
                str(workspace),
            )


if __name__ == "__main__":
    unittest.main()
