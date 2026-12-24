"""Conservative source discovery; the Go helper parses syntax without compiling Agent code."""

import json
import os
import subprocess
import tempfile
from collections import defaultdict
from pathlib import Path, PurePosixPath

MODULE = "github.com/DataDog/datadog-agent/"
ISSUES = "comp/healthplatform/issues/"
STORE = "comp/healthplatform/store/def"
RUNNER = "comp/healthplatform/runner/def"


class DiscoveryError(Exception):
    """Discovery could not inspect its inputs reliably."""


GO_PARSER = r'''
package main

import (
    "encoding/json"
    "fmt"
    "go/ast"
    "go/parser"
    "go/token"
    "os"
    "reflect"
    "strconv"
    "strings"
)

type M = map[string]any
var positions = token.NewFileSet()
var source []byte

func text(n ast.Node) string {
    if n == nil { return "" }
    start, end := positions.Position(n.Pos()).Offset, positions.Position(n.End()).Offset
    if start < 0 || end > len(source) { return "" }
    return string(source[start:end])
}

func expr(n ast.Expr) M {
    if n == nil { return nil }
    m := M{"kind":"other", "text":text(n), "line":positions.Position(n.Pos()).Line, "pos":int(n.Pos()), "end":int(n.End())}
    switch n := n.(type) {
    case *ast.Ident: m["kind"], m["name"] = "ident", n.Name
    case *ast.BasicLit:
        m["kind"] = "literal"
        if n.Kind == token.STRING { value, _ := strconv.Unquote(n.Value); m["value"] = value }
    case *ast.SelectorExpr: m["kind"], m["x"], m["name"] = "selector", expr(n.X), n.Sel.Name
    case *ast.CallExpr:
        m["kind"], m["x"] = "call", expr(n.Fun)
        args := []M{}; for _, a := range n.Args { args = append(args, expr(a)) }; m["args"] = args
    case *ast.UnaryExpr: m["kind"], m["x"], m["op"] = "unary", expr(n.X), n.Op.String()
    case *ast.StarExpr: m["kind"], m["x"] = "unary", expr(n.X)
    case *ast.ParenExpr: m["kind"], m["x"] = "paren", expr(n.X)
    case *ast.BinaryExpr: m["kind"], m["x"], m["y"], m["op"] = "binary", expr(n.X), expr(n.Y), n.Op.String()
    case *ast.IndexExpr: m["kind"], m["x"], m["y"] = "index", expr(n.X), expr(n.Index)
    case *ast.CompositeLit:
        m["kind"], m["x"] = "composite", expr(n.Type)
        elements := []M{}; for _, e := range n.Elts { elements = append(elements, expr(e)) }; m["elements"] = elements
    case *ast.KeyValueExpr: m["kind"], m["x"], m["y"] = "keyvalue", expr(n.Key), expr(n.Value)
    case *ast.ArrayType: m["kind"], m["x"] = "array", expr(n.Elt)
    case *ast.MapType: m["kind"], m["x"] = "map", expr(n.Value)
    case *ast.FuncLit: m["kind"] = "closure"
    }
    return m
}

func fieldTypes(list *ast.FieldList) M {
    result := M{}
    if list != nil { for _, field := range list.List { for _, name := range field.Names { result[name.Name] = expr(field.Type) } } }
    return result
}

func main() {
    var paths []string
    if err := json.NewDecoder(os.Stdin).Decode(&paths); err != nil { fmt.Fprintln(os.Stderr, err); os.Exit(1) }
    files := []M{}
    for _, path := range paths {
        var err error
        source, err = os.ReadFile(path)
        if err != nil { fmt.Fprintln(os.Stderr, err); os.Exit(1) }
        f, err := parser.ParseFile(positions, path, source, parser.ParseComments|parser.SkipObjectResolution)
        if err != nil { fmt.Fprintln(os.Stderr, err); os.Exit(1) }
        imports := M{}
        importPaths := []string{}
        for _, i := range f.Imports {
            p, _ := strconv.Unquote(i.Path.Value)
            importPaths = append(importPaths, p)
            parts := strings.Split(p, "/"); name := parts[len(parts)-1]
            if i.Name != nil { name = i.Name.Name }
            imports[name] = p
        }
        constraints := []string{}
        for _, group := range f.Comments { for _, c := range group.List {
            if strings.HasPrefix(c.Text, "//go:build ") { constraints = append(constraints, strings.TrimPrefix(c.Text, "//go:build ")) }
        } }
        decls := []M{}
        for _, d := range f.Decls {
            switch d := d.(type) {
            case *ast.GenDecl:
                var previous []ast.Expr
                for _, spec := range d.Specs {
                    switch spec := spec.(type) {
                    case *ast.ValueSpec:
                        values := spec.Values
                        if len(values) == 0 && d.Tok == token.CONST { values = previous }
                        previous = values
                        for i, name := range spec.Names {
                            value := M(nil); if i < len(values) { value = expr(values[i]) }
                            decls = append(decls, M{"kind":d.Tok.String(), "name":name.Name, "line":positions.Position(name.Pos()).Line, "value":value, "type":expr(spec.Type)})
                        }
                    case *ast.TypeSpec:
                        fields, fieldGroups := M{}, M{}
                        if s, ok := spec.Type.(*ast.StructType); ok {
                            fields = fieldTypes(s.Fields)
                            for _, field := range s.Fields.List {
                                if field.Tag == nil { continue }
                                tag, _ := strconv.Unquote(field.Tag.Value)
                                for _, name := range field.Names { fieldGroups[name.Name] = M{"group":reflect.StructTag(tag).Get("group"), "line":positions.Position(field.Pos()).Line, "text":text(field)} }
                            }
                        }
                        decls = append(decls, M{"kind":"type", "name":spec.Name.Name, "line":positions.Position(spec.Pos()).Line, "fields":fields, "field_groups":fieldGroups})
                    }
                }
            case *ast.FuncDecl:
                if d.Body == nil { continue }
                receiver, recv := "", ""
                if d.Recv != nil && len(d.Recv.List) > 0 {
                    r := d.Recv.List[0]; recv = strings.TrimPrefix(text(r.Type), "*")
                    if len(r.Names) > 0 { receiver = r.Names[0].Name }
                }
                expressions, calls, conditions, returns, assignments := []M{}, []M{}, []M{}, []M{}, []M{}
                regions, ranges, blocks, closures := []M{}, []M{}, []M{}, []M{}
                ast.Inspect(d.Body, func(n ast.Node) bool {
                    switch n := n.(type) {
                    case *ast.FuncLit:
                        closures = append(closures, M{"start":int(n.Pos()),"end":int(n.End())})
                    case ast.Expr: expressions = append(expressions, expr(n))
                    }
                    switch n := n.(type) {
                    case *ast.KeyValueExpr:
                        if key, ok := n.Key.(*ast.Ident); ok && key.Name == "OnStart" {
                            regions = append(regions, M{"start":int(n.Value.Pos()),"end":int(n.Value.End()),"role":"startup"})
                        }
                    case *ast.BlockStmt:
                        blocks = append(blocks, M{"start":int(n.Pos()),"end":int(n.End())})
                        for _, statement := range n.List {
                            if branch, ok := statement.(*ast.IfStmt); ok && len(branch.Body.List) > 0 {
                                if _, terminal := branch.Body.List[len(branch.Body.List)-1].(*ast.ReturnStmt); terminal {
                                    regions = append(regions, M{"start":int(branch.End()),"end":int(n.End()),"condition":expr(branch.Cond),"polarity":false,"role":"return_guard"})
                                }
                            }
                        }
                    case *ast.CallExpr: calls = append(calls, expr(n))
                    case *ast.IfStmt:
                        conditions = append(conditions, expr(n.Cond))
                        regions = append(regions, M{"start":int(n.Body.Pos()),"end":int(n.Body.End()),"condition":expr(n.Cond),"polarity":true,"role":"branch"})
                        if n.Else != nil { regions = append(regions, M{"start":int(n.Else.Pos()),"end":int(n.Else.End()),"condition":expr(n.Cond),"polarity":false,"role":"branch"}) }
                    case *ast.RangeStmt:
                        ranges = append(ranges, M{"start":int(n.Body.Pos()),"end":int(n.Body.End()),"key":expr(n.Key),"value":expr(n.Value),"source":expr(n.X)})
                    case *ast.SwitchStmt: if n.Tag != nil { conditions = append(conditions, expr(n.Tag)) }
                    case *ast.CaseClause: for _, e := range n.List { conditions = append(conditions, expr(e)) }
                    case *ast.ReturnStmt: if len(n.Results) > 0 { returns = append(returns, expr(n.Results[0])) }
                    case *ast.AssignStmt:
                        for i, lhs := range n.Lhs { if i < len(n.Rhs) { assignments = append(assignments, M{"lhs":expr(lhs),"rhs":expr(n.Rhs[i]),"define":n.Tok == token.DEFINE}) } }
                    case *ast.ValueSpec:
                        for i, name := range n.Names { value := M(nil); if i < len(n.Values) { value = expr(n.Values[i]) }; assignments = append(assignments, M{"lhs":expr(name),"rhs":value,"define":true}) }
                    }
                    return true
                })
                results := []M{}
                outerReturns, closureReturns := []M{}, []M{}
                for _, returned := range returns {
                    closureStart := 0
                    for _, closure := range closures {
                        start, end := closure["start"].(int), closure["end"].(int)
                        if start <= returned["pos"].(int) && returned["pos"].(int) < end && start > closureStart { closureStart = start }
                    }
                    returned["closure"] = closureStart
                    if closureStart == 0 { outerReturns = append(outerReturns, returned) } else { closureReturns = append(closureReturns, returned) }
                }
                paramOrder := []string{}
                if d.Type.Params != nil { for _, p := range d.Type.Params.List { for _, name := range p.Names { paramOrder = append(paramOrder, name.Name) } } }
                if d.Type.Results != nil { for _, r := range d.Type.Results.List { results = append(results, expr(r.Type)) } }
                decls = append(decls, M{"kind":"func", "name":d.Name.Name, "recv":recv, "receiver":receiver,
                    "line":positions.Position(d.Pos()).Line, "params":fieldTypes(d.Type.Params), "param_order":paramOrder, "results":results,
                    "expressions":expressions, "calls":calls, "conditions":conditions, "returns":outerReturns, "closure_returns":closureReturns, "assignments":assignments, "regions":regions, "ranges":ranges, "blocks":blocks, "closures":closures})
            }
        }
        files = append(files, M{"file":path, "package":f.Name.Name, "imports":imports, "import_paths":importPaths, "build_constraints":constraints, "decls":decls})
    }
    if err := json.NewEncoder(os.Stdout).Encode(files); err != nil { fmt.Fprintln(os.Stderr, err); os.Exit(1) }
}
'''


