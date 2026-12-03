import unittest
from types import SimpleNamespace
from unittest.mock import patch

from invoke.exceptions import Exit

from tasks.agent import (
    install_rc_x509_build_files,
    needs_rc_x509_build_files,
    rc_x509_install_target,
)
from tasks.flavor import AgentFlavor
from tasks.libs.types.arch import ARCH_AMD64, ARCH_ARM64


# Run every case as if on a Linux x86_64 host, whatever the test machine is.
@patch("tasks.agent.sys.platform", "linux")
@patch("tasks.libs.types.arch.Arch.local", return_value=ARCH_AMD64)
class TestRCX509BuildInputs(unittest.TestCase):
    def test_native_builds_use_the_plain_installer(self, _local):
        self.assertEqual(
            rc_x509_install_target("linux", ARCH_AMD64),
            "@libdd_rc_source//:install_rc_x509_ffi_build_files",
        )

    def test_cross_builds_use_the_installer_for_the_target(self, _local):
        cases = {
            ("linux", ARCH_ARM64): "linux_arm64",
            ("darwin", ARCH_AMD64): "macos_x86_64",
            ("darwin", ARCH_ARM64): "macos_arm64",
            ("win32", ARCH_AMD64): "windows_x86_64",
        }
        for (target_platform, arch), platform in cases.items():
            with self.subTest(target_platform=target_platform, arch=arch.name):
                self.assertEqual(
                    rc_x509_install_target(target_platform, arch),
                    f"@libdd_rc_source//:install_rc_x509_ffi_build_files_{platform}",
                )

    def test_install_target_rejects_unsupported_combinations(self, _local):
        for target_platform, arch in (
            ("win32", ARCH_ARM64),
            ("linux", SimpleNamespace(name="armv7", bazel_cpu="armv7")),
        ):
            with self.subTest(target_platform=target_platform, arch=arch.name):
                with self.assertRaisesRegex(Exit, "isn't available"):
                    rc_x509_install_target(target_platform, arch)

    @patch("tasks.agent.bazel")
    def test_installs_into_the_embedded_path(self, bazel, _local):
        install_rc_x509_build_files("/opt/datadog-agent/embedded", "linux", ARCH_AMD64)

        bazel.assert_called_once_with(
            "run",
            "@libdd_rc_source//:install_rc_x509_ffi_build_files",
            "--",
            "--destdir=/opt/datadog-agent/embedded",
        )

    @patch("tasks.agent.bazel")
    def test_unsupported_target_fails_before_installing(self, bazel, _local):
        with self.assertRaises(Exit):
            install_rc_x509_build_files("/opt/datadog-agent/embedded", "win32", ARCH_ARM64)
        bazel.assert_not_called()

    def test_needs_build_files_for_the_agent_flavors_on_supported_targets(self, _local):
        for flavor in (AgentFlavor.base, AgentFlavor.heroku, AgentFlavor.recorder):
            for target_platform, arch in (
                ("linux", ARCH_AMD64),
                ("linux", ARCH_ARM64),
                ("darwin", ARCH_AMD64),
                ("darwin", ARCH_ARM64),
                ("win32", ARCH_AMD64),
            ):
                with self.subTest(flavor=flavor.name, target_platform=target_platform, arch=arch.name):
                    self.assertTrue(needs_rc_x509_build_files(flavor, target_platform, arch, enable_bazel=False))

    def test_skips_build_files_for_flavors_without_the_module(self, _local):
        # IoT doesn't import the module, and FIPS builds get its no-op variant.
        for flavor in (AgentFlavor.iot, AgentFlavor.fips):
            with self.subTest(flavor=flavor.name):
                self.assertFalse(needs_rc_x509_build_files(flavor, "linux", ARCH_AMD64, enable_bazel=False))

    def test_skips_build_files_on_unsupported_targets(self, _local):
        # The module's no-op variant is built there, so nothing is linked.
        for target_platform, arch in (("aix", ARCH_AMD64), ("win32", ARCH_ARM64)):
            with self.subTest(target_platform=target_platform, arch=arch.name):
                self.assertFalse(needs_rc_x509_build_files(AgentFlavor.base, target_platform, arch, enable_bazel=False))

    def test_skips_build_files_for_bazel_builds(self, _local):
        self.assertFalse(needs_rc_x509_build_files(AgentFlavor.base, "linux", ARCH_AMD64, enable_bazel=True))


if __name__ == "__main__":
    unittest.main()
