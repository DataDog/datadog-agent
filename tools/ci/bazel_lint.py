#!/usr/bin/env python3
"""Run all Bazel lint checks in one CI job with in-pod parallelism.

Generates per-tool launcher scripts with `bazel run --script_path` on a single
warm Bazel server, executes the detached launchers in parallel outside the Bazel
server lock, and runs Bazel-server checks sequentially concurrently with those
launchers.

All checks run to completion, followed by a final unscoped `git diff --exit-code`
guard to catch any tracked file modified outside a check's scoped diff paths.
Output is buffered per check and emitted at the end inside GitLab collapsible
log sections (passing checks collapsed first, failing checks expanded last),
followed by a summary and remediation commands.
"""

from __future__ import annotations

import bisect
import math
import os
import platform
import re
import subprocess
import sys
import tempfile
import threading
import time
from collections.abc import Callable, Mapping, Sequence
from concurrent.futures import Future, ThreadPoolExecutor
from dataclasses import dataclass
from pathlib import Path
from typing import TextIO

MISSING_MANUAL_TAGS_QUERY = (
    'kind("go_test", rdeps(//test/new-e2e/..., //test/e2e-framework/testing/e2e, 1)) '
    "except attr(tags, manual, //test/new-e2e/...)"
)

# Mirrors TEST_PACKAGES_LIST in tasks/system_probe.py.
KMT_SYSPROBE_TEST_ROOTS: tuple[str, ...] = (
    "//cmd/system-probe/modules/...",
    "//pkg/ebpf/...",
    "//pkg/network/...",
    "//pkg/collector/corechecks/ebpf/...",
    "//pkg/discovery/module/...",
    "//pkg/process/monitor/...",
    "//pkg/dyninst/...",
    "//pkg/gpu/probe:all",
    "//pkg/logs/launchers/file:all",
    "//pkg/privileged-logs/test/...",
    "//pkg/system-probe/config/...",
    "//comp/metadata/inventoryagent/...",
    "//pkg/util/kernel:all",
    "//pkg/util/kernel/headers/...",
)
_KMT_ROOTS_EXPR = " + ".join(KMT_SYSPROBE_TEST_ROOTS)
KMT_SYSPROBE_ELIGIBLE_TESTS_QUERY = (
    f'attr(tags, "dd_agent_go_test", kind("go_test rule", {_KMT_ROOTS_EXPR})) '
    f'except attr(tags, "manual", {_KMT_ROOTS_EXPR})'
)
KMT_SYSPROBE_BUNDLED_TESTS_QUERY = 'kind("go_test rule", deps(//bazel/kmt:sysprobe_testsuites, 2))'
KMT_NON_LINUX_PACKAGES: frozenset[str] = frozenset(
    {
        "pkg/network/tracer/connection/nstat",  # Darwin-only (//go:build darwin)
    }
)

_SECTION_ID_RE = re.compile(r"[^A-Za-z0-9_]+")
_ESC = "\x1b"


@dataclass(frozen=True)
class ToolSpec:
    target: str
    args: tuple[str, ...] = ()
    script_name: str = ""


TOOL_SPECS: tuple[ToolSpec, ...] = (
    ToolSpec("//bazel/buildifier:test", (), "buildifier_test.sh"),
    ToolSpec("//:gazelle", ("-mode=diff",), "gazelle_diff.sh"),
    ToolSpec("//:go_mod_tidy_all", ("-diff",), "go_mod_tidy_all.sh"),
    ToolSpec("//tasks:write_go_tag_manifest", (), "write_go_tag_manifest.sh"),
)


@dataclass(frozen=True)
class CheckResult:
    name: str
    remediation: str
    returncode: int
    duration_s: float
    start_ts: int
    end_ts: int
    log_path: Path
    scoped_diff_reported: bool = False

    @property
    def passed(self) -> bool:
        return self.returncode == 0

    @property
    def section_id(self) -> str:
        return section_id_for(self.name)


@dataclass(frozen=True)
class _StepRun:
    returncode: int
    duration_s: float
    start_ts: int
    end_ts: int
    log_path: Path


