"""Tests for the secret backend selection in fetch_secret.sh."""

import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path


class FetchSecretTests(unittest.TestCase):
    def test_backend_selection(self):
        cases = [
            ("Linux", None, "[\"docker-in-docker:amd64\"]", False),
            ("Linux", "false", "[]", False),
            ("Linux", "true", "[]", True),
            ("Darwin", "false", "[]", True),
        ]
        for os_name, opt_in, tags, use_identity in cases:
            for field in ("field", ""):
                with self.subTest(os_name=os_name, opt_in=opt_in, field=field), tempfile.TemporaryDirectory() as tmp:
                    root = Path(tmp)
                    script_dir = root / "scripts"
                    script_dir.mkdir()
                    shutil.copy(Path(__file__).resolve().parents[1] / "fetch_secret.sh", script_dir)
                    bin_dir = root / "bin"
                    bin_dir.mkdir()
                    commands = {
                        "uname": 'echo "$MOCK_UNAME"',
                        "vault": 'echo "vault $*" >> "$CALL_LOG"; echo vault-result',
                        "aws": 'echo "aws $*" >> "$CALL_LOG"; echo aws-result',
                        "ci-identities-gitlab-job-client": 'echo "identity $*" >> "$CALL_LOG"',
                    }
                    for name, command in commands.items():
                        path = bin_dir / name
                        path.write_text(f"#!/bin/sh\n{command}\n")
                        path.chmod(0o755)
                    helper = script_dir / "read_ci_secret.sh"
                    helper.write_text('#!/bin/sh\necho "identity-secret $*" >> "$CALL_LOG"\necho identity-result\n')
                    helper.chmod(0o755)
                    env = os.environ | {
                        "PATH": f"{bin_dir}:/usr/bin:/bin",
                        "MOCK_UNAME": os_name,
                        "CI_RUNNER_TAGS": tags,
                        "POD_NAMESPACE": "gitlab-runner",
                        "AWS_SHARED_CREDENTIALS_FILE": str(root / "aws-credentials"),
                        "CALL_LOG": str(root / "calls"),
                    }
                    env.pop("FETCH_SECRET_USE_CI_IDENTITIES", None)
                    if opt_in is not None:
                        env["FETCH_SECRET_USE_CI_IDENTITIES"] = opt_in
                    result = subprocess.run(
                        ["bash", str(script_dir / "fetch_secret.sh"), "secret", field],
                        cwd=root,
                        env=env,
                        capture_output=True,
                        text=True,
                        check=True,
                    )
                    calls = (root / "calls").read_text().splitlines()
                    if field and use_identity:
                        self.assertEqual(result.stdout.strip(), "identity-result")
                        self.assertEqual(calls, ["identity-secret secret field"])
                    elif field:
                        self.assertEqual(result.stdout.strip(), "vault-result")
                        self.assertEqual(
                            calls, ["vault kv get -format=table -field=field kv/k8s/gitlab-runner/datadog-agent/secret"]
                        )
                    else:
                        self.assertEqual(result.stdout.strip(), "aws-result")
                        if use_identity:
                            self.assertEqual(calls.pop(0), "identity assume-role")
                        self.assertEqual(len(calls), 1)
                        self.assertTrue(calls[0].startswith("aws ssm get-parameter "))


if __name__ == "__main__":
    unittest.main()
