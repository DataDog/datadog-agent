import hashlib
import io
import json
import os
import subprocess
import tarfile
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
EXTRACT_SCRIPT = REPO_ROOT / "tools" / "ci" / "signing" / "extract_oci_package_refs.sh"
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

        subprocess.run(
            [str(EXTRACT_SCRIPT), TEST_REPO, str(tar_path), index_digest, str(ref_file)],
            check=True,
        )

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
        res = subprocess.run(
            [str(EXTRACT_SCRIPT), TEST_REPO, str(tar_path), "sha256:" + "0" * 64, str(self.tmp / "out.ref")],
            capture_output=True,
            text=True,
        )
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
        res = subprocess.run(
            [str(EXTRACT_SCRIPT), TEST_REPO, str(tar_path), index_digest, str(self.tmp / "out.ref")],
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("nested index", res.stderr)

    def test_extract_rejects_empty_manifests(self):
        tar_path = self.tmp / "empty.oci.tar"
        index_digest = _write_oci_tar(tar_path, {"schemaVersion": 2, "manifests": []})
        res = subprocess.run(
            [str(EXTRACT_SCRIPT), TEST_REPO, str(tar_path), index_digest, str(self.tmp / "out.ref")],
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("no child manifests", res.stderr)

    def test_extract_rejects_missing_index_json(self):
        tar_path = self.tmp / "noindex.oci.tar"
        _write_oci_tar(tar_path, None)
        res = subprocess.run(
            [str(EXTRACT_SCRIPT), TEST_REPO, str(tar_path), DIGEST_AMD64, str(self.tmp / "out.ref")],
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("index.json not found", res.stderr)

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
