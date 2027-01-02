"""Tests for the FIPS build tags check, against real Go and non-Go fixtures."""

import json
import os
import shutil
import sys
import tempfile
import unittest

import fips
import healthcheck
from manifest import Manifest

_GO, _PLAIN, _FIPS_TAGGED, _NOT_GO, _READELF, _OBJECT = (os.path.abspath(p) for p in sys.argv[1:7])


def _check(src_path, is_fips):
    return fips.check(Manifest(files={"embedded/bin/fixture": src_path}, symlinks={}), is_fips, _GO, _READELF)


class BuildTagsTest(unittest.TestCase):
    def test_reads_go_build_tags(self):
        self.assertEqual(fips.build_tags(_FIPS_TAGGED, _GO), ["goexperiment.systemcrypto", "requirefips"])

    def test_reads_go_binary_without_tags(self):
        self.assertEqual(fips.build_tags(_PLAIN, _GO), [])

    def test_skips_non_go_binary(self):
        self.assertIsNone(fips.build_tags(_NOT_GO, _GO))

    def test_fails_when_go_cannot_run(self):
        with self.assertRaises(OSError):
            fips.build_tags(_PLAIN, "/nonexistent/go")


class CheckTest(unittest.TestCase):
    def test_fips_build_requires_fips_tags(self):
        self.assertEqual(
            _check(_PLAIN, True),
            ["embedded/bin/fixture: missing FIPS build tags goexperiment.systemcrypto, requirefips"],
        )

    def test_fips_build_accepts_fips_tags(self):
        self.assertEqual(_check(_FIPS_TAGGED, True), [])

    def test_regular_build_rejects_fips_tags(self):
        self.assertEqual(
            _check(_FIPS_TAGGED, False),
            ["embedded/bin/fixture: unexpected FIPS build tags goexperiment.systemcrypto, requirefips"],
        )

    def test_regular_build_accepts_plain_binary(self):
        self.assertEqual(_check(_PLAIN, False), [])

    def test_non_go_binary_is_ignored(self):
        self.assertEqual(_check(_NOT_GO, True), [])

    def test_non_executable_object_file_is_ignored(self):
        with tempfile.TemporaryDirectory() as tmp:
            obj = os.path.join(tmp, "program.o")
            shutil.copyfile(_OBJECT, obj)
            os.chmod(obj, 0o644)
            self.assertTrue(fips.is_relocatable(obj, _READELF))
            self.assertEqual(_check(obj, True), [])


class HealthcheckTest(unittest.TestCase):
    def run_healthcheck(self, src_path, *flags):
        with tempfile.TemporaryDirectory() as tmp:
            manifest_path = os.path.join(tmp, "manifest.json")
            with open(manifest_path, "w", encoding="utf-8") as f:
                json.dump({"files": {"embedded/bin/fixture": src_path}}, f)
            return healthcheck.main(
                [
                    "--manifest-path",
                    manifest_path,
                    "--target-os",
                    "linux",
                    "--install-prefix",
                    "/opt/datadog-agent",
                    "--readelf-path",
                    _READELF,
                    "--go-path",
                    _GO,
                    *flags,
                ]
            )

    def test_fips_build_fails_without_fips_tags(self):
        self.assertEqual(self.run_healthcheck(_PLAIN, "--fips"), 1)

    def test_fips_build_passes_with_fips_tags(self):
        self.assertEqual(self.run_healthcheck(_FIPS_TAGGED, "--fips"), 0)

    def test_regular_build_fails_with_fips_tags(self):
        self.assertEqual(self.run_healthcheck(_FIPS_TAGGED), 1)


if __name__ == "__main__":
    unittest.main(argv=sys.argv[:1])