def _source_files(root):
    files = []
    selected = set()
    for directory in ("comp", "pkg", "cmd"):
        for path in sorted((root / directory).rglob("*.go")):
            relative = path.relative_to(root)
            if path.name.endswith(("_test.go", ".pb.go")) or any(
                part in {"mock", "mocks", "testdata", "vendor"} for part in relative.parts
            ):
                continue
            files.append(path)
            content = path.read_text(encoding="utf-8")
            if "healthplatform" in content or "ReportHealthIssue" in content or "SetIssueReporter" in content:
                selected.add(path.parent)
    return [path for path in files if path.parent in selected]


def parse_sources(root, paths):
    """Run a stdlib-only syntax parser in a temporary directory, outside Agent modules."""
    with tempfile.TemporaryDirectory(prefix="healthplatform-parser-") as directory:
        helper = Path(directory) / "main.go"
        helper.write_text(GO_PARSER, encoding="utf-8")
        environment = dict(os.environ, GOWORK="off", GO111MODULE="off", GOTOOLCHAIN="local")
        try:
            result = subprocess.run(
                ["go", "run", str(helper)],
                input=json.dumps([str(path) for path in paths]),
                text=True,
                capture_output=True,
                cwd=directory,
                env=environment,
                check=False,
                timeout=120,
            )
        except (OSError, subprocess.TimeoutExpired) as error:
            raise DiscoveryError(f"Go syntax parser could not run: {error}") from error
        if result.returncode:
            raise DiscoveryError(f"Go syntax parser failed: {result.stderr.strip()}")
        try:
            files = json.loads(result.stdout)
        except ValueError as error:
            raise DiscoveryError("Go syntax parser did not return valid JSON") from error
    for file in files:
        file["file"] = Path(file["file"]).relative_to(root).as_posix()
    return files


def _children(expression):
    if not expression:
        return
    yield expression
    for key in ("x", "y"):
        yield from _children(expression.get(key))
    for key in ("args", "elements"):
        for child in expression.get(key, []):
            yield from _children(child)


def _unique(items):
    return list({json.dumps(item, sort_keys=True): item for item in items}.values())


def _evidence(declaration, expression=None):
    line = expression["line"] if expression else declaration["line"]
    symbol = declaration.get("symbol", declaration["name"])
    result = {
        "file": declaration["file"],
        "symbol": symbol,
        "line": line,
        "reference": f"{declaration['file']}:{symbol}:{line}",
    }
    if expression:
        result["expression"] = expression["text"]
    return result


