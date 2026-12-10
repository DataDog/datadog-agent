"""Load `bazel cquery` results (see CQUERY_FLAGS) into a dependency graph.

Only code built for the target platform counts. --notool_deps drops
dependencies in exec (tool) configurations: compilers, code generators and the
like, which do not ship. --noimplicit_deps drops implicit dependencies such as
toolchains, whose sysroot headers and runtimes would otherwise be reached from
every C/C++ rule. With --transitions, cquery lists each rule's configured
dependencies (`configured_rule_input`), so select() branches for other
platforms are not followed.

Source files have no configuration, so --notool_deps keeps a file listed in an
exec attribute (a genrule's `tools`, say). An attribute is treated as exec
when, for the same rule class, it names a label anywhere in the graph that
cquery left out as a tool dependency. Files that appear only in exec attributes
are dropped. A file in an attribute never seen naming a tool dependency is kept.
"""

import collections

from src.main.protobuf import analysis_v2_pb2
from src.main.protobuf import build_pb2

# Flags run_cquery passes so that the output has what this module reads.
CQUERY_FLAGS = ["--output=proto", "--transitions=lite", "--notool_deps", "--noimplicit_deps"]

_LABEL_ATTRIBUTE_TYPES = (build_pb2.Attribute.LABEL, build_pb2.Attribute.LABEL_LIST)


def is_external(label):
    """True for labels in other repositories than the main one."""
    return label.startswith("@") and not label.startswith(("@//", "@@//"))


def repo_of(label):
    """'@zlib//:zlib' -> '@zlib'. The main repository is ''."""
    if not is_external(label):
        return ""
    return label.split("//", 1)[0]


def package_of(label):
    """'@zlib//a/b:c' -> 'a/b'."""
    rest = label.split("//", 1)[1] if "//" in label else label
    return rest.split(":", 1)[0]


def normalize_label(label):
    """Writes a main-repository label the way cquery prints it: '@@//a/b' -> '//a/b:b'."""
    for prefix in ("@@//", "@//"):
        if label.startswith(prefix):
            label = "//" + label[len(prefix) :]
    if "//" in label and ":" not in label.split("//", 1)[1]:
        label += ":" + label.rstrip("/").rsplit("/", 1)[-1]
    return label


def _strip_location(location):
    # "/abs/path/file.c:1:1" -> "/abs/path/file.c"
    parts = location.rsplit(":", 2)
    if len(parts) == 3 and parts[1].isdigit() and parts[2].isdigit():
        return parts[0]
    return location


def _label_attributes(rule):
    """Maps each label in the rule's explicitly set label attributes to the attributes that hold it.

    Default values are implicit dependencies, which --noimplicit_deps leaves out.
    """
    attrs = collections.defaultdict(set)
    for attr in rule.attribute:
        if attr.type not in _LABEL_ATTRIBUTE_TYPES or not attr.explicitly_specified:
            continue
        values = list(attr.string_list_value)
        if attr.HasField("string_value"):
            values.append(attr.string_value)
        for value in values:
            attrs[value].add(attr.name)
    return attrs


class Graph:
    """Rules and files reachable from the roots, in target configurations."""

    def __init__(self):
        # rule label -> set of dependency labels (rules, generated or source files)
        self.rule_inputs = collections.defaultdict(set)
        # rule label -> rule class
        self.rule_class = {}
        # source file label -> absolute path
        self.source_files = {}
        # generated file label -> generating rule label
        self.generated = {}
        # rule labels with at least one target-configuration instance
        self.target_rules = set()
        # (rule class, attribute) pairs treated as exec, and the source files dropped for them
        self.exec_attributes = set()
        self.dropped_exec_files = set()

    @classmethod
    def from_cquery_result(cls, result):
        """Builds the graph from an analysis_v2_pb2.CqueryResult."""
        graph = cls()
        tool_configs = {c.id for c in result.configurations if c.is_tool}
        target_rules = []
        for ct in result.results:
            target = ct.target
            if target.type == build_pb2.Target.SOURCE_FILE:
                graph.source_files[target.source_file.name] = _strip_location(target.source_file.location)
            elif target.type == build_pb2.Target.GENERATED_FILE:
                graph.generated[target.generated_file.name] = target.generated_file.generating_rule
            elif target.type == build_pb2.Target.RULE:
                graph.rule_class[target.rule.name] = target.rule.rule_class
                if ct.configuration_id not in tool_configs:
                    target_rules.append(target.rule)

        # (rule class, attribute) pairs that name a dependency cquery dropped as a tool.
        # Attribute values are already resolved for the configuration, and explicit labels
        # are only missing from the configured inputs when they are exec dependencies.
        exec_attributes = graph.exec_attributes
        for rule in target_rules:
            configured = {dep.label for dep in rule.configured_rule_input if dep.configuration_id not in tool_configs}
            for label, names in _label_attributes(rule).items():
                if label not in configured and label not in graph.source_files:
                    exec_attributes.update((rule.rule_class, a) for a in names)

        for rule in target_rules:
            graph.target_rules.add(rule.name)
            attrs = _label_attributes(rule)
            inputs = graph.rule_inputs[rule.name]
            for dep in rule.configured_rule_input:
                if dep.configuration_id in tool_configs:
                    continue
                holders = attrs.get(dep.label)
                if (
                    dep.label in graph.source_files
                    and holders
                    and all((rule.rule_class, a) in exec_attributes for a in holders)
                ):
                    graph.dropped_exec_files.add(dep.label)
                    continue
                inputs.add(dep.label)
        return graph

    @classmethod
    def from_cquery_file(cls, path):
        """Reads a saved `bazel cquery` result, run with CQUERY_FLAGS."""
        result = analysis_v2_pb2.CqueryResult()
        with open(path, "rb") as f:
            result.ParseFromString(f.read())
        return cls.from_cquery_result(result)

    def reachable(self, roots):
        """Walk from roots. Returns (rule -> set of dep rules, rule -> set of source file labels)."""
        roots = [normalize_label(r) for r in roots]
        missing = [r for r in roots if r not in self.target_rules]
        if missing:
            raise ValueError("roots not found in cquery output: %s" % ", ".join(missing))
        edges = {}
        files = {}
        todo = list(roots)
        while todo:
            rule = todo.pop()
            if rule in edges:
                continue
            deps = set()
            srcs = set()
            for inp in self.rule_inputs.get(rule, ()):
                if inp in self.source_files:
                    srcs.add(inp)
                    continue
                dep = self.generated.get(inp, inp)
                if dep in self.target_rules and dep != rule:
                    deps.add(dep)
            edges[rule] = deps
            files[rule] = srcs
            todo.extend(d for d in deps if d not in edges)
        return edges, files


def reverse_edges(edges):
    reverse = collections.defaultdict(set)
    for rule, deps in edges.items():
        for dep in deps:
            reverse[dep].add(rule)
    return reverse


def lowest_internal_includers(edges, targets):
    """Map each target to the main-repo rules that reach it through external rules only.

    These are the lowest targets in our repository that pull in the external
    target. Each is reported on its own row.
    """
    reverse = reverse_edges(edges)
    result = {}
    for target in targets:
        includers = set()
        seen = {target}
        todo = [target]
        while todo:
            node = todo.pop()
            for parent in reverse.get(node, ()):
                if parent in seen:
                    continue
                seen.add(parent)
                if is_external(parent):
                    todo.append(parent)
                else:
                    includers.add(parent)
        result[target] = includers
    return result
