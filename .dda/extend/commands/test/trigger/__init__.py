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


@dynamic_command(short_help="Start selected manual jobs on a PR's existing pipeline")
@click.option(
    "--job",
    "-j",
    "jobs",
    multiple=True,
    help="Name of the job to start; `*` and `?` are wildcards (quote them). Repeatable.",
)
@click.option(
    "--pr", "pr_reference", help="Pull request: number, owner/repo#N or URL. Default: the current branch's PR."
)
@click.option("--repo", help="owner/repo of the pull request, when --pr is a bare number outside a checkout.")
@click.option("--dry-run", is_flag=True, help="Show what would be started, start nothing.")
@click.option("--yes", "-y", is_flag=True, help=f"Do not ask for confirmation above {CONFIRM_THRESHOLD} jobs.")
@click.option("--json", "as_json", is_flag=True, help="Print one JSON document on stdout; progress goes to stderr.")
@pass_app
def cmd(
    app: Application,
    *,
    jobs: tuple[str, ...],
    pr_reference: str | None,
    repo: str | None,
    dry_run: bool,
    yes: bool,
    as_json: bool,
) -> None:
    """
    Start selected manual jobs on the pull request's existing pipeline.

    No new pipeline is created: only jobs that are already manual on the newest DDCI request
    for the PR head commit are started. Tokens are minted on demand by ddtool, so nothing has to be
    configured. Right after a push, the command waits up to 5 minutes for the pipeline to be created.

    Exit codes: 0 all started; 1 usage error; 2 some selections are not playable yet (pipeline still
    running, re-run later); 3 ddtool/ddci-api unavailable or partial job list; 4 a selection matched
    no manual job; 5 a job could not be started.

    Examples:

        dda test trigger --job 'new-e2e-process*' --dry-run

        dda test trigger --pr 12345 --job new-e2e-language-detection --json
    """
    import json

    from ci_trigger.ddci import DdciClient
    from ci_trigger.gitlab import GitlabClient, JobStarter
    from ci_trigger.http import CiApiError
    from ci_trigger.plan import ExitCode, Selector, build_plan, execute_plan, select_request
    from ci_trigger.pr import PullRequestError, resolve_pull_request

    context: dict = {}

    def fail(message: str, code: int):
        """Exit early; with --json, still print a document scripts can read."""
        if as_json:
            document = {"error": message, "exit_code": int(code), "dry_run": dry_run, **context}
            app.output(json.dumps(document, indent=2), markup=False)
        app.abort(message, code=int(code))

    selectors = [Selector("job", pattern) for pattern in jobs]
    if not selectors:
        fail("Nothing selected: pass at least one --job.", ExitCode.USAGE)

    try:
        pr = resolve_pull_request(pr_reference, repo)
    except PullRequestError as e:
        fail(str(e), ExitCode.USAGE)
    context["pull_request"] = {"url": pr.url, "number": pr.number, "head_sha": pr.head_sha}

    if pr.state != "OPEN":
        app.display_warning(f"{pr.url} is {pr.state.lower()}.")

    client = DdciClient()
    try:
        with app.status(f"Finding the DDCI request of {pr.slug}#{pr.number} at {pr.head_sha[:10]}"):
            request = select_request(
                client.find_requests(
                    organization=pr.owner, repository=pr.repo, commit=pr.head_sha, pull_request=pr.number
                )
            )
        if request is None:
            fail(
                f"No DDCI request yet for the head commit {pr.head_sha} of {pr.url}. "
                "Push, or wait for the pipeline to be created, then re-run.",
                ExitCode.PENDING,
            )
        context["request"] = {"id": request.id, "ui_url": request.ui_url, "status": request.status}
        with app.status("Listing manual jobs"):
            manual = client.wait_for_manual_jobs(request.id)
        if manual.submission_pending:
            fail("The pipeline is still being created; re-run in a few minutes.", ExitCode.PENDING)
    except CiApiError as e:
        fail(str(e), ExitCode.UNAVAILABLE)

    plan = build_plan(request, manual, selectors)

    app.display_info(f"Pipeline: {request.ui_url or request.id} ({request.status.lower()})")
    if plan.jobs:
        app.display_info(f"{'Would start' if dry_run else 'Starting'} {len(plan.jobs)} job(s):")
        for job in plan.jobs:
            app.display_info(f"  {job.name}  [{job.stage}]  ({', '.join(job.selected_by)})")
    if plan.is_partial and not plan.unmatched:
        app.display_warning("ddci-api returned a partial job list: some matching jobs may be missing.")
    for selection in plan.unmatched:
        if plan.is_partial:
            app.display_warning(f"{selection}: no match, but ddci-api returned a partial job list.")
        elif plan.request_finished:
            app.display_warning(f"{selection}: matches no manual job on this pipeline.")
        else:
            app.display_warning(
                f"{selection}: matches no manual job yet; jobs whose needs are still running are not listed."
            )

    if (
        not dry_run
        and len(plan.jobs) > CONFIRM_THRESHOLD
        and not yes
        and not app.confirm(f"Start {len(plan.jobs)} jobs?", default=False)
    ):
        fail("Aborted.", ExitCode.USAGE)

    if not dry_run and plan.jobs:

        def report(job):
            if job.state == "played":
                app.display_success(f"started {job.name}")
            else:
                app.display_error(f"failed to start {job.name}: {job.error}")

        execute_plan(JobStarter(client, GitlabClient()), plan, on_progress=report)
        not_attempted = [job.name for job in plan.jobs if job.state == "not_attempted"]
        if not_attempted:
            app.display_error(f"Stopped before starting {len(not_attempted)} job(s): {', '.join(not_attempted)}")

    result = plan.to_dict()
    result["pull_request"] = {"url": pr.url, "number": pr.number, "head_sha": pr.head_sha}
    result["dry_run"] = dry_run
    if as_json:
        app.output(json.dumps(result, indent=2), markup=False)
    code = plan.exit_code()
    if code != ExitCode.OK:
        app.abort(code=int(code))
