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
BAZEL_WRAPPER = REPO_ROOT / "tools" / "bazel"
BUILDBARN_HOST = "buildbarn-frontend-datadog-agent-cdc.us1.ddbuild.io"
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
        return tmpdir / f"datadog-agent-{os.getuid()}" / f"remote-cache-probe-{BUILDBARN_HOST}"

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


class TestBazelWrapperCICache(unittest.TestCase):
    """Exercise CI cache config routing in tools/bazel with stubbed BAZEL_REAL and uname."""

    def _run_wrapper(self, *, uname_os: str, k8s_host: str | None) -> list[str]:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            xdg = tmp_path / "xdg"
            xdg.mkdir()
            bin_dir = tmp_path / "bin"
            bin_dir.mkdir()

            uname_stub = bin_dir / "uname"
            uname_stub.write_text(f"#!/bin/sh\necho {uname_os}\n")
            uname_stub.chmod(0o755)

            bazel_stub = tmp_path / "bazel-real"
            bazel_stub.write_text("#!/bin/sh\nprintf '%s\\n' \"$@\"\n")
            bazel_stub.chmod(0o755)

            env = {
                "PATH": f"{bin_dir}:{os.environ.get('PATH', '/usr/bin:/bin')}",
                "BAZEL_REAL": str(bazel_stub),
                "BAZELISK_SKIP_WRAPPER": "true",
                "XDG_CACHE_HOME": str(xdg),
                "CI": "1",
                "BUILDBARN_ID_TOKEN": "dummy-token",
            }
            if k8s_host is not None:
                env["KUBERNETES_SERVICE_HOST"] = k8s_host

            res = subprocess.run(
                [str(BAZEL_WRAPPER), "build", "//:all"],
                capture_output=True,
                text=True,
                env=env,
                check=True,
            )
            return res.stdout.strip().splitlines()

    def test_linux_k8s_ci_uses_fabric(self):
        args = self._run_wrapper(uname_os="Linux", k8s_host="10.0.0.1")
        self.assertIn("--config=ci", args)
        self.assertIn("--config=cache:fabric", args)
        self.assertNotIn("--config=cache:frontend", args)

    def test_linux_non_k8s_ci_uses_frontend(self):
        args = self._run_wrapper(uname_os="Linux", k8s_host=None)
        self.assertIn("--config=ci", args)
        self.assertIn("--config=cache:frontend", args)
        self.assertNotIn("--config=cache:fabric", args)

    def test_macos_ci_with_k8s_host_uses_frontend(self):
        args = self._run_wrapper(uname_os="Darwin", k8s_host="10.0.0.1")
        self.assertIn("--config=ci", args)
        self.assertIn("--config=cache:frontend", args)
        self.assertNotIn("--config=cache:fabric", args)

    def test_macos_ci_without_k8s_host_uses_frontend(self):
        args = self._run_wrapper(uname_os="Darwin", k8s_host=None)
        self.assertIn("--config=ci", args)
        self.assertIn("--config=cache:frontend", args)
        self.assertNotIn("--config=cache:fabric", args)


if __name__ == "__main__":
    unittest.main()
