from __future__ import annotations

import io
import unittest
from dataclasses import dataclass
from unittest.mock import MagicMock, Mock, patch

from invoke.context import Context

import tasks
from tasks.github_tasks import (
    Exit,
    _get_teams,
    assign_no_shipped_change_labels,
    assign_team_label,
    check_permissions,
    check_qa_labels,
    extract_test_qa_description,
    notify_community_pr,
    pr_commenter,
    pr_merge_dd_event_sender,
)
from tasks.libs.pipeline.notifications import DEFAULT_SLACK_CHANNEL
from tasks.libs.types.types import PermissionCheck


class GithubAPIMock:
    from github.PullRequest import PullRequest

    def __init__(self, pr_labels: list[str] = None, pr_files: list[str] = None, pr: PullRequest = None) -> None:
        self.pr_labels = pr_labels or []
        self.pr_files = pr_files or []
        self.assigned_labels = []
        self.pr = pr
        # self.pr.remove_from_labels = self.remove_pr_label

    def get_pr_files(self, *_args, **_kwargs):
        return self.pr_files

    def get_pr_labels(self, *_args, **_kwargs):
        return self.pr_labels + self.assigned_labels

    def add_pr_label(self, _pr_id, label_name):
        self.assigned_labels.append(label_name)

    def remove_pr_label(self, label_name):
        self.pr_labels.remove(label_name)

    def get_pr(self, _pr_id):
        return self.pr


class TestAssignTeamLabelMock(unittest.TestCase):
    CODEOWNERS_FILE = './tasks/unit_tests/testdata/codeowners.txt'

    def make_test(self, changed_files, expected_labels, pr_labels=None, possible_labels=None):
        from tasks.libs.owners.parsing import read_owners

        possible_labels = possible_labels or ['team/team-everything', 'team/team-a', 'team/team-b', 'team/team-doc']

        fake_codeowners = read_owners(TestAssignTeamLabelMock.CODEOWNERS_FILE)

        with (
            patch('tasks.libs.ciproviders.github_api.GithubAPI') as gh_mock,
            patch.object(tasks.github_tasks, 'read_owners') as read_owners_mock,
            patch.object(tasks.github_tasks, '_get_team_labels') as team_labels_mock,
        ):
            pr = unittest.mock.Mock(spec=GithubAPIMock.PullRequest)
            gh = GithubAPIMock(
                pr_labels,
                changed_files,
                pr=pr,
            )
            gh_mock.return_value = gh
            gh.pr.remove_from_labels = gh.remove_pr_label  # only for triage removal
            read_owners_mock.return_value = fake_codeowners
            team_labels_mock.return_value = possible_labels
            assign_team_label(Context())

            self.assertEqual(sorted(gh.get_pr_labels()), sorted(expected_labels))

    def test_no_match(self):
        changed_files = ['idonotexist']
        expected_labels = []

        self.make_test(changed_files, expected_labels)

    def test_no_file(self):
        changed_files = []
        expected_labels = []

        self.make_test(changed_files, expected_labels)

    def test_single_file_single_team(self):
        changed_files = ['.gitignore']
        expected_labels = ['team/team-everything']

        self.make_test(changed_files, expected_labels)

    def test_single_file_multiple_teams(self):
        changed_files = ['README.md']
        expected_labels = ['team/team-a', 'team/team-doc']

        self.make_test(changed_files, expected_labels)

    def test_multiple_files_single_team(self):
        changed_files = ['.gitlab/hello/world', '.gitlab/a.py']
        expected_labels = ['team/team-a']

        self.make_test(changed_files, expected_labels)

    def test_multiple_files_multiple_teams(self):
        changed_files = ['.gitignore', '.gitlab/security.yml']
        expected_labels = ['team/team-everything', 'team/team-b']

        self.make_test(changed_files, expected_labels)

    def test_no_skip_qa(self):
        changed_files = ['.gitignore']
        expected_labels = ['qa/done', 'team/team-everything']

        self.make_test(changed_files, expected_labels, pr_labels=['qa/done'])

    def test_invalid_team_label(self):
        changed_files = ['.gitignore']
        expected_labels = []

        self.make_test(changed_files, expected_labels, possible_labels=['team/team-doc'])

    def test_remove_triage_label_extend_teams(self):
        changed_files = ['.gitignore']
        expected_labels = ['team/team-a', 'team/team-everything']

        self.make_test(changed_files, expected_labels, pr_labels=['team/triage', 'team/team-a'])

    def test_no_remove_triage_label(self):
        changed_files = ['idonotexist']
        expected_labels = ['team/triage']

        self.make_test(changed_files, expected_labels, pr_labels=['team/triage'])


