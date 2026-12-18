"""End-to-end tests of the inventory on a fake cquery result and fake external repositories."""

import csv
import json
import os
import tempfile
import unittest

from src.main.protobuf import analysis_v2_pb2, build_pb2

from compliance.license_inventory import declared as declared_lib
from compliance.license_inventory import graph as graph_lib
from compliance.license_inventory import inventory

GPL_NOTICE = "/* under the terms of the GNU General Public License as published by\n * the Free Software Foundation; either version 2 of the License, or\n * (at your option) any later version. */\n"
MIT_TEXT = "Permission is hereby granted, free of charge, to any person obtaining a copy\n"
LGPL21_TEXT = "GNU LESSER GENERAL PUBLIC LICENSE\nVersion 2.1, February 1999\n"


def _write(path, text):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as f:
        f.write(text)


class InventoryTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        ext = os.path.join(self.tmp, "external")
        # @mixed: MIT overall, one GPL file, one file with no notice.
        _write(os.path.join(ext, "mixed+", "LICENSE"), MIT_TEXT)
        _write(os.path.join(ext, "mixed+", "LICENSE-BUILDTOOLS"), GPL_NOTICE)
        _write(os.path.join(ext, "mixed+", "src", "a.c"), "int a;\n")
        _write(os.path.join(ext, "mixed+", "src", "gpl.c"), GPL_NOTICE + "int g;\n")
        # @lgpl: every file inherits LGPL-2.1 from COPYING.
        _write(os.path.join(ext, "lgpl+", "COPYING"), LGPL21_TEXT)
        _write(os.path.join(ext, "lgpl+", "x.c"), "int x;\n")
        # @blob: a prebuilt binary.
        with open(os.path.join(ext, "blob.bin"), "wb") as f:
            f.write(b"\x7fELF\0\0\0")
        self.ext = ext
        # Files added to @mixed//src:mixed by a test, as {name: text}.
        self.extra_mixed = {}

    def _cquery(self):
        result = analysis_v2_pb2.CqueryResult()
        for config_id, is_tool in ((1, False), (2, True)):
            result.configurations.add(id=config_id, is_tool=is_tool)

        def src(label, path):
            ct = result.results.add()
            ct.target.type = build_pb2.Target.SOURCE_FILE
            ct.target.source_file.name = label
            ct.target.source_file.location = path + ":1:1"

        def rule(label, deps=(), files=(), config=1):
            ct = result.results.add(configuration_id=config)
            ct.target.type = build_pb2.Target.RULE
            r = ct.target.rule
            r.name = label
            r.rule_class = "cc_library"
            for dep, dep_config in deps:
                r.configured_rule_input.add(label=dep, configuration_id=dep_config)
            for f in files:
                r.configured_rule_input.add(label=f)

        e = self.ext
        rule("//pkg:bin", deps=[("//pkg:lib", 1)], files=["@blob//:blob.bin", "//pkg:main.c"])
        rule("//pkg:lib", deps=[("@mixed//src:mixed", 1), ("@lgpl//:lgpl", 1)])
        extra = sorted(self.extra_mixed)
        for name in extra:
            _write(os.path.join(e, "mixed+/src", name), self.extra_mixed[name])
            src(f"@mixed//src:{name}", os.path.join(e, "mixed+/src", name))
        rule("@mixed//src:mixed", files=["@mixed//src:a.c", "@mixed//src:gpl.c"] + [f"@mixed//src:{n}" for n in extra])
        # A GPL tool used only at build time must not be reported. --notool_deps leaves
        # it out of @lgpl's inputs; an exec-configured result is ignored too.
        rule("@lgpl//:lgpl", files=["@lgpl//:x.c"])
        rule("@gpltool//:tool", files=["@mixed//src:gpl.c"], config=2)
        src("//pkg:main.c", "/repo/pkg/main.c")
        src("@mixed//src:a.c", os.path.join(e, "mixed+/src/a.c"))
        src("@mixed//src:gpl.c", os.path.join(e, "mixed+/src/gpl.c"))
        src("@lgpl//:x.c", os.path.join(e, "lgpl+/x.c"))
        src("@blob//:blob.bin", os.path.join(e, "blob.bin"))
        return result

    def test_inventory(self):
        graph = graph_lib.Graph.from_cquery_result(self._cquery())
        edges, units = inventory.scan(graph, ["//pkg:bin"])
        self.assertNotIn("@gpltool//:tool", edges)

        mixed = units["@mixed//src:mixed"]["files"]
        self.assertEqual(mixed["@mixed//src:gpl.c"]["licenses"], ["GPL-2.0-or-later"])
        # Inherits only the primary LICENSE, not LICENSE-BUILDTOOLS.
        self.assertEqual(mixed["@mixed//src:a.c"]["licenses"], ["MIT"])
        self.assertEqual(mixed["@mixed//src:a.c"]["source"], "inherited from LICENSE")

        out = os.path.join(self.tmp, "out")
        rows = inventory.write_outputs(out, ["//pkg:bin"], edges, units)
        self.assertEqual(
            [(r["external_target"], r["license"], r["files"], r["evidence"], r["in_repo_target"]) for r in rows],
            [
                ("@lgpl//:lgpl", "LGPL-2.1", "all 1 files", "inherited from COPYING", "//pkg:lib"),
                ("@mixed//src:mixed", "GPL-2.0-or-later", "src/gpl.c", "declared in file", "//pkg:lib"),
            ],
        )
        with open(os.path.join(out, "report.csv")) as f:
            self.assertEqual(len(list(csv.DictReader(f))), 2)
        with open(os.path.join(out, "inventory.json")) as f:
            raw = json.load(f)
        self.assertIn("inherited: MIT", raw["units"]["@mixed//src:mixed"]["licenses"])
        with open(os.path.join(out, "report.md")) as f:
            md = f.read()
        self.assertIn("`@blob//:blob.bin` | 1 | `//pkg:bin`", md)
        with open(os.path.join(out, "report.html")) as f:
            page = f.read()
        self.assertTrue(page.startswith("<title>Copyleft Inventory</title>"))
        self.assertNotIn("<html", page)
        self.assertIn('<span class="pill strong">GPL-2.0-or-later</span>', page)
        self.assertIn('<td class="target mono">@blob//:blob.bin</td>', page)

    def _declarations(self, mixed_kind, lgpl_kind):
        """The declared.bzl aspect output declaring @mixed and @lgpl with the given SPDX kinds.

        self.tmp is the execution root, so the license texts are at external/<repo>+/.
        """
        targets, kinds = {}, {}
        for repo, target, kind, text in (
            ("mixed", "@@mixed+//src:mixed", mixed_kind, "external/mixed+/LICENSE"),
            ("lgpl", "@@lgpl+//:lgpl", lgpl_kind, "external/lgpl+/COPYING"),
        ):
            license_json = f"bazel-out/bin/{repo}/license.package-attribute.json"
            metadata_json = f"bazel-out/bin/{repo}/package_metadata.package-metadata.json"
            _write(
                os.path.join(self.tmp, license_json),
                json.dumps({"kind": {"identifier": kind, "name": kind}, "label": f"@{repo}//:license", "text": text}),
            )
            _write(
                os.path.join(self.tmp, metadata_json),
                json.dumps(
                    {
                        "attributes": {"build.bazel.attribute.license": license_json},
                        "label": f"@{repo}//:package_metadata",
                        "purl": f"pkg:generic/{repo}",
                    }
                ),
            )
            targets[target] = [metadata_json]
            kinds[metadata_json] = "package_metadata"
        path = os.path.join(self.tmp, "bin.declared_licenses.json")
        _write(path, json.dumps({"root": "@@//pkg:bin", "targets": targets, "kinds": kinds}))
        return declared_lib.Declarations.from_aspect_files([path], self.tmp, {"mixed": "mixed+", "lgpl": "lgpl+"})

    def _declared_rows(self, mixed_kind, lgpl_kind):
        graph = graph_lib.Graph.from_cquery_result(self._cquery())
        edges, units = inventory.scan(graph, ["//pkg:bin"])
        inventory.attach_declarations(units, self._declarations(mixed_kind, lgpl_kind))
        return [
            (r["external_target"], r["license"], r["status"], r["files"]) for r in inventory.report_rows(edges, units)
        ]

    def test_declarations_replace_scanned_findings(self):
        # @mixed declared MIT (its LICENSE agrees), but gpl.c's own header says GPL: reported.
        # @lgpl declared LGPL-2.1: a declared copyleft license is still listed.
        self.assertEqual(
            self._declared_rows("MIT", "LGPL-2.1-only"),
            [
                ("@lgpl//:lgpl", "LGPL-2.1-only", inventory.DECLARED, "all 1 files"),
                ("@mixed//src:mixed", "GPL-2.0-or-later", inventory.FILE_DIFFERS, "src/gpl.c"),
            ],
        )

    def test_declaration_that_its_text_contradicts(self):
        # @lgpl declared MIT, but COPYING is the LGPL-2.1, which is not a choice of licenses.
        rows = self._declared_rows("GPL-2.0-or-later", "MIT")
        # Reported once, under the license() target.
        self.assertIn(("@lgpl//:license", "LGPL-2.1", inventory.TEXT_DIFFERS, "COPYING"), rows)
        # @mixed declared GPL-2.0: gpl.c agrees, so only the declaration itself is listed.
        self.assertIn(("@mixed//src:mixed", "GPL-2.0-or-later", inventory.DECLARED, "all 2 files"), rows)
        self.assertNotIn(inventory.FILE_DIFFERS, [r[2] for r in rows if r[0] == "@mixed//src:mixed"])

    def test_and_expressions_are_listed_but_do_not_override_the_declaration(self):
        self.extra_mixed = {
            "dual.c": "// SPDX-License-Identifier: MIT AND GPL-2.0-only\n",
            "both.c": "// SPDX-License-Identifier: Apache-2.0 AND MIT\n",
            "choice.c": "// SPDX-License-Identifier: MIT OR GPL-2.0-only\n",
        }
        graph = graph_lib.Graph.from_cquery_result(self._cquery())
        edges, units = inventory.scan(graph, ["//pkg:bin"])
        inventory.attach_declarations(units, self._declarations("MIT", "LGPL-2.1-only"))
        # The MIT declaration settles dual.c: only gpl.c is reported against it.
        self.assertEqual(
            [
                (r["external_target"], r["files"])
                for r in inventory.report_rows(edges, units)
                if r["status"] == inventory.FILE_DIFFERS
            ],
            [("@mixed//src:mixed", "src/gpl.c")],
        )
        self.assertEqual(
            [
                (r["file"], r["expression"], r["suspect"], r["declared"], r["in_repo_target"])
                for r in inventory.conjunction_rows(edges, units)
            ],
            [
                ("src/dual.c", "MIT AND GPL-2.0-only", True, "MIT", "//pkg:lib"),
                ("src/both.c", "Apache-2.0 AND MIT", False, "MIT", "//pkg:lib"),
            ],
        )
        out = os.path.join(self.tmp, "out")
        inventory.write_outputs(out, ["//pkg:bin"], edges, units)
        with open(os.path.join(out, "spdx_and.csv")) as f:
            self.assertEqual([r["file"] for r in csv.DictReader(f)], ["src/dual.c", "src/both.c"])
        with open(os.path.join(out, "report.md")) as f:
            self.assertIn("| `@mixed//src:mixed` | `src/dual.c` | MIT AND GPL-2.0-only | yes | MIT |", f.read())
        with open(os.path.join(out, "report.html")) as f:
            self.assertIn('<table id="t-and">', f.read())

    def _main_running_bazel(self, bep_lines):
        """Runs main() with a fake bazel whose aspect build writes bep_lines as its build event file."""
        with open(os.path.join(self.tmp, "cquery.pb"), "wb") as f:
            f.write(self._cquery().SerializeToString())
        _write(os.path.join(self.tmp, "repo_mapping.json"), json.dumps({"": ""}))
        bep_src = os.path.join(self.tmp, "bep.json")
        _write(bep_src, "".join(json.dumps(line) + "\n" for line in bep_lines))
        fake = os.path.join(self.tmp, "fake_bazel")
        _write(
            fake,
            "#!/bin/sh\n"
            'for a in "$@"; do case "$a" in --build_event_json_file=*) cp '
            + bep_src
            + ' "${a#--build_event_json_file=}";; esac; done\n',
        )
        os.chmod(fake, 0o755)
        out = os.path.join(self.tmp, "out")
        inventory.main(
            [
                "--target",
                "//pkg:bin",
                "--out_dir",
                out,
                "--cquery_output",
                os.path.join(self.tmp, "cquery.pb"),
                "--execroot",
                self.tmp,
                "--repo_mapping",
                os.path.join(self.tmp, "repo_mapping.json"),
                "--bazel",
                fake,
            ]
        )
        return out

    def test_aspect_outputs_are_found_by_path_not_uri(self):
        # A remote cache reports bytestream:// URIs; the file is read from its path under the execroot.
        _write(
            os.path.join(self.tmp, "bazel-out/k8-fastbuild/bin/pkg/bin.declared_licenses.json"),
            json.dumps({"root": "@@//pkg:bin", "targets": {}, "kinds": {}}),
        )
        entry = {
            "name": "pkg/bin.declared_licenses.json",
            "uri": "bytestream://cache.example/blobs/abc/123",
            "pathPrefix": ["bazel-out", "k8-fastbuild", "bin"],
        }
        out = self._main_running_bazel([{"namedSetOfFiles": {"files": [entry]}}])
        with open(os.path.join(out, "report.csv")) as f:
            self.assertEqual(len(list(csv.DictReader(f))), 2)

    def test_missing_aspect_outputs_fail(self):
        with self.assertRaises(SystemExit) as cm:
            self._main_running_bazel([{"namedSetOfFiles": {"files": []}}])
        self.assertIn("not declared", str(cm.exception.code))
        entry = {"name": "pkg/bin.declared_licenses.json", "pathPrefix": ["bazel-out", "gone", "bin"]}
        with self.assertRaises(SystemExit) as cm:
            self._main_running_bazel([{"namedSetOfFiles": {"files": [entry]}}])
        self.assertIn("not on disk", str(cm.exception.code))

    def test_main_with_saved_cquery_and_relative_paths(self):
        with open(os.path.join(self.tmp, "cquery.pb"), "wb") as f:
            f.write(self._cquery().SerializeToString())
        _write(
            os.path.join(self.tmp, "bin.declared_licenses.json"),
            json.dumps({"root": "@@//pkg:bin", "targets": {}, "kinds": {}}),
        )
        _write(os.path.join(self.tmp, "repo_mapping.json"), json.dumps({"": ""}))
        old = os.environ.get("BUILD_WORKING_DIRECTORY")
        os.environ["BUILD_WORKING_DIRECTORY"] = self.tmp
        try:
            # Relative paths are resolved where `bazel run` started, and @@// roots match.
            inventory.main(
                [
                    "--target",
                    "@@//pkg:bin",
                    "--out_dir",
                    "out",
                    "--cquery_output",
                    "cquery.pb",
                    "--declarations",
                    "bin.declared_licenses.json",
                    "--execroot",
                    self.tmp,
                    "--repo_mapping",
                    "repo_mapping.json",
                ]
            )
        finally:
            if old is None:
                del os.environ["BUILD_WORKING_DIRECTORY"]
            else:
                os.environ["BUILD_WORKING_DIRECTORY"] = old
        with open(os.path.join(self.tmp, "out", "report.csv")) as f:
            self.assertEqual(len(list(csv.DictReader(f))), 2)

    def test_unknown_root(self):
        graph = graph_lib.Graph.from_cquery_result(self._cquery())
        with self.assertRaises(ValueError):
            inventory.scan(graph, ["//nope:nope"])


