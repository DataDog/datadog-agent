"""Module regrouping all invoke tasks used for linting the `datadog-agent` repo."""

from __future__ import annotations

import os
import re
import shlex
import sys
from collections import defaultdict
from fnmatch import fnmatch
from glob import glob
from pathlib import Path

import yaml
from invoke.exceptions import Exit
from invoke.tasks import task

from tasks.build_tags import UNIT_TEST_TAGS, compute_build_tags_for_flavor
from tasks.devcontainer import run_on_devcontainer
from tasks.flavor import AgentFlavor
from tasks.libs.ciproviders.ci_config import CILintersConfig
from tasks.libs.ciproviders.github_api import GithubAPI
from tasks.libs.ciproviders.gitlab_api import (
    full_config_get_all_leaf_jobs,
    full_config_get_all_stages,
)
from tasks.libs.common.check_tools_version import check_tools_version
from tasks.libs.common.color import Color, color_message
from tasks.libs.common.constants import GITHUB_REPO_NAME
from tasks.libs.common.git import (
    get_ancestor_base_branch,
    get_common_ancestor,
    get_default_branch,
    get_file_modifications,
    get_staged_files,
)
from tasks.libs.common.utils import gitlab_section, is_pr_context, running_in_ci
from tasks.libs.linter.e2e_internet_access import (
    REGISTRY_PATH,
    REPO_ROOT,
    Registry,
    normalize_paths,
    scan,
    select_scope,
)
from tasks.libs.linter.gitlab import (
    ALL_GITLABCI_SUBLINTERS,
    PREPUSH_GITLABCI_SUBLINTERS,
    _gitlab_ci_jobs_codeowners_lint,
    check_change_paths_exist_gitlab_ci_jobs,
    check_change_paths_valid_gitlab_ci_jobs,
    check_needs_rules_gitlab_ci_jobs,
    check_owners_gitlab_ci_jobs,
    gitlabci_lint_task_template,
    lint_and_test_gitlab_ci_config,
    list_get_parameter_calls,
    load_or_generate_gitlab_ci_configs,
    shellcheck_gitlab_ci_jobs,
)
from tasks.libs.linter.gitlab_exceptions import (
    FailureLevel,
    GitlabLintFailure,
    MultiGitlabLintFailure,
    SingleGitlabLintFailure,
)
from tasks.libs.linter.go import get_diff_lint_modules, run_lint_go, validate_golangci_config
from tasks.libs.linter.shell import DEFAULT_SHELLCHECK_EXCLUDES, shellcheck_linter
from tasks.libs.owners.parsing import read_owners
from tasks.libs.types.copyright import CopyrightLinter, LintFailure
from tasks.test_core import process_input_args, process_result
from tasks.update_go import _update_go_mods, _update_references


# === GO === #
@task(iterable=['flavors'])
@run_on_devcontainer
def go(
    ctx,
    module=None,
    targets=None,
    flavor=None,
    build="lint",
    build_tags=None,
    build_include=None,
    build_exclude=None,
    rtloader_root=None,
    cpus=None,
    timeout: int | None = None,
    golangci_lint_kwargs="",
    headless_mode=False,
    only_modified_packages=False,
    verbose=False,
    run_on=None,  # noqa: U100, F841. Used by the run_on_devcontainer decorator
    debug=False,
):
    """Runs go linters on the given module and targets.

    A module should be provided as the path to one of the go modules in the repository.

    Targets should be provided as a comma-separated list of relative paths within the given module.
    If targets are provided but no module is set, the main module (".") is used.

    If no module or target is set the tests are run against all modules and targets.

    Args:
        timeout: Number of minutes after which the linter should time out.
        headless_mode: Allows you to output the result in a single json file.
        debug: prints the go version to help debugging lint discrepancies between versions.

    Example invokation:
        $ dda inv linter.go --targets=./pkg/collector/check,./pkg/aggregator
        $ dda inv linter.go --module=.
    """

    check_tools_version(ctx, ['go'], debug=debug)

    # Compute the tags golangci-lint will run with once, and hand them to package
    # discovery too: a modified package whose files are all excluded by them has
    # to be skipped, or it reaches golangci-lint as an explicit target and fails
    # with "build constraints exclude all Go files".
    linter_tags = build_tags or compute_build_tags_for_flavor(
        flavor=AgentFlavor[flavor] if flavor else AgentFlavor.base,
        build=build,
        build_include=build_include,
        build_exclude=build_exclude,
    )
    if isinstance(linter_tags, str):  # --build-tags is a comma-separated CLI string
        linter_tags = linter_tags.split(",")

    modules, flavor = process_input_args(
        ctx,
        module,
        targets,
        flavor,
        headless_mode,
        build_tags=linter_tags + list(UNIT_TEST_TAGS),
        only_modified_packages=only_modified_packages,
        lint=True,
    )

    if not modules:
        print(color_message("No modules to lint", "yellow"))
        return

    lint_result, execution_times = run_lint_go(
        ctx=ctx,
        modules=modules,
        flavor=flavor,
        build=build,
        build_tags=linter_tags,
        build_include=build_include,
        build_exclude=build_exclude,
        rtloader_root=rtloader_root,
        cpus=cpus,
        timeout=timeout,
        golangci_lint_kwargs=golangci_lint_kwargs,
        headless_mode=headless_mode,
        verbose=verbose,
        recursive=not only_modified_packages,  # Disable recursive linting when only modified packages is enabled, to avoid linting a package and all its subpackages
    )

    if not headless_mode:
        with gitlab_section('Linter execution time'):
            print(color_message('Execution time summary:', 'bold'))
            for e in execution_times:
                print(f'- {e.name}: {e.duration:.1f}s')

    with gitlab_section('Linter failures'):
        success = process_result(flavor=flavor, result=lint_result)

    if success:
        if not headless_mode:
            print(color_message("All linters passed", "green"))
    else:
        # Exit if any of the modules failed on any phase
        raise Exit(code=1)


