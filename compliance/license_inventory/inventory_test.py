"""End-to-end tests of the inventory on a fake cquery result and fake external repositories."""

import csv
import json
import os
import tempfile
import unittest

from compliance.license_inventory import graph as graph_lib
from compliance.license_inventory import inventory
from src.main.protobuf import analysis_v2_pb2
from src.main.protobuf import build_pb2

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
        rule("@mixed//src:mixed", files=["@mixed//src:a.c", "@mixed//src:gpl.c"])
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

    def test_main_with_saved_cquery_and_relative_paths(self):
        with open(os.path.join(self.tmp, "cquery.pb"), "wb") as f:
            f.write(self._cquery().SerializeToString())
        old = os.environ.get("BUILD_WORKING_DIRECTORY")
        os.environ["BUILD_WORKING_DIRECTORY"] = self.tmp
        try:
            # Relative paths are resolved where `bazel run` started, and @@// roots match.
            inventory.main(["--target", "@@//pkg:bin", "--out_dir", "out", "--cquery_output", "cquery.pb"])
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


class RepoRootTest(unittest.TestCase):
    def test_repo_root(self):
        self.assertEqual(inventory.repo_root("/ob/external/zlib+/a/b.c", "@zlib//a:b.c"), "/ob/external/zlib+")


if __name__ == "__main__":
    unittest.main()
