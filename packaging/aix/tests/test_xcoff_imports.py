#!/usr/bin/env python3
# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.

"""Portable regression tests for the AIX loader-import gate (no AIX tools needed)."""

import os
import shutil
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
        self.data = self.root / "fixtures"
        self.bin = self.root / "bin"
        self.bin.mkdir()
        self.tool(
            "dump",
            '''#!/bin/sh
for object; do :; done
relative=${object#"$MOCK_ROOT/"}
cat "$MOCK_DATA/$relative.dump" || exit 1
if [ -f "$MOCK_DATA/$relative.fail" ]; then exit 1; fi
''',
        )
        self.tool(
            "ar",
            '''#!/bin/sh
relative=${3#"$MOCK_ROOT/"}
cat "$MOCK_DATA/$relative.members" 2>/dev/null || exit 1
if [ -f "$MOCK_DATA/$relative.ar-fail" ]; then exit 1; fi
''',
        )
        self.env = dict(
            os.environ,
            PATH=f"{self.bin}:{os.environ['PATH']}",
            TMPDIR=str(self.root),
            MOCK_ROOT=str(self.root),
            MOCK_DATA=str(self.data),
        )

    def tool(self, name, contents):
        path = self.bin / name
        path.write_text(contents)
        path.chmod(0o755)

    def fixture(self, path, suffix):
        path = self.data / path.relative_to(self.root)
        path.parent.mkdir(parents=True, exist_ok=True)
        return path.with_name(f"{path.name}.{suffix}")

    def obj(self, name, imports, members=(), search_path="/opt/freeware/lib:/usr/lib:/lib"):
        path = self.libs / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.touch()
        loadable = imports is not None
        dump = (
            f"\n{path}:\n\n***Object Module Header***\n"
            "# Sections  Symbol Ptr  # Symbols  Opt Hdr Len  Flags\n"
            f"{2 if loadable else 1} 0x0 0 0 0x0\n"
            "***Section Header Information***\nSection Header for .text\n"
        )
        if loadable:
            dump += (
                "Section Header for .loader\n***Loader Section***\n"
                "#IMPfilID OFFidSTR LENstrTBL OFFstrTBL\n"
                f"0x{len(imports.splitlines()) + 1:08x} 0x0 0x0 0x0\n"
                "***Import File Strings***\n"
                "INDEX  PATH                          BASE                MEMBER\n"
                f"0      {search_path}\n" + imports
            )
        self.fixture(path, "dump").write_text(dump)
        self.fixture(path, "members").write_text("".join(f"{m}\n" for m in members))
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

    def test_only_runtime_reachable_libraries_resolve(self):
        self.obj("libxml2.so.16", "")
        self.obj("libxslt.so.1", "1 libxml2.so.16\n")
        self.obj("libexslt.so.0", "1 libxslt.so.1\n2 libxml2.so.16\n")
        private_dir = "python3.13/site-packages/private"
        self.obj(f"{private_dir}/libprivate.so", "")
        self.obj(
            "private-consumer.so",
            "1 libprivate.so\n",
            search_path=f"/opt/datadog-agent/embedded/lib/{private_dir}:/usr/lib:/lib",
        )
        imports = "1 libxslt.so.1\n2 libexslt.so.0\n3 libxml2.so.16\n"
        # Exercise long loader paths too: AIX awk rejects long -v arguments.
        search_path = "/opt/freeware/lib:/usr/lib:/lib:" + ":".join(["/build-only"] * 40)
        self.obj("etree.so", imports + "4 libprivate.so\n", search_path=search_path)
        code, output = self.run_check()
        self.assertEqual(code, 1, output)
        errors = [line for line in output.splitlines() if line.startswith("ERROR:")]
        self.assertEqual(len(errors), 1, output)
        self.assertIn("etree.so imports libprivate.so", errors[0])

        # The same private library is reachable by the consumer that declares
        # its directory in index 0; normal embedded imports use wrapper LIBPATH.
        self.obj("etree.so", imports)
        code, output = self.run_check()
        self.assertEqual(code, 0, output)

    def test_archive_inspection_and_mq_allowlist(self):
        self.obj("pymqi.so", "1 libmqm.a shr_64.o\n2 libnotshipped.a shr_64.o\n")
        code, output = self.run_check()
        self.assertEqual(code, 1, output)
        self.assertIn("libnotshipped.a(shr_64.o)", output)
        self.assertNotIn("imports libmqm.a", output)

        archive = self.obj("libnotshipped.a", "", ("shr_64.o",))
        code, output = self.run_check()
        self.assertEqual(code, 0, output)
        self.fixture(archive, "ar-fail").touch()
        code, output = self.run_check()
        self.assertNotEqual(code, 0, output)
        self.assertIn("could not inspect archive members", output)

    def test_scan_and_import_extraction_failures(self):
        self.obj("module.so", "")
        code, output = self.run_check(self.libs, self.pkg / "missing-rtloader")
        self.assertNotEqual(code, 0, output)

        self.obj("module.so", "1 libnotshipped.so\n")
        code, output = self.run_check()
        self.assertEqual(code, 1, output)
        self.assertIn("imports libnotshipped.so", output)

        real_awk = shutil.which("awk")
        self.assertIsNotNone(real_awk)
        self.env["REAL_AWK"] = real_awk
        self.tool(
            "awk",
            '''#!/bin/sh
for arg; do
    case "$arg" in
        *'$4 !='*)
            printf '%s' "$MOCK_AWK_OUTPUT"
            printf 'injected bare-import extraction failure\n' >&2
            exit 42
            ;;
    esac
done
exec "$REAL_AWK" "$@"
''',
        )
        # Empty and partial output must both fail, even when any emitted
        # dependency is allowlisted and the missing dependency is omitted.
        for partial in ("", "libmqm.a||/usr/lib\n"):
            with self.subTest(awk_output=partial):
                self.env["MOCK_AWK_OUTPUT"] = partial
                code, output = self.run_check()
                self.assertNotEqual(code, 0, output)
                self.assertIn("injected bare-import extraction failure", output)

    def test_incomplete_inspection_cannot_be_hidden_by_other_objects(self):
        self.obj("good.so", "")
        self.obj("static.a", None)
        bad = self.obj("bad.so", "")
        valid = self.fixture(bad, "dump").read_text()
        # A normal shared object and a static archive are both accepted.
        code, output = self.run_check()
        self.assertEqual(code, 0, output)
        for incomplete in ("", valid.split("***Loader Section***")[0], valid.rsplit("0      ", 1)[0]):
            with self.subTest(dump=incomplete):
                self.fixture(bad, "dump").write_text(incomplete)
                code, output = self.run_check()
                self.assertNotEqual(code, 0, output)
                self.assertIn("bad.so", output)

        self.fixture(bad, "dump").write_text(valid)
        self.fixture(bad, "fail").touch()
        code, output = self.run_check()
        self.assertNotEqual(code, 0, output)
        self.assertIn("bad.so", output)

        # A valid static member cannot hide an unparsed shared archive member.
        bad.unlink()
        mixed = self.obj("mixed.a", None)
        self.fixture(mixed, "dump").write_text(
            self.fixture(mixed, "dump").read_text()
            + valid.split("***Loader Section***")[0].replace(str(bad), f"{mixed}[shared.o]")
        )
        code, output = self.run_check()
        self.assertNotEqual(code, 0, output)
        self.assertIn("mixed.a[shared.o]", output)


if __name__ == "__main__":
    unittest.main()
