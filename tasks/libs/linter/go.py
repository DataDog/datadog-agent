"""Linting-related tasks for go files"""

from __future__ import annotations

import os
import posixpath
import subprocess
from pathlib import Path

from invoke.exceptions import Exit

from tasks.build_tags import compute_build_tags_for_flavor
from tasks.flavor import AgentFlavor
from tasks.go import run_golangci_lint
from tasks.gotest import get_go_module
from tasks.libs.build.bazel import bazel
from tasks.libs.common.utils import join_command
from tasks.modules import GoModule, get_module_by_path
from tasks.schema.generate import codegen as schema_codegen
from tasks.test_core import LintResult


def validate_golangci_config(config_path: Path) -> None:
    """Validate a golangci-lint configuration's YAML/schema and enabled linters.

    `golangci-lint config verify` checks YAML syntax and JSON schema (rejecting
    unsupported settings), while `golangci-lint linters` resolves enabled linter
    names (rejecting unknown linters). Running both fails closed even when a
    diff touches no Go packages.
    """
    if not config_path.is_file():
        raise Exit(f"Diff lint config missing: {config_path}", code=1)

    config_arg = config_path.as_posix()
    for subcmd in (("config", "verify"), ("linters",)):
        res = bazel(
            "run",
            "//internal/tools:golangci-lint",
            "--",
            *subcmd,
            "-c",
            config_arg,
            capture_output=True,
            capture_stderr=True,
            ignore_errors=True,
        )
        assert isinstance(res, subprocess.CompletedProcess)
        if res.returncode != 0:
            detail = (res.stderr or res.stdout).strip()
            msg = f"Invalid golangci-lint config {config_path} ({' '.join(subcmd)} failed with exit {res.returncode})"
            if detail:
                msg = f"{msg}:\n{detail}"
            raise Exit(msg, code=1)


def get_diff_lint_modules(ctx, base_rev: str, build_tags: list[str] | None = None) -> list[GoModule]:
    """Discover modified Go packages against `base_rev` without dropping nested packages.

    Unlike `get_modified_packages()`, this uses the exact `base_rev` supplied to
    `golangci-lint --new-from-rev` and preserves every modified package directory
    (no `clean_nested_paths` collapsing) so non-recursive linting checks both
    parent and child packages when both change in the same diff.
    """
    diff_cmd = join_command(["git", "diff", "--name-only", "--diff-filter=AM", "--no-renames", base_rev])
    diff_res = ctx.run(diff_cmd, hide=True)
    modified_go_files = [
        f"./{Path(line.strip()).as_posix()}" for line in diff_res.stdout.splitlines() if line.strip().endswith(".go")
    ]
    if not modified_go_files:
        return []

    modules_to_lint: dict[Path, GoModule] = {}
    seen_dirs: set[str] = set()

    for modified_file in modified_go_files:
        pkg_dir = os.path.dirname(modified_file)
        if pkg_dir in seen_dirs or not os.path.isdir(pkg_dir):
            continue
        seen_dirs.add(pkg_dir)

        best_module_path = Path(get_go_module(modified_file))
        module = get_module_by_path(best_module_path)
        if module is None or not module.should_test():
            continue

        targeted = False
        for target in module.lint_targets:
            target_path = posixpath.normpath(posixpath.join(best_module_path.as_posix(), target))
            if modified_file.startswith(f"./{target_path}/") or (target_path == "." and modified_file.startswith("./")):
                targeted = True
                break
        if not targeted:
            continue

        if build_tags:
            command = join_command(["go", "list", "-tags", ",".join(build_tags), pkg_dir])
            res = ctx.run(command, hide=True, warn=True)
            if res.stderr and (
                "matched no packages" in res.stderr or "build constraints exclude all Go files" in res.stderr
            ):
                continue

        relative_target = "./" + os.path.relpath(pkg_dir, best_module_path).replace(os.sep, "/")
        if best_module_path in modules_to_lint:
            if relative_target not in modules_to_lint[best_module_path].lint_targets:
                modules_to_lint[best_module_path].lint_targets.append(relative_target)
        else:
            modules_to_lint[best_module_path] = GoModule(
                best_module_path.as_posix(),
                test_targets=[relative_target],
                lint_targets=[relative_target],
            )

    for mod in modules_to_lint.values():
        mod.lint_targets.sort()

    return list(modules_to_lint.values())


def run_lint_go(
    ctx,
    modules=None,
    flavor=None,
    build="lint",
    build_tags=None,
    build_include=None,
    build_exclude=None,
    rtloader_root=None,
    cpus=None,
    timeout=None,
    golangci_lint_kwargs="",
    headless_mode=False,
    verbose=False,
    recursive=True,
):
    linter_tags = build_tags or compute_build_tags_for_flavor(
        flavor=flavor,
        build=build,
        build_include=build_include,
        build_exclude=build_exclude,
    )

    lint_result, execution_times = lint_flavor(
        ctx,
        modules=modules,
        flavor=flavor,
        build_tags=linter_tags,
        rtloader_root=rtloader_root,
        concurrency=cpus,
        timeout=timeout,
        golangci_lint_kwargs=golangci_lint_kwargs,
        headless_mode=headless_mode,
        verbose=verbose,
        recursive=recursive,
    )

    return lint_result, execution_times


def lint_flavor(
    ctx,
    modules: list[GoModule],
    flavor: AgentFlavor,
    build_tags: list[str],
    rtloader_root: bool,
    concurrency: int,
    timeout=None,
    golangci_lint_kwargs: str = "",
    headless_mode: bool = False,
    verbose: bool = False,
    recursive: bool = True,
):
    """Runs linters for given flavor, build tags, and modules."""

    # TODO: remove once Bazel is used to build the Agent
    schema_codegen(ctx)

    # Compute full list of targets to run linters against
    targets = []
    for module in modules:
        # FIXME: Linters also use the `should_test()` condition. Is this expected?
        if not module.should_test():
            continue
        for target in module.lint_targets:
            target_path = posixpath.normpath(posixpath.join(module.path, target))
            if not target_path.startswith('./'):
                target_path = f"./{target_path}"
            targets.append(target_path)

    result = LintResult('.')

    lint_results, execution_times = run_golangci_lint(
        ctx,
        base_path=result.path,
        targets=targets,
        rtloader_root=rtloader_root,
        build_tags=build_tags,
        concurrency=concurrency,
        timeout=timeout,
        golangci_lint_kwargs=golangci_lint_kwargs,
        headless_mode=headless_mode,
        verbose=verbose,
        recursive=recursive,
    )
    for lint_result in lint_results:
        result.lint_outputs.append(lint_result)
        if lint_result.returncode != 0:
            result.failed = True

    return result, execution_times
