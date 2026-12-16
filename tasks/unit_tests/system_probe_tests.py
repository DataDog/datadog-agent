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
        if not (isinstance(node, ast.Expr) and isinstance(node.value, ast.Call)):
            continue
        call = node.value
        if not (isinstance(call.func, ast.Name) and call.func.id == "test_suite"):
            continue
        kws = {kw.arg: kw.value for kw in call.keywords if kw.arg is not None}
        name, tests = kws.get("name"), kws.get("tests")
        if not (isinstance(name, ast.Constant) and name.value == "macos_tests"):
            continue
        if not isinstance(tests, ast.List):
            raise ValueError(f"macos_tests tests attribute must be a list literal in {build_file}")
        labels: list[str] = []
        for elt in tests.elts:
            if not (isinstance(elt, ast.Constant) and isinstance(elt.value, str)):
                raise ValueError(f"macos_tests contains non-string entry in {build_file}")
            labels.append(elt.value)
        return labels
    raise ValueError(f"macos_tests test_suite not found in {build_file}")


class TestMacosTestsDriftGuard(unittest.TestCase):
    def test_macos_tests_suite_matches_darwin_packages(self):
        actual = _parse_macos_tests_suite(MACOS_TESTS_BUILD)
        self.assertEqual(len(actual), len(set(actual)))
        self.assertEqual(set(actual), set(system_probe.darwin_test_packages(REPO_ROOT)))

    def test_darwin_test_packages_fixture_positive_and_negative_controls(self):
        fixtures = {
            "pkg/network/foo/foo_darwin_test.go": "package foo\n",
            "pkg/network/archpkg/foo_darwin_arm64_test.go": "package archpkg\n",
            "cmd/system-probe/bar/bar_test.go": "//go:build (linux && bpf) || darwin\n\npackage bar\n",
            "pkg/network/neg_plain/other_test.go": "//go:build !darwin\n\npackage neg_plain\n",
            "pkg/network/neg_space/other_test.go": "//go:build ! darwin\n\npackage neg_space\n",
            "pkg/network/neg_group/other_test.go": "//go:build !(darwin || linux)\n\npackage neg_group\n",
            "BUILD.commented.bazel": (
                'test_suite(name = "macos_tests", tests = [\n'
                '    "//pkg/network/foo:foo_test",\n'
                '    # "//cmd/system-probe/api:api_test",\n'
                "])\n"
            ),
            "BUILD.bazel": 'go_library(name = "empty")\n',
        }
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for rel_path, content in fixtures.items():
                path = root / rel_path
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(content, encoding="utf-8")

            self.assertEqual(
                system_probe.darwin_test_packages(root),
                ["//cmd/system-probe/bar:bar_test", "//pkg/network/archpkg:archpkg_test", "//pkg/network/foo:foo_test"],
            )
            self.assertEqual(_parse_macos_tests_suite(root / "BUILD.commented.bazel"), ["//pkg/network/foo:foo_test"])
            with self.assertRaises(ValueError):
                _parse_macos_tests_suite(root / "BUILD.bazel")


@patch.object(system_probe, "is_macos", True)
@patch.object(system_probe, "is_windows", False)
class TestSystemProbeTestMacos(unittest.TestCase):
    @patch("tasks.system_probe.bazel")
    @patch("tasks.system_probe.build_object_files")
    @patch("tasks.system_probe.schema_codegen")
    def test_default_runs_macos_suite_and_binary_without_gopath_or_sudo(self, mock_codegen, mock_build_obj, mock_bazel):
        ctx = MagicMock(spec=Context)
        with patch.dict("os.environ", {}, clear=True):
            system_probe.test(ctx)
        mock_bazel.assert_called_once_with(
            "test", "--test_output=errors", "//cmd/system-probe:macos_tests", "//cmd/system-probe:system-probe"
        )
        mock_build_obj.assert_not_called()
        mock_codegen.assert_not_called()
        ctx.run.assert_not_called()

    @patch("tasks.system_probe.bazel")
    def test_flags_and_functional_map_to_bazel_argv(self, mock_bazel):
        system_probe.test(
            MagicMock(spec=Context),
            packages="./pkg/network/dns ./pkg/network/filter/...",
            run="^TestParseDNSServers$",
            failfast=True,
            timeout=" 2m ",
            extra_arguments="-short --count=1 -test.v -custom=foo",
            functional=True,
            bazel_args="--config=gorace --test_output=streamed",
        )
        expected = (
            "test --test_output=errors --build_tests_only"
            " --test_arg=-test.run=^TestParseDNSServers$ --test_arg=-test.failfast --notest_keep_going"
            " --test_arg=-test.timeout=2m --test_timeout=120"
            " --test_arg=-test.short --test_arg=-test.count=1 --test_arg=-test.v --test_arg=-custom=foo"
            " --test_env=RUN_NSTAT_FUNCTIONAL_TEST=1 --nocache_test_results"
            " --config=gorace --test_output=streamed //pkg/network/dns:all //pkg/network/filter/..."
        ).split()
        mock_bazel.assert_called_once_with(*expected)

    @patch("tasks.system_probe.bazel")
    def test_unsupported_macos_options_fail_closed(self, mock_bazel):
        ctx = MagicMock(spec=Context)
        for kwargs in (
            {"output_path": "/tmp/out"},
            {"bundle_ebpf": True},
            {"packages": "   "},
            {"timeout": ""},
            {"timeout": "not-a-duration"},
        ):
            with self.subTest(kwargs=kwargs), self.assertRaises(Exit):
                system_probe.test(ctx, **kwargs)
        mock_bazel.assert_not_called()


