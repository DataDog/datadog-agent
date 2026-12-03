#!/usr/bin/env python3
"""Run all Bazel lint checks in one CI job with in-pod parallelism.

Builds the runnable Bazel tool targets once, invokes the detached binaries in
parallel outside the Bazel server lock, and runs Bazel-server checks
sequentially on the single warm server concurrently with those binaries.

All 7 checks run to completion; output is buffered per check and emitted at the
end inside GitLab collapsible log sections (passing checks collapsed first,
failing checks expanded last), followed by a summary and remediation commands.
"""

from __future__ import annotations

import bisect
import contextlib
import json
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

TOOL_TARGETS = (
    "//bazel/buildifier:test",
    "//:gazelle",
    "//:go_mod_tidy_all",
    "//tasks:write_go_tag_manifest",
)

MISSING_MANUAL_TAGS_QUERY = (
    'kind("go_test", rdeps(//test/new-e2e/..., //test/e2e-framework/testing/e2e, 1)) '
    "except attr(tags, manual, //test/new-e2e/...)"
)

REMEDIATIONS = {
    "bazel:mod-deps": "bazel mod deps",
    "bazel:mod-tidy": "bazel mod tidy",
    "bazel:query-missing-manual-tags": 'Add "manual" tags to each of the above locations',
    "bazel:run-buildifier-test": "bazel run //bazel/buildifier",
    "bazel:run-gazelle": "bazel run //:gazelle && dda inv go.write-tag-manifest",
    "bazel:run-go-mod-tidy": "bazel run //:go_mod_tidy_all",
    "bazel:write-test-binaries-bzl": "dda inv new-e2e-tests.write-test-binaries-bzl",
}

CHECK_ORDER = (
    "bazel:mod-deps",
    "bazel:mod-tidy",
    "bazel:query-missing-manual-tags",
    "bazel:run-buildifier-test",
    "bazel:run-gazelle",
    "bazel:run-go-mod-tidy",
    "bazel:write-test-binaries-bzl",
)

_SECTION_ID_RE = re.compile(r"[^A-Za-z0-9_]+")
_ESC = "\x1b"


@dataclass(frozen=True)
class CheckResult:
    name: str
    remediation: str
    returncode: int
    duration_s: float
    start_ts: int
    end_ts: int
    log_path: Path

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

    stream.write("\n==================== Bazel Lint Summary ====================\n")
    name_width = max((len(r.name) for r in results), default=0)
    for result in results:
        status = "PASS" if result.passed else "FAIL"
        suffix = "" if result.passed else f" [exit {result.returncode}]"
        stream.write(f"  {status}  {result.name:<{name_width}}  ({result.duration_s:5.1f}s){suffix}\n")
    stream.write("------------------------------------------------------------\n")
    stream.write(f"{len(passed)}/{len(results)} passed, {len(failed)} failed (wall-clock: {total_wall_s:.1f}s)\n")

    if failed:
        stream.write("\n💡 To fix the above problem(s), please consider applying the following remediation:\n")
        for result in failed:
            stream.write(f"  - {result.name}:\n")
            stream.write(f"      {result.remediation}\n")

    stream.flush()
    return 0 if not failed else 1


def parse_cpu_limit(limit: str) -> int | None:
    """Parse KUBERNETES_CPU_LIMIT (e.g. '16', '8000m', '1500m') into a positive CPU count."""
    value = limit.strip()
    if not value:
        return None
    try:
        cpus = float(value[:-1]) / 1000 if value.endswith("m") else float(value)
    except ValueError:
        return None
    return max(1, math.ceil(cpus)) if cpus > 0 else None