class SourceIndex:
    def __init__(self, files):
        self.files = {file["file"]: file for file in files}
        self.constants = defaultdict(list)
        self.types = {}
        self.functions = {}
        self.symbols = defaultdict(list)
        package_names = {str(PurePosixPath(file["file"]).parent): file["package"] for file in files}
        for file in files:
            for alias, imported in list(file["imports"].items()):
                actual = package_names.get(imported.removeprefix(MODULE))
                if actual and alias == imported.rsplit("/", 1)[-1] and actual != alias:
                    del file["imports"][alias]
                    file["imports"][actual] = imported
            package = str(PurePosixPath(file["file"]).parent)
            for declaration in file["decls"]:
                declaration.update(file=file["file"], package=package, imports=file["imports"])
                name = declaration["name"]
                if declaration["kind"] == "func":
                    declaration["symbol"] = f"{declaration['recv']}.{name}" if declaration["recv"] else name
                    key = _evidence(declaration)["reference"]
                    declaration["key"] = key
                    self.functions[key] = declaration
                    self.symbols[package, declaration["recv"], name].append(key)
                elif declaration["kind"] == "type":
                    self.types[package, name] = declaration
                else:
                    self.constants[package, name].append(declaration)
        self.edges = {}
        self.parents = defaultdict(set)
        for key, function in self.functions.items():
            targets = set()
            for call in function["calls"]:
                targets.update(self.targets(call["x"], function))
            self.edges[key] = targets
            for target in targets:
                self.parents[target].add(key)

    def _import(self, expression, context):
        if expression and expression["kind"] == "ident":
            return context["imports"].get(expression["name"], "").removeprefix(MODULE)
        return ""

    def constant(self, expression, context):
        if not expression:
            return []
        if expression["kind"] == "ident":
            return self.constants[context["package"], expression["name"]]
        if expression["kind"] == "selector":
            package = self._import(expression.get("x"), context)
            if package:
                return self.constants[package, expression["name"]]
        return []

    def values(self, expression, context, seen=frozenset()):
        if not expression or len(seen) > 12:
            return set()
        marker = (context["file"], expression["text"])
        if marker in seen:
            return set()
        seen = seen | {marker}
        kind = expression["kind"]
        if kind == "literal":
            return {expression["value"]} if "value" in expression else set()
        declarations = self.constant(expression, context)
        if declarations:
            return set().union(*(self.values(d["value"], d, seen) for d in declarations))
        if kind == "ident":
            return set().union(
                set(),
                *(
                    self.values(a["rhs"], context, seen)
                    for a in context.get("assignments", [])
                    if a["lhs"]["text"] == expression["text"]
                ),
            )
        if kind in {"unary", "paren"}:
            return self.values(expression["x"], context, seen)
        if kind == "binary" and expression.get("op") == "+":
            return {
                a + b
                for a in self.values(expression["x"], context, seen)
                for b in self.values(expression["y"], context, seen)
            }
        if kind == "call":
            return set().union(
                set(),
                *(
                    self.values(r, self.functions[t], seen)
                    for t in self.targets(expression["x"], context)
                    for r in self.functions[t]["returns"]
                ),
            )
        return set()

    def type_of(self, expression, context, depth=0):
        if not expression or depth > 8:
            return set()
        kind = expression["kind"]
        if kind in {"unary", "paren", "composite"}:
            return self.type_of(expression["x"], context, depth + 1)
        if kind == "ident":
            name = expression["name"]
            if name == context.get("receiver"):
                return {(context["package"], context["recv"])}
            if (context["package"], name) in self.types:
                return {(context["package"], name)}
            if name in context.get("params", {}):
                return self.type_of(context["params"][name], context, depth + 1)
            return set().union(
                set(),
                *(
                    self.type_of(a["rhs"], context, depth + 1)
                    for a in context.get("assignments", [])
                    if a["lhs"]["text"] == name
                ),
            )
        if kind == "selector":
            package = self._import(expression["x"], context)
            if package:
                return {(package, expression["name"])}
            result = set()
            for owner in self.type_of(expression["x"], context, depth + 1):
                declaration = self.types.get(owner)
                if declaration:
                    result.update(self.type_of(declaration["fields"].get(expression["name"]), declaration, depth + 1))
            return result
        if kind == "call":
            result = set()
            for target in self.targets(expression["x"], context, depth + 1):
                function = self.functions[target]
                if function["results"]:
                    result.update(self.type_of(function["results"][0], function, depth + 1))
            return result
        return set()

    def targets(self, expression, context, depth=0):
        if not expression or depth > 8:
            return set()
        kind = expression["kind"]
        if kind == "ident":
            direct = set(self.symbols[context["package"], "", expression["name"]])
            for assignment in context.get("assignments", []):
                if assignment["lhs"]["text"] == expression["text"]:
                    direct.update(self.targets(assignment["rhs"], context, depth + 1))
            return direct
        if kind in {"unary", "paren"}:
            return self.targets(expression["x"], context, depth + 1)
        if kind == "selector":
            package = self._import(expression["x"], context)
            if package:
                return set(self.symbols[package, "", expression["name"]])
            return set().union(
                set(),
                *(
                    set(self.symbols[package, receiver, expression["name"]])
                    for package, receiver in self.type_of(expression["x"], context, depth + 1)
                ),
            )
        return set()

    def closure(self, keys, reverse=False, package=None, depth=8):
        result = set(keys)
        frontier = set(keys)
        graph = self.parents if reverse else self.edges
        for _ in range(depth):
            frontier = {target for key in frontier for target in graph.get(key, ())} - result
            if package:
                frontier = {key for key in frontier if self.functions[key]["package"] == package}
            if not frontier:
                break
            result.update(frontier)
        return result

    def find(self, file, symbol):
        return [f for f in self.functions.values() if f["file"] == file and f["symbol"] == symbol]

    def method_calls(self, function, method, owner):
        result = []
        for call in function["calls"]:
            targets = [call["x"]]
            seen = set()
            while targets:
                target = targets.pop()
                if target["text"] in seen:
                    continue
                seen.add(target["text"])
                if target["kind"] == "ident":
                    targets.extend(
                        a["rhs"] for a in function["assignments"] if a["rhs"] and a["lhs"]["text"] == target["text"]
                    )
                if target["kind"] == "selector" and target["name"] == method:
                    if (owner, "Component") in self.type_of(target["x"], function):
                        result.append(call)
        return result


def _identities(index):
    identities = {}
    for (package, name), declarations in list(index.constants.items()):
        if not package.startswith(ISSUES) or not name.endswith("IssueType") or not name[0].isupper():
            continue
        prefix = name.removesuffix("IssueType")
        for declaration in declarations:
            types = index.values(declaration["value"], declaration)
            names = set().union(
                set(),
                *(index.values(d["value"], d) for d in index.constants[package, prefix + "IssueName"]),
            )
            ids = set().union(
                set(),
                *(index.values(d["value"], d) for d in index.constants[package, prefix + "IssueID"]),
            )
            if len(types) == len(names) == 1:
                issue_type, issue_name = next(iter(types)), next(iter(names))
                identities[package, issue_type] = {
                    "name": issue_name,
                    "type": issue_type,
                    "id_prefix": next(iter(ids)) if len(ids) == 1 else None,
                    "package": package,
                    "scope": [],
                    "declaration": _evidence(declaration),
                }
    return identities


def _function_evidence(index, keys, basis=None):
    result = [_evidence(index.functions[key]) for key in sorted(keys)]
    if basis:
        for evidence in result:
            evidence['basis'] = basis
    return result


