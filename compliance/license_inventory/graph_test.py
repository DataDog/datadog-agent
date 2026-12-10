"""Tests for the cquery graph."""

import unittest

from src.main.protobuf import analysis_v2_pb2, build_pb2

from compliance.license_inventory import graph as graph_lib

TARGET = 1
EXEC = 2


class _Result:
    """Builds a CqueryResult with a target and an exec configuration."""

    def __init__(self):
        self.result = analysis_v2_pb2.CqueryResult()
        self.result.configurations.add(id=TARGET)
        self.result.configurations.add(id=EXEC, is_tool=True)

    def src(self, label):
        ct = self.result.results.add()
        ct.target.type = build_pb2.Target.SOURCE_FILE
        ct.target.source_file.name = label
        ct.target.source_file.location = "/ob/external/%s:1:1" % label
        return self

    def rule(self, label, rule_class="genrule", attrs=None, deps=(), config=TARGET):
        """attrs: {name: [labels]}. deps: [(label, configuration id)]; 0 for a source file."""
        ct = self.result.results.add(configuration_id=config)
        ct.target.type = build_pb2.Target.RULE
        rule = ct.target.rule
        rule.name = label
        rule.rule_class = rule_class
        for name, values in (attrs or {}).items():
            rule.attribute.add(
                name=name, type=build_pb2.Attribute.LABEL_LIST, string_list_value=values, explicitly_specified=True
            )
        for dep, dep_config in deps:
            rule.configured_rule_input.add(label=dep, configuration_id=dep_config)
        return self

    def graph(self):
        return graph_lib.Graph.from_cquery_result(self.result)


class ExecAttributeTest(unittest.TestCase):
    # With --notool_deps, cquery leaves exec dependencies out of configured_rule_input
    # but keeps source files, and attribute values still name both.

    def test_files_in_exec_attributes_are_dropped(self):
        graph = (
            _Result()
            .rule(
                "//pkg:gen",
                attrs={"srcs": ["@x//:in.c"], "tools": ["@x//:gen.sh", "@x//:tool"]},
                deps=[("@x//:in.c", 0), ("@x//:gen.sh", 0)],
            )
            .src("@x//:in.c")
            .src("@x//:gen.sh")
            .graph()
        )
        edges, files = graph.reachable(["//pkg:gen"])
        self.assertEqual(edges, {"//pkg:gen": set()})
        self.assertEqual(files, {"//pkg:gen": {"@x//:in.c"}})

    def test_exec_attributes_are_learned_per_rule_class(self):
        # //pkg:b has only files in `tools`, but genrule's `tools` names a tool elsewhere.
        # A different rule class with a `tools` attribute keeps its files.
        graph = (
            _Result()
            .rule("//pkg:a", attrs={"tools": ["@x//:tool"]})
            .rule("//pkg:b", attrs={"tools": ["@x//:b.sh"]}, deps=[("@x//:b.sh", 0)])
            .rule("//pkg:c", rule_class="my_rule", attrs={"tools": ["@x//:c.sh"]}, deps=[("@x//:c.sh", 0)])
            .src("@x//:b.sh")
            .src("@x//:c.sh")
            .graph()
        )
        _, files = graph.reachable(["//pkg:b", "//pkg:c"])
        self.assertEqual(files, {"//pkg:b": set(), "//pkg:c": {"@x//:c.sh"}})

    def test_file_also_in_a_target_attribute_is_kept(self):
        graph = (
            _Result()
            .rule(
                "//pkg:gen",
                attrs={"srcs": ["@x//:both.sh"], "tools": ["@x//:both.sh", "@x//:tool"]},
                deps=[("@x//:both.sh", 0)],
            )
            .src("@x//:both.sh")
            .graph()
        )
        _, files = graph.reachable(["//pkg:gen"])
        self.assertEqual(files, {"//pkg:gen": {"@x//:both.sh"}})

    def test_default_values_do_not_mark_an_attribute_exec(self):
        # --noimplicit_deps drops a default `malloc`; that does not make `malloc` an exec attribute.
        result = _Result().rule("//pkg:a", rule_class="cc_binary", attrs={})
        result.result.results[-1].target.rule.attribute.add(
            name="malloc", type=build_pb2.Attribute.LABEL, string_value="@x//:malloc", explicitly_specified=False
        )
        result.rule("//pkg:b", rule_class="cc_binary", attrs={"malloc": ["@x//:m.c"]}, deps=[("@x//:m.c", 0)]).src(
            "@x//:m.c"
        )
        _, files = result.graph().reachable(["//pkg:b"])
        self.assertEqual(files, {"//pkg:b": {"@x//:m.c"}})

    def test_deps_in_exec_configurations_are_not_followed(self):
        # Kept for output run without --notool_deps.
        graph = (
            _Result()
            .rule(
                "//pkg:bin",
                attrs={"deps": ["@x//:lib"], "tools": ["@x//:tool"]},
                deps=[("@x//:lib", TARGET), ("@x//:tool", EXEC)],
            )
            .rule("@x//:lib", deps=[("@x//:lib.c", 0)])
            .rule("@x//:tool", config=EXEC, deps=[("@x//:tool.c", 0)])
            .src("@x//:lib.c")
            .src("@x//:tool.c")
            .graph()
        )
        edges, files = graph.reachable(["//pkg:bin"])
        self.assertEqual(edges, {"//pkg:bin": {"@x//:lib"}, "@x//:lib": set()})
        self.assertEqual(files["@x//:lib"], {"@x//:lib.c"})


class RootTest(unittest.TestCase):
    def test_shorthand_roots(self):
        graph = _Result().rule("//packages/agent/linux:linux").graph()
        for root in ("//packages/agent/linux", "@@//packages/agent/linux", "@//packages/agent/linux:linux"):
            edges, _ = graph.reachable([root])
            self.assertEqual(list(edges), ["//packages/agent/linux:linux"], root)

    def test_unknown_root(self):
        with self.assertRaises(ValueError):
            _Result().graph().reachable(["//nope:nope"])


class LabelTest(unittest.TestCase):
    def test_labels(self):
        self.assertTrue(graph_lib.is_external("@zlib//:zlib"))
        self.assertTrue(graph_lib.is_external("@@gazelle++go_deps+x//:y"))
        self.assertFalse(graph_lib.is_external("//pkg:x"))
        self.assertFalse(graph_lib.is_external("@@//pkg:x"))
        self.assertEqual(graph_lib.package_of("@zlib//a/b:c"), "a/b")
        self.assertEqual(graph_lib.normalize_label("@zlib//:zlib"), "@zlib//:zlib")
        self.assertEqual(graph_lib.normalize_label("@zlib//a"), "@zlib//a:a")


if __name__ == "__main__":
    unittest.main()
