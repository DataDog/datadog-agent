import os
import subprocess
import sys
import tempfile
import tomllib
import unittest
import venv
from pathlib import Path
from unittest.mock import MagicMock, patch

from invoke import Exit, Result, UnexpectedExit

from tasks import auth as auth_tasks
from tasks.libs.ciproviders import github_api, gitlab_api
from tasks.libs.common import auth
from tasks.libs.releasing import version


@patch.dict(os.environ, {"DD_BITS_CODE": "1", "GITHUB_TOKEN": "unused", "GITLAB_TOKEN": "unused"})
class TestBitsCode(unittest.TestCase):
    def test_workstation_helpers_do_not_start_credential_processes(self):
        ctx = MagicMock()
        for helper, args in (
            (auth.datadog_infra_token, ("sdm",)),
            (auth.get_aws_vault_env, ("account",)),
            (github_api.generate_local_github_token, ()),
            (gitlab_api.get_gitlab_oauth_token, ()),
            (gitlab_api.get_gitlab_token, ()),
        ):
            with self.subTest(helper=helper.__name__), self.assertRaisesRegex(Exit, "Bits Code"):
                helper(ctx, *args)
        with self.assertRaisesRegex(Exit, "Bits Code"), auth.dd_auth_api_app_keys(ctx, "datadoghq.com"):
            self.fail("dd-auth should not run")
        ctx.run.assert_not_called()

    @patch.object(auth_tasks, "is_enabled", return_value=False)
    @patch("builtins.print")
    def test_gitlab_task_rejects_token_before_feature_flag(self, output, is_enabled):
        with self.assertRaisesRegex(Exit, "Bits Code"):
            auth_tasks.gitlab.body(MagicMock())
        is_enabled.assert_not_called()
        output.assert_not_called()

    @patch.dict(os.environ, {"DD_BITS_CODE": "0"})
    @patch.object(auth_tasks, "is_enabled", return_value=False)
    @patch("builtins.print")
    def test_gitlab_task_preserves_local_token(self, output, is_enabled):
        auth_tasks.gitlab.body(MagicMock())
        is_enabled.assert_called_once()
        output.assert_called_once_with("unused")

    @patch.object(gitlab_api, "is_enabled")
    @patch.object(gitlab_api.gitlab, "Gitlab")
    def test_gitlab_fails_before_feature_flags_and_client_creation(self, client, is_enabled):
        with self.assertRaisesRegex(Exit, "Bits Code"):
            gitlab_api.get_gitlab_api(token="unused")
        client.assert_not_called()
        is_enabled.assert_not_called()

    @patch.object(github_api, "generate_local_github_token")
    @patch.object(github_api, "Github")
    def test_only_explicit_public_reads_use_anonymous_github(self, github, generate):
        with self.assertRaisesRegex(Exit, "Bits Code"):
            github_api.GithubAPI()
        github.assert_not_called()
        api = github_api.GithubAPI(public_repo=True)
        self.assertIsNone(github.call_args.kwargs["auth"])
        generate.assert_not_called()
        with self.assertRaisesRegex(Exit, "Bits Code"):
            api.graphql("query")

    @patch.object(version, "GithubAPI")
    def test_missing_tag_bypasses_cache_and_release_fallback(self, github):
        ctx = MagicMock()
        ctx.run.side_effect = UnexpectedExit(Result(exited=128))
        with (
            tempfile.TemporaryDirectory() as tmp,
            patch.object(version, "AGENT_VERSION_CACHE_NAME", Path(tmp) / "agent-version.cache"),
            patch.dict(os.environ, {"CI_PIPELINE_ID": "42", "BUCKET_BRANCH": ""}),
        ):
            version.AGENT_VERSION_CACHE_NAME.write_text(
                '{"7":["7.1.0","",0,"old",null],"nightly":false,"dev":false}', encoding="utf-8"
            )
            for lookup in (version.get_version, version.get_version_numeric_only, version.query_version_cached):
                with self.subTest(lookup=lookup.__name__), self.assertRaisesRegex(Exit, "host"):
                    lookup(ctx, major_version="7")
        self.assertTrue(all(call.args[0].startswith("git describe") for call in ctx.run.call_args_list))
        self.assertEqual(ctx.run.call_count, 3)
        github.assert_not_called()

    def test_reachable_tag(self):
        ctx = MagicMock()
        ctx.run.return_value.stdout = "7.76.1-5-g012abcd"
        self.assertEqual(version.get_version_numeric_only(ctx), "7.76.1")

    @patch.dict(os.environ, {"DD_BITS_CODE": "0"})
    def test_disabled_marker_preserves_local_auth(self):
        ctx = MagicMock()
        ctx.run.return_value.stdout = "gh_local"
        self.assertEqual(github_api.generate_local_github_token(ctx), "gh_local")
        ctx.run.assert_called_once_with("ddtool auth github token", hide=True)


