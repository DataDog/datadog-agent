# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
from __future__ import annotations

from typing import TYPE_CHECKING

import click
from dda.cli.base import dynamic_command, pass_app

if TYPE_CHECKING:
    from dda.cli.application import Application

# Ask before playing more jobs than this, unless --yes is passed.
CONFIRM_THRESHOLD = 50


@dynamic_command(short_help="Start selected manual jobs on a PR's existing pipeline", features=["codeowners"])
@click.option(
    "--job",
    "-j",
    "jobs",
    multiple=True,
    help="Name of the job to start; `*` and `?` are wildcards (quote them). Repeatable.",
)
@click.option(
    "--team",
    "-t",
    "teams",
    multiple=True,
    help="Start the E2E and KMT test jobs this team owns in .gitlab/JOBOWNERS (e.g. agent-devx). Repeatable.",
)
@click.option(
    "--group",
    "-g",
    "groups",
    multiple=True,
    help="Start the test jobs of a group defined in test-groups.yaml at the repo root. Repeatable.",
)
@click.option("--list-groups", is_flag=True, help="List the groups of test-groups.yaml and exit.")
@click.option(
    "--changed",
    is_flag=True,
    help="Start the test jobs that would run automatically for the paths the PR changes, per the GitLab rules.",
)
@click.option(
    "--pr", "pr_reference", help="Pull request: number, owner/repo#N or URL. Default: the current branch's PR."
)
@click.option("--repo", help="owner/repo of the pull request, when --pr is a bare number outside a checkout.")
@click.option("--dry-run", is_flag=True, help="Show what would be started, start nothing.")
@click.option("--wait/--no-wait", default=True, help="Wait until every selected job has started (default).")
@click.option("--timeout", type=int, default=120, show_default=True, help="Minutes to wait at most.")
@click.option("--interval", type=int, default=60, show_default=True, help="Seconds between checks.")
@click.option(
    "--comment/--no-comment",
    default=True,
    help="Add the started jobs to the summary comment on the PR (default; not on --dry-run).",
)
@click.option("--yes", "-y", is_flag=True, help=f"Do not ask for confirmation above {CONFIRM_THRESHOLD} jobs.")
@click.option("--json", "as_json", is_flag=True, help="Print one JSON document on stdout; progress goes to stderr.")
@pass_app
def cmd(
    app: Application,
    *,
    jobs: tuple[str, ...],
    teams: tuple[str, ...],
    groups: tuple[str, ...],
    list_groups: bool,
    changed: bool,
    pr_reference: str | None,
    repo: str | None,
    dry_run: bool,
    wait: bool,
    timeout: int,
    interval: int,
    comment: bool,
    yes: bool,
    as_json: bool,
) -> None:
    """
    Start selected manual jobs on the pull request's existing pipeline.

    No new pipeline is created: only jobs already on the newest DDCI request for the PR head commit
    are started. The manual jobs they need (KMT environment setup, E2E init, ...) are started first;
    by default the command then waits until the selected jobs can be started. With --no-wait, jobs
    that provision infrastructure are not started; on a timeout, the KMT environments started for
    jobs that never started are cleaned up.
    Tokens are minted on demand by ddtool, so nothing has to be configured.

    Exit codes: 0 all started; 1 usage error; 2 some jobs are not started yet (--no-wait or timeout,
    re-run later); 3 ddtool/ddci-api unavailable or partial job list; 4 a selection matches no job,
    or a selected job is not on this pipeline; 5 a job could not be started; 6 a job needed by
    a selected job failed.

    Examples:

        dda test trigger --job 'new-e2e-process*' --dry-run

        dda test trigger --pr 12345 --job new-e2e-language-detection --json

        dda test trigger --team container-experiences --dry-run

        dda test trigger --group kmt-system-probe --group windows

    Selections can be combined; the union of what they select is started.
    """
    import json

    from ci_trigger.ddci import DdciClient
    from ci_trigger.gitlab import GitlabClient, JobStarter
    from ci_trigger.gitlab_config import GitlabConfig, GitlabConfigError, file_lister, file_reader
    from ci_trigger.http import CiApiError
    from ci_trigger.owners import JOBOWNERS_PATH, JobOwners
    from ci_trigger.plan import ExitCode, Selector, Trigger, select_request
    from ci_trigger.pr import PullRequestError, resolve_pull_request
    from ci_trigger.selection import GROUPS_PATH, Groups, SelectionError, group_selector, team_selector

    context: dict = {}
    modes = [mode for mode, used in (("job", jobs), ("team", teams), ("group", groups), ("changed", changed)) if used]

    def fail(message: str, code: int):
        """Exit early; with --json, still print a document scripts can read."""
        if as_json:
            document = {"error": message, "exit_code": int(code), "dry_run": dry_run}
            document.update({k: v for k, v in context.items() if k != "pr"})
            app.output(json.dumps(document, indent=2), markup=False)
        _report(app, modes=modes, pr=context.get("pr"), dry_run=dry_run, wait=wait, exit_code=int(code))
        app.abort(message, code=int(code))

    if list_groups:
        _list_groups(app, as_json)
        return
    if not (jobs or teams or groups or changed):
        fail("Nothing selected: pass --job, --team, --group or --changed.", ExitCode.USAGE)

    try:
        pr = resolve_pull_request(pr_reference, repo)
    except PullRequestError as e:
        fail(str(e), ExitCode.USAGE)
    context["pull_request"] = {"url": pr.url, "number": pr.number, "head_sha": pr.head_sha}
    context["pr"] = pr
    if pr.state != "OPEN":
        app.display_warning(f"{pr.url} is {pr.state.lower()}.")

    root, ref = _config_location(app, pr.head_sha)
    try:
        with app.status(f"Loading the GitLab CI configuration at {(ref or 'the working tree')[:10]}"):
            config = GitlabConfig.load(file_reader(root, ref), file_lister(root, ref))
    except (GitlabConfigError, OSError) as e:
        fail(f"Cannot load the GitLab CI configuration: {e}", ExitCode.USAGE)

    selectors = [Selector("job", pattern) for pattern in jobs]
    try:
        if teams:
            if ref is None:
                # Ownership must come from the commit the pipeline runs, not from the working tree.
                fail("--team needs the PR's head commit locally; fetch it and re-run.", ExitCode.USAGE)
            jobowners = file_reader(root, ref)(JOBOWNERS_PATH)
            if jobowners is None:
                fail(f"{JOBOWNERS_PATH} not found", ExitCode.USAGE)
            owners = JobOwners(jobowners)
            selectors += [team_selector(team, owners, config) for team in teams]
        if groups:
            groups_text = file_reader(root, ref)(GROUPS_PATH)
            if groups_text is None and ref is not None:
                # PRs branched before the file existed: groups are only lists of job names, the local copy will do.
                groups_text = file_reader(root)(GROUPS_PATH)
                if groups_text is not None:
                    app.display_warning(f"{GROUPS_PATH} is not in the PR's commit; using the one of your checkout.")
            if groups_text is None:
                fail(f"{GROUPS_PATH} not found", ExitCode.USAGE)
            parsed = Groups.parse(groups_text)
            selectors += [group_selector(group, parsed, config) for group in groups]
    except SelectionError as e:
        fail(str(e), ExitCode.USAGE)
    if changed:
        changed_selection = _changed_selector(app, root, ref, pr, config)
        if changed_selection.jobs:
            selectors.append(changed_selection)
        elif not selectors:
            app.display_info("Nothing to start: no test job would run automatically for these changes.")
            if as_json:
                empty = Trigger(client=None, config=config, selectors=[], dry_run=dry_run).to_dict()
                empty.update(exit_code=0, pull_request={"url": pr.url, "number": pr.number, "head_sha": pr.head_sha})
                app.output(json.dumps(empty, indent=2), markup=False)
            _report(app, modes=modes, pr=pr, dry_run=dry_run, wait=wait, exit_code=0)
            return

    client = DdciClient()

    def refresh_request(previous):
        requests = client.find_requests(
            organization=pr.owner, repository=pr.repo, commit=pr.head_sha, pull_request=pr.number
        )
        if previous is not None:
            # Stay on the request picked at start: a retry creates a newer one for the same commit.
            return next((r for r in requests if r.id == previous.id), previous)
        request = select_request(requests)
        if request is None:
            fail(
                f"No DDCI request yet for the head commit {pr.head_sha} of {pr.url}. "
                "Push, or wait for the pipeline to be created, then re-run.",
                code=ExitCode.PENDING,
            )
        return request

    def on_event(kind: str, text: str) -> None:
        if kind == "played":
            app.display_success(f"started {text}")
        elif kind == "would_play":
            app.display_info(f"would start {text}")
        elif kind == "failed":
            app.display_error(f"failed to start {text}")
        elif kind == "warning":
            app.display_warning(text)
        else:
            app.display_waiting(text)

    trigger = Trigger(
        client,
        config,
        selectors,
        dry_run=dry_run,
        start_provisioning=wait,
        starter=JobStarter(client, GitlabClient()),
        on_event=on_event,
    )
    for selection in trigger.unmatched:
        app.display_warning(f"{selection}: matches no job of the GitLab CI configuration.")
    if not trigger.targets:
        fail("Nothing to start.", ExitCode.NO_MATCH)
    app.display_info(f"Selected {len(trigger.targets)} job(s): {', '.join(t.name for t in trigger.targets)}")
    if (
        not dry_run
        and len(trigger.targets) > CONFIRM_THRESHOLD
        and not yes
        and not app.confirm(f"Start {len(trigger.targets)} jobs and the manual jobs they need?", default=False)
    ):
        fail("Aborted.", ExitCode.USAGE)

    try:
        trigger.run(refresh_request, wait=wait, timeout=timeout * 60, interval=interval)
    except CiApiError as e:
        app.display_error(str(e))
        trigger.is_partial = True

    if trigger.is_partial:
        app.display_warning("ddci-api returned a partial job list: some matching jobs may be missing.")
    elif trigger.submission_pending:
        app.display_warning("The pipeline is still being created; re-run in a minute.")
    if trigger.request is not None:
        app.display_info(f"Pipeline: {trigger.request.ui_url or trigger.request.id}")
    for target in trigger.targets:
        line = f"{target.name}: {target.state.replace('_', ' ')}" + (f" ({target.reason})" if target.reason else "")
        if target.state in ("started", "would_start", "already_started"):
            app.display_success(line)
        elif target.state == "waiting":
            app.display_waiting(line)
        else:
            app.display_warning(line)

    result = trigger.to_dict()
    result["pull_request"] = {"url": pr.url, "number": pr.number, "head_sha": pr.head_sha}
    played = [j for j in trigger.started if j.role == "selected" and j.state == "played"]
    if comment and not dry_run and played:
        try:
            with app.status("Updating the summary comment on the PR"):
                result["comment"] = _update_summary_comment(pr, trigger, selectors, played)
            app.display_info(f"Summary: {result['comment']}")
        except PullRequestError as e:
            app.display_warning(f"Could not update the summary comment on the PR: {e}")
    if as_json:
        app.output(json.dumps(result, indent=2), markup=False)
    code = trigger.exit_code()
    _report(app, modes=modes, trigger=trigger, pr=pr, dry_run=dry_run, wait=wait, exit_code=int(code))
    if code != ExitCode.OK:
        app.abort(code=int(code))