def compute_linux_cpu_affinity(
    limit: str | None,
    allowed_cpus: Sequence[int],
    pivot_cpu: int,
    cgroup_cpu_max: str | None,
) -> list[int] | None:
    """Match tools/bazel CPU pinning when Kubernetes cgroup quota is disabled on Linux.

    Returns the rotated CPU list to pin to, or None if pinning should not be applied.
    """
    if not limit or not allowed_cpus:
        return None
    quota = (cgroup_cpu_max or "max").split()[0] if (cgroup_cpu_max or "").strip() else "max"
    if quota != "max":
        return None
    max_cpus = parse_cpu_limit(limit)
    if max_cpus is None:
        return None
    allowed = sorted(allowed_cpus)
    idx = bisect.bisect_left(allowed, pivot_cpu)
    return (allowed[idx:] + allowed[:idx])[:max_cpus]


def _read_current_cpu() -> int:
    """Return this process's last executed CPU from /proc/self/stat (field 39), or 0."""
    try:
        stat_text = Path("/proc/self/stat").read_text(encoding="utf-8")
        # Field 2 (comm) may contain spaces/parentheses; everything after the last ')' starts at field 3.
        after_comm = stat_text.rsplit(")", 1)[1].split()
        # Field 39 (1-indexed processor) is index 36 relative to field 3.
        return int(after_comm[36])
    except (OSError, IndexError, ValueError):
        return 0


def apply_linux_cpu_affinity(
    *,
    system: str | None = None,
    env: Mapping[str, str] | None = None,
    cgroup_path: Path = Path("/sys/fs/cgroup/cpu.max"),
    get_affinity: Callable[[int], set[int]] | None = None,
    set_affinity: Callable[[int, Sequence[int]], None] | None = None,
    get_pivot_cpu: Callable[[], int] = _read_current_cpu,
) -> list[int] | None:
    """Pin this process (and inherited child processes) to KUBERNETES_CPU_LIMIT CPUs on Linux.

    Mirrors tools/bazel so detached binaries (buildifier, gazelle, go_mod_tidy_all)
    respect the same CPU cap on Datadog's k8s runners where cgroup cpu.max is 'max'.
    """
    if (system if system is not None else platform.system()) != "Linux":
        return None
    env_map = os.environ if env is None else env
    limit = env_map.get("KUBERNETES_CPU_LIMIT")
    if not limit:
        return None
    get_aff = get_affinity if get_affinity is not None else getattr(os, "sched_getaffinity", None)
    set_aff = set_affinity if set_affinity is not None else getattr(os, "sched_setaffinity", None)
    if get_aff is None or set_aff is None:
        return None

    try:
        cgroup_cpu_max: str | None = cgroup_path.read_text(encoding="utf-8")
    except OSError:
        cgroup_cpu_max = "max"

    selected = compute_linux_cpu_affinity(limit, sorted(get_aff(0)), get_pivot_cpu(), cgroup_cpu_max)
    if selected is None:
        return None
    try:
        set_aff(0, selected)
    except OSError as exc:
        print(f"WARNING: failed to apply Linux CPU affinity ({selected}): {exc}", file=sys.stderr, flush=True)
        return None
    return selected


def detached_env(
    base_env: Mapping[str, str],
    workspace: str,
    execroot: str,
    runfiles_dir: str,
) -> dict[str, str]:
    """Build the environment expected by a Bazel-built executable run outside `bazel run`."""
    env = dict(base_env)
    # buildifier_test switches to sandbox-test mode if TEST_WORKSPACE is set.
    env.pop("TEST_WORKSPACE", None)
    # Match tools/bazel so detached nested Bazel calls re-enter tools/bazel cleanly.
    env.pop("BAZEL_REAL", None)
    env.pop("BAZELISK_SKIP_WRAPPER", None)

    env["BUILD_WORKSPACE_DIRECTORY"] = workspace
    env["BUILD_WORKING_DIRECTORY"] = workspace
    env["BUILD_EXECROOT"] = execroot
    env["RUNFILES_DIR"] = runfiles_dir
    # Mirror .bazelrc --run_env entries since we bypass `bazel run`.
    env["GOTOOLCHAIN"] = "local"
    env["RULES_PYTHON_ADDITIONAL_INTERPRETER_ARGS"] = "-I"

    # Mirror tools/bazel Go cache setup so go_mod_tidy_all hits the CI cache.
    xdg_cache = env.get("XDG_CACHE_HOME")
    if xdg_cache:
        env["GOCACHE"] = os.path.join(xdg_cache, "go-build")
        env["GOMODCACHE"] = os.path.join(xdg_cache, "go", "mod")

    return env