GO_DIFF_LINT_CONFIG = Path("internal/tools/lint-controls/golangci-diff.yml")


@task
@run_on_devcontainer
def go_diff(
    ctx,
    base_rev=None,
    module=None,
    targets=None,
    flavor=None,
    build="lint",
    build_tags=None,
    build_include=None,
    build_exclude=None,
    rtloader_root=None,
    cpus=None,
    timeout: int | None = None,
    golangci_lint_kwargs="",
    headless_mode=False,
    verbose=False,
    run_on=None,  # noqa: U100, F841. Used by the run_on_devcontainer decorator
    debug=False,
):
    """Runs diff-scoped Go linters on newly added or modified lines against the base branch.

    Uses `internal/tools/lint-controls/golangci-diff.yml` so rules graduated from
    `codereview_guideline.md` apply to new code without failing on legacy sites.
    """
    validate_golangci_config(GO_DIFF_LINT_CONFIG)

    if base_rev is None:
        base_branch = get_ancestor_base_branch()
        base_rev = get_common_ancestor(ctx, "HEAD", f"origin/{base_branch}")
    if not base_rev or not base_rev.strip():
        print(color_message("Failed to resolve base revision for diff-scoped Go lint", "red"), file=sys.stderr)
        raise Exit(code=1)
    resolved_base_rev = base_rev.strip()

    diff_kwargs = f"-c {GO_DIFF_LINT_CONFIG.as_posix()} --new-from-rev={resolved_base_rev}"
    if golangci_lint_kwargs:
        diff_kwargs = f"{diff_kwargs} {golangci_lint_kwargs}"

    if module is not None or targets is not None:
        go(
            ctx,
            module=module,
            targets=targets,
            flavor=flavor,
            build=build,
            build_tags=build_tags,
            build_include=build_include,
            build_exclude=build_exclude,
            rtloader_root=rtloader_root,
            cpus=cpus,
            timeout=timeout,
            golangci_lint_kwargs=diff_kwargs,
            headless_mode=headless_mode,
            only_modified_packages=False,
            verbose=verbose,
            debug=debug,
        )
        return

    check_tools_version(ctx, ['go'], debug=debug)
    selected_flavor = AgentFlavor[flavor] if flavor else AgentFlavor.base
    linter_tags = build_tags or compute_build_tags_for_flavor(
        flavor=selected_flavor,
        build=build,
        build_include=build_include,
        build_exclude=build_exclude,
    )
    if isinstance(linter_tags, str):
        linter_tags = linter_tags.split(",")

    modules = get_diff_lint_modules(ctx, resolved_base_rev, build_tags=linter_tags + list(UNIT_TEST_TAGS))
    if not modules:
        print(color_message("No modules to lint", "yellow"))
        return

    lint_result, execution_times = run_lint_go(
        ctx=ctx,
        modules=modules,
        flavor=selected_flavor,
        build=build,
        build_tags=linter_tags,
        build_include=build_include,
        build_exclude=build_exclude,
        rtloader_root=rtloader_root,
        cpus=cpus,
        timeout=timeout,
        golangci_lint_kwargs=diff_kwargs,
        headless_mode=headless_mode,
        verbose=verbose,
        recursive=False,
    )

    if not headless_mode:
        with gitlab_section('Linter execution time'):
            print(color_message('Execution time summary:', 'bold'))
            for e in execution_times:
                print(f'- {e.name}: {e.duration:.1f}s')

    with gitlab_section('Linter failures'):
        success = process_result(flavor=selected_flavor, result=lint_result)

    if success:
        if not headless_mode:
            print(color_message("All linters passed", "green"))
    else:
        raise Exit(code=1)


@task
def update_go(_):
    _update_references(warn=False, version="1.2.3", dry_run=True)
    _update_go_mods(warn=False, version="1.2.3", include_otel_modules=True, dry_run=True)


# === PYTHON === #
@task()
def python(ctx, show_versions=False):
    """Lints Python files.

    See 'setup.cfg' and 'pyproject.toml' file for configuration. If
    running locally, you probably want to use the pre-commit instead.

    Args:
        files: Optional list of files to lint (space-separated). If not provided, lints all files.
        show_versions: Show the versions of the linters that are being used.
    """

    print(
        "Remember to set up pre-commit to lint your files before committing: "
        "https://datadoghq.dev/datadog-agent/setup/optional/#pre-commit-hooks"
    )

    if show_versions:
        print(f"ruff version: {ctx.run('ruff --version', hide=True).stdout.strip()}")
        print(f"vulture version: {ctx.run('vulture --version', hide=True).stdout.strip()}")
        print(f"mypy version: {ctx.run('mypy --version', hide=True).stdout.strip()}")

    if running_in_ci():
        # We want to the CI to fail if there are any issues, lint everything in CI
        ctx.run("ruff format --check .")
        ctx.run("ruff check --no-fix .")
    else:
        # Otherwise we just need to format the files
        ctx.run("ruff format .")
        ctx.run("ruff check --fix .")

    # vulture and mypy don't work well with individual files, run on full codebase
    ctx.run("vulture")
    ctx.run("mypy --warn-unused-configs")


