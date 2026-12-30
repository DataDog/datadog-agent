from __future__ import annotations

import functools
import json
import os
from collections import Counter
from string import Template

from invoke.context import Context
from invoke.exceptions import Exit
from invoke.tasks import task

from tasks.libs.common.color import Color, color_message
from tasks.libs.common.constants import GITHUB_ORG, GITHUB_REPO_NAME, REPO_NAME
from tasks.libs.common.datadog_api import send_event
from tasks.libs.owners.linter import (
    ai_artefacts_have_owner,
    codeowner_has_orphans,
    directory_has_packages_without_owner,
    skills_use_agents_directory,
)
from tasks.libs.owners.parsing import read_owners
from tasks.libs.pipeline.notifications import DEFAULT_SLACK_CHANNEL, GITHUB_SLACK_MAP
from tasks.libs.types.types import PermissionCheck

TEMPLATED_PR_STATE_QUERY = Template(
    """
query {
  repository (owner: "$organization", name: "$repository") {
    pullRequest(number: $id) {
      reviewDecision
      state
      statusCheckRollup {
        state
      }
      mergeable
      mergeStateStatus
      locked
    }
  }
}
"""
)

ALL_TEAMS = '@datadog/agent-community-eng'
QA_LABELS = {'qa/done', 'qa/no-code-change', 'qa/rc-required'}
QA_SKIP_LABEL = 'qa/no-code-change'
CHANGELOG_SKIP_LABEL = 'changelog/no-changelog'
# Identity of the GitHub app token used by the add-label-pr workflows
LABEL_BOT = 'dd-octo-sts[bot]'


@task
def is_pr_ready(ctx, git_ref: str, target_branch: str | None = None):
    """Exit with code 0 if the PR for the given branch exists and is ready (not draft), 1 otherwise.

    If --target-branch is set, also checks that the PR targets the given branch.
    """
    from tasks.libs.ciproviders.github_api import GithubAPI

    github = GithubAPI()
    prs = list(github.get_pr_for_branch(git_ref))
    if not prs:
        print(color_message(f"No open PR found for branch {git_ref!r}", "yellow"))
        raise Exit(code=1)
    if prs[0].draft:
        print(color_message(f"PR for branch {git_ref!r} is a draft", "yellow"))
        raise Exit(code=1)
    if target_branch and prs[0].base.ref != target_branch:
        print(color_message(f"PR for branch {git_ref!r} targets {prs[0].base.ref!r}, not {target_branch!r}", "yellow"))
        raise Exit(code=1)
    print(color_message(f"PR for branch {git_ref!r} is ready", "green"))


@task
def lint_codeowner(ctx, owners_file=".github/CODEOWNERS"):
    """
    Run multiple checks on the provided CODEOWNERS file
    """

    base = os.path.dirname(os.path.abspath(__file__))
    root_folder = os.path.join(base, "..")
    os.chdir(root_folder)

    exit_code = 0

    # Getting GitHub CODEOWNER file content
    owners = read_owners(owners_file)

    # Define linters
    linters = [
        directory_has_packages_without_owner,
        codeowner_has_orphans,
        functools.partial(ai_artefacts_have_owner, ctx),
        functools.partial(skills_use_agents_directory, ctx),
    ]

    # Execute linters
    for linter in linters:
        if linter(owners):
            exit_code = 1

    raise Exit(code=exit_code)


@task
def get_milestone_id(_, milestone):
    # Local import as github isn't part of our default set of installed
    # dependencies, and we don't want to propagate it to files importing this one
    from tasks.libs.ciproviders.github_api import GithubAPI

    gh = GithubAPI()
    m = gh.get_milestone_by_name(milestone)
    if not m:
        raise Exit(f'Milestone {milestone} wasn\'t found in the repo', code=1)
    print(m.number)


