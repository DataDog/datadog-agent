import json
import os
import shlex
import subprocess
import tempfile
import unittest
from pathlib import Path
from typing import TYPE_CHECKING, cast
from unittest.mock import MagicMock, patch

import invoke.exceptions as ie
from invoke import Context

from tasks import kmt
from tasks.kernel_matrix_testing import compiler, infra, platforms, tool, vmconfig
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
        env = {k: v for k, v in os.environ.items() if k not in ("DD_BAZEL_REMOTE_CACHE", "DD_BAZEL_ADMS")}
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

    def test_adms_policy_is_forwarded_to_builds(self):
        os.environ["DD_BAZEL_ADMS"] = "off"
        self.cc.exec("bazel build //...", user="dev", buildbarn_token=True)
        self.assertIn("-e DD_BAZEL_ADMS ", self.ctx.run.call_args.args[0])
        self.cc.exec("true", user="dev")
        self.assertNotIn("DD_BAZEL_ADMS", self.ctx.run.call_args.args[0])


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


class TestBuildTestExtraEnv(unittest.TestCase):
    @patch("tasks.kmt.get_common_ancestor", return_value="deadbeef1234567890")
    def test_security_agent_adds_git_ancestor(self, mock_ancestor):
        ctx = MagicMock()
        self.assertEqual(
            kmt._build_test_extra_env(ctx, "security-agent", None),
            "DD_CWS_GIT_ANCESTOR_ON_MAIN=deadbeef1234567890",
        )
        mock_ancestor.assert_called_once_with(ctx, "HEAD")

    @patch("tasks.kmt.get_common_ancestor", return_value="deadbeef1234567890")
    def test_security_agent_preserves_user_extra_env_override(self, _mock_ancestor):
        ctx = MagicMock()
        self.assertEqual(
            kmt._build_test_extra_env(ctx, "security-agent", "FOO=1 DD_CWS_GIT_ANCESTOR_ON_MAIN=custom"),
            "DD_CWS_GIT_ANCESTOR_ON_MAIN=deadbeef1234567890 FOO=1 DD_CWS_GIT_ANCESTOR_ON_MAIN=custom",
        )

    @patch("tasks.kmt.get_common_ancestor")
    def test_system_probe_skips_git_ancestor(self, mock_ancestor):
        ctx = MagicMock()
        self.assertEqual(kmt._build_test_extra_env(ctx, "system-probe", None), "")
        self.assertEqual(kmt._build_test_extra_env(ctx, "system-probe", "FOO=1"), "FOO=1")
        mock_ancestor.assert_not_called()


class TestLibvirtDomainRunCmdQuoting(unittest.TestCase):
    def _run_ssh_command(self, user: str, remote_cmd: str, arch: str = "local") -> list[str]:
        ctx = MagicMock()
        ctx.run.return_value = MagicMock(ok=True)
        instance = infra.HostInstance("127.0.0.1", arch, "/tmp/host_key")
        domain = infra.LibvirtDomain("10.0.0.2", "vm-1", "ubuntu", [], "/tmp/key", arch, instance, user=user)

        domain.run_cmd(ctx, remote_cmd)
        ssh_cmd = ctx.run.call_args.args[0]

        # Parse the local ssh command with a real POSIX shell and capture the remote command arg.
        local_argv = shlex.split(ssh_cmd)
        remote_shell_cmd = local_argv[-1]
        if user != "root":
            sudo_argv = shlex.split(remote_shell_cmd)
            self.assertEqual(sudo_argv[:3], ["sudo", "bash", "-c"])
            remote_shell_cmd = sudo_argv[3]

        # Execute the remote command string under bash with a stub that prints argv as JSON.
        script = "set -- " + remote_shell_cmd + '; python3 -c "import json, sys; print(json.dumps(sys.argv[1:]))" "$@"'
        out = subprocess.check_output(["/bin/bash", "-c", script], text=True)
        return json.loads(out)

    @patch("tasks.libs.common.utils.is_windows", return_value=False)
    def test_extra_env_with_spaces_survives_ssh_as_single_arg(self, _is_windows):
        extra_env = "DD_CWS_GIT_ANCESTOR_ON_MAIN=deadbeef FOO=1"
        init_cmd = infra.join_command(
            ["/opt/micro-vm-init.sh", "-extra-env", extra_env, "-test-tools", "/opt/testing-tools"]
        )

        for user, arch in (("root", "local"), ("ubuntu", "local"), ("root", "x86_64")):
            with self.subTest(user=user, arch=arch):
                argv = self._run_ssh_command(user, init_cmd, arch=arch)
                self.assertEqual(
                    argv,
                    ["/opt/micro-vm-init.sh", "-extra-env", extra_env, "-test-tools", "/opt/testing-tools"],
                )

    @patch("tasks.libs.common.utils.is_windows", return_value=False)
    def test_braces_in_remote_cmd_survive_format_substitution(self, _is_windows):
        remote_cmd = infra.join_command(["echo", "{literal}"])
        argv = self._run_ssh_command("root", remote_cmd)
        self.assertEqual(argv, ["echo", "{literal}"])