# === GITHUB === #
@task
def releasenote(ctx):
    """Lints release notes with Reno."""

    branch = os.environ.get("BRANCH_NAME")
    pr_id = os.environ.get("PR_ID")

    run_check = is_pr_context(branch, pr_id, "release note")
    if run_check:
        github = GithubAPI(repository=GITHUB_REPO_NAME, public_repo=True)
        if github.is_release_note_needed(pr_id):
            if not github.contains_release_note(pr_id):
                print(
                    f"{color_message('Error', 'red')}: No releasenote was found for this PR. Please add one using 'reno'"
                    ", see https://datadoghq.dev/datadog-agent/guidelines/contributing/#reno"
                    ", or apply the label 'changelog/no-changelog' to the PR.",
                    file=sys.stderr,
                )
                raise Exit(code=1)
            ctx.run("reno lint")
        else:
            print("'changelog/no-changelog' label found on the PR: skipping linting")


@task
def releasenote_unique_ids(ctx, files=None):
    """Check that release note UIDs are unique across the corpus.

    Each reno filename ends with a 16-char hex UID (e.g. my-fix-aabbccdd11223344.yaml).
    Two files sharing the same UID suffix break the changelog build and cause MQ conflicts.

    When --files is given (comma-separated), only those files are checked against the
    full corpus — intended for pre-commit and CI use. Without --files the full corpus
    is scanned for any existing duplicates.
    """
    from tasks.libs.linter.releasenotes import release_note_tree, release_note_uid

    def path_key(path):
        return Path(str(path).replace('\\', '/')).as_posix()

    def release_note_paths():
        note_paths = []
        for root in sorted(Path('.').iterdir()):
            if not root.is_dir() or not root.name.startswith('releasenotes'):
                continue
            notes_dir = root / 'notes'
            if not notes_dir.is_dir():
                continue
            for dirpath, dirnames, filenames in os.walk(notes_dir):
                dirnames.sort()
                note_paths.extend(
                    Path(dirpath) / filename for filename in sorted(filenames) if filename.endswith('.yaml')
                )
        return note_paths

    # Each top-level releasenotes* directory is a separate reno tree; UIDs only
    # need to be unique within one tree.
    all_notes = release_note_paths()
    targets = [Path(f.strip()) for f in files.split(',') if f.strip()] if files else all_notes
    target_keys = {path_key(path) for path in targets} if files else None

    seen: dict[tuple[str, str], Path] = {}
    duplicate_groups: dict[tuple[str, str], list[Path]] = {}
    for path in all_notes:
        uid = release_note_uid(path)
        if not uid:
            continue
        key = (release_note_tree(path), uid)
        if key in seen:
            duplicate_groups.setdefault(key, [seen[key]]).append(path)
        else:
            seen[key] = path

    errors = []
    for (_, uid), paths in duplicate_groups.items():
        if target_keys is None:
            errors.append((paths[0], uid, paths[1:]))
            continue
        for path in paths:
            if path_key(path) in target_keys:
                errors.append((path, uid, [other for other in paths if other != path]))

    if errors:
        print(color_message("Duplicate release note UIDs detected:", "red"), file=sys.stderr)
        for new, uid, dupes in errors:
            print(f"  {new} (UID: {uid}) collides with:", file=sys.stderr)
            for d in dupes:
                print(f"    - {d}", file=sys.stderr)
        print(
            "\nFix: regenerate your note with `reno new <slug>` to get a fresh unique UID.",
            file=sys.stderr,
        )
        raise Exit(code=1)

    print(color_message(f"All {len(targets)} release note(s) have unique UIDs", "green"))


@task
def releasenote_reused_uids(ctx, files=None, only_changed=False):
    """Check that newly added release notes don't reuse the UID of a previously deleted note.

    reno attributes a note to the earliest release its UID appears in, so restoring a
    deleted note's file (typically when re-landing a reverted PR) attributes it to an
    older release and drops it from the changelog of the release it ships in.

    Args:
        files: Comma-separated list of files to check (pre-commit). Files that already
               exist at HEAD are skipped, as they are not being added.
        only_changed: Check the notes added compared to the base branch (CI).

    The base branch is COMPARE_TO_BRANCH when set (CI), otherwise the default branch (main).
    No GitHub API lookup is made, so the check runs offline and non-interactively.
    """
    from tasks.libs.linter.releasenotes import find_reused_uids, parse_deleted_release_notes

    if not files and not only_changed:
        raise Exit("Pass either --files or --only-changed", code=1)

    notes_pathspec = "'releasenotes*/notes/*.yaml'"
    # CI sets COMPARE_TO_BRANCH (release-branch pipelines point it at e.g. 7.85.x); locally the base is main.
    # Don't use get_ancestor_base_branch(): it falls back to the GitHub API, which prompts for a token in pre-commit.
    base_branch = os.environ.get("COMPARE_TO_BRANCH") or get_default_branch()
    merge_base = get_common_ancestor(ctx, "HEAD", f"origin/{base_branch}")
    if files:
        candidates = [f.strip() for f in files.split(',') if f.strip()]
        added = [
            f for f in candidates if not ctx.run(f"git cat-file -e {shlex.quote(f'HEAD:{f}')}", warn=True, hide=True).ok
        ]
    else:
        # Renames keep the UID and show up as R, not A, so they are not flagged.
        result = ctx.run(f"git diff --name-only --diff-filter=A {merge_base} -- {notes_pathspec}", hide=True)
        added = [f.strip() for f in result.stdout.splitlines() if f.strip()]

    if not added:
        print(color_message("No added release notes to check", "yellow"))
        return

    # Only deletions that reached the base branch matter: a note deleted and re-added
    # within the same branch never shipped, so reno can't attribute it to an older release.
    result = ctx.run(
        f"git log -M --diff-filter=D --format=commit:%H --name-only {merge_base} -- {notes_pathspec}",
        hide=True,
    )
    reused = find_reused_uids(added, parse_deleted_release_notes(result.stdout))

    if reused:
        print(color_message("Release notes reuse the UID of a previously deleted note:", "red"), file=sys.stderr)
        for path, uid, deleted_path, commit in reused:
            print(f"  {path} (UID: {uid}) was deleted as {deleted_path} in {commit[:11]}", file=sys.stderr)
        print(
            "\nreno would attribute these notes to the release the deleted note was first added in, leaving them"
            " out of the changelog. This usually happens when re-landing a reverted PR.\n"
            "Fix: regenerate your note with `reno new <slug>` to get a fresh unique UID.",
            file=sys.stderr,
        )
        raise Exit(code=1)

    print(color_message(f"None of the {len(added)} added release note(s) reuse a deleted UID", "green"))


