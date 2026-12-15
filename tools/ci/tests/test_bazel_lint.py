"""Unit tests for tools/ci/bazel_lint.py."""

from __future__ import annotations

import contextlib
import importlib.util
import io
import os
import shlex
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import threading
import unittest
from collections.abc import Sequence
from pathlib import Path
from unittest import mock

SCRIPT = Path(__file__).resolve().parents[1] / "bazel_lint.py"
_SPEC = importlib.util.spec_from_file_location("bazel_lint", SCRIPT)
assert _SPEC is not None and _SPEC.loader is not None
bazel_lint = importlib.util.module_from_spec(_SPEC)
sys.modules["bazel_lint"] = bazel_lint
_SPEC.loader.exec_module(bazel_lint)


def _write_executable(path: Path, body: str) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(body, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
    return path


def _init_git_repo(repo: Path) -> dict[str, str]:
    git_env = os.environ | {
        "GIT_CONFIG_GLOBAL": os.devnull,
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_AUTHOR_NAME": "Test",
        "GIT_AUTHOR_EMAIL": "test@example.invalid",
        "GIT_COMMITTER_NAME": "Test",
        "GIT_COMMITTER_EMAIL": "test@example.invalid",
    }
    repo.mkdir(parents=True, exist_ok=True)
    subprocess.run(["git", "init", "-b", "main"], cwd=repo, env=git_env, check=True, capture_output=True)
    (repo / "MODULE.bazel").write_text("# mod\n", encoding="utf-8")
    (repo / "MODULE.bazel.lock").write_text("{}\n", encoding="utf-8")
    (repo / "bazel/go_tags").mkdir(parents=True, exist_ok=True)
    (repo / "bazel/go_tags/closure_tags.bzl").write_text("CLOSURE_TAGS = {}\n", encoding="utf-8")
    (repo / "pkg/sub").mkdir(parents=True, exist_ok=True)
    (repo / "pkg/sub/deps.MODULE.bazel").write_text("# sub\n", encoding="utf-8")
    (repo / "tracked_unrelated.txt").write_text("initial\n", encoding="utf-8")
    subprocess.run(["git", "add", "."], cwd=repo, env=git_env, check=True, capture_output=True)
    subprocess.run(["git", "commit", "-m", "init"], cwd=repo, env=git_env, check=True, capture_output=True)
    return git_env


class ChecksRegistryTests(unittest.TestCase):
    def test_single_ordered_checks_dict_defines_all_checks(self) -> None:
        self.assertEqual(
            list(bazel_lint.CHECKS),
            [
                "bazel:mod-deps",
                "bazel:mod-tidy",
                "bazel:query-missing-manual-tags",
                "bazel:query-missing-kmt-tests",
                "bazel:run-buildifier-test",
                "bazel:run-gazelle",
                "bazel:run-go-mod-tidy",
            ],
        )
        self.assertEqual([check.name for check in bazel_lint.CHECK_DEFS], list(bazel_lint.CHECKS))
        self.assertFalse(hasattr(bazel_lint, "CHECK_ORDER"))
        self.assertFalse(hasattr(bazel_lint, "REMEDIATIONS"))
        self.assertFalse(hasattr(bazel_lint, "SCOPED_DIFF_PATHS"))
        for name, check in bazel_lint.CHECKS.items():
            self.assertEqual(check.name, name)
            self.assertTrue(callable(check.run), name)
            self.assertTrue(check.remediation.strip(), name)
        self.assertEqual(bazel_lint.CHECKS["bazel:mod-deps"].scoped_diff_paths, ("MODULE.bazel.lock",))
        self.assertEqual(
            bazel_lint.CHECKS["bazel:mod-tidy"].scoped_diff_paths,
            ("MODULE.bazel", ":(glob)**/*.MODULE.bazel"),
        )
        self.assertEqual(
            bazel_lint.CHECKS["bazel:run-gazelle"].scoped_diff_paths,
            ("bazel/go_tags/closure_tags.bzl",),
        )


class ReportFormattingTests(unittest.TestCase):
    def test_passing_collapsed_before_failing_expanded_and_remediations(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_dir = Path(tmp)
            pass_log = tmp_dir / "pass.log"
            fail_log = tmp_dir / "fail.log"
            pass_log.write_text("all clean\n", encoding="utf-8")
            fail_log.write_text("diff --git a/MODULE.bazel.lock b/MODULE.bazel.lock", encoding="utf-8")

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
            rc = bazel_lint.emit_report(buf, results, total_wall_s=5.0)
            out = buf.getvalue()

        self.assertEqual(rc, 1)
        pass_start = "\x1b[0Ksection_start:100:bazel_run_buildifier_test[collapsed=true]\r\x1b[0KPASS bazel:run-buildifier-test (2.5s)\n"
        fail_start = "\x1b[0Ksection_start:100:bazel_mod_deps\r\x1b[0KFAIL bazel:mod-deps (4.2s) [exit 1]\n"
        self.assertIn(pass_start, out)
        self.assertIn(fail_start, out)
        self.assertLess(out.index(pass_start), out.index(fail_start))
        self.assertIn("diff --git a/MODULE.bazel.lock b/MODULE.bazel.lock\n\x1b[0Ksection_end:104:bazel_mod_deps", out)
        self.assertIn("1/2 passed, 1 failed (wall-clock: 5.0s)", out)
        self.assertIn("  - bazel:mod-deps:\n      bazel mod deps\n", out)
        self.assertNotIn("bazel run //bazel/buildifier", out)

    def test_all_passing_returns_zero_and_omits_remediation(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            log = Path(tmp) / "ok.log"
            log.write_text("", encoding="utf-8")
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
            rc = bazel_lint.emit_report(buf, results, total_wall_s=1.2)
            out = buf.getvalue()

        self.assertEqual(rc, 0)
        self.assertIn("1/1 passed, 0 failed (wall-clock: 1.2s)", out)
        self.assertNotIn("remediation", out)


class GitDiffAndEnvTests(unittest.TestCase):
    def test_configure_go_cache_env_mirrors_tools_bazel(self) -> None:
        env: dict[str, str] = {"XDG_CACHE_HOME": "/tmp/ci-cache"}
        bazel_lint.configure_go_cache_env(env)
        self.assertEqual(env["GOCACHE"], "/tmp/ci-cache/go-build")
        self.assertEqual(env["GOMODCACHE"], "/tmp/ci-cache/go/mod")

        # Matches tools/bazel: non-empty XDG_CACHE_HOME overwrites empty and inherited Go cache vars.
        env2: dict[str, str] = {
            "XDG_CACHE_HOME": "/ci/.cache",
            "GOCACHE": "",
            "GOMODCACHE": "/image/gomod",
        }
        bazel_lint.configure_go_cache_env(env2)
        self.assertEqual(env2["GOCACHE"], "/ci/.cache/go-build")
        self.assertEqual(env2["GOMODCACHE"], "/ci/.cache/go/mod")

        # Without XDG_CACHE_HOME, existing values are left untouched.
        env3: dict[str, str] = {"GOCACHE": "/custom/go-build"}
        bazel_lint.configure_go_cache_env(env3)
        self.assertEqual(env3, {"GOCACHE": "/custom/go-build"})

    def test_to_exclude_pathspec_handles_plain_and_glob_magic(self) -> None:
        self.assertEqual(bazel_lint._to_exclude_pathspec("MODULE.bazel.lock"), ":(exclude)MODULE.bazel.lock")
        self.assertEqual(
            bazel_lint._to_exclude_pathspec(":(glob)**/*.MODULE.bazel"),
            ":(exclude,glob)**/*.MODULE.bazel",
        )

    def test_scoped_diff_ignores_unrelated_dirty_files_and_catches_glob_matches(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            _init_git_repo(repo)
            (repo / "MODULE.bazel.lock").write_text('{"dirty": true}\n', encoding="utf-8")

            log_path = repo / ".clean.log"
            with log_path.open("w", encoding="utf-8") as log:
                rc_clean = bazel_lint.run_cmd_and_diff(
                    ["true"],
                    ["MODULE.bazel", ":(glob)**/*.MODULE.bazel"],
                    cwd=str(repo),
                    env=None,
                    log_file=log,
                )
            self.assertEqual(rc_clean, 0)

            (repo / "pkg/sub/deps.MODULE.bazel").write_text("# changed\n", encoding="utf-8")
            log2_path = repo / ".dirty.log"
            with log2_path.open("w", encoding="utf-8") as log2:
                rc_dirty = bazel_lint.run_cmd_and_diff(
                    ["true"],
                    ["MODULE.bazel", ":(glob)**/*.MODULE.bazel"],
                    cwd=str(repo),
                    env=None,
                    log_file=log2,
                )
            self.assertNotEqual(rc_dirty, 0)
            self.assertIn("pkg/sub/deps.MODULE.bazel", log2_path.read_text(encoding="utf-8"))

    def test_command_failure_is_not_masked_by_clean_diff(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp)
            _init_git_repo(repo)
            log_path = repo / ".fail.log"
            with log_path.open("w", encoding="utf-8") as log:
                rc = bazel_lint.run_cmd_and_diff(
                    ["false"],
                    ["MODULE.bazel"],
                    cwd=str(repo),
                    env=None,
                    log_file=log,
                )
            self.assertNotEqual(rc, 0)


class UnscopedGitDiffGuardTests(unittest.TestCase):
    def test_unexpected_tracked_file_edit_fails_runner_even_when_all_scoped_diffs_pass(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            repo = root / "repo"
            _init_git_repo(repo)

            launchers = {
                spec.target: _write_executable(root / "scripts" / spec.script_name, "#!/usr/bin/env bash\nexit 0\n")
                for spec in bazel_lint.TOOL_SPECS
            }
            fake_bin = root / "bin"
            _write_executable(
                fake_bin / "bazel",
                f"""#!/usr/bin/env bash
if [ "$1" = "query" ] && [ "$3" = "--output=package" ]; then
  echo "pkg/ebpf"
  exit 0
fi
if [ "$1" = "mod" ] && [ "$2" = "deps" ]; then
  echo "unexpected modification" >> {shlex.quote(str(repo / "tracked_unrelated.txt"))}
  exit 0
fi
exit 0
""",
            )

            logs_dir = root / "logs"
            logs_dir.mkdir()
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                results = bazel_lint.run_all_checks(str(repo), launchers, logs_dir)

            by_name = {r.name: r for r in results}
            for check_name in bazel_lint.CHECKS:
                self.assertTrue(by_name[check_name].passed, f"{check_name} should pass its scoped check")
            self.assertIn("git:diff-clean", by_name)
            self.assertFalse(by_name["git:diff-clean"].passed)
            diff_output = by_name["git:diff-clean"].log_path.read_text(encoding="utf-8")
            self.assertIn("tracked_unrelated.txt", diff_output)
            self.assertIn("unexpected modification", diff_output)

            report_buf = io.StringIO()
            report_rc = bazel_lint.emit_report(report_buf, results, total_wall_s=1.0)
            self.assertEqual(report_rc, 1)
            self.assertIn("FAIL git:diff-clean", report_buf.getvalue())

    def test_already_reported_scoped_glob_diff_is_not_duplicated_but_extra_file_is_caught(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            repo = root / "repo"
            _init_git_repo(repo)

            (repo / "pkg/sub/deps.MODULE.bazel").write_text("# mod-tidy dirty\n", encoding="utf-8")
            dummy_log = root / "dummy.log"
            dummy_log.write_text("", encoding="utf-8")
            failed_mod_tidy = [
                bazel_lint.CheckResult(
                    name="bazel:mod-tidy",
                    remediation="bazel mod tidy",
                    returncode=1,
                    duration_s=1.0,
                    start_ts=1,
                    end_ts=2,
                    log_path=dummy_log,
                    scoped_diff_reported=True,
                ),
            ]
            self.assertIsNone(bazel_lint.check_unscoped_git_diff(str(repo), root, failed_mod_tidy))

            (repo / "tracked_unrelated.txt").write_text("unexpected\n", encoding="utf-8")
            guard_result = bazel_lint.check_unscoped_git_diff(str(repo), root, failed_mod_tidy)
            self.assertIsNotNone(guard_result)
            assert guard_result is not None
            self.assertFalse(guard_result.passed)
            guard_log = guard_result.log_path.read_text(encoding="utf-8")
            self.assertIn("tracked_unrelated.txt", guard_log)
            self.assertNotIn("pkg/sub/deps.MODULE.bazel", guard_log)

    def test_failed_generator_that_modified_owned_file_before_diff_is_still_caught(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            repo = root / "repo"
            _init_git_repo(repo)

            launchers = {
                spec.target: _write_executable(root / "scripts" / spec.script_name, "#!/usr/bin/env bash\nexit 0\n")
                for spec in bazel_lint.TOOL_SPECS
            }
            fake_bin = root / "bin"
            # Simulate `bazel mod tidy` editing MODULE.bazel and exiting 2 before its scoped git diff runs.
            _write_executable(
                fake_bin / "bazel",
                f"""#!/usr/bin/env bash
if [ "$1" = "query" ] && [ "$3" = "--output=package" ]; then
  echo "pkg/ebpf"
  exit 0
fi
if [ "$1" = "mod" ] && [ "$2" = "tidy" ]; then
  echo "# partial edit before failure" >> {shlex.quote(str(repo / "MODULE.bazel"))}
  echo "mod tidy failed mid-run" >&2
  exit 2
fi
exit 0
""",
            )

            logs_dir = root / "logs"
            logs_dir.mkdir()
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                results = bazel_lint.run_all_checks(str(repo), launchers, logs_dir)

            by_name = {r.name: r for r in results}
            self.assertEqual(by_name["bazel:mod-tidy"].returncode, 2)
            self.assertFalse(by_name["bazel:mod-tidy"].scoped_diff_reported)
            self.assertIn("git:diff-clean", by_name)
            self.assertFalse(by_name["git:diff-clean"].passed)
            guard_log = by_name["git:diff-clean"].log_path.read_text(encoding="utf-8")
            self.assertIn("MODULE.bazel", guard_log)
            self.assertIn("partial edit before failure", guard_log)


class QueryAndParallelExecutionTests(unittest.TestCase):
    def test_query_missing_manual_tags_outcomes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            fake_bin = Path(tmp) / "bin"
            ctx = bazel_lint.CheckContext(workspace=tmp, launchers={}, launcher_errors={})

            _write_executable(fake_bin / "bazel", "#!/usr/bin/env bash\nexit 0\n")
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                log = io.StringIO()
                self.assertEqual(bazel_lint.run_query_missing_manual_tags(ctx, log), 0)

            _write_executable(
                fake_bin / "bazel",
                "#!/usr/bin/env bash\necho '/repo/test/new-e2e/foo/BUILD.bazel:10:1: go_test rule'\nexit 0\n",
            )
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                log = io.StringIO()
                rc = bazel_lint.run_query_missing_manual_tags(ctx, log)
                self.assertEqual(rc, 1)
                self.assertIn('Found missing "manual" tags in e2e test targets:', log.getvalue())
                self.assertIn("/repo/test/new-e2e/foo/BUILD.bazel:10:1", log.getvalue())

            _write_executable(fake_bin / "bazel", "#!/usr/bin/env bash\necho 'query syntax error' >&2\nexit 7\n")
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                log = io.StringIO()
                rc = bazel_lint.run_query_missing_manual_tags(ctx, log)
                self.assertEqual(rc, 7)
                self.assertIn("query syntax error", log.getvalue())

    def test_query_missing_kmt_tests_outcomes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            fake_bin = Path(tmp) / "bin"
            ctx = bazel_lint.CheckContext(workspace=tmp, launchers={}, launcher_errors={})

            # Pass: all eligible Linux packages are bundled (non-Linux allowlisted package ignored).
            _write_executable(
                fake_bin / "bazel",
                f"""#!{sys.executable}
import sys
if "sysprobe_testsuites" in sys.argv[2]:
    print("pkg/ebpf")
else:
    print("pkg/ebpf")
    print("pkg/network/tracer/connection/nstat")
""",
            )
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                log = io.StringIO()
                self.assertEqual(bazel_lint.run_query_missing_kmt_tests(ctx, log), 0)

            # Fail: newly added package missing from //bazel/kmt:sysprobe_testsuites.
            _write_executable(
                fake_bin / "bazel",
                f"""#!{sys.executable}
import sys
if "sysprobe_testsuites" in sys.argv[2]:
    print("pkg/ebpf")
else:
    print("pkg/ebpf")
    print("pkg/ebpf/newpkg")
""",
            )
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                log = io.StringIO()
                self.assertEqual(bazel_lint.run_query_missing_kmt_tests(ctx, log), 1)
                self.assertIn("pkg/ebpf/newpkg", log.getvalue())

            # Fail closed on malformed output, empty bundled set, or non-zero query exit.
            _write_executable(fake_bin / "bazel", "#!/usr/bin/env bash\necho 'INFO: unexpected banner'\nexit 0\n")
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                log = io.StringIO()
                self.assertEqual(bazel_lint.run_query_missing_kmt_tests(ctx, log), 1)
                self.assertIn("unexpected bazel query --output=package line", log.getvalue())

            _write_executable(fake_bin / "bazel", "#!/usr/bin/env bash\nexit 0\n")
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                log = io.StringIO()
                self.assertEqual(bazel_lint.run_query_missing_kmt_tests(ctx, log), 1)
                self.assertIn("empty package set", log.getvalue())

            _write_executable(fake_bin / "bazel", "#!/usr/bin/env bash\necho 'query failed' >&2\nexit 7\n")
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                log = io.StringIO()
                self.assertEqual(bazel_lint.run_query_missing_kmt_tests(ctx, log), 7)
                self.assertIn("query failed", log.getvalue())

    def test_run_all_checks_runs_all_to_completion_and_respects_buildifier_barrier(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            repo = root / "repo"
            _init_git_repo(repo)
            events_log = root / "events.log"
            fake_bin = root / "bin"

            rendezvous_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            rendezvous_sock.bind(("127.0.0.1", 0))
            rendezvous_sock.listen(1)
            rendezvous_sock.settimeout(5.0)
            rendezvous_port = rendezvous_sock.getsockname()[1]
            rendezvous_error: list[BaseException] = []

            def _rendezvous_server() -> None:
                try:
                    with rendezvous_sock:
                        conn, _ = rendezvous_sock.accept()
                        with conn:
                            conn.settimeout(5.0)
                            if conn.recv(64) == b"query_ready":
                                conn.sendall(b"go")
                except BaseException as exc:
                    rendezvous_error.append(exc)

            rendezvous_thread = threading.Thread(target=_rendezvous_server, daemon=True)
            rendezvous_thread.start()

            launchers = {
                "//bazel/buildifier:test": _write_executable(
                    root / "scripts" / "buildifier_test.sh",
                    f"""#!{sys.executable}
import socket, sys

with open({str(events_log)!r}, "a", encoding="utf-8") as f:
    f.write("buildifier:start\\n")
with socket.create_connection(("127.0.0.1", {rendezvous_port}), timeout=5.0) as sock:
    sock.settimeout(5.0)
    sock.sendall(b"query_ready")
    assert sock.recv(64) == b"go"
with open({str(events_log)!r}, "a", encoding="utf-8") as f:
    f.write("buildifier:end\\n")
print("simulated buildifier diff")
sys.exit(4)
""",
                ),
                "//:gazelle": _write_executable(
                    root / "scripts" / "gazelle_diff.sh",
                    f"""#!/usr/bin/env bash
echo "gazelle:run" >> {shlex.quote(str(events_log))}
exit 0
""",
                ),
                "//:go_mod_tidy_all": _write_executable(
                    root / "scripts" / "go_mod_tidy_all.sh",
                    f"""#!/usr/bin/env bash
echo "go_mod_tidy:run" >> {shlex.quote(str(events_log))}
exit 0
""",
                ),
                "//tasks:write_go_tag_manifest": _write_executable(
                    root / "scripts" / "write_go_tag_manifest.sh",
                    f"""#!/usr/bin/env bash
echo "tag_manifest:run" >> {shlex.quote(str(events_log))}
exit 0
""",
                ),
            }

            _write_executable(
                fake_bin / "bazel",
                f"""#!/usr/bin/env bash
case "$1" in
  query)
    echo "query:run" >> {shlex.quote(str(events_log))}
    if [ "$3" = "--output=package" ]; then
      echo "pkg/ebpf"
    fi
    exit 0
    ;;
  mod)
    echo "mod_$2:run" >> {shlex.quote(str(events_log))}
    if [ "$2" = "deps" ]; then
      echo '{{"updated": true}}' > {shlex.quote(str(repo / "MODULE.bazel.lock"))}
    fi
    exit 0
    ;;
esac
exit 0
""",
            )

            logs_dir = root / "logs"
            logs_dir.mkdir()
            try:
                with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                    results = bazel_lint.run_all_checks(str(repo), launchers, logs_dir)
            finally:
                rendezvous_thread.join(timeout=6.0)
                rendezvous_sock.close()

            self.assertFalse(rendezvous_error, f"Concurrency rendezvous failed: {rendezvous_error}")

            by_name = {r.name: r for r in results}
            self.assertEqual([r.name for r in results], list(bazel_lint.CHECKS))
            self.assertEqual(
                {r.name for r in results if not r.passed},
                {"bazel:run-buildifier-test", "bazel:mod-deps"},
            )
            self.assertEqual(by_name["bazel:run-buildifier-test"].returncode, 4)
            self.assertEqual(by_name["bazel:mod-deps"].returncode, 1)
            self.assertTrue(by_name["bazel:mod-tidy"].passed)
            self.assertTrue(by_name["bazel:run-gazelle"].passed)

            events = events_log.read_text(encoding="utf-8").splitlines()
            buildifier_end_idx = events.index("buildifier:end")
            for writer in ("tag_manifest:run", "mod_deps:run", "mod_tidy:run"):
                self.assertGreater(events.index(writer), buildifier_end_idx)
            self.assertLess(events.index("mod_deps:run"), events.index("mod_tidy:run"))


class LauncherGenerationFailureTests(unittest.TestCase):
    def _run_main_with_script_path_outcomes(self, succeeding_targets: Sequence[str]) -> tuple[int, str, list[str]]:
        succeeding = set(succeeding_targets)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            repo = root / "repo"
            _init_git_repo(repo)
            events_log = root / "events.log"
            fake_bin = root / "bin"

            _write_executable(
                fake_bin / "bazel",
                f"""#!{sys.executable}
import stat, sys
from pathlib import Path

args = sys.argv[1:]
cmd = args[0] if args else ""
events = Path({str(events_log)!r})
succeeding = {succeeding!r}

if cmd == "run":
    script_path = None
    target = None
    for a in args[1:]:
        if a.startswith("--script_path="):
            script_path = Path(a.split("=", 1)[1])
        elif a.startswith("//"):
            target = a
            break
    if target in succeeding and script_path is not None:
        script_path.write_text(
            f"#!/usr/bin/env bash\\necho 'tool:{{target}}' >> {str(events_log)!r}\\nexit 0\\n",
            encoding="utf-8",
        )
        script_path.chmod(script_path.stat().st_mode | stat.S_IXUSR)
        sys.exit(0)
    print(f"ERROR: build failed for {{target}}", file=sys.stderr)
    sys.exit(1)
if cmd == "query":
    with events.open("a", encoding="utf-8") as f:
        f.write("query:run\\n")
    if "--output=package" in args:
        print("pkg/ebpf")
    sys.exit(0)
if cmd == "mod":
    with events.open("a", encoding="utf-8") as f:
        f.write(f"mod_{{args[1]}}:run\\n")
    sys.exit(0)
sys.exit(0)
""",
            )

            buf = io.StringIO()
            old_cwd = os.getcwd()
            try:
                os.chdir(repo)
                with (
                    mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}),
                    contextlib.redirect_stdout(buf),
                ):
                    rc = bazel_lint.main()
            finally:
                os.chdir(old_cwd)

            events = events_log.read_text(encoding="utf-8").splitlines() if events_log.exists() else []
            return rc, buf.getvalue(), events

    def test_partial_launcher_failure_runs_built_and_independent_checks(self) -> None:
        rc, out, events = self._run_main_with_script_path_outcomes(
            ["//bazel/buildifier:test", "//:go_mod_tidy_all", "//tasks:write_go_tag_manifest"]
        )
        self.assertEqual(rc, 1)
        self.assertIn("tool://bazel/buildifier:test", events)
        self.assertIn("tool://:go_mod_tidy_all", events)
        self.assertIn("tool://tasks:write_go_tag_manifest", events)
        self.assertNotIn("tool://:gazelle", events)
        for independent in ("query:run", "mod_deps:run", "mod_tidy:run"):
            self.assertIn(independent, events)
        self.assertIn("6/7 passed, 1 failed", out)
        self.assertIn("bazel run //:gazelle && dda inv go.write-tag-manifest", out)
        self.assertIn("Blocked: failed to prepare //:gazelle.", out)

    def test_complete_launcher_failure_still_runs_independent_checks(self) -> None:
        rc, out, events = self._run_main_with_script_path_outcomes([])
        self.assertEqual(rc, 1)
        for independent in ("query:run", "mod_deps:run", "mod_tidy:run"):
            self.assertIn(independent, events)
        self.assertIn("4/7 passed, 3 failed", out)
        self.assertIn("Blocked: failed to prepare //bazel/buildifier:test.", out)
        self.assertIn("Blocked: failed to prepare //:gazelle.", out)
        self.assertIn("Blocked: failed to prepare //:go_mod_tidy_all.", out)

    def test_non_executable_launcher_records_failed_check_instead_of_crashing(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            repo = root / "repo"
            _init_git_repo(repo)
            fake_bin = root / "bin"
            _write_executable(
                fake_bin / "bazel",
                '#!/usr/bin/env bash\nif [ "$1" = "query" ] && [ "$3" = "--output=package" ]; then echo "pkg/ebpf"; fi\nexit 0\n',
            )

            launchers = {
                spec.target: _write_executable(root / "scripts" / spec.script_name, "#!/usr/bin/env bash\nexit 0\n")
                for spec in bazel_lint.TOOL_SPECS
            }
            bad_launcher = launchers["//:go_mod_tidy_all"]
            bad_launcher.chmod(0o644)

            logs_dir = root / "logs"
            logs_dir.mkdir()
            with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}:{os.environ['PATH']}"}):
                results = bazel_lint.run_all_checks(str(repo), launchers, logs_dir)

            by_name = {r.name: r for r in results}
            self.assertEqual([r.name for r in results], list(bazel_lint.CHECKS))
            self.assertEqual(by_name["bazel:run-go-mod-tidy"].returncode, 126)
            log_text = by_name["bazel:run-go-mod-tidy"].log_path.read_text(encoding="utf-8")
            self.assertIn("ERROR: failed to execute", log_text)
            for other_name in bazel_lint.CHECKS:
                if other_name != "bazel:run-go-mod-tidy":
                    self.assertTrue(by_name[other_name].passed, f"{other_name} should still pass")


class LinuxCpuAffinityTests(unittest.TestCase):
    def test_compute_linux_cpu_affinity_rotates_and_parses_limits(self) -> None:
        self.assertEqual(
            bazel_lint.compute_linux_cpu_affinity("4", [0, 1, 2, 3, 4, 5, 6, 7], pivot_cpu=5), {5, 6, 7, 0}
        )
        self.assertEqual(bazel_lint.compute_linux_cpu_affinity("1500m", [0, 2, 4, 6], pivot_cpu=3), {4, 6})
        self.assertEqual(bazel_lint.compute_linux_cpu_affinity("16", [0, 1, 2, 3], pivot_cpu=2), {0, 1, 2, 3})
        self.assertIsNone(bazel_lint.compute_linux_cpu_affinity("0", [0, 1]))
        self.assertIsNone(bazel_lint.compute_linux_cpu_affinity("not-a-number", [0, 1]))
        self.assertIsNone(bazel_lint.compute_linux_cpu_affinity("nan", [0, 1]))

    def test_apply_linux_cpu_affinity_env_cgroup_and_platform(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cpu_max = Path(tmp) / "cpu.max"
            cpu_max.write_text("max 100000\n", encoding="utf-8")

            set_calls: list[tuple[int, set[int]]] = []

            def fake_get(_pid: int) -> set[int]:
                return set(range(8))

            def fake_set(pid: int, cpus: set[int]) -> None:
                set_calls.append((pid, set(cpus)))

            with (
                mock.patch.object(os, "sched_getaffinity", fake_get, create=True),
                mock.patch.object(os, "sched_setaffinity", fake_set, create=True),
                mock.patch.object(
                    subprocess,
                    "run",
                    return_value=subprocess.CompletedProcess(["ps"], 0, stdout="3\n", stderr=""),
                ),
            ):
                pinned = bazel_lint.apply_linux_cpu_affinity(
                    {"KUBERNETES_CPU_LIMIT": "4"},
                    system="Linux",
                    cgroup_cpu_max=cpu_max,
                )
                self.assertEqual(pinned, {3, 4, 5, 6})
                self.assertEqual(set_calls, [(0, {3, 4, 5, 6})])

                self.assertIsNone(
                    bazel_lint.apply_linux_cpu_affinity(
                        {"KUBERNETES_CPU_LIMIT": "4"},
                        system="Darwin",
                        cgroup_cpu_max=cpu_max,
                    )
                )

                cpu_max.write_text("800000 100000\n", encoding="utf-8")
                self.assertIsNone(
                    bazel_lint.apply_linux_cpu_affinity(
                        {"KUBERNETES_CPU_LIMIT": "4"},
                        system="Linux",
                        cgroup_cpu_max=cpu_max,
                    )
                )


def _has_complete_runfiles(real_exe: Path, runfiles_dir: Path) -> bool:
    """Verify that a Bazel runfiles tree has _main, a non-empty MANIFEST, and every mapped entry."""
    if not (runfiles_dir / "_main").is_dir():
        return False
    manifest_candidates = (runfiles_dir / "MANIFEST", Path(f"{real_exe}.runfiles_manifest"))
    manifest = next((path for path in manifest_candidates if path.is_file()), None)
    if manifest is None:
        return False
    try:
        lines = manifest.read_text(encoding="utf-8", errors="replace").splitlines()
    except OSError:
        return False
    entries = 0
    for raw_line in lines:
        if not raw_line.strip():
            continue
        if raw_line.startswith(" "):
            rel = raw_line[1:].split(" ", 1)[0].replace(r"\s", " ").replace(r"\n", "\n").replace(r"\b", "\\")
        else:
            rel = raw_line.split(" ", 1)[0]
        if not rel or not (runfiles_dir / rel).exists():
            return False
        entries += 1
    return entries > 0


def _discover_prebuilt_buildifier(repo_root: Path) -> tuple[Path, Path] | None:
    """Locate a prebuilt //bazel/buildifier:test executable and its complete runfiles dir without invoking Bazel."""
    bin_dir = repo_root / "bazel-bin" / "bazel" / "buildifier"
    for name in ("test.bash", "test", "test.exe"):
        candidate = bin_dir / name
        if not candidate.is_file():
            continue
        real_exe = Path(os.path.realpath(candidate))
        runfiles_dir = Path(f"{real_exe}.runfiles")
        if not real_exe.is_file() or not _has_complete_runfiles(real_exe, runfiles_dir):
            continue
        return real_exe, runfiles_dir
    return None


def _resolve_buildifier_for_integration(repo_root: Path) -> tuple[Path, Path]:
    """Return (real_exe, runfiles_dir) offline when prebuilt, or build only on explicit opt-in."""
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
    resolved = _discover_prebuilt_buildifier(repo_root)
    if resolved is None:
        raise AssertionError("Built //bazel/buildifier:test but could not locate prebuilt executable + runfiles")
    return resolved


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

    def _assert_skips_offline(self, repo: Path) -> None:
        self.assertIsNone(_discover_prebuilt_buildifier(repo))
        env_without_opt_in = {k: v for k, v in os.environ.items() if k != "BAZEL_LINT_TEST_BUILD_BUILDIFIER"}
        with (
            mock.patch.dict(os.environ, env_without_opt_in, clear=True),
            mock.patch.object(subprocess, "run", side_effect=AssertionError("must not invoke subprocess/bazel")),
            self.assertRaises(unittest.SkipTest) as ctx,
        ):
            _resolve_buildifier_for_integration(repo)
        self.assertIn("BAZEL_LINT_TEST_BUILD_BUILDIFIER=1", str(ctx.exception))

    def test_empty_runfiles_dir_skips_offline_without_invoking_bazel(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-empty-runfiles-") as tmp:
            repo = Path(tmp)
            exe = _write_executable(repo / "bazel-bin" / "bazel" / "buildifier" / "test.bash", "#!/usr/bin/env bash\n")
            Path(f"{exe}.runfiles").mkdir()
            self._assert_skips_offline(repo)

    def test_incomplete_runfiles_main_without_manifest_or_targets_skips_offline(self) -> None:
        with tempfile.TemporaryDirectory(prefix="bazel-lint-incomplete-runfiles-") as tmp:
            repo = Path(tmp)
            exe = _write_executable(repo / "bazel-bin" / "bazel" / "buildifier" / "test.bash", "#!/usr/bin/env bash\n")
            runfiles_dir = Path(f"{exe}.runfiles")
            (runfiles_dir / "_main").mkdir(parents=True)

            # _main exists, but no MANIFEST is present.
            self._assert_skips_offline(repo)

            # MANIFEST exists, but a mapped runfiles entry is missing under runfiles_dir.
            (runfiles_dir / "MANIFEST").write_text(
                f"_main/bazel/buildifier/test.bash {exe}\n"
                "rules_multitool++multitool+multitool/tools/buildifier/buildifier /nonexistent/buildifier\n",
                encoding="utf-8",
            )
            self._assert_skips_offline(repo)


class RealBuildifierIntegrationTests(unittest.TestCase):
    """End-to-end integration test executing tools/ci/bazel_lint.py with the real Buildifier binary."""

    repo_root: Path
    real_buildifier_exe: Path
    real_buildifier_runfiles: Path

    @classmethod
    def setUpClass(cls) -> None:
        cls.repo_root = Path(__file__).resolve().parents[3]
        cls.real_buildifier_exe, cls.real_buildifier_runfiles = _resolve_buildifier_for_integration(cls.repo_root)

    def test_entrypoint_catches_misformatted_build_bazel_with_real_buildifier(self) -> None:
        self.assertTrue(self.real_buildifier_exe.is_file())
        self.assertTrue(self.real_buildifier_runfiles.is_dir())

        with tempfile.TemporaryDirectory(prefix="bazel-lint-real-buildifier-") as tmp:
            root = Path(tmp)
            fixture_ws = root / "fixture_workspace"
            git_env = _init_git_repo(fixture_ws)
            (fixture_ws / "MODULE.bazel").write_text('module(name = "fixture")\n', encoding="utf-8")
            (fixture_ws / "pkg/sub/deps.MODULE.bazel").write_text('"""Submodule."""\n', encoding="utf-8")
            (fixture_ws / "bazel/go_tags/closure_tags.bzl").write_text(
                '"""Fixture closure tags."""\n\nCLOSURE_TAGS = {}\n',
                encoding="utf-8",
            )
            (fixture_ws / "BUILD.bazel").write_text(
                'filegroup(name="misformatted",srcs=["b.txt","a.txt"])\n',
                encoding="utf-8",
            )
            subprocess.run(["git", "add", "."], cwd=fixture_ws, env=git_env, check=True, capture_output=True)
            subprocess.run(
                ["git", "commit", "-m", "add fixture files"],
                cwd=fixture_ws,
                env=git_env,
                check=True,
                capture_output=True,
            )

            fake_bin = root / "fake_bin"
            _write_executable(
                fake_bin / "bazel",
                f"""#!{sys.executable}
import shlex, stat, sys
from pathlib import Path

args = sys.argv[1:]
cmd = args[0] if args else ""
if cmd == "run":
    script_path = None
    target = None
    for a in args[1:]:
        if a.startswith("--script_path="):
            script_path = Path(a.split("=", 1)[1])
        elif a.startswith("//"):
            target = a
            break
    if script_path is None:
        sys.exit(97)
    if target == "//bazel/buildifier:test":
        body = (
            "#!/usr/bin/env bash\\n"
            f"cd {shlex.quote(str(self.real_buildifier_runfiles / '_main'))} && exec env "
            "-u TEST_WORKSPACE "
            f"BUILD_WORKSPACE_DIRECTORY={shlex.quote(str(fixture_ws))} "
            f"BUILD_WORKING_DIRECTORY={shlex.quote(str(fixture_ws))} "
            f"RUNFILES_DIR={shlex.quote(str(self.real_buildifier_runfiles))} "
            f"{shlex.quote(str(self.real_buildifier_exe))}\\n"
        )
    else:
        body = "#!/usr/bin/env bash\\nexit 0\\n"
    script_path.write_text(body, encoding="utf-8")
    script_path.chmod(script_path.stat().st_mode | stat.S_IXUSR)
    sys.exit(0)
if cmd == "query" and "--output=package" in args:
    print("pkg/ebpf")
    sys.exit(0)
sys.exit(0)
""",
            )

            patched_env = git_env | {"PATH": f"{fake_bin}:{os.environ['PATH']}"}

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
            self.assertIn(":bazel_run_buildifier_test\n", fail_proc.stdout)
            self.assertNotIn(":bazel_run_buildifier_test[collapsed=true]", fail_proc.stdout)
            self.assertIn("FAIL bazel:run-buildifier-test", fail_proc.stdout)
            self.assertIn("./BUILD.bazel", fail_proc.stdout)
            self.assertIn('name = "misformatted"', fail_proc.stdout)
            self.assertIn("bazel run //bazel/buildifier", fail_proc.stdout)

            (fixture_ws / "BUILD.bazel").write_text(
                'filegroup(\n    name = "misformatted",\n    srcs = [\n        "a.txt",\n        "b.txt",\n    ],\n)\n',
                encoding="utf-8",
            )
            subprocess.run(["git", "add", "BUILD.bazel"], cwd=fixture_ws, env=git_env, check=True, capture_output=True)
            subprocess.run(
                ["git", "commit", "-m", "format BUILD.bazel"],
                cwd=fixture_ws,
                env=git_env,
                check=True,
                capture_output=True,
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
            self.assertIn("bazel_run_buildifier_test[collapsed=true]", pass_proc.stdout)
            self.assertIn("7/7 passed, 0 failed", pass_proc.stdout)


if __name__ == "__main__":
    unittest.main()
