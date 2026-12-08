import json
import os
import shlex
import shutil
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).parent.parent.parent
SELECT_SH = REPO_ROOT / "bazel" / "tools" / "remote-cache-select.sh"
TOOLS_BAZEL = REPO_ROOT / "tools" / "bazel"
GRPC_SERVICE_CONFIG = REPO_ROOT / "bazel" / "configs" / "remote_grpc_service_config.json"
BASH = shutil.which("bash") or "/bin/bash"
_COREUTILS = ("id", "mkdir", "chmod", "stat", "date", "cat", "grep")


def _make_stub(directory: Path, name: str, exit_code: int) -> None:
    """Create an executable stub command that exits with exit_code."""
    path = directory / name
    path.write_text(f"#!/bin/sh\nexit {exit_code}\n")
    path.chmod(path.stat().st_mode | stat.S_IEXEC | stat.S_IXGRP | stat.S_IXOTH)


def _link_coreutils(bin_dir: Path, skip: tuple[str, ...] = ()) -> None:
    """Symlink the coreutils the script needs into bin_dir (except `skip`)."""
    for name in _COREUTILS:
        if name in skip:
            continue
        real = shutil.which(name)
        if real:
            (bin_dir / name).symlink_to(real)


class TestRemoteCacheSelect(unittest.TestCase):
    """Exercise bazel/tools/remote-cache-select.sh with stubbed curl/vault.

    We source the script in a subshell and print _remote_cache_config's output,
    controlling reachability (stub curl) and token source (stub vault) via a
    fully isolated PATH. After sourcing we override _in_container and _repo_root
    so container detection and rc-file lookup are deterministic on any host.
    """

    def _probe_path(self, tmpdir: Path) -> Path:
        return tmpdir / f"datadog-agent-{os.getuid()}" / "remote-cache-probe"

    def _run(
        self,
        policy=None,
        args="",
        *,
        curl=0,
        vault=True,
        vault_session=False,
        probe_seed=None,
        extra_env=None,
        container=False,
        user_bazelrc=None,
        home_bazelrc=None,
    ):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            bin_dir = tmp / "bin"
            bin_dir.mkdir()
            _link_coreutils(bin_dir)
            _make_stub(bin_dir, "curl", curl)
            if vault:
                # Other Vault commands, including `token lookup`, succeed. Only the
                # Buildbarn read reflects whether that path is allowed.
                buildbarn_rc = 0 if vault_session else 2
                (bin_dir / "vault").write_text(
                    "#!/bin/sh\n"
                    'case " $* " in\n'
                    f'  *" identity/oidc/token/buildbarn "*) exit {buildbarn_rc} ;;\n'
                    "esac\n"
                    "exit 0\n"
                )
                (bin_dir / "vault").chmod(0o755)

            tmpdir = tmp / "tmp"
            tmpdir.mkdir()
            if probe_seed is not None:
                probe = self._probe_path(tmpdir)
                probe.parent.mkdir(parents=True)
                probe.write_text(probe_seed)
            if user_bazelrc is not None:
                (tmp / "user.bazelrc").write_text(user_bazelrc)
            if home_bazelrc is not None:
                (tmp / ".bazelrc").write_text(home_bazelrc)

            # PATH holds only our stubs + symlinked coreutils, so `command -v
            # vault` reflects the test intent rather than the host toolchain.
            # HOME==_repo_root==tmp so both rc-file lookups stay in the sandbox.
            env = {
                "PATH": str(bin_dir),
                "HOME": str(tmp),
                "TMPDIR": str(tmpdir),  # isolate the probe cache
            }
            if policy is not None:
                env["DD_BAZEL_REMOTE_CACHE"] = policy
            if extra_env:
                env.update(extra_env)

            override = f"_in_container() {{ return {0 if container else 1}; }}; _repo_root={shlex.quote(str(tmp))}"
            script = f'. "{SELECT_SH}"; {override}; _remote_cache_config {args}'
            res = subprocess.run(
                [BASH, "-c", script],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            return res.stdout.strip()

    def test_off_never_enables(self):
        self.assertEqual(self._run(policy="off", curl=0), "")

    def test_on_always_enables(self):
        # Even with curl failing, `on` forces the config.
        self.assertEqual(self._run(policy="on", curl=7), "--config=cache")

    def test_auto_reachable_with_vault(self):
        self.assertEqual(self._run(policy="auto", curl=0, vault=True), "--config=cache")

    def test_auto_unreachable(self):
        self.assertEqual(self._run(policy="auto", curl=7, vault=True), "")

    def test_auto_no_token_source(self):
        # No vault CLI and no token: ineligible before probing.
        self.assertEqual(self._run(policy="auto", curl=0, vault=False), "")

    def test_auto_env_token_without_vault(self):
        # An injected BUILDBARN_ID_TOKEN makes the build eligible without vault.
        self.assertEqual(
            self._run(policy="auto", curl=0, vault=False, extra_env={"BUILDBARN_ID_TOKEN": "deadbeef"}),
            "--config=cache",
        )

    def test_default_policy_is_auto(self):
        self.assertEqual(self._run(policy=None, curl=0, vault=True), "--config=cache")

    def test_container_without_buildbarn_access_skips(self):
        # A logged-in Vault token that cannot read identity/oidc/token/buildbarn
        # must not enable the cache: the credential helper would then try an
        # interactive login, which a container may not be able to finish.
        self.assertEqual(self._run(policy="auto", curl=0, vault=True, container=True), "")

    def test_container_with_vault_session_enables(self):
        # e.g. a Datadog workspace after `ddtool auth login`.
        self.assertEqual(
            self._run(policy="auto", curl=0, vault=True, vault_session=True, container=True),
            "--config=cache",
        )

    def test_container_with_vault_session_unreachable(self):
        self.assertEqual(self._run(policy="auto", curl=7, vault=True, vault_session=True, container=True), "")

    def test_container_with_token_enables(self):
        self.assertEqual(
            self._run(
                policy="auto",
                curl=0,
                vault=False,
                container=True,
                extra_env={"BUILDBARN_ID_TOKEN": "deadbeef"},
            ),
            "--config=cache",
        )

    def test_user_bazelrc_optout_wins(self):
        # An rc opt-out must suppress injection (cmdline --config=cache would
        # otherwise beat the rc-level --config=no-remote-cache).
        self.assertEqual(
            self._run(policy="auto", curl=0, vault=True, user_bazelrc="common --config=no-remote-cache\n"),
            "",
        )

    def test_home_bazelrc_optout_wins(self):
        self.assertEqual(
            self._run(policy="auto", curl=0, vault=True, home_bazelrc="common --config=no-remote-cache\n"),
            "",
        )

    def test_commented_optout_ignored(self):
        # A commented-out opt-out must not disable the cache.
        self.assertEqual(
            self._run(policy="auto", curl=0, vault=True, user_bazelrc="# common --config=no-remote-cache\n"),
            "--config=cache",
        )

    def test_explicit_config_cache_wins(self):
        self.assertEqual(self._run(policy="on", args="--config=cache:frontend"), "")

    def test_explicit_no_remote_cache_wins(self):
        self.assertEqual(self._run(policy="on", args="--config=no-remote-cache"), "")

    def test_unknown_policy_prints_nothing(self):
        self.assertEqual(self._run(policy="bogus", curl=0), "")

    def test_positive_probe_is_sticky(self):
        # A cached "ok" wins even when the current probe would fail.
        self.assertEqual(
            self._run(policy="auto", curl=7, vault=True, probe_seed="ok"),
            "--config=cache",
        )

    def test_fresh_negative_probe_not_retried(self):
        # A cached "no" younger than 60s suppresses the cache even if curl now
        # succeeds.
        self.assertEqual(
            self._run(policy="auto", curl=0, vault=True, probe_seed="no"),
            "",
        )

    def test_busybox_stat_with_cached_probe(self):
        # Regression: BusyBox `stat -f %m` prints human output ("File: ...") to
        # stdout and exits 0. Feeding that into arithmetic under `set -u` used to
        # abort the wrapper. A cached "no" forces the mtime code path.
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            bin_dir = tmp / "bin"
            bin_dir.mkdir()
            _link_coreutils(bin_dir, skip=("stat",))
            _make_stub(bin_dir, "curl", 0)
            _make_stub(bin_dir, "vault", 0)
            (bin_dir / "stat").write_text(
                '#!/bin/sh\nif [ "$1" = "-c" ]; then echo 1700000000; exit 0; fi\necho "  File: \\"x\\""; exit 0\n'
            )
            (bin_dir / "stat").chmod(0o755)

            tmpdir = tmp / "tmp"
            probe = self._probe_path(tmpdir)
            probe.parent.mkdir(parents=True)
            probe.write_text("no")

            env = {
                "PATH": str(bin_dir),
                "HOME": str(tmp),
                "TMPDIR": str(tmpdir),
                "DD_BAZEL_REMOTE_CACHE": "auto",
            }
            override = f"_in_container() {{ return 1; }}; _repo_root={shlex.quote(str(tmp))}"
            res = subprocess.run(
                [BASH, "-c", f'set -euo pipefail; . "{SELECT_SH}"; {override}; _remote_cache_config'],
                capture_output=True,
                text=True,
                env=env,
                check=False,
            )
            self.assertNotIn("unbound variable", res.stderr)


class TestRemoteGrpcServiceConfig(unittest.TestCase):
    """Verify remote_grpc_service_config.json schema and generated rc file in tools/bazel."""

    def _setup_workspace(self, root: Path):
        (root / "tools").mkdir(parents=True)
        wrapper = root / "tools" / "bazel"
        wrapper.symlink_to(TOOLS_BAZEL)
        fake_bazel = root / "fake-bazel"
        fake_bazel.write_text('#!/bin/sh\nprintf "%s\\n" "$@"\n')
        fake_bazel.chmod(0o755)
        return wrapper, fake_bazel

    def _run_wrapper(self, wrapper: Path, fake_bazel: Path, argv, *, cwd: Path, home: Path):
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "HOME": str(home),
            "BAZEL_REAL": str(fake_bazel),
            "BAZELISK_SKIP_WRAPPER": "true",
            "DD_BAZEL_REMOTE_CACHE": "off",
        }
        res = subprocess.run(
            [str(wrapper), *argv],
            cwd=str(cwd),
            capture_output=True,
            text=True,
            env=env,
            check=False,
        )
        self.assertEqual(res.returncode, 0, msg=res.stderr)
        return res.stdout.splitlines()

    def test_service_config_json_schema_and_deadlines(self):
        data = json.loads(GRPC_SERVICE_CONFIG.read_text())
        self.assertEqual(set(data.keys()), {"methodConfig"})
        deadlines = {}
        for entry in data["methodConfig"]:
            self.assertEqual(set(entry.keys()), {"name", "timeout"})
            for name in entry["name"]:
                self.assertTrue(set(name.keys()).issubset({"service", "method"}))
                key = (name["service"], name.get("method"))
                self.assertNotIn(key, deadlines)
                deadlines[key] = entry["timeout"]

        self.assertEqual(deadlines[("build.bazel.remote.execution.v2.ActionCache", "GetActionResult")], "10s")
        self.assertEqual(deadlines[("build.bazel.remote.execution.v2.ActionCache", "UpdateActionResult")], "10s")
        self.assertEqual(
            deadlines[("build.bazel.remote.execution.v2.ContentAddressableStorage", "FindMissingBlobs")], "10s"
        )
        self.assertEqual(deadlines[("google.bytestream.ByteStream", "Write")], "180s")
        for service in (
            "build.bazel.remote.execution.v2.ActionCache",
            "build.bazel.remote.execution.v2.Capabilities",
            "build.bazel.remote.execution.v2.ContentAddressableStorage",
            "google.bytestream.ByteStream",
            "build.bazel.remote.asset.v1.Fetch",
        ):
            self.assertEqual(deadlines[(service, None)], "30s")

    def test_wrapper_materializes_rc_from_root_and_subdir_without_cli_pollution(self):
        with tempfile.TemporaryDirectory() as tmp:
            ws = Path(tmp).resolve()
            subdir = ws / "pkg" / "util"
            subdir.mkdir(parents=True)
            wrapper, fake_bazel = self._setup_workspace(ws)
            expected_cfg = ws / "bazel" / "configs" / "remote_grpc_service_config.json"
            expected_rc = ws / ".bazel-remote-grpc-service-config.rc"
            expected_line = f'common --remote_grpc_service_config="{expected_cfg}"\n'

            for cwd, argv in (
                (ws, ["build", "//:t"]),
                (subdir, ["--bazelrc", "/dev/null", "build", "//pkg/util:all"]),
            ):
                args = self._run_wrapper(wrapper, fake_bazel, argv, cwd=cwd, home=ws)
                # Wrapper must not inject --remote_grpc_service_config into CLI args.
                self.assertEqual(args, argv)
                self.assertEqual(expected_rc.read_text(), expected_line)

    def test_wrapper_rc_is_idempotent_and_rewrites_when_stale(self):
        with tempfile.TemporaryDirectory() as tmp:
            ws = Path(tmp).resolve()
            wrapper, fake_bazel = self._setup_workspace(ws)
            rc = ws / ".bazel-remote-grpc-service-config.rc"
            expected_cfg = ws / "bazel" / "configs" / "remote_grpc_service_config.json"
            expected_line = f'common --remote_grpc_service_config="{expected_cfg}"\n'

            self._run_wrapper(wrapper, fake_bazel, ["build", "//:t"], cwd=ws, home=ws)
            st1 = rc.stat()

            # Steady-state invocation performs no rewrite.
            self._run_wrapper(wrapper, fake_bazel, ["build", "//:t"], cwd=ws, home=ws)
            st2 = rc.stat()
            self.assertEqual((st1.st_ino, st1.st_mtime_ns), (st2.st_ino, st2.st_mtime_ns))

            # Stale path (e.g. after moving a worktree) is atomically replaced.
            rc.write_text('common --remote_grpc_service_config="/old/path.json"\n')
            self._run_wrapper(wrapper, fake_bazel, ["build", "//:t"], cwd=ws, home=ws)
            self.assertEqual(rc.read_text(), expected_line)
            self.assertEqual(list(ws.glob(".bazel-remote-grpc-service-config.rc.*")), [])

    def test_wrapper_handles_spaces_in_path_and_readonly_checkout(self):
        with tempfile.TemporaryDirectory() as tmp:
            ws = Path(tmp).resolve() / "my agent checkout"
            wrapper, fake_bazel = self._setup_workspace(ws)
            rc = ws / ".bazel-remote-grpc-service-config.rc"
            expected_cfg = ws / "bazel" / "configs" / "remote_grpc_service_config.json"

            self._run_wrapper(wrapper, fake_bazel, ["build", "//:t"], cwd=ws, home=ws)
            self.assertEqual(rc.read_text(), f'common --remote_grpc_service_config="{expected_cfg}"\n')

            # Read-only workspace without rc file must not abort or pollute CLI args.
            rc.unlink()
            ws.chmod(0o555)
            try:
                args = self._run_wrapper(wrapper, fake_bazel, ["build", "//:t"], cwd=ws, home=ws)
                self.assertEqual(args, ["build", "//:t"])
                self.assertFalse(rc.exists())
            finally:
                ws.chmod(0o755)

            # Read-only workspace with a stale rc file falls back to CLI override so
            # Bazel does not fail loading the stale path from try-import.
            rc.write_text('common --remote_grpc_service_config="/host/old/path.json"\n')
            rc.chmod(0o444)
            ws.chmod(0o555)
            try:
                args = self._run_wrapper(wrapper, fake_bazel, ["build", "//:t"], cwd=ws, home=ws)
                self.assertEqual(args, ["build", f"--remote_grpc_service_config={expected_cfg}", "//:t"])
            finally:
                ws.chmod(0o755)
                rc.chmod(0o644)


if __name__ == "__main__":
    unittest.main()