class CheckContext:
    def __init__(
        self,
        workspace: str,
        launchers: Mapping[str, Path],
        launcher_errors: Mapping[str, int],
    ) -> None:
        self.workspace = workspace
        self.launchers = launchers
        self.launcher_errors = launcher_errors
        self._lock = threading.Lock()
        self._reported_scoped_diffs: set[str] = set()

    def mark_scoped_diff_reported(self, check_name: str) -> None:
        with self._lock:
            self._reported_scoped_diffs.add(check_name)

    def has_reported_scoped_diff(self, check_name: str) -> bool:
        with self._lock:
            return check_name in self._reported_scoped_diffs


@dataclass(frozen=True)
class Check:
    """Definition of a single Bazel lint check.

    Bundles the check's CI test/section name, runner callable, remediation command,
    and owned scoped diff paths so future per-check attributes (such as non-fatal
    reporting or exclusive execution) have a single place to live.
    """

    name: str
    run: Callable[[CheckContext, TextIO], int]
    remediation: str
    scoped_diff_paths: tuple[str, ...] = ()


def section_id_for(name: str) -> str:
    """Convert a check name into a valid GitLab collapsible section ID."""
    return _SECTION_ID_RE.sub("_", name).strip("_") or "section"


def format_section_start(section_id: str, header: str, ts: int, *, collapsed: bool) -> str:
    flag = "[collapsed=true]" if collapsed else ""
    return f"{_ESC}[0Ksection_start:{ts}:{section_id}{flag}\r{_ESC}[0K{header}\n"


def format_section_end(section_id: str, ts: int) -> str:
    return f"{_ESC}[0Ksection_end:{ts}:{section_id}\r{_ESC}[0K\n"


def emit_section(
    stream: TextIO,
    section_id: str,
    header: str,
    log_path: Path,
    start_ts: int,
    end_ts: int,
    *,
    collapsed: bool,
) -> None:
    """Write one GitLab collapsible log section from a buffered log file."""
    stream.write(format_section_start(section_id, header, start_ts, collapsed=collapsed))
    ends_with_newline = True
    if log_path.exists():
        with log_path.open("r", encoding="utf-8", errors="replace") as f:
            while chunk := f.read(65536):
                stream.write(chunk)
                ends_with_newline = chunk.endswith("\n")
    if not ends_with_newline:
        stream.write("\n")
    stream.write(format_section_end(section_id, end_ts))
    stream.flush()


def emit_report(stream: TextIO, results: Sequence[CheckResult], total_wall_s: float) -> int:
    """Emit passing sections (collapsed), failing sections (expanded), summary, and remediations.

    Returns 0 if all checks passed, 1 otherwise.
    """
    passed = [r for r in results if r.passed]
    failed = [r for r in results if not r.passed]

    for result in passed:
        header = f"PASS {result.name} ({result.duration_s:.1f}s)"
        emit_section(
            stream,
            result.section_id,
            header,
            result.log_path,
            result.start_ts,
            result.end_ts,
            collapsed=True,
        )

    for result in failed:
        header = f"FAIL {result.name} ({result.duration_s:.1f}s) [exit {result.returncode}]"
        emit_section(
            stream,
            result.section_id,
            header,
            result.log_path,
            result.start_ts,
            result.end_ts,
            collapsed=False,
        )

    name_width = max((len(r.name) for r in results), default=0)
    stream.write("\n==================== Bazel Lint Summary ====================\n")
    for result in results:
        status = "PASS" if result.passed else "FAIL"
        exit_note = "" if result.passed else f" [exit {result.returncode}]"
        stream.write(f"  {status}  {result.name:<{name_width}}  ({result.duration_s:5.1f}s){exit_note}\n")
    stream.write("------------------------------------------------------------\n")
    stream.write(f"{len(passed)}/{len(results)} passed, {len(failed)} failed (wall-clock: {total_wall_s:.1f}s)\n")

    if failed:
        stream.write("\n💡 To fix the above problem(s), please consider applying the following remediation:\n")
        for result in failed:
            stream.write(f"  - {result.name}:\n      {result.remediation}\n")
        stream.write("\n")
        stream.flush()
        return 1

    stream.flush()
    return 0