@patch.object(system_probe, "is_macos", False)
@patch.object(system_probe, "is_windows", False)
class TestSystemProbeTestLinuxRegression(unittest.TestCase):
    def test_linux_rejects_macos_only_flags(self):
        ctx = MagicMock(spec=Context)
        for kwargs in ({"functional": True}, {"bazel_args": "--config=gorace"}):
            with self.subTest(kwargs=kwargs), self.assertRaises(Exit):
                system_probe.test(ctx, **kwargs)

    def test_linux_requires_gopath(self):
        with patch.dict("os.environ", {}, clear=True), self.assertRaises(Exit) as cm:
            system_probe.test(MagicMock(spec=Context))
        self.assertIn("GOPATH is not set", cm.exception.message)

    def test_linux_and_windows_go_test_dispatch(self):
        for is_win, expected_prefix in ((False, "sudo -E go test "), (True, "go test ")):
            ctx = MagicMock(spec=Context, cwd="/repo")
            ctx.run.return_value = MagicMock(exited=0)
            with (
                self.subTest(is_windows=is_win),
                patch.dict("os.environ", {"GOPATH": "/go"}, clear=True),
                patch.multiple(
                    system_probe,
                    is_windows=is_win,
                    build_object_files=MagicMock(),
                    schema_codegen=MagicMock(),
                    get_sysprobe_test_buildtags=MagicMock(return_value=["test"]),
                    is_root=MagicMock(return_value=False),
                    go_package_dirs=MagicMock(return_value=["/repo/pkg/network"]),
                    get_build_flags=MagicMock(return_value=("", "", {})),
                ),
            ):
                system_probe.test(ctx, packages="./pkg/network", skip_object_files=True)
            cmd = ctx.run.call_args[0][0]
            self.assertTrue(cmd.startswith(expected_prefix), cmd)
            self.assertEqual("sudo" in cmd, not is_win)


class TestSystemProbeTestKmtDelegation(unittest.TestCase):
    @patch("tasks.kmt.test")
    def test_kmt_and_alien_vms_delegate_to_kmt_test(self, mock_kmt_test):
        cases = (
            (
                True,
                {
                    "kmt_vms": "ubuntu_22.04-local-distro",
                    "packages": "./pkg/ebpf ./pkg/network/dns",
                    "run": "TestLockRanges",
                    "failfast": True,
                    "timeout": " 2m ",
                    "extra_arguments": "-short --count=1",
                },
                {
                    "component": "system-probe",
                    "vms": "ubuntu_22.04-local-distro",
                    "alien_vms": None,
                    "packages": "./pkg/ebpf,./pkg/network/dns",
                    "run": "TestLockRanges",
                    "test_extra_arguments": "-test.short -test.count=1 -test.failfast -test.timeout=2m",
                },
            ),
            (
                False,
                {"alien_vms": "./alien.profile"},
                {
                    "component": "system-probe",
                    "vms": None,
                    "alien_vms": "./alien.profile",
                    "packages": None,
                    "run": None,
                    "test_extra_arguments": None,
                },
            ),
        )
        for is_macos, call_kwargs, expected_kwargs in cases:
            mock_kmt_test.reset_mock()
            ctx = MagicMock(spec=Context)
            with self.subTest(call_kwargs=call_kwargs), patch.object(system_probe, "is_macos", is_macos):
                system_probe.test(ctx, **call_kwargs)
            mock_kmt_test.assert_called_once_with(ctx, **expected_kwargs)

    @patch("tasks.system_probe.bazel")
    @patch("tasks.kmt.test")
    @patch.object(system_probe, "is_macos", True)
    def test_kmt_rejects_incompatible_and_invalid_options(self, mock_kmt_test, mock_bazel):
        ctx = MagicMock(spec=Context)
        extra_bad = (
            ("alien_vms", "./alien.profile"),
            ("output_path", "/tmp/out"),
            ("bundle_ebpf", True),
            ("skip_object_files", True),
            ("functional", True),
            ("bazel_args", "--config=gorace"),
            ("packages", "   "),
            ("timeout", ""),
            ("timeout", "not-a-duration"),
        )
        for kwargs in ({"kmt_vms": ""}, {"alien_vms": "   "}, *({"kmt_vms": "vm1", k: v} for k, v in extra_bad)):
            with self.subTest(kwargs=kwargs), self.assertRaises(Exit):
                system_probe.test(ctx, **kwargs)
        mock_kmt_test.assert_not_called()
        mock_bazel.assert_not_called()
