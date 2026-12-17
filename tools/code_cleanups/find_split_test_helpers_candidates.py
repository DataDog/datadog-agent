#!/usr/bin/env python3
"""Find Go packages whose non-test files are gated on the `test` build tag.

Gazelle puts every import of a library's non-_test.go files into the
go_library deps, whatever their //go:build line says. rules_go then drops the
gated files at compile time, so the Bazel graph shows test scaffolding as deps
of shipped libraries. This script lists those packages, ranked by how many
external imports the gated files add, and suggests a fix for each.

  find_split_test_helpers_candidates.py                  # ranked table of candidate packages
  find_split_test_helpers_candidates.py --json           # same, machine-readable
  find_split_test_helpers_candidates.py --show <dir>     # details for one package
  find_split_test_helpers_candidates.py --rdeps <dir>    # dirs with tests that import <dir>, directly or not

Run from the repository root. Pure static analysis of the git index: it does
not run Go, Bazel or gazelle.
"""

from __future__ import annotations

import argparse
import itertools
import json
import os
import re
import subprocess
import sys
from collections import defaultdict
from dataclasses import dataclass, field

REPO_PREFIX = "github.com/DataDog/datadog-agent"

_BUILD_RE = re.compile(r"^//go:build\s+(.+)$", re.M)
_TOKEN_RE = re.compile(r"\s*(\(|\)|&&|\|\||!|[A-Za-z0-9_.]+)")
_IMPORT_BLOCK_RE = re.compile(r"^import\s*\((.*?)^\)", re.M | re.S)
_IMPORT_LINE_RE = re.compile(r'^import\s+(?:([A-Za-z_][\w]*|\.|_)\s+)?"([^"]+)"', re.M)
_IMPORT_SPEC_RE = re.compile(r'^\s*(?:([A-Za-z_][\w]*|\.|_)\s+)?"([^"]+)"', re.M)
_PACKAGE_RE = re.compile(r"^package\s+(\w+)", re.M)
_TOPLEVEL_RE = re.compile(r"^(?:func|type|var|const)\s+([A-Z]\w*)", re.M)
_GROUP_RE = re.compile(r"^(?:var|const|type)\s*\((.*?)^\)", re.M | re.S)
_GROUP_NAME_RE = re.compile(r"^\s*([A-Z]\w*)\b", re.M)
_TOPLEVEL_ANY_RE = re.compile(r"^(?:func|type|var|const)\s+(\w+)", re.M)


def parse_constraint(expr: str):
    """Return (python_expr, idents) for a //go:build expression."""
    out, idents, pos = [], set(), 0
    expr = expr.split("//", 1)[0].strip()
    while pos < len(expr):
        m = _TOKEN_RE.match(expr, pos)
        if not m:
            raise ValueError(f"cannot parse build constraint: {expr!r}")
        tok = m.group(1)
        pos = m.end()
        if tok == "&&":
            out.append(" and ")
        elif tok == "||":
            out.append(" or ")
        elif tok == "!":
            out.append(" not ")
        elif tok in "()":
            out.append(tok)
        else:
            idents.add(tok)
            out.append(f"v[{tok!r}]")
    return "".join(out).strip(), idents


def classify_constraint(expr: str | None) -> str:
    """'requires' if the file builds only with `test`, 'excludes' if only without it, else ''."""
    if not expr:
        return ""
    py, idents = parse_constraint(expr)
    if "test" not in idents:
        return ""
    others = sorted(idents - {"test"})
    code = compile(py, "<constraint>", "eval")

    def satisfiable(test_value: bool) -> bool:
        for values in itertools.product((False, True), repeat=len(others)):
            v = dict(zip(others, values, strict=True))
            v["test"] = test_value
            if eval(code, {}, {"v": v}):  # noqa: S307 - expression built from our own tokens
                return True
        return False

    if not satisfiable(False):
        return "requires"
    if not satisfiable(True):
        return "excludes"
    return ""


