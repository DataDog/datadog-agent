import io
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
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


def _write_bep_from_bazel_args(events: list[dict]):
    """Return a side_effect for tasks.libs.build.bazel.bazel that writes events to its BEP file."""

    def _side_effect(*args, **_kwargs):
        bep_path: Path | None = None
        i = 0
        while i < len(args):
            arg = args[i]
            if arg == "--":
                break
            if arg.startswith("--build_event_json_file="):
                value = arg.split("=", 1)[1]
                bep_path = Path(value) if value else None
            elif arg == "--build_event_json_file" and i + 1 < len(args):
                value = args[i + 1]
                bep_path = Path(value) if value else None
                i += 1
            i += 1
        if bep_path is None:
            raise AssertionError(f"Expected --build_event_json_file in bazel args: {args!r}")
        bep_path.write_text("\n".join(json.dumps(e) for e in events) + "\n", encoding="utf-8")
        return ""

    return _side_effect


class TestBuildBinariesWithBazel(unittest.TestCase):
    @patch("tasks.libs.build.bazel._install_bazel_binary")
    @patch("tasks.libs.build.bazel.bazel")
    def test_batches_build_and_resolves_in_single_bazel_call(self, bazel_fn, install):
        from tasks.libs.build.bazel import build_binaries_with_bazel

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot/_main"}},
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {
                    "files": [
                        {
                            "name": "pkg/a_/a",
                            "pathPrefix": ["bazel-out", "linux_arm64-fastbuild-ST-111", "bin"],
                            "uri": "file:///execroot/_main/bazel-out/linux_arm64-fastbuild-ST-111/bin/pkg/a_/a",
                        }
                    ]
                },
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:a"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
            {
                "id": {"namedSet": {"id": "1"}},
                "namedSetOfFiles": {
                    "files": [
                        {
                            "name": "pkg/b_/b",
                            "pathPrefix": ["bazel-out", "linux_arm64-fastbuild-ST-222", "bin"],
                            "uri": "file:///execroot/_main/bazel-out/linux_arm64-fastbuild-ST-222/bin/pkg/b_/b",
                        }
                    ]
                },
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:b"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "1"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        dests = {"//pkg:a": "/dest/a", "//pkg:b": "/dest/b"}
        build_binaries_with_bazel(dests, args=["--platforms=//bazel/platforms:linux_arm64"])

        # Single bazel build invocation — no per-target cquery or info calls.
        self.assertEqual(bazel_fn.call_count, 1)
        call_args = bazel_fn.call_args.args
        self.assertEqual(call_args[0], "build")
        self.assertEqual(call_args[1:-1], ("//pkg:a", "//pkg:b", "--platforms=//bazel/platforms:linux_arm64"))
        self.assertTrue(call_args[-1].startswith("--build_event_json_file="))
        self.assertEqual(bazel_fn.call_args.kwargs["fips_backend"], FipsBackend.none)
        # Temporary BEP file must be cleaned up.
        self.assertFalse(Path(call_args[-1].split("=", 1)[1]).exists())

        self.assertEqual(install.call_count, 2)
        install.assert_any_call(
            os.path.join("/execroot/_main", "bazel-out", "linux_arm64-fastbuild-ST-111", "bin", "pkg/a_/a"),
            "/dest/a",
            None,
        )
        install.assert_any_call(
            os.path.join("/execroot/_main", "bazel-out", "linux_arm64-fastbuild-ST-222", "bin", "pkg/b_/b"),
            "/dest/b",
            None,
        )

    @patch("tasks.libs.build.bazel.bazel")
    def test_label_normalization_shorthand_canonical_and_alias(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/foo/foo", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "//pkg/foo:foo"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
            {
                "id": {"namedSet": {"id": "1"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/bar/bar", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "@@//pkg/bar:bar"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "1"}]}]},
            },
            {
                "id": {"namedSet": {"id": "2"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/baz/real", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                # Alias target reports the requested alias label in targetCompleted.
                "id": {"targetCompleted": {"label": "//pkg/baz:my_alias"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "2"}]}]},
            },
            {
                "id": {"namedSet": {"id": "3"}},
                "namedSetOfFiles": {"files": [{"name": "ext/t", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "@@ext//p:t"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "3"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        out = bazel_build_outputs(["//pkg/foo", "@@//pkg/bar:bar", "@//pkg/baz:my_alias", "@ext//p:t"])
        self.assertEqual(bazel_fn.call_count, 1)
        self.assertEqual(out["//pkg/foo"], [os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/foo/foo")])
        self.assertEqual(out["@@//pkg/bar:bar"], [os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/bar/bar")])
        self.assertEqual(
            out["@//pkg/baz:my_alias"], [os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/baz/real")]
        )
        self.assertEqual(out["@ext//p:t"], [os.path.join("/execroot", "bazel-out", "k8", "bin", "ext/t")])

    @patch("tasks.libs.build.bazel.bazel")
    def test_remote_cache_bytestream_and_external_file_uri(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {
                    "files": [
                        {
                            "name": "pkg/cached/bin",
                            "pathPrefix": ["bazel-out", "k8-fastbuild", "bin"],
                            "uri": "bytestream://remote-cache/blobs/deadbeef/42",
                        }
                    ]
                },
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:cached"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
            {
                "id": {"namedSet": {"id": "1"}},
                "namedSetOfFiles": {"files": [{"name": "bin/clang", "uri": "file:///cache/external/llvm/bin/clang"}]},
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:ext_tool"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "1"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        out = bazel_build_outputs(["//pkg:cached", "//pkg:ext_tool"])
        self.assertEqual(
            out["//pkg:cached"], [os.path.join("/execroot", "bazel-out", "k8-fastbuild", "bin", "pkg/cached/bin")]
        )
        self.assertEqual(out["//pkg:ext_tool"], ["/cache/external/llvm/bin/clang"])

    @patch("tasks.libs.build.bazel.bazel")
    def test_nested_file_sets_multi_file_and_ignores_aspects(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs, build_binaries_with_bazel

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "child"}},
                "namedSetOfFiles": {
                    "files": [
                        {"name": "pkg/b.so", "pathPrefix": ["bazel-out", "k8", "bin"]},
                        {"name": "pkg/a.so", "pathPrefix": ["bazel-out", "k8", "bin"]},
                    ]
                },
            },
            {
                "id": {"namedSet": {"id": "root"}},
                "namedSetOfFiles": {
                    "files": [{"name": "pkg/a.so", "pathPrefix": ["bazel-out", "k8", "bin"]}],
                    "fileSets": [{"id": "child"}],
                },
            },
            {
                "id": {"namedSet": {"id": "aspect_set"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/aspect.out", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:group", "aspect": "//some:aspect.bzl%my_aspect"}},
                "completed": {
                    "success": True,
                    "outputGroup": [{"name": "default", "fileSets": [{"id": "aspect_set"}]}],
                },
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:group"}},
                "completed": {
                    "success": True,
                    "outputGroup": [
                        {"name": "default", "fileSets": [{"id": "root"}]},
                        {"name": "compilation_outputs", "fileSets": [{"id": "aspect_set"}]},
                    ],
                },
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        out = bazel_build_outputs(["//pkg:group"])
        self.assertEqual(
            out["//pkg:group"],
            [
                os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/a.so"),
                os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/b.so"),
            ],
        )

        # build_binaries_with_bazel requires exactly one output per target.
        with self.assertRaises(SystemExit) as cm:
            build_binaries_with_bazel({"//pkg:group": "/dest/group"})
        self.assertIn("Expected exactly one output file for Bazel target '//pkg:group'", str(cm.exception.code))

    @patch("tasks.libs.build.bazel.bazel")
    def test_missing_target_output_raises_system_exit(self, bazel_fn):
        from tasks.libs.build.bazel import build_binaries_with_bazel

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        with self.assertRaises(SystemExit) as cm:
            build_binaries_with_bazel({"//pkg:missing": "/dest/missing"})
        self.assertIn(
            "Expected exactly one output file for Bazel target '//pkg:missing', got: []", str(cm.exception.code)
        )

    @patch("tasks.libs.build.bazel.bazel")
    def test_respects_caller_bep_flag_and_preserves_file(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/a", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:a"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        with tempfile.TemporaryDirectory() as tmp:
            caller_bep = Path(tmp) / "caller-bep.json"
            out = bazel_build_outputs(["//pkg:a"], args=[f"--build_event_json_file={caller_bep}"])
            self.assertEqual(out["//pkg:a"], [os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/a")])
            self.assertTrue(caller_bep.exists())
            bep_flags = [a for a in bazel_fn.call_args.args if a.startswith("--build_event_json_file")]
            self.assertEqual(bep_flags, [f"--build_event_json_file={caller_bep}"])

    @patch("tasks.libs.build.bazel.bazel")
    def test_caller_bep_flag_last_wins_across_both_forms(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/a", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:a"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        with tempfile.TemporaryDirectory() as tmp:
            first = Path(tmp) / "first.json"
            second = Path(tmp) / "second.json"

            # --build_event_json_file=<first> followed by separate-arg --build_event_json_file <second>
            out = bazel_build_outputs(
                ["//pkg:a"], args=[f"--build_event_json_file={first}", "--build_event_json_file", str(second)]
            )
            self.assertEqual(out["//pkg:a"], [os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/a")])
            self.assertFalse(first.exists())
            self.assertTrue(second.exists())

            # separate-arg --build_event_json_file <second> followed by --build_event_json_file=<first>
            second.unlink()
            out = bazel_build_outputs(
                ["//pkg:a"], args=["--build_event_json_file", str(second), f"--build_event_json_file={first}"]
            )
            self.assertEqual(out["//pkg:a"], [os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/a")])
            self.assertTrue(first.exists())
            self.assertFalse(second.exists())

    @patch("tasks.libs.build.bazel.bazel")
    def test_empty_final_bep_flag_appends_temp_bep_after_args(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/a", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:a"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        with tempfile.TemporaryDirectory() as tmp:
            disabled = Path(tmp) / "disabled.json"
            for extra_args in [
                [f"--build_event_json_file={disabled}", "--build_event_json_file="],
                [f"--build_event_json_file={disabled}", "--build_event_json_file", ""],
                ["--build_event_json_file=", "--", "//pkg:extra"],
            ]:
                out = bazel_build_outputs(["//pkg:a"], args=extra_args)
                self.assertEqual(out["//pkg:a"], [os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/a")])
                self.assertFalse(disabled.exists())
                call_args = bazel_fn.call_args.args
                if "--" in call_args:
                    sep = call_args.index("--")
                    self.assertTrue(call_args[sep - 1].startswith("--build_event_json_file="))
                    self.assertNotEqual(call_args[sep - 1], "--build_event_json_file=")
                    self.assertFalse(Path(call_args[sep - 1].split("=", 1)[1]).exists())
                else:
                    self.assertTrue(call_args[-1].startswith("--build_event_json_file="))
                    self.assertNotEqual(call_args[-1], "--build_event_json_file=")
                    self.assertFalse(Path(call_args[-1].split("=", 1)[1]).exists())

    @patch("tasks.libs.build.bazel.bazel")
    def test_failed_target_completion_raises_system_exit(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        for completed in [{"success": False}, {}]:
            events = [
                {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
                {"id": {"targetCompleted": {"label": "//pkg:broken"}}, "completed": completed},
            ]
            bazel_fn.side_effect = _write_bep_from_bazel_args(events)
            with self.assertRaises(SystemExit) as cm:
                bazel_build_outputs(["//pkg:broken"])
            self.assertIn("//pkg:broken", str(cm.exception.code))

    @patch("tasks.libs.build.bazel.bazel")
    def test_incomplete_output_group_raises_system_exit(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/a", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:partial"}},
                "completed": {
                    "success": True,
                    "outputGroup": [{"name": "default", "incomplete": True, "fileSets": [{"id": "0"}]}],
                },
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        with self.assertRaises(SystemExit) as cm:
            bazel_build_outputs(["//pkg:partial"])
        self.assertIn("Incomplete default output group", str(cm.exception.code))

    @patch("tasks.libs.build.bazel.bazel")
    def test_unresolved_named_set_raises_system_exit(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        # Missing top-level fileSet ID
        events_top = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"targetCompleted": {"label": "//pkg:a"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "missing"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events_top)
        with self.assertRaises(SystemExit) as cm:
            bazel_build_outputs(["//pkg:a"])
        self.assertIn("Unresolved BEP namedSetOfFiles id 'missing'", str(cm.exception.code))

        # Missing nested child fileSet ID
        events_nested = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "root"}},
                "namedSetOfFiles": {
                    "files": [{"name": "pkg/a", "pathPrefix": ["bazel-out", "k8", "bin"]}],
                    "fileSets": [{"id": "missing_child"}],
                },
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:a"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "root"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events_nested)
        with self.assertRaises(SystemExit) as cm:
            bazel_build_outputs(["//pkg:a"])
        self.assertIn("Unresolved BEP namedSetOfFiles id 'missing_child'", str(cm.exception.code))

    @patch("tasks.libs.build.bazel.bazel")
    def test_aborted_named_set_raises_while_empty_named_set_is_accepted(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        aborted_events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {"id": {"namedSet": {"id": "0"}}, "aborted": {"reason": "INTERNAL"}},
            {
                "id": {"targetCompleted": {"label": "//pkg:a"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(aborted_events)
        with self.assertRaises(SystemExit) as cm:
            bazel_build_outputs(["//pkg:a"])
        self.assertIn("Unresolved BEP namedSetOfFiles id '0'", str(cm.exception.code))

        empty_events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {"id": {"namedSet": {"id": "0"}}, "namedSetOfFiles": {}},
            {
                "id": {"targetCompleted": {"label": "//pkg:empty"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(empty_events)
        self.assertEqual(bazel_build_outputs(["//pkg:empty"]), {"//pkg:empty": []})

    @patch("tasks.libs.build.bazel.bazel")
    def test_apparent_external_repo_falls_back_to_cquery(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/local", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:local"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
            {
                "id": {"namedSet": {"id": "1"}},
                "namedSetOfFiles": {
                    "files": [{"name": "external/example+/pkg/a", "pathPrefix": ["bazel-out", "k8", "bin"]}]
                },
            },
            {
                # Bzlmod emits the canonical repo name @@example+ while caller asked for apparent @example.
                "id": {"targetCompleted": {"label": "@@example+//pkg:a"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "1"}]}]},
            },
        ]
        write_bep = _write_bep_from_bazel_args(events)

        def _bazel_side_effect(*args, **kwargs):
            if args[0] == "build":
                return write_bep(*args, **kwargs)
            if args[0] == "cquery":
                self.assertEqual(
                    args, ("cquery", "--output=files", "@example//pkg:a", "--platforms=//bazel/platforms:linux_arm64")
                )
                return "bazel-out/k8/bin/external/example+/pkg/a\n"
            raise AssertionError(f"Unexpected bazel call: {args!r}")

        bazel_fn.side_effect = _bazel_side_effect

        with tempfile.TemporaryDirectory() as tmp:
            caller_bep = Path(tmp) / "caller.json"
            out = bazel_build_outputs(
                ["//pkg:local", "@example//pkg:a"],
                args=[f"--build_event_json_file={caller_bep}", "--platforms=//bazel/platforms:linux_arm64"],
            )
            # 1 build + 1 targeted cquery for the unresolved apparent external repo (no bazel info call).
            self.assertEqual(bazel_fn.call_count, 2)
            self.assertEqual(out["//pkg:local"], [os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/local")])
            self.assertEqual(
                out["@example//pkg:a"], [os.path.join("/execroot", "bazel-out/k8/bin/external/example+/pkg/a")]
            )

    @patch("tasks.libs.build.bazel.bazel")
    def test_inline_files_only_and_combined_with_file_sets(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {
                    "files": [
                        {"name": "pkg/shared", "pathPrefix": ["bazel-out", "k8", "bin"]},
                        {"name": "pkg/from_set", "pathPrefix": ["bazel-out", "k8", "bin"]},
                    ]
                },
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:inline_only"}},
                "completed": {
                    "success": True,
                    "outputGroup": [
                        {
                            "name": "default",
                            "inlineFiles": [{"name": "pkg/inlined", "pathPrefix": ["bazel-out", "k8", "bin"]}],
                        }
                    ],
                },
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:combined"}},
                "completed": {
                    "success": True,
                    "outputGroup": [
                        {
                            "name": "default",
                            "inlineFiles": [
                                {"name": "pkg/inline_first", "pathPrefix": ["bazel-out", "k8", "bin"]},
                                {"name": "pkg/shared", "pathPrefix": ["bazel-out", "k8", "bin"]},
                            ],
                            "fileSets": [{"id": "0"}],
                        }
                    ],
                },
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        out = bazel_build_outputs(["//pkg:inline_only", "//pkg:combined"])
        self.assertEqual(out["//pkg:inline_only"], [os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/inlined")])
        self.assertEqual(
            out["//pkg:combined"],
            [
                os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/inline_first"),
                os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/shared"),
                os.path.join("/execroot", "bazel-out", "k8", "bin", "pkg/from_set"),
            ],
        )

    @patch("tasks.libs.build.bazel.bazel")
    def test_fallback_execroot_called_once_when_workspace_event_missing(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs

        events = [
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/a", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:a"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
            {
                "id": {"namedSet": {"id": "1"}},
                "namedSetOfFiles": {"files": [{"name": "pkg/b", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "//pkg:b"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "1"}]}]},
            },
        ]
        write_bep = _write_bep_from_bazel_args(events)

        def _bazel_side_effect(*args, **kwargs):
            if args[0] == "build":
                return write_bep(*args, **kwargs)
            if args == ("info", "execution_root"):
                return "/fallback-execroot\n"
            raise AssertionError(f"Unexpected bazel call: {args!r}")

        bazel_fn.side_effect = _bazel_side_effect

        out = bazel_build_outputs(["//pkg:a", "//pkg:b"])
        self.assertEqual(bazel_fn.call_count, 2)
        self.assertEqual(out["//pkg:a"], [os.path.join("/fallback-execroot", "bazel-out", "k8", "bin", "pkg/a")])
        self.assertEqual(out["//pkg:b"], [os.path.join("/fallback-execroot", "bazel-out", "k8", "bin", "pkg/b")])

    @patch("tasks.libs.build.bazel._install_bazel_binary")
    @patch("tasks.libs.build.bazel.bazel")
    def test_build_binary_with_bazel_single_call(self, bazel_fn, install):
        from tasks.libs.build.bazel import build_binary_with_bazel

        events = [
            {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": "/execroot"}},
            {
                "id": {"namedSet": {"id": "0"}},
                "namedSetOfFiles": {"files": [{"name": "cmd/a/a", "pathPrefix": ["bazel-out", "k8", "bin"]}]},
            },
            {
                "id": {"targetCompleted": {"label": "//cmd/a:a"}},
                "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
            },
        ]
        bazel_fn.side_effect = _write_bep_from_bazel_args(events)

        build_binary_with_bazel("//cmd/a", bin_path="/dest/a")
        self.assertEqual(bazel_fn.call_count, 1)
        install.assert_called_once_with(os.path.join("/execroot", "bazel-out", "k8", "bin", "cmd/a/a"), "/dest/a", None)

    @patch("tasks.libs.build.bazel.bazel")
    def test_empty_is_noop(self, bazel_fn):
        from tasks.libs.build.bazel import bazel_build_outputs, build_binaries_with_bazel

        build_binaries_with_bazel({})
        self.assertEqual(bazel_build_outputs([]), {})
        bazel_fn.assert_not_called()


if __name__ == "__main__":
    unittest.main()