def _get_teams(changed_files, owners_file='.github/CODEOWNERS', best_teams_only=True) -> list[str]:
    """Returns a list of teams that are responsible for changed files

    :param changed_files: list of changed files
    :param owners_file: path to the CODEOWNERS file
    :param best_teams_only: if True, returns only the teams with the most changed files
    """
    codeowners = read_owners(owners_file)

    team_counter = Counter()
    for file in changed_files:
        owners = [name for (kind, name) in codeowners.of(file) if kind == 'TEAM']
        team_counter.update(owners)

    team_count = team_counter.most_common()
    if team_count == []:
        return []

    _, best_count = team_count[0]
    if best_teams_only:
        return [team.casefold() for (team, count) in team_count if count == best_count]
    return [team.casefold() for (team, _) in team_count]


def _get_team_labels():
    import toml

    with open('.ddqa/config.toml') as f:
        data = toml.loads(f.read())

    labels = []
    for team in data['teams'].values():
        labels.extend(team.get('github_labels', []))
    return labels


@task
def assign_team_label(_, pr_id=-1):
    """
    Assigns the github team label name if teams can
    be deduced from the changed files.
    Removes the team/triage label if it exists.
    """
    from tasks.libs.ciproviders.github_api import GithubAPI, get_ci_repository

    gh = GithubAPI(get_ci_repository())
    # Fetch all teams first, and early return if no team is found
    teams = _get_teams(gh.get_pr_files(pr_id), best_teams_only=False)
    if teams == []:
        print('No team found')
        return

    # Remove 'team/triage' label if it exists
    if 'team/triage' in gh.get_pr_labels(pr_id):
        _remove_pr_label(gh, pr_id, 'team/triage')

    _assign_pr_team_labels(gh, pr_id, teams)


def _remove_pr_label(gh, pr_id, label):
    """
    Remove a label from a pull request
    """
    pr = gh.get_pr(pr_id)
    pr.remove_from_labels(label)


def _assign_pr_team_labels(gh, pr_id, teams):
    """
    Assign team labels (team/team-name) for each team (@datadog/team-name)
    """
    import github

    # Get labels
    all_team_labels = _get_team_labels()
    team_labels = [f"team{team.removeprefix('@datadog')}" for team in teams]

    # Assign label
    for label_name in team_labels:
        if label_name not in all_team_labels:
            print(label_name, 'cannot be found in .ddqa/config.toml, skipping')
        else:
            try:
                gh.add_pr_label(pr_id, label_name)
                print(label_name, 'label assigned to the pull request')
            except github.GithubException:
                print(f'Failed to assign label {label_name}')


@task
def assign_no_shipped_change_labels(_, pr_id=-1):
    """
    Assigns the 'changelog/no-changelog' and 'qa/no-code-change' labels if the PR
    changes no file used to build an Agent package or image.
    Removes them if they were assigned by this task and the PR now changes shipped files.
    """
    from tasks.libs.ciproviders.github_api import GithubAPI, get_ci_repository
    from tasks.libs.common.shipped_files import touches_shipped_files

    gh = GithubAPI(get_ci_repository())
    pr = gh.get_pr(pr_id)
    # A file renamed out of a shipped path removes it from the deliveries
    files = gh.get_pr_files_with_previous_names(pr_id)
    labels = set(gh.get_pr_labels(pr_id))
    # The API lists at most 3000 files, consider the remaining ones as shipped
    shipped = pr.changed_files > 3000 or touches_shipped_files(files)

    if not shipped:
        has_release_note = any(file.startswith(('releasenotes/notes/', 'releasenotes-dca/notes/')) for file in files)
        if CHANGELOG_SKIP_LABEL not in labels and not has_release_note:
            gh.add_pr_label(pr_id, CHANGELOG_SKIP_LABEL)
            print(CHANGELOG_SKIP_LABEL, 'label assigned to the pull request')
        if not labels & QA_LABELS:
            gh.add_pr_label(pr_id, QA_SKIP_LABEL)
            print(QA_SKIP_LABEL, 'label assigned to the pull request')
        return

    # Bot authored PRs set these labels themselves, with the same identity as this task
    if pr.user.login.endswith('[bot]'):
        return
    for label in (CHANGELOG_SKIP_LABEL, QA_SKIP_LABEL):
        if label in labels and gh.get_pr_label_author(pr_id, label) == LABEL_BOT:
            _remove_pr_label(gh, pr_id, label)
            print(label, 'label removed from the pull request as it now changes shipped files')


