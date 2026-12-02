import json
import os
import tempfile
import unittest
from pathlib import Path
from typing import TYPE_CHECKING, cast
from unittest.mock import MagicMock, patch

import invoke.exceptions as ie

from tasks.kernel_matrix_testing import compiler, platforms, tool, vmconfig
from tasks.kernel_matrix_testing.vars import KMT_SUPPORTED_ARCHS
from tasks.libs.types.arch import Arch

if TYPE_CHECKING:
    from tasks.kernel_matrix_testing.types import Component
    from tasks.libs.types.arch import KMTArchName


class TestVmconfig(unittest.TestCase):
    def test_all_list_possible__items_map_to_existing_platforms(self):
        possible = vmconfig.list_possible()
        plats = platforms.get_platforms()

        for name in possible:
            # Only test distros, not custom kernels
            if "distro" not in name:
                continue

            vmdef = vmconfig.normalize_vm_def(possible, name)
            _, version, arch = vmdef

            if arch == "local":
                arch = Arch.local().kmt_arch

            self.assertIn(arch, plats, f"{name} selects architecture {arch} which does not exist in the platform list")
            self.assertIn(
                version,
                plats[cast("KMTArchName", arch)],
                f"{name} maps to {version} which is not a valid version for architecture {arch}",
            )

    def test_normalize_vm_def__returns_expected_values(self):
        possible = vmconfig.list_possible()

        cases = [
            ("ubuntu22-arm64-distro", ("distro", "ubuntu_22.04", "arm64")),
            ("ubuntu22-x86_64-distro", ("distro", "ubuntu_22.04", "x86_64")),
            ("focal-arm64-distro", ("distro", "ubuntu_20.04", "arm64")),
            ("focal-x86_64-distro", ("distro", "ubuntu_20.04", "x86_64")),
            ("ubuntu_22-arm64-distro", ("distro", "ubuntu_22.04", "arm64")),
            ("ubuntu-22-x86_64-distro", ("distro", "ubuntu_22.04", "x86_64")),
        ]

        for input, expected in cases:
            self.assertEqual(vmconfig.normalize_vm_def(possible, input), expected)


class TestFilterByCIComponent(unittest.TestCase):
    """The generated vmconfig decides which microVMs get booted on the metal instances.

    Any (test set, architecture) pair that has no CI job would boot VMs nothing ever
    connects to, while still eating vCPU and memory on a heavily oversubscribed box.
    """

    components: "list[Component]" = ["security-agent", "system-probe"]

    def test_no_microvms_without_a_matching_ci_job(self):
        plats = platforms.get_platforms()

        for component in self.components:
            expected: dict[tuple[str, str], set[str]] = {}
            for job in platforms.get_ci_test_jobs(component):
                for test_set in job.test_set:
                    expected.setdefault((test_set, job.arch), set()).update(job.kernels)

            by_set = platforms.filter_by_ci_component(plats, component)
            for test_set, plat in by_set.items():
                for arch in KMT_SUPPORTED_ARCHS:
                    self.assertEqual(
                        set(plat[arch].keys()),
                        expected.get((test_set, arch), set()),
                        f"{component}: vmset {test_set} on {arch} does not match the kernels "
                        "of the CI jobs running that test set",
                    )

    def test_every_ci_job_gets_its_microvms(self):
        plats = platforms.get_platforms()

        for component in self.components:
            by_set = platforms.filter_by_ci_component(plats, component)
            for job in platforms.get_ci_test_jobs(component):
                for test_set in job.test_set:
                    self.assertIn(test_set, by_set, f"{component}: job {job.name} has no vmset")
                    self.assertTrue(
                        job.kernels.issubset(by_set[test_set][job.arch].keys()),
                        f"{component}: job {job.name} is missing microVMs for "
                        f"{job.kernels - set(by_set[test_set][job.arch].keys())}",
                    )


