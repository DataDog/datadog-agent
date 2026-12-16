import os
import shutil
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from tasks.libs.common.utils import (
    RTLOADER_HEADER_NAME,
    RTLOADER_LIB_NAME,
    get_build_flags,
    get_rtloader_paths,
    get_version_ldflags,
    join_command,
    link_or_copy,
    running_in_ci,
    running_in_github_actions,
    running_in_gitlab_ci,
    running_in_pre_commit,
    running_in_pyapp,
)


class TestJoinCommand(unittest.TestCase):
    ARGS = ["git", "-C", r"C:\Users\dd agent\repo", "diff", "--", ":(glob)**/guideline.md"]

    @mock.patch("tasks.libs.common.utils.is_windows", return_value=False)
    def test_join_command_quotes_for_posix_shells(self, _is_windows):
        self.assertEqual(
            join_command(self.ARGS),
            "git -C 'C:\\Users\\dd agent\\repo' diff -- ':(glob)**/guideline.md'",
        )

    @mock.patch("tasks.libs.common.utils.is_windows", return_value=True)
    def test_join_command_quotes_for_cmd_exe(self, _is_windows):
        # cmd.exe treats the single quotes shlex produces as literal characters, so the arguments are
        # quoted with the double quotes it understands instead.
        self.assertEqual(
            join_command(self.ARGS),
            'git -C "C:\\Users\\dd agent\\repo" diff -- ":(glob)**/guideline.md"',
        )

    @mock.patch("tasks.libs.common.utils.is_windows", return_value=True)
    def test_join_command_quotes_cmd_metacharacters(self, _is_windows):
        # Left bare, cmd.exe would consume the caret and hand git `HEAD...HEAD`, and would split the
        # path at the ampersand. Both reach the program intact once quoted.
        for arg, expected in (
            ("HEAD^...HEAD", '"HEAD^...HEAD"'),
            (r"C:\src\R&D\repo", r'"C:\src\R&D\repo"'),
            ("a|b", '"a|b"'),
            ("c>d", '"c>d"'),
            ("e<f", '"e<f"'),
            ("g(h)i", '"g(h)i"'),
            # A trailing backslash must be doubled, or it escapes the closing quote.
            ("C:\\src\\R&D\\", '"C:\\src\\R&D\\\\"'),
            # Nothing for cmd.exe to act on, so no quotes are added.
            ("HEAD~5...HEAD", "HEAD~5...HEAD"),
            ("--diff-filter=ACDMRTUXB", "--diff-filter=ACDMRTUXB"),
        ):
            with self.subTest(arg=arg):
                self.assertEqual(join_command([arg]), expected)


class TestRunningIn(unittest.TestCase):
    def test_running_in(self):
        parameters = [
            ("PRE_COMMIT", "1", True, running_in_pre_commit),
            ("PRE_COMMIT", "", False, running_in_pre_commit),
            ("PYAPP", "1", True, running_in_pyapp),
            ("PYAPP", "", False, running_in_pyapp),
            ("GITLAB_CI", "true", True, running_in_gitlab_ci),
            ("GITLAB_CI", "", False, running_in_gitlab_ci),
            ("GITHUB_ACTIONS", "true", True, running_in_github_actions),
            ("GITHUB_ACTIONS", "", False, running_in_github_actions),
            ("GITHUB_ACTIONS", "true", True, running_in_ci),
            ("GITLAB_CI", "true", True, running_in_ci),
            ("GITHUB_ACTIONS", "false", False, running_in_ci),
            ("GITLAB_CI", "false", False, running_in_ci),
        ]

        for env_var, value, expected, func in parameters:
            with self.subTest(env_var=env_var, value=value, expected_value=expected):
                with mock.patch.dict(os.environ, {env_var: value}, clear=True):
                    self.assertEqual(expected, func())