def strip_comments(src: str) -> str:
    src = re.sub(r"/\*.*?\*/", "", src, flags=re.S)
    return re.sub(r"(?m)//.*$", "", src)


@dataclass
class GoFile:
    path: str
    is_test: bool
    package: str
    constraint: str  # "requires", "excludes" or ""
    imports: dict[str, str]  # import path -> explicit alias, "" when unaliased
    exported: set[str] = field(default_factory=set)
    toplevel: set[str] = field(default_factory=set)
    body: str = ""


def parse_go_file(path: str) -> GoFile | None:
    try:
        with open(path, encoding="utf-8", errors="replace") as f:
            src = f.read()
    except OSError:
        return None
    header = src.split("\npackage ", 1)[0]
    m = _BUILD_RE.search(header)
    constraint = classify_constraint(m.group(1)) if m else ""
    code = strip_comments(src)
    pm = _PACKAGE_RE.search(code)
    if not pm:
        return None
    imports: dict[str, str] = {}
    for block in _IMPORT_BLOCK_RE.findall(code):
        for alias, imp in _IMPORT_SPEC_RE.findall(block):
            imports[imp] = alias
    for alias, imp in _IMPORT_LINE_RE.findall(code):
        imports[imp] = alias
    exported = set(_TOPLEVEL_RE.findall(code))
    for group in _GROUP_RE.findall(code):
        exported.update(_GROUP_NAME_RE.findall(group))
    return GoFile(
        path=path,
        is_test=path.endswith("_test.go"),
        package=pm.group(1),
        constraint=constraint,
        imports=imports,
        exported=exported,
        toplevel=set(_TOPLEVEL_ANY_RE.findall(code)),
        body=code,
    )


def module_paths(root: str) -> dict[str, str]:
    """Map directory (relative, '' for root) -> module path, from go.mod files in git."""
    out = {}
    files = subprocess.run(
        ["git", "ls-files", "go.mod", "**/go.mod"], cwd=root, capture_output=True, text=True, check=True
    ).stdout.split()
    for gm in files:
        with open(os.path.join(root, gm), encoding="utf-8") as f:
            m = re.search(r"^module\s+(\S+)", f.read(), re.M)
        if m:
            out[os.path.dirname(gm)] = m.group(1)
    return out


def import_path_for(d: str, modules: dict[str, str]) -> str:
    probe = d
    while True:
        if probe in modules:
            rel = d[len(probe) :].lstrip("/")
            return modules[probe] + ("/" + rel if rel else "")
        if not probe:
            return REPO_PREFIX + "/" + d
        probe = os.path.dirname(probe)


def classify_import(imp: str) -> str:
    first = imp.split("/", 1)[0]
    if "." not in first:
        return "std"
    if imp == REPO_PREFIX or imp.startswith(REPO_PREFIX + "/"):
        return "internal"
    return "external"


@dataclass
class Candidate:
    dir: str
    importpath: str
    has_build: bool
    testonly: bool  # every non-test file is tagged: the package is itself scaffolding
    tagged: list[str]
    paired: list[str]
    added_external: list[str]
    added_internal: list[str]
    outside_users: dict[str, list[str]]  # tagged file -> importing files that use its symbols
    prod_users: list[str]  # tagged symbols referenced by this package's untagged non-test files
    fix: str

    def to_json(self):
        return self.__dict__


def suggest(c: Candidate) -> str:
    if c.testonly:
        return "none"  # nothing shipped here; fix the libraries that import it instead
    if c.prod_users:
        return "paired"  # library code calls a symbol that tagged files define
    if any(c.outside_users.values()):
        return "move"
    return "rename"


