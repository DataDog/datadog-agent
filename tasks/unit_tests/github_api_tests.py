import os
import unittest
from unittest.mock import MagicMock, patch

from github import GithubException
from invoke.exceptions import Exit

from tasks.libs.ciproviders.github_api import GithubAPI
from tasks.libs.common.constants import GITHUB_ORG, GITHUB_REPO_NAME


class TestRepositoryIdentity(unittest.TestCase):
    @patch.dict(os.environ, {'GITHUB_REPOSITORY': GITHUB_REPO_NAME})
    @patch.object(GithubAPI, '_chose_auth')
    @patch('tasks.libs.ciproviders.github_api.Github')
    def test_default_repository_is_the_repository_constant(self, github, _auth):
        api = GithubAPI()
        github.return_value.get_repo.assert_called_once_with(GITHUB_REPO_NAME)
        self.assertEqual(api._organization, GITHUB_ORG)

    @patch.object(GithubAPI, '_chose_auth')
    @patch('tasks.libs.ciproviders.github_api.Github')
    def test_explicit_public_repository_is_preserved(self, github, _auth):
        GithubAPI(repository='DataDog/datadog-agent', public_repo=True)
        github.return_value.get_repo.assert_called_once_with('DataDog/datadog-agent')

    @patch.object(GithubAPI, '_chose_auth')
    @patch('tasks.libs.ciproviders.github_api.Github')
    def test_branch_pr_lookup_uses_repository_organization(self, github, _auth):
        api = GithubAPI(repository='example-org/example-repo')
        api.get_pr_for_branch('feature-x', 'main')
        github.return_value.get_repo.return_value.get_pulls.assert_called_once_with(
            state='open', head='example-org:feature-x', base='main'
        )

    @patch.object(GithubAPI, '_chose_auth')
    @patch('tasks.libs.ciproviders.github_api.Github')
    def test_team_lookup_uses_repository_organization(self, _github, _auth):
        api = GithubAPI(repository='example-org/example-repo')
        api.graphql = MagicMock(return_value={'data': {'organization': {'team': {'members': {'nodes': []}}}}})
        self.assertEqual(api.get_direct_team_members('agent-devx'), [])
        self.assertIn('organization(login: "example-org")', api.graphql.call_args.args[0])

    @patch.object(GithubAPI, '_chose_auth')
    @patch('tasks.libs.ciproviders.github_api.Github')
    def test_team_lookup_interpolates_in_a_single_pass(self, _github, _auth):
        # A team slug must not be rewritten by the organization interpolation.
        api = GithubAPI(repository='example-org/example-repo')
        api.graphql = MagicMock(return_value={'data': {'organization': {'team': {'members': {'nodes': []}}}}})
        api.get_direct_team_members('example-org-tools')
        query = api.graphql.call_args.args[0]
        self.assertIn('organization(login: "example-org")', query)
        self.assertIn('team(slug: "example-org-tools")', query)


class Label:
    def __init__(self, name):
        self.name = name


class Myfile:
    def __init__(self, name):
        self.filename = name