@task
def notify_community_pr(_, repo='', pr_id=-1):
    """
    Will notify the teams owning the changed files about a community PR
    """
    from slack_sdk import WebClient

    from tasks.libs.ciproviders.github_api import GithubAPI

    gh = GithubAPI()
    pr = gh.get_pr(pr_id)

    # Find teams corresponding to file changes
    teams = _get_teams(gh.get_pr_files(pr_id)) or [ALL_TEAMS]
    channels = [GITHUB_SLACK_MAP[team.lower()] for team in teams if team if team.lower() in GITHUB_SLACK_MAP]

    # Remove duplicates
    channels = list(set(channels))

    # Create message
    # Escape Slack control characters: the title comes from an external contributor
    title = pr.title.strip().replace('&', '&amp;').replace('<', '&lt;').replace('>', '&gt;')
    message = f':pr: *New Community PR*\n{title} <{pr.html_url}|{repo}#{pr_id}>'

    # Post message
    client = WebClient(os.environ['SLACK_DATADOG_AGENT_BOT_TOKEN'])
    for channel in channels:
        client.chat_postMessage(channel=channel, text=message)


@task
def ask_backport_owner(_, pr_id: int, branches: str, explanation: str = '', confidence: str = 'LOW', ttl: int = 7200):
    """
    Ask the owner of a merged PR on Slack which release branches to backport it to.

    Sends the owner a DM with one button per candidate branch, plus "Apply selection" and
    "No backport needed", then waits up to `ttl` seconds for their answer over Socket Mode.
    This task never labels the PR. It prints the outcome (add | dismiss | timeout | no_recipient)
    and the confirmed branches. On GitHub Actions it also writes them to $GITHUB_OUTPUT.

    Requires SLACK_DATADOG_AGENT_BOT_TOKEN (bot token) and SLACK_BACKPORT_APP_TOKEN (app-level
    token with connections:write). Running it while a CI run is listening can drop clicks, because
    Slack delivers each click to only one Socket Mode connection of the app.

    Example: dda inv github.ask-backport-owner --pr-id 59984 --branches 7.85.x,7.86.x --ttl 600
    """
    from tasks.libs.ciproviders.github_api import GithubAPI
    from tasks.libs.notify.backport import CONFIDENCE_LEVELS, BackportRequest, valid_branches
    from tasks.libs.notify.backport import ask_backport_owner as ask

    candidates = valid_branches(branches)
    if not candidates:
        print(f"No valid release branch in {branches!r}, nothing to ask about")
        return
    confidence = confidence.strip().upper()
    if confidence not in CONFIDENCE_LEVELS:
        confidence = 'LOW'

    pr = GithubAPI().get_pr(int(pr_id))
    request = BackportRequest(
        pr_number=pr.number,
        pr_title=pr.title,
        pr_url=pr.html_url,
        branches=candidates,
        explanation=explanation.strip(),
        confidence=confidence,
        ttl=int(ttl),
    )
    outcome, chosen = ask(
        pr, request, os.environ['SLACK_DATADOG_AGENT_BOT_TOKEN'], os.environ['SLACK_BACKPORT_APP_TOKEN']
    )

    print(f"Outcome: {outcome} {','.join(chosen)}")
    if 'GITHUB_OUTPUT' in os.environ:
        with open(os.environ['GITHUB_OUTPUT'], 'a') as f:
            f.write(f"outcome={outcome}\nbranches={','.join(chosen)}\n")