class TestAssignNoShippedChangeLabels(unittest.TestCase):
    def make_test(
        self, changed_files, expected_labels, pr_labels=None, label_author='dd-octo-sts[bot]', pr_author='someone'
    ):
        with patch('tasks.libs.ciproviders.github_api.GithubAPI') as gh_mock:
            pr = unittest.mock.Mock(spec=GithubAPIMock.PullRequest)
            pr.changed_files = len(changed_files)
            pr.user.login = pr_author
            gh = GithubAPIMock(list(pr_labels or []), changed_files, pr=pr)
            gh.pr.remove_from_labels = gh.remove_pr_label
            gh.get_pr_label_author = MagicMock(return_value=label_author)
            gh.get_pr_files_with_previous_names = gh.get_pr_files
            gh_mock.return_value = gh
            assign_no_shipped_change_labels(Context())

            self.assertEqual(sorted(gh.get_pr_labels()), sorted(expected_labels))

    def test_not_shipped(self):
        self.make_test(['doc/index.md', 'pkg/a_test.go'], ['changelog/no-changelog', 'qa/no-code-change'])

    def test_not_shipped_keep_existing_qa_label(self):
        self.make_test(['pkg/a_test.go'], ['changelog/no-changelog', 'qa/done'], pr_labels=['qa/done'])

    def test_not_shipped_already_labeled(self):
        labels = ['changelog/no-changelog', 'qa/no-code-change']
        self.make_test(['pkg/a_test.go'], labels, pr_labels=labels)

    def test_not_shipped_with_release_note(self):
        self.make_test(['releasenotes/notes/a-0123456789abcdef.yaml'], ['qa/no-code-change'])

    def test_shipped(self):
        self.make_test(['pkg/a.go', 'pkg/a_test.go'], [])

    def test_truncated_files(self):
        with patch('tasks.libs.ciproviders.github_api.GithubAPI') as gh_mock:
            pr = unittest.mock.Mock(spec=GithubAPIMock.PullRequest)
            pr.changed_files = 3001
            gh = GithubAPIMock([], ['pkg/a_test.go'], pr=pr)
            gh.get_pr_files_with_previous_names = gh.get_pr_files
            gh_mock.return_value = gh
            assign_no_shipped_change_labels(Context())

            self.assertEqual(gh.get_pr_labels(), [])

    def test_renamed_out_of_shipped_path(self):
        self.make_test(['test/foo.go', 'pkg/foo.go'], [])

    def test_shipped_remove_auto_labels(self):
        self.make_test(['pkg/a.go'], [], pr_labels=['changelog/no-changelog', 'qa/no-code-change'])

    def test_shipped_keep_human_labels(self):
        labels = ['changelog/no-changelog', 'qa/no-code-change']
        self.make_test(['pkg/a.go'], labels, pr_labels=labels, label_author='someone')

    def test_shipped_keep_bot_pr_labels(self):
        labels = ['changelog/no-changelog', 'qa/no-code-change']
        self.make_test(['pkg/a.go'], labels, pr_labels=labels, pr_author='dd-octo-sts[bot]')