def compute_linux_cpu_affinity(
    limit: str,
    allowed_cpus: Sequence[int],
    pivot_cpu: int | None = None,
) -> set[int] | None:
    """Compute the CPU affinity mask matching tools/bazel's KUBERNETES_CPU_LIMIT pinning."""
    raw = limit.strip()
    if not raw or not allowed_cpus:
        return None
    try:
        cores = float(raw[:-1]) / 1000.0 if raw.endswith("m") else float(raw)
    except ValueError:
        return None
    if not math.isfinite(cores) or cores <= 0:
        return None
    max_cpus = math.ceil(cores)
    ordered = sorted(set(allowed_cpus))
    if max_cpus >= len(ordered):
        return set(ordered)
    pivot = ordered[0] if pivot_cpu is None else pivot_cpu
    idx = bisect.bisect_left(ordered, pivot)
    rotated = ordered[idx:] + ordered[:idx]
    return set(rotated[:max_cpus])


def apply_linux_cpu_affinity(
    env: Mapping[str, str] | None = None,
    *,
    system: str | None = None,
    cgroup_cpu_max: Path = Path("/sys/fs/cgroup/cpu.max"),
) -> set[int] | None:
    """Pin this process (and detached child tools) to KUBERNETES_CPU_LIMIT CPUs on Linux.

    Mirrors tools/bazel so detached binaries invoked outside tools/bazel still respect
    the pod's KUBERNETES_CPU_LIMIT when cgroup cpu.max is unthrottled ("max").
    """
    env_map = os.environ if env is None else env
    limit = env_map.get("KUBERNETES_CPU_LIMIT", "").strip()
    if not limit or (system or platform.system()) != "Linux":
        return None
    sched_getaffinity = getattr(os, "sched_getaffinity", None)
    sched_setaffinity = getattr(os, "sched_setaffinity", None)
    if sched_getaffinity is None or sched_setaffinity is None:
        return None

    cpu_quota = "max"
    try:
        tokens = cgroup_cpu_max.read_text(encoding="utf-8").split()
        if tokens:
            cpu_quota = tokens[0]
    except OSError:
        cpu_quota = "max"

    if cpu_quota != "max":
        return None

    try:
        allowed = sorted(sched_getaffinity(0))
    except OSError:
        return None

    pivot_cpu: int | None = None
    try:
        proc = subprocess.run(
            ["ps", "-o", "psr=", "-p", str(os.getpid())],
            capture_output=True,
            text=True,
            check=False,
        )
        if proc.returncode == 0 and proc.stdout.strip().isdigit():
            pivot_cpu = int(proc.stdout.strip())
    except OSError:
        pivot_cpu = None

    target_cpus = compute_linux_cpu_affinity(limit, allowed, pivot_cpu=pivot_cpu)
    if not target_cpus:
        return None
    try:
        sched_setaffinity(0, target_cpus)
    except OSError:
        return None
    return target_cpus


def configure_go_cache_env(env: dict[str, str]) -> None:
    """Mirror tools/bazel's Go cache configuration when XDG_CACHE_HOME is set.

    Launcher scripts generated by `bazel run --script_path` inherit the caller's
    environment rather than going through `tools/bazel`, so setting GOCACHE and
    GOMODCACHE unconditionally from XDG_CACHE_HOME (matching tools/bazel) keeps
    detached Go tools hitting the CI cache even when empty or inherited values exist.
    """
    xdg_cache_home = env.get("XDG_CACHE_HOME", "").strip()
    if xdg_cache_home:
        env["GOCACHE"] = os.path.join(xdg_cache_home, "go-build")
        env["GOMODCACHE"] = os.path.join(xdg_cache_home, "go", "mod")


def run_step(log_path: Path, fn: Callable[[TextIO], int]) -> _StepRun:
    """Run a function with an open buffered log file and capture timing and exit code."""
    start_ts = int(time.time())
    t0 = time.monotonic()
    with log_path.open("w", encoding="utf-8", errors="replace") as log_file:
        rc = fn(log_file)
    duration_s = time.monotonic() - t0
    end_ts = start_ts + round(duration_s)
    return _StepRun(
        returncode=rc,
        duration_s=duration_s,
        start_ts=start_ts,
        end_ts=end_ts,
        log_path=log_path,
    )


def _os_error_exit_code(exc: OSError) -> int:
    return 127 if isinstance(exc, FileNotFoundError) else 126