def run_step(log_path: Path, fn: Callable[[TextIO], int]) -> _StepRun:
    """Execute one step, buffering its output to `log_path` and recording timing."""
    start_ts = int(time.time())
    t0 = time.monotonic()
    with log_path.open("w", encoding="utf-8", errors="replace") as log_file:
        try:
            rc = fn(log_file)
        except Exception as exc:
            log_file.write(f"ERROR: unhandled exception: {exc}\n")
            rc = 1
    duration_s = time.monotonic() - t0
    end_ts = max(start_ts, int(time.time()))
    return _StepRun(returncode=rc, duration_s=duration_s, start_ts=start_ts, end_ts=end_ts, log_path=log_path)


def run_cmd(
    cmd: Sequence[str],
    *,
    cwd: str,
    env: Mapping[str, str] | None,
    log_file: TextIO,
) -> int:
    log_file.flush()
    proc = subprocess.run(cmd, cwd=cwd, env=env, stdout=log_file, stderr=subprocess.STDOUT, check=False)
    return proc.returncode


def run_cmd_and_diff(
    cmd: Sequence[str],
    diff_paths: Sequence[str],
    *,
    cwd: str,
    env: Mapping[str, str] | None,
    log_file: TextIO,
    git_cwd: str | None = None,
) -> int:
    """Run a generator command, then fail if `git diff --exit-code` finds changes in `diff_paths`."""
    rc = run_cmd(cmd, cwd=cwd, env=env, log_file=log_file)
    if rc != 0:
        return rc
    return run_cmd(
        ["git", "diff", "--exit-code", "--", *diff_paths],
        cwd=git_cwd or cwd,
        env=env,
        log_file=log_file,
    )


def run_query_missing_manual_tags(
    *,
    workspace: str,
    env: Mapping[str, str] | None,
    log_file: TextIO,
) -> int:
    """Fail if any e2e go_test target is missing the `manual` tag."""
    proc = subprocess.run(
        ["bazel", "query", MISSING_MANUAL_TAGS_QUERY, "--output=location"],
        cwd=workspace,
        env=env,
        capture_output=True,
        text=True,
        encoding="utf-8",
        errors="replace",
        check=False,
    )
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


def parse_bep_succeeded_targets(bep_path: Path) -> set[str]:
    """Return normalized labels of targets that reported completed.success=true in BEP JSON."""
    succeeded: set[str] = set()
    if not bep_path.exists():
        return succeeded
    try:
        with bep_path.open("r", encoding="utf-8", errors="replace") as f:
            for line in f:
                line = line.strip()
                if not line:
                    continue
                try:
                    event = json.loads(line)
                except ValueError:
                    continue
                target_id = event.get("id", {}).get("targetCompleted")
                if target_id and not target_id.get("aspect") and event.get("completed", {}).get("success") is True:
                    label = target_id.get("label", "")
                    if label:
                        succeeded.add(label.lstrip("@"))
    except OSError:
        return set()
    return succeeded