class TestExtractQADescriptionFromPR(unittest.TestCase):
    def test_extract_qa_description(self):
        @dataclass
        class TestExtractBodyCase:
            name: str
            body: str
            expected: str

        testcases: list[TestExtractBodyCase] = [
            TestExtractBodyCase(
                name="Single line",
                body="""### What does this PR do?

### Motivation

### Describe how you validated your changes
I added one test
### Possible Drawbacks / Trade-offs

### Additional Notes
""",
                expected="I added one test",
            ),
            TestExtractBodyCase(
                name="Multi line",
                body="""### What does this PR do?

### Motivation

### Describe how you validated your changes
I added one unit test
and one e2e test
### Possible Drawbacks / Trade-offs

### Additional Notes
""",
                expected="""I added one unit test
and one e2e test""",
            ),
            TestExtractBodyCase(
                name="Empty description",
                body="""### What does this PR do?

### Motivation

### Describe how you validated your changes

### Possible Drawbacks / Trade-offs

### Additional Notes
""",
                expected="",
            ),
            TestExtractBodyCase(
                name="Multiline with subheaders",
                body="""### What does this PR do?

### Motivation

### Describe how you validated your changes

Here is a test description

#### Step 1

I do this

#### Step 2

Then I do that

##### Substep 2.1

Pay attentions to this

### Possible Drawbacks / Trade-offs

### Additional Notes
""",
                expected="""Here is a test description

#### Step 1

I do this

#### Step 2

Then I do that

##### Substep 2.1

Pay attentions to this""",
            ),
            TestExtractBodyCase(
                name="Single line with special characters",
                body="""### What does this PR do?

### Motivation

### Describe how you validated your changes

Here is a test description with special characters: `~!@#$,%^&*()_-+={[]}|\\:;\"'<>.?/

### Possible Drawbacks / Trade-offs

### Additional Notes
""",
                expected="Here is a test description with special characters: `~!@#$,%^&*()_-+={[]}|\\:;\"'<>.?/",
            ),
            TestExtractBodyCase(
                name="Missing test description header",
                body="""### What does this PR do?

### Motivation

### Possible Drawbacks / Trade-offs

### Additional Notes
""",
                expected="",
            ),
            TestExtractBodyCase(
                name="Missing next section header",
                body="""### What does this PR do?

### Motivation

### Describe how you validated your changes
Here is how to test this PR
""",
                expected="Here is how to test this PR",
            ),
        ]

        for tc in testcases:
            qa_description = extract_test_qa_description(tc.body)
            self.assertEqual(qa_description, tc.expected, f"Test case: {tc.name}")