@task
def milestone_pr_team_stats(_: Context, milestone: str, team: str):
    """
    This task prints statistics about the PRs opened by a given team and
    merged in the given milestone.
    """
    from tasks.libs.ciproviders.github_api import GithubAPI

    gh = GithubAPI()
    team_members = gh.get_team_members(team)
    authors = ' '.join("author:" + member.login for member in team_members)
    common_query = f'repo:{GITHUB_REPO_NAME} is:pr is:merged milestone:{milestone} {authors}'

    no_code_changes_query = common_query + ' label:qa/no-code-change'
    no_code_changes = gh.search_issues(no_code_changes_query).totalCount

    qa_done_query = common_query + ' -label:qa/no-code-change label:qa/done'
    qa_done = gh.search_issues(qa_done_query).totalCount

    with_qa_query = common_query + ' -label:qa/no-code-change -label:qa/done'
    with_qa = gh.search_issues(with_qa_query).totalCount

    print("no code changes :", no_code_changes)
    print("qa done :", qa_done)
    print("with qa :", with_qa)
    print("proportion of PRs with code changes and QA done :", 100 * qa_done / (qa_done + with_qa), "%")


@task
def pr_commenter(
    _,
    title: str,
    body: str = '',
    body_file: str = '',
    pr_id: int = 0,
    pr=None,
    verbose: bool = True,
    delete: bool = False,
    force_delete: bool = False,
    echo: bool = False,
    fail_on_pr_missing: bool = False,
    head_sha: str = '',
):
    """
    Will comment or update current comment posted on the PR with the new data.
    The title is used to identify the comment to update.

    - pr_id: If None, will use $CI_COMMIT_BRANCH to identify which PR to comment on.
    - pr: Pass an existing PR object to avoid an additional GitHub API call.
    - delete: If True and the body is empty, will delete the comment.
    - force_delete: Won't throw error if the comment to delete is not found.
    - echo: Print comment content to stdout.
    - fail_on_pr_missing: If True, will raise an error if the PR is not found. Only a warning is printed otherwise.
    - head_sha: If set, the comment is left unchanged when the head of the PR is another commit, e.g. for the results of
      a pipeline that a later push superseded.

    Inspired by the pr-commenter binary from <https://github.com/DataDog/devtools>
    See tasks.libs.ciproviders.pr_comment_layout for the layout shared by the comments of CI results.

    The comment is the latest one with the `## <title>` line. When the token can't update it (HTTP 403), e.g. because
    another GitHub app posted it, a new comment is created. A deletion that fails still raises.
    """

    from github import GithubException, RateLimitExceededException

    from tasks.libs.ciproviders.github_api import GithubAPI

    assert not body_file or not body, "Use either body or body_file, not both"

    if body_file:
        with open(body_file) as f:
            body = f.read()

    if force_delete:
        delete = True

    if not body and not delete:
        return

    assert not delete or not body, "Use delete with an empty body to delete the comment"

    github = GithubAPI()

    # Use provided PR object if available, otherwise fetch from API
    if pr is None:
        if pr_id == 0:
            branch = os.environ["CI_COMMIT_BRANCH"]
            prs = list(github.get_pr_for_branch(branch))
            if len(prs) == 0 and not fail_on_pr_missing:
                print(f'{color_message("Warning", Color.ORANGE)}: No PR found for branch {branch}, skipping PR comment')
                return
            assert len(prs) == 1, f"Expected 1 PR for branch {branch}, found {len(prs)} PRs"
            pr = prs[0]
        else:
            pr = github.get_pr(pr_id)

    if head_sha and pr.head.sha != head_sha:
        if verbose:
            print(
                f'{color_message("Warning", Color.ORANGE)}: The head of PR #{pr.number} is now {pr.head.sha[:8]}, not {head_sha[:8]}: leaving the comment unchanged'
            )
        return

    # Created / updated / deleted comment
    action = ''
    header = f'## {title}'
    content = f'{header}\n\n{body}'

    comment = github.find_comment(pr, header)

    if comment:
        if delete:
            comment.delete()
            action = 'Deleted'
        else:
            try:
                comment.edit(content)
                action = 'Updated'
            except GithubException as e:
                # The token can't edit the comment of another author, e.g. one posted by another GitHub app: post a new
                # one. A 403 for any other reason, e.g. a lost repository access, makes the new comment fail too.
                # GitHub also answers 403 to secondary rate limits, which aren't about the author.
                if e.status != 403 or isinstance(e, RateLimitExceededException):
                    raise
                author = comment.user.login if comment.user else 'unknown'
                print(
                    f'{color_message("Warning", Color.ORANGE)}: Can\'t update the comment of {author} on PR #{pr.number}, posting a new one: {e}'
                )
                github.publish_comment(pr, content)
                action = 'Created'
    else:
        if delete and force_delete:
            if verbose:
                print('Comment to delete not found, skipping')
            return
        else:
            assert not delete, 'Comment to delete not found'

        github.publish_comment(pr, content)
        action = 'Created'

    if echo:
        if verbose:
            print('Content:\n')
        print(content)
        print()

    if verbose:
        print(f"{action} comment on PR #{pr.number} - {pr.title}")