@task
def rst_releasenotes(ctx, files=None, only_changed=False):
    """Check release notes for RST formatting issues.

    Validates that release notes use proper reStructuredText (RST) formatting
    instead of Markdown, using docutils as the reference RST parser.

    Args:
        files: Optional comma-separated list of files to lint. If not provided,
               lints all .yaml files in releasenotes/notes/ and releasenotes-dca/notes/.
        only_changed: If True, only lint release note files that have been modified
                      compared to the base branch (main). Used in CI to only check
                      files in the current PR.
    """
    from tasks.libs.linter.releasenotes import lint_releasenotes

    if files:
        file_list = [f.strip() for f in files.split(',') if f.strip()]
    elif only_changed:
        # Get release note files that have been added or modified compared to the base branch
        # Uses COMPARE_TO_BRANCH in CI, or falls back to detecting the PR's target branch
        base_branch = get_ancestor_base_branch()
        merge_base = get_common_ancestor(ctx, "HEAD", f"origin/{base_branch}")
        result = ctx.run(
            f"git diff --name-only --diff-filter=AM {merge_base} | grep -E '^releasenotes(-dca)?/notes/.*\\.yaml$'",
            warn=True,
            hide=True,
        )
        file_list = [f.strip() for f in result.stdout.splitlines() if f.strip()]
    else:
        file_list = list(glob('releasenotes/notes/*.yaml')) + list(glob('releasenotes-dca/notes/*.yaml'))

    if not file_list:
        print(color_message("No release note files to lint", "yellow"))
        return

    # Validate filenames when checking a targeted set of files (CI or pre-commit),
    # but not when linting the full corpus which contains legacy non-conforming names.
    results = lint_releasenotes(file_list, validate_filename=bool(files or only_changed))

    if results:
        print(color_message("RST formatting issues found in release notes:", "red"))
        print()
        for result in results:
            print(result.format_output())
            print()
        raise Exit(code=1)

    print(color_message(f"All {len(file_list)} release note files have valid RST formatting", "green"))


@task
def github_actions_shellcheck(
    ctx,
    exclude=DEFAULT_SHELLCHECK_EXCLUDES,
    shellcheck_args="",
    fail_fast=False,
    only_errors=False,
    all_files=False,
):
    """Lint github action workflows with shellcheck."""

    if all_files:
        files = glob('.github/workflows/*.yml')
    else:
        files = ctx.run(
            "git diff --name-only \"$(git merge-base main HEAD)\" | grep -E '.github/workflows/.*\\.yml'", warn=True
        ).stdout.splitlines()

    if not files:
        print('No github action workflow files to lint, skipping')
        return

    scripts = {}
    for file in files:
        with open(file) as f:
            workflow = yaml.safe_load(f)

        for job_name, job in workflow.get('jobs').items():
            for i, step in enumerate(job['steps']):
                step_name = step.get('name', f'step-{i + 1:02d}').replace(' ', '_')
                if 'run' in step:
                    script = step['run']
                    if isinstance(script, list):
                        script = '\n'.join(script)

                    # "Escape" ${{...}} which is github actions only syntax
                    script = re.sub(r'\${{(.*)}}', r'\\$\\{\\{\1\\}\\}', script, flags=re.MULTILINE)

                    # We suppose all jobs are bash like scripts and not powershell or other exotic shells
                    script = '#!/bin/bash\n' + script.strip() + '\n'
                    scripts[f'{file.removeprefix(".github/workflows/")}-{job_name}-{step_name}'] = script

    try:
        shellcheck_linter(ctx, scripts, exclude, shellcheck_args, fail_fast, only_errors)
    # shellcheck_linter raises GitlabLintFailure, bit of a misnomer here as we are using it for github actions
    except GitlabLintFailure as e:
        print(e.pretty_print())
        raise Exit(code=e.exit_code) from e