def run_cmd(
    cmd: Sequence[str],
    *,
    cwd: str,
    env: Mapping[str, str] | None,
    log_file: TextIO,
) -> int:
    try:
        proc = subprocess.run(
            cmd,
            cwd=cwd,
            env=env,
            stdout=log_file,
            stderr=subprocess.STDOUT,
            check=False,
        )
    except OSError as exc:
        exe = cmd[0] if cmd else "<empty>"
        log_file.write(f"ERROR: failed to execute {exe}: {exc}\n")
        log_file.flush()
        return _os_error_exit_code(exc)
    log_file.flush()
    return proc.returncode


def run_cmd_and_diff(
    cmd: Sequence[str],
    diff_paths: Sequence[str],
    *,
    cwd: str,
    env: Mapping[str, str] | None,
    log_file: TextIO,
    git_cwd: str | None = None,
    on_scoped_diff_failed: Callable[[], None] | None = None,
) -> int:
    """Run a generator command, then assert git diff --exit-code on its owned paths."""
    rc = run_cmd(cmd, cwd=cwd, env=env, log_file=log_file)
    if rc != 0:
        return rc
    diff_rc = run_cmd(
        ["git", "diff", "--exit-code", "--", *diff_paths],
        cwd=git_cwd or cwd,
        env=None,
        log_file=log_file,
    )
    if diff_rc == 1 and on_scoped_diff_failed is not None:
        on_scoped_diff_failed()
    return diff_rc


def run_launcher(
    ctx: CheckContext,
    target: str,
    log_file: TextIO,
    *,
    diff_paths: Sequence[str] | None = None,
    check_name: str | None = None,
) -> int:
    """Execute a launcher generated by `bazel run --script_path`."""
    script = ctx.launchers.get(target)
    if script is None:
        rc = ctx.launcher_errors.get(target, 1)
        log_file.write(
            f"Blocked: failed to prepare {target}. See the 'bazel_build_tools' section above for build diagnostics.\n"
        )
        return rc or 1
    cmd = [str(script)]
    if diff_paths:
        on_diff_failed = (lambda: ctx.mark_scoped_diff_reported(check_name)) if check_name else None
        return run_cmd_and_diff(
            cmd,
            diff_paths,
            cwd=ctx.workspace,
            env=None,
            log_file=log_file,
            on_scoped_diff_failed=on_diff_failed,
        )
    return run_cmd(cmd, cwd=ctx.workspace, env=None, log_file=log_file)


def run_query_missing_manual_tags(ctx: CheckContext, log_file: TextIO) -> int:
    """Check that all e2e go_test targets in //test/new-e2e/... carry the 'manual' tag."""
    try:
        proc = subprocess.run(
            ["bazel", "query", MISSING_MANUAL_TAGS_QUERY, "--output=location"],
            cwd=ctx.workspace,
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            check=False,
        )
    except OSError as exc:
        log_file.write(f"ERROR: failed to execute bazel: {exc}\n")
        return _os_error_exit_code(exc)
    if proc.stderr:
        log_file.write(proc.stderr)
    if proc.returncode != 0:
        if proc.stdout:
            log_file.write(proc.stdout)
        return proc.returncode
    locations = proc.stdout.strip()
    if locations:
        log_file.write('Found missing "manual" tags in e2e test targets:\n')
        log_file.write(locations + "\n")
        return 1
    return 0


_BAZEL_PACKAGE_RE = re.compile(r"^[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*$")


def _query_packages(workspace: str, query: str, log_file: TextIO) -> tuple[int, set[str]]:
    try:
        proc = subprocess.run(
            ["bazel", "query", query, "--output=package"],
            cwd=workspace,
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            check=False,
        )
    except OSError as exc:
        log_file.write(f"ERROR: failed to execute bazel: {exc}\n")
        return _os_error_exit_code(exc), set()
    if proc.stderr:
        log_file.write(proc.stderr)
    if proc.returncode != 0:
        if proc.stdout:
            log_file.write(proc.stdout)
        return proc.returncode, set()
    packages: set[str] = set()
    for raw_line in proc.stdout.splitlines():
        line = raw_line.strip()
        if not line:
            continue
        if not _BAZEL_PACKAGE_RE.fullmatch(line):
            log_file.write(f"ERROR: unexpected bazel query --output=package line: {line!r}\n")
            return 1, set()
        packages.add(line)
    return 0, packages


