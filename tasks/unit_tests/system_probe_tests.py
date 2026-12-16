import ast
import tempfile
import unittest
from pathlib import Path
from unittest.mock import MagicMock, patch

from invoke.context import Context
from invoke.exceptions import Exit

from tasks import system_probe

REPO_ROOT = Path(__file__).resolve().parents[2]
MACOS_TESTS_BUILD = REPO_ROOT / "cmd" / "system-probe" / "BUILD.bazel"


def _parse_macos_tests_suite(build_file: Path) -> list[str]:
    tree = ast.parse(build_file.read_text(encoding="utf-8"), filename=str(build_file))
    for node in tree.body:
        if not isinstance(node, ast.Expr) or not isinstance(node.value, ast.Call):
            continue
        call = node.value
        if not isinstance(call.func, ast.Name) or call.func.id != "test_suite":
            continue
        keywords = {kw.arg: kw.value for kw in call.keywords if kw.arg is not None}
        name_node = keywords.get("name")
        if not (isinstance(name_node, ast.Constant) and name_node.value == "macos_tests"):
            continue
        tests_node = keywords.get("tests")
        if not isinstance(tests_node, ast.List):
            raise ValueError(f"macos_tests tests attribute must be a list literal in {build_file}")
        labels: list[str] = []
        for elt in tests_node.elts:
            if not (isinstance(elt, ast.Constant) and isinstance(elt.value, str)):
                raise ValueError(f"macos_tests contains non-string entry in {build_file}")
            labels.append(elt.value)
        return labels
    raise ValueError(f"macos_tests test_suite not found in {build_file}")


class TestMacosTestsDriftGuard(unittest.TestCase):
    def test_macos_tests_suite_matches_darwin_packages(self):
        actual = _parse_macos_tests_suite(MACOS_TESTS_BUILD)
        expected = system_probe.darwin_test_packages(REPO_ROOT)
        self.assertEqual(len(actual), len(set(actual)))
        self.assertEqual(set(actual), set(expected))

    def test_darwin_test_packages_fixture_positive_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            # Positive control 1: *_darwin_test.go suffix
            (root / "pkg" / "network" / "foo").mkdir(parents=True)
            (root / "pkg" / "network" / "foo" / "foo_darwin_test.go").write_text(
                "package foo\n",
                encoding="utf-8",
            )
            # Positive control 2: *_darwin_<goarch>_test.go suffix
            (root / "pkg" / "network" / "archpkg").mkdir(parents=True)
            (root / "pkg" / "network" / "archpkg" / "foo_darwin_arm64_test.go").write_text(
                "package archpkg\n",
                encoding="utf-8",
            )
            # Positive control 3: //go:build darwin constraint
            (root / "cmd" / "system-probe" / "bar").mkdir(parents=True)
            (root / "cmd" / "system-probe" / "bar" / "bar_test.go").write_text(
                "//go:build (linux && bpf) || darwin\n\npackage bar\n",
                encoding="utf-8",
            )
            # Negative controls: negated //go:build forms must be ignored
            for pkg_name, expr in (
                ("negated_plain", "!darwin"),
                ("negated_space", "! darwin"),
                ("negated_group", "!(darwin || linux)"),
            ):
                neg_dir = root / "pkg" / "network" / pkg_name
                neg_dir.mkdir(parents=True)
                (neg_dir / "other_test.go").write_text(
                    f"//go:build {expr}\n\npackage {pkg_name}\n",
                    encoding="utf-8",
                )
            # Negative control: commented-out labels inside tests = [...] must be excluded
            commented_build = root / "BUILD.commented.bazel"
            commented_build.write_text(
                'test_suite(\n'
                '    name = "macos_tests",\n'
                '    tests = [\n'
                '        "//pkg/network/foo:foo_test",\n'
                '        # "//cmd/system-probe/api:api_test",\n'
                '    ],\n'
                ')\n',
                encoding="utf-8",
            )
            # Negative control: missing macos_tests block fails closed
            bad_build = root / "BUILD.bazel"
            bad_build.write_text('go_library(name = "empty")\n', encoding="utf-8")

            self.assertEqual(
                system_probe.darwin_test_packages(root),
                [
                    "//cmd/system-probe/bar:bar_test",
                    "//pkg/network/archpkg:archpkg_test",
                    "//pkg/network/foo:foo_test",
                ],
            )
            self.assertEqual(
                _parse_macos_tests_suite(commented_build),
                ["//pkg/network/foo:foo_test"],
            )
            with self.assertRaises(ValueError):
                _parse_macos_tests_suite(bad_build)


