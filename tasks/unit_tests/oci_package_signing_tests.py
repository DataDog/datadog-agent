import hashlib
import io
import json
import os
import re
import subprocess
import tarfile
import tempfile
import unittest
from dataclasses import dataclass, field
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
OCI_YML = REPO_ROOT / ".gitlab" / "deploy" / "deploy_packages" / "oci.yml"
EXTRACT_SCRIPT = REPO_ROOT / "tools" / "ci" / "signing" / "extract_oci_package_refs.py"
SIGN_SCRIPT = REPO_ROOT / "tools" / "ci" / "signing" / "sign_oci_refs.sh"
TEST_REPO = "registry.ddbuild.io/ci/remote-updates/datadog-agent"
DIGEST_AMD64 = "sha256:" + "a" * 64
DIGEST_ARM64 = "sha256:" + "b" * 64


def _write_oci_tar(path: Path, index_doc: dict | None) -> str:
    with tarfile.open(path, "w") as tf:
        if index_doc is None:
            return ""
        raw = json.dumps(index_doc).encode()
        info = tarfile.TarInfo("index.json")
        info.size = len(raw)
        tf.addfile(info, io.BytesIO(raw))
    return "sha256:" + hashlib.sha256(raw).hexdigest()


class TestOciPackageSigningScripts(unittest.TestCase):
    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        self.tmp = Path(self._tmp.name)

    def _run_extract(
        self,
        repo: str,
        tar_path: Path,
        expected_digest: str,
        output_file: Path,
        *,
        check: bool = False,
    ) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            [
                str(EXTRACT_SCRIPT),
                "--repo",
                repo,
                "--oci-tar",
                str(tar_path),
                "--expected-index-digest",
                expected_digest,
                "--output",
                str(output_file),
            ],
            capture_output=True,
            text=True,
            check=check,
        )

    def _make_ddsign_stub(self, exit_code: int = 0) -> tuple[dict[str, str], Path]:
        bin_dir = self.tmp / "bin"
        bin_dir.mkdir(exist_ok=True)
        log_file = self.tmp / "ddsign.log"
        stub = bin_dir / "ddsign"
        stub.write_text(
            f"#!/usr/bin/env bash\necho \"$*\" >> {log_file}\nexit {exit_code}\n",
            encoding="utf-8",
        )
        stub.chmod(0o755)
        env = os.environ | {"PATH": f"{bin_dir}:{os.environ.get('PATH', '')}"}
        return env, log_file

    def test_extract_and_sign_multiarch_index(self):
        tar_path = self.tmp / "pkg.oci.tar"
        index_digest = _write_oci_tar(
            tar_path,
            {
                "schemaVersion": 2,
                "mediaType": "application/vnd.oci.image.index.v1+json",
                "manifests": [
                    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": DIGEST_AMD64, "size": 100},
                    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": DIGEST_ARM64, "size": 100},
                    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": DIGEST_AMD64, "size": 100},
                ],
            },
        )
        signing_dir = self.tmp / "signing"
        ref_file = signing_dir / "deploy_agent_oci.ref"

        self._run_extract(TEST_REPO, tar_path, index_digest, ref_file, check=True)

        expected_refs = [
            f"{TEST_REPO}@{index_digest}",
            f"{TEST_REPO}@{DIGEST_AMD64}",
            f"{TEST_REPO}@{DIGEST_ARM64}",
        ]
        self.assertEqual(ref_file.read_text(encoding="utf-8").splitlines(), expected_refs)

        env, log_file = self._make_ddsign_stub()
        subprocess.run([str(SIGN_SCRIPT), str(signing_dir)], env=env, check=True)
        self.assertEqual(
            log_file.read_text(encoding="utf-8").splitlines(),
            [f"sign {ref}" for ref in expected_refs],
        )

    def test_extract_rejects_index_digest_mismatch(self):
        tar_path = self.tmp / "pkg.oci.tar"
        _write_oci_tar(
            tar_path,
            {
                "schemaVersion": 2,
                "manifests": [{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": DIGEST_AMD64}],
            },
        )
        res = self._run_extract(TEST_REPO, tar_path, "sha256:" + "0" * 64, self.tmp / "out.ref")
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("local index.json digest", res.stderr)

    def test_extract_rejects_nested_index(self):
        tar_path = self.tmp / "nested.oci.tar"
        index_digest = _write_oci_tar(
            tar_path,
            {
                "schemaVersion": 2,
                "manifests": [{"mediaType": "application/vnd.oci.image.index.v1+json", "digest": DIGEST_AMD64}],
            },
        )
        res = self._run_extract(TEST_REPO, tar_path, index_digest, self.tmp / "out.ref")
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("nested index", res.stderr)

    def test_extract_rejects_empty_manifests(self):
        tar_path = self.tmp / "empty.oci.tar"
        index_digest = _write_oci_tar(tar_path, {"schemaVersion": 2, "manifests": []})
        res = self._run_extract(TEST_REPO, tar_path, index_digest, self.tmp / "out.ref")
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("no child manifests", res.stderr)

    def test_extract_rejects_missing_index_json(self):
        tar_path = self.tmp / "noindex.oci.tar"
        _write_oci_tar(tar_path, None)
        res = self._run_extract(TEST_REPO, tar_path, DIGEST_AMD64, self.tmp / "out.ref")
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("index.json not found", res.stderr)

    def test_extract_rejects_invalid_child_digest(self):
        tar_path = self.tmp / "badchild.oci.tar"
        index_digest = _write_oci_tar(
            tar_path,
            {
                "schemaVersion": 2,
                "manifests": [{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:nothex"}],
            },
        )
        res = self._run_extract(TEST_REPO, tar_path, index_digest, self.tmp / "out.ref")
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("invalid child manifest digest", res.stderr)

    def test_extract_rejects_repo_with_digest(self):
        tar_path = self.tmp / "pkg.oci.tar"
        index_digest = _write_oci_tar(
            tar_path,
            {
                "schemaVersion": 2,
                "manifests": [{"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": DIGEST_AMD64}],
            },
        )
        res = self._run_extract(f"{TEST_REPO}@{DIGEST_AMD64}", tar_path, index_digest, self.tmp / "out.ref")
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("without a digest", res.stderr)

    def test_extract_rejects_missing_archive(self):
        res = self._run_extract(TEST_REPO, self.tmp / "does-not-exist.oci.tar", DIGEST_AMD64, self.tmp / "out.ref")
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("OCI archive not found", res.stderr)

    def test_sign_rejects_missing_ref_files(self):
        signing_dir = self.tmp / "empty_signing"
        signing_dir.mkdir()
        env, _ = self._make_ddsign_stub()
        res = subprocess.run([str(SIGN_SCRIPT), str(signing_dir)], env=env, capture_output=True, text=True)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("no signing ref files", res.stderr)

    def test_sign_rejects_empty_ref_file(self):
        signing_dir = self.tmp / "blank_signing"
        signing_dir.mkdir()
        (signing_dir / "deploy_agent_oci.ref").write_text("\n", encoding="utf-8")
        env, _ = self._make_ddsign_stub()
        res = subprocess.run([str(SIGN_SCRIPT), str(signing_dir)], env=env, capture_output=True, text=True)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("no image refs found", res.stderr)

    def test_sign_rejects_mutable_tag(self):
        signing_dir = self.tmp / "bad_signing"
        signing_dir.mkdir()
        (signing_dir / "deploy_agent_oci.ref").write_text(f"{TEST_REPO}:latest\n", encoding="utf-8")
        env, _ = self._make_ddsign_stub()
        res = subprocess.run([str(SIGN_SCRIPT), str(signing_dir)], env=env, capture_output=True, text=True)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("invalid immutable ref", res.stderr)

    def test_sign_propagates_ddsign_failure(self):
        signing_dir = self.tmp / "fail_signing"
        signing_dir.mkdir()
        (signing_dir / "deploy_agent_oci.ref").write_text(f"{TEST_REPO}@{DIGEST_AMD64}\r\n", encoding="utf-8")
        env, log_file = self._make_ddsign_stub(exit_code=1)
        res = subprocess.run([str(SIGN_SCRIPT), str(signing_dir)], env=env, capture_output=True, text=True)
        self.assertEqual(res.returncode, 1)
        self.assertEqual(log_file.read_text(encoding="utf-8").splitlines(), [f"sign {TEST_REPO}@{DIGEST_AMD64}"])


@dataclass
class _GitLabJob:
    extends: str | None = None
    needs: list[str] = field(default_factory=list)
    rule_refs: list[str] = field(default_factory=list)


def _parse_oci_gitlab_yml(text: str) -> dict[str, _GitLabJob]:
    """Parse top-level GitLab job blocks (extends, needs, rules !reference) using stdlib only."""
    jobs: dict[str, _GitLabJob] = {}
    current_job: _GitLabJob | None = None
    current_list_key: str | None = None

    for raw_line in text.splitlines():
        line = raw_line.rstrip()
        stripped = line.lstrip()
        if not stripped or stripped.startswith("#") or stripped == "---":
            continue
        indent = len(line) - len(stripped)

        if indent == 0:
            m = re.match(r"^([A-Za-z0-9_.-]+):\s*$", line)
            if not m:
                current_job = None
                current_list_key = None
                continue
            current_job = _GitLabJob()
            jobs[m.group(1)] = current_job
            current_list_key = None
            continue

        if current_job is None:
            continue

        if indent == 2:
            current_list_key = None
            m = re.match(r"^([A-Za-z0-9_.-]+):\s*(.*)$", stripped)
            if not m:
                continue
            key, value = m.group(1), m.group(2).strip()
            if key == "extends" and value:
                current_job.extends = value.strip('"\'')
            elif key == "needs":
                if value.startswith("[") and value.endswith("]"):
                    current_job.needs = [item.strip().strip('"\'') for item in value[1:-1].split(",") if item.strip()]
                elif not value:
                    current_list_key = "needs"
            elif key == "rules" and not value:
                current_list_key = "rules"
            continue

        if current_list_key == "rules" and stripped.startswith("- "):
            m = re.match(r"^-\s+!reference\s+\[\s*([^\],]+)", stripped)
            if m:
                current_job.rule_refs.append(m.group(1).strip().strip('"\''))
        elif current_list_key == "needs" and stripped.startswith("- "):
            item = stripped[2:].strip().strip('"\'')
            if item:
                current_job.needs.append(item)

    return jobs


class TestOciPackageSigningGitLabConfig(unittest.TestCase):
    def test_sign_rules_match_deploy_rules_and_jobs(self):
        jobs = _parse_oci_gitlab_yml(OCI_YML.read_text(encoding="utf-8"))

        deploy_rule_refs = [r for r in jobs[".deploy_packages_oci"].rule_refs if r != ".manual"]
        sign_rule_refs = jobs[".sign_packages_oci"].rule_refs
        self.assertIn(".on_deploy", deploy_rule_refs)
        self.assertIn(".on_deploy_installer", deploy_rule_refs)
        self.assertIn(".on_installer_or_e2e_changes", deploy_rule_refs)
        self.assertIn(".except_light_pipeline", sign_rule_refs)
        before_light = sign_rule_refs[: sign_rule_refs.index(".except_light_pipeline")]
        self.assertEqual(before_light, deploy_rule_refs)

        deploy_jobs = [name for name, cfg in jobs.items() if cfg.extends == ".deploy_packages_oci"]
        self.assertTrue(deploy_jobs)
        for deploy_job in deploy_jobs:
            self.assertTrue(deploy_job.startswith("deploy_"), deploy_job)
            self.assertTrue(deploy_job.endswith("_oci"), deploy_job)
            sign_job = "sign_" + deploy_job.removeprefix("deploy_")
            self.assertIn(sign_job, jobs, f"missing signing job {sign_job} for {deploy_job}")
            self.assertEqual(jobs[sign_job].extends, ".sign_packages_oci")
            self.assertIn(deploy_job, jobs[sign_job].needs)