class TestKMTHelperTargets(unittest.TestCase):
    def test_linux_platforms(self):
        from tasks.system_probe import linux_platform_flags

        self.assertEqual(linux_platform_flags(Arch.from_str("x86_64")), ["--platforms=//bazel/platforms:linux_x86_64"])
        self.assertEqual(linux_platform_flags(Arch.from_str("arm64")), ["--platforms=//bazel/platforms:linux_arm64"])

    def test_helper_dests_are_unique_and_exist(self):
        from tasks.kmt import _KMT_PKG_HELPER_TARGETS, _KMT_TOOL_TARGETS, kmt_pkg_helper_dest

        pkg_dests = [kmt_pkg_helper_dest(t) for t in _KMT_PKG_HELPER_TARGETS]
        self.assertEqual(
            kmt_pkg_helper_dest("//pkg/gpu/probe/testdata:cudasample"), "pkg/gpu/probe/testdata/cudasample"
        )

        dests = list(_KMT_TOOL_TARGETS.values()) + pkg_dests
        self.assertEqual(len(dests), len(set(dests)))

        repo = Path(__file__).resolve().parents[2]
        for dest in pkg_dests:
            # dest is .../<pkg>/<binary>; the package dir must exist in the tree
            pkg_dir = repo / Path(dest).parent
            self.assertTrue(pkg_dir.is_dir(), pkg_dir)

        self.assertTrue((repo / "pkg/gpu/probe/testdata/cudasample.c").is_file())
        self.assertTrue((repo / "pkg/gpu/probe/testdata/BUILD.bazel").is_file())


class TestKMTGoTestTargetPick(unittest.TestCase):
    KMT_TAGS = {"bpf", "ec2", "netcgo", "npm", "nvml", "test", "zlib"}

    @staticmethod
    def _go_test(label: str, macro: str, *gotags: str):
        from tasks.kmt import KMTGoTest

        return KMTGoTest(label, macro, frozenset(gotags))

    def _pick(self, pkg, tests):
        from tasks.kmt import pick_kmt_go_test_target

        return pick_kmt_go_test_target(pkg, tests, self.KMT_TAGS)

    def test_prefers_variant_covering_most_kmt_tags(self):
        tests = [
            self._go_test("//pkg/gpu:gpu_test", "gpu_test", "test"),
            self._go_test("//pkg/gpu:gpu_test_bpf", "gpu_test", "bpf", "test"),
            self._go_test("//pkg/gpu:gpu_test_bpf_nvml", "gpu_test", "bpf", "nvml", "test"),
        ]
        self.assertEqual(self._pick("pkg/gpu", tests), "//pkg/gpu:gpu_test_bpf_nvml")

    def test_requires_bpf(self):
        tests = [
            self._go_test("//pkg/network/usm:usm_test_npm", "usm_test", "npm", "test"),
            self._go_test("//pkg/network/usm:usm_test_bpf", "usm_test", "bpf", "test"),
        ]
        self.assertEqual(self._pick("pkg/network/usm", tests), "//pkg/network/usm:usm_test_bpf")

    def test_default_variant_without_bpf_is_left_to_ninja(self):
        tests = [self._go_test("//pkg/foo:foo_test", "foo_test", "test")]
        self.assertIsNone(self._pick("pkg/foo", tests))

    def test_skips_variants_needing_tags_kmt_does_not_build(self):
        tests = [
            self._go_test("//pkg/foo:foo_test_bpf", "foo_test", "bpf", "test"),
            self._go_test("//pkg/foo:foo_test_bpf_docker", "foo_test", "bpf", "docker", "test"),
        ]
        self.assertEqual(self._pick("pkg/foo", tests), "//pkg/foo:foo_test_bpf")

    def test_ignores_split_go_test_rules(self):
        tests = [
            self._go_test("//pkg/dyninst/loader:relocations_test_bpf", "relocations_test", "bpf", "test"),
            self._go_test("//pkg/dyninst/loader:stats_test_bpf", "stats_test", "bpf", "test"),
        ]
        self.assertIsNone(self._pick("pkg/dyninst/loader", tests))

    def test_missing_package(self):
        tests = [self._go_test("//pkg/ebpf:ebpf_test_bpf", "ebpf_test", "bpf", "test")]
        self.assertIsNone(self._pick("pkg/network/usm", tests))


class TestCopyKMTTestdata(unittest.TestCase):
    def test_copies_testdata_of_each_package(self):
        from tasks.kmt import copy_kmt_testdata

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            src = root / "src"
            (src / "pkg/a/testdata").mkdir(parents=True)
            (src / "pkg/a/testdata/fixture.yml").write_text("a")
            (src / "pkg/b").mkdir(parents=True)
            dest = root / "dest"

            cwd = os.getcwd()
            os.chdir(src)
            try:
                copy_kmt_testdata(dest, [str(src / "pkg/a"), str(src / "pkg/b")])
            finally:
                os.chdir(cwd)

            self.assertEqual((dest / "pkg/a/testdata/fixture.yml").read_text(), "a")
            self.assertFalse((dest / "pkg/b").exists())