class TestSystemProbeHelpers(unittest.TestCase):
    def test_go_duration_seconds_valid(self):
        self.assertEqual(system_probe._go_duration_seconds("5m"), 300)
        self.assertEqual(system_probe._go_duration_seconds("1h30m"), 5400)
        self.assertEqual(system_probe._go_duration_seconds("1h2m3s"), 3723)
        self.assertEqual(system_probe._go_duration_seconds("45s"), 45)

    def test_go_duration_seconds_invalid(self):
        for bad in ("", "   ", "0s", "abc", "-5m", "10", "5ms"):
            with self.subTest(bad=bad), self.assertRaises(Exit):
                system_probe._go_duration_seconds(bad)

    def test_test_binary_flags(self):
        self.assertEqual(system_probe._test_binary_flags(""), [])
        self.assertEqual(
            system_probe._test_binary_flags("-short --count=1 -test.v --test.failfast -custom=foo"),
            ["-test.short", "-test.count=1", "-test.v", "-test.failfast", "-custom=foo"],
        )


class TestSystemProbeTestMacos(unittest.TestCase):
    @patch("tasks.system_probe.bazel")
    @patch("tasks.system_probe.build_object_files")
    @patch("tasks.system_probe.schema_codegen")
    @patch.object(system_probe, "is_macos", True)
    @patch.object(system_probe, "is_windows", False)
    def test_default_runs_macos_suite_and_binary_without_gopath_or_sudo(self, mock_codegen, mock_build_obj, mock_bazel):
        ctx = MagicMock(spec=Context)
        with patch.dict("os.environ", {}, clear=True):
            system_probe.test(ctx)

        mock_bazel.assert_called_once_with(
            "test",
            "--test_output=errors",
            "//cmd/system-probe:macos_tests",
            "//cmd/system-probe:system-probe",
        )
        mock_build_obj.assert_not_called()
        mock_codegen.assert_not_called()
        ctx.run.assert_not_called()

    @patch("tasks.system_probe.bazel")
    @patch.object(system_probe, "is_macos", True)
    @patch.object(system_probe, "is_windows", False)
    def test_flags_map_to_bazel_argv(self, mock_bazel):
        ctx = MagicMock(spec=Context)
        system_probe.test(
            ctx,
            packages="./pkg/network/dns ./pkg/network/filter/...",
            run="^TestParseDNSServers$",
            failfast=True,
            timeout=" 2m ",
            extra_arguments="-short --count=1",
            bazel_args="--config=gorace --test_output=streamed",
        )

        mock_bazel.assert_called_once_with(
            "test",
            "--test_output=errors",
            "--build_tests_only",
            "--test_arg=-test.run=^TestParseDNSServers$",
            "--test_arg=-test.failfast",
            "--notest_keep_going",
            "--test_arg=-test.timeout=2m",
            "--test_timeout=120",
            "--test_arg=-test.short",
            "--test_arg=-test.count=1",
            "--config=gorace",
            "--test_output=streamed",
            "//pkg/network/dns:all",
            "//pkg/network/filter/...",
        )

    @patch("tasks.system_probe.bazel")
    @patch.object(system_probe, "is_macos", True)
    @patch.object(system_probe, "is_windows", False)
    def test_functional_sets_env_and_nocache(self, mock_bazel):
        ctx = MagicMock(spec=Context)
        system_probe.test(
            ctx,
            packages="./pkg/network/tracer/connection/nstat",
            functional=True,
            bazel_args="--test_output=all",
        )

        mock_bazel.assert_called_once_with(
            "test",
            "--test_output=errors",
            "--build_tests_only",
            "--test_env=RUN_NSTAT_FUNCTIONAL_TEST=1",
            "--nocache_test_results",
            "--test_output=all",
            "//pkg/network/tracer/connection/nstat:all",
        )

    @patch("tasks.system_probe.bazel")
    @patch.object(system_probe, "is_macos", True)
    @patch.object(system_probe, "is_windows", False)
    def test_unsupported_macos_options_fail_closed(self, mock_bazel):
        ctx = MagicMock(spec=Context)
        with self.assertRaises(Exit):
            system_probe.test(ctx, output_path="/tmp/out")
        with self.assertRaises(Exit):
            system_probe.test(ctx, bundle_ebpf=True)
        with self.assertRaises(Exit):
            system_probe.test(ctx, packages="   ")
        with self.assertRaises(Exit):
            system_probe.test(ctx, timeout="")
        with self.assertRaises(Exit):
            system_probe.test(ctx, timeout="   ")
        mock_bazel.assert_not_called()