def analyze(root: str) -> tuple[list[Candidate], dict[str, set[str]]]:
    """Return the candidates and the reverse import graphs used by test_rdeps."""
    ls = subprocess.run(["git", "ls-files", "*.go"], cwd=root, capture_output=True, text=True, check=True)
    paths = [
        p
        for p in ls.stdout.split()
        if not re.search(r"(^|/)(vendor|testdata|node_modules)/", p) and not os.path.basename(p).startswith(("_", "."))
    ]
    modules = module_paths(root)
    by_dir: dict[str, list[GoFile]] = defaultdict(list)
    importers: dict[str, list[GoFile]] = defaultdict(list)
    for p in paths:
        gf = parse_go_file(os.path.join(root, p))
        if gf is None:
            continue
        gf.path = p
        by_dir[os.path.dirname(p)].append(gf)
        for imp in gf.imports:
            if imp.startswith(REPO_PREFIX) or "datadog-agent" in imp:
                importers[imp].append(gf)

    results = []
    for d, files in by_dir.items():
        lib = [f for f in files if not f.is_test]
        tagged = [f for f in lib if f.constraint == "requires"]
        if not tagged:
            continue
        rest = [f for f in lib if f.constraint != "requires"]
        rest_imports = set().union(*(f.imports for f in rest)) if rest else set()
        added = sorted(set().union(*(f.imports for f in tagged)) - rest_imports - {"C"})
        ip = import_path_for(d, modules)

        tagged_syms = set().union(*(f.toplevel for f in tagged)) - {"init", "main", "_"}
        rest_defs = set().union(*(f.toplevel for f in rest)) if rest else set()
        prod_users = sorted(
            s
            for s in tagged_syms - rest_defs
            if any(re.search(rf"\b{re.escape(s)}\b", f.body) for f in rest if f.constraint != "excludes")
        )
        # Symbols defined both in a tagged file and in an untagged one are a test/!test pair:
        # library code calls them, so neither rename nor move alone keeps it compiling.
        paired_syms = sorted(tagged_syms & set().union(*(f.toplevel for f in rest if f.constraint == "excludes")))
        prod_users = sorted(set(prod_users) | set(paired_syms))

        outside: dict[str, list[str]] = {}
        for t in tagged:
            users = []
            if t.exported:
                sym_re = None
                for imp_file in importers.get(ip, []):
                    if os.path.dirname(imp_file.path) == d:
                        continue
                    # Unaliased imports use the declared package name, not the last path element.
                    alias = imp_file.imports[ip] or t.package
                    if alias == "_":
                        continue
                    if alias == ".":
                        sym_re = re.compile(r"\b(" + "|".join(map(re.escape, sorted(t.exported))) + r")\b")
                    else:
                        sym_re = re.compile(
                            rf"\b{re.escape(alias)}\.(" + "|".join(map(re.escape, sorted(t.exported))) + r")\b"
                        )
                    if sym_re.search(imp_file.body):
                        users.append(imp_file.path)
            outside[t.path] = sorted(users)

        c = Candidate(
            dir=d,
            importpath=ip,
            has_build=os.path.exists(os.path.join(root, d, "BUILD.bazel")),
            testonly=not rest,
            tagged=sorted(f.path for f in tagged),
            paired=sorted(f.path for f in lib if f.constraint == "excludes"),
            added_external=[i for i in added if classify_import(i) == "external"],
            added_internal=[i for i in added if classify_import(i) == "internal"],
            outside_users=outside,
            prod_users=prod_users,
            fix="",
        )
        c.fix = suggest(c)
        results.append(c)

    def key(c: Candidate):
        importer_count = sum(len(v) for v in c.outside_users.values())
        return (-len(c.added_external), -len(c.added_internal), importer_count, c.dir)

    dir_of = {import_path_for(d, modules): d for d in by_dir}
    # Two reverse graphs: an import from a _test.go file ends the walk, since
    # building the importing package never compiles its _test.go files.
    reverse: dict[str, set[str]] = defaultdict(set)
    reverse_test: dict[str, set[str]] = defaultdict(set)
    for imp, files in importers.items():
        if imp in dir_of:
            for f in files:
                (reverse_test if f.is_test else reverse)[dir_of[imp]].add(os.path.dirname(f.path))
    has_tests = {d for d, files in by_dir.items() if any(f.is_test for f in files)}
    return sorted(results, key=key), (reverse, reverse_test, has_tests)