class TestPRMergeDDEVentSender(unittest.TestCase):
    def test_send_pr_merge_event(self):
        @dataclass
        class TestSendPRMergeEventCase:
            name: str
            labels: list[str]
            merged: bool
            number: int
            login: str
            body: str
            ref: str
            repo_full_name: str
            expected_text: str
            expected_tags: list[str]
            dry_run: bool = False
            expected_error: str = None

        testcases: list[TestSendPRMergeEventCase] = [
            TestSendPRMergeEventCase(
                name="PR merged, qa/done label, with description",
                labels=["qa/done"],
                merged=True,
                number=123,
                login="testuser",
                body="""
### Describe how you validated your changes
This is covered by unit tests
### Possible Drawbacks / Trade-offs""",
                ref="main",
                repo_full_name="testorg/testrepo",
                expected_text="PR #123 merged to main at testorg/testrepo by testuser with QA description [This is covered by unit tests]",
                expected_tags=[
                    "repo:testorg/testrepo",
                    "pr_id:123",
                    "author:testuser",
                    "qa_label:qa/done",
                ],
                expected_error=None,
            ),
            TestSendPRMergeEventCase(
                name="PR not merged",
                labels=[],
                merged=False,
                number=123,
                login="testuser",
                body="",
                ref="main",
                repo_full_name="testorg/testrepo",
                expected_text="",
                expected_tags=[],
                expected_error="PR #123 is not merged yet",
            ),
            TestSendPRMergeEventCase(
                name="PR merged, qa/no-code-change label, no description, team label",
                labels=["qa/no-code-change"],
                merged=True,
                number=123,
                login="testuser",
                body="""
### Describe how you validated your changes

### Possible Drawbacks / Trade-offs""",
                ref="main",
                repo_full_name="testorg/testrepo",
                expected_text="PR #123 merged to main at testorg/testrepo by testuser with QA description []",
                expected_tags=[
                    "repo:testorg/testrepo",
                    "pr_id:123",
                    "author:testuser",
                    "qa_label:qa/no-code-change",
                    "qa_description:missing",
                ],
                expected_error=None,
            ),
            TestSendPRMergeEventCase(
                name="PR merged, no qa label, with description",
                labels=["team/team-a"],
                merged=True,
                number=123,
                login="testuser",
                body="""
### Describe how you validated your changes
You should do
#### Step 1
Create an ubuntu VM
#### Step 2
Install the agent
#### Step 3
Send some logs
#### Step 4
Check the logs in DD
### Possible Drawbacks / Trade-offs""",
                ref="main",
                repo_full_name="testorg/testrepo",
                expected_text="""PR #123 merged to main at testorg/testrepo by testuser with QA description [You should do
#### Step 1
Create an ubuntu VM
#### Step 2
Install the agent
#### Step 3
Send some logs
#### Step 4
Check the logs in DD]""",
                expected_tags=[
                    "repo:testorg/testrepo",
                    "pr_id:123",
                    "author:testuser",
                    "qa_label:missing",
                    "team:team-a",
                ],
                expected_error=None,
            ),
        ]

        for tc in testcases:
            with (
                patch('tasks.libs.ciproviders.github_api.GithubAPI') as gh_mock,
                patch('tasks.github_tasks.send_event') as send_event_mock,
            ):
                from github.NamedUser import NamedUser
                from github.PullRequestPart import PullRequestPart
                from github.Repository import Repository

                repo_mock = unittest.mock.Mock(spec=Repository)
                repo_mock.full_name = tc.repo_full_name

                base_mock = unittest.mock.Mock(spec=PullRequestPart)
                base_mock.ref = tc.ref
                base_mock.repo = repo_mock

                user_mock = Mock(spec=NamedUser)
                user_mock.login = tc.login

                pr_mock = unittest.mock.Mock(spec=GithubAPIMock.PullRequest)
                pr_mock.number = tc.number
                pr_mock.user = user_mock
                pr_mock.body = tc.body
                pr_mock.base = base_mock
                pr_mock.merged = tc.merged

                gh = GithubAPIMock(
                    pr_labels=tc.labels,
                    pr=pr_mock,
                )
                gh_mock.return_value = gh

                send_event_mock.return_value = None

                try:
                    pr_merge_dd_event_sender(Context(), pr_id=tc.number, dry_run=tc.dry_run)
                except Exit as exception:
                    if tc.expected_error:
                        send_event_mock.assert_not_called()
                        self.assertEqual(exception.code, 1, f"Test case: {tc.name}")
                        self.assertEqual(exception.message, tc.expected_error, f"Test case: {tc.name}")
                        continue
                    self.fail(f"Test case: {tc.name} should not have raised an error")

                if tc.expected_error:
                    self.fail(f"Test case: {tc.name} should have raised an error")

                send_event_mock.assert_called_once_with(title="PR merged", text=tc.expected_text, tags=tc.expected_tags)


class TestCheckQALabels(unittest.TestCase):
    def test_check_qa_labels(self):
        @dataclass
        class TestCheckQALabelsCase:
            name: str
            labels: list[str]
            expected_error: str = None

        testcases: list[TestCheckQALabelsCase] = [
            TestCheckQALabelsCase(
                name="No QA labels",
                labels="team/team-a",
                expected_error="No QA label set.",
            ),
            TestCheckQALabelsCase(
                name="Multiple labels",
                labels="qa/done qa/no-code-change team/team-b",
                expected_error="More than one QA label set.",
            ),
            TestCheckQALabelsCase(
                name="Single label",
                labels="qa/done team/team-a changelog/yes",
            ),
        ]

        for tc in testcases:
            try:
                check_qa_labels(Context(), tc.labels)
            except Exit as exception:
                if tc.expected_error:
                    self.assertEqual(exception.code, 1, f"Test case: {tc.name}")
                    self.assertEqual(exception.message.split("\n")[0], tc.expected_error, f"Test case: {tc.name}")
                    continue
                self.fail(f"Test case: {tc.name} should not have raised an error")