# === GITLAB === #
## === Main linter tasks === ##
@task
def full_gitlab_ci(
    ctx,
    configs_or_diff_file: str | None = None,
    use_diff: bool = False,
    verbosity: int = 0,
    fail_fast: bool = False,
    pre_push_linters: bool = False,
    *,
    test: str = "all",
    custom_context: str = "",
    shellcheck_exclude: str = "",
    shellcheck_args: str = "",
    shellcheck_only_errors: bool = False,
    path_jobowners: str = '.gitlab/JOBOWNERS',
):
    """Top-level task for running all gitlabci-related linters.

    Having them all run from a single function like this prevents needing to regenerate the config at every step, which can take a while.

    Args:
        configs_or_diff_file: Path to either :
            A diff file used to build MultiGitlabCIDiff obtained by compute-gitlab-ci-config. In this case make sure to set `use_diff` to False.
            A 'full' gitlabci config file containing all jobs and stages.
            Will be autogenerated if not specified, based on the value of `use_diff`.
        use_diff: If True, will lint only the changed jobs, otherwise will lint the full gitlabci config file.
        verbosity: The verbosity level of the linter, 0 will print only errors, 1 for warnings, 2 for info and ignored failures.
        fail_fast: If True, will stop at the first linting failure.
        pre_push_linters: If True, will run only the linters configured to run on pre-push, otherwise will run all linters.
        test: The context preset to test the gitlab ci with containing environment variables.
        custom_context: A custom context to test the gitlab ci config with.
        shellcheck_exclude: A comma separated list of shellcheck error codes to exclude.
        shellcheck_args: Additional arguments to pass to shellcheck.
        shellcheck_only_errors: Show only shellcheck errors, not warnings.
        path_jobowners: Path to a JOBOWNERS file defining which jobs are owned by which teams
    """

    def body(jobs, full_config, **kwargs):
        failures: list[SingleGitlabLintFailure] = []
        ci_linters_config = CILintersConfig(
            lint=True,
            all_jobs=full_config_get_all_leaf_jobs(full_config),
            all_stages=full_config_get_all_stages(full_config),
        )
        jobowners = read_owners(path_jobowners, remove_default_pattern=True)

        all_args = {
            "full_config": full_config,
            "test": test,
            "custom_context": custom_context,
            "ctx": ctx,
            "jobs": jobs,
            "exclude": shellcheck_exclude,
            "verbose": verbosity > 0,
            "shellcheck_args": shellcheck_args,
            "only_errors": shellcheck_only_errors,
            "ci_linters_config": ci_linters_config,
            "jobowners": jobowners,
        }

        to_run = PREPUSH_GITLABCI_SUBLINTERS if pre_push_linters else ALL_GITLABCI_SUBLINTERS
        min_level = [FailureLevel.ERROR, FailureLevel.WARNING, FailureLevel.IGNORED][verbosity]
        for sublinter in to_run:
            try:
                sublinter(**all_args)
            except GitlabLintFailure as e:
                with gitlab_section(f'GitlabCI linter "{e._linter_name}" failures', collapsed=True, echo=True):
                    # Show everything regardless of verbosity if we are running in CI
                    print(
                        e.pretty_print(
                            min_level=FailureLevel.IGNORED if running_in_ci() else min_level, show_linter_name=False
                        )
                    )
                    print(
                        f'{color_message("Result:", Color.BOLD)} {color_message("PASS", Color.GREEN) if e.exit_code == 0 else color_message("FAIL", Color.RED)} ({e.level.pretty_print()})'
                    )
                if fail_fast and e.level == FailureLevel.ERROR:
                    raise Exit(code=e.exit_code) from e
                failures.extend(e.get_individual_failures())

        # Custom handling for errors, bypassing the default behavior in gitlabci_lint_task_template
        if failures:
            with gitlab_section('GitlabCI linter summary', echo=True):
                # Group failures by linter name
                grouped_linter_failures: defaultdict[str, list[SingleGitlabLintFailure]] = defaultdict(list)
                for failure in failures:
                    if failure.level >= min_level:
                        grouped_linter_failures[failure._linter_name].append(failure)

                for linter, linter_failures in grouped_linter_failures.items():
                    with gitlab_section(f'GitlabCI linter "{linter}" failures', echo=True):
                        for failure in linter_failures:
                            print(failure.pretty_print(min_level=min_level, show_linter_name=False))

                summary_failure = MultiGitlabLintFailure(failures=failures)
                print(
                    f'{color_message("Result:", Color.BOLD)} {color_message("PASS", Color.GREEN) if summary_failure.exit_code == 0 else color_message("FAIL", Color.RED)} ({summary_failure.level.pretty_print()})'
                )
            raise Exit(code=summary_failure.exit_code)

        print(f'[{color_message("OK", Color.GREEN)}] All gitlabci linters passed successfully.')

    gitlabci_lint_task_template(
        body, ctx=ctx, configs_or_diff_file=configs_or_diff_file, use_diff=use_diff, verbosity=verbosity
    )


@task
def gitlab_ci(
    ctx,
    configs_file: str | None = None,
    input_file=".gitlab-ci.yml",
    test="all",
    custom_context=None,
    verbosity: int = 0,
):
    """Lints Gitlab CI files in the datadog-agent repository.

    This will lint the main gitlab ci file with different
    variable contexts and lint other triggered gitlab ci configs.

    Args:
        configs_file: Path to a yaml file containing a full gitlabci config
        input_file: If configs_file is not specified, 'root' gitlabci file from which to generate the config
        test: The context preset to test the gitlab ci file with containing environment variables.
        custom_context: A custom context to test the gitlab ci file with.
    """
    # If we have to generate a gitlabci config object, use a minimally-resolved one
    # We do not need the fully-resolved one here, and this is much faster
    configs = load_or_generate_gitlab_ci_configs(
        ctx, configs_file, input_file=input_file, resolve_only_includes=True, postprocess_options=False
    )
    try:
        lint_and_test_gitlab_ci_config(configs, test=test, custom_context=custom_context)
    except GitlabLintFailure as e:
        min_level = [FailureLevel.ERROR, FailureLevel.WARNING, FailureLevel.IGNORED][verbosity]
        print(e.pretty_print(min_level=min_level))
        raise Exit(code=e.exit_code) from e