class PayloadTrace:
    def __init__(self, index, identities):
        self.index = index
        self.identities = identities
        self.builders = defaultdict(set)
        self.unresolved = []

    def note_unresolved(self, expression, owner, reason, identity=True):
        evidence = _evidence(owner, expression)
        evidence['basis'] = reason
        self.unresolved.append((f"{reason}: {evidence['reference']} ({expression['text']})", evidence, identity))

    @staticmethod
    def block(owner, expression):
        containing = [b for b in owner.get('blocks', []) if b['start'] <= expression['pos'] < b['end']]
        return min(containing, key=lambda b: b['end'] - b['start']) if containing else None

    def binding(self, owner, expression):
        declarations = []
        for assignment in owner.get('assignments', []):
            lhs = assignment['lhs']
            block = self.block(owner, lhs)
            if (
                assignment.get('define')
                and lhs['text'] == expression['text']
                and lhs['pos'] <= expression['pos']
                and block
                and block['start'] <= expression['pos'] < block['end']
            ):
                declarations.append((block['end'] - block['start'], -lhs['pos'], lhs['pos']))
        return min(declarations)[2] if declarations else None

    @staticmethod
    def execution_scope(owner, expression):
        return max(
            (c['start'] for c in owner.get('closures', []) if c['start'] <= expression['pos'] < c['end']),
            default=0,
        )

    def dominates(self, owner, assignment, expression):
        block = self.block(owner, assignment['lhs'])
        return bool(
            block
            and block['start'] <= expression['pos'] < block['end']
            and assignment['lhs']['pos'] < expression['pos']
            and (not assignment['rhs'] or assignment['rhs']['end'] <= expression['pos'])
            and self.execution_scope(owner, assignment['lhs']) == self.execution_scope(owner, expression)
        )

    def reaching(self, owner, expression):
        binding = self.binding(owner, expression)
        assignments = [
            a
            for a in owner.get('assignments', [])
            if a['lhs']['text'] == expression['text']
            and a['lhs']['pos'] < expression['pos']
            and (not a['rhs'] or a['rhs']['end'] <= expression['pos'])
            and self.binding(owner, a['lhs']) == binding
        ]
        unconditional = [a['lhs']['pos'] for a in assignments if self.dominates(owner, a, expression)]
        cutoff = max(unconditional, default=-1)
        return [a for a in assignments if a['lhs']['pos'] >= cutoff]

    def bindings(self, call, caller, target, bindings):
        result = dict(bindings)
        for name, argument in zip(target['param_order'], call['args'], strict=False):
            result[target['key'], name] = (argument, caller, bindings)
        return result

    def origins(self, expression, owner, bindings, seen=frozenset()):
        if not expression or len(seen) > 18:
            return []
        marker = (owner.get('key', owner['file']), expression['pos'], expression['text'])
        if marker in seen:
            return []
        seen = seen | {marker}
        kind = expression['kind']
        if kind in {'unary', 'paren'}:
            return self.origins(expression['x'], owner, bindings, seen)
        if kind == 'ident':
            assignments = self.reaching(owner, expression)
            result = [
                origin for a in assignments if a['rhs'] for origin in self.origins(a['rhs'], owner, bindings, seen)
            ]
            if any(self.dominates(owner, a, expression) for a in assignments):
                return result
            bound = bindings.get((owner.get('key'), expression['name']))
            if bound:
                return result + self.origins(*bound, seen)
            declarations = self.index.constant(expression, owner)
            return result + [origin for d in declarations for origin in self.origins(d['value'], d, bindings, seen)]
        if kind == 'call':
            if expression['x']['text'] == 'append':
                return [origin for arg in expression['args'] for origin in self.origins(arg, owner, bindings, seen)]
            return [
                origin
                for key in self.index.targets(expression['x'], owner)
                for target in [self.index.functions[key]]
                for value in target['returns']
                for origin in self.origins(value, target, self.bindings(expression, owner, target, bindings), seen)
            ]
        if kind == 'index':
            return [
                origin
                for container, context, environment in self.origins(expression['x'], owner, bindings, seen)
                if container['kind'] == 'composite'
                for item in container.get('elements', [])
                for origin in self.origins(
                    item.get('y', item) if item['kind'] == 'keyvalue' else item, context, environment, seen
                )
            ]
        if kind == 'selector' and not self.index.constant(expression, owner):
            return [
                origin
                for container, context, environment in self.origins(expression['x'], owner, bindings, seen)
                if container['kind'] == 'composite'
                for item in container.get('elements', [])
                if item['kind'] == 'keyvalue' and item['x']['text'] == expression['name']
                for origin in self.origins(item['y'], context, environment, seen)
            ]
        declarations = self.index.constant(expression, owner)
        if declarations:
            return [origin for d in declarations for origin in self.origins(d['value'], d, bindings, seen)]
        return [(expression, owner, bindings)]

    def values(self, expression, owner, bindings=None, seen=frozenset()):
        bindings = bindings or {}
        if not expression or len(seen) > 18:
            return set()
        marker = (owner.get('key', owner['file']), expression['text'])
        if marker in seen:
            return set()
        seen = seen | {marker}
        if expression['kind'] == 'literal':
            return {expression['value']} if 'value' in expression else set()
        if expression['kind'] == 'binary' and expression.get('op') == '+':
            return {
                a + b
                for a in self.values(expression['x'], owner, bindings, seen)
                for b in self.values(expression['y'], owner, bindings, seen)
            }
        return set().union(
            set(),
            *(
                self.values(value, context, environment, seen)
                for value, context, environment in self.origins(expression, owner, bindings)
                if value is not expression or context is not owner
            ),
        )

    def payloads(self, expression, owner, bindings=None, seen=frozenset()):
        bindings = bindings or {}
        if not expression:
            return []
        marker = (owner.get('key', owner['file']), expression['pos'], expression['text'])
        if marker in seen or len(seen) > 24:
            self.note_unresolved(expression, owner, 'Unresolved recursive payload dependency')
            return []
        seen = seen | {marker}
        kind = expression['kind']
        if kind in {'unary', 'paren'}:
            return self.payloads(expression['x'], owner, bindings, seen)
        if kind == 'call':
            if expression['x']['text'] == 'append':
                return [p for arg in expression['args'] for p in self.payloads(arg, owner, bindings, seen)]
            if (
                expression['x']['text'] == 'make'
                and len(expression['args']) in {2, 3}
                and expression['args'][0]['kind'] == 'array'
                and expression['args'][0]['text'].startswith('[]')
                and expression['args'][1]['kind'] == 'literal'
                and expression['args'][1]['text'] == '0'
            ):
                return []
            targets = self.index.targets(expression['x'], owner)
            if not targets:
                self.note_unresolved(expression, owner, 'Unresolved payload-builder dispatch')
            result = []
            for target in targets:
                function = self.index.functions[target]
                environment = self.bindings(expression, owner, function, bindings)
                for returned in function['returns']:
                    for payload in self.payloads(returned, function, environment, seen):
                        payload['builders'].add(target)
                        result.append(payload)
            return result
        if kind == 'ident':
            if expression['name'] == 'nil':
                return []
            assignments = self.reaching(owner, expression)
            for assignment in assignments:
                if self.execution_scope(owner, assignment['lhs']) != self.execution_scope(owner, expression):
                    self.note_unresolved(
                        assignment['lhs'], owner, 'Unverified reaching definition across closure boundary'
                    )
            bases = [
                (payload, a['lhs']['pos'])
                for a in assignments
                if a['rhs']
                for payload in self.payloads(a['rhs'], owner, bindings, seen)
            ]
            if not any(self.dominates(owner, a, expression) for a in assignments):
                bound = bindings.get((owner.get('key'), expression['name']))
                if bound:
                    bases.extend((p, -1) for p in self.payloads(*bound, seen))
                elif expression['name'] in owner.get('params', {}):
                    incoming_count = len(bases)
                    position = owner['param_order'].index(expression['name'])
                    for parent in self.index.parents[owner['key']]:
                        caller = self.index.functions[parent]
                        for call in caller['calls']:
                            if owner['key'] in self.index.targets(call['x'], caller) and position < len(call['args']):
                                bases.extend(
                                    (p, -1) for p in self.payloads(call['args'][position], caller, bindings, seen)
                                )
                    if len(bases) == incoming_count:
                        self.note_unresolved(expression, owner, 'Unresolved payload parameter')
                else:
                    for declaration in self.index.constant(expression, owner):
                        bases.extend((p, -1) for p in self.payloads(declaration['value'], declaration, bindings, seen))
            for payload, defined_at in bases:
                payload['fields'] = dict(payload['fields'])
                writes = defaultdict(list)
                for assignment in owner.get('assignments', []):
                    lhs, rhs = assignment['lhs'], assignment['rhs']
                    if (
                        lhs['kind'] == 'selector'
                        and lhs['x']['text'] == expression['text']
                        and lhs['name'] in {'IssueName', 'IssueType', 'IssueID', 'Id'}
                        and defined_at < lhs['pos'] < expression['pos']
                        and rhs
                        and rhs['end'] <= expression['pos']
                        and self.binding(owner, lhs['x']) == self.binding(owner, expression)
                    ):
                        writes[lhs['name']].append(assignment)
                uncertain_identity = False
                for field, modifications in writes.items():
                    unconditional = [a for a in modifications if self.dominates(owner, a, expression)]
                    latest = max(unconditional, key=lambda a: a['lhs']['pos'], default=None)
                    conditional = [
                        a
                        for a in modifications
                        if (not latest or a['lhs']['pos'] > latest['lhs']['pos'])
                        and not self.dominates(owner, a, expression)
                    ]
                    if conditional:
                        payload['fields'].pop(field, None)
                        uncertain_identity |= field in {'IssueName', 'IssueType'}
                        for assignment in conditional:
                            self.note_unresolved(
                                assignment['lhs'],
                                owner,
                                'Unverified reaching field write',
                                identity=field in {'IssueName', 'IssueType'},
                            )
                    elif latest:
                        payload['fields'][field] = (latest['rhs'], owner, bindings)
                if uncertain_identity:
                    payload['fields'].pop('IssueName', None)
                    payload['fields'].pop('IssueType', None)
            return [payload for payload, _ in bases]
        if kind == 'composite':
            fields = {
                e['x']['text']: (e['y'], owner, bindings)
                for e in expression.get('elements', [])
                if e['kind'] == 'keyvalue'
            }
            if (
                'IssueName' in fields
                or 'IssueType' in fields
                or self.index.type_of(expression, owner)
                & {('github.com/DataDog/agent-payload/v5/healthplatform', 'Issue'), (RUNNER, 'IssueReport')}
            ):
                return [{'fields': fields, 'origin': (expression, owner), 'builders': set()}]
            if expression.get('x') and expression['x']['kind'] == 'array':
                return [p for item in expression['elements'] for p in self.payloads(item, owner, bindings, seen)]
        if kind == 'selector':
            self.note_unresolved(expression, owner, 'Unresolved payload field')
        return []

    def candidates(self, payload):
        names = self.values(*payload['fields']['IssueName']) if 'IssueName' in payload['fields'] else set()
        types = self.values(*payload['fields']['IssueType']) if 'IssueType' in payload['fields'] else set()
        return {
            key
            for key, identity in self.identities.items()
            if (identity['name'] in names or identity['type'] in types)
            and (not names or identity['name'] in names)
            and (not types or identity['type'] in types)
        }

    def alternatives(self, payloads):
        proven = []
        for payload in payloads:
            candidates = self.candidates(payload)
            proven.extend((candidate, payload) for candidate in candidates)
            if not candidates:
                expression, owner = payload['origin']
                self.note_unresolved(expression, owner, 'Unresolved payload identity')
        return proven + ([(None, None)] if not proven or any(item[2] for item in self.unresolved) else [])