class TestLocalBazelPrepare(unittest.TestCase):
    def test_prepare_fail_fast_unsupported_host(self):
        ctx = Context()
        arm64, amd64 = Arch.from_str("arm64"), Arch.from_str("x86_64")
        for host_os in ("Darwin", "Linux"):
            with (
                patch.object(kmt.platform, "system", return_value=host_os),
                patch.object(kmt.Arch, "local", return_value=arm64),
                patch.object(kmt, "get_target_domains") as mock_domains,
                patch.object(kmt, "get_compiler") as mock_compiler,
                patch.object(kmt, "bazel") as mock_bazel,
                self.assertRaises(ie.Exit) as cm,
            ):
                kmt.prepare(ctx, "system-probe", stack="st", arch=amd64, ci=False, compile_only=False)
            msg = str(cm.exception)
            self.assertIn("requires a matching x86_64 host", msg)
            self.assertNotIn("Linux x86_64 host", msg)
            mock_domains.assert_not_called()
            mock_compiler.assert_not_called()
            mock_bazel.assert_not_called()

    def test_prepare_local_vs_ci_dispatch(self):
        ctx = MagicMock()
        amd64, arm64 = Arch.from_str("x86_64"), Arch.from_str("arm64")
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            destdir = f"--destdir={tmp_path / 'kmt-deps/st/x86_64'}"
            with (
                patch.object(kmt.KMTPaths, "repo_root", new_callable=lambda: property(lambda _self: tmp_path)),
                patch.object(kmt, "bazel") as mock_bazel,
                patch.object(kmt, "get_compiler") as mock_get_compiler,
                patch.object(kmt, "kmt_sysprobe_prepare") as mock_ci_sysprobe,
                patch.object(kmt.platform, "system", return_value="Linux"),
                patch.object(kmt.Arch, "local", return_value=amd64),
            ):
                kmt._prepare(ctx, "st", "system-probe", amd64, packages="./pkg/ebpf", ci=False, compile_only=True)
                mock_bazel.assert_called_once_with(
                    "run", "--//bazel/kmt:packages=./pkg/ebpf", "//bazel/kmt:install_sysprobe_x86_64", "--", destdir
                )
                mock_get_compiler.assert_not_called()

                mock_bazel.reset_mock()
                kmt._prepare(ctx, "st", "security-agent", amd64, packages="./pkg/ebpf", ci=False, compile_only=True)
                mock_bazel.assert_called_once_with("run", "//bazel/kmt:install_secagent_x86_64", "--", destdir)
                mock_get_compiler.assert_not_called()

                mock_bazel.reset_mock()
                kmt._prepare(ctx, "ci", "system-probe", amd64, packages=None, ci=True, compile_only=True)
                mock_ci_sysprobe.assert_called_once_with(ctx, amd64, ci=True)
                mock_bazel.assert_not_called()
                mock_get_compiler.assert_not_called()

            container_destdir = f"{kmt.CONTAINER_AGENT_PATH}/kmt-deps/st/arm64"
            with (
                patch.object(kmt.KMTPaths, "repo_root", new_callable=lambda: property(lambda _self: tmp_path)),
                patch.object(kmt, "bazel") as mock_bazel,
                patch.object(kmt, "get_compiler") as mock_get_compiler,
                patch.object(kmt.platform, "system", return_value="Darwin"),
                patch.object(kmt.Arch, "local", return_value=arm64),
            ):
                kmt._prepare(ctx, "st", "system-probe", arm64, packages="./pkg/ebpf", ci=False, compile_only=True)
                mock_get_compiler.assert_called_once_with(ctx)
                mock_get_compiler.return_value.exec.assert_called_once_with(
                    f"bazel run --//bazel/kmt:packages=./pkg/ebpf //bazel/kmt:install_sysprobe_arm64 -- --destdir={container_destdir}",
                    run_dir=kmt.CONTAINER_AGENT_PATH,
                    buildbarn_token=True,
                )
                mock_bazel.assert_not_called()

                mock_get_compiler.reset_mock()
                kmt._prepare(ctx, "st", "security-agent", arm64, packages="./pkg/ebpf", ci=False, compile_only=True)
                mock_get_compiler.return_value.exec.assert_called_once_with(
                    f"bazel run //bazel/kmt:install_secagent_arm64 -- --destdir={container_destdir}",
                    run_dir=kmt.CONTAINER_AGENT_PATH,
                    buildbarn_token=True,
                )
                mock_bazel.assert_not_called()

    def test_test_preflights_all_archs_before_prepare(self):
        ctx = Context()
        amd64, arm64 = Arch.from_str("x86_64"), Arch.from_str("arm64")
        domains = [MagicMock(arch="x86_64"), MagicMock(arch="arm64")]
        for host_os, host_arch, foreign_arch in (("Linux", amd64, arm64), ("Darwin", arm64, amd64)):
            for used_archs in ([host_arch, foreign_arch], [foreign_arch, host_arch]):
                with (
                    patch.object(kmt.platform, "system", return_value=host_os),
                    patch.object(kmt.Arch, "local", return_value=host_arch),
                    patch.object(kmt, "get_kmt_or_alien_stack", return_value="st"),
                    patch.object(kmt, "get_target_domains", return_value=domains),
                    patch.object(kmt, "get_archs_in_domains", return_value=used_archs),
                    patch.object(kmt, "_prepare") as mock_prepare,
                    self.assertRaises(ie.Exit) as cm,
                ):
                    kmt.test(ctx, component="system-probe", stack="st")
                self.assertIn(f"requires a matching {foreign_arch.kmt_arch} host", str(cm.exception))
                mock_prepare.assert_not_called()
