"""Tests for reading license() declarations."""

import json
import os
import tempfile
import unittest

from compliance.license_inventory import declared


def _write_json(root, path, data):
    os.makedirs(os.path.dirname(os.path.join(root, path)), exist_ok=True)
    with open(os.path.join(root, path), "w") as f:
        json.dump(data, f)
    return path


class CoversTest(unittest.TestCase):
    def test_variants_and_exceptions_match_the_declared_license(self):
        self.assertTrue(declared.covers(["GPL-2.0"], ["GPL-2.0-or-later"]))
        self.assertTrue(declared.covers(["LGPL-2.1-only"], ["LGPL-2.1"]))
        self.assertTrue(declared.covers(["GPL-2.0"], ["GPL-2.0-only WITH Classpath-exception-2.0"]))

    def test_a_choice_that_includes_the_declared_license(self):
        self.assertTrue(declared.covers(["BSD-3-Clause"], ["BSD-3-Clause", "GPL-2.0-only"]))

    def test_or_later_allows_a_later_declared_version(self):
        self.assertTrue(declared.covers(["LGPL-2.1"], ["LGPL-2.0-or-later"]))
        self.assertTrue(declared.covers(["LGPL-3.0-or-later"], ["LGPL-2.1+"]))
        self.assertFalse(declared.covers(["LGPL-3.0-or-later"], ["LGPL-2.1-only"]))
        self.assertFalse(declared.covers(["LGPL-2.0"], ["LGPL-2.1-or-later"]))
        self.assertFalse(declared.covers(["LGPL-2.1"], ["GPL-2.0-or-later"]))

    def test_another_license(self):
        self.assertFalse(declared.covers(["MIT"], ["GPL-2.0-only"]))
        self.assertFalse(declared.covers(["GPL-2.0"], ["GPL-3.0-or-later"]))


class DeclarationsTest(unittest.TestCase):
    def test_package_metadata_and_rules_license_styles(self):
        execroot = tempfile.mkdtemp()
        zstd_license = _write_json(
            execroot,
            "bazel-out/bin/zstd/license.package-attribute.json",
            {
                "kind": {"identifier": "BSD-3-Clause", "name": "BSD"},
                "label": "@zstd//:license",
                "text": "external/zstd+/LICENSE",
            },
        )
        zstd_metadata = _write_json(
            execroot,
            "bazel-out/bin/zstd/package_metadata.package-metadata.json",
            {
                "attributes": {"build.bazel.attribute.license": zstd_license},
                "label": "@@zstd+//:package_metadata",
                "purl": "pkg:generic/zstd",
            },
        )
        # A license() from our rules_license fork, named directly in applicable_licenses.
        krb5_license = _write_json(
            execroot,
            "bazel-out/bin/krb5/license.json",
            {
                "kind": "bazel-contrib.supply-chain.attribute.license",
                "label": "@@krb5+//:license",
                "license_kinds": [{"identifier": "@rules_license+//licenses/spdx:BSD-2-Clause"}],
                "text": "external/krb5+/NOTICE",
            },
        )
        dbus_license = _write_json(
            execroot,
            "bazel-out/bin/dbus/license.package-attribute.json",
            {
                "expression": {
                    "operator": "OR",
                    "operands": [
                        {"kind": {"identifier": "AFL-2.1"}},
                        {"kind": {"identifier": "GPL-2.0"}, "or_later": True},
                    ],
                },
                "label": "@@dbus+//:license",
            },
        )
        aspect_file = _write_json(
            execroot,
            "bin.declared_licenses.json",
            {
                "root": "@@//pkg:bin",
                "targets": {
                    "@@zstd+//:zstd": [zstd_metadata],
                    "@@krb5+//:krb5": [krb5_license],
                    "@@dbus+//:dbus": [dbus_license],
                    "@@//pkg:ours": [],
                },
                "kinds": {
                    zstd_metadata: "package_metadata",
                    krb5_license: "bazel-contrib.supply-chain.attribute.license",
                    dbus_license: "build.bazel.attribute.license",
                },
            },
        )
        mapping = {"zstd": "zstd+", "krb5": "krb5+", "": ""}
        decls = declared.Declarations.from_aspect_files([os.path.join(execroot, aspect_file)], execroot, mapping)

        self.assertEqual(
            decls.for_target("@zstd//:zstd"),
            [
                declared.Declaration(
                    "@zstd//:license",
                    ["BSD-3-Clause"],
                    "LICENSE",
                    os.path.join(execroot, "external/zstd+/LICENSE"),
                )
            ],
        )
        self.assertEqual(decls.for_target("@krb5//:krb5")[0].kinds, ["BSD-2-Clause"])
        self.assertEqual(
            decls.for_target("@@dbus+//:dbus"),
            [declared.Declaration("@@dbus+//:license", ["AFL-2.1", "GPL-2.0-or-later"], None, None)],
        )
        # Keyed the way cquery prints labels: apparent names where the main repository has one.
        self.assertEqual(decls.for_target("//pkg:ours"), [])
        self.assertEqual(decls.for_target("@@other+//:x"), [])


if __name__ == "__main__":
    unittest.main()