def _site_predicates(function, site):
    result = []
    for region in function.get('regions', []):
        if 'condition' in region and region['start'] <= site['pos'] < region['end']:
            evidence = _evidence(function, region['condition'])
            evidence.update(polarity=region['polarity'], basis=region['role'])
            result.append(evidence)
    return _unique(result)


def _call_context(index, function, site, depth=6):
    predicates = _site_predicates(function, site)
    wiring = []
    sites = [(function, site)]
    frontier = [(function, frozenset({function['key']}))]
    for _ in range(depth):
        next_frontier = []
        for target, seen in frontier:
            for parent in sorted(index.parents[target['key']]):
                if parent in seen:
                    continue
                caller = index.functions[parent]
                if caller['package'] != function['package'] and not (
                    caller['package'] == 'pkg/clusteragent/admission'
                    and function['package'] == 'pkg/clusteragent/admission/probe'
                ):
                    continue
                calls = [c for c in caller['calls'] if target['key'] in index.targets(c['x'], caller)]
                for call in calls:
                    for predicate in _site_predicates(caller, call):
                        predicate['basis'] += f"; alternative caller path via {_evidence(caller, call)['reference']}"
                        predicates.append(predicate)
                    evidence = _evidence(caller, call)
                    evidence['basis'] = 'resolved caller; branch evidence is local to this call'
                    wiring.append(evidence)
                    sites.append((caller, call))
                next_frontier.append((caller, seen | {parent}))
        frontier = next_frontier
    return _unique(predicates), _unique(wiring), sites


def _config_gates(index, trace, predicates):
    result = []
    for predicate in predicates:
        functions = index.find(predicate['file'], predicate['symbol'])
        for function in functions:
            regions = [
                r
                for r in function.get('regions', [])
                if 'condition' in r
                and r['condition']['line'] == predicate['line']
                and r['condition']['text'] == predicate['expression']
            ]
            for region in regions:
                for expression in _children(region['condition']):
                    if (
                        expression['kind'] == 'call'
                        and expression['x'].get('name')
                        in {
                            'GetBool',
                            'IsConfigured',
                            'GetString',
                            'GetInt',
                            'GetFloat64',
                            'GetDuration',
                            'LookupEnv',
                            'Getenv',
                        }
                        and expression['args']
                    ):
                        keys = trace.values(expression['args'][0], function)
                        if keys:
                            result.append(
                                {
                                    'keys': sorted(keys),
                                    'expression': region['condition']['text'],
                                    'evidence': _evidence(function, region['condition']),
                                    'getter': expression['text'],
                                    'getter_evidence': _evidence(function, expression),
                                    'role': 'branch_predicate',
                                    'polarity': predicate['polarity'],
                                }
                            )
    return _unique(result)


def _global_gate(index, trace):
    result = []
    for function in index.find('comp/healthplatform/store/impl/store.go', 'NewComponent'):
        for region in function.get('regions', []):
            if region.get('role') == 'return_guard':
                predicates = [_evidence(function, region['condition']) | {'polarity': region['polarity']}]
                result.extend(
                    g for g in _config_gates(index, trace, predicates) if 'health_platform.enabled' in g['keys']
                )
    for gate in result:
        gate['role'] = 'store_activation'
    return result


def _base_path(mechanism, trigger, transport='in_process'):
    return {
        'mechanism': mechanism,
        'trigger': trigger,
        'transport': transport,
        'detection': [],
        'payload_builder': [],
        'report': [],
        'resolution': [],
        'registration': [],
        'wiring': [],
        'config_gates': [],
        'unresolved': [],
        '_scope': [],
    }


