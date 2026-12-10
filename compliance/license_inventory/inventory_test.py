"""End-to-end tests of the inventory on a fake cquery result and fake external repositories."""

import csv
import json
import os
import tempfile
import unittest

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

    def _cquery(self):
        def src(label, path):
            return {"target": {"type": "SOURCE_FILE", "sourceFile": {"name": label, "location": path + ":1:1"}}}

        def rule(label, inputs, config=1):
            return {
                "target": {"type": "RULE", "rule": {"name": label, "ruleClass": "cc_library", "ruleInput": inputs}},
                "configurationId": config,
            }

        e = self.ext
        return {
            "configurations": [{"id": 1, "isTool": False}, {"id": 2, "isTool": True}],
            "results": [
                rule("//pkg:bin", ["//pkg:lib", "@blob//:blob.bin", "//pkg:main.c"]),
                rule("//pkg:lib", ["@mixed//src:mixed", "@lgpl//:lgpl"]),
                rule("@mixed//src:mixed", ["@mixed//src:a.c", "@mixed//src:gpl.c"]),
                rule("@lgpl//:lgpl", ["@lgpl//:x.c", "@gpltool//:tool"]),
                # A GPL tool used only at build time must not be reported.
                rule("@gpltool//:tool", ["@mixed//src:gpl.c"], config=2),
                src("//pkg:main.c", "/repo/pkg/main.c"),
                src("@mixed//src:a.c", os.path.join(e, "mixed+/src/a.c")),
                src("@mixed//src:gpl.c", os.path.join(e, "mixed+/src/gpl.c")),
                src("@lgpl//:x.c", os.path.join(e, "lgpl+/x.c")),
                src("@blob//:blob.bin", os.path.join(e, "blob.bin")),
            ],
        }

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

    def test_unknown_root(self):
        graph = graph_lib.Graph.from_cquery_result(self._cquery())
        with self.assertRaises(ValueError):
            inventory.scan(graph, ["//nope:nope"])


class LabelTest(unittest.TestCase):
    def test_labels(self):
        self.assertTrue(graph_lib.is_external("@zlib//:zlib"))
        self.assertTrue(graph_lib.is_external("@@gazelle++go_deps+x//:y"))
        self.assertFalse(graph_lib.is_external("//pkg:x"))
        self.assertFalse(graph_lib.is_external("@@//pkg:x"))
        self.assertEqual(graph_lib.package_of("@zlib//a/b:c"), "a/b")
        self.assertEqual(inventory.repo_root("/ob/external/zlib+/a/b.c", "@zlib//a:b.c"), "/ob/external/zlib+")


if __name__ == "__main__":
    unittest.main()