class TestStageKMTTestsuitesBatchedBazel(unittest.TestCase):
    def test_stages_multiple_testsuites_with_single_bazel_build(self):
        from tasks.kmt import KMTGoTest, stage_kmt_testsuites

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            src = root / "src"
            execroot = root / "execroot"
            for pkg, bin_rel in [
                ("pkg/a", "bazel-out/linux_arm64-fastbuild-ST-1/bin/pkg/a/a_test_bpf_/a_test_bpf"),
                ("pkg/b", "bazel-out/linux_arm64-fastbuild-ST-2/bin/pkg/b/b_test_bpf_/b_test_bpf"),
            ]:
                (src / pkg).mkdir(parents=True)
                (src / pkg / "foo_test.go").write_text("package foo")
                out_file = execroot / bin_rel
                out_file.parent.mkdir(parents=True)
                out_file.write_text(f"binary:{pkg}")

            kmt_paths = MagicMock()
            kmt_paths.sysprobe_tests = root / "out"

            tests = [
                KMTGoTest("//pkg/a:a_test_bpf", "a_test", frozenset({"bpf", "test"})),
                KMTGoTest("//pkg/b:b_test_bpf", "b_test", frozenset({"bpf", "test"})),
            ]
            bep_events = [
                {"id": {"workspace": {}}, "workspaceInfo": {"localExecRoot": str(execroot)}},
                {
                    "id": {"namedSet": {"id": "0"}},
                    "namedSetOfFiles": {
                        "files": [
                            {
                                "name": "pkg/a/a_test_bpf_/a_test_bpf",
                                "pathPrefix": ["bazel-out", "linux_arm64-fastbuild-ST-1", "bin"],
                            }
                        ]
                    },
                },
                {
                    "id": {"targetCompleted": {"label": "//pkg/a:a_test_bpf"}},
                    "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "0"}]}]},
                },
                {
                    "id": {"namedSet": {"id": "1"}},
                    "namedSetOfFiles": {
                        "files": [
                            {
                                "name": "pkg/b/b_test_bpf_/b_test_bpf",
                                "pathPrefix": ["bazel-out", "linux_arm64-fastbuild-ST-2", "bin"],
                            }
                        ]
                    },
                },
                {
                    "id": {"targetCompleted": {"label": "//pkg/b:b_test_bpf"}},
                    "completed": {"success": True, "outputGroup": [{"name": "default", "fileSets": [{"id": "1"}]}]},
                },
            ]

            def fake_bazel(*args, **_kwargs):
                self.assertEqual(args[0], "build")
                bep_arg = next(a for a in args if a.startswith("--build_event_json_file="))
                Path(bep_arg.split("=", 1)[1]).write_text(
                    "\n".join(json.dumps(e) for e in bep_events) + "\n", encoding="utf-8"
                )
                return ""

            cwd = os.getcwd()
            os.chdir(src)
            try:
                with (
                    patch("tasks.kmt.query_kmt_go_tests", return_value=tests),
                    patch("tasks.libs.build.bazel.bazel", side_effect=fake_bazel) as bazel_mock,
                ):
                    missing = stage_kmt_testsuites(
                        kmt_paths,
                        Arch.from_str("arm64"),
                        [str(src / "pkg/a"), str(src / "pkg/b")],
                        ["bpf", "test"],
                    )
            finally:
                os.chdir(cwd)

            self.assertEqual(missing, [])
            # One batched bazel build call for both targets; zero cquery/info calls.
            self.assertEqual(bazel_mock.call_count, 1)
            self.assertEqual((kmt_paths.sysprobe_tests / "pkg/a/testsuite").read_text(), "binary:pkg/a")
            self.assertEqual((kmt_paths.sysprobe_tests / "pkg/b/testsuite").read_text(), "binary:pkg/b")


def _result(ok: bool, stdout: str = "", stderr: str = "") -> MagicMock:
    return MagicMock(ok=ok, stdout=stdout, stderr=stderr)