def _infrastructure(index, periodic):
    chain = [
        ('comp/healthplatform/issueregistry/impl/registry.go', 'NewComponent'),
        ('comp/healthplatform/issues/registry.go', 'Registry.RegisterModule'),
        ('comp/healthplatform/bundle.go', 'Bundle'),
        ('comp/healthplatform/bundle.go', 'bootstrapBuiltInHealthChecks'),
    ]
    if periodic:
        chain.extend(
            [
                ('comp/healthplatform/scheduler/impl/scheduler.go', 'scheduler.Schedule'),
                ('comp/healthplatform/scheduler/impl/scheduler.go', 'scheduler.tick'),
            ]
        )
    chain.extend(
        [
            ('comp/healthplatform/runner/impl/runner.go', 'runner.Run'),
            ('comp/healthplatform/runner/impl/runner.go', 'runner.toProto'),
            ('comp/healthplatform/store/impl/store.go', 'healthPlatformImpl.ReportIssue'),
        ]
    )
    found, missing = [], []
    for file, symbol in chain:
        functions = index.find(file, symbol)
        found.extend(f['key'] for f in functions)
        if not functions:
            missing.append(f'Infrastructure symbol unavailable: {file}:{symbol}')
    return found, missing


def _callback_payloads(index, trace, callback, owner):
    targets = {owner['key']} if callback['kind'] == 'closure' else index.targets(callback, owner)
    payloads = []
    for key in targets:
        function = index.functions[key]
        returned_values = function['closure_returns'] if callback['kind'] == 'closure' else function['returns']
        for returned in returned_values:
            if callback['kind'] == 'closure' and returned['closure'] != callback['pos']:
                continue
            payloads.extend(trace.payloads(returned, function))
    return payloads, targets


def _payload_evidence(index, path, payload):
    expression, owner = payload['origin']
    path['detection'].extend(_site_predicates(owner, expression))
    path['payload_builder'].extend(_function_evidence(index, payload['builders']))
    creation = _evidence(owner, expression)
    creation['basis'] = 'payload identity fields'
    path['payload_builder'].append(creation)
    for field in ('Id', 'IssueID'):
        if field in payload['fields']:
            value, context, _ = payload['fields'][field]
            path['_scope'].append({'expression': value['text'], 'evidence': _evidence(context, value)})
    path['unresolved'].append(
        f"Detection data dependencies beyond the recorded branch predicates are not proven: {_evidence(owner, expression)['reference']}"
    )


def _registrations(index, function):
    registrations = set()
    evidence, predicates = [], []
    for key, owner in index.functions.items():
        if owner['package'] != function['package'] or owner['name'] != 'Module' or owner['recv']:
            continue
        for call in owner['calls']:
            target = call['x']
            if (
                target['kind'] != 'selector'
                or target['name'] != 'ProvideComponentConstructor'
                or index._import(target['x'], owner) != 'pkg/util/fxutil'
            ):
                continue
            constructors = set().union(set(), *(index.targets(a, owner) for a in call['args']))
            for constructor in constructors:
                for producer in index.closure({constructor}, package=owner['package']):
                    context = index.functions[producer]
                    for returned in context['returns']:
                        if returned['kind'] != 'composite':
                            continue
                        for result_type in index.type_of(returned, context):
                            declaration = index.types.get(result_type)
                            if not declaration:
                                continue
                            for element in returned['elements']:
                                if element['kind'] != 'keyvalue':
                                    continue
                                field = declaration['field_groups'].get(element['x'].get('name'), {})
                                if field.get('group') != 'healthplatform_issue' or (
                                    function['package'],
                                    function['recv'],
                                ) not in index.type_of(element['y'], context):
                                    continue
                                registrations.update({key, constructor, producer})
                                evidence.extend([_evidence(declaration, field), _evidence(context, element)])
                                guards, _, _ = _call_context(index, context, returned)
                                predicates.extend(guards)
    return registrations, _unique(evidence), _unique(predicates)


def _builtins(index, identities, trace):
    paths, dynamic = defaultdict(list), []
    for function in index.functions.values():
        if function['name'] not in {'BuiltInStartupHealthCheck', 'BuiltInPeriodicHealthCheck'} or not function[
            'package'
        ].startswith(ISSUES):
            continue
        callbacks = [
            (index.functions[key], e['y'])
            for key in index.closure({function['key']}, package=function['package'])
            for e in index.functions[key]['expressions']
            if e['kind'] == 'keyvalue' and e['x']['text'] == 'Fn'
        ]
        periodic = function['name'] == 'BuiltInPeriodicHealthCheck'
        infrastructure, missing = _infrastructure(index, periodic)
        registrations, registration_evidence, registration_guards = _registrations(index, function)
        imported = any(
            call['x']['kind'] == 'selector'
            and call['x']['name'] == 'Module'
            and index._import(call['x']['x'], bundle) == function['package']
            for bundle in index.find('comp/healthplatform/bundle.go', 'Bundle')
            for call in bundle['calls']
        )
        for owner, callback in callbacks:
            trace.unresolved = []
            payloads, targets = _callback_payloads(index, trace, callback, owner)
            for candidate, payload in trace.alternatives(payloads):
                result = _base_path(
                    'health_check' if candidate and targets and registrations and imported else 'unknown',
                    'scheduler' if periodic else 'startup',
                )
                result['registration'] = [_evidence(function), _evidence(owner, callback)] + _function_evidence(
                    index, registrations
                )
                result['registration'].extend(registration_evidence + registration_guards)
                result['wiring'] = _function_evidence(
                    index, infrastructure, 'registration and execution infrastructure'
                )
                result['unresolved'] = list(missing)
                result['unresolved'].extend(
                    f"Conditional fx group registration is not evaluated: {guard['expression']} ({guard['reference']})"
                    for guard in registration_guards
                )
                result['unresolved'].extend(item[0] for item in trace.unresolved)
                result['wiring'].extend(item[1] for item in trace.unresolved)
                if payload:
                    _payload_evidence(index, result, payload)
                    result['payload_builder'].extend(_function_evidence(index, trace.builders[candidate]))
                    literal, producer = payload['origin']
                    predicates, wiring, _ = _call_context(index, producer, literal)
                    result['detection'].extend(predicates)
                    result['wiring'].extend(wiring)
                else:
                    result['unresolved'].append(
                        f"Unresolved callback output identity; no named issue is inferred: {_evidence(owner, callback)['reference']}"
                    )
                if not targets:
                    result['unresolved'].append(
                        f"Unresolved built-in callback dispatch: {_evidence(owner, callback)['reference']}"
                    )
                if not registrations or not imported:
                    result['unresolved'].append(
                        'Built-in callback found, but fx group registration and bundle wiring were not both established'
                    )
                for key in infrastructure:
                    f = index.functions[key]
                    result['report'].extend(_evidence(f, c) for c in index.method_calls(f, 'ReportIssue', STORE))
                    expected = (
                        'comp/healthplatform/scheduler/impl/scheduler.go'
                        if periodic
                        else 'comp/healthplatform/bundle.go'
                    )
                    if f['file'] == expected:
                        result['resolution'].extend(
                            _evidence(f, c) for c in index.method_calls(f, 'ResolveIssue', STORE)
                        )
                    if f['file'] == 'comp/healthplatform/bundle.go':
                        for call in f['calls']:
                            if (
                                call['x'].get('name') in {'Run', 'Schedule'}
                                and bool(call['x'].get('name') == 'Schedule') == periodic
                            ):
                                result['detection'].extend(_site_predicates(f, call))
                result['config_gates'] = _config_gates(
                    index, trace, result['detection'] + registration_guards
                ) + _global_gate(index, trace)
                result['unresolved'].append(
                    f"Configuration dependencies beyond the recorded branch guards are unverified: {_evidence(owner, callback)['reference']}"
                )
                if candidate:
                    paths[candidate].append(result)
                else:
                    dynamic.append((function, result))
    return paths, dynamic


