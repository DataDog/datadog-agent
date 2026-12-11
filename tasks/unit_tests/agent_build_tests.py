import unittest
from unittest.mock import patch

from invoke.exceptions import Exit

from tasks.agent import (
    install_rc_x509_build_files,
    needs_rc_x509_build_files,
)
from tasks.flavor import AgentFlavor
from tasks.libs.types.arch import ARCH_AMD64, ARCH_ARM64


# Run every case as if on a Linux x86_64 host, whatever the test machine is.
@patch("tasks.agent.sys.platform", "linux")
@patch("tasks.libs.types.arch.Arch.local", return_value=ARCH_AMD64)
class TestRCX509BuildInputs(unittest.TestCase):
    @patch("tasks.agent.get_rc_x509_build_path", return_value="/src/datadog-agent/dev/rc-x509")
    @patch("tasks.agent.bazel")
    def test_stages_into_the_build_directory(self, bazel, _build_path, _local):
        install_rc_x509_build_files("linux", ARCH_AMD64)

        bazel.assert_called_once_with(
            "run",
            "@libdd_rc_source//:install_rc_x509_ffi_build_files",
            "--",
            "--destdir=/src/datadog-agent/dev/rc-x509",
        )

    @patch("tasks.agent.bazel")
    def test_cross_builds_fail_before_installing(self, bazel, _local):
        # The installer builds the library for the host, so it can't serve
        # another OS or architecture.
        for target_platform, arch in (
            ("linux", ARCH_ARM64),
            ("darwin", ARCH_AMD64),
            ("win32", ARCH_AMD64),
        ):
            with self.subTest(target_platform=target_platform, arch=arch.name):
                with self.assertRaisesRegex(Exit, "only built for the host"):
                    install_rc_x509_build_files(target_platform, arch)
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
