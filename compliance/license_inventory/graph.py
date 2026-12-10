"""Load `bazel cquery --output=streamed_proto` results into a dependency graph.

Only targets built for the target platform count: targets in exec (tool)
configurations are compilers, code generators and the like, which do not ship.
cquery gives each rule's inputs as unconfigured labels, so an
input is followed when any configured instance of it is in a target
configuration. A tool that is also built for the target is therefore kept.
"""

import collections

from compliance.license_inventory import cquery_proto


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


def _strip_location(location):
    # "/abs/path/file.c:1:1" -> "/abs/path/file.c"
    parts = location.rsplit(":", 2)
    if len(parts) == 3 and parts[1].isdigit() and parts[2].isdigit():
        return parts[0]
    return location


class Graph:
    """Rules and files reachable from the roots, in target configurations."""

    def __init__(self):
        # rule label -> list of input labels
        self.rule_inputs = collections.defaultdict(set)
        # rule label -> rule class
        self.rule_class = {}
        # source file label -> absolute path
        self.source_files = {}
        # generated file label -> generating rule label
        self.generated = {}
        # rule labels with at least one target-configuration instance
        self.target_rules = set()

    @classmethod
    def from_cquery_result(cls, data):
        graph = cls()
        tool_config_ids = {c["id"] for c in data.get("configurations", []) if c.get("isTool")}
        for result in data.get("results", []):
            target = result["target"]
            kind = target["type"]
            if kind == "SOURCE_FILE":
                sf = target["sourceFile"]
                graph.source_files[sf["name"]] = _strip_location(sf.get("location", ""))
            elif kind == "GENERATED_FILE":
                gf = target["generatedFile"]
                graph.generated[gf["name"]] = gf["generatingRule"]
            elif kind == "RULE":
                rule = target["rule"]
                name = rule["name"]
                graph.rule_class[name] = rule.get("ruleClass", "")
                if result.get("configurationId") in tool_config_ids:
                    continue
                graph.target_rules.add(name)
                graph.rule_inputs[name].update(rule.get("ruleInput", []))
        return graph

    @classmethod
    def from_cquery_file(cls, path):
        """Reads a saved `bazel cquery --output=streamed_proto` result."""
        with open(path, "rb") as f:
            return cls.from_cquery_result(cquery_proto.read_streamed(f))

    def reachable(self, roots):
        """Walk from roots. Returns (rule -> set of dep rules, rule -> set of source file labels)."""
        edges = {}
        files = {}
        todo = [r for r in roots if r in self.target_rules]
        missing = [r for r in roots if r not in self.target_rules]
        if missing:
            raise ValueError("roots not found in cquery output: %s" % ", ".join(missing))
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