def build_and_resolve_tools(
    workspace: str,
    log_path: Path,
    targets: Sequence[str] = TOOL_TARGETS,
) -> tuple[str, dict[str, str], _StepRun]:
    """Batch-build runnable tool targets with --keep_going and resolve whichever targets built cleanly."""
    execroot = ""
    executables: dict[str, str] = {}
    bep_path = log_path.with_suffix(".bep.json")

    def _build(log_file: TextIO) -> int:
        nonlocal execroot, executables
        build_rc = run_cmd(
            [
                "bazel",
                "build",
                "--keep_going",
                "--build_runfile_links",
                f"--build_event_json_file={bep_path}",
                *targets,
            ],
            cwd=workspace,
            env=None,
            log_file=log_file,
        )

        # When build_rc == 0 every requested target succeeded; on partial failure use BEP
        # so we only resolve targets that actually succeeded in this build (never stale outputs).
        built_targets = (
            list(targets) if build_rc == 0 else [t for t in targets if t in parse_bep_succeeded_targets(bep_path)]
        )
        if not built_targets:
            return build_rc or 1

        info = subprocess.run(
            ["bazel", "info", "execution_root"],
            cwd=workspace,
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            check=False,
        )
        if info.stderr:
            log_file.write(info.stderr)
        if info.returncode != 0:
            return build_rc or info.returncode
        execroot = info.stdout.strip()

        query_expr = "set(" + " ".join(built_targets) + ")"
        cquery = subprocess.run(
            [
                "bazel",
                "cquery",
                "--keep_going",
                query_expr,
                "--output=starlark",
                '--starlark:expr="{}\t{}".format(target.label, target.files_to_run.executable.path)',
            ],
            cwd=workspace,
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            check=False,
        )
        if cquery.stderr:
            log_file.write(cquery.stderr)
        if cquery.returncode not in (0, 3):
            if cquery.stdout:
                log_file.write(cquery.stdout)
            return build_rc or cquery.returncode

        built_set = set(built_targets)
        for line in cquery.stdout.splitlines():
            if "\t" not in line:
                continue
            label, rel_path = line.split("\t", 1)
            normalized = label.lstrip("@")
            candidate = os.path.join(execroot, rel_path)
            if normalized in built_set and os.path.exists(candidate):
                executables[normalized] = candidate

        missing = [t for t in targets if t not in executables]
        if missing:
            log_file.write(f"ERROR: failed to build or resolve executables for: {', '.join(missing)}\n")
            return build_rc or 1
        return build_rc

    step = run_step(log_path, _build)
    return execroot, executables, step


def combine_gazelle_steps(
    gazelle_step: _StepRun,
    tag_manifest_step: _StepRun,
    combined_log: Path,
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
        remediation=REMEDIATIONS["bazel:run-gazelle"],
        returncode=rc,
        duration_s=duration_s,
        start_ts=start_ts,
        end_ts=end_ts,
        log_path=combined_log,
    )


def resolve_runfiles_cwd(exe: str, execroot: str) -> str | None:
    """Resolve and verify a usable runfiles repository subtree for a detached Bazel executable.

    Returns <exe>.runfiles/<repo_dir> only when the materialized runfiles tree is
    present and usable (never falling back to bare .runfiles or the workspace checkout,
    which breaks launchers like bazel/rules/go_shim/template.sh that resolve relative
    paths from $OLDPWD). Returns None when the caller should fall back to bazel run.
    """
    runfiles_dir = f"{exe}.runfiles"
    if not os.path.isdir(runfiles_dir):
        return None
    real_exe = os.path.realpath(exe)

    manifest_found = False
    for manifest in (Path(runfiles_dir) / "MANIFEST", Path(f"{exe}.runfiles_manifest")):
        if not manifest.is_file():
            continue
        manifest_found = True
        exe_rel_path: str | None = None
        repo_samples: dict[str, str] = {}
        try:
            with manifest.open("r", encoding="utf-8", errors="replace") as f:
                for raw_line in f:
                    line = raw_line.rstrip("\r\n")
                    if " " not in line:
                        continue
                    rel_path, target_path = line.split(" ", 1)
                    if "/" in rel_path and target_path:
                        repo = rel_path.split("/", 1)[0]
                        if repo and repo not in repo_samples:
                            repo_samples[repo] = rel_path
                    if exe_rel_path is None and (target_path == exe or os.path.realpath(target_path) == real_exe):
                        exe_rel_path = rel_path
        except OSError:
            return None

        if not exe_rel_path or "/" not in exe_rel_path:
            return None
        repo_dir = exe_rel_path.split("/", 1)[0]
        candidate = os.path.join(runfiles_dir, repo_dir)
        if not os.path.isdir(candidate):
            return None
        # Verify the executable link and each referenced repo subtree exist on disk
        # (catches manifest-only layouts and empty or partial .runfiles trees).
        if not os.path.exists(os.path.join(runfiles_dir, exe_rel_path)):
            return None
        for sample_rel in repo_samples.values():
            if not os.path.exists(os.path.join(runfiles_dir, sample_rel)):
                return None
        return candidate

    if manifest_found:
        return None

    execroot_repo = os.path.basename(execroot.rstrip(os.sep))
    if execroot_repo:
        candidate = os.path.join(runfiles_dir, execroot_repo)
        if os.path.isdir(candidate):
            try:
                if any(os.scandir(candidate)):
                    return candidate
            except OSError:
                return None
    return None


