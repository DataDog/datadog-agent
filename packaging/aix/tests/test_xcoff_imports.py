#!/usr/bin/env python3
# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.

"""Portable regression tests for the AIX loader-import gate (no AIX tools needed)."""

import os
import subprocess
import tempfile
import unittest
from pathlib import Path

CHECKER = Path(__file__).resolve().parents[1] / "lib" / "check-xcoff-imports.sh"


class XcoffImportsTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="xcoff imports ")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.pkg = self.root / "package"
        self.libs = self.pkg / "embedded" / "lib"
        self.libs.mkdir(parents=True)
        self.bin = self.root / "bin"
        self.bin.mkdir()
        self.tool(
            "dump",
            '''#!/bin/sh
cat "$3.dump"
if [ -f "$3.fail" ]; then exit 1; fi
''',
        )
        self.tool(
            "ar",
            '''#!/bin/sh
cat "$3.members" 2>/dev/null
exit 0
''',
        )
        self.env = dict(os.environ, PATH=f"{self.bin}:{os.environ['PATH']}", TMPDIR=str(self.root))

    def tool(self, name, contents):
        path = self.bin / name
        path.write_text(contents)
        path.chmod(0o755)

    def obj(self, name, imports, members=()):
        path = self.libs / name
        path.touch()
        Path(f"{path}.dump").write_text(
            f"\n{path}:\n\n                        ***Import File Strings***\n"
            "INDEX  PATH                          BASE                MEMBER\n"
            "0      /opt/freeware/lib:/usr/lib:/lib\n" + imports
        )
        Path(f"{path}.members").write_text("".join(f"{m}\n" for m in members))
        return path

    def run_check(self, *dirs):
        result = subprocess.run(
            ["sh", str(CHECKER), str(self.pkg), *(str(d) for d in (dirs or (self.libs,)))],
            env=self.env,
            text=True,
            capture_output=True,
            check=False,
        )
        return result.returncode, result.stdout + result.stderr

    def test_old_toolbox_archives_fail_on_exactly_xslt_and_exslt(self):
        self.obj("libxml2.a", "", ("libxml2.so.16",))
        self.obj("libxslt.a", "1 /opt/freeware/lib libxml2.a libxml2.so.16\n", ("libxslt.so.1",))
        self.obj(
            "libexslt.a",
            "1 libxslt.a libxslt.so.1\n"
            "2 /opt/freeware/lib libxml2.a libxml2.so.16\n"
            "3 libgcrypt.a libgcrypt.so.20\n4 libgpg-error.a libgpg-error.so.0\n",
            ("libexslt.so.0",),
        )
        self.obj("etree.so", "1 libxslt.a libxslt.so.1\n2 libexslt.a libexslt.so.0\n")
        code, output = self.run_check()
        self.assertEqual(code, 1, output)
        errors = [line for line in output.splitlines() if line.startswith("ERROR:")]
        self.assertEqual(len(errors), 4, output)
        self.assertTrue(all("/libxslt.a " in line or "/libexslt.a " in line for line in errors), output)

    def test_new_libraries_and_lxml_resolve(self):
        self.obj("libxml2.so.16", "")
        self.obj("libxslt.so.1", "1 libxml2.so.16\n")
        self.obj("libexslt.so.0", "1 libxslt.so.1\n2 libxml2.so.16\n")
        self.obj("etree.so", "1 libxslt.so.1\n2 libexslt.so.0\n3 libxml2.so.16\n")
        code, output = self.run_check()
        self.assertEqual(code, 0, output)

    def test_only_mq_is_allowlisted(self):
        self.obj("pymqi.so", "1 libmqm.a shr_64.o\n2 libnotshipped.a shr_64.o\n")
        code, output = self.run_check()
        self.assertEqual(code, 1, output)
        self.assertIn("libnotshipped.a(shr_64.o)", output)
        self.assertNotIn("imports libmqm.a", output)

    def test_missing_scan_directory_fails_even_with_valid_objects(self):
        self.obj("module.so", "")
        code, output = self.run_check(self.libs, self.pkg / "missing-rtloader")
        self.assertNotEqual(code, 0, output)

    def test_dump_failure_cannot_be_hidden_by_other_objects(self):
        self.obj("good.so", "")
        bad = self.obj("bad.so", "")
        Path(f"{bad}.fail").touch()
        code, output = self.run_check()
        self.assertNotEqual(code, 0, output)
        self.assertIn("bad.so", output)


if __name__ == "__main__":
    unittest.main()
