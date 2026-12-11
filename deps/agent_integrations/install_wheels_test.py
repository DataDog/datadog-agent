"""Unit tests for the installed files manifest written by install_wheels.py"""

import base64
import hashlib
import json
import sys
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest import mock

from deps.agent_integrations import install_wheels

SITE_PACKAGES = "lib/python3.13/site-packages"

WHEEL_FILES = {
    "demo/__init__.py": b"",
    "demo/sub/mod.py": b"VALUE = 1\n",
    "demo/sub/mod_copy.py": b"VALUE = 1\n",
    "demo/tests/test_demo.py": b"",
    "demo-1.0.data/headers/demo.h": b"",
    "demo-1.0.dist-info/METADATA": b"Metadata-Version: 2.1\nName: demo\nVersion: 1.0\n",
    "demo-1.0.dist-info/WHEEL": b"Wheel-Version: 1.0\nGenerator: test\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
}


def build_wheel(path: Path) -> None:
    records = []
    with zipfile.ZipFile(path, "w") as wheel:
        for name, content in WHEEL_FILES.items():
            wheel.writestr(name, content)
            digest = base64.urlsafe_b64encode(hashlib.sha256(content).digest()).rstrip(b"=").decode()
            records.append(f"{name},sha256={digest},{len(content)}")
        records.append("demo-1.0.dist-info/RECORD,,")
        wheel.writestr("demo-1.0.dist-info/RECORD", "\n".join(records) + "\n")


class TestInstallWheelsManifest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name)
        self.wheel = self.tmp / "demo-1.0-py3-none-any.whl"
        build_wheel(self.wheel)
        self.manifest = self.tmp / "manifest.txt"

    def run_install(self, *extra_args: str) -> list[str]:
        argv = [
            "install_wheels.py",
            "--runtime-output",
            str(self.tmp / "runtime"),
            "--bin-output",
            str(self.tmp / "bin"),
            "--manifest-output",
            str(self.manifest),
            "--python-version",
            "3.13",
            "--interpreter",
            "/opt/datadog-agent/embedded/bin/python3",
            "--entrypoints-dirname",
            "bin",
            "--platform",
            "posix",
            *extra_args,
            str(self.wheel),
        ]
        with mock.patch.object(sys, "argv", argv):
            install_wheels.main()
        return self.manifest.read_text().splitlines()

    def test_lists_installed_site_packages_files_and_directories(self):
        self.assertEqual(
            self.run_install(),
            [
                f"{SITE_PACKAGES}/demo",
                f"{SITE_PACKAGES}/demo-1.0.dist-info",
                f"{SITE_PACKAGES}/demo-1.0.dist-info/METADATA",
                f"{SITE_PACKAGES}/demo-1.0.dist-info/RECORD",
                f"{SITE_PACKAGES}/demo-1.0.dist-info/WHEEL",
                f"{SITE_PACKAGES}/demo/__init__.py",
                f"{SITE_PACKAGES}/demo/sub",
                f"{SITE_PACKAGES}/demo/sub/mod.py",
                f"{SITE_PACKAGES}/demo/sub/mod_copy.py",
            ],
        )

    def test_does_not_list_files_outside_site_packages(self):
        lines = self.run_install()
        self.assertTrue((self.tmp / "runtime/include/python3.13/demo.h").exists())
        self.assertFalse([line for line in lines if not line.startswith(f"{SITE_PACKAGES}/")])

    def test_does_not_list_skipped_test_files(self):
        lines = self.run_install()
        self.assertFalse([line for line in lines if "/tests" in line])

    def test_lists_removed_duplicates(self):
        duplicates = self.tmp / "duplicates.json"
        duplicates.write_text(json.dumps({f"{SITE_PACKAGES}/demo/sub/mod_copy.py": "mod.py"}))
        lines = self.run_install("--duplicates", str(duplicates))
        self.assertFalse((self.tmp / "runtime" / SITE_PACKAGES / "demo/sub/mod_copy.py").exists())
        self.assertIn(f"{SITE_PACKAGES}/demo/sub/mod_copy.py", lines)


if __name__ == "__main__":
    unittest.main()