class TestSystemProbeTestLinuxAndWindowsRegression(unittest.TestCase):
    @patch.object(system_probe, "is_macos", False)
    @patch.object(system_probe, "is_windows", False)
    def test_linux_rejects_macos_only_flags(self):
        ctx = MagicMock(spec=Context)
        with self.assertRaises(Exit):
            system_probe.test(ctx, functional=True)
        with self.assertRaises(Exit):
            system_probe.test(ctx, bazel_args="--config=gorace")

    @patch.object(system_probe, "is_macos", False)
    @patch.object(system_probe, "is_windows", False)
    def test_linux_requires_gopath(self):
        ctx = MagicMock(spec=Context)
        with patch.dict("os.environ", {}, clear=True), self.assertRaises(Exit) as cm:
            system_probe.test(ctx)
        self.assertIn("GOPATH is not set", cm.exception.message)

    @patch("tasks.system_probe.schema_codegen")
    @patch("tasks.system_probe.get_build_flags", return_value=("", "", {}))
    @patch("tasks.system_probe.go_package_dirs", return_value=["/repo/pkg/dyninst/object"])
    @patch("tasks.system_probe.is_root", return_value=False)
    @patch("tasks.system_probe.get_sysprobe_test_buildtags", return_value=["linux_bpf", "test"])
    @patch("tasks.system_probe.build_object_files")
    @patch.object(system_probe, "is_macos", False)
    @patch.object(system_probe, "is_windows", False)
    def test_linux_runs_sudo_go_test_unchanged(
        self,
        mock_build_obj,
        _mock_tags,
        _mock_is_root,
        _mock_dirs,
        _mock_flags,
        _mock_codegen,
    ):
        ctx = MagicMock(spec=Context)
        ctx.cwd = "/repo"
        ctx.run.return_value = MagicMock(exited=0)
        with patch.dict("os.environ", {"GOPATH": "/go"}, clear=True):
            system_probe.test(
                ctx,
                packages="pkg/dyninst/object",
                extra_arguments="--short",
                skip_object_files=True,
            )

        mock_build_obj.assert_not_called()
        cmd = ctx.run.call_args[0][0]
        self.assertTrue(cmd.startswith("sudo -E go test "))
        self.assertIn("--short", cmd)
        self.assertIn("/repo/pkg/dyninst/object", cmd)

    @patch("tasks.system_probe.schema_codegen")
    @patch("tasks.system_probe.get_build_flags", return_value=("", "", {}))
    @patch("tasks.system_probe.go_package_dirs", return_value=["C:\\repo\\pkg\\network"])
    @patch("tasks.system_probe.get_sysprobe_test_buildtags", return_value=["npm", "test"])
    @patch("tasks.system_probe.build_object_files")
    @patch.object(system_probe, "is_macos", False)
    @patch.object(system_probe, "is_windows", True)
    def test_windows_runs_go_test_without_sudo(
        self,
        _mock_build_obj,
        _mock_tags,
        _mock_dirs,
        _mock_flags,
        _mock_codegen,
    ):
        ctx = MagicMock(spec=Context)
        ctx.cwd = "C:\\repo"
        ctx.run.return_value = MagicMock(exited=0)
        with patch.dict("os.environ", {"GOPATH": "C:\\go"}, clear=True):
            system_probe.test(ctx, packages="./pkg/network", skip_object_files=True)

        cmd = ctx.run.call_args[0][0]
        self.assertTrue(cmd.startswith("go test "))
        self.assertNotIn("sudo", cmd)