class TestGetBuildbarnToken(unittest.TestCase):
    def setUp(self):
        env = {k: v for k, v in os.environ.items() if k not in ("BUILDBARN_ID_TOKEN", "DD_BAZEL_REMOTE_CACHE")}
        self.enterContext(patch.dict(os.environ, env, clear=True))
        self.which = self.enterContext(patch.object(compiler.shutil, "which", return_value="/usr/bin/vault"))
        self.isatty = self.enterContext(patch.object(compiler.sys.stdin, "isatty", return_value=False))
        self.warn = self.enterContext(patch.object(compiler, "warn"))
        self.wants_cache = self.enterContext(patch.object(compiler, "_host_wants_remote_cache", return_value=True))
        self.ctx = MagicMock()

    def test_env_token_is_used_without_vault(self):
        os.environ["BUILDBARN_ID_TOKEN"] = "from-env"
        self.assertEqual(compiler.get_buildbarn_token(self.ctx), "from-env")
        self.ctx.run.assert_not_called()

    def test_env_token_is_dropped_when_host_opts_out(self):
        os.environ["BUILDBARN_ID_TOKEN"] = "from-env"
        self.wants_cache.return_value = False
        self.assertIsNone(compiler.get_buildbarn_token(self.ctx))

    def test_remote_cache_opt_out_skips_minting(self):
        os.environ["DD_BAZEL_REMOTE_CACHE"] = "off"
        os.environ["BUILDBARN_ID_TOKEN"] = "from-env"
        self.assertIsNone(compiler.get_buildbarn_token(self.ctx))
        self.ctx.run.assert_not_called()

    def test_ineligible_host_skips_vault(self):
        self.wants_cache.return_value = False
        self.assertIsNone(compiler.get_buildbarn_token(self.ctx))
        self.ctx.run.assert_not_called()
        self.warn.assert_not_called()

    def test_vault_read(self):
        self.ctx.run.return_value = _result(True, "minted\n")
        self.assertEqual(compiler.get_buildbarn_token(self.ctx), "minted")
        self.assertEqual(self.ctx.run.call_count, 1)

    def test_missing_vault_cli(self):
        self.which.return_value = None
        self.assertIsNone(compiler.get_buildbarn_token(self.ctx))
        self.ctx.run.assert_not_called()

    def test_read_failure_without_tty_does_not_login(self):
        self.ctx.run.return_value = _result(False, stderr="Code: 403. Errors:\n\t* invalid token\n")
        self.assertIsNone(compiler.get_buildbarn_token(self.ctx))
        self.assertEqual(self.ctx.run.call_count, 1)
        self.assertIn("(* invalid token)", self.warn.call_args.args[0])

    def test_read_failure_with_tty_logs_in_on_host(self):
        self.isatty.return_value = True
        self.ctx.run.side_effect = [_result(False), _result(True), _result(True, "minted")]
        self.assertEqual(compiler.get_buildbarn_token(self.ctx), "minted")
        self.assertIn("vault login", self.ctx.run.call_args_list[1].args[0])

    def test_vault_addr_is_quoted(self):
        os.environ["VAULT_ADDR"] = "https://proxy/vault?a=1&b=$HOME"
        self.isatty.return_value = True
        self.ctx.run.side_effect = [_result(False), _result(True), _result(True, "minted")]
        compiler.get_buildbarn_token(self.ctx)
        for call in self.ctx.run.call_args_list:
            self.assertIn("'-address=https://proxy/vault?a=1&b=$HOME'", call.args[0])


class TestHostWantsRemoteCache(unittest.TestCase):
    def test_true_when_selector_emits_config_cache(self):
        ctx = MagicMock()
        ctx.run.return_value = _result(True, "--config=cache\n")
        self.assertTrue(compiler._host_wants_remote_cache(ctx))
        cmd, kwargs = ctx.run.call_args.args[0], ctx.run.call_args.kwargs
        self.assertIn("remote-cache-select.sh", cmd)
        self.assertIn("_remote_cache_config", cmd)
        self.assertEqual(kwargs["env"]["BUILDBARN_ID_TOKEN"], "probe")

    def test_false_when_selector_emits_nothing(self):
        ctx = MagicMock()
        ctx.run.return_value = _result(True, "")
        self.assertFalse(compiler._host_wants_remote_cache(ctx))