@task
def gitlab_ci_shellcheck(
    ctx,
    configs_or_diff_file: str | None = None,
    use_diff: bool = False,
    verbosity: int = 0,
    exclude=DEFAULT_SHELLCHECK_EXCLUDES,
    shellcheck_args="",
    fail_fast: bool = False,
    only_errors: bool = False,
):
    """Verifies that shell scripts with gitlab config are valid.

    Args:
        configs_or_diff_file: Path to either :
            A diff file used to build MultiGitlabCIDiff obtained by compute-gitlab-ci-config. In this case make sure to set `use_diff` to False.
            A 'full' gitlabci config file containing all jobs and stages.
            Will be autogenerated if not specified, based on the value of `use_diff`.
        use_diff: If True, will use the diff file to extract jobs, otherwise will use the full gitlabci config file.
        verbosity: The verbosity level of the linter, 0 will print only errors, 1 for warnings, 2 for info and ignored failures.
        exclude: A comma separated list of shellcheck error codes to exclude.
        shellcheck_args: Additional arguments to pass to shellcheck.
        fail_fast: If True, will stop at the first error.
        only_errors: Show only errors, not warnings.
    """

    def body(jobs, **kwargs):
        shellcheck_gitlab_ci_jobs(
            ctx,
            jobs,
            exclude=exclude,
            verbose=verbosity > 0,
            shellcheck_args=shellcheck_args,
            fail_fast=fail_fast,
            only_errors=only_errors,
        )

    gitlabci_lint_task_template(
        body,
        ctx=ctx,
        configs_or_diff_file=configs_or_diff_file,
        use_diff=use_diff,
        verbosity=verbosity,
    )


## === SSM-related === ##
@task
def list_parameters(_, type):
    """List all SSM parameters used in the datadog-agent repository."""
    if type == "ssm":
        section_pattern = re.compile(r"aws ssm variables")
    elif type == "vault":
        section_pattern = re.compile(r"vault variables")
    else:
        raise Exit(f"{color_message('Error', Color.RED)}: pattern must be in [ssm, vault], not |{type}|")
    in_param_section = False
    param_owner = re.compile(r"^[^:]+: (?P<param>[^ ]+) +# +(?P<owner>.+)$")
    params = defaultdict(list)
    with open(".gitlab-ci.yml") as f:
        for line in f:
            section = section_pattern.search(line)
            if section:
                in_param_section = not in_param_section
            if in_param_section:
                if len(line.strip()) == 0:
                    break
                m = param_owner.match(line.strip())
                if m:
                    params[m.group("owner")].append(m.group("param"))
    for owner in params.keys():
        print(f"Owner:{owner}")
        for param in params[owner]:
            print(f"  - {param}")


@task
def ssm_parameters(ctx, mode="all", folders=None, exclude_folders=None):
    """Lints SSM parameters in the datadog-agent repository."""

    modes = ["env", "wrapper", "all"]
    if mode not in modes:
        raise Exit(f"Invalid mode: {mode}. Must be one of {modes}")
    if folders is None:
        lint_folders = [".github", ".gitlab", "test"]
    if exclude_folders is None:
        exclude_folders = ["test/e2e-framework"]
    else:
        lint_folders = folders.split(",")
    repo_files = ctx.run("git ls-files", hide="both")
    error_files = []
    for filename in repo_files.stdout.split("\n"):
        if any(filename.startswith(f) for f in lint_folders) and not any(
            filename.startswith(f) for f in exclude_folders
        ):
            calls = list_get_parameter_calls(filename)
            if calls:
                error_files.extend(calls)
    if mode == "env":
        error_files = [f for f in error_files if not f.with_env_var]
    elif mode == "wrapper":
        error_files = [f for f in error_files if not f.with_wrapper]
    if error_files:
        print(
            f"[{color_message('ERROR', Color.RED)}] The following files contain unexpected syntax for aws ssm get-parameter:"
        )
        for filename in error_files:
            print(f"  - {filename}")
        raise Exit(code=1)
    print(f"[{color_message('OK', Color.GREEN)}] All files are correctly using wrapper for secret parameters.")


## === Job structure rules === ##
@task
def gitlab_change_paths(
    ctx,
    configs_or_diff_file: str | None = None,
    use_diff: bool = False,
    verbosity: int = 0,
):
    """
    Verifies that rules: changes: paths match existing files in the repository.

    Args:
        configs_or_diff_file: Path to either :
            A diff file used to build MultiGitlabCIDiff obtained by compute-gitlab-ci-config. In this case make sure to set `use_diff` to False.
            A 'full' gitlabci config file containing all jobs and stages.
            Will be autogenerated if not specified, based on the value of `use_diff`.
        use_diff: If True, will use the diff file to extract jobs, otherwise will use the full gitlabci config file.
        verbosity: The verbosity level of the linter, 0 will print only errors, 1 for warnings, 2 for info and ignored failures.
    """

    def body(jobs, **kwargs):
        check_change_paths_valid_gitlab_ci_jobs(jobs)

    gitlabci_lint_task_template(
        body,
        ctx=ctx,
        configs_or_diff_file=configs_or_diff_file,
        use_diff=use_diff,
        verbosity=verbosity,
    )


@task
def gitlab_ci_jobs_needs_rules(
    ctx,
    configs_or_diff_file: str | None = None,
    use_diff: bool = False,
    verbosity: int = 0,
):
    """Verifies that each added / modified job contains `needs` and also `rules`.

    It is possible to declare a job not following these rules within `.gitlab/.ci-linters.yml`.
    All configurations are checked (even downstream ones).

    Args:
        configs_or_diff_file: Path to either :
            A diff file used to build MultiGitlabCIDiff obtained by compute-gitlab-ci-config. In this case make sure to set `use_diff` to False.
            A 'full' gitlabci config file containing all jobs and stages.
            Will be autogenerated if not specified, based on the value of `use_diff`.
        use_diff: If True, will use the diff file to extract jobs, otherwise will use the full gitlabci config file.
        verbosity: The verbosity level of the linter, 0 will print only errors, 1 for warnings, 2 for info and ignored failures.
    See:
      https://datadoghq.atlassian.net/wiki/spaces/ADX/pages/4059234597/Gitlab+CI+configuration+guidelines#datadog-agent
    """

    def body(jobs, full_config, **kwargs):
        ci_linters_config = CILintersConfig(
            lint=True,
            all_jobs=full_config_get_all_leaf_jobs(full_config),
            all_stages=full_config_get_all_stages(full_config),
        )
        check_needs_rules_gitlab_ci_jobs(jobs, ci_linters_config)

    gitlabci_lint_task_template(
        body,
        ctx=ctx,
        configs_or_diff_file=configs_or_diff_file,
        use_diff=use_diff,
        verbosity=verbosity,
    )