@task
def pr_merge_dd_event_sender(
    _,
    pr_id: int | None = None,
    dry_run: bool = False,
):
    """
    Sends a PR merged event to Datadog with the following tags:
    - repo:datadog-agent
    - pr:<pr_number>
    - author:<pr_author>
    - qa_label:missing if the PR doesn't have the qa/done or qa/no-code-change label
    - qa_description:missing if the PR doesn't have a test/QA description section

    - pr_id: If None, will use $CI_COMMIT_BRANCH to identify which PR
    """

    from tasks.libs.ciproviders.github_api import GithubAPI

    github = GithubAPI()

    if pr_id is None:
        branch = os.environ["CI_COMMIT_BRANCH"]
        prs = list(github.get_pr_for_branch(branch))
        assert len(prs) == 1, f"Expected 1 PR for branch {branch}, found {len(prs)} PRs"
        pr = prs[0]
    else:
        pr = github.get_pr(int(pr_id))

    if not pr.merged:
        raise Exit(f"PR #{pr.number} is not merged yet", code=1)

    tags = [f'repo:{pr.base.repo.full_name}', f'pr_id:{pr.number}', f'author:{pr.user.login}']
    labels = set(github.get_pr_labels(pr.number))
    qa_labels = QA_LABELS.intersection(labels)
    if len(qa_labels) == 0:
        tags.append('qa_label:missing')
    else:
        tags.extend([f"qa_label:{label}" for label in qa_labels])

    qa_description = extract_test_qa_description(pr.body)
    if qa_description == '':
        tags.append('qa_description:missing')

    tags.extend([f"team:{label.removeprefix('team/')}" for label in labels if label.startswith('team/')])
    title = "PR merged"
    text = f"PR #{pr.number} merged to {pr.base.ref} at {pr.base.repo.full_name} by {pr.user.login} with QA description [{qa_description}]"

    if dry_run:
        print(f'''I would send the following event to Datadog:

title: {title}
text: {text}
tags: {tags}''')
        return

    send_event(
        title=title,
        text=text,
        tags=tags,
    )

    print(f"Event sent to Datadog for PR #{pr.number}")


def extract_test_qa_description(pr_body: str | None) -> str:
    """
    Extract the test/QA description section from the PR body
    """
    if not pr_body:
        return ''
    # Extract the test/QA description section from the PR body
    # Based on PULL_REQUEST_TEMPLATE.md
    pr_body_lines = pr_body.splitlines()
    index_of_test_qa_section = -1
    for i, line in enumerate(pr_body_lines):
        if line.startswith('### Describe how you validated your changes'):
            index_of_test_qa_section = i
            break
    if index_of_test_qa_section == -1:
        return ''
    index_of_next_section = len(pr_body_lines)
    for i in range(index_of_test_qa_section + 1, len(pr_body_lines)):
        if pr_body_lines[i].startswith('### '):
            index_of_next_section = i
            break
    if index_of_next_section == -1:
        return ''
    return '\n'.join(pr_body_lines[index_of_test_qa_section + 1 : index_of_next_section]).strip()