class TestCompilerExecBuildbarnToken(unittest.TestCase):
    def setUp(self):
        env = {k: v for k, v in os.environ.items() if k != "DD_BAZEL_REMOTE_CACHE"}
        self.enterContext(patch.dict(os.environ, env, clear=True))
        self.ctx = MagicMock()
        self.cc = compiler.CompilerImage(self.ctx, Arch.local())
        self.enterContext(patch.object(compiler.CompilerImage, "ensure_running"))
        self.enterContext(patch.object(compiler.CompilerImage, "ensure_in_git_repo"))
        self.get_token = self.enterContext(patch.object(compiler, "get_buildbarn_token", return_value="secret"))

    def test_token_is_forwarded_by_name_only(self):
        self.cc.exec("bazel build //...", user="dev", buildbarn_token=True)
        cmd = self.ctx.run.call_args.args[0]
        self.assertIn("-e BUILDBARN_ID_TOKEN ", cmd)
        self.assertNotIn("secret", cmd)
        self.assertEqual(self.ctx.run.call_args.kwargs["env"], {"BUILDBARN_ID_TOKEN": "secret"})

    def test_no_token_unless_requested(self):
        self.cc.exec("true", user="dev")
        self.get_token.assert_not_called()
        self.assertNotIn("BUILDBARN_ID_TOKEN", self.ctx.run.call_args.args[0])
        self.assertEqual(self.ctx.run.call_args.kwargs["env"], {})

    def test_unavailable_token_is_not_forwarded(self):
        self.get_token.return_value = None
        self.cc.exec("bazel build //...", user="dev", buildbarn_token=True)
        self.assertNotIn("BUILDBARN_ID_TOKEN", self.ctx.run.call_args.args[0])
        self.assertEqual(self.ctx.run.call_args.kwargs["env"], {})

    def test_cache_policy_is_forwarded_to_builds(self):
        os.environ["DD_BAZEL_REMOTE_CACHE"] = "off"
        self.get_token.return_value = None
        self.cc.exec("bazel build //...", user="dev", buildbarn_token=True)
        self.assertIn("-e DD_BAZEL_REMOTE_CACHE ", self.ctx.run.call_args.args[0])
        self.cc.exec("true", user="dev")
        self.assertNotIn("DD_BAZEL_REMOTE_CACHE", self.ctx.run.call_args.args[0])


class TestCompilerUser(unittest.TestCase):
    def setUp(self):
        self.ctx = MagicMock()
        self.cc = compiler.CompilerImage(self.ctx, Arch.local())

    def _security_options(self, options: str):
        self.ctx.run.side_effect = lambda cmd, **_: (
            _result(True, options) if cmd.startswith("docker info") else _result(True, "502\n")
        )

    def test_rootless_engine_builds_as_root(self):
        self._security_options('["name=seccomp,profile=default","name=rootless"]')
        self.assertTrue(self.cc.is_rootless)
        self.assertEqual((self.cc.compiler_uid, self.cc.compiler_gid), ("0", "0"))

    def test_rootful_engine_builds_as_host_user(self):
        self._security_options('["name=seccomp,profile=default"]')
        self.assertFalse(self.cc.is_rootless)
        self.assertEqual((self.cc.compiler_uid, self.cc.compiler_gid), ("502", "502"))

    def test_user_and_home_come_from_container_passwd(self):
        self.enterContext(patch.object(compiler.CompilerImage, "compiler_uid", "0"))
        exec_ = self.enterContext(
            patch.object(
                compiler.CompilerImage, "exec", return_value=_result(True, "root:x:0:0:root:/root:/bin/bash\n")
            )
        )
        self.assertEqual((self.cc.compiler_user, self.cc.compiler_home), ("root", "/root"))
        exec_.assert_called_once_with("getent passwd 0", user="root")


