import os
import tempfile
import unittest
from unittest.mock import Mock, patch

import semver
from invoke import MockContext
from invoke.exceptions import Exit

from tasks import host_profiler


def _agent_version(package_version):
    """Mirror _url_safe_to_standard() in bazel/rules/variables/variables.bzl."""
    return package_version.replace(".git.", "+git.", 1)


class TestGetProfilerAgentVersion(unittest.TestCase):
    def test_preview_version_returned_by_function_is_semver(self):
        with (
            patch.dict(
                os.environ,
                {
                    "BUCKET_BRANCH": "dev",
                    "CI_COMMIT_REF_SLUG": "hp-preview-1-0",
                    "CI_COMMIT_SHA": "09123451234567890",
                },
                clear=True,
            ),
            patch.object(host_profiler, "get_current_milestone", return_value="7.81.0"),
            patch.object(host_profiler, "query_version_cached") as mock_query,
        ):
            version = host_profiler._get_profiler_agent_version(Mock())

        mock_query.assert_not_called()
        self.assertEqual(version, "7.81.0-devel.git.0912345.hp-preview-1-0")
        # An all-digit SHA with a leading zero is only valid semver after the '+'
        self.assertTrue(semver.VersionInfo.isvalid(_agent_version(version)))

    def test_nightly_version_uses_cached_version(self):
        with (
            patch.dict(
                os.environ,
                {
                    "BUCKET_BRANCH": "nightly",
                    "CI_COMMIT_BRANCH": "main",
                    "DDR_WORKFLOW_ID": "wf-123",
                },
                clear=True,
            ),
            patch.object(host_profiler, "get_current_milestone", return_value="7.81.0"),
            patch.object(
                host_profiler,
                "query_version_cached",
                return_value=("7.81.0", "devel", 356, "0912345", "12345"),
            ) as mock_query,
        ):
            version = host_profiler._get_profiler_agent_version(Mock())

        mock_query.assert_called_once()
        self.assertEqual(version, "7.81.0-nightly.git.356.0912345")
        self.assertTrue(semver.VersionInfo.isvalid(_agent_version(version)))


class TestHostProfilerPublish(unittest.TestCase):
    def test_publish_skips_windows_and_uses_fast_internal_by_default(self):
        with (
            patch("tasks.libs.ciproviders.gitlab_api.get_gitlab_repo"),
            patch("tasks.libs.common.git.get_current_branch"),
            patch("tasks.libs.pipeline.tools.trigger_agent_pipeline") as mock_trigger,
        ):
            host_profiler.publish(MockContext())

        variables = mock_trigger.call_args.kwargs["variables"]
        self.assertEqual(variables["SKIP_WINDOWS"], "true")
        self.assertEqual(variables["PUBLISH_HOST_PROFILER_INTERNAL"], "true")
        self.assertNotIn("PUBLISH_HOST_PROFILER_INTERNAL_VIA_IMAGES", variables)

    def test_publish_via_images_opts_into_images_pipeline(self):
        with (
            patch("tasks.libs.ciproviders.gitlab_api.get_gitlab_repo"),
            patch("tasks.libs.common.git.get_current_branch"),
            patch("tasks.libs.pipeline.tools.trigger_agent_pipeline") as mock_trigger,
        ):
            host_profiler.publish(MockContext(), via_images=True)

        variables = mock_trigger.call_args.kwargs["variables"]
        self.assertEqual(variables["SKIP_WINDOWS"], "true")
        self.assertEqual(variables["PUBLISH_HOST_PROFILER_INTERNAL_VIA_IMAGES"], "true")
        self.assertNotIn("PUBLISH_HOST_PROFILER_INTERNAL", variables)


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
                    patch.object(host_profiler, "_get_profiler_agent_version", return_value="7.81.0-devel.git.abc.br"),
                    patch.object(host_profiler, "build_binary_with_bazel") as mock_bazel_build,
                ):
                    host_profiler.build(MockContext(), enable_bazel=True, arch=arch)

                mock_bazel_build.assert_called_once_with(
                    "//cmd/host-profiler:host-profiler",
                    args=[expected_platform_flag, "--repo_env=PACKAGE_VERSION=7.81.0-devel.git.abc.br"],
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