def _trigger(index, sites):
    for function, site in sites:
        if any(
            r.get('role') == 'startup' and r['start'] <= site['pos'] < r['end'] for r in function.get('regions', [])
        ):
            return 'startup'
    if any(f['package'].startswith('pkg/collector/corechecks/') and f['name'] == 'Run' for f, _ in sites):
        return 'collector_exec'
    if any(f['name'] == 'CompleteFinalDogStatsDSerieFlush' for f, _ in sites):
        return 'component_event_timer'
    for function, _ in sites:
        if any(
            c['x'].get('name') in {'NewTicker', 'NewTimer', 'After'}
            and index._import(c['x'].get('x'), function) == 'time'
            for c in function['calls']
        ):
            return 'component_event_timer'
    if any(
        f['package'] == 'comp/core/autodiscovery/impl' and f['name'] == 'resolveTemplateForService' for f, _ in sites
    ):
        return 'component_event_timer'
    return 'unknown'


def _adapter(function):
    if function['file'] == 'pkg/collector/python/datadog_agent.go' and function['name'] == 'ReportIssue':
        return 'python_cgo'
    if function['file'] == 'comp/api/grpcserver/impl-agent/server.go' and function['name'] == 'ReportHealthIssue':
        return 'remote_grpc'
    return None


def _resolution(index, trace, candidate, reporter, scope):
    identity = trace.identities[candidate]
    evidence = []
    for function in index.functions.values():
        if function['package'] != reporter['package']:
            continue
        for call in index.method_calls(function, 'ResolveIssue', STORE):
            argument = call['args'][0]
            values = trace.values(argument, function)
            matches = any(
                value == identity['id_prefix'] or value.startswith((identity['id_prefix'] or '\0') + ':')
                for value in values
            )
            binding_evidence = []
            for loop in function.get('ranges', []):
                if (
                    not loop.get('value')
                    or loop['value']['text'] != argument['text']
                    or not loop['start'] <= call['pos'] < loop['end']
                ):
                    continue
                source = loop['source']
                if (
                    source['kind'] != 'call'
                    or source['x'].get('name') != 'GetActiveIssueIDsByIssueName'
                    or not source['args']
                ):
                    continue
                name = source['args'][0]
                if identity['name'] in trace.values(name, function):
                    matches = True
                    binding_evidence.append(_evidence(function, source))
                if name['kind'] == 'ident' and name['name'] in function['params']:
                    position = function['param_order'].index(name['name'])
                    for parent in index.parents[function['key']]:
                        caller = index.functions[parent]
                        for invocation in caller['calls']:
                            if (
                                function['key'] in index.targets(invocation['x'], caller)
                                and position < len(invocation['args'])
                                and identity['name'] in trace.values(invocation['args'][position], caller)
                            ):
                                matches = True
                                binding_evidence.append(_evidence(caller, invocation))
            if argument['kind'] == 'ident' and function['key'] == reporter['key']:
                # A local binding matches only inside the function that set the reported ID.
                matches = matches or any(item['expression'] == argument['text'] for item in scope)
            if argument['kind'] == 'selector':
                for item in scope:
                    if (
                        item['expression'] == argument['text']
                        and index.type_of(argument['x'], function) == index.type_of(argument['x'], reporter)
                        and index.type_of(argument['x'], function)
                    ):
                        matches = True
            if matches:
                evidence.extend(binding_evidence)
                evidence.append(_evidence(function, call))
    return _unique(evidence)


def _direct_paths(index, trace):
    paths, dynamic = defaultdict(list), []
    excluded = {
        'comp/healthplatform/runner/impl/runner.go',
        'comp/healthplatform/scheduler/impl/scheduler.go',
        'comp/healthplatform/bundle.go',
    }
    for function in index.functions.values():
        if function['file'] in excluded or '/noop' in function['file']:
            continue
        adapter = _adapter(function)
        reports = index.method_calls(function, 'ReportIssue', STORE)
        if adapter and not reports:
            reports = [c for c in function['calls'] if c['x'].get('name') == 'ReportIssue']
        calls = [('component_invoke', c) for c in reports] + [
            ('health_check', c) for c in index.method_calls(function, 'Run', RUNNER)
        ]
        for mechanism, call in calls:
            trace.unresolved = []
            if mechanism == 'health_check':
                payloads, _ = (
                    _callback_payloads(index, trace, call['args'][1], function)
                    if len(call['args']) > 1
                    else ([], set())
                )
            else:
                payloads = trace.payloads(call['args'][0], function) if call['args'] else []
            alternatives = trace.alternatives(payloads)
            predicates, wiring, sites = _call_context(index, function, call)
            for candidate, payload in alternatives:
                result = _base_path(
                    mechanism if candidate else 'unknown', _trigger(index, sites), adapter or 'in_process'
                )
                result['report'] = [_evidence(function, call)]
                result['detection'] = list(predicates)
                result['wiring'] = list(wiring)
                result['unresolved'].extend(item[0] for item in trace.unresolved)
                result['wiring'].extend(item[1] for item in trace.unresolved)
                if payload:
                    _payload_evidence(index, result, payload)
                    result['resolution'] = _resolution(index, trace, candidate, function, result['_scope'])
                    if not result['resolution']:
                        result['unresolved'].append(
                            f"No identity-linked resolution was established for {_evidence(function, call)['reference']}"
                        )
                else:
                    result['unresolved'].append(
                        f"Unresolved issue identity or payload-builder dispatch: {_evidence(function, call)['reference']}"
                    )
                result['config_gates'] = _config_gates(index, trace, result['detection']) + _global_gate(index, trace)
                if result['trigger'] == 'unknown':
                    result['unresolved'].append(
                        f"The event invoking {_evidence(function, call)['reference']} was not resolved"
                    )
                result['unresolved'].append(
                    f"Configuration dependencies beyond the recorded branch guards are unverified: {_evidence(function, call)['reference']}"
                )
                if mechanism == 'health_check':
                    chain, missing = _infrastructure(index, False)
                    result['wiring'].extend(
                        _function_evidence(
                            index, [k for k in chain if '/runner/' in k or '/store/' in k], 'runner transport'
                        )
                    )
                    result['unresolved'].extend(missing)
                    result['unresolved'].append('Direct runner calls do not establish scheduler/startup reconciliation')
                if function['package'] == 'pkg/collector/corechecks/gpu':
                    injection = index.find(function['file'], 'Check.SetIssueReporter') + index.find(
                        'comp/collector/collector/impl/internal/middleware/check_wrapper.go', 'NewCheckWrapper'
                    )
                    result['wiring'].extend(_evidence(f) | {'basis': 'collector reporter injection'} for f in injection)
                if adapter:
                    result['mechanism'], result['trigger'] = 'unknown', 'external'
                    result['detection'] = []
                    result['config_gates'] = _global_gate(index, trace)
                    result['unresolved'] = [
                        "This adapter receives an issue payload; the producer's identity, detection predicate, and reporting mechanism are outside this path"
                    ]
                    symbol = 'ResolveIssue' if adapter == 'python_cgo' else 'serverSecure.ResolveHealthIssue'
                    result['resolution'] = []
                    result['wiring'].extend(
                        _evidence(f) | {'basis': 'separate resolution adapter; producer lifecycle unverified'}
                        for f in index.find(function['file'], symbol)
                    )
                if candidate and not adapter:
                    paths[candidate].append(result)
                else:
                    dynamic.append((function, result))
    return paths, dynamic