class TestReleaseNoteNeeded(unittest.TestCase):
    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_needed(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            mock_pr = mock_repo.get_pull.return_value
            mock_pr.get_labels.return_value = [Label("changeling/no-changelog")]
            self.assertTrue(github.is_release_note_needed(1))

    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_not_needed(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            mock_pr = mock_repo.get_pull.return_value
            mock_pr.get_labels.return_value = [Label("changelog/no-changelog")]
            self.assertFalse(github.is_release_note_needed(2))


class TestContainsReleaseNote(unittest.TestCase):
    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_contains(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            mock_pr = mock_repo.get_pull.return_value
            mock_pr.get_files.return_value = [Myfile("releasenotes/notes/do/re/mi")]
            self.assertTrue(github.contains_release_note(1))

    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_do_not_contain(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            mock_pr = mock_repo.get_pull.return_value
            mock_pr.get_files.return_value = [Myfile("release_notes/notes")]
            self.assertFalse(github.contains_release_note(2))

    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_org(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        self.assertIsNone(github._organization)

        github = GithubAPI(repository="org/test", public_repo=True)
        self.assertEqual(github._organization, "org")


class TestUpdateReviewComplexityLabel(unittest.TestCase):
    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_add_label(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            mock_pr = mock_repo.get_pull.return_value
            mock_pr.get_labels.return_value = [Label("changelog/no-changelog")]
            github.update_review_complexity_labels(1, "short review")
            mock_pr.remove_from_labels.assert_not_called()
            mock_pr.add_to_labels.assert_called_with("short review")

    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_add_same_label(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            mock_pr = mock_repo.get_pull.return_value
            mock_pr.get_labels.return_value = [Label("changelog/no-changelog"), Label("short review")]
            github.update_review_complexity_labels(1, "short review")
            mock_pr.remove_from_labels.assert_not_called()
            mock_pr.add_to_labels.assert_not_called()

    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_add_new_label(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            mock_pr = mock_repo.get_pull.return_value
            mock_pr.get_labels.return_value = [Label("changelog/no-changelog"), Label("short review")]
            github.update_review_complexity_labels(1, "medium review")
            mock_pr.remove_from_labels.assert_called_with("short review")
            mock_pr.add_to_labels.assert_called_with("medium review")


class TestFindAllTeams(unittest.TestCase):
    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_nested_teams(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            team_a = MagicMock()
            team_b = MagicMock()
            team_c = MagicMock()
            team_d = MagicMock()
            team_a.get_teams.return_value = [team_b, team_c]
            team_b.get_teams.return_value = [team_d]
            mock_repo.get_teams.return_value = [team_a]
            self.assertCountEqual(github.find_teams(mock_repo), [team_a, team_b, team_c, team_d])

    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_ignore_dev_apm(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            team_a = MagicMock()
            team_b = MagicMock()
            team_c = MagicMock()
            team_d = MagicMock()
            team_e = MagicMock()
            team_f = MagicMock()
            team_a.get_teams.return_value = [team_b, team_c]
            team_b.get_teams.return_value = [team_d]
            team_a.name = "Dev"
            team_e.name = "apm"
            mock_repo.get_teams.return_value = [team_a, team_e, team_f]
            self.assertEqual(github.find_teams(mock_repo, exclude_teams=['Dev', 'apm']), [team_f])

    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_ignore_permissions(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            team_a = MagicMock()
            team_b = MagicMock()
            team_c = MagicMock()
            team_d = MagicMock()
            team_e = MagicMock()
            team_f = MagicMock()
            team_a.get_teams.return_value = [team_b, team_c]
            team_b.get_teams.return_value = [team_d]
            team_f.permission = "pull"
            team_e.permission = "triage"
            mock_repo.get_teams.return_value = [team_a, team_e, team_f]
            self.assertCountEqual(
                github.find_teams(mock_repo, exclude_permissions=['pull', 'triage']),
                [team_a, team_b, team_c, team_d],
            )

    @patch("tasks.libs.ciproviders.github_api.Github", autospec=True)
    def test_empty_team(self, _):
        github = GithubAPI(repository="test", public_repo=True)
        with patch.object(github, '_repository') as mock_repo:
            self.assertListEqual(github.find_teams(mock_repo), [])


class TestCreateBranch(unittest.TestCase):
    def _github(self):
        with patch("tasks.libs.ciproviders.github_api.Github", autospec=True):
            return GithubAPI(repository="DataDog/test", public_repo=True)

    def test_new_branch(self):
        github = self._github()
        with patch.object(github, '_repository') as mock_repo:
            github.create_branch("changelog-update-7.86.0", "abc", reset=True)
            mock_repo.create_git_ref.assert_called_once_with(ref="refs/heads/changelog-update-7.86.0", sha="abc")
            mock_repo.get_git_ref.assert_not_called()

    def test_existing_branch_without_pr_is_reset(self):
        github = self._github()
        with patch.object(github, '_repository') as mock_repo:
            mock_repo.create_git_ref.side_effect = GithubException(422, {"message": "Reference already exists"}, None)
            mock_repo.get_pulls.return_value.totalCount = 0
            github.create_branch("changelog-update-7.86.0", "abc", reset=True)
            mock_repo.get_pulls.assert_called_once_with(state="open", head="DataDog:changelog-update-7.86.0")
            mock_repo.get_git_ref.assert_called_once_with("heads/changelog-update-7.86.0")
            mock_repo.get_git_ref.return_value.edit.assert_called_once_with(sha="abc", force=True)

    def test_existing_branch_with_open_pr_is_kept(self):
        github = self._github()
        with patch.object(github, '_repository') as mock_repo:
            mock_repo.create_git_ref.side_effect = GithubException(422, {"message": "Reference already exists"}, None)
            mock_repo.get_pulls.return_value.totalCount = 1
            with self.assertRaises(Exit):
                github.create_branch("changelog-update-7.86.0", "abc", reset=True)
            mock_repo.get_git_ref.assert_not_called()

    def test_existing_branch_without_reset_fails(self):
        github = self._github()
        with patch.object(github, '_repository') as mock_repo:
            mock_repo.create_git_ref.side_effect = GithubException(422, {"message": "Reference already exists"}, None)
            with self.assertRaises(GithubException):
                github.create_branch("changelog-update-7.86.0", "abc")
            mock_repo.get_git_ref.assert_not_called()


class TestGetCiRepository(unittest.TestCase):
    def test_in_github_actions_uses_the_running_repository(self):
        with (
            patch('os.environ', {'GITHUB_REPOSITORY': 'example/datadog-agent'}),
            patch('tasks.libs.common.utils.running_in_github_actions', return_value=True),
        ):
            from tasks.libs.ciproviders.github_api import get_ci_repository

            self.assertEqual(get_ci_repository(), 'example/datadog-agent')

    def test_outside_github_actions_uses_the_default(self):
        with (
            patch('os.environ', {}),
            patch('tasks.libs.common.utils.running_in_github_actions', return_value=False),
        ):
            from tasks.libs.ciproviders.github_api import get_ci_repository

            self.assertEqual(get_ci_repository(), 'DataDog/datadog-agent')

    def test_missing_repository_in_github_actions_fails_closed(self):
        with (
            patch('os.environ', {}),
            patch('tasks.libs.common.utils.running_in_github_actions', return_value=True),
        ):
            from tasks.libs.ciproviders.github_api import get_ci_repository

            with self.assertRaises(RuntimeError):
                get_ci_repository()

    def test_api_url_in_github_actions_follows_the_running_instance(self):
        with (
            patch('os.environ', {'GITHUB_API_URL': 'https://example.github.com/api/v3'}),
            patch('tasks.libs.common.utils.running_in_github_actions', return_value=True),
        ):
            from tasks.libs.ciproviders.github_api import get_ci_api_url

            self.assertEqual(get_ci_api_url(), 'https://example.github.com/api/v3')

    def test_api_url_outside_github_actions_uses_the_default(self):
        with (
            patch('os.environ', {}),
            patch('tasks.libs.common.utils.running_in_github_actions', return_value=False),
        ):
            from tasks.libs.ciproviders.github_api import get_ci_api_url

            self.assertEqual(get_ci_api_url(), 'https://api.github.com')

    def test_missing_api_url_in_github_actions_fails_closed(self):
        with (
            patch('os.environ', {}),
            patch('tasks.libs.common.utils.running_in_github_actions', return_value=True),
        ):
            from tasks.libs.ciproviders.github_api import get_ci_api_url

            with self.assertRaises(RuntimeError):
                get_ci_api_url()


class TestFindComment(unittest.TestCase):
    def setUp(self):
        with patch("tasks.libs.ciproviders.github_api.Github", autospec=True):
            self.github = GithubAPI(repository="test", public_repo=True)
        self.pr = MagicMock()

    def comments(self, *bodies, user_type="Bot"):
        comments = [MagicMock(body=body, user=MagicMock(type=user_type)) for body in bodies]
        self.pr.get_issue_comments.return_value = comments
        return comments

    def test_latest_match(self):
        comments = self.comments("## Title\n\nold", "## Other\n\nbody", "## Title\n\nnew")
        with patch("tasks.libs.ciproviders.github_api.PullRequest.PullRequest", MagicMock):
            self.assertIs(self.github.find_comment(self.pr, "## Title"), comments[2])

    def test_whole_line_only(self):
        self.comments("> ## Title\n\nquoted", "## Title (other)\n\nbody")
        with patch("tasks.libs.ciproviders.github_api.PullRequest.PullRequest", MagicMock):
            self.assertIsNone(self.github.find_comment(self.pr, "## Title"))

    def test_ignores_users(self):
        bot = MagicMock(body="## Title\n\nreport", user=MagicMock(type="Bot"))
        user = MagicMock(body="## Title\n\nfake", user=MagicMock(type="User"))
        self.pr.get_issue_comments.return_value = [bot, user]
        with patch("tasks.libs.ciproviders.github_api.PullRequest.PullRequest", MagicMock):
            self.assertIs(self.github.find_comment(self.pr, "## Title"), bot)

    def test_no_bot_comment(self):
        self.comments("## Title\n\nfake", user_type="User")
        with patch("tasks.libs.ciproviders.github_api.PullRequest.PullRequest", MagicMock):
            self.assertIsNone(self.github.find_comment(self.pr, "## Title"))
