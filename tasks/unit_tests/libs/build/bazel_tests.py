import io
import os
import subprocess
import unittest
from unittest.mock import patch

from tasks.flavor import FipsBackend
from tasks.libs.build.bazel import bazel, package_from_path, split_label
from tasks.libs.common.utils import get_repo_root


class TestBazel(unittest.TestCase):
    def test_bazel_call(self):
        self.assertEqual(bazel("info", "release"), "")

    def test_bazel_output(self):
        expected_version = (get_repo_root() / ".bazelversion").read_text().strip()
        actual_output = bazel("info", "release", capture_output=True).strip()
        self.assertEqual(actual_output, f"release {expected_version}")

    @patch.dict(os.environ, {"PATH": os.devnull})
    def test_bazel_not_found(self):
        with self.assertRaises(SystemExit) as cm:
            bazel("info")
        self.assertIn("Please run `inv install-tools` for `bazel` support!", str(cm.exception.code))

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_capture_output(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx info", 0, "out\n", "")
        self.assertEqual(bazel("info", capture_output=True), "out\n")

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_ignore_errors_returns_completed_process(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx info", 1, "out\n", "err\n")
        res = bazel("info", ignore_errors=True, capture_output=True)
        self.assertEqual(res.returncode, 1)
        self.assertEqual(res.stdout, "out\n")
        self.assertEqual(res.stderr, "err\n")

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_capture_stderr(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx info", 0, "", "err\n")
        self.assertEqual(bazel("info", capture_stderr=True), "err\n")

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_capture_stderr_printed_on_failure(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx info", 2, "", "err\n")
        with patch("sys.stderr", new_callable=io.StringIO) as stderr, self.assertRaises(SystemExit) as cm:
            bazel("info", capture_stderr=True)
        self.assertEqual(cm.exception.code, 2)
        self.assertTrue(stderr.getvalue().endswith("err\n"))

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_allowed_exit_codes_tolerated(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx info", 4, "out\n", "")
        self.assertEqual(bazel("info", capture_output=True, allowed_exit_codes=frozenset({4})), "out\n")

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_disallowed_exit_code_still_fails(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx info", 2, "", "err\n")
        with self.assertRaises(SystemExit) as cm:
            bazel("info", allowed_exit_codes=frozenset({4}))
        self.assertEqual(cm.exception.code, 2)

    def test_capture_both_requires_ignore_errors(self):
        with self.assertRaises(ValueError):
            bazel("info", capture_output=True, capture_stderr=True)

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_input_disabled_by_default(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx info", 0, "", "")
        bazel("info")
        self.assertIsNone(run_command.call_args.kwargs["input"])

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_input_forwarding(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx info", 0, "", "")
        bazel("info", input="some input")
        self.assertEqual(run_command.call_args.kwargs["input"], "some input")

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    @patch.dict(os.environ, {}, clear=True)
    def test_no_omnibazel_flag_to_insert(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx run //:go", 0, "", "")
        bazel("run", "//:go")
        self.assertEqual(run_command.call_args.args[0], ("/bzlx", "run", "//:go"))

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    @patch.dict(os.environ, {"AGENT_FLAVOR": "fips", "INSTALL_DIR": "/opt"}, clear=True)
    def test_inserted_omnibazel_flags(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess(
            "/bzlx --max_idle_secs=5 run --platforms=//bazel/platforms:linux_x86_64_fips --//:install_dir=/opt //:go",
            0,
            "",
            "",
        )
        with (
            patch("tasks.libs.build.bazel.platform.system", return_value="Linux"),
            patch("tasks.libs.types.arch.platform.machine", return_value="x86_64"),
        ):
            bazel("--max_idle_secs=5", "run", "//:go", fips_backend=FipsBackend.msgo)
        self.assertEqual(
            run_command.call_args.args[0],
            (
                "/bzlx",
                "--max_idle_secs=5",
                "run",
                "--platforms=//bazel/platforms:linux_x86_64_fips",
                "--//:install_dir=/opt",
                "//:go",
            ),
        )

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    @patch.dict(os.environ, {"INSTALL_DIR": "/omnibus/build/dir"}, clear=True)
    def test_inserted_omnibazel_flags_on_macos(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx run //:go", 0, "", "")
        with patch("tasks.libs.build.bazel.platform.system", return_value="Darwin"):
            bazel("run", "//:go")
        self.assertEqual(
            run_command.call_args.args[0],
            ("/bzlx", "run", "--//:install_dir=/opt/datadog-agent", "//:go"),
        )

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    @patch.dict(os.environ, {"INSTALL_DIR": "C:/opt/datadog-agent"}, clear=True)
    def test_inserted_omnibazel_flags_on_windows(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("/bzlx run //:go", 0, "", "")
        with patch("tasks.libs.build.bazel.platform.system", return_value="Windows"):
            bazel("run", "//:go")
        self.assertEqual(
            run_command.call_args.args[0],
            ("/bzlx", "run", "--//:install_dir=C:/opt/datadog-agent", "//:go"),
        )

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_host_distribution_and_btfs_flags(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("", 0, "", "")
        with patch("tasks.libs.build.bazel.platform.system", return_value="Linux"):
            with patch.dict(
                os.environ,
                {
                    "INSTALL_DIR": "/opt/datadog-agent",
                    "OMNIBUS_HOST_DISTRIBUTION": "ociru",
                    "SYSTEM_PROBE_BIN": "/tmp/system-probe",
                },
                clear=True,
            ):
                bazel("build", "//:go")
                self.assertEqual(
                    run_command.call_args.args[0],
                    (
                        "/bzlx",
                        "build",
                        "--//:install_dir=/opt/datadog-agent",
                        "--//packages/agent:host_distribution=ociru",
                        "--//bazel/rules/ebpf:package_minimized_btfs=true",
                        "//:go",
                    ),
                )

            # Linux with SYSTEM_PROBE_BIN unset (e.g. repackage or non-sysprobe build) must not pin BTFs.
            with patch.dict(
                os.environ,
                {"INSTALL_DIR": "/opt/datadog-agent", "OMNIBUS_HOST_DISTRIBUTION": ""},
                clear=True,
            ):
                bazel("build", "//:go")
                self.assertEqual(
                    run_command.call_args.args[0],
                    (
                        "/bzlx",
                        "build",
                        "--//:install_dir=/opt/datadog-agent",
                        "//:go",
                    ),
                )

            # Heroku disables system-probe even when SYSTEM_PROBE_BIN is set.
            with patch.dict(
                os.environ,
                {
                    "AGENT_FLAVOR": "heroku",
                    "INSTALL_DIR": "/opt/datadog-agent",
                    "SYSTEM_PROBE_BIN": "/tmp/system-probe",
                    "DEPLOY_AGENT": "true",
                },
                clear=True,
            ):
                bazel("build", "//:go")
                self.assertEqual(
                    run_command.call_args.args[0],
                    (
                        "/bzlx",
                        "build",
                        "--//packages/agent:flavor=heroku",
                        "--//:install_dir=/opt/datadog-agent",
                        "--config=release",
                        "//:go",
                    ),
                )

            # Linux FIPS with SYSTEM_PROBE_BIN pins both FIPS platform and BTFs.
            with (
                patch("tasks.libs.types.arch.platform.machine", return_value="x86_64"),
                patch.dict(
                    os.environ,
                    {
                        "AGENT_FLAVOR": "fips",
                        "INSTALL_DIR": "/opt/datadog-agent",
                        "SYSTEM_PROBE_BIN": "/tmp/system-probe",
                    },
                    clear=True,
                ),
            ):
                bazel("build", "//:go", fips_backend=FipsBackend.msgo)
                self.assertEqual(
                    run_command.call_args.args[0],
                    (
                        "/bzlx",
                        "build",
                        "--platforms=//bazel/platforms:linux_x86_64_fips",
                        "--//:install_dir=/opt/datadog-agent",
                        "--//bazel/rules/ebpf:package_minimized_btfs=true",
                        "//:go",
                    ),
                )

            # Without INSTALL_DIR (non-Omnibus dda inv), Omnibus-only flags must not be inserted.
            with patch.dict(
                os.environ,
                {"OMNIBUS_HOST_DISTRIBUTION": "ociru", "SYSTEM_PROBE_BIN": "/tmp/system-probe"},
                clear=True,
            ):
                bazel("build", "//:go")
                self.assertEqual(run_command.call_args.args[0], ("/bzlx", "build", "//:go"))

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    @patch.dict(os.environ, {"AGENT_FLAVOR": "fips"}, clear=True)
    def test_fips_agent_flavor_without_fips_backend(self, _, run_command):
        with self.assertRaises(ValueError):
            bazel("build", "//:go")
        run_command.assert_not_called()

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    @patch.dict(os.environ, {}, clear=True)
    def test_fips_backend(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("", 0, "", "")
        with (
            patch("tasks.libs.build.bazel.platform.system", return_value="Linux"),
            patch("tasks.libs.types.arch.platform.machine", return_value="aarch64"),
        ):
            bazel("build", "//:go", fips_backend=FipsBackend.msgo)
        self.assertEqual(
            run_command.call_args.args[0],
            ("/bzlx", "build", "--platforms=//bazel/platforms:linux_arm64_fips", "//:go"),
        )

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_e2e_coverage_flag(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("", 0, "", "")
        with patch.dict(os.environ, {"E2E_COVERAGE_PIPELINE": "true"}, clear=True):
            for cmd in ("build", "cquery", "run", "query", "info"):
                bazel(cmd, "//:go")
                self.assertEqual(run_command.call_args.args[0], ("/bzlx", cmd, "--config=e2e-coverage", "//:go"))
        for env in ({}, {"E2E_COVERAGE_PIPELINE": "false"}):
            with patch.dict(os.environ, env, clear=True):
                bazel("build", "//:go")
                self.assertEqual(run_command.call_args.args[0], ("/bzlx", "build", "//:go"))

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    def test_release_flag(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("", 0, "", "")
        for env in ({"DEPLOY_AGENT": "true"}, {"DDR_WORKFLOW_ID": "wf-123"}):
            with patch.dict(os.environ, env, clear=True):
                for cmd in ("build", "cquery", "run", "query", "info"):
                    bazel(cmd, "//:go")
                    self.assertEqual(run_command.call_args.args[0], ("/bzlx", cmd, "--config=release", "//:go"))
        for env in ({}, {"DEPLOY_AGENT": "false"}, {"DDR_WORKFLOW_ID": ""}):
            with patch.dict(os.environ, env, clear=True):
                bazel("build", "//:go")
                self.assertEqual(run_command.call_args.args[0], ("/bzlx", "build", "//:go"))

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    @patch.dict(os.environ, {}, clear=True)
    def test_boringcrypto_fips_backend(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess("", 0, "", "")
        bazel("build", "//:go", fips_backend=FipsBackend.boringcrypto)
        self.assertEqual(
            run_command.call_args.args[0],
            ("/bzlx", "build", "--@rules_go//go/toolchain:sdk_name=boringcrypto", "//:go"),
        )

    @patch("tasks.libs.build.bazel._run_command")
    @patch("tasks.libs.build.bazel.shutil.which", return_value="/bzlx")
    @patch.dict(os.environ, {"AGENT_FLAVOR": "fips"}, clear=True)
    def test_fips_agent_flavor_with_boringcrypto(self, _, run_command):
        with self.assertRaises(ValueError):
            bazel("build", "//:go", fips_backend=FipsBackend.boringcrypto)
        run_command.assert_not_called()


class TestSplitLabel(unittest.TestCase):
    def test_no_repo(self):
        parts = split_label("//pkg/foo:bar")
        self.assertIsNone(parts.repo)
        self.assertEqual(parts.package, "pkg/foo")
        self.assertEqual(parts.name, "bar")

    def test_single_at_repo(self):
        parts = split_label("@myrepo//pkg/foo:bar")
        self.assertEqual(parts.repo, "myrepo")
        self.assertEqual(parts.package, "pkg/foo")
        self.assertEqual(parts.name, "bar")

    def test_double_at_repo(self):
        parts = split_label("@@myrepo//pkg/foo:bar")
        self.assertEqual(parts.repo, "myrepo")
        self.assertEqual(parts.package, "pkg/foo")
        self.assertEqual(parts.name, "bar")

    def test_root_package(self):
        parts = split_label("//:foo")
        self.assertIsNone(parts.repo)
        self.assertEqual(parts.package, "")
        self.assertEqual(parts.name, "foo")

    def test_root_package_with_repo(self):
        parts = split_label("@myrepo//:foo")
        self.assertEqual(parts.repo, "myrepo")
        self.assertEqual(parts.package, "")
        self.assertEqual(parts.name, "foo")

    def test_no_explicit_name(self):
        parts = split_label("//pkg/foo")
        self.assertIsNone(parts.repo)
        self.assertEqual(parts.package, "pkg/foo")
        self.assertIsNone(parts.name)

    def test_at_main_workspace(self):
        # "@//" and "@@//" both mean the main workspace — repo should be None
        parts_single = split_label("@//pkg:target")
        self.assertIsNone(parts_single.repo)
        parts_double = split_label("@@//pkg:target")
        self.assertIsNone(parts_double.repo)

    def test_deep_package(self):
        parts = split_label("@@com_github_foo//a/b/c/d:e")
        self.assertEqual(parts.repo, "com_github_foo")
        self.assertEqual(parts.package, "a/b/c/d")
        self.assertEqual(parts.name, "e")


class TestPackageFromPath(unittest.TestCase):
    def test_relative_path(self):
        self.assertEqual(package_from_path("pkg/foo"), "pkg/foo")

    def test_relative_path_dot_slash(self):
        self.assertEqual(package_from_path("./pkg/foo"), "pkg/foo")

    def test_relative_path_backslash(self):
        self.assertEqual(package_from_path("pkg\\foo"), "pkg/foo")

    def test_dot_is_root_package(self):
        # A bare "." represents the repo root — the Bazel root package is ""
        self.assertEqual(package_from_path("."), "")

    def test_absolute_path(self):
        repo_root = get_repo_root()
        abs_path = os.path.join(str(repo_root), "pkg", "foo")
        self.assertEqual(package_from_path(abs_path), "pkg/foo")

    def test_absolute_path_nested(self):
        repo_root = get_repo_root()
        abs_path = os.path.join(str(repo_root), "comp", "core", "config")
        self.assertEqual(package_from_path(abs_path), "comp/core/config")


if __name__ == "__main__":
    unittest.main()