class TestLinkOrCopy(unittest.TestCase):
    def setUp(self):
        self._tmpdir = Path(tempfile.mkdtemp(prefix="test-link-or-copy"))
        self.src = self._tmpdir / "src.txt"
        self.dst = self._tmpdir / "dst.txt"
        self.src.write_text("new")

    def tearDown(self):
        shutil.rmtree(self._tmpdir)

    def test_links_or_copies(self):
        link_or_copy(self.src, self.dst)
        self.assertEqual(self.dst.read_text(), "new")

    def test_removes_old_dst(self):
        self.dst.write_text("old")
        link_or_copy(self.src, self.dst)
        self.assertEqual(self.dst.read_text(), "new")

    @mock.patch("tasks.libs.common.utils.shutil.copy2")
    @mock.patch.object(Path, "hardlink_to", side_effect=OSError)
    @mock.patch.object(Path, "symlink_to", side_effect=OSError)
    def test_tries_methods_in_order(self, symlink_to, hardlink_to, copy2):
        in_order = mock.Mock()
        in_order.attach_mock(symlink_to, "symlink_to")
        in_order.attach_mock(hardlink_to, "hardlink_to")
        in_order.attach_mock(copy2, "copy2")

        link_or_copy(self.src, self.dst)

        in_order.assert_has_calls(
            (
                mock.call.symlink_to(Path("src.txt")),
                mock.call.hardlink_to(self.src),
                mock.call.symlink_to(self.src),
                mock.call.copy2(self.src, self.dst),
            )
        )

    @mock.patch("tasks.libs.common.utils.shutil.copy2", side_effect=OSError)
    @mock.patch.object(Path, "hardlink_to", side_effect=NotImplementedError)
    @mock.patch.object(Path, "symlink_to", side_effect=NotImplementedError)
    def test_propagates_last_error(self, symlink_to, hardlink_to, copy2):
        with self.assertRaises(OSError):
            link_or_copy(self.src, self.dst)


class TestGetRtloaderPaths(unittest.TestCase):
    def setUp(self):
        self._tmpdir = Path(tempfile.mkdtemp(prefix="test-rtloader-paths"))

    def tearDown(self):
        shutil.rmtree(self._tmpdir)

    def test_finds_bazel_install_under_embedded_dir(self):
        lib_dir = self._tmpdir / "dev" / "embedded" / "lib"
        include_dir = self._tmpdir / "dev" / "embedded" / "include"
        lib_dir.mkdir(parents=True)
        include_dir.mkdir(parents=True)
        (lib_dir / RTLOADER_LIB_NAME).touch()
        (include_dir / RTLOADER_HEADER_NAME).touch()

        rtloader_lib, rtloader_headers, rtloader_common_headers = get_rtloader_paths(embedded_path=self._tmpdir / "dev")

        self.assertEqual(rtloader_lib, [str(lib_dir)])
        self.assertEqual(rtloader_headers, str(include_dir))
        self.assertEqual(rtloader_common_headers, "")

    def test_prefers_legacy_install_over_embedded_dir(self):
        legacy_lib_dir = self._tmpdir / "dev" / "lib"
        embedded_lib_dir = self._tmpdir / "dev" / "embedded" / "lib"
        legacy_lib_dir.mkdir(parents=True)
        embedded_lib_dir.mkdir(parents=True)
        (legacy_lib_dir / RTLOADER_LIB_NAME).touch()
        (embedded_lib_dir / RTLOADER_LIB_NAME).touch()

        rtloader_lib, _, _ = get_rtloader_paths(embedded_path=self._tmpdir / "dev")

        self.assertEqual(rtloader_lib, [str(legacy_lib_dir)])

    def test_finds_headers_under_embedded_dir_when_lib_is_in_legacy_dir(self):
        lib_dir = self._tmpdir / "dev" / "lib"
        include_dir = self._tmpdir / "dev" / "embedded" / "include"
        lib_dir.mkdir(parents=True)
        include_dir.mkdir(parents=True)
        (lib_dir / RTLOADER_LIB_NAME).touch()
        (include_dir / RTLOADER_HEADER_NAME).touch()

        rtloader_lib, rtloader_headers, _ = get_rtloader_paths(embedded_path=self._tmpdir / "dev")

        self.assertEqual(rtloader_lib, [str(lib_dir)])
        self.assertEqual(rtloader_headers, str(include_dir))