@task
def assign_codereview_label(_, pr_id=-1):
    """
    Assigns a code review complexity label based on PR attributes (files changed, additions, deletions, comments)
    """
    from tasks.libs.ciproviders.github_api import GithubAPI, get_ci_repository

    gh = GithubAPI(get_ci_repository())
    complexity = gh.get_codereview_complexity(pr_id)
    gh.update_review_complexity_labels(pr_id, complexity)


@task
def agenttelemetry_list_change_ack_check(_, pr_id=-1):
    """
    Change to `comp/core/agenttelemetry/impl/config.go` file requires to acknowledge
    potential changes to Agent Telemetry metrics. If Agent Telemetry metric list has been changed,
    the PR should be labeled with `need-change/agenttelemetry-governance` and follow
    `Agent Telemetry Governance` instructions to potentially perform additional changes. See
    https://datadoghq.atlassian.net/wiki/spaces/ASUP/pages/4340679635/Agent+Telemetry+Governance
    for details.
    """
    from tasks.libs.ciproviders.github_api import GithubAPI, get_ci_repository

    gh = GithubAPI(get_ci_repository())

    labels = gh.get_pr_labels(pr_id)
    files = gh.get_pr_files(pr_id)
    if "comp/core/agenttelemetry/impl/config.go" in files:
        if "need-change/agenttelemetry-governance" not in labels:
            message = f"{color_message('Error', 'red')}: If you change the `comp/core/agenttelemetry/impl/config.go` file, you need to add `need-change/agenttelemetry-governance` label. If you have access, please follow the instructions specified in https://datadoghq.atlassian.net/wiki/spaces/ASUP/pages/4340679635/Agent+Telemetry+Governance"
            raise Exit(message, code=1)
        else:
            print(
                "'need-change/agenttelemetry-governance' label found on the PR: potential change to Agent Telemetry metrics is acknowledged and the governance instructions are followed."
            )


@task
def get_required_checks(_, branch: str = "main"):
    """
    For this task to work:
        - A Personal Access Token (PAT) needs the "repo" permissions.
        - A fine-grained token needs the "Administration" repository permissions (read).
    """
    from tasks.libs.ciproviders.github_api import GithubAPI

    gh = GithubAPI()
    required_checks = gh.get_branch_required_checks(branch)
    print(required_checks)


@task(iterable=['check'])
def add_required_checks(_, branch: str, check: str, force: bool = False):
    """
    For this task to work:
        - A Personal Access Token (PAT) needs the "repo" permissions.
        - A fine-grained token needs the "Administration" repository permissions (write).

    Use it like this:
    dda inv github.add-required-checks --branch=main --check="dd-gitlab/lint_codeowners" --check="dd-gitlab/lint_components"
    """
    from tasks.libs.ciproviders.github_api import GithubAPI

    if not check:
        raise Exit(color_message("No check name provided, exiting", Color.RED), code=1)

    gh = GithubAPI()
    gh.add_branch_required_check(branch, check, force)


@task
def check_qa_labels(_, labels: str):
    """
    Check if the PR has one of qa/[done|no-code-change|rc-required] label
    """
    labels = set(labels.split(" "))
    qa_labels = QA_LABELS.intersection(labels)
    docs = "\n".join(
        [
            "You must set one of:",
            "- 'qa/no-code-change' if your PR does not contain changes to the agent code or has no impact to the agent functionalities",
            "  Examples: code owner changes, e2e test framework changes, documentation changes",
            "- 'qa/done' if your PR contains changes impacting the Agent binary code that are validated through automated tests, double checked through manual validation if needed.",
            "  If you want additional validation by a second person, you can ask reviewers to do it. Describe how to set up an environment for manual tests in the PR description. Manual validation is expected to happen on every commit before merge.",
            "  Any manual validation step should then map to an automated test. Manual validation should not substitute automation, minus exceptions not supported by test tooling yet.",
            "- 'qa/rc-required' if your PR changes require validation on the Release Candidate. Examples are changes that need workloads that we cannot emulate, or changes that require validation on prod during RC deployment",
            "",
            "See https://datadoghq.atlassian.net/wiki/spaces/agent/pages/3341649081/QA+Best+Practices for more details.",
        ]
    )
    if len(qa_labels) == 0:
        raise Exit(f"No QA label set.\n{docs}", code=1)
    if len(qa_labels) > 1:
        raise Exit(f"More than one QA label set.\n{docs}", code=1)
    print("QA label set correctly")


