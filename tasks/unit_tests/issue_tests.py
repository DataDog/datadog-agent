import types
import unittest
from unittest.mock import MagicMock, patch

from invoke.context import MockContext

from tasks.issue import (
    DEFAULT_SLACK_CHANNEL,
    GITHUB_SLACK_REVIEW_MAP,
    _get_team_file_counts,
    ask_reviews,
)
from tasks.libs.ciproviders.github_api import get_pr_size


class TestAskReviews(unittest.TestCase):
    def setUp(self):
        # The tests below clear and refill the module-level map: restore it afterwards so they don't leak
        # into other tests (e.g. the CODEOWNERS routing checks).
        patcher = patch.dict(GITHUB_SLACK_REVIEW_MAP)
        patcher.start()
        self.addCleanup(patcher.stop)

    @patch('builtins.print')
    @patch(
        'os.environ',
        {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token'},
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    @patch('tasks.issue.get_pr_size', new=MagicMock(return_value='medium'))
    @patch('tasks.issue._get_team_file_counts')
    def test_label_with_ask_review(self, file_counts_mock, slack_mock, gh_mock, _):
        pr_mock = MagicMock()
        pr_mock.title = "This is a revert"
        pr_mock.base.ref = "main"
        pr_mock.get_labels.return_value = [types.SimpleNamespace(name='ask-review')]
        pr_mock.get_commits.return_value = [
            MagicMock(commit=MagicMock(message="Revert \"This is a feature\"\n\nThis reverts commit 1234567890")),
        ]
        pr_mock.html_url = "https://github.com/foo/bar/pull/1"
        pr_mock.title = "Nominal PR"

        pr_mock.user.login = "actorlogin"
        pr_mock.user.name = None

        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        file_counts_mock.return_value = {'team1': 3, 'team2': 2}

        emoji_list = {'emoji': {'wave': 'url1', 'waves': 'url2', 'microwave': 'urlx'}}
        slack_client = MagicMock()
        slack_client.emoji_list.return_value = types.SimpleNamespace(data=emoji_list)
        slack_mock.return_value = slack_client

        # Fill GITHUB_SLACK_REVIEW_MAP to have separate channels for each team
        GITHUB_SLACK_REVIEW_MAP.clear()
        GITHUB_SLACK_REVIEW_MAP['@datadog/team1'] = 'channel1'
        GITHUB_SLACK_REVIEW_MAP['@datadog/team2'] = 'channel2'

        ask_reviews(MockContext(), 5, "labeled", team_slugs=["team1", "team2"])
        channels = [call.kwargs['channel'] for call in slack_client.chat_postMessage.mock_calls]
        self.assertIn('channel1', channels)
        self.assertIn('channel2', channels)
        self.assertEqual(len(slack_client.chat_postMessage.mock_calls), 2)  # 2 channels
        # Verify personalized messages
        for call in slack_client.chat_postMessage.mock_calls:
            text = call.kwargs['text']
            self.assertIn('`medium` PR', text)
            self.assertIn('file(s) to review', text)

    @patch('builtins.print')
    @patch(
        'os.environ',
        {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token'},
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    def test_no_review_label(self, slack_mock, gh_mock, print_mock):
        """Test that any PR with no-review label is skipped (independent of event type)"""
        pr_mock = MagicMock()
        pr_mock.title = "WIP: Experimental changes"
        pr_mock.base.ref = "main"
        pr_mock.get_labels.return_value = [
            types.SimpleNamespace(name='ask-review'),
            types.SimpleNamespace(name='no-review'),
        ]
        pr_mock.get_commits.return_value = [MagicMock(commit=MagicMock(message="This is a feature"))]
        pr_mock.user.login = "actorlogin"
        pr_mock.user.name = None
        # ask_reviews returns early on no-review before reading events, but keep events non-empty
        # to match current implementation expectations if the order changes in the future.

        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        ask_reviews(MockContext(), 11, "labeled", team_slugs=["team1"])

        print_mock.assert_any_call("This PR has the no-review label, we don't need to ask for reviews.")
        slack_mock.assert_not_called()

    @patch('builtins.print')
    @patch(
        'os.environ',
        {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token'},
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    def test_no_review_label_review_requested(self, slack_mock, gh_mock, print_mock):
        """Test that any PR with no-review label is skipped (independent of event type)"""
        pr_mock = MagicMock()
        pr_mock.title = "WIP: Experimental changes"
        pr_mock.base.ref = "main"
        pr_mock.get_labels.return_value = [
            types.SimpleNamespace(name='no-review'),
        ]
        pr_mock.get_commits.return_value = [MagicMock(commit=MagicMock(message="This is a feature"))]
        pr_mock.user.login = "actorlogin"
        pr_mock.user.name = None
        # ask_reviews returns early on no-review before reading events, but keep events non-empty
        # to match current implementation expectations if the order changes in the future.

        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        ask_reviews(MockContext(), 11, "review_requested", team_slugs=["team1"])

        print_mock.assert_any_call("This PR has the no-review label, we don't need to ask for reviews.")
        slack_mock.assert_not_called()

    @patch('builtins.print')
    @patch(
        'os.environ',
        {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token'},
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    def test_revert_pr(self, slack_mock, gh_mock, print_mock):
        """Test that any PR with no-review label is skipped (independent of event type)"""
        pr_mock = MagicMock()
        pr_mock.title = "Revert: This is a feature"
        pr_mock.base.ref = "main"
        pr_mock.get_labels.return_value = [
            types.SimpleNamespace(name='no-review'),
        ]
        pr_mock.get_commits.return_value = [
            MagicMock(commit=MagicMock(message="Revert \"This is a feature\"\n\nThis reverts commit 1234567890"))
        ]
        pr_mock.user.login = "actorlogin"
        pr_mock.user.name = None

        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        ask_reviews(MockContext(), 42, "review_requested", team_slugs=["team1"])

        print_mock.assert_any_call("We don't ask for reviews on revert PRs creation, only on label requests.")
        slack_mock.assert_not_called()

    @patch('builtins.print')
    @patch(
        'os.environ',
        {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token'},
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    def test_backport_review_requested(self, slack_mock, gh_mock, print_mock):
        """review_requested on a release branch is still rejected"""
        pr_mock = MagicMock()
        pr_mock.title = "Backport: fix issue 123"
        pr_mock.base.ref = "7.7.x"
        pr_mock.get_labels.return_value = [MagicMock(name='ask-review')]
        pr_mock.user.login = "actorlogin"
        pr_mock.user.name = None
        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        ask_reviews(MockContext(), 6, "review_requested", team_slugs=["team1"])
        print_mock.assert_any_call("We don't ask for reviews on release branch target PRs, only on label requests.")
        slack_mock.assert_not_called()

    @patch('builtins.print')
    @patch('tasks.issue._get_team_file_counts', return_value={'team1': 4})
    @patch(
        'os.environ',
        {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token'},
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    @patch('tasks.issue.get_pr_size', new=MagicMock(return_value='small'))
    def test_stacked_pr_review_requested(self, slack_mock, gh_mock, *_):
        """review_requested on a stacked PR (base is another feature branch) asks for reviews without the label"""
        pr_mock = MagicMock()
        pr_mock.title = "Stacked PR"
        pr_mock.base.ref = "someone/feature-part-1"
        pr_mock.get_labels.return_value = []
        pr_mock.get_commits.return_value = [MagicMock(commit=MagicMock(message="This is a feature"))]
        pr_mock.user.login = "actorlogin"
        pr_mock.user.name = "actorname"
        pr_mock.html_url = "https://github.com/foo/bar/pull/12"

        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        emoji_list = {'emoji': {'wave': 'url1'}}
        slack_client = MagicMock()
        slack_client.emoji_list.return_value = types.SimpleNamespace(data=emoji_list)
        slack_mock.return_value = slack_client

        GITHUB_SLACK_REVIEW_MAP.clear()
        GITHUB_SLACK_REVIEW_MAP['@datadog/team1'] = 'channel1'

        ask_reviews(MockContext(), 12, "review_requested", team_slugs=["team1"])

        slack_client.chat_postMessage.assert_called_once()
        _, kwargs = slack_client.chat_postMessage.call_args
        self.assertEqual(kwargs['channel'], 'channel1')
        self.assertIn("Stacked PR", kwargs['text'])
        self.assertIn("team1 has 4 file(s) to review", kwargs['text'])

    @patch('builtins.print')
    @patch('tasks.issue._get_team_file_counts', return_value={'newteam1': 0, 'newteam2': 0})
    @patch(
        'os.environ',
        {
            'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token',
        },
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    @patch('tasks.issue.get_pr_size', new=MagicMock(return_value='small'))
    def test_default_channel(self, slack_mock, gh_mock, *_):
        pr_mock = MagicMock()
        pr_mock.title = "Title"
        pr_mock.base.ref = "main"
        pr_mock.get_labels.return_value = [types.SimpleNamespace(name='ask-review')]
        pr_mock.get_commits.return_value = [MagicMock(commit=MagicMock(message="This is a feature"))]
        pr_mock.user.login = "actorlogin"
        pr_mock.user.name = None
        pr_mock.html_url = "http://foo"
        pr_mock.title = "PR with reviewers on DEFAULT_SLACK_CHANNEL"
        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        emoji_list = {'emoji': {'wave': 'url1'}}
        slack_client = MagicMock()
        slack_client.emoji_list.return_value = types.SimpleNamespace(data=emoji_list)
        slack_mock.return_value = slack_client

        # Clear the mapping so all reviewers fall back to DEFAULT_SLACK_CHANNEL
        GITHUB_SLACK_REVIEW_MAP.clear()
        ask_reviews(MockContext(), 7, "review_requested", team_slugs=["newteam1", "newteam2"])

        # One message because both reviewers fall back to DEFAULT_SLACK_CHANNEL (grouped)
        slack_client.chat_postMessage.assert_called_once()
        _, kwargs = slack_client.chat_postMessage.call_args
        self.assertEqual(kwargs['channel'], DEFAULT_SLACK_CHANNEL)
        self.assertIn("A review channel is missing", kwargs['text'])

    @patch('builtins.print')
    @patch('tasks.issue._get_team_file_counts', return_value={'teamx': 5, 'teamy': 3})
    @patch(
        'os.environ',
        {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token'},
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    @patch('tasks.issue.get_pr_size', new=MagicMock(return_value='small'))
    def test_same_slack_channel(self, slack_mock, gh_mock, *_):
        pr_mock = MagicMock()
        pr_mock.title = "Some PR"
        pr_mock.base.ref = "main"
        pr_mock.get_labels.return_value = [types.SimpleNamespace(name='ask-review')]
        pr_mock.get_commits.return_value = [MagicMock(commit=MagicMock(message="This is a feature"))]
        pr_mock.user.name = "actorlogin"
        pr_mock.html_url = "http://foo"
        pr_mock.title = "Test"
        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        emoji_list = {'emoji': {'wave': 'url1', 'waves': 'url2'}}
        slack_client = MagicMock()
        slack_client.emoji_list.return_value = types.SimpleNamespace(data=emoji_list)
        slack_mock.return_value = slack_client

        # Map both teams to the same channel
        GITHUB_SLACK_REVIEW_MAP.clear()
        GITHUB_SLACK_REVIEW_MAP['@datadog/teamx'] = 'chan-shared'
        GITHUB_SLACK_REVIEW_MAP['@datadog/teamy'] = 'chan-shared'

        ask_reviews(MockContext(), 8, "review_requested", team_slugs=["teamx", "teamy"])

        # One message because both teams map to the same channel
        slack_client.chat_postMessage.assert_called_once()
        _, kwargs = slack_client.chat_postMessage.call_args
        self.assertEqual(kwargs['channel'], 'chan-shared')
        self.assertIn("actorlogin", kwargs['text'])
        # Both teams have per-team lines
        self.assertIn("teamx has 5 file(s) to review", kwargs['text'])
        self.assertIn("teamy has 3 file(s) to review", kwargs['text'])
        self.assertIn("primary", kwargs['text'])
        self.assertIn("secondary", kwargs['text'])

    @patch('builtins.print')
    @patch('tasks.issue._get_team_file_counts', return_value={'team1': 10})
    @patch(
        'os.environ',
        {'PR_REQUESTED_TEAMS': '[{"slug": "team1"}]', 'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token'},
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    @patch('tasks.issue.get_pr_size', new=MagicMock(return_value='large'))
    def test_review_request_one_team(self, slack_mock, gh_mock, *_):
        """Test that when a specific team is requested (review_request event), only that team is notified"""
        pr_mock = MagicMock()
        pr_mock.title = "This is a feature"
        pr_mock.base.ref = "main"
        pr_mock.get_labels.return_value = [types.SimpleNamespace(name='ask-review')]
        pr_mock.get_commits.return_value = [
            MagicMock(commit=MagicMock(message="This is a feature")),
            MagicMock(commit=MagicMock(message="Revert \"This is a feature\"\n\nThis reverts commit 1234567890")),
        ]
        pr_mock.user.login = "actorlogin"
        pr_mock.user.name = "actorname"
        pr_mock.html_url = "https://github.com/foo/bar/pull/9"

        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        emoji_list = {'emoji': {'wave': 'url1', 'waves': 'url2'}}
        slack_client = MagicMock()
        slack_client.emoji_list.return_value = types.SimpleNamespace(data=emoji_list)
        slack_mock.return_value = slack_client

        # Fill GITHUB_SLACK_REVIEW_MAP
        GITHUB_SLACK_REVIEW_MAP.clear()
        GITHUB_SLACK_REVIEW_MAP['@datadog/team1'] = 'channel1'

        ask_reviews(MockContext(), 9, "review_requested", team_slugs=["team1"])

        # Only one message should be sent (the requested team only)
        slack_client.chat_postMessage.assert_called_once()
        _, kwargs = slack_client.chat_postMessage.call_args
        self.assertEqual(kwargs['channel'], 'channel1')
        self.assertIn("actorname", kwargs['text'])
        self.assertIn("`large` PR", kwargs['text'])
        self.assertIn("team1 has 10 file(s) to review", kwargs['text'])
        self.assertIn("primary", kwargs['text'])

    @patch('builtins.print')
    @patch(
        'os.environ',
        {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token'},
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    @patch('tasks.issue.get_pr_size', new=MagicMock(return_value='small'))
    @patch('tasks.issue._get_team_file_counts', return_value={'team1': 5, 'team_no_channel': 2})
    def test_team_with_no_channel_is_ignored(self, _, slack_mock, gh_mock, print_mock):
        """Teams explicitly mapped to None/empty channel are silently skipped."""
        pr_mock = MagicMock()
        pr_mock.title = "Some PR"
        pr_mock.base.ref = "main"
        pr_mock.get_labels.return_value = [types.SimpleNamespace(name='ask-review')]
        pr_mock.get_commits.return_value = [MagicMock(commit=MagicMock(message="This is a feature"))]
        pr_mock.user.login = "actorlogin"
        pr_mock.user.name = "actorname"
        pr_mock.html_url = "http://foo"

        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        emoji_list = {'emoji': {'wave': 'url1'}}
        slack_client = MagicMock()
        slack_client.emoji_list.return_value = types.SimpleNamespace(data=emoji_list)
        slack_mock.return_value = slack_client

        GITHUB_SLACK_REVIEW_MAP.clear()
        GITHUB_SLACK_REVIEW_MAP['@datadog/team1'] = 'channel1'
        GITHUB_SLACK_REVIEW_MAP['@datadog/team_no_channel'] = ''

        ask_reviews(MockContext(), 11, "labeled", team_slugs=["team1", "team_no_channel"])

        # Only team1's channel should receive a message; team_no_channel is skipped
        slack_client.chat_postMessage.assert_called_once()
        _, kwargs = slack_client.chat_postMessage.call_args
        self.assertEqual(kwargs['channel'], 'channel1')
        print_mock.assert_any_call("No channel for team_no_channel, ignore.")

    @patch('builtins.print')
    @patch('tasks.issue._get_team_file_counts', return_value={'team1': 5, 'team2': 0})
    @patch(
        'os.environ',
        {'SLACK_DATADOG_AGENT_BOT_TOKEN': 'fake-token'},
    )
    @patch('tasks.issue.GithubAPI')
    @patch('slack_sdk.WebClient')
    @patch('tasks.issue.get_pr_size', new=MagicMock(return_value='small'))
    def test_team_zero_owned_files(self, slack_mock, gh_mock, *_):
        """Test that a team with 0 owned files gets a secondary role"""
        pr_mock = MagicMock()
        pr_mock.title = "Some PR"
        pr_mock.base.ref = "main"
        pr_mock.get_labels.return_value = [types.SimpleNamespace(name='ask-review')]
        pr_mock.get_commits.return_value = [MagicMock(commit=MagicMock(message="This is a feature"))]
        pr_mock.user.login = "actorlogin"
        pr_mock.user.name = "actorname"
        pr_mock.html_url = "http://foo"

        gh_instance = MagicMock()
        gh_instance.repo.default_branch = "main"
        gh_instance.repo.get_pull.return_value = pr_mock
        gh_mock.return_value = gh_instance

        emoji_list = {'emoji': {'wave': 'url1'}}
        slack_client = MagicMock()
        slack_client.emoji_list.return_value = types.SimpleNamespace(data=emoji_list)
        slack_mock.return_value = slack_client

        GITHUB_SLACK_REVIEW_MAP.clear()
        GITHUB_SLACK_REVIEW_MAP['@datadog/team1'] = 'channel1'
        GITHUB_SLACK_REVIEW_MAP['@datadog/team2'] = 'channel2'

        ask_reviews(MockContext(), 10, "labeled", team_slugs=["team1", "team2"])

        self.assertEqual(len(slack_client.chat_postMessage.mock_calls), 2)
        # Find the message for each channel
        messages = {call.kwargs['channel']: call.kwargs['text'] for call in slack_client.chat_postMessage.mock_calls}
        self.assertIn("team1 has 5 file(s) to review", messages['channel1'])
        self.assertIn("primary", messages['channel1'])
        self.assertIn("team2 has 0 file(s) to review", messages['channel2'])
        self.assertIn("secondary", messages['channel2'])


class TestGetTeamFileCounts(unittest.TestCase):
    def test_basic_counts(self):
        pr_mock = MagicMock()
        pr_mock.get_files.return_value = [
            types.SimpleNamespace(filename='pkg/network/foo.go'),
            types.SimpleNamespace(filename='pkg/network/bar.go'),
            types.SimpleNamespace(filename='pkg/debugger/baz.go'),
        ]
        with patch('tasks.issue.read_owners') as owners_mock:
            co_mock = MagicMock()

            def of_side_effect(filename):
                if filename.startswith('pkg/network'):
                    return [('TEAM', '@DataDog/network-team')]
                if filename.startswith('pkg/debugger'):
                    return [('TEAM', '@DataDog/debugger-team')]
                return []

            co_mock.of.side_effect = of_side_effect
            owners_mock.return_value = co_mock

            counts = _get_team_file_counts(pr_mock, ['network-team', 'debugger-team'])

        self.assertEqual(counts['network-team'], 2)
        self.assertEqual(counts['debugger-team'], 1)

    def test_no_matching_teams(self):
        pr_mock = MagicMock()
        pr_mock.get_files.return_value = [
            types.SimpleNamespace(filename='pkg/other/foo.go'),
        ]
        with patch('tasks.issue.read_owners') as owners_mock:
            co_mock = MagicMock()
            co_mock.of.return_value = [('TEAM', '@DataDog/other-team')]
            owners_mock.return_value = co_mock

            counts = _get_team_file_counts(pr_mock, ['network-team'])

        self.assertEqual(counts['network-team'], 0)


def _make_pr(changed_files, additions, deletions, comment_logins):
    pr = types.SimpleNamespace(changed_files=changed_files, additions=additions, deletions=deletions)
    pr.get_review_comments = lambda: [
        types.SimpleNamespace(user=types.SimpleNamespace(login=login)) for login in comment_logins
    ]
    return pr


class TestGetPrSize(unittest.TestCase):
    def test_small(self):
        pr = _make_pr(2, 50, 30, ['alice'])
        self.assertEqual(get_pr_size(pr), 'small')

    def test_small_ignores_bot_comments(self):
        pr = _make_pr(2, 50, 30, ['alice', 'bob', 'dependabot[bot]', 'dependabot[bot]'])
        self.assertEqual(get_pr_size(pr), 'small')

    def test_medium(self):
        pr = _make_pr(6, 200, 100, ['alice', 'bob', 'carol'])
        self.assertEqual(get_pr_size(pr), 'medium')

    def test_large_by_files(self):
        pr = _make_pr(15, 10, 5, [])
        self.assertEqual(get_pr_size(pr), 'large')

    def test_large_by_lines(self):
        pr = _make_pr(1, 600, 100, [])
        self.assertEqual(get_pr_size(pr), 'large')

    def test_large_by_comments(self):
        pr = _make_pr(1, 10, 5, ['alice'] * 10)
        self.assertEqual(get_pr_size(pr), 'large')