def _record(index, identity, paths):
    mechanisms = {path['mechanism'] for path in paths} - {'unknown'}
    mechanism = 'mixed' if len(mechanisms) > 1 else next(iter(mechanisms), 'unknown')
    evidence = [identity.pop('declaration')] if 'declaration' in identity else []
    scope = []
    for path in paths:
        scope.extend(path.pop('_scope'))
        for field in ('detection', 'payload_builder', 'report', 'resolution', 'registration', 'wiring'):
            path[field] = _unique(path[field])
            evidence.extend(path[field])
        path['config_gates'] = _unique(path['config_gates'])
        evidence.extend(gate['evidence'] for gate in path['config_gates'])
    evidence.extend(item['evidence'] for item in scope)
    evidence = _unique(evidence)
    identity['scope'] = _unique(scope)
    files = {e['file'] for e in evidence}
    unresolved = _unique([u for path in paths for u in path['unresolved']])
    if not paths:
        unresolved.append('Identity found, but no reporting path could be established')
    return {
        'identity': identity,
        'mechanism': mechanism,
        'triggers': sorted({p['trigger'] for p in paths}) or ['unknown'],
        'transports': sorted({p['transport'] for p in paths}) or ['unknown'],
        'paths': paths,
        'build_constraints': [
            {'file': file, 'expression': expression}
            for file in sorted(files)
            if file in index.files
            for expression in index.files[file]['build_constraints']
        ],
        'evidence': evidence,
        'unresolved': unresolved,
    }


def discover(index):
    identities = _identities(index)
    trace = PayloadTrace(index, identities)
    for function in index.functions.values():
        if function['package'].startswith(ISSUES) and function['name'].startswith(('Build', 'build')):
            for returned in function['returns']:
                for payload in trace.payloads(returned, function):
                    if 'IssueType' in payload['fields']:
                        for candidate in trace.candidates(payload):
                            trace.builders[candidate].add(function['key'])
    paths, dynamic = _builtins(index, identities, trace)
    direct, unresolved = _direct_paths(index, trace)
    dynamic.extend(unresolved)
    for candidate, records in direct.items():
        paths[candidate].extend(records)
    records = [_record(index, dict(identity), paths[key]) for key, identity in sorted(identities.items())]
    for function, path in dynamic:
        identity = {'name': None, 'type': None, 'id_prefix': None, 'package': function['package'], 'scope': []}
        records.append(_record(index, identity, [path]))
    return records


def _transport_evidence(root, records):
    bridges = [
        ("pkg/collector/python/init.go", "initDatadogAgentModule", "set_report_issue_cb(rtloader, ReportIssue);"),
        ("rtloader/rtloader/api.cpp", "set_report_issue_cb", "void set_report_issue_cb("),
        ("rtloader/three/three.cpp", "Three::setReportIssueCb", "void Three::setReportIssueCb("),
        ("rtloader/common/builtins/datadog_agent.c", "_set_report_issue_cb", "void _set_report_issue_cb("),
        ("rtloader/common/builtins/datadog_agent.c", "report_issue", "cb_report_issue(check_name, report_json, &err);"),
    ]
    for record in records:
        if "python_cgo" not in record["transports"]:
            continue
        for file, symbol, anchor in bridges:
            source = root / file
            matches = []
            if source.is_file():
                matches = [
                    n for n, line in enumerate(source.read_text(encoding="utf-8").splitlines(), 1) if anchor in line
                ]
            if len(matches) != 1:
                record["unresolved"].append(f"C bridge anchor unavailable or ambiguous: {file}:{symbol}")
                continue
            evidence = {
                "file": file,
                "symbol": symbol,
                "line": matches[0],
                "reference": f"{file}:{symbol}:{matches[0]}",
                "expression": anchor,
                "basis": "C bridge source anchor; not a Go AST inference",
            }
            record["evidence"].append(evidence)
            record["paths"][0]["wiring"].append(evidence)


def classify_repository(root, issue=None, path=None):
    root = Path(root).resolve()
    if not (root / "go.mod").is_file() or not (root / "comp/healthplatform").is_dir():
        raise DiscoveryError("Run from the datadog-agent repository root")
    if not issue and not path:
        raise DiscoveryError("Provide an issue identity or a repository-relative source path")
    if path:
        selected = (root / path).resolve()
        if not selected.is_relative_to(root) or not selected.exists():
            raise DiscoveryError("--path must name an existing file or directory inside the repository")
        path = selected.relative_to(root).as_posix()
    try:
        files = parse_sources(root, _source_files(root))
    except (OSError, UnicodeError) as error:
        raise DiscoveryError(f"Could not read source inputs: {error}") from error
    records = discover(SourceIndex(files))
    _transport_evidence(root, records)
    if issue:
        query = issue.casefold()
        exact = [
            r
            for r in records
            if query
            in {r["identity"][k].casefold() for k in ("name", "type", "id_prefix") if r["identity"][k] is not None}
        ]
        records = exact or [
            r
            for r in records
            if any(
                query in r["identity"][k].casefold()
                for k in ("name", "type", "id_prefix")
                if r["identity"][k] is not None
            )
        ]
    if path:
        records = [
            r
            for r in records
            if path == "."
            or any(e["file"] == path or e["file"].startswith(path.rstrip("/") + "/") for e in r["evidence"])
        ]
    revision = subprocess.run(
        ["git", "-C", str(root), "rev-parse", "HEAD"], text=True, capture_output=True, check=False
    )
    status = subprocess.run(
        ["git", "-C", str(root), "status", "--porcelain"], text=True, capture_output=True, check=False
    )
    return {
        "schema_version": 1,
        "revision": {
            "commit": revision.stdout.strip() if revision.returncode == 0 else None,
            "dirty": bool(status.stdout) if status.returncode == 0 else None,
        },
        "build": {"mode": "all_source_variants", "constraints_evaluated": False},
        "query": {"issue": issue, "path": path},
        "status": "ambiguous" if len(records) > 1 else "matched" if records else "unknown",
        "candidates": records,
        "unresolved": [
            "Static discovery resolves local aliases, declared receiver types, and simple helper calls; dynamic interfaces and remote/Python producer code require inspection",
            "Source variants are indexed together; explicit build constraints, implicit filename OS/architecture restrictions, runtime configuration, and deployment reachability are not evaluated",
            "Built-in registration is recognized only as a healthplatform_issue fx group field returned by a Module() constructor that bundle.go lists; other registration routes are not traced",
        ]
        + (["No matching issue identity or reporting path was established"] if not records else []),
    }
