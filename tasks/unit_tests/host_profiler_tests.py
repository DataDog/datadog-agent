import os
import tempfile
import unittest
from unittest.mock import Mock, patch

import semver
from invoke import MockContext
from invoke.exceptions import Exit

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


class TestHostProfilerBuild(unittest.TestCase):
    def test_bazel_build_cross_compiles_for_arch(self):
        cases = [
            ("amd64", "--platforms=//bazel/platforms:linux_x86_64"),
            ("x64", "--platforms=//bazel/platforms:linux_x86_64"),
            ("arm64", "--platforms=//bazel/platforms:linux_arm64"),
        ]
        for arch, expected_platform_flag in cases:
            with self.subTest(arch=arch), tempfile.TemporaryDirectory() as tmpdir:
                bin_path = os.path.join(tmpdir, "host-profiler")
                with (
                    patch.object(host_profiler, "BIN_DIR", tmpdir),
                    patch.object(host_profiler, "BIN_PATH", bin_path),
                    patch.object(
                        host_profiler, "_get_profiler_agent_version", return_value="7.81.0-devel-git.1.abc.br"
                    ),
                    patch.object(host_profiler, "build_binary_with_bazel") as mock_bazel_build,
                ):
                    host_profiler.build(MockContext(), enable_bazel=True, arch=arch)

                mock_bazel_build.assert_called_once_with(
                    "//cmd/host-profiler:host-profiler",
                    args=[expected_platform_flag, "--repo_env=FORCE_AGENT_VERSION=7.81.0-devel-git.1.abc.br"],
                    bin_path=bin_path,
                )
                self.assertTrue(os.path.exists(os.path.join(tmpdir, "dist", "host-profiler-config.yaml")))

    def test_bazel_build_without_arch_omits_platforms_flag(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            bin_path = os.path.join(tmpdir, "host-profiler")
            with (
                patch.object(host_profiler, "BIN_DIR", tmpdir),
                patch.object(host_profiler, "BIN_PATH", bin_path),
                patch.object(host_profiler, "_get_profiler_agent_version", return_value=None),
                patch.object(host_profiler, "build_binary_with_bazel") as mock_bazel_build,
            ):
                host_profiler.build(MockContext(), enable_bazel=True)

            mock_bazel_build.assert_called_once_with(
                "//cmd/host-profiler:host-profiler",
                args=[],
                bin_path=bin_path,
            )

    def test_arch_without_enable_bazel_raises(self):
        with self.assertRaises(Exit) as cm:
            host_profiler.build(MockContext(), enable_bazel=False, arch="arm64")
        self.assertEqual(cm.exception.code, 1)

    def test_unsupported_arch_raises(self):
        for bad_arch in ("ppc64", "bogus"):
            with self.subTest(arch=bad_arch):
                with self.assertRaises(Exit) as cm:
                    host_profiler.build(MockContext(), enable_bazel=True, arch=bad_arch)
                self.assertEqual(cm.exception.code, 1)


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