class TestCheckPermissions(unittest.TestCase):
    @patch.dict('os.environ', {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'coucou'})
    @patch('slack_sdk.WebClient', autospec=True)
    @patch("tasks.libs.ciproviders.github_api.GithubAPI", autospec=True)
    def test_repo(self, gh_mock, web_mock):
        gh_api, client_mock = MagicMock(), MagicMock()
        team_a = MagicMock(slug="secret-agent", html_url="http://secret-agent", members_count=0)
        permission = MagicMock(admin=False, push=True, pull=True, triage=True, maintain=True)
        team_a.get_repo_permission.return_value = permission
        gh_api.find_teams.return_value = [team_a]
        repo = MagicMock()
        zorro = MagicMock(login='zorro', html_url='http://zorro')
        repo.get_collaborators.return_value = [zorro]
        repo.get_collaborator_permission.return_value = 'admin'
        gh_api._repository = repo
        gh_mock.return_value = gh_api
        web_mock.return_value = client_mock
        check_permissions(Context(), "antagonist-ai")
        blocks = [
            {
                'type': 'header',
                'text': {'type': 'plain_text', 'text': ':github: antagonist-ai permissions check\n'},
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': "Teams:\n - <http://secret-agent|secret-agent>[0]: maintain\n",
                },
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': 'Total members <= 0\n',
                },
            },
            {'type': 'section', 'text': {'type': 'mrkdwn', 'text': 'Admins:\n - <http://zorro|zorro>\n'}},
        ]
        client_mock.chat_postMessage.assert_called_once_with(
            channel=DEFAULT_SLACK_CHANNEL,
            blocks=blocks,
            text=''.join(b['text']['text'] for b in blocks),
        )

    @patch.dict('os.environ', {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'coucou'})
    @patch('slack_sdk.WebClient', autospec=True)
    @patch("tasks.libs.ciproviders.github_api.GithubAPI", autospec=True)
    def test_empty_team(self, gh_mock, web_mock):
        gh_api, team_a, team_b, client_mock = MagicMock(), MagicMock(), MagicMock(), MagicMock()
        team_b.get_members.return_value = []
        team_a.slug = "secret-agent"
        team_a.html_url = "http://secret-agent"
        team_a.members_count = 0
        gh_api.get_team.return_value = team_b
        gh_api.find_teams.return_value = [team_a]
        gh_mock.return_value = gh_api
        web_mock.return_value = client_mock
        check_permissions(Context(), "antagonist-ai", PermissionCheck.TEAM)
        blocks = [
            {
                'type': 'header',
                'text': {'type': 'plain_text', 'text': ':github: antagonist-ai permissions check\n'},
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': "Teams:\n - <http://secret-agent|secret-agent>[0]: admin\n",
                },
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': 'Total members <= 0\n',
                },
            },
            {
                'type': 'section',
                'text': {'type': 'mrkdwn', 'text': 'Non contributing teams:\n - <http://secret-agent|secret-agent>\n'},
            },
        ]
        client_mock.chat_postMessage.assert_called_once_with(
            channel=DEFAULT_SLACK_CHANNEL,
            blocks=blocks,
            text=''.join(b['text']['text'] for b in blocks),
        )

    @patch.dict('os.environ', {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'coucou'})
    @patch('slack_sdk.WebClient', autospec=True)
    @patch("tasks.libs.ciproviders.github_api.GithubAPI", autospec=True)
    def test_idle_team(self, gh_mock, web_mock):
        gh_api, team_a, client_mock = MagicMock(), MagicMock(), MagicMock()
        team_a.slug = "secret-agent"
        team_a.html_url = "http://secret-agent"
        team_a.members_count = 1
        gh_api.find_teams.return_value = [team_a]
        gh_api.get_active_users.return_value = {'zorro', 'bernardo', 'garcia'}
        gh_api.get_direct_team_members.return_value = ['tornado']
        gh_mock.return_value = gh_api
        web_mock.return_value = client_mock
        check_permissions(Context(), "antagonist-ai", PermissionCheck.TEAM)
        blocks = [
            {
                'type': 'header',
                'text': {'type': 'plain_text', 'text': ':github: antagonist-ai permissions check\n'},
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': 'Teams:\n - <http://secret-agent|secret-agent>[1]: admin\n',
                },
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': 'Total members <= 1\n',
                },
            },
            {
                'type': 'section',
                'text': {'type': 'mrkdwn', 'text': 'Non contributing teams:\n - <http://secret-agent|secret-agent>\n'},
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': 'Non contributors to assess:\n',
                },
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': ' - tornado: [<http://secret-agent|secret-agent>]\n',
                },
            },
        ]
        client_mock.chat_postMessage.assert_called_once_with(
            channel=DEFAULT_SLACK_CHANNEL,
            blocks=blocks,
            text=''.join(b['text']['text'] for b in blocks),
        )

    @patch.dict('os.environ', {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'coucou'})
    @patch('slack_sdk.WebClient', autospec=True)
    @patch("tasks.libs.ciproviders.github_api.GithubAPI", autospec=True)
    def test_idle_contributor(self, gh_mock, web_mock):
        gh_api, team_a, client_mock = MagicMock(), MagicMock(), MagicMock()
        team_a.slug = "secret-agent"
        team_a.html_url = "http://secret-agent"
        team_a.members_count = 2
        gh_api.find_teams.return_value = [team_a]
        gh_api.get_active_users.return_value = {'zorro', 'bernardo', 'DonDiegoDeLaVega', 'garcia'}
        gh_api.get_direct_team_members.return_value = ['tornado', 'DonDiegoDeLaVega']
        gh_mock.return_value = gh_api
        web_mock.return_value = client_mock
        check_permissions(Context(), "antagonist-ai", PermissionCheck.TEAM)
        blocks = [
            {
                'type': 'header',
                'text': {'type': 'plain_text', 'text': ':github: antagonist-ai permissions check\n'},
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': 'Teams:\n - <http://secret-agent|secret-agent>[2]: admin\n',
                },
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': 'Total members <= 2\n',
                },
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': 'Non contributors to assess:\n',
                },
            },
            {
                'type': 'section',
                'text': {
                    'type': 'mrkdwn',
                    'text': ' - tornado: [<http://secret-agent|secret-agent>]\n',
                },
            },
        ]
        client_mock.chat_postMessage.assert_called_once_with(
            channel=DEFAULT_SLACK_CHANNEL,
            blocks=blocks,
            text=''.join(b['text']['text'] for b in blocks),
        )