@task
def job_change_path(
    ctx, configs_or_diff_file: str | None = None, use_diff: bool = False, verbosity: int = 0, job_pattern: str = ".*"
):
    """Verifies that the jobs defined within job_files contain a change path rule.

    Args:
        configs_or_diff_file: Path to either :
            A diff file used to build MultiGitlabCIDiff obtained by compute-gitlab-ci-config. In this case make sure to set `use_diff` to False.
            A 'full' gitlabci config file containing all jobs and stages.
            Will be autogenerated if not specified, based on the value of `use_diff`.
        use_diff: If True, will use the diff file to extract jobs, otherwise will use the full gitlabci config file.
        verbosity: The verbosity level of the linter, 0 will print only errors, 1 for warnings, 2 for info and ignored failures.
        job_pattern: Regex pattern for selecting which jobs to run the check on
    """

    def body(jobs, **kwargs):
        compiled_job_pattern = re.compile(job_pattern)
        filtered_jobs = [(job_name, job) for (job_name, job) in jobs if re.match(compiled_job_pattern, job_name)]
        check_change_paths_exist_gitlab_ci_jobs(filtered_jobs)

    gitlabci_lint_task_template(
        body,
        ctx=ctx,
        configs_or_diff_file=configs_or_diff_file,
        use_diff=use_diff,
        verbosity=verbosity,
    )


## === Job ownership === ##
@task
def gitlab_ci_jobs_codeowners(ctx, path_codeowners='.github/CODEOWNERS', all_files=False):
    """Verifies that added / modified job files are defined within CODEOWNERS.

    Args:
        all_files: If True, lint all job files. If False, lint only added / modified job.
    """

    from codeowners import CodeOwners

    if all_files:
        modified_yml_files = glob('.gitlab/**/*.yml', recursive=True)
    else:
        modified_yml_files = get_file_modifications(ctx, added=True, modified=True, only_names=True)
        modified_yml_files = [path for path in modified_yml_files if fnmatch(path, '.gitlab/**.yml')]

    if not modified_yml_files:
        print(f'[{color_message("INFO", Color.BLUE)}] No added / modified job files, skipping lint')
        return

    with open(path_codeowners) as f:
        parsed_owners = f.readlines()

    # Keep only gitlab related lines to avoid defaults
    parsed_owners = [line for line in parsed_owners if '/.gitlab/' in line]
    gitlab_owners = CodeOwners('\n'.join(parsed_owners))

    try:
        _gitlab_ci_jobs_codeowners_lint(modified_yml_files, gitlab_owners)
    except GitlabLintFailure as e:
        print(e.pretty_print())
        raise Exit(code=e.exit_code) from e
    print(f'[{color_message("OK", Color.GREEN)}] All checked job files have a CODEOWNER defined in {path_codeowners}.')


@task
def gitlab_ci_jobs_owners(
    ctx,
    configs_or_diff_file: str | None = None,
    use_diff: bool = False,
    verbosity: int = 0,
    path_jobowners='.gitlab/JOBOWNERS',
):
    """Verifies that each job is defined within JOBOWNERS files.

    Args:
        configs_or_diff_file: Path to either :
            A diff file used to build MultiGitlabCIDiff obtained by compute-gitlab-ci-config. In this case make sure to set `use_diff` to False.
            A 'full' gitlabci config file containing all jobs and stages.
            Will be autogenerated if not specified, based on the value of `use_diff`.
        use_diff: If True, will use the diff file to extract jobs, otherwise will use the full gitlabci config file.
        verbosity: The verbosity level of the linter, 0 will print only errors, 1 for warnings, 2 for info and ignored failures.
        path_jobowners: Path to the JOBOWNERS file
    """

    def body(jobs, full_config, **kwargs):
        ci_linters_config = CILintersConfig(
            lint=True,
            all_jobs=full_config_get_all_leaf_jobs(full_config),
            all_stages=full_config_get_all_stages(full_config),
        )
        jobowners = read_owners(path_jobowners, remove_default_pattern=True)
        check_owners_gitlab_ci_jobs(jobs, ci_linters_config, jobowners=jobowners)

    gitlabci_lint_task_template(
        body,
        ctx=ctx,
        configs_or_diff_file=configs_or_diff_file,
        use_diff=use_diff,
        verbosity=verbosity,
    )


# === MISC === #
@task
def copyrights(ctx, fix=False, dry_run=False, debug=False, only_staged_files=False):
    """Checks that all Go files contain the appropriate copyright header.

    If '--fix' is provided as an option, it will try to fix problems as
    it finds them. If '--dry_run' is provided when fixing, no changes to
    the files will be applied.
    """

    files = None

    if only_staged_files:
        staged_files = get_staged_files(ctx)
        files = [path for path in staged_files if path.endswith(".go")]

    try:
        CopyrightLinter(debug=debug).assert_compliance(fix=fix, dry_run=dry_run, files=files)
    except LintFailure:
        # the linter prints useful messages on its own, so no need to print the exception
        sys.exit(1)


