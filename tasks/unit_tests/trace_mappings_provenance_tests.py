import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT_PATH = REPO_ROOT / ".github" / "scripts" / "check-trace-mappings.sh"
MAPPING_RELPATH = "pkg/trace/semantics/mappings.json"

AWS_STUB = """#!/usr/bin/env bash
set -euo pipefail
echo "$@" >> "$FAKE_AWS_LOG"
if [[ "${FAKE_AWS_FAIL:-0}" == "1" ]]; then
  echo "An error occurred (AccessDenied) when calling the GetObject operation: Access Denied" >&2
  exit 254
fi
out="${!#}"
cp "$FAKE_AWS_OBJECT" "$out"
"""


@unittest.skipIf(sys.platform == "win32", "check-trace-mappings.sh requires a POSIX shell")
@unittest.skipIf(shutil.which("jq") is None, "jq is required")
class TestCheckTraceMappings(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.TemporaryDirectory()
        self.tmp = Path(self.tmpdir.name)
        self.repo = self.tmp / "repo"
        self.repo.mkdir()
        self._git("init", "-q")
        self._git("config", "user.email", "test@datadoghq.com")
        self._git("config", "user.name", "Test User")
        self._git("config", "commit.gpgsign", "false")

        self.bin_dir = self.tmp / "bin"
        self.bin_dir.mkdir()
        self.aws_stub = self.bin_dir / "aws"
        self.aws_stub.write_text(AWS_STUB, encoding="utf-8")
        self.aws_stub.chmod(0o755)
        self.aws_log = self.tmp / "aws.log"
        self.published = self.tmp / "published.json"

    def tearDown(self):
        self.tmpdir.cleanup()

    def _git(self, *args):
        return subprocess.run(
            ["git", *args],
            cwd=self.repo,
            check=True,
            capture_output=True,
            text=True,
        )

    def _commit_mapping(self, content: str, executable: bool = False) -> str:
        target = self.repo / MAPPING_RELPATH
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content, encoding="utf-8")
        if executable:
            target.chmod(target.stat().st_mode | stat.S_IXUSR)
        self._git("add", MAPPING_RELPATH)
        self._git("commit", "-q", "-m", "add mappings")
        return self._git("rev-parse", "HEAD").stdout.strip()

    def _run_checker(self, args, published_content: str = "", fail_aws: bool = False):
        self.published.write_text(published_content, encoding="utf-8")
        env = os.environ.copy()
        env["PATH"] = f"{self.bin_dir}:{env['PATH']}"
        env["FAKE_AWS_LOG"] = str(self.aws_log)
        env["FAKE_AWS_OBJECT"] = str(self.published)
        env["FAKE_AWS_FAIL"] = "1" if fail_aws else "0"
        return subprocess.run(
            ["bash", str(SCRIPT_PATH), *args],
            cwd=self.repo,
            env=env,
            capture_output=True,
            text=True,
        )

    def test_matching_hex_version_passes(self):
        payload = json.dumps({"version": "v20261207131504-44630dbf", "concepts": {}}) + "\n"
        sha = self._commit_mapping(payload)
        res = self._run_checker([sha], published_content=payload)
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("Mappings match published Semantic Core artifact v20261207131504-44630dbf", res.stdout)
        aws_args = self.aws_log.read_text(encoding="utf-8")
        self.assertIn("--bucket dd-semantic-core-context", aws_args)
        self.assertIn("--key prod/versions/apm-rc-mappings/apm-rc-mappings.v20261207131504-44630dbf.json", aws_args)
        self.assertIn("--expected-bucket-owner 464622532012", aws_args)
        self.assertIn("--region us-east-1", aws_args)

    def test_matching_numeric_version_passes(self):
        payload = json.dumps({"version": "v20260630131934-121850049", "concepts": {}}) + "\n"
        sha = self._commit_mapping(payload)
        res = self._run_checker([sha], published_content=payload)
        self.assertEqual(res.returncode, 0, res.stderr)

    def test_missing_argument_fails(self):
        res = self._run_checker([])
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("Usage:", res.stderr)

    def test_missing_mappings_file_fails(self):
        (self.repo / "README.md").write_text("hi\n", encoding="utf-8")
        self._git("add", "README.md")
        self._git("commit", "-q", "-m", "empty")
        sha = self._git("rev-parse", "HEAD").stdout.strip()
        res = self._run_checker([sha])
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("regular, non-executable file", res.stderr)

    def test_executable_mappings_file_fails(self):
        payload = json.dumps({"version": "v20261207131504-44630dbf"}) + "\n"
        sha = self._commit_mapping(payload, executable=True)
        res = self._run_checker([sha], published_content=payload)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("regular, non-executable file", res.stderr)
        self.assertFalse(self.aws_log.exists())

    def test_symlink_mappings_file_fails(self):
        real = self.repo / "other.json"
        real.write_text('{"version":"v20261207131504-44630dbf"}\n', encoding="utf-8")
        target = self.repo / MAPPING_RELPATH
        target.parent.mkdir(parents=True, exist_ok=True)
        os.symlink("../../../other.json", target)
        self._git("add", "other.json", MAPPING_RELPATH)
        self._git("commit", "-q", "-m", "symlink")
        sha = self._git("rev-parse", "HEAD").stdout.strip()
        res = self._run_checker([sha])
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("regular, non-executable file", res.stderr)
        self.assertFalse(self.aws_log.exists())

    def test_nonexistent_commit_fails(self):
        res = self._run_checker(["0000000000000000000000000000000000000000"])
        self.assertNotEqual(res.returncode, 0)
        self.assertFalse(self.aws_log.exists())

    def test_invalid_json_fails(self):
        sha = self._commit_mapping("{not valid json\n")
        res = self._run_checker([sha])
        self.assertNotEqual(res.returncode, 0)
        self.assertIn('string "version" field', res.stderr)
        self.assertFalse(self.aws_log.exists())

    def test_non_string_version_fails(self):
        payload = json.dumps({"version": 20261207}) + "\n"
        sha = self._commit_mapping(payload)
        res = self._run_checker([sha], published_content=payload)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn('string "version" field', res.stderr)
        self.assertFalse(self.aws_log.exists())

    def test_invalid_version_format_fails(self):
        payload = json.dumps({"version": "../../etc/passwd"}) + "\n"
        sha = self._commit_mapping(payload)
        res = self._run_checker([sha], published_content=payload)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("Unsupported Semantic Core artifact version", res.stderr)
        self.assertFalse(self.aws_log.exists())

    def test_missing_version_field_fails(self):
        payload = json.dumps({"concepts": {}}) + "\n"
        sha = self._commit_mapping(payload)
        res = self._run_checker([sha], published_content=payload)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn('string "version" field', res.stderr)
        self.assertFalse(self.aws_log.exists())

    def test_s3_fetch_failure_fails(self):
        payload = json.dumps({"version": "v20261207131504-44630dbf"}) + "\n"
        sha = self._commit_mapping(payload)
        res = self._run_checker([sha], fail_aws=True)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("Failed to fetch published Semantic Core artifact", res.stderr)

    def test_sha256_mismatch_fails(self):
        candidate = json.dumps({"version": "v20261207131504-44630dbf", "concepts": {"a": 1}}) + "\n"
        published = json.dumps({"version": "v20261207131504-44630dbf", "concepts": {"a": 2}}) + "\n"
        sha = self._commit_mapping(candidate)
        res = self._run_checker([sha], published_content=published)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("Mappings differ from published Semantic Core artifact", res.stderr)


if __name__ == "__main__":
    unittest.main()