class TestSystemProbeTestKmtDelegation(unittest.TestCase):
    @patch("tasks.kmt.test")
    @patch.object(system_probe, "is_macos", True)
    def test_kmt_vms_delegates_kwargs_and_flags(self, mock_kmt_test):
        ctx = MagicMock(spec=Context)
        system_probe.test(
            ctx,
            kmt_vms="ubuntu_22.04-local-distro",
            packages="./pkg/ebpf ./pkg/network/dns",
            run="TestLockRanges",
            failfast=True,
            timeout=" 2m ",
            extra_arguments="-short --count=1",
        )

        mock_kmt_test.assert_called_once_with(
            ctx,
            component="system-probe",
            vms="ubuntu_22.04-local-distro",
            alien_vms=None,
            packages="./pkg/ebpf,./pkg/network/dns",
            run="TestLockRanges",
            test_extra_arguments="-test.short -test.count=1 -test.failfast -test.timeout=2m",
        )

    @patch("tasks.kmt.test")
    @patch.object(system_probe, "is_macos", False)
    def test_alien_vms_delegates_with_defaults(self, mock_kmt_test):
        ctx = MagicMock(spec=Context)
        system_probe.test(ctx, alien_vms="./alien.profile")

        mock_kmt_test.assert_called_once_with(
            ctx,
            component="system-probe",
            vms=None,
            alien_vms="./alien.profile",
            packages=None,
            run=None,
            test_extra_arguments=None,
        )

    @patch("tasks.system_probe.bazel")
    @patch("tasks.kmt.test")
    @patch.object(system_probe, "is_macos", True)
    def test_kmt_rejects_incompatible_and_invalid_options(self, mock_kmt_test, mock_bazel):
        ctx = MagicMock(spec=Context)
        bad_calls = [
            {"kmt_vms": ""},
            {"kmt_vms": "   "},
            {"alien_vms": ""},
            {"alien_vms": "   "},
            {"kmt_vms": "vm1", "alien_vms": "./alien.profile"},
            {"kmt_vms": "vm1", "output_path": "/tmp/out"},
            {"kmt_vms": "vm1", "bundle_ebpf": True},
            {"kmt_vms": "vm1", "skip_object_files": True},
            {"alien_vms": "./alien.profile", "skip_object_files": True},
            {"kmt_vms": "vm1", "functional": True},
            {"kmt_vms": "vm1", "bazel_args": "--config=gorace"},
            {"kmt_vms": "vm1", "packages": "   "},
            {"kmt_vms": "vm1", "timeout": ""},
            {"kmt_vms": "vm1", "timeout": "   "},
            {"kmt_vms": "vm1", "timeout": "not-a-duration"},
        ]
        for kwargs in bad_calls:
            with self.subTest(kwargs=kwargs), self.assertRaises(Exit):
                system_probe.test(ctx, **kwargs)
        mock_kmt_test.assert_not_called()
        mock_bazel.assert_not_called()