def run_query_missing_kmt_tests(ctx: CheckContext, log_file: TextIO) -> int:
    """Check that every eligible Linux KMT system-probe test package is bundled in //bazel/kmt."""
    rc, eligible = _query_packages(ctx.workspace, KMT_SYSPROBE_ELIGIBLE_TESTS_QUERY, log_file)
    if rc != 0:
        return rc
    rc, bundled = _query_packages(ctx.workspace, KMT_SYSPROBE_BUNDLED_TESTS_QUERY, log_file)
    if rc != 0:
        return rc
    if not eligible or not bundled:
        log_file.write(
            f"ERROR: KMT query returned empty package set (eligible={len(eligible)}, bundled={len(bundled)})\n"
        )
        return 1
    missing = sorted(eligible - KMT_NON_LINUX_PACKAGES - bundled)
    if missing:
        log_file.write("Found KMT system-probe test packages missing from //bazel/kmt:sysprobe_testsuites:\n")
        for pkg in missing:
            log_file.write(f"  {pkg}\n")
        return 1
    return 0


def run_buildifier_test(ctx: CheckContext, log_file: TextIO) -> int:
    return run_launcher(ctx, "//bazel/buildifier:test", log_file)


def run_go_mod_tidy(ctx: CheckContext, log_file: TextIO) -> int:
    return run_launcher(ctx, "//:go_mod_tidy_all", log_file)


def run_gazelle_diff(ctx: CheckContext, log_file: TextIO) -> int:
    return run_launcher(ctx, "//:gazelle", log_file)


def run_write_tag_manifest(ctx: CheckContext, log_file: TextIO) -> int:
    return run_launcher(
        ctx,
        "//tasks:write_go_tag_manifest",
        log_file,
        diff_paths=CHECKS["bazel:run-gazelle"].scoped_diff_paths,
        check_name="bazel:run-gazelle",
    )


def run_gazelle(ctx: CheckContext, log_file: TextIO) -> int:
    """Run gazelle -mode=diff and write_go_tag_manifest sequentially (for direct invocation)."""
    rc_gazelle = run_gazelle_diff(ctx, log_file)
    rc_manifest = run_write_tag_manifest(ctx, log_file)
    return rc_gazelle if rc_gazelle != 0 else rc_manifest


def run_mod_deps(ctx: CheckContext, log_file: TextIO) -> int:
    # Why not `bazel mod deps --lockfile_mode=error`:
    # 1. `bazel` servers on persistent runners cache non-local repository rules, causing stale checks (#incident-46079),
    # 2. `--lockfile_mode=error` doesn't print discrepancies exhaustively, especially on rules_* lock files.
    #
    # Instead:
    # 1. use `--lockfile_mode=refresh` to forcibly re-evaluate non-local repository rules,
    # 2. use `git diff --exit-code` scoped to MODULE.bazel.lock for per-check diagnostics (with a final unscoped guard).
    return run_cmd_and_diff(
        ["bazel", "mod", "deps", "--lockfile_mode=refresh"],
        CHECKS["bazel:mod-deps"].scoped_diff_paths,
        cwd=ctx.workspace,
        env=None,
        log_file=log_file,
        on_scoped_diff_failed=lambda: ctx.mark_scoped_diff_reported("bazel:mod-deps"),
    )


def run_mod_tidy(ctx: CheckContext, log_file: TextIO) -> int:
    return run_cmd_and_diff(
        ["bazel", "mod", "tidy", "--lockfile_mode=off"],
        CHECKS["bazel:mod-tidy"].scoped_diff_paths,
        cwd=ctx.workspace,
        env=None,
        log_file=log_file,
        on_scoped_diff_failed=lambda: ctx.mark_scoped_diff_reported("bazel:mod-tidy"),
    )