@unittest.skipUnless(sys.platform == "linux", "The Bits Code host runs Linux")
class TestSandboxSetup(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.repo = self.root / "agent"
        self.config = self.root / "state/config.toml"
        self.trust = self.config.parent / "trust"
        self.calls = self.root / "calls"
        self.env = {
            "HOME": tmp.name,
            "PATH": f"{self.root}:/usr/bin:/bin",
            "DDA_CONFIG": str(self.config),
            "DDA_INTERACTIVE": "0",
            "DDA_TELEMETRY_ENABLED": "0",
            "DOCKER_HOST": "unix:///missing",
        }

        # Exercise the actual setup and startup scripts without a registry or engine.
        for name, body in {
            "docker": 'if [[ $1 == image ]]; then echo v1.2.3; fi',
            "uv": 'if [[ $2 == dir ]]; then echo "$HOME/tools"; fi',
            "dda": 'test -f "$HOME/retry"',
            "cmp": 'test "$(cat "$2")" = current',
        }.items():
            stub = self.root / name
            stub.write_text(f'#!/bin/bash\necho "{name} $*" >> "$HOME/calls"\n{body}\n')
            stub.chmod(0o755)

        tool = self.root / "tools/dda"
        venv.create(tool, with_pip=False)
        (tool / "bin/dda").symlink_to(self.root / "dda")
        site = Path(
            self.execute(
                tool / "bin/python", "-c", "import sysconfig; print(sysconfig.get_path('purelib'))"
            ).stdout.strip()
        )
        (site / "dda/config").mkdir(parents=True)
        (site / "dda/env/dev/types").mkdir(parents=True)
        self.metadata = site / "dda-1.2.3.dist-info/METADATA"
        self.metadata.parent.mkdir()
        self.metadata.write_text("Name: dda\nVersion: 1.2.3\n")
        self.constants = site / "dda/config/constants.py"
        self.constants.write_text("class AppEnvVars: TELEMETRY_ENABLED = 'DDA_TELEMETRY_ENABLED'\n")
        self.model = site / "dda/env/dev/types/linux_container.py"
        self.model.write_text("class LinuxContainerConfig: headless = False\n")

        remote = self.root / "origin"
        self.execute("git", "init", "-q", "-b", "main", remote)
        for name in ("release", "next"):
            self.execute(
                "git",
                "-c",
                "user.name=test",
                "-c",
                "user.email=test@example.org",
                "commit",
                "-qm",
                name,
                "--allow-empty",
                cwd=remote,
            )
            if name == "release":
                self.execute("git", "tag", "7.1.0", cwd=remote)
        self.execute("git", "clone", "--depth=1", remote.as_uri(), self.repo)
        (self.repo / ".gitlab-ci.yml").write_text("  CI_IMAGE_LINUX: v123-abc123\n")
        (self.repo / "tools").mkdir()
        self.scripts = self.repo / "tools/bits-code"
        self.scripts.symlink_to(Path(__file__).resolve().parents[2] / "tools/bits-code")
        self.helper = self.root / "prepare_trust.py"
        self.helper.write_text(
            "import sys\nfrom pathlib import Path\nassert sys.argv[2] == '--java'\n"
            "trust = Path(sys.argv[1])\ntrust.mkdir()\n"
            "(trust / 'sandbox-proxy-ca.crt').write_text('current')\n"
            "(trust / 'java-cacerts').write_text('store')\n"
        )

    def execute(self, *cmd, cwd=None, check=True):
        return subprocess.run(cmd, cwd=cwd or self.root, env=self.env, check=check, capture_output=True, text=True)

    def setup_repo(self):
        self.execute("bash", self.scripts / "setup.sh", cwd=self.repo)

    def launch(self, cwd=None):
        return self.execute("bash", self.scripts / "start.sh", self.helper, cwd=cwd or self.repo, check=False)

    def dda_calls(self):
        return [line for line in self.calls.read_text().splitlines() if line.startswith("dda ")]

    def test_setup_from_shallow_checkout(self):
        self.setup_repo()
        self.assertEqual(self.execute("git", "describe", "--tags", "--abbrev=0", cwd=self.repo).stdout.strip(), "7.1.0")
        settings = tomllib.loads(self.config.read_text())
        self.assertEqual(settings["update"]["mode"], "off")
        linux = settings["envs"]["linux-container"]
        self.assertTrue(linux["headless"])
        self.assertEqual(linux["repos"], ["agent"])
        self.assertTrue(linux["image"].endswith(":bits-code-v123-abc123"))
        self.assertEqual(linux["extra_mount_specs"], [f"type=bind,src={self.trust},dst=/run/codegen-trust,readonly"])
        self.assertIn("dda==1.2.3", self.calls.read_text())
        self.assertFalse(self.dda_calls())

    def test_reject_incompatible_tool_before_invoking_dda(self):
        for path, incompatible in (
            (self.constants, "class AppEnvVars: pass\n"),
            (self.model, "class LinuxContainerConfig: pass\n"),
            (self.metadata, "Name: dda\nVersion: 1.2.2\n"),
        ):
            original = path.read_text()
            path.write_text(incompatible)
            with self.subTest(path=path), self.assertRaises(subprocess.CalledProcessError):
                self.setup_repo()
            path.write_text(original)
            self.assertFalse(self.dda_calls())
            self.assertFalse(self.config.exists())

    def test_check_setup_before_preparing_trust(self):
        self.setup_repo()
        contents = self.config.read_text()
        self.config.unlink()
        self.assertNotEqual(self.launch().returncode, 0)
        self.assertFalse(self.config.exists())
        self.config.write_text(contents.replace("headless = true", "headless = false"))
        self.assertNotEqual(self.launch().returncode, 0)
        self.config.write_text(contents)
        for key in ("DDA_TELEMETRY_ENABLED", "DDA_INTERACTIVE"):
            with self.subTest(key=key), patch.dict(self.env, {key: "1"}):
                self.assertNotEqual(self.launch().returncode, 0)
        (self.root / "tools/dda/bin/dda").unlink()
        self.assertNotEqual(self.launch().returncode, 0)
        self.assertFalse(self.dda_calls())
        self.assertFalse(self.trust.exists())

    def test_retry_after_trust_preparation(self):
        self.setup_repo()
        self.assertNotEqual(self.launch(self.root).returncode, 0)
        self.assertFalse(self.trust.exists())
        self.assertNotEqual(self.launch().returncode, 0)
        (self.root / "retry").touch()
        retry = self.launch()
        self.assertEqual(retry.returncode, 0, retry.stderr)
        proxy = self.trust / "sandbox-proxy-ca.crt"
        proxy.write_text("stale")
        self.assertNotEqual(self.launch().returncode, 0)
        self.assertEqual(proxy.read_text(), "stale")
        self.assertEqual(self.dda_calls(), ["dda env dev start --headless"] * 2)