class TestCompilerGitMounts(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.main = self.tmp / "main"
        (self.main / ".git" / "objects" / "info").mkdir(parents=True)
        self.repo_root = self.main
        self.enterContext(patch.object(compiler, "get_repo_root", side_effect=lambda: self.repo_root))
        self.ctx = MagicMock()
        self.ctx.config.run = {"dry": False, "echo": False}
        self.cc = compiler.CompilerImage(self.ctx, Arch.local())

    def _worktree(self, gitdir: str | None = None) -> Path:
        git_dir = self.main / ".git" / "worktrees" / "wt"
        git_dir.mkdir(parents=True)
        (git_dir / "commondir").write_text("../..\n")
        wt = self.tmp / "wt"
        wt.mkdir()
        (wt / ".git").write_text(f"gitdir: {gitdir or git_dir}\n")
        self.repo_root = wt
        return git_dir

    def _docker_run_cmd(self) -> str:
        """Run start() up to `docker run`, which fails, and return that command."""
        self.enterContext(patch.object(compiler.CompilerImage, "is_loaded", False))
        self.enterContext(patch.object(compiler.CompilerImage, "expected_image_name", "img"))
        self.enterContext(patch.object(compiler.CompilerImage, "host_repository_cache", return_value=None))
        self.enterContext(patch.object(compiler.CompilerImage, "host_go_caches", return_value={}))
        self.ctx.run.side_effect = lambda cmd, **_: _result(not cmd.startswith("docker run"))
        with self.assertRaises(ValueError):
            self.cc.start()
        return next(c.args[0] for c in self.ctx.run.call_args_list if c.args[0].startswith("docker run"))

    def test_clone_mounts_only_repo_root(self):
        cmd = self._docker_run_cmd()
        self.assertIn(f"source={self.main},target={compiler.CONTAINER_AGENT_PATH}", cmd)
        self.assertEqual(cmd.count("--mount"), 1)

    def test_worktree_mounts_common_dir_at_same_path(self):
        self._worktree()
        common = self.main / ".git"
        cmd = self._docker_run_cmd()
        self.assertIn(f"source={self.repo_root},target={compiler.CONTAINER_AGENT_PATH}", cmd)
        self.assertIn(f"type=bind,source={common},target={common}", cmd)

    def test_worktree_with_relative_gitdir_is_refused(self):
        self._worktree(gitdir="../main/.git/worktrees/wt")
        with self.assertRaises(ie.Exit):
            self.cc.host_git_mounts()

    def test_missing_git_dir_is_refused(self):
        self.repo_root = self.tmp
        with self.assertRaises(ie.Exit):
            self.cc.host_git_mounts()

    def test_absolute_alternates_are_mounted(self):
        store = self.tmp / "store" / "objects"
        (self.main / ".git" / "objects" / "info" / "alternates").write_text(f"# comment\n{store}\n")
        self.assertEqual(self.cc.host_git_mounts(), [store])

    def test_relative_alternates_are_refused(self):
        (self.main / ".git" / "objects" / "info" / "alternates").write_text("../../store/objects\n")
        with self.assertRaises(ie.Exit):
            self.cc.host_git_mounts()

    def _inspect(self, mounts: list[dict]):
        self.enterContext(patch.object(compiler.CompilerImage, "is_loaded", True))
        self.ctx.run.return_value = _result(True, json.dumps(mounts))

    def test_container_from_same_worktree_is_reused(self):
        self._worktree()
        common = str(self.main / ".git")
        self._inspect(
            [
                {"Source": str(self.repo_root), "Destination": compiler.CONTAINER_AGENT_PATH},
                {"Source": common, "Destination": common},
            ]
        )
        self.cc.ensure_mounts_current_repo()

    def test_container_from_other_checkout_is_refused(self):
        self._worktree()
        self._inspect([{"Source": str(self.main), "Destination": compiler.CONTAINER_AGENT_PATH}])
        with self.assertRaises(ie.Exit):
            self.cc.ensure_mounts_current_repo()

    def test_chained_alternates_are_mounted_once(self):
        first = self.tmp / "first" / "objects"
        second = self.tmp / "second" / "objects"
        (first / "info").mkdir(parents=True)
        (second / "info").mkdir(parents=True)
        (self.main / ".git" / "objects" / "info" / "alternates").write_text(f"{first}\n")
        (first / "info" / "alternates").write_text(f"{second}\n")
        (second / "info" / "alternates").write_text(f"{first}\n")  # cycle back to the first store
        self.assertEqual(self.cc.host_git_mounts(), [first, second])

    def test_other_checkout_is_refused_before_image_refresh(self):
        self._worktree()
        self._inspect([{"Source": str(self.main), "Destination": compiler.CONTAINER_AGENT_PATH}])
        self.enterContext(patch.object(compiler.CompilerImage, "running_image_name", "old"))
        self.enterContext(patch.object(compiler.CompilerImage, "expected_image_name", "new"))
        start = self.enterContext(patch.object(compiler.CompilerImage, "start"))
        with self.assertRaises(ie.Exit):
            compiler.get_compiler(self.ctx)
        start.assert_not_called()


def _proc(code: int) -> MagicMock:
    return MagicMock(returncode=code)


@patch("tasks.kernel_matrix_testing.tool.is_root", return_value=False)
class TestEnsureSudoPrivileges(unittest.TestCase):
    def _ctx(self, groups: str) -> MagicMock:
        ctx = MagicMock()
        ctx.run.return_value = MagicMock(ok=True, stdout=groups)
        return ctx

    @patch("tasks.kernel_matrix_testing.tool.authenticate_sudo")
    @patch("tasks.kernel_matrix_testing.tool.os.path.exists", return_value=True)
    @patch("tasks.kernel_matrix_testing.tool.sys.platform", "darwin")
    def test_requests_privileges_before_authenticating(self, _exists, auth, _root):
        ctx = self._ctx("staff everyone")
        auth.side_effect = lambda: ctx.run.assert_called_with(f"'{tool.PRIVILEGES_CLI}' --add --reason 'test'")
        tool.ensure_sudo_privileges(ctx, "test")
        auth.assert_called_once()

    @patch("tasks.kernel_matrix_testing.tool.authenticate_sudo")
    @patch("tasks.kernel_matrix_testing.tool.os.path.exists", return_value=True)
    @patch("tasks.kernel_matrix_testing.tool.sys.platform", "darwin")
    def test_already_admin_still_authenticates(self, _exists, auth, _root):
        ctx = self._ctx("staff admin everyone")
        tool.ensure_sudo_privileges(ctx, "test")
        ctx.run.assert_called_once_with("id -Gn", hide=True, warn=True)
        auth.assert_called_once()

    @patch("tasks.kernel_matrix_testing.tool.authenticate_sudo")
    @patch("tasks.kernel_matrix_testing.tool.os.path.exists", return_value=False)
    @patch("tasks.kernel_matrix_testing.tool.sys.platform", "darwin")
    def test_without_privileges_app(self, _exists, auth, _root):
        ctx = self._ctx("staff")
        tool.ensure_sudo_privileges(ctx, "test")
        ctx.run.assert_not_called()
        auth.assert_called_once()

    @patch("tasks.kernel_matrix_testing.tool.authenticate_sudo")
    @patch("tasks.kernel_matrix_testing.tool.sys.platform", "linux")
    def test_linux(self, auth, _root):
        ctx = self._ctx("staff")
        tool.ensure_sudo_privileges(ctx, "test")
        ctx.run.assert_not_called()
        auth.assert_called_once()


@patch("tasks.kernel_matrix_testing.tool.subprocess.run")
class TestAuthenticateSudo(unittest.TestCase):
    @patch("tasks.kernel_matrix_testing.tool.is_root", return_value=True)
    def test_root(self, _root, run):
        tool.authenticate_sudo()
        run.assert_not_called()

    @patch("tasks.kernel_matrix_testing.tool.is_root", return_value=False)
    def test_cached(self, _root, run):
        run.return_value = _proc(0)
        tool.authenticate_sudo()
        run.assert_called_once()
        self.assertEqual(run.call_args.args[0], ["sudo", "-n", "true"])

    @patch("tasks.kernel_matrix_testing.tool.sys.stdin")
    @patch("tasks.kernel_matrix_testing.tool.is_root", return_value=False)
    def test_headless(self, _root, stdin, run):
        stdin.isatty.return_value = False
        run.return_value = _proc(1)
        tool.authenticate_sudo()
        run.assert_called_once()

    @patch("tasks.kernel_matrix_testing.tool.sys.stdin")
    @patch("tasks.kernel_matrix_testing.tool.is_root", return_value=False)
    def test_prompts_on_tty(self, _root, stdin, run):
        stdin.isatty.return_value = True
        run.side_effect = [_proc(1), _proc(0)]
        tool.authenticate_sudo()
        self.assertEqual(run.call_args.args[0], ["sudo", "-v"])

    @patch("tasks.kernel_matrix_testing.tool.sys.stdin")
    @patch("tasks.kernel_matrix_testing.tool.is_root", return_value=False)
    def test_failure_raises(self, _root, stdin, run):
        stdin.isatty.return_value = True
        run.side_effect = [_proc(1), _proc(1)]
        with self.assertRaises(ie.Exit):
            tool.authenticate_sudo()