# Ordered check definitions: list order defines report order, and CHECKS indexes
# the same rich Check objects by CI test/section name.
CHECK_DEFS: tuple[Check, ...] = (
    Check(
        name="bazel:mod-deps",
        run=run_mod_deps,
        remediation="bazel mod deps",
        scoped_diff_paths=("MODULE.bazel.lock",),
    ),
    Check(
        name="bazel:mod-tidy",
        run=run_mod_tidy,
        remediation="bazel mod tidy",
        scoped_diff_paths=("MODULE.bazel", ":(glob)**/*.MODULE.bazel"),
    ),
    Check(
        name="bazel:query-missing-manual-tags",
        run=run_query_missing_manual_tags,
        remediation='Add "manual" tags to each of the above locations',
    ),
    Check(
        name="bazel:query-missing-kmt-tests",
        run=run_query_missing_kmt_tests,
        remediation=(
            "Add the canonical Linux test target for each missing package to "
            "SYSPROBE_TEST_TARGETS in bazel/kmt/BUILD.bazel"
        ),
    ),
    Check(
        name="bazel:run-buildifier-test",
        run=run_buildifier_test,
        remediation="bazel run //bazel/buildifier",
    ),
    Check(
        name="bazel:run-gazelle",
        run=run_gazelle,
        remediation="bazel run //:gazelle && dda inv go.write-tag-manifest",
        scoped_diff_paths=("bazel/go_tags/closure_tags.bzl",),
    ),
    Check(
        name="bazel:run-go-mod-tidy",
        run=run_go_mod_tidy,
        remediation="bazel run //:go_mod_tidy_all",
    ),
)
CHECKS: dict[str, Check] = {check.name: check for check in CHECK_DEFS}


def generate_launchers(
    workspace: str,
    tmp_dir: Path,
    log_path: Path,
    specs: Sequence[ToolSpec] = TOOL_SPECS,
) -> tuple[dict[str, Path], dict[str, int], _StepRun]:
    """Generate per-tool launcher scripts via `bazel run --script_path` on one warm Bazel server.

    Continues past per-target failures so every cleanly built tool still gets a launcher
    and independent checks still run.
    """
    launchers: dict[str, Path] = {}
    errors: dict[str, int] = {}

    def _generate(log_file: TextIO) -> int:
        overall_rc = 0
        for spec in specs:
            script_path = tmp_dir / (spec.script_name or f"{section_id_for(spec.target)}.sh")
            cmd = ["bazel", "run", f"--script_path={script_path}", spec.target]
            if spec.args:
                cmd.extend(["--", *spec.args])
            log_file.write(f"=== bazel run --script_path {spec.target} ===\n")
            log_file.flush()
            rc = run_cmd(cmd, cwd=workspace, env=None, log_file=log_file)
            if rc == 0 and script_path.is_file():
                launchers[spec.target] = script_path
            else:
                fail_rc = rc or 1
                if rc == 0:
                    log_file.write(f"ERROR: bazel run --script_path did not create {script_path}\n")
                errors[spec.target] = fail_rc
                if overall_rc == 0:
                    overall_rc = fail_rc
        return overall_rc

    step = run_step(log_path, _generate)
    return launchers, errors, step


def combine_gazelle_steps(
    gazelle_step: _StepRun,
    tag_manifest_step: _StepRun,
    combined_log: Path,
    *,
    scoped_diff_reported: bool = False,
) -> CheckResult:
    """Combine detached gazelle -mode=diff and Bazel-server write-tag-manifest into bazel:run-gazelle."""
    parts = [
        ("bazel run //:gazelle -- -mode=diff", gazelle_step),
        ("dda inv go.write-tag-manifest + git diff --exit-code -- bazel/go_tags/closure_tags.bzl", tag_manifest_step),
    ]
    with combined_log.open("w", encoding="utf-8", errors="replace") as out:
        for label, step in parts:
            out.write(f"=== {label} (exit {step.returncode}, {step.duration_s:.1f}s) ===\n")
            if step.log_path.exists():
                content = step.log_path.read_text(encoding="utf-8", errors="replace")
                out.write(content)
                if content and not content.endswith("\n"):
                    out.write("\n")

    duration_s = gazelle_step.duration_s + tag_manifest_step.duration_s
    start_ts = min(gazelle_step.start_ts, tag_manifest_step.start_ts)
    end_ts = start_ts + round(duration_s)
    rc = gazelle_step.returncode if gazelle_step.returncode != 0 else tag_manifest_step.returncode
    return CheckResult(
        name="bazel:run-gazelle",
        remediation=CHECKS["bazel:run-gazelle"].remediation,
        returncode=rc,
        duration_s=duration_s,
        start_ts=start_ts,
        end_ts=end_ts,
        log_path=combined_log,
        scoped_diff_reported=scoped_diff_reported,
    )