def _run_bazel_fallback(
    target: str,
    args: Sequence[str],
    *,
    workspace: str,
    log_file: TextIO,
    diff_paths: Sequence[str] | None = None,
    bazel_lock: threading.Lock | None = None,
) -> int:
    cmd = ["bazel", "run", target]
    if args:
        cmd.extend(["--", *args])
    lock_ctx = bazel_lock if bazel_lock is not None else contextlib.nullcontext()
    with lock_ctx:
        rc = run_cmd(cmd, cwd=workspace, env=None, log_file=log_file)
    if rc != 0 or not diff_paths:
        return rc
    return run_cmd(
        ["git", "diff", "--exit-code", "--", *diff_paths],
        cwd=workspace,
        env=None,
        log_file=log_file,
    )


def run_detached_binary(
    exe: str,
    args: Sequence[str],
    *,
    workspace: str,
    execroot: str,
    log_file: TextIO,
    diff_paths: Sequence[str] | None = None,
    target: str | None = None,
    bazel_lock: threading.Lock | None = None,
) -> int:
    runfiles_dir = f"{exe}.runfiles"
    cwd = resolve_runfiles_cwd(exe, execroot)
    if cwd is None:
        if target is None:
            log_file.write(f"ERROR: usable runfiles tree not found for {exe} and no Bazel fallback target provided.\n")
            return 1
        log_file.write(f"INFO: usable runfiles tree not found for {exe}; falling back to bazel run {target}.\n")
        return _run_bazel_fallback(
            target,
            args,
            workspace=workspace,
            log_file=log_file,
            diff_paths=diff_paths,
            bazel_lock=bazel_lock,
        )
    env = detached_env(os.environ, workspace, execroot, runfiles_dir)
    cmd = [exe, *args]
    if diff_paths:
        return run_cmd_and_diff(cmd, diff_paths, cwd=cwd, env=env, log_file=log_file, git_cwd=workspace)
    return run_cmd(cmd, cwd=cwd, env=env, log_file=log_file)


def _to_result(name: str, step: _StepRun) -> CheckResult:
    return CheckResult(
        name=name,
        remediation=REMEDIATIONS[name],
        returncode=step.returncode,
        duration_s=step.duration_s,
        start_ts=step.start_ts,
        end_ts=step.end_ts,
        log_path=step.log_path,
    )


def _build_failed_step(
    target: str,
    log_path: Path,
    build_rc: int,
) -> _StepRun:
    """Record a failed step with a pointer to the build section (without duplicating build logs)."""
    now = int(time.time())
    with log_path.open("w", encoding="utf-8", errors="replace") as out:
        out.write(
            f"Blocked: failed to build {target}. See the 'bazel_build_tools' section above for build diagnostics.\n"
        )
    return _StepRun(returncode=build_rc or 1, duration_s=0.0, start_ts=now, end_ts=now, log_path=log_path)


