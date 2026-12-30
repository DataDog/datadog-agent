import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import MagicMock, patch

from invoke import Exit, Result, UnexpectedExit

from tasks import auth as auth_tasks
from tasks.libs.ciproviders import github_api, gitlab_api
from tasks.libs.common import auth
from tasks.libs.releasing import version


@patch.dict(os.environ, {"DD_BITS_CODE": "1", "GITHUB_TOKEN": "unused", "GITLAB_TOKEN": "unused"})
class TestBitsCode(unittest.TestCase):
    def test_workstation_helpers_do_not_start_credential_processes(self):
        ctx = MagicMock()
        for helper, args in (
            (auth.datadog_infra_token, ("sdm",)),
            (auth.get_aws_vault_env, ("account",)),
            (github_api.generate_local_github_token, ()),
            (gitlab_api.get_gitlab_oauth_token, ()),
            (gitlab_api.get_gitlab_token, ()),
        ):
            with self.subTest(helper=helper.__name__), self.assertRaisesRegex(Exit, "Bits Code"):
                helper(ctx, *args)
        with self.assertRaisesRegex(Exit, "Bits Code"), auth.dd_auth_api_app_keys(ctx, "datadoghq.com"):
            self.fail("dd-auth should not run")
        ctx.run.assert_not_called()

    @patch.object(auth_tasks, "is_enabled", return_value=False)
    @patch("builtins.print")
    def test_gitlab_task_rejects_token_before_feature_flag(self, output, is_enabled):
        with self.assertRaisesRegex(Exit, "Bits Code"):
            auth_tasks.gitlab.body(MagicMock())
        is_enabled.assert_not_called()
        output.assert_not_called()

    @patch.dict(os.environ, {"DD_BITS_CODE": "0"})
    @patch.object(auth_tasks, "is_enabled", return_value=False)
    @patch("builtins.print")
    def test_gitlab_task_preserves_local_token(self, output, is_enabled):
        auth_tasks.gitlab.body(MagicMock())
        is_enabled.assert_called_once()
        output.assert_called_once_with("unused")

    @patch.object(gitlab_api, "is_enabled")
    @patch.object(gitlab_api.gitlab, "Gitlab")
    def test_gitlab_fails_before_feature_flags_and_client_creation(self, client, is_enabled):
        with self.assertRaisesRegex(Exit, "Bits Code"):
            gitlab_api.get_gitlab_api(token="unused")
        client.assert_not_called()
        is_enabled.assert_not_called()

    @patch.object(github_api, "generate_local_github_token")
    @patch.object(github_api, "Github")
    def test_only_explicit_public_reads_use_anonymous_github(self, github, generate):
        with self.assertRaisesRegex(Exit, "Bits Code"):
            github_api.GithubAPI()
        github.assert_not_called()
        api = github_api.GithubAPI(public_repo=True)
        self.assertIsNone(github.call_args.kwargs["auth"])
        generate.assert_not_called()
        with self.assertRaisesRegex(Exit, "Bits Code"):
            api.graphql("query")

    @patch.object(version, "GithubAPI")
    def test_missing_tag_bypasses_cache_and_release_fallback(self, github):
        ctx = MagicMock()
        ctx.run.side_effect = UnexpectedExit(Result(exited=128))
        with (
            tempfile.TemporaryDirectory() as tmp,
            patch.object(version, "AGENT_VERSION_CACHE_NAME", Path(tmp) / "agent-version.cache"),
            patch.dict(os.environ, {"CI_PIPELINE_ID": "42", "BUCKET_BRANCH": ""}),
        ):
            version.AGENT_VERSION_CACHE_NAME.write_text(
                '{"7":["7.1.0","",0,"old",null],"nightly":false,"dev":false}', encoding="utf-8"
            )
            for lookup in (version.get_version, version.get_version_numeric_only, version.query_version_cached):
                with self.subTest(lookup=lookup.__name__), self.assertRaisesRegex(Exit, "host"):
                    lookup(ctx, major_version="7")
        self.assertTrue(all(call.args[0].startswith("git describe") for call in ctx.run.call_args_list))
        self.assertEqual(ctx.run.call_count, 3)
        github.assert_not_called()

    def test_reachable_tag(self):
        ctx = MagicMock()
        ctx.run.return_value.stdout = "7.76.1-5-g012abcd"
        self.assertEqual(version.get_version_numeric_only(ctx), "7.76.1")

    @patch.dict(os.environ, {"DD_BITS_CODE": "0"})
    def test_disabled_marker_preserves_local_auth(self):
        ctx = MagicMock()
        ctx.run.return_value.stdout = "gh_local"
        self.assertEqual(github_api.generate_local_github_token(ctx), "gh_local")
        ctx.run.assert_called_once_with("ddtool auth github token", hide=True)