@task
def print_pr_state(_, id):
    """Print the PR merge state if the PR is stuck within the merge queue."""

    from tasks.libs.ciproviders.github_api import GithubAPI

    # Template.substitute applies in a single pass: an id containing a placeholder
    # name cannot be rewritten by a later replace() (same for the org and repo names).
    query = TEMPLATED_PR_STATE_QUERY.substitute(organization=GITHUB_ORG, repository=REPO_NAME, id=id)

    gh = GithubAPI()
    res = gh.graphql(query)

    print(json.dumps(res, indent=2))


@task
def check_permissions(
    _, name: str, check: PermissionCheck = PermissionCheck.REPO, channel: str = DEFAULT_SLACK_CHANNEL
):
    """
    Check the permissions on a given repository or team.
      - list contributing teams on the repository or subteams
      - list teams with not any contributors
      - list members without any contribution in the last period

    """
    from tasks.libs.ciproviders.github_api import GithubAPI
    from tasks.libs.common.slack import format_teams, header_block, markdown_block
    from tasks.libs.notify.permissions import list_permissions

    if check == PermissionCheck.TEAM:
        gh = GithubAPI()
        root = gh.get_team(name)
        depth = None
        admins = list(root.get_members(role='maintainer'))
    else:
        gh = GithubAPI(f"datadog/{name}")
        root = gh._repository
        depth = 1
        admins = [
            c for c in root.get_collaborators(affiliation='direct') if root.get_collaborator_permission(c) == 'admin'
        ]

    all_teams = gh.find_teams(
        root,
        depth=depth,
    )

    # List information of teams in <name>
    blocks = [header_block(f":github: {name} permissions check\n")]
    blocks.extend(format_teams(name, check, all_teams))

    # Add admins
    if len(admins) > 0:
        admins = [f" - <{admin.html_url}|{admin.login}>\n" for admin in admins]
        block = f"Admins:\n{''.join(admins)}"
        blocks.append(markdown_block(block))

    if check == PermissionCheck.TEAM:
        # For agent-all, list non contributors (team or members) to remove or look at.
        contributors = 'agent-contributors'
        non_contributing_teams, contributors_to_remove, membership = list_permissions(gh, name, all_teams, contributors)

        if len(non_contributing_teams) > 0:
            teams = [f" - {team}\n" for team in non_contributing_teams]
            block = f"Non contributing teams:\n{''.join(teams)}"
            blocks.append(markdown_block(block))

        if len(contributors_to_remove) > 0:
            block = f"Non contributors to remove from <https://github.com/orgs/{GITHUB_ORG}/teams/{contributors}|{contributors}> team:\n{','.join(contributors_to_remove)}"
            blocks.append(markdown_block(block))

        if len(membership) > 0:
            block = "Non contributors to assess:\n"
            blocks.append(markdown_block(block))
            for member, teams in membership.items():
                block = f" - {member}: [{', '.join(teams)}]\n"
                blocks.append(markdown_block(block))
    # Send message to slack
    from slack_sdk import WebClient

    client = WebClient(token=os.environ['SLACK_DATADOG_AGENT_BOT_TOKEN'])
    message = ''.join(b['text']['text'] for b in blocks)
    print(message)
    MAX_BLOCKS = 50
    for idx in range(0, len(blocks), MAX_BLOCKS):
        client.chat_postMessage(channel=channel, blocks=blocks[idx : idx + MAX_BLOCKS], text=message)