def _config_location(app: Application, sha: str):
    """Where to read the GitLab CI configuration from: the PR head commit when it is available locally."""
    import subprocess

    from dda.utils.fs import Path

    def git(*args: str) -> subprocess.CompletedProcess:
        # Captured: git's messages must not reach stdout, which --json keeps for the result
        return subprocess.run(["git", *args], cwd=root, capture_output=True, text=True, check=False)

    root = Path.cwd()
    toplevel = git("rev-parse", "--show-toplevel")
    if toplevel.returncode != 0:
        app.abort("Run this command from a datadog-agent checkout.", code=1)
    root = Path(toplevel.stdout.strip())
    if git("cat-file", "-e", f"{sha}^{{commit}}").returncode != 0:
        git("fetch", "--quiet", "origin", sha)
    if git("cat-file", "-e", f"{sha}^{{commit}}").returncode == 0:
        return root, sha
    app.display_warning(f"Commit {sha[:10]} is not available locally; using the GitLab CI files of the working tree.")
    return root, None


def _list_groups(app: Application, as_json: bool) -> None:
    import json

    from ci_trigger.plan import ExitCode
    from ci_trigger.selection import GROUPS_PATH, Groups, SelectionError
    from dda.utils.fs import Path

    toplevel = app.subprocess.capture(["git", "rev-parse", "--show-toplevel"], check=False).strip()
    path = Path(toplevel or ".") / GROUPS_PATH
    try:
        groups = Groups.parse(path.read_text(encoding="utf-8"))
    except (OSError, SelectionError) as e:
        app.abort(f"Cannot read {GROUPS_PATH}: {e}", code=ExitCode.USAGE)
    if as_json:
        app.output(
            json.dumps({name: {"description": g.description} for name, g in groups.groups.items()}, indent=2),
            markup=False,
        )
    else:
        app.display_table({name: g.description for name, g in groups.groups.items()}, stderr=False)