@task
def docs_links(ctx):
    """Checks that the developer documentation links to this repository through the `repo` macro.

    A hand-written link is unchecked, because the link checker skips this repository on the grounds
    that the macro resolves every path it renders against the working tree.
    """
    # Double quoted because `cmd` passes a single quote through to Git, which then matches nothing.
    # In a pathspec `*` spans directories, so this reaches every nested page.
    result = ctx.run(
        r'git grep -nE "github\.com/DataDog/datadog-agent/(blob|tree)/" -- "doc/*.md"',
        warn=True,
        hide=True,
    )

    # Finding nothing is what we want; anything beyond that is Git itself failing.
    if result.exited == 1:
        print(color_message("The documentation references this repository properly", Color.GREEN))
        return
    if result.exited > 1:
        raise Exit(code=result.exited)

    print(
        color_message("Use the `repo` macro rather than a hand-written link to this repository:", Color.RED),
        file=sys.stderr,
    )
    for match in result.stdout.splitlines():
        page, number, _ = match.split(":", 2)
        print(f"  {page}:{number}", file=sys.stderr)
    raise Exit(code=1)


@task
def filenames(ctx):
    """Scans files to ensure there are no filenames too long or containing illegal characters."""

    files = ctx.run("git ls-files -z", hide=True).stdout.split("\0")
    failure = False

    if sys.platform == 'win32':
        print("Running on windows, no need to check filenames for illegal characters")
    else:
        print("Checking filenames for illegal characters")
        forbidden_chars = '<>:"\\|?*'
        for filename in files:
            if any(char in filename for char in forbidden_chars):
                print(f"Error: Found illegal character in path {filename}")
                failure = True

    print("Checking filename length")
    # Approximated length of the prefix of the repo during the windows release build
    prefix_length = 159
    # Maximum length supported by the win32 API
    max_length = 255
    for filename in files:
        if (
            not filename.startswith(('tools/windows/DatadogAgentInstaller', 'test/workload-checks', 'test/regression'))
            and prefix_length + len(filename) > max_length
        ):
            print(
                f"Error: path {filename} is too long ({prefix_length + len(filename) - max_length} characters too many)"
            )
            failure = True

    if failure:
        raise Exit(code=1)


@task(iterable=["path"])
def e2e_internet_access(_, path=None):
    """Checks that every WithInternetAccess() usage in E2E code is listed in test/new-e2e/internet-access.yaml.

    Args:
        path: File or directory to check (repeatable). Runs a full scan when omitted or when the registry is included.
    """
    scope = select_scope(normalize_paths(path or [], REPO_ROOT))
    registry = Registry.parse((REPO_ROOT / REGISTRY_PATH).read_text())
    errors = registry.errors + registry.check(scan(REPO_ROOT, scope), scope)
    print(registry.summary())
    if errors:
        for error in errors:
            print(color_message(error, Color.RED), file=sys.stderr)
        raise Exit(code=1)


@task(iterable=["path"])
def ast_grep(_ctx, path=None):
    """Runs hermetic ast-grep rules from `internal/tools/ast-grep/sgconfig.yml`.

    Enforces tree-only per-file allowlist ceilings under
    `internal/tools/ast-grep/allowlists/`: unlisted files have ceiling 0, legacy
    files cannot grow, and lowered/cleared counts must shrink the allowlist.
    """
    from tasks.libs.linter.ast_grep import (
        AST_GREP_ALLOWLIST_DIR,
        AST_GREP_CONFIG,
        AST_GREP_DIR,
        AstGrepError,
        evaluate_allowlists,
        load_allowlists,
        normalize_repo_path,
        run_ast_grep_scan,
    )

    if not AST_GREP_CONFIG.is_file():
        print(color_message(f"ast-grep config missing: {AST_GREP_CONFIG}", "red"), file=sys.stderr)
        raise Exit(code=1)

    try:
        allowlists = load_allowlists(AST_GREP_ALLOWLIST_DIR)
    except AstGrepError as exc:
        print(color_message(str(exc), "red"), file=sys.stderr)
        raise Exit(code=1) from exc

    repo_root = Path.cwd()
    scoped_files: set[str] | None = None
    if path:
        raw_files = [p for p in path if p]
        if not raw_files:
            print(color_message("No valid paths supplied to --path", "red"), file=sys.stderr)
            raise Exit(code=1)
        missing = [f for f in raw_files if not Path(f).is_file()]
        if missing:
            print(color_message(f"Requested ast-grep path(s) not found: {', '.join(missing)}", "red"), file=sys.stderr)
            raise Exit(code=1)
        # Any edit to the rule catalog or allowlists triggers a full-repo check.
        ast_grep_root = AST_GREP_DIR.resolve()
        if any(Path(f).resolve().is_relative_to(ast_grep_root) for f in raw_files):
            targets = ["."]
        else:
            targets = sorted({normalize_repo_path(f, repo_root=repo_root) for f in raw_files})
            scoped_files = set(targets)
    else:
        targets = ["."]

    try:
        findings = run_ast_grep_scan(AST_GREP_CONFIG, targets, cwd=repo_root)
    except AstGrepError as exc:
        print(color_message(str(exc), "red"), file=sys.stderr)
        raise Exit(code=1) from exc

    errors = evaluate_allowlists(
        findings,
        allowlists,
        scoped_files=scoped_files,
        repo_root=repo_root if scoped_files is None else None,
    )
    if errors:
        print(color_message("ast-grep issues found:", "red"), file=sys.stderr)
        for err in errors:
            print(err, file=sys.stderr)
        raise Exit(code=1)

    print(color_message(f"ast-grep passed ({len(targets)} target(s) scanned)", "green"))