class TestGetTeams(unittest.TestCase):
    CODEOWNERS_FILE = './tasks/unit_tests/testdata/codeowners.txt'

    def test_single_best_team(self):
        # /.gitlab/security.yml matches both team-b (specific) and team-a (directory)
        # so team-b has the highest count.
        changed_files = ['.gitlab/security.yml']
        self.assertEqual(
            _get_teams(changed_files, owners_file=self.CODEOWNERS_FILE, best_teams_only=True),
            ['@datadog/team-b'],
        )

    def test_two_best_teams_tie(self):
        # One file owned by team-a, one file owned by team-b -> tie (1 each)
        changed_files = ['.gitlab/hello/world', '.gitlab/security.yml']
        self.assertCountEqual(
            _get_teams(changed_files, owners_file=self.CODEOWNERS_FILE, best_teams_only=True),
            ['@datadog/team-a', '@datadog/team-b'],
        )

    def test_return_all_teams_when_best_teams_only_false(self):
        # README.md introduces team-doc in addition to team-a/team-b.
        changed_files = ['README.md', '.gitlab/hello/world', '.gitlab/security.yml']
        self.assertCountEqual(
            _get_teams(changed_files, owners_file=self.CODEOWNERS_FILE, best_teams_only=False),
            ['@datadog/team-a', '@datadog/team-b', '@datadog/team-doc'],
        )


