import os
import shlex
import shutil
import stat
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).parent.parent.parent
SELECT_SH = REPO_ROOT / "bazel" / "tools" / "adms-select.sh"
ADMS_HOST = "depot-read-api-bzl.us1.ddbuild.io"
BASH = shutil.which("bash") or "/bin/bash"
_COREUTILS = ("id", "mkdir", "chmod", "stat", "date", "cat", "grep")


class TestAdmsSelect(unittest.TestCase):
    """Exercise bazel/tools/adms-select.sh with a stubbed curl.

    The script is sourced in a subshell with a fully isolated PATH, and
    _adms_repo_root is overridden so rc-file lookup stays in the sandbox.
    """

    def _run(
        self,
        policy=None,
        args="",
        *,
        curl=0,
        curl_script=None,
        probe_seed=None,
        probe_age=0,
        user_bazelrc=None,
        home_bazelrc=None,
    ):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            bin_dir = tmp / "bin"
            bin_dir.mkdir()
            for name in _COREUTILS:
                real = shutil.which(name)
                if real:
                    (bin_dir / name).symlink_to(real)
            curl_stub = bin_dir / "curl"
            curl_stub.write_text(curl_script or f"#!/bin/sh\nexit {curl}\n")
            curl_stub.chmod(curl_stub.stat().st_mode | stat.S_IEXEC)

            tmpdir = tmp / "tmp"
            tmpdir.mkdir()
            if probe_seed is not None:
                probe = tmpdir / f"datadog-agent-{os.getuid()}" / f"adms-probe-{ADMS_HOST}"
                probe.parent.mkdir(parents=True)
                probe.write_text(probe_seed)
                mtime = time.time() - probe_age
                os.utime(probe, (mtime, mtime))
            if user_bazelrc is not None:
                (tmp / "user.bazelrc").write_text(user_bazelrc)
            if home_bazelrc is not None:
                (tmp / ".bazelrc").write_text(home_bazelrc)

            env = {"PATH": str(bin_dir), "HOME": str(tmp), "TMPDIR": str(tmpdir)}
            if policy is not None:
                env["DD_BAZEL_ADMS"] = policy

            script = f'set -euo pipefail; . "{SELECT_SH}"; _adms_repo_root={shlex.quote(str(tmp))}; _adms_config {args}'
            res = subprocess.run([BASH, "-c", script], capture_output=True, text=True, env=env, check=False)
            self.assertNotIn("unbound variable", res.stderr)
            return res.stdout.strip()

    def test_off_never_enables(self):
        self.assertEqual(self._run(policy="off", curl=0), "")

    def test_on_always_enables(self):
        self.assertEqual(self._run(policy="on", curl=7), "--config=adms")

    def test_auto_reachable(self):
        self.assertEqual(self._run(policy="auto", curl=0), "--config=adms")

    def test_auto_unreachable(self):
        self.assertEqual(self._run(policy="auto", curl=7), "")

    def test_auto_http_error_is_unreachable(self):
        # curl exits 22 under --fail when the mirror answers with an HTTP error.
        script = '#!/bin/sh\ncase " $* " in *" --fail "*) exit 22 ;; esac\nexit 0\n'
        self.assertEqual(self._run(policy="auto", curl_script=script), "")

    def test_auto_probes_a_served_path(self):
        url = f"https://{ADMS_HOST}/bcr.bazel.build/bazel_registry.json"
        script = f'#!/bin/sh\ncase " $* " in *" {url} "*) exit 0 ;; esac\nexit 7\n'
        self.assertEqual(self._run(policy="auto", curl_script=script), "--config=adms")

    def test_default_policy_is_auto(self):
        self.assertEqual(self._run(curl=0), "--config=adms")

    def test_unknown_policy_prints_nothing(self):
        self.assertEqual(self._run(policy="bogus", curl=0), "")

    def test_explicit_config_adms_wins(self):
        self.assertEqual(self._run(policy="on", args="--config=adms"), "")

    def test_explicit_downloader_config_wins(self):
        self.assertEqual(self._run(policy="on", args="--downloader_config="), "")

    def test_user_bazelrc_optout_wins(self):
        self.assertEqual(self._run(policy="on", user_bazelrc="common --downloader_config=\n"), "")

    def test_home_bazelrc_optout_wins(self):
        self.assertEqual(self._run(policy="on", home_bazelrc="common --downloader_config=\n"), "")

    def test_commented_optout_ignored(self):
        self.assertEqual(self._run(policy="on", user_bazelrc="# common --downloader_config=\n"), "--config=adms")

    def test_optout_after_other_flags_wins(self):
        self.assertEqual(self._run(policy="on", user_bazelrc="build --jobs=8 --downloader_config=my.cfg\n"), "")

    def test_named_config_optout_ignored(self):
        # Only applies when --config=upstream is selected.
        self.assertEqual(self._run(policy="on", user_bazelrc="common:upstream --downloader_config=\n"), "--config=adms")

    def test_inline_comment_mention_ignored(self):
        self.assertEqual(
            self._run(policy="on", user_bazelrc="build --jobs=8 # not --downloader_config\n"), "--config=adms"
        )

    def test_similar_flag_ignored(self):
        self.assertEqual(self._run(policy="on", user_bazelrc="common --downloader_config_foo=1\n"), "--config=adms")

    def test_fresh_positive_probe_reused(self):
        self.assertEqual(self._run(policy="auto", curl=7, probe_seed="ok", probe_age=10), "--config=adms")

    def test_stale_positive_probe_retried(self):
        self.assertEqual(self._run(policy="auto", curl=7, probe_seed="ok", probe_age=120), "")

    def test_fresh_negative_probe_reused(self):
        self.assertEqual(self._run(policy="auto", curl=0, probe_seed="no", probe_age=300), "")

    def test_stale_negative_probe_retried(self):
        self.assertEqual(self._run(policy="auto", curl=0, probe_seed="no", probe_age=700), "--config=adms")


if __name__ == "__main__":
    unittest.main()