def _to_result(name: str, step: _StepRun, *, scoped_diff_reported: bool = False) -> CheckResult:
    return CheckResult(
        name=name,
        remediation=CHECKS[name].remediation,
        returncode=step.returncode,
        duration_s=step.duration_s,
        start_ts=step.start_ts,
        end_ts=step.end_ts,
        log_path=step.log_path,
        scoped_diff_reported=scoped_diff_reported,
    )


def _to_exclude_pathspec(path: str) -> str:
    """Convert a git pathspec (including :(glob)...) into an exclude pathspec."""
    if path.startswith(":(") and ")" in path:
        magic, rest = path[2:].split(")", 1)
        return f":(exclude,{magic}){rest}"
    return f":(exclude){path}"


def check_unscoped_git_diff(
    workspace: str,
    tmp_dir: Path,
    results: Sequence[CheckResult],
) -> CheckResult | None:
    """Run a final unscoped `git diff --exit-code` guard after all generators complete.

    Catches any tracked file modified outside a generator's scoped diff paths (for
    example, `bazel mod deps` touching a file other than `MODULE.bazel.lock`).
    Returns a failing CheckResult only when unexpected diffs exist beyond paths
    already reported by failed scoped checks.
    """
    log_path = tmp_dir / "git_diff_unscoped.log"
    already_reported_excludes = [
        _to_exclude_pathspec(path)
        for result in results
        if result.scoped_diff_reported and result.name in CHECKS
        for path in CHECKS[result.name].scoped_diff_paths
    ]

    def _run_guard(log_file: TextIO) -> int:
        rc = run_cmd(["git", "diff", "--exit-code"], cwd=workspace, env=None, log_file=log_file)
        if rc == 0:
            return 0
        if not already_reported_excludes:
            return rc
        # Some scoped check(s) already reported diffs on their owned paths; verify whether
        # any tracked file outside those already-reported paths was also modified.
        try:
            extra = subprocess.run(
                ["git", "diff", "--exit-code", "--", ".", *already_reported_excludes],
                cwd=workspace,
                capture_output=True,
                text=True,
                encoding="utf-8",
                errors="replace",
                check=False,
            )
        except OSError as exc:
            log_file.write(f"ERROR: failed to execute git: {exc}\n")
            return _os_error_exit_code(exc)
        if extra.returncode == 0:
            return 0
        log_file.seek(0)
        log_file.truncate()
        log_file.write("Unexpected tracked file modifications outside failed scoped check paths:\n")
        if extra.stdout:
            log_file.write(extra.stdout)
        if extra.stderr:
            log_file.write(extra.stderr)
        log_file.flush()
        return extra.returncode

    step = run_step(log_path, _run_guard)
    if step.returncode == 0:
        return None
    return CheckResult(
        name="git:diff-clean",
        remediation="Inspect the unexpected git diff above and commit or fix the generator output",
        returncode=step.returncode,
        duration_s=step.duration_s,
        start_ts=step.start_ts,
        end_ts=step.end_ts,
        log_path=step.log_path,
    )