class TestNotifyCommunityPR(unittest.TestCase):
    def notify(self, teams, title=' Fix a typo '):
        pr = MagicMock(title=title, html_url='https://github.com/DataDog/datadog-agent/pull/1')
        with (
            patch('tasks.libs.ciproviders.github_api.GithubAPI') as gh_mock,
            patch('slack_sdk.WebClient') as web_mock,
            patch.object(tasks.github_tasks, '_get_teams', return_value=teams),
            patch.dict(tasks.github_tasks.GITHUB_SLACK_MAP, {'@datadog/team-a': '#team-a'}, clear=True),
            patch.dict('os.environ', {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'token'}),
        ):
            gh_mock.return_value.get_pr.return_value = pr
            notify_community_pr(Context(), repo='DataDog/datadog-agent', pr_id=1)
            gh_mock.return_value.add_pr_label.assert_not_called()
            return web_mock.return_value.chat_postMessage

    def test_notify_owning_team(self):
        post = self.notify(teams=['@datadog/team-a'])
        post.assert_called_once_with(
            channel='#team-a',
            text=':pr: *New Community PR*\nFix a typo <https://github.com/DataDog/datadog-agent/pull/1|DataDog/datadog-agent#1>',
        )

    def test_escape_title(self):
        post = self.notify(teams=['@datadog/team-a'], title='<!channel> & co')
        post.assert_called_once_with(
            channel='#team-a',
            text=':pr: *New Community PR*\n&lt;!channel&gt; &amp; co <https://github.com/DataDog/datadog-agent/pull/1|DataDog/datadog-agent#1>',
        )

    def test_skip_unmapped_team(self):
        post = self.notify(teams=['@datadog/team-b'])
        post.assert_not_called()


class TestPrCommenter(unittest.TestCase):
    def setUp(self):
        from github import GithubException

        self.GithubException = GithubException
        self.pr = MagicMock(number=1, title="title")
        self.github = MagicMock()
        patcher = patch("tasks.libs.ciproviders.github_api.GithubAPI", return_value=self.github)
        patcher.start()
        self.addCleanup(patcher.stop)

    def comment(self, error=None):
        comment = MagicMock()
        comment.user.login = "other-app[bot]"
        if error:
            comment.edit.side_effect = error
            comment.delete.side_effect = error
        self.github.find_comment.return_value = comment
        return comment

    def test_creates(self):
        self.github.find_comment.return_value = None
        pr_commenter(Context(), title="Title", body="body", pr=self.pr)
        self.github.publish_comment.assert_called_once_with(self.pr, "## Title\n\nbody")

    def test_updates(self):
        comment = self.comment()
        pr_commenter(Context(), title="Title", body="body", pr=self.pr)
        comment.edit.assert_called_once_with("## Title\n\nbody")
        self.github.publish_comment.assert_not_called()

    def test_creates_when_comment_of_another_app_is_forbidden(self):
        self.comment(self.GithubException(403, {"message": "Resource not accessible by integration"}, None))
        with patch("sys.stdout", new_callable=io.StringIO) as stdout:
            pr_commenter(Context(), title="Title", body="body", pr=self.pr)
        self.github.publish_comment.assert_called_once_with(self.pr, "## Title\n\nbody")
        self.assertIn("Can't update the comment of other-app[bot] on PR #1, posting a new one", stdout.getvalue())
        self.assertIn("Created comment on PR #1", stdout.getvalue())

    def test_delete_forbidden_raises(self):
        comment = self.comment(self.GithubException(403, {"message": "Resource not accessible by integration"}, None))
        with self.assertRaises(self.GithubException):
            pr_commenter(Context(), title="Title", force_delete=True, pr=self.pr)
        comment.delete.assert_called_once()
        self.github.publish_comment.assert_not_called()

    def test_head_moved_skips(self):
        comment = self.comment()
        self.pr.head.sha = "b" * 40
        pr_commenter(Context(), title="Title", body="body", pr=self.pr, head_sha="a" * 40)
        comment.edit.assert_not_called()
        self.github.publish_comment.assert_not_called()

    def test_head_matches_updates(self):
        comment = self.comment()
        self.pr.head.sha = "a" * 40
        pr_commenter(Context(), title="Title", body="body", pr=self.pr, head_sha="a" * 40)
        comment.edit.assert_called_once_with("## Title\n\nbody")

    def test_rate_limit_raises(self):
        from github import RateLimitExceededException

        self.comment(RateLimitExceededException(403, {"message": "You have exceeded a secondary rate limit"}, None))
        with self.assertRaises(RateLimitExceededException):
            pr_commenter(Context(), title="Title", body="body", pr=self.pr)
        self.github.publish_comment.assert_not_called()

    def test_other_errors_raise(self):
        self.comment(self.GithubException(500, {"message": "Server error"}, None))
        with self.assertRaises(self.GithubException):
            pr_commenter(Context(), title="Title", body="body", pr=self.pr)
        self.github.publish_comment.assert_not_called()
