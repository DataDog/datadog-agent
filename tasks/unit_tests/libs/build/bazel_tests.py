import io
import json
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
    @patch.dict(os.environ, {"AGENT_FLAVOR": "fips", "INSTALL_DIR": "/opt"})
    def test_inserted_omnibazel_flags(self, _, run_command):
        run_command.return_value = subprocess.CompletedProcess(
            "/bzlx --max_idle_secs=5 run --platforms=//bazel/platforms:linux_x86_64_fips --//:install_dir=/opt --//:output_config_dir= //:go",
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
                "--//:output_config_dir=",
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
            ("/bzlx", "run", "--//:install_dir=/opt/datadog-agent", "--//:output_config_dir=", "//:go"),
        )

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
    def test_unsupported_fips_backend(self, _, run_command):
        with self.assertRaises(NotImplementedError):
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


def _cquery_json_rows(*rows: tuple[str, list[str]]) -> str:
    return "\n".join(json.dumps([label, paths]) for label, paths in rows) + "\n"


class TestBuildBinariesWithBazel(unittest.TestCase):
    @patch("tasks.libs.build.bazel._install_bazel_binary")
    @patch("tasks.libs.build.bazel.bazel")
    def test_batches_build_cquery_and_info(self, bazel_fn, install):
        from tasks.libs.build.bazel import build_binaries_with_bazel

        bazel_fn.side_effect = [
            "",
            _cquery_json_rows(
                ("@@//pkg:a", ["bazel-out/cfg1/bin/pkg/a"]),
                ("@@//pkg:b", ["bazel-out/cfg2/bin/pkg/b"]),
            ),
            "/execroot\n",
        ]
        dests = {"//pkg:a": "/dest/a", "//pkg:b": "/dest/b"}
        build_binaries_with_bazel(dests, args=["--platforms=//bazel/platforms:linux_arm64"])

        self.assertEqual([c.args[0] for c in bazel_fn.call_args_list], ["build", "cquery", "info"])
        self.assertEqual(
            bazel_fn.call_args_list[0].args,
            ("build", "//pkg:a", "//pkg:b", "--platforms=//bazel/platforms:linux_arm64"),
        )
        self.assertEqual(bazel_fn.call_args_list[1].args[1], "set(//pkg:a //pkg:b)")
        self.assertEqual(install.call_count, 2)
        install.assert_any_call(os.path.join("/execroot", "bazel-out/cfg1/bin/pkg/a"), "/dest/a", None)
        install.assert_any_call(os.path.join("/execroot", "bazel-out/cfg2/bin/pkg/b"), "/dest/b", None)

    @patch("tasks.libs.build.bazel.bazel")
    def test_label_normalization_and_tab_in_path(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_output_paths

        bazel_fn.side_effect = [
            _cquery_json_rows(
                ("@@//pkg/foo:foo", ["bazel-out/k8/bin/pkg/foo/has\ttab"]),
                ("//pkg/bar:bar", ["bazel-out/k8/bin/pkg/bar/bar"]),
                ("@@//pkg/baz:multi", ["bazel-out/k8/bin/pkg/baz/1", "bazel-out/k8/bin/pkg/baz/2"]),
            ),
            "/execroot\n",
        ]
        out = bazel_output_paths(["//pkg/foo", "@@//pkg/bar:bar", "//pkg/baz:multi"])
        self.assertEqual(bazel_fn.call_count, 2)
        self.assertEqual(out["//pkg/foo"], [os.path.join("/execroot", "bazel-out/k8/bin/pkg/foo/has\ttab")])
        self.assertEqual(out["@@//pkg/bar:bar"], [os.path.join("/execroot", "bazel-out/k8/bin/pkg/bar/bar")])
        self.assertEqual(
            out["//pkg/baz:multi"],
            [
                os.path.join("/execroot", "bazel-out/k8/bin/pkg/baz/1"),
                os.path.join("/execroot", "bazel-out/k8/bin/pkg/baz/2"),
            ],
        )

    @patch("tasks.libs.build.bazel.bazel")
    def test_unmatched_alias_or_external_repo_falls_back_to_single_cquery(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_output_paths

        bazel_fn.side_effect = [
            _cquery_json_rows(
                ("@@//pkg:a", ["bazel-out/k8/bin/pkg/a"]),
                ("@@bazel_skylib+//:x", ["bazel-out/k8/bin/external/bazel_skylib+/x"]),
            ),
            "/execroot\n",
            "bazel-out/k8/bin/external/bazel_skylib+/x\n",
        ]
        out = bazel_output_paths(["//pkg:a", "@bazel_skylib//:x"], args=["--platforms=//bazel/platforms:linux_arm64"])
        self.assertEqual([c.args[0] for c in bazel_fn.call_args_list], ["cquery", "info", "cquery"])
        self.assertEqual(
            bazel_fn.call_args_list[2].args,
            (
                "cquery",
                "--output=files",
                "config(@bazel_skylib//:x, target)",
                "--platforms=//bazel/platforms:linux_arm64",
            ),
        )
        self.assertEqual(out["//pkg:a"], [os.path.join("/execroot", "bazel-out/k8/bin/pkg/a")])
        self.assertEqual(
            out["@bazel_skylib//:x"], [os.path.join("/execroot", "bazel-out/k8/bin/external/bazel_skylib+/x")]
        )

    @patch("tasks.libs.build.bazel.bazel")
    def test_duplicate_configuration_falls_back_to_top_level_cquery(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_output_paths

        def _fake_bazel(*args, **_kwargs):
            if args[:2] == ("info", "execution_root"):
                return "/execroot\n"
            if args[0] == "cquery" and args[1].startswith("set("):
                return _cquery_json_rows(
                    ("@@//pkg:tool", ["bazel-out/k8-opt-exec/bin/pkg/tool"]),
                    ("@@//pkg:tool", ["bazel-out/linux_arm64/bin/pkg/tool"]),
                )
            if args[:3] == ("cquery", "--output=files", "config(//pkg:tool, target)"):
                return "bazel-out/linux_arm64/bin/pkg/tool\n"
            if args[:3] == ("cquery", "--output=files", "//pkg:tool"):
                # Plain cquery without config(..., target) returns both target and exec outputs.
                return "bazel-out/k8-opt-exec/bin/pkg/tool\nbazel-out/linux_arm64/bin/pkg/tool\n"
            raise AssertionError(f"Unexpected bazel call: {args!r}")

        bazel_fn.side_effect = _fake_bazel
        out = bazel_output_paths(["//pkg:tool"], args=["--platforms=//bazel/platforms:linux_arm64"])
        self.assertEqual([c.args[0] for c in bazel_fn.call_args_list], ["cquery", "info", "cquery"])
        self.assertEqual(
            bazel_fn.call_args_list[2].args,
            ("cquery", "--output=files", "config(//pkg:tool, target)", "--platforms=//bazel/platforms:linux_arm64"),
        )
        self.assertEqual(out["//pkg:tool"], [os.path.join("/execroot", "bazel-out/linux_arm64/bin/pkg/tool")])

    @patch("tasks.libs.build.bazel.bazel")
    def test_zero_outputs_raises_system_exit(self, bazel_fn):
        from tasks.libs.build.bazel import build_binaries_with_bazel

        bazel_fn.side_effect = ["", _cquery_json_rows(("@@//pkg:empty", [])), "/execroot\n"]
        with self.assertRaises(SystemExit) as cm:
            build_binaries_with_bazel({"//pkg:empty": "/dest/empty"})
        self.assertIn(
            "Expected exactly one output file for Bazel target '//pkg:empty', got: []", str(cm.exception.code)
        )

    @patch("tasks.libs.build.bazel.bazel")
    def test_multiple_outputs_raises_system_exit(self, bazel_fn):
        from tasks.libs.build.bazel import build_binaries_with_bazel

        bazel_fn.side_effect = [
            "",
            _cquery_json_rows(("@@//pkg:multi", ["bazel-out/k8/bin/a", "bazel-out/k8/bin/b"])),
            "/execroot\n",
        ]
        with self.assertRaises(SystemExit) as cm:
            build_binaries_with_bazel({"//pkg:multi": "/dest/multi"})
        self.assertIn("Expected exactly one output file for Bazel target '//pkg:multi'", str(cm.exception.code))

    @patch("tasks.libs.build.bazel.bazel")
    def test_empty_is_noop(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_output_paths, build_binaries_with_bazel

        build_binaries_with_bazel({})
        self.assertEqual(bazel_output_paths([]), {})
        bazel_fn.assert_not_called()


if __name__ == "__main__":
    unittest.main()