def run_all_checks(
    workspace: str,
    execroot: str,
    executables: Mapping[str, str],
    tmp_dir: Path,
    *,
    build_rc: int = 0,
) -> list[CheckResult]:
    """Execute all 7 Bazel lint checks with safe in-pod parallelism."""
    buildifier_done = threading.Event()
    # Serializes Bazel server access if any detached tool falls back to bazel run.
    bazel_lock = threading.Lock()
    results_by_name: dict[str, CheckResult] = {}

    def _run_tool_step(
        target: str,
        args: Sequence[str],
        log_name: str,
        *,
        diff_paths: Sequence[str] | None = None,
        uses_bazel_server: bool = False,
    ) -> _StepRun:
        log_path = tmp_dir / log_name
        exe = executables.get(target)
        if not exe:
            return _build_failed_step(target, log_path, build_rc)

        def _invoke(log_file: TextIO) -> int:
            if uses_bazel_server:
                with bazel_lock:
                    return run_detached_binary(
                        exe,
                        args,
                        workspace=workspace,
                        execroot=execroot,
                        log_file=log_file,
                        diff_paths=diff_paths,
                        target=target,
                    )
            return run_detached_binary(
                exe,
                args,
                workspace=workspace,
                execroot=execroot,
                log_file=log_file,
                diff_paths=diff_paths,
                target=target,
                bazel_lock=bazel_lock,
            )

        return run_step(log_path, _invoke)

    def _run_buildifier() -> CheckResult:
        try:
            step = _run_tool_step("//bazel/buildifier:test", (), "bazel_run_buildifier_test.log")
        finally:
            buildifier_done.set()
        return _to_result("bazel:run-buildifier-test", step)

    def _run_gazelle_diff() -> _StepRun:
        return _run_tool_step("//:gazelle", ("-mode=diff",), "gazelle_diff.log")

    def _run_go_mod_tidy() -> CheckResult:
        step = _run_tool_step("//:go_mod_tidy_all", ("-diff",), "bazel_run_go_mod_tidy.log")
        return _to_result("bazel:run-go-mod-tidy", step)

    def _run_bazel_server_lane() -> tuple[dict[str, CheckResult], _StepRun]:
        """Run all Bazel-server commands sequentially on the single warm server.

        Read-only queries run before any command that modifies MODULE.bazel* so
        a stale lockfile/module file cannot invalidate earlier queries. Any step
        that writes .bzl or .MODULE.bazel files waits for buildifier:test to
        finish first so buildifier never reads a half-written file.
        """
        lane_results: dict[str, CheckResult] = {}

        def _with_bazel_lock(fn: Callable[[TextIO], int]) -> Callable[[TextIO], int]:
            def _wrapped(log_file: TextIO) -> int:
                with bazel_lock:
                    return fn(log_file)

            return _wrapped

        # 1. Read-only query: safe to run concurrently with detached buildifier:test.
        # Release bazel_lock before buildifier_done.wait() so a bazel-run fallback for
        # buildifier:test cannot deadlock against this lane.
        step = run_step(
            tmp_dir / "bazel_query_missing_manual_tags.log",
            _with_bazel_lock(
                lambda log_file: run_query_missing_manual_tags(workspace=workspace, env=None, log_file=log_file)
            ),
        )
        lane_results["bazel:query-missing-manual-tags"] = _to_result("bazel:query-missing-manual-tags", step)

        # Wait for buildifier:test before any check writes .bzl / .MODULE.bazel files.
        buildifier_done.wait()

        # 2. test_binaries.bzl generator (runs `bazel query` internally).
        step = run_step(
            tmp_dir / "bazel_write_test_binaries_bzl.log",
            _with_bazel_lock(
                lambda log_file: run_cmd_and_diff(
                    ["dda", "inv", "--", "-e", "new-e2e-tests.write-test-binaries-bzl"],
                    ["test/new-e2e/tests/test_binaries.bzl"],
                    cwd=workspace,
                    env=None,
                    log_file=log_file,
                )
            ),
        )
        lane_results["bazel:write-test-binaries-bzl"] = _to_result("bazel:write-test-binaries-bzl", step)

        # 3. Go tag manifest generator (runs `bazel query` internally; combined with gazelle -mode=diff).
        tag_manifest_step = _run_tool_step(
            "//tasks:write_go_tag_manifest",
            (),
            "write_tag_manifest.log",
            diff_paths=("bazel/go_tags/closure_tags.bzl",),
            uses_bazel_server=True,
        )

        # 4. bazel:mod-deps
        # Why not `bazel mod deps --lockfile_mode=error`:
        # 1. `bazel` servers on persistent runners cache non-local repository rules, causing stale checks (#incident-46079),
        # 2. `--lockfile_mode=error` doesn't print discrepancies exhaustively, especially on rules_* lock files.
        #
        # Instead:
        # 1. use `--lockfile_mode=refresh` to forcibly re-evaluate non-local repository rules,
        # 2. use `git diff --exit-code` scoped to MODULE.bazel.lock to still fail while printing them exhaustively.
        step = run_step(
            tmp_dir / "bazel_mod_deps.log",
            _with_bazel_lock(
                lambda log_file: run_cmd_and_diff(
                    ["bazel", "mod", "deps", "--lockfile_mode=refresh"],
                    ["MODULE.bazel.lock"],
                    cwd=workspace,
                    env=None,
                    log_file=log_file,
                )
            ),
        )
        lane_results["bazel:mod-deps"] = _to_result("bazel:mod-deps", step)

        # 5. bazel:mod-tidy (sequential after mod-deps; --lockfile_mode=off never touches MODULE.bazel.lock).
        step = run_step(
            tmp_dir / "bazel_mod_tidy.log",
            _with_bazel_lock(
                lambda log_file: run_cmd_and_diff(
                    ["bazel", "mod", "tidy", "--lockfile_mode=off"],
                    ["MODULE.bazel", ":(glob)**/*.MODULE.bazel"],
                    cwd=workspace,
                    env=None,
                    log_file=log_file,
                )
            ),
        )
        lane_results["bazel:mod-tidy"] = _to_result("bazel:mod-tidy", step)

        return lane_results, tag_manifest_step

    with ThreadPoolExecutor(max_workers=4) as pool:
        f_buildifier: Future[CheckResult] = pool.submit(_run_buildifier)
        f_gazelle: Future[_StepRun] = pool.submit(_run_gazelle_diff)
        f_go_mod_tidy: Future[CheckResult] = pool.submit(_run_go_mod_tidy)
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
    )

    return [results_by_name[name] for name in CHECK_ORDER]