def _update_summary_comment(pr, trigger, selectors, played) -> str:
    """Merge this run into the PR's summary comment; returns the comment URL."""
    from datetime import UTC, datetime

    from ci_trigger.comment import MARKER, Run, StartedTest, job_url, merge, parse, render
    from ci_trigger.pr import current_user, find_comment, upsert_comment

    by = current_user()
    run = Run(
        at=datetime.now(UTC).strftime("%Y-%m-%d %H:%M UTC"),
        by=by,
        actor=_actor(),
        selections=[str(s) for s in selectors],
        started=len(played),
    )
    jobs = [
        StartedTest(name=j.name, url=job_url(j.project_path or pr.slug, j.native_id), selected_by=j.selected_by, by=by)
        for j in played
    ]
    existing = find_comment(pr, MARKER)
    summary = merge(
        parse(existing.body) if existing else None,
        commit=pr.head_sha,
        pipeline_url=trigger.request.ui_url if trigger.request else "",
        run=run,
        jobs=jobs,
    )
    return upsert_comment(pr, existing, render(summary, pr.number))


def _actor() -> str:
    """`human`, or the coding agent running the command (`claude-cli`, `codex`, ...), as dda's telemetry sees it."""
    try:
        from dda.telemetry.metadata.execution import detect_actor, detect_medium
    except ImportError:  # dda older than its actor detection
        return "unknown"
    return detect_actor(detect_medium())