def run_all_checks(
    workspace: str,
    launchers: Mapping[str, Path],
    tmp_dir: Path,
    *,
    launcher_errors: Mapping[str, int] | None = None,
) -> list[CheckResult]:
    """Execute all Bazel lint checks with safe in-pod parallelism, then an unscoped git diff guard."""
    ctx = CheckContext(
        workspace=workspace,
        launchers=launchers,
        launcher_errors=launcher_errors or {},
    )
    buildifier_done = threading.Event()
    results_by_name: dict[str, CheckResult] = {}

    def _run_named(name: str) -> CheckResult:
        log_path = tmp_dir / f"{section_id_for(name)}.log"
        step = run_step(log_path, lambda log_file: CHECKS[name].run(ctx, log_file))
        return _to_result(name, step, scoped_diff_reported=ctx.has_reported_scoped_diff(name))

    def _run_buildifier() -> CheckResult:
        try:
            return _run_named("bazel:run-buildifier-test")
        finally:
            buildifier_done.set()

    def _run_gazelle_detached() -> _StepRun:
        return run_step(tmp_dir / "gazelle_diff.log", lambda log_file: run_gazelle_diff(ctx, log_file))

    def _run_bazel_server_lane() -> tuple[dict[str, CheckResult], _StepRun]:
        """Run all Bazel-server commands sequentially on the single warm server.

        Read-only queries run before any command that modifies MODULE.bazel* so
        a stale lockfile/module file cannot invalidate earlier queries. Any step
        that writes .bzl or .MODULE.bazel files waits for buildifier:test to
        finish first so buildifier never reads a half-written file.
        """
        lane_results: dict[str, CheckResult] = {}

        # 1. Read-only queries: safe to run concurrently with detached buildifier:test.
        lane_results["bazel:query-missing-manual-tags"] = _run_named("bazel:query-missing-manual-tags")
        lane_results["bazel:query-missing-kmt-tests"] = _run_named("bazel:query-missing-kmt-tests")

        # Wait for buildifier:test before any check writes .bzl / .MODULE.bazel files.
        buildifier_done.wait()

        # 2. Go tag manifest generator (runs `bazel query` internally; combined with gazelle -mode=diff).
        tag_manifest_step = run_step(
            tmp_dir / "write_tag_manifest.log",
            lambda log_file: run_write_tag_manifest(ctx, log_file),
        )

        # 3. bazel:mod-deps
        lane_results["bazel:mod-deps"] = _run_named("bazel:mod-deps")

        # 4. bazel:mod-tidy (sequential after mod-deps; --lockfile_mode=off never touches MODULE.bazel.lock).
        lane_results["bazel:mod-tidy"] = _run_named("bazel:mod-tidy")

        return lane_results, tag_manifest_step

    with ThreadPoolExecutor(max_workers=4) as pool:
        f_buildifier: Future[CheckResult] = pool.submit(_run_buildifier)
        f_gazelle: Future[_StepRun] = pool.submit(_run_gazelle_detached)
        f_go_mod_tidy: Future[CheckResult] = pool.submit(_run_named, "bazel:run-go-mod-tidy")
        f_bazel_lane: Future[tuple[dict[str, CheckResult], _StepRun]] = pool.submit(_run_bazel_server_lane)

        results_by_name["bazel:run-buildifier-test"] = f_buildifier.result()
        results_by_name["bazel:run-go-mod-tidy"] = f_go_mod_tidy.result()
        gazelle_step = f_gazelle.result()
        lane_results, tag_manifest_step = f_bazel_lane.result()
        results_by_name.update(lane_results)

    results_by_name["bazel:run-gazelle"] = combine_gazelle_steps(
        gazelle_step,
        tag_manifest_step,
        tmp_dir / "bazel_run_gazelle.log",
        scoped_diff_reported=ctx.has_reported_scoped_diff("bazel:run-gazelle"),
    )

    ordered_results = [results_by_name[name] for name in CHECKS]
    unexpected_diff = check_unscoped_git_diff(workspace, tmp_dir, ordered_results)
    if unexpected_diff is not None:
        ordered_results.append(unexpected_diff)
    return ordered_results


def main() -> int:
    apply_linux_cpu_affinity()
    configure_go_cache_env(os.environ)
    workspace = os.getcwd()
    wall_start = time.monotonic()

    with tempfile.TemporaryDirectory(prefix="bazel-lint-") as tmp:
        tmp_dir = Path(tmp)
        build_log = tmp_dir / "bazel_build_tools.log"
        print("Preparing Bazel lint tool launchers...", flush=True)
        launchers, launcher_errors, build_step = generate_launchers(workspace, tmp_dir, build_log)

        build_status = "PASS" if build_step.returncode == 0 else f"FAIL [exit {build_step.returncode}]"
        emit_section(
            sys.stdout,
            "bazel_build_tools",
            f"{build_status} prepare Bazel lint tools ({build_step.duration_s:.1f}s)",
            build_log,
            build_step.start_ts,
            build_step.end_ts,
            collapsed=build_step.returncode == 0,
        )

        print(f"Running {len(CHECKS)} Bazel lint checks in parallel...", flush=True)
        results = run_all_checks(
            workspace,
            launchers,
            tmp_dir,
            launcher_errors=launcher_errors,
        )
        total_wall_s = time.monotonic() - wall_start
        report_rc = emit_report(sys.stdout, results, total_wall_s)
        return report_rc if report_rc != 0 else (1 if build_step.returncode != 0 else 0)


if __name__ == "__main__":
    sys.exit(main())