@mock.patch("tasks.libs.common.utils.get_payload_version", return_value="5.0.0")
@mock.patch("tasks.libs.common.utils.get_commit_sha", return_value="6ad5ce4")
@mock.patch("tasks.libs.common.utils.get_version", return_value="7.85.0-devel+git.127.6ad5ce4")
class TestGetVersionLdflags(unittest.TestCase):
    """AgentPackageVersion is what Fleet Automation health-checks a host against. Only the OCI
    layout carries the version in the install path; nothing else may be read out of one."""

    PACKAGE_VERSION = "7.85.0-devel.git.127.6ad5ce4-1"
    OCI_VERSION = "7.86.0-devel.git.1.abcdef0-1"

    def package_version(self, install_path):
        ldflags = get_version_ldflags(mock.Mock(), install_path=install_path)
        marker = "/pkg/version.AgentPackageVersion="
        stamped = [tok.split(marker, 1)[1] for tok in ldflags.split() if marker in tok]
        self.assertEqual(len(stamped), 1, f"expected one AgentPackageVersion in {ldflags!r}")
        return stamped[0]

    @mock.patch.dict(os.environ, {"PACKAGE_VERSION": PACKAGE_VERSION})
    @mock.patch("tasks.libs.common.utils.sys.platform", "darwin")
    def test_keeps_package_version_for_build_staging_paths(self, *_):
        # The macOS .dmg is built into a scratch directory ending in /bin.
        stamped = self.package_version("/var/folders/ab/T/datadog-agent-build/bin")

        self.assertEqual(stamped, self.PACKAGE_VERSION)
        self.assertNotEqual(stamped, "bin")

    @mock.patch.dict(os.environ, {"PACKAGE_VERSION": PACKAGE_VERSION})
    @mock.patch("tasks.libs.common.utils.sys.platform", "darwin")
    def test_darwin_reads_version_from_oci_install_path(self, *_):
        self.assertEqual(
            self.package_version(f"/opt/datadog-packages/datadog-agent/{self.OCI_VERSION}"), self.OCI_VERSION
        )

    @mock.patch.dict(os.environ, {"PACKAGE_VERSION": PACKAGE_VERSION})
    @mock.patch("tasks.libs.common.utils.sys.platform", "linux")
    def test_reads_version_from_oci_install_path(self, *_):
        # /<root>/datadog-packages/<product>/<version>: Linux upgrade detection reads it.
        self.assertEqual(
            self.package_version(f"/opt/datadog-packages/datadog-agent/{self.OCI_VERSION}"), self.OCI_VERSION
        )
        self.assertEqual(
            self.package_version(f"/opt/datadog-packages/datadog-installer/{self.OCI_VERSION}"), self.OCI_VERSION
        )

    @mock.patch.dict(os.environ, {"PACKAGE_VERSION": PACKAGE_VERSION})
    @mock.patch("tasks.libs.common.utils.sys.platform", "linux")
    def test_keeps_package_version_for_agent_install_path(self, *_):
        # deb/rpm Agent install into /opt/datadog-agent, the "datadog-agent" sentinel.
        self.assertEqual(self.package_version("/opt/datadog-agent"), self.PACKAGE_VERSION)

    @mock.patch.dict(os.environ, {"PACKAGE_VERSION": PACKAGE_VERSION})
    @mock.patch("tasks.libs.common.utils.sys.platform", "linux")
    def test_linux_stamps_other_install_directory_names(self, *_):
        # Pins the Linux behavior as it is: an install directory other than the sentinel is
        # stamped as the version.
        for install_path in ("/opt/datadog-installer", "/opt/datadog-dogstatsd"):
            with self.subTest(install_path=install_path):
                self.assertEqual(self.package_version(install_path), os.path.basename(install_path))

    @mock.patch.dict(os.environ, {"PACKAGE_VERSION": PACKAGE_VERSION})
    @mock.patch("tasks.libs.common.utils.sys.platform", "linux")
    def test_keeps_package_version_without_install_path(self, *_):
        self.assertEqual(self.package_version(None), self.PACKAGE_VERSION)

    @mock.patch.dict(os.environ, {"PACKAGE_VERSION": PACKAGE_VERSION})
    @mock.patch("tasks.libs.common.utils.sys.platform", "win32")
    def test_windows_derives_version_independently_of_install_path(self, *_):
        # Windows has no version in the install path and sets the tag explicitly instead.
        self.assertEqual(self.package_version("C:/opt/datadog-agent"), "7.85.0-devel+git.127.6ad5ce4-1")


