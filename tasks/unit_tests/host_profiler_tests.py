import os
import unittest
from unittest.mock import Mock, patch

import semver
from invoke import MockContext

from tasks import host_profiler


class TestGetProfilerAgentVersion(unittest.TestCase):
    def test_preview_version_returned_by_function_is_semver(self):
        with (
            patch.dict(
                os.environ,
                {
                    "BUCKET_BRANCH": "dev",
                    "CI_COMMIT_REF_SLUG": "hp-preview-1-0",
                },
                clear=True,
            ),
            patch.object(host_profiler, "get_current_milestone", return_value="7.81.0"),
            patch.object(
                host_profiler,
                "query_version_cached",
                return_value=("7.81.0", "", 356, "09ad4bc", None),
            ),
        ):
            version = host_profiler._get_profiler_agent_version(Mock())

        # generated version should always be semver compliant (no '_' for example)
        self.assertTrue(semver.VersionInfo.isvalid(version))


class TestHostProfilerPublish(unittest.TestCase):
    def test_publish_sets_skip_windows_and_target_flags(self):
        cases = [
            (
                {},
                {"SKIP_WINDOWS": "true", "PUBLISH_HOST_PROFILER_INTERNAL": "true"},
            ),
            (
                {"internal": True},
                {"SKIP_WINDOWS": "true", "PUBLISH_HOST_PROFILER_INTERNAL": "true"},
            ),
            (
                {"devtest": True},
                {"SKIP_WINDOWS": "true", "DEPLOY_HOST_PROFILER_DEVTEST": "true"},
            ),
            (
                {"internal": True, "devtest": True},
                {
                    "SKIP_WINDOWS": "true",
                    "PUBLISH_HOST_PROFILER_INTERNAL": "true",
                    "DEPLOY_HOST_PROFILER_DEVTEST": "true",
                },
            ),
        ]
        for kwargs, expected_vars in cases:
            with self.subTest(kwargs=kwargs):
                fake_pipeline = Mock(web_url="https://gitlab.ddbuild.io/pipeline/123")
                with (
                    patch("tasks.libs.ciproviders.gitlab_api.get_gitlab_repo", return_value="repo"),
                    patch("tasks.libs.common.git.get_current_branch", return_value="my-branch"),
                    patch(
                        "tasks.libs.pipeline.tools.trigger_agent_pipeline", return_value=fake_pipeline
                    ) as mock_trigger,
                ):
                    host_profiler.publish(MockContext(), **kwargs)

                mock_trigger.assert_called_once_with("repo", "my-branch", "dev", variables=expected_vars)