def test_rdeps(graphs: tuple[dict[str, set[str]], dict[str, set[str]], set[str]], d: str) -> list[str]:
    reverse, reverse_test, has_tests = graphs
    seen, todo = {d}, [d]
    while todo:
        for user in reverse.get(todo.pop(), ()):
            if user not in seen:
                seen.add(user)
                todo.append(user)
    hits = {x for x in seen if x in has_tests}
    for x in seen:
        hits |= reverse_test.get(x, set())
    return sorted(hits)


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--json", action="store_true", help="emit JSON")
    ap.add_argument("--show", metavar="DIR", help="details for one package directory")
    ap.add_argument("--rdeps", metavar="DIR", help="list dirs with tests that import DIR, transitively")
    ap.add_argument(
        "--fix", choices=["rename", "move", "paired", "none"], help="only list packages with this suggested fix"
    )
    ap.add_argument(
        "--all",
        action="store_true",
        help="include test-only packages, packages that add no deps, and packages without BUILD.bazel",
    )
    ap.add_argument("--limit", type=int, default=0, help="show at most N rows")
    args = ap.parse_args()

    root = subprocess.run(
        ["git", "rev-parse", "--show-toplevel"], capture_output=True, text=True, check=True
    ).stdout.strip()
    cands, graphs = analyze(root)

    if args.rdeps:
        for d in test_rdeps(graphs, args.rdeps.rstrip("/").removeprefix("./")):
            print(d)
        return 0

    if args.show:
        d = args.show.rstrip("/").removeprefix("./")
        match = [c for c in cands if c.dir == d]
        if not match:
            print(f"{d}: no non-test files that require the `test` tag", file=sys.stderr)
            return 1
        c = match[0]
        if args.json:
            print(json.dumps(c.to_json(), indent=2))
            return 0
        print(f"package     {c.dir}  ({c.importpath})")
        print(f"BUILD.bazel {'yes' if c.has_build else 'no (gazelle-excluded: nothing to fix in Bazel)'}")
        print(f"suggested   {c.fix}" + ("  (test-only package: every library file is tagged)" if c.testonly else ""))
        print("tagged files:")
        for t in c.tagged:
            users = c.outside_users.get(t, [])
            print(f"  {t}" + (f"  -- used by {len(users)} file(s) in other packages" if users else ""))
            for u in users:
                print(f"      {u}")
        if c.paired:
            print("`!test` counterparts:", *c.paired, sep="\n  ")
        if c.prod_users:
            print("symbols the library itself calls:", ", ".join(c.prod_users))
        print("imports only the tagged files add:")
        for i in c.added_external:
            print(f"  external  {i}")
        for i in c.added_internal:
            print(f"  internal  {i}")
        return 0

    if not args.all:
        cands = [c for c in cands if c.has_build and not c.testonly and (c.added_external or c.added_internal)]
    if args.fix:
        cands = [c for c in cands if c.fix == args.fix]
    if args.limit:
        cands = cands[: args.limit]
    if args.json:
        print(json.dumps([c.to_json() for c in cands], indent=2))
        return 0
    print(f"{'ext':>3} {'int':>3} {'users':>5}  {'fix':<8} package")
    for c in cands:
        users = sum(len(v) for v in c.outside_users.values())
        print(f"{len(c.added_external):>3} {len(c.added_internal):>3} {users:>5}  {c.fix:<8} {c.dir}")
    print(f"\n{len(cands)} packages", file=sys.stderr)
    return 0


if __name__ == "__main__":
    sys.exit(main())