class TestGetBuildFlags(unittest.TestCase):
    @mock.patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    @mock.patch("tasks.libs.common.utils.get_rc_x509_build_path", return_value="/src/agent/dev/rc-x509")
    def test_rc_x509_uses_the_build_directory_not_the_embedded_path(self, _build_path, _get_version_ldflags):
        _, _, env = get_build_flags(
            mock.Mock(), embedded_path="/opt/agent/embedded", include_rc_x509=True, target_platform="linux"
        )

        # The libdd-rc Go module ships the header, so cgo needs no include path.
        self.assertNotIn("rc-x509", env["CGO_CFLAGS"].replace("\\", "/"))
        self.assertIn("-L/src/agent/dev/rc-x509/lib", env["CGO_LDFLAGS"].replace("\\", "/"))
        self.assertNotIn("/opt/agent/embedded/include", env["CGO_CFLAGS"].replace("\\", "/"))
        self.assertNotIn("-static", env["CGO_LDFLAGS"])

    @mock.patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    @mock.patch("tasks.libs.common.utils.get_rc_x509_build_path", return_value="/src/agent/dev/rc-x509")
    def test_rc_x509_links_the_mingw_runtime_statically_on_windows(self, _build_path, _get_version_ldflags):
        ldflags, _, env = get_build_flags(
            mock.Mock(), embedded_path="/opt/agent/embedded", include_rc_x509=True, target_platform="win32"
        )

        # Only the unwinder and winpthread are linked statically, after the
        # library, so through -extldflags rather than CGO_LDFLAGS.
        self.assertIn("-static-libgcc -lgcc_eh -l:libpthread.a", ldflags)
        self.assertNotIn("-static", env["CGO_LDFLAGS"])

    @mock.patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    @mock.patch("tasks.libs.common.utils.get_rc_x509_build_path", return_value="/src/agent/dev/rc-x509")
    def test_rc_x509_flags_are_not_added_by_default(self, _build_path, _get_version_ldflags):
        _, _, env = get_build_flags(mock.Mock(), embedded_path="/opt/agent/embedded", target_platform="linux")

        self.assertNotIn("rc-x509", env["CGO_CFLAGS"])
        self.assertNotIn("rc-x509", env.get("CGO_LDFLAGS", ""))

    @mock.patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    @mock.patch("tasks.libs.common.utils.get_rtloader_paths", return_value=(["/dev/embedded/lib"], "", ""))
    def test_infers_python_home_from_bazel_rtloader_path(self, _get_rtloader_paths, _get_version_ldflags):
        ldflags, _, _ = get_build_flags(mock.Mock(), embedded_path="/dev", include_python=True)

        self.assertIn("python.pythonHome3=/dev/embedded", ldflags.replace("\\", "/"))

    @mock.patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    @mock.patch("tasks.libs.common.utils.get_rtloader_paths", return_value=(["/external/embedded/lib"], "", ""))
    def test_infers_python_home_from_selected_rtloader_root_path(self, _get_rtloader_paths, _get_version_ldflags):
        ldflags, _, _ = get_build_flags(
            mock.Mock(), embedded_path="/dev", rtloader_root="/external", include_python=True
        )

        self.assertIn("python.pythonHome3=/external/embedded", ldflags.replace("\\", "/"))

    @mock.patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    @mock.patch("tasks.libs.common.utils.get_rtloader_paths", return_value=(["/dev/lib"], "", ""))
    def test_does_not_infer_python_home_from_legacy_rtloader_path(self, _get_rtloader_paths, _get_version_ldflags):
        ldflags, _, _ = get_build_flags(mock.Mock(), embedded_path="/dev", include_python=True)

        self.assertNotIn("python.pythonHome3", ldflags)

    @mock.patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    @mock.patch(
        "tasks.libs.common.utils.get_rtloader_paths", return_value=(["/external/lib", "/dev/embedded/lib"], "", "")
    )
    def test_does_not_infer_python_home_when_selected_rtloader_is_legacy(
        self, _get_rtloader_paths, _get_version_ldflags
    ):
        # The selected (first) rtloader is a legacy root; a stale embedded lib from a prior
        # Bazel build must not override the Python home for the rtloader actually linked.
        ldflags, _, _ = get_build_flags(
            mock.Mock(), embedded_path="/dev", rtloader_root="/external", include_python=True
        )

        self.assertNotIn("python.pythonHome3", ldflags)

    @mock.patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    @mock.patch("tasks.libs.common.utils.get_rtloader_paths", return_value=(["/dev/lib", "/dev/embedded/lib"], "", ""))
    @mock.patch("tasks.libs.common.utils.sys.platform", "darwin")
    @mock.patch("tasks.libs.common.utils.get_xcode_version", return_value="15.0")
    def test_uses_external_linker_for_multiple_rtloader_rpaths_on_macos(
        self, _get_xcode_version, _get_rtloader_paths, _get_version_ldflags
    ):
        ldflags, _, _ = get_build_flags(mock.Mock(), embedded_path="/dev", include_python=True)

        self.assertIn("-Wl,-rpath,/dev/lib", ldflags)
        self.assertIn("-Wl,-rpath,/dev/embedded/lib", ldflags)

    @mock.patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    @mock.patch("tasks.libs.common.utils.platform.machine", return_value="aarch64")
    @mock.patch("tasks.libs.common.utils.platform.architecture", return_value=("32bit", "ELF"))
    def test_pins_go_env_for_32_bit_arm_userland_on_64_bit_kernel(self, _architecture, _machine, _get_version_ldflags):
        _, _, env = get_build_flags(mock.Mock())

        self.assertEqual({k: env.get(k) for k in ("CGO_ENABLED", "GOARCH")}, {"CGO_ENABLED": "1", "GOARCH": "arm"})

    @mock.patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    def test_cgo_cflags_keep_o2_and_let_a_later_opt_level_win(self, _get_version_ldflags):
        with mock.patch.dict(os.environ, {"CGO_CFLAGS": "-O0 -I/from/env"}):
            _, _, env = get_build_flags(mock.Mock())

        cflags = env["CGO_CFLAGS"].split()
        self.assertEqual(cflags[0], "-O2")
        self.assertLess(cflags.index("-O2"), cflags.index("-O0"))
        self.assertIn("-Werror", cflags)
        self.assertIn("-I/from/env", cflags)