class SuspectConjunctionTest(unittest.TestCase):
    def test_suspect(self):
        self.assertTrue(inventory.is_suspect_conjunction("MIT AND GPL-2.0-only"))
        self.assertTrue(inventory.is_suspect_conjunction("(MIT AND GPL-2.0-only)"))
        self.assertTrue(inventory.is_suspect_conjunction("((MIT AND GPL-2.0-only))"))
        self.assertTrue(inventory.is_suspect_conjunction("BSD-3-Clause AND (MIT AND GPL-2.0-only)"))
        self.assertTrue(inventory.is_suspect_conjunction("(MIT OR Apache-2.0) AND LGPL-2.1-or-later"))
        # GPL is only one choice of its part, so nothing forces it.
        self.assertFalse(inventory.is_suspect_conjunction("(MIT OR GPL-2.0-or-later) AND BSD-3-Clause"))
        self.assertFalse(inventory.is_suspect_conjunction("Apache-2.0 AND MIT"))
        self.assertFalse(inventory.is_suspect_conjunction("GPL-2.0-only AND LGPL-2.1-only"))


class RepoRootTest(unittest.TestCase):
    def test_repo_root(self):
        self.assertEqual(inventory.repo_root("/ob/external/zlib+/a/b.c", "@zlib//a:b.c"), "/ob/external/zlib+")


if __name__ == "__main__":
    unittest.main()