def main() -> int:
    apply_linux_cpu_affinity()
    workspace = os.getcwd()
    wall_start = time.monotonic()

    with tempfile.TemporaryDirectory(prefix="bazel-lint-") as tmp:
        tmp_dir = Path(tmp)
        build_log = tmp_dir / "bazel_build_tools.log"
        print("Building Bazel lint tools...", flush=True)
        execroot, executables, build_step = build_and_resolve_tools(workspace, build_log)

        build_status = "PASS" if build_step.returncode == 0 else f"FAIL [exit {build_step.returncode}]"
        emit_section(
            sys.stdout,
            "bazel_build_tools",
            f"{build_status} build Bazel lint tools ({build_step.duration_s:.1f}s)",
            build_log,
            build_step.start_ts,
            build_step.end_ts,
            collapsed=build_step.returncode == 0,
        )

        print(f"Running {len(CHECK_ORDER)} Bazel lint checks in parallel...", flush=True)
        results = run_all_checks(
            workspace,
            execroot,
            executables,
            tmp_dir,
            build_rc=build_step.returncode,
        )
        total_wall_s = time.monotonic() - wall_start
        report_rc = emit_report(sys.stdout, results, total_wall_s)
        return report_rc if report_rc != 0 else (1 if build_step.returncode != 0 else 0)


if __name__ == "__main__":
    sys.exit(main())