def _changed_selector(app: Application, root, ref: str | None, pr, config):
    """`--changed`: the test jobs the PR's changes would run, evaluating the GitLab rules locally."""
    from ci_trigger.changes import ChangesError, changed_files, commit_message, remote_ref
    from ci_trigger.plan import ExitCode
    from ci_trigger.rules import Context, RulesError
    from ci_trigger.selection import changed_selector, pr_pipeline_variables

    if ref is None:
        app.abort("--changed needs the PR's head commit locally; fetch it and re-run.", code=ExitCode.USAGE)
    try:
        with app.status(f"Evaluating the GitLab rules for the changes of {pr.head_ref} against {pr.base_ref}"):
            base = remote_ref(root, pr.base_ref)
            refs = {}

            def files(compare_to: str | None) -> list[str]:
                # Without `compare_to`, GitLab diffs against the branch's previous push; the PR's own changes
                # are what `--changed` is about.
                target = base if compare_to is None else refs.setdefault(compare_to, remote_ref(root, compare_to))
                return changed_files(root, ref, target)

            variables = pr_pipeline_variables(
                branch=pr.head_ref, base_branch=pr.base_ref, commit_message=commit_message(root, ref)
            )
            selector, unsupported = changed_selector(config, Context(variables=variables, changed_files=files))
    except (ChangesError, RulesError) as e:
        app.abort(f"--changed: {e}", code=ExitCode.USAGE)
    for message in unsupported:
        app.display_warning(f"--changed: selected because its rules can't be evaluated locally: {message}")
    app.display_info(f"--changed: {len(selector.jobs)} test job(s) would run for the changes of this PR.")
    return selector


def _report(
    app: Application, *, modes: list[str], trigger=None, pr=None, dry_run: bool, wait: bool, exit_code: int
) -> None:
    """One telemetry log per run, early exits included, for the ACIX-2311 adoption metrics.

    dda already traces every command with its command line and actor; this adds what the run selected and
    started, so the numbers don't have to be parsed out of command lines.
    """
    try:
        if not app.telemetry.enabled:
            return
        started = [j for j in trigger.started if j.state == "played"] if trigger else []
        app.telemetry.log.write(
            {
                "message": "dda test trigger",
                "level": "info",
                "test_trigger": {
                    "modes": modes,
                    "selected_jobs": len(trigger.targets) if trigger else 0,
                    "started_jobs": sum(1 for j in started if j.role == "selected"),
                    "started_dependencies": sum(1 for j in started if j.role == "dependency"),
                    "started_cleanups": sum(1 for j in started if j.role == "cleanup"),
                    "dry_run": dry_run,
                    "wait": wait,
                    "exit_code": exit_code,
                    "actor": _actor(),
                    "pull_request": f"{pr.slug}#{pr.number}" if pr else "",
                },
            }
        )
    except Exception:  # noqa: BLE001 - telemetry must never change the command's outcome
        app.display_debug("Could not send the dda test trigger telemetry")
