"""Verify CPython Bazel source lists stay in sync with pinned @cpython upstream build files."""

from __future__ import annotations

import argparse
import ast
import re
import sys
import xml.etree.ElementTree as ET
from dataclasses import dataclass
from pathlib import Path
from typing import Any

MSBUILD_NS = "http://schemas.microsoft.com/developer/msbuild/2003"

# Upstream PCbuild/*.vcxproj projects intentionally excluded from the Windows Bazel build.
WINDOWS_EXCLUDED_VCXPROJ: frozenset[str] = frozenset(
    {
        # Test and example extension modules.
        "_ctypes_test",
        "_testbuffer",
        "_testcapi",
        "_testclinic",
        "_testclinic_limited",
        "_testconsole",
        "_testembed",
        "_testimportmultiple",
        "_testinternalcapi",
        "_testlimitedcapi",
        "_testmultiphase",
        "_testsinglephase",
        "xxlimited",
        "xxlimited_35",
        # External libraries built by dedicated Bazel repositories.
        "liblzma",
        "openssl",
        "sqlite3",
        "tcl",
        "tk",
        # GUI, store, shell, and standalone py launcher binaries not shipped in the Agent.
        "_tkinter",
        "pylauncher",
        "pyshellext",
        "python_uwp",
        "pythonw_uwp",
        "pywlauncher",
        # Built in Bazel via :win_core + :win_getpath_noop rather than PC/config_minimal.c.
        "_freeze_module",
    }
)

# Exact external-dependency MSBuild sources replaced by Bazel dependencies (@zlib, @bzip2).
WINDOWS_EXTERNAL_MACRO_SRCS: dict[str, frozenset[str]] = {
    "pythoncore": frozenset(
        {
            "$(zlibDir)/adler32.c",
            "$(zlibDir)/compress.c",
            "$(zlibDir)/crc32.c",
            "$(zlibDir)/deflate.c",
            "$(zlibDir)/infback.c",
            "$(zlibDir)/inffast.c",
            "$(zlibDir)/inflate.c",
            "$(zlibDir)/inftrees.c",
            "$(zlibDir)/trees.c",
            "$(zlibDir)/uncompr.c",
            "$(zlibDir)/zutil.c",
        }
    ),
    "_bz2": frozenset(
        {
            "$(bz2Dir)/blocksort.c",
            "$(bz2Dir)/bzlib.c",
            "$(bz2Dir)/compress.c",
            "$(bz2Dir)/crctable.c",
            "$(bz2Dir)/decompress.c",
            "$(bz2Dir)/huffman.c",
            "$(bz2Dir)/randtable.c",
        }
    ),
}

# Upstream Modules/Setup.stdlib.in modules intentionally excluded from the Unix Bazel build.
UNIX_EXCLUDED_STDLIB_MODULES: frozenset[str] = frozenset(
    {
        # Test and example extension modules.
        "_ctypes_test",
        "_testbuffer",
        "_testcapi",
        "_testclinic",
        "_testclinic_limited",
        "_testexternalinspection",
        "_testimportmultiple",
        "_testinternalcapi",
        "_testlimitedcapi",
        "_testmultiphase",
        "_testsinglephase",
        "_xxtestfuzz",
        "xxlimited",
        "xxlimited_35",
        "xxsubtype",
        # Optional interactive, GUI, and dbm modules not shipped in the Agent.
        "_curses",
        "_curses_panel",
        "_dbm",
        "_gdbm",
        "_tkinter",
        "readline",
    }
)

_WINDOWS_STANDALONE_TARGETS: dict[str, tuple[str, str]] = {
    "python": ("win_python", "win_python_res"),
    "pythonw": ("win_pythonw", "win_pythonw_res"),
    "python3dll": ("win_python3dll_lib", "win_python3dll_res"),
    "venvlauncher": ("win_venvlauncher_bin", "win_venvlauncher_res"),
    "venvwlauncher": ("win_venvwlauncher_bin", "win_venvwlauncher_res"),
}

_REQUIRED_SRCS_VARS = frozenset(
    {
        "PARSER_SRCS",
        "OBJECT_SRCS",
        "PYTHON_SRCS",
        "MODULE_SRCS",
        "BUILTIN_MODULES",
        "FROZEN_MODULES",
        "SHARED_MODULES",
        "MACOS_SHARED_MODULES",
        "LIBMPDEC_SRCS",
        "LIBEXPAT_SRCS",
    }
)
_REQUIRED_WINDOWS_VARS = frozenset({"WINDOWS_CORE_SRCS", "WINDOWS_BUILTIN_MODULE_SRCS", "WINDOWS_SHARED_MODULES"})

_RULE_KINDS = frozenset(
    {"cc_library", "cc_binary", "cc_shared_library", "windows_rc", "expand_template", "cpython_shared_modules"}
)
_RULE_ATTRS = ("srcs", "src", "out", "template", "deps", "textual_hdrs", "modules", "target_compatible_with")
_VALID_CL_SUFFIXES = (".c", ".cpp", ".cc", ".cxx", ".S", ".asm")
_SETUP_SRC_SUFFIXES = (".c", ".C", ".m", ".cc", ".c++", ".cxx", ".cpp")
_SETUP_PAIR_FLAGS = frozenset({"-framework", "-Xcompiler", "-Xlinker", "-rpath", "--rpath", "-u"})

_AUTOCONF_GUARD_RE = re.compile(r"^@[A-Z0-9_]+@")
_SETUP_FLAG_RE = re.compile(r"^-[IDUCfFA-Zl]")
_SETUP_VAR_FLAG_RE = re.compile(r"^\$\([A-Za-z0-9_]+_(?:CFLAGS|INCLUDES|LIBS|LDFLAGS|RPATH)\)$")
_MAKEFILE_ASSIGN_RE = re.compile(r"^ *(?:(override|export)\s+)?([A-Za-z0-9_]+)\s*(\+=|::=|:=|\?=|!=|=)\s*(.*)$")
_MAKEFILE_REF_RE = re.compile(r"^\$\(([A-Za-z0-9_]+)\)$")
_AUTOCONF_TOKEN_RE = re.compile(r"^@[A-Z0-9_]+@$")
_MSBUILD_MACRO_RE = re.compile(r"^\$\([A-Za-z0-9_]+\)/")


class SyncInputError(Exception):
    """Raised when an input file is missing, unreadable, or malformed."""


@dataclass(frozen=True)
class SelectedList:
    """List expression concatenated with one or more Bazel select() dicts."""

    common: tuple[str, ...]
    branches: tuple[dict[str, tuple[str, ...]], ...] = ()

    def __add__(self, other: SelectedList | list[str]) -> SelectedList:
        if isinstance(other, list):
            return SelectedList(self.common + tuple(other), self.branches)
        if isinstance(other, SelectedList):
            return SelectedList(self.common + other.common, self.branches + other.branches)
        raise SyncInputError(f"unsupported concatenation with select(): {type(other).__name__}")

    def __radd__(self, other: list[str]) -> SelectedList:
        if isinstance(other, list):
            return SelectedList(tuple(other) + self.common, self.branches)
        raise SyncInputError(f"unsupported concatenation with select(): {type(other).__name__}")

    def all_items(self) -> list[str]:
        return [*self.common, *(item for d in self.branches for vals in d.values() for item in vals)]


def _read_text(path: Path) -> str:
    if not path.is_file():
        raise SyncInputError(f"missing required file: {path}")
    try:
        return path.read_text(encoding="utf-8")
    except OSError as exc:
        raise SyncInputError(f"cannot read {path}: {exc}") from exc


def _require_str_list(val: Any, label: str) -> list[str]:
    if not isinstance(val, list) or not all(isinstance(x, str) for x in val):
        raise SyncInputError(f"{label} must be a list of strings")
    return val


def _format_section(header: str, *groups: tuple[str, list[str]]) -> str | None:
    lines = [f"[{header}]"]
    for label, items in groups:
        if items:
            lines.append(f"  {label}:")
            lines.extend(f"    - {item}" for item in items)
    return "\n".join(lines) if len(lines) > 1 else None


def _format_diff(
    target: str,
    upstream: set[str],
    bazel: set[str],
    *,
    missing_label: str = "missing (in upstream, absent in Bazel)",
    stale_label: str = "stale (in Bazel, absent in upstream)",
) -> str | None:
    return _format_section(target, (missing_label, sorted(upstream - bazel)), (stale_label, sorted(bazel - upstream)))


def _bind_target(target: ast.AST, value: Any, env: dict[str, Any]) -> None:
    if isinstance(target, ast.Name):
        env[target.id] = value
    elif isinstance(target, ast.Tuple | ast.List):
        if not isinstance(value, tuple | list) or len(target.elts) != len(value):
            raise SyncInputError("mismatched tuple unpacking in Starlark comprehension")
        for sub_target, sub_value in zip(target.elts, value, strict=True):
            _bind_target(sub_target, sub_value, env)
    else:
        raise SyncInputError(f"unsupported comprehension target: {ast.dump(target)}")


def _eval_generators(
    generators: list[ast.comprehension], idx: int, elt: ast.AST, env: dict[str, Any], out: list[Any]
) -> None:
    if idx == len(generators):
        out.append(_eval_starlark(elt, env))
        return
    gen = generators[idx]
    for item in _eval_starlark(gen.iter, env):
        local = dict(env)
        _bind_target(gen.target, item, local)
        if all(_eval_starlark(cond, local) for cond in gen.ifs):
            _eval_generators(generators, idx + 1, elt, local, out)


def _eval_starlark(node: ast.AST, env: dict[str, Any]) -> Any:
    if isinstance(node, ast.Constant):
        return node.value
    if isinstance(node, ast.Name):
        if node.id not in env:
            raise SyncInputError(f"unresolved Starlark identifier: {node.id}")
        return env[node.id]
    if isinstance(node, ast.List):
        return [_eval_starlark(elt, env) for elt in node.elts]
    if isinstance(node, ast.Tuple):
        return tuple(_eval_starlark(elt, env) for elt in node.elts)
    if isinstance(node, ast.Dict):
        out: dict[Any, Any] = {}
        for k, v in zip(node.keys, node.values, strict=True):
            if k is None:
                raise SyncInputError("unsupported dict unpacking in Starlark")
            out[_eval_starlark(k, env)] = _eval_starlark(v, env)
        return out
    if isinstance(node, ast.BinOp) and isinstance(node.op, ast.Add):
        return _eval_starlark(node.left, env) + _eval_starlark(node.right, env)
    if isinstance(node, ast.Subscript):
        return _eval_starlark(node.value, env)[_eval_starlark(node.slice, env)]
    if isinstance(node, ast.Compare) and len(node.ops) == 1 and isinstance(node.ops[0], ast.NotEq):
        return _eval_starlark(node.left, env) != _eval_starlark(node.comparators[0], env)
    if isinstance(node, ast.ListComp):
        result: list[Any] = []
        _eval_generators(node.generators, 0, node.elt, env, result)
        return result
    if isinstance(node, ast.Call):
        if isinstance(node.func, ast.Name) and node.func.id == "select" and len(node.args) == 1:
            branches = _eval_starlark(node.args[0], env)
            if not isinstance(branches, dict):
                raise SyncInputError("select() argument must be a dict")
            return SelectedList(
                common=(),
                branches=({str(k): tuple(_require_str_list(v, f"select[{k!r}]")) for k, v in branches.items()},),
            )
        if isinstance(node.func, ast.Attribute):
            target = _eval_starlark(node.func.value, env)
            if node.func.attr == "format" and isinstance(target, str):
                args = [_eval_starlark(a, env) for a in node.args]
                kwargs = {kw.arg: _eval_starlark(kw.value, env) for kw in node.keywords if kw.arg}
                return target.format(*args, **kwargs)
            if node.func.attr == "items" and isinstance(target, dict) and not node.args:
                return list(target.items())
            if node.func.attr == "values" and isinstance(target, dict) and not node.args:
                return list(target.values())
    raise SyncInputError(f"unsupported Starlark expression: {ast.dump(node)}")


def _parse_starlark_ast(path: Path) -> ast.Module:
    try:
        return ast.parse(_read_text(path), filename=str(path))
    except SyntaxError as exc:
        raise SyncInputError(f"invalid Starlark syntax in {path}: {exc}") from exc


def load_bzl_vars(path: Path, required: frozenset[str], extra_env: dict[str, Any] | None = None) -> dict[str, Any]:
    tree = _parse_starlark_ast(path)
    env: dict[str, Any] = dict(extra_env or {})
    found: set[str] = set()
    for stmt in tree.body:
        if isinstance(stmt, ast.Assign) and len(stmt.targets) == 1 and isinstance(stmt.targets[0], ast.Name):
            name = stmt.targets[0].id
            if name in required:
                env[name] = _eval_starlark(stmt.value, env)
                found.add(name)
    if missing := sorted(required - found):
        raise SyncInputError(f"{path} missing required variables: {', '.join(missing)}")
    return env


def _extract_rule_call(call: ast.Call, env: dict[str, Any], rules: dict[str, dict[str, Any]]) -> None:
    if not isinstance(call.func, ast.Name) or call.func.id not in _RULE_KINDS:
        return
    kw_map = {kw.arg: kw.value for kw in call.keywords if kw.arg}
    if "name" not in kw_map:
        return
    try:
        name = _eval_starlark(kw_map["name"], env)
    except SyncInputError:
        return
    if not isinstance(name, str):
        return
    entry: dict[str, Any] = {"kind": call.func.id}
    for attr in _RULE_ATTRS:
        if attr in kw_map:
            try:
                entry[attr] = _eval_starlark(kw_map[attr], env)
            except SyncInputError:
                pass
    rules[name] = entry


def load_build_rules(path: Path, env: dict[str, Any]) -> dict[str, dict[str, Any]]:
    tree = _parse_starlark_ast(path)
    rules: dict[str, dict[str, Any]] = {}
    for stmt in tree.body:
        if not isinstance(stmt, ast.Expr):
            continue
        expr = stmt.value
        if isinstance(expr, ast.Call):
            _extract_rule_call(expr, env, rules)
        elif isinstance(expr, ast.ListComp) and len(expr.generators) == 1:
            gen = expr.generators[0]
            try:
                items = _eval_starlark(gen.iter, env)
            except SyncInputError:
                continue
            calls = (
                list(expr.elt.elts)
                if isinstance(expr.elt, ast.Tuple)
                else ([expr.elt] if isinstance(expr.elt, ast.Call) else [])
            )
            for item in items:
                local = dict(env)
                _bind_target(gen.target, item, local)
                for call in calls:
                    if isinstance(call, ast.Call):
                        _extract_rule_call(call, local, rules)
    return rules


def parse_vcxproj(path: Path) -> tuple[set[str], set[str], set[str]]:
    """Return (repo_cl_srcs, macro_cl_srcs, repo_rc_srcs) from an MSBuild .vcxproj file."""
    try:
        root = ET.fromstring(_read_text(path))
    except ET.ParseError as exc:
        raise SyncInputError(f"invalid XML in {path}: {exc}") from exc

    expected_root = f"{{{MSBUILD_NS}}}Project"
    if root.tag != expected_root:
        raise SyncInputError(f"unexpected XML root in {path}: {root.tag!r} (expected {expected_root!r})")

    ns = {"ms": MSBUILD_NS}
    cl_srcs: set[str] = set()
    macro_srcs: set[str] = set()
    rc_srcs: set[str] = set()

    cl_tag = f"{{{MSBUILD_NS}}}ClCompile"
    rc_tag = f"{{{MSBUILD_NS}}}ResourceCompile"

    def _walk(elem: ET.Element, trail: tuple[str, ...]) -> None:
        for child in elem:
            local_tag = child.tag.split("}", 1)[-1]
            cur = (*trail, local_tag)
            if child.tag in (cl_tag, rc_tag):
                if cur == ("Project", "ItemGroup", local_tag):
                    norm = _require_vcxproj_include(child, local_tag, path)
                    if child.tag == cl_tag:
                        if not norm.endswith(_VALID_CL_SUFFIXES):
                            raise SyncInputError(f"unsupported ClCompile source {norm!r} in {path}")
                        if (
                            "$(" in norm
                            and not norm.startswith("$(mpdecimalDir)/")
                            and not _MSBUILD_MACRO_RE.match(norm)
                        ):
                            raise SyncInputError(f"unsupported MSBuild macro path {norm!r} in {path}")
                        if _is_unconditionally_excluded(child, ns):
                            continue
                        if norm.startswith("../"):
                            cl_srcs.add(norm[3:])
                        elif norm.startswith("$(mpdecimalDir)/"):
                            cl_srcs.add("Modules/_decimal/" + norm[len("$(mpdecimalDir)/") :])
                        elif "$(" in norm:
                            macro_srcs.add(norm)
                        else:
                            cl_srcs.add(norm)
                    else:
                        if not norm.endswith(".rc") or "$(" in norm:
                            raise SyncInputError(f"unsupported ResourceCompile source {norm!r} in {path}")
                        if _is_unconditionally_excluded(child, ns):
                            continue
                        rc_srcs.add(norm[3:] if norm.startswith("../") else norm)
                elif cur in (
                    ("Project", "ItemDefinitionGroup", local_tag),
                    ("Project", "Target", "ItemGroup", local_tag),
                ):
                    if "Include" in child.attrib or "Remove" in child.attrib:
                        raise SyncInputError(f"unsupported source item <{local_tag}> at {'/'.join(cur)} in {path}")
                else:
                    raise SyncInputError(f"unsupported nested <{local_tag}> at {'/'.join(cur)} in {path}")
            else:
                _walk(child, cur)

    _walk(root, ("Project",))
    return cl_srcs, macro_srcs, rc_srcs


def _require_vcxproj_include(elem: ET.Element, tag: str, path: Path) -> str:
    raw = elem.attrib.get("Include")
    if raw is None or not raw.strip():
        raise SyncInputError(f"missing or empty Include attribute on <{tag}> in {path}")
    return raw.strip().replace("\\", "/")


def _is_unconditionally_excluded(elem: ET.Element, ns: dict[str, str]) -> bool:
    return any(
        not ex.attrib.get("Condition") and (ex.text or "").strip().lower() == "true"
        for ex in elem.findall("ms:ExcludedFromBuild", ns)
    )


def parse_makefile_vars(path: Path) -> tuple[dict[str, list[str]], dict[str, str]]:
    """Parse Makefile.pre.in assignments, tracking += and unsupported operators."""
    joined = re.sub(r"\\\r?\n", " ", _read_text(path))
    variables: dict[str, list[str]] = {}
    unsupported: dict[str, str] = {}
    for line in joined.splitlines():
        match = _MAKEFILE_ASSIGN_RE.match(line)
        if not match:
            continue
        prefix, name, op, rhs = match.group(1), match.group(2), match.group(3), match.group(4)
        if prefix or op not in ("=", "+="):
            unsupported[name] = f"{prefix} {op}".strip() if prefix else op
            continue
        tokens = rhs.split()
        if op == "=":
            variables[name] = tokens
        else:
            variables.setdefault(name, []).extend(tokens)
    return variables, unsupported


def expand_makefile_var(
    variables: dict[str, list[str]], unsupported: dict[str, str], name: str, *, _stack: tuple[str, ...] = ()
) -> list[str]:
    if name in unsupported:
        raise SyncInputError(f"Makefile.pre.in uses unsupported assignment {name} {unsupported[name]} ...")
    if name not in variables:
        raise SyncInputError(f"Makefile.pre.in missing required variable: {name}")
    if name in _stack:
        raise SyncInputError(f"cyclic Makefile variable expansion: {' -> '.join([*_stack, name])}")
    expanded: list[str] = []
    for token in variables[name]:
        ref = _MAKEFILE_REF_RE.match(token)
        if ref and (ref.group(1) in variables or ref.group(1) in unsupported):
            expanded.extend(expand_makefile_var(variables, unsupported, ref.group(1), _stack=(*_stack, name)))
        else:
            expanded.append(token)
    return expanded


def parse_setup_file(path: Path) -> dict[str, tuple[set[str], set[str]]]:
    """Parse Setup.bootstrap.in or Setup.stdlib.in into {mod: (c_srcs, special_tokens)}."""
    # Strip comments and blank lines before joining continuations, matching Modules/makesetup.
    uncommented = "\n".join(
        cleaned
        for raw_line in _read_text(path).splitlines()
        if (cleaned := re.sub(r"[ \t]*#.*", "", _AUTOCONF_GUARD_RE.sub("", raw_line.strip())).strip())
    )
    joined = re.sub(r"\\\n", " ", uncommented)
    modules: dict[str, tuple[set[str], set[str]]] = {}
    for line in joined.splitlines():
        if not line or line.startswith("*"):
            continue
        parts = line.split()
        mod = parts[0]
        if mod in modules:
            raise SyncInputError(f"duplicate module {mod!r} in {path}")
        srcs: set[str] = set()
        specials: set[str] = set()
        it = iter(parts[1:])
        for tok in it:
            if tok in _SETUP_PAIR_FLAGS:
                if next(it, None) is None:
                    raise SyncInputError(f"flag {tok!r} missing argument for module {mod!r} in {path}")
                continue
            if _SETUP_FLAG_RE.match(tok) or _SETUP_VAR_FLAG_RE.match(tok):
                continue
            if tok.endswith(_SETUP_SRC_SUFFIXES):
                srcs.add(tok if tok.startswith("Modules/") else f"Modules/{tok}")
            elif tok.endswith(".o") and not tok.startswith("/"):
                srcs.add(f"Modules/{Path(tok).stem}.c")
            elif (
                tok.endswith((".a", ".so", ".sl", ".def"))
                or (tok.startswith("/") and tok.endswith(".o"))
                or _AUTOCONF_TOKEN_RE.match(tok)
            ):
                specials.add(tok)
            else:
                raise SyncInputError(f"unsupported Setup token {tok!r} for module {mod!r} in {path}")
        if not srcs:
            raise SyncInputError(f"module {mod!r} in {path} has no sources")
        modules[mod] = (srcs, specials)
    if not modules:
        raise SyncInputError(f"no modules parsed from {path}")
    return modules


def _eval_freeze_str(node: ast.AST, str_env: dict[str, str]) -> str:
    if isinstance(node, ast.Constant) and isinstance(node.value, str):
        return node.value
    if isinstance(node, ast.JoinedStr):
        parts: list[str] = []
        for val in node.values:
            if isinstance(val, ast.Constant) and isinstance(val.value, str):
                parts.append(val.value)
            elif isinstance(val, ast.FormattedValue) and isinstance(val.value, ast.Name):
                ident = val.value.id
                if ident not in str_env:
                    raise SyncInputError(f"unresolved f-string variable {ident!r} in freeze_modules.py")
                parts.append(str_env[ident])
            else:
                raise SyncInputError(f"unsupported f-string expression in freeze_modules.py: {ast.dump(val)}")
        return "".join(parts)
    raise SyncInputError(f"unsupported FROZEN spec node in freeze_modules.py: {ast.dump(node)}")


def parse_freeze_modules(path: Path, cpython_root: Path) -> set[tuple[str, str]]:
    """Parse Tools/build/freeze_modules.py FROZEN specs into {(frozen_id, rel_py_path)}."""
    try:
        tree = ast.parse(_read_text(path), filename=str(path))
    except SyntaxError as exc:
        raise SyncInputError(f"invalid Python syntax in {path}: {exc}") from exc

    str_env: dict[str, str] = {"OS_PATH": "posixpath"}
    frozen_node: ast.AST | None = None
    for stmt in tree.body:
        if isinstance(stmt, ast.Assign) and len(stmt.targets) == 1 and isinstance(stmt.targets[0], ast.Name):
            name = stmt.targets[0].id
            if name == "FROZEN":
                frozen_node = stmt.value
            elif isinstance(stmt.value, ast.Constant) and isinstance(stmt.value.value, str):
                str_env[name] = stmt.value.value
            elif (
                isinstance(stmt.value, ast.Call)
                and isinstance(stmt.value.func, ast.Attribute)
                and stmt.value.func.attr == "join"
                and len(stmt.value.args) >= 2
                and isinstance(stmt.value.args[0], ast.Name)
                and stmt.value.args[0].id == "ROOT_DIR"
                and all(isinstance(a, ast.Constant) and isinstance(a.value, str) for a in stmt.value.args[1:])
            ):
                str_env[name] = "/".join(a.value for a in stmt.value.args[1:])  # type: ignore[union-attr]

    if not isinstance(frozen_node, ast.List):
        raise SyncInputError(f"{path} missing top-level FROZEN list")

    seen: dict[str, str] = {}
    for entry in frozen_node.elts:
        if not (isinstance(entry, ast.Tuple) and len(entry.elts) == 2 and isinstance(entry.elts[1], ast.List)):
            raise SyncInputError(f"malformed FROZEN section entry in {path}")
        for spec_node in entry.elts[1].elts:
            _expand_frozen_spec(_eval_freeze_str(spec_node, str_env), cpython_root, seen)

    if not seen:
        raise SyncInputError(f"no frozen modules parsed from {path}")
    return set(seen.items())


def _expand_frozen_spec(spec: str, cpython_root: Path, seen: dict[str, str]) -> None:
    frozenid, _, remainder = spec.partition(":")
    _, _, pyfile = remainder.partition("=")
    frozenid, pyfile = frozenid.strip(), pyfile.strip()

    if frozenid.startswith("<") and frozenid.endswith(">"):
        inner = frozenid[1:-1]
        if inner.endswith(".**.*"):
            pkg, include_children, recursive = inner[:-5], True, True
        elif inner.endswith(".*"):
            pkg, include_children, recursive = inner[:-2], True, False
        else:
            pkg, include_children, recursive = inner, False, False

        pkg_dir = cpython_root / "Lib" / Path(*pkg.split("."))
        init_file = pkg_dir / "__init__.py"
        if not init_file.is_file():
            raise SyncInputError(f"frozen package {pkg!r} missing {init_file}")
        seen.setdefault(pkg, init_file.relative_to(cpython_root).as_posix())
        if include_children:
            _collect_frozen_submodules(pkg, pkg_dir, cpython_root, recursive, seen)
        return

    if frozenid in seen:
        if pyfile and pyfile != seen[frozenid]:
            raise SyncInputError(f"conflicting frozen source for {frozenid!r}: {pyfile!r} vs {seen[frozenid]!r}")
        return
    seen[frozenid] = pyfile.replace("\\", "/") if pyfile else f"Lib/{frozenid.replace('.', '/')}.py"


def _collect_frozen_submodules(
    pkg: str, pkg_dir: Path, cpython_root: Path, recursive: bool, seen: dict[str, str]
) -> None:
    for entry in sorted(pkg_dir.iterdir(), key=lambda p: p.name):
        if entry.name == "__pycache__":
            continue
        if entry.is_file() and entry.suffix == ".py" and entry.name != "__init__.py":
            seen.setdefault(f"{pkg}.{entry.stem}", entry.relative_to(cpython_root).as_posix())
        elif entry.is_dir() and (entry / "__init__.py").is_file():
            sub_pkg = f"{pkg}.{entry.name}"
            seen.setdefault(sub_pkg, (entry / "__init__.py").relative_to(cpython_root).as_posix())
            if recursive:
                _collect_frozen_submodules(sub_pkg, entry, cpython_root, True, seen)


def _require_rule_attr(rules: dict[str, dict[str, Any]], name: str, attr: str = "srcs") -> Any:
    if name not in rules or attr not in rules[name]:
        raise SyncInputError(f"cpython.BUILD.bazel missing rule {name!r} with attribute {attr!r}")
    return rules[name][attr]


def _require_rule_str_list(rules: dict[str, dict[str, Any]], name: str, attr: str = "srcs") -> list[str]:
    val = _require_rule_attr(rules, name, attr)
    if attr in ("src", "out", "template"):
        if not isinstance(val, str):
            raise SyncInputError(f"rule {name!r} attribute {attr!r} must be a string")
        return [val]
    return _require_str_list(val, f"rule {name!r} attribute {attr!r}")


def _check_duplicates(label: str, items: list[str], errors: list[str]) -> None:
    seen: set[str] = set()
    dups = sorted({item for item in items if item in seen or seen.add(item)})  # type: ignore[func-returns-value]
    if msg := _format_section(label, ("duplicate entries", dups)):
        errors.append(msg)


def _check_windows(
    cpython_root: Path,
    win_vars: dict[str, Any],
    build_rules: dict[str, dict[str, Any]],
    errors: list[str],
    all_listed_files: set[str],
) -> None:
    pcbuild_dir = cpython_root / "PCbuild"
    if not pcbuild_dir.is_dir():
        raise SyncInputError(f"missing PCbuild directory: {pcbuild_dir}")
    all_vcxproj = {p.stem for p in pcbuild_dir.glob("*.vcxproj")}
    if not all_vcxproj:
        raise SyncInputError(f"no .vcxproj files found in {pcbuild_dir}")

    win_shared: dict[str, dict[str, Any]] = win_vars["WINDOWS_SHARED_MODULES"]
    if not isinstance(win_shared, dict) or not win_shared:
        raise SyncInputError("WINDOWS_SHARED_MODULES must be a non-empty dict")

    handled = {"pythoncore", *_WINDOWS_STANDALONE_TARGETS, *win_shared}
    if msg := _format_section(
        "windows: PCbuild/*.vcxproj coverage",
        (
            "unhandled upstream .vcxproj",
            [f"PCbuild/{p}.vcxproj" for p in sorted(all_vcxproj - handled - WINDOWS_EXCLUDED_VCXPROJ)],
        ),
        ("stale allowlist entries (absent upstream)", sorted(WINDOWS_EXCLUDED_VCXPROJ - all_vcxproj)),
        ("redundant allowlist entries (already built)", sorted(WINDOWS_EXCLUDED_VCXPROJ & handled)),
    ):
        errors.append(msg)

    win_libpython_deps = set(_require_rule_str_list(build_rules, "win_libpython", attr="deps"))
    if msg := _format_section(
        "windows: win_libpython deps",
        ("missing required deps", sorted({":win_core", ":win_frozen", ":win_getpath"} - win_libpython_deps)),
    ):
        errors.append(msg)

    core_cl_list = (
        _require_rule_str_list(build_rules, "win_core")
        + _require_rule_str_list(build_rules, "win_builtin_modules")
        + _require_rule_str_list(build_rules, "win_core_with_defines")
        + _require_rule_str_list(build_rules, "win_getpath")
        + _require_rule_str_list(build_rules, "win_frozen")
    )
    _check_duplicates("windows: pythoncore", core_cl_list, errors)
    core_rc = set(_require_rule_str_list(build_rules, "win_libpython_res", attr="src"))
    all_listed_files.update(core_cl_list)
    all_listed_files.update(core_rc)

    targets: dict[str, tuple[set[str], set[str]]] = {"pythoncore": (set(core_cl_list), core_rc)}
    for proj, (code_rule, rc_rule) in _WINDOWS_STANDALONE_TARGETS.items():
        cl_list = _require_rule_str_list(build_rules, code_rule)
        rc_list = _require_rule_str_list(build_rules, rc_rule, attr="src")
        _check_duplicates(f"windows: {proj}", cl_list, errors)
        all_listed_files.update(cl_list)
        all_listed_files.update(rc_list)
        targets[proj] = (set(cl_list), set(rc_list))

    for mod, cfg in sorted(win_shared.items()):
        if not isinstance(cfg, dict):
            raise SyncInputError(f"WINDOWS_SHARED_MODULES[{mod!r}] must be a dict")
        mod_srcs = _require_str_list(cfg.get("srcs"), f"WINDOWS_SHARED_MODULES[{mod!r}]['srcs']")
        _check_duplicates(f"windows: {mod}", mod_srcs, errors)
        rule_srcs = _require_rule_str_list(build_rules, f"win_module_{mod}_lib")
        if diff := _format_diff(
            f"windows: win_module_{mod}_lib vs WINDOWS_SHARED_MODULES", set(mod_srcs), set(rule_srcs)
        ):
            errors.append(diff)
        rc_list = _require_rule_str_list(build_rules, f"win_module_{mod}_res", attr="src")
        all_listed_files.update(mod_srcs)
        all_listed_files.update(rc_list)
        targets[mod] = (set(mod_srcs), set(rc_list))

    if msg := _format_section(
        "windows: external macro allowlist",
        ("stale target entries (not built in Bazel)", sorted(set(WINDOWS_EXTERNAL_MACRO_SRCS) - set(targets))),
    ):
        errors.append(msg)

    for proj, (bazel_cl, bazel_rc) in sorted(targets.items()):
        vcxproj_path = pcbuild_dir / f"{proj}.vcxproj"
        if not vcxproj_path.is_file():
            errors.append(f"[windows: {proj}]\n  missing upstream project file: PCbuild/{proj}.vcxproj")
            continue
        up_cl, up_macros, up_rc = parse_vcxproj(vcxproj_path)
        if diff := _format_diff(
            f"windows: {proj} (external macro ClCompile)",
            up_macros,
            set(WINDOWS_EXTERNAL_MACRO_SRCS.get(proj, frozenset())),
            missing_label="unallowlisted MSBuild macro sources (in upstream, absent in WINDOWS_EXTERNAL_MACRO_SRCS)",
            stale_label="stale allowlisted MSBuild macro sources (absent upstream)",
        ):
            errors.append(diff)
        if diff := _format_diff(f"windows: {proj} (ClCompile)", up_cl, bazel_cl):
            errors.append(diff)
        if diff := _format_diff(f"windows: {proj} (ResourceCompile)", up_rc, bazel_rc):
            errors.append(diff)


def _check_makefile_obj_group(
    variables: dict[str, list[str]],
    unsupported: dict[str, str],
    mf_var: str,
    target_label: str,
    bazel_srcs: set[str],
    errors: list[str],
    *,
    allow_autoconf: bool = False,
    allowed_specials: frozenset[str] = frozenset(),
) -> None:
    tokens = expand_makefile_var(variables, unsupported, mf_var)
    if not tokens:
        raise SyncInputError(f"Makefile.pre.in variable {mf_var} expanded to empty list")
    upstream_c: set[str] = set()
    unexpected: list[str] = []
    seen_specials: set[str] = set()
    for tok in tokens:
        if tok.endswith(".o"):
            upstream_c.add(tok[:-2] + ".c")
        elif tok in allowed_specials:
            seen_specials.add(tok)
        elif allow_autoconf and _AUTOCONF_TOKEN_RE.match(tok):
            continue
        else:
            unexpected.append(tok)

    if msg := _format_section(
        target_label,
        (f"unexpected non-.o tokens in {mf_var}", sorted(unexpected)),
        (f"stale expected tokens no longer in {mf_var}", sorted(allowed_specials - seen_specials)),
    ):
        errors.append(msg)
    if diff := _format_diff(target_label, upstream_c, bazel_srcs):
        errors.append(diff)


def _check_unix_makefile(
    cpython_root: Path,
    srcs_vars: dict[str, Any],
    build_rules: dict[str, dict[str, Any]],
    errors: list[str],
    all_listed_files: set[str],
) -> None:
    mf_vars, mf_unsupported = parse_makefile_vars(cpython_root / "Makefile.pre.in")

    for var_name, mf_var, specials in (
        ("PARSER_SRCS", "PARSER_OBJS", frozenset()),
        ("OBJECT_SRCS", "OBJECT_OBJS", frozenset({"@PERF_TRAMPOLINE_OBJ@"})),
        ("LIBMPDEC_SRCS", "LIBMPDEC_OBJS", frozenset()),
        ("LIBEXPAT_SRCS", "LIBEXPAT_OBJS", frozenset()),
    ):
        srcs_list = _require_str_list(srcs_vars[var_name], var_name)
        _check_duplicates(f"unix: {var_name}", srcs_list, errors)
        all_listed_files.update(srcs_list)
        _check_makefile_obj_group(
            mf_vars,
            mf_unsupported,
            mf_var,
            f"unix: {var_name} vs {mf_var}",
            set(srcs_list),
            errors,
            allowed_specials=specials,
        )

    for rule_name, var_name in (("libmpdec", "LIBMPDEC_SRCS"), ("expat", "LIBEXPAT_SRCS")):
        rule_srcs = _require_rule_str_list(build_rules, rule_name)
        if diff := _format_diff(f"unix: {rule_name} vs {var_name}", set(srcs_vars[var_name]), set(rule_srcs)):
            errors.append(diff)

    python_srcs = _require_str_list(srcs_vars["PYTHON_SRCS"], "PYTHON_SRCS")
    module_srcs = _require_str_list(srcs_vars["MODULE_SRCS"], "MODULE_SRCS")
    core_with_defines = _require_rule_str_list(build_rules, "core_with_defines")
    for label, lst in (
        ("PYTHON_SRCS", python_srcs),
        ("MODULE_SRCS", module_srcs),
        ("core_with_defines", core_with_defines),
    ):
        _check_duplicates(f"unix: {label}", lst, errors)
    all_listed_files.update([*python_srcs, *module_srcs, *core_with_defines])

    if msg := _format_section(
        "unix: PYTHON_SRCS vs core_with_defines",
        ("duplicate sources", sorted(set(python_srcs) & set(core_with_defines))),
    ):
        errors.append(msg)
    if "Python/dynload_shlib.c" not in core_with_defines:
        errors.append("[unix: core_with_defines]\n  missing Python/$(DYNLOADFILE) source: Python/dynload_shlib.c")

    python_combined = set(python_srcs) | {
        s for s in core_with_defines if s.startswith("Python/") and s != "Python/dynload_shlib.c"
    }
    _check_makefile_obj_group(
        mf_vars,
        mf_unsupported,
        "PYTHON_OBJS",
        "unix: PYTHON_SRCS + core_with_defines vs PYTHON_OBJS",
        python_combined,
        errors,
        allow_autoconf=True,
        allowed_specials=frozenset({"Python/$(DYNLOADFILE)"}),
    )

    config_c_out = _require_rule_str_list(build_rules, "config_c", attr="out")[0]
    all_listed_files.add(_require_rule_str_list(build_rules, "config_c", attr="template")[0])
    _check_makefile_obj_group(
        mf_vars,
        mf_unsupported,
        "MODULE_OBJS",
        "unix: MODULE_SRCS + config_c vs MODULE_OBJS",
        set(module_srcs) | {config_c_out},
        errors,
    )

    hacl_sha2_srcs = _require_rule_str_list(build_rules, "hacl_sha2")
    _check_duplicates("unix: hacl_sha2", hacl_sha2_srcs, errors)
    all_listed_files.update(hacl_sha2_srcs)
    _check_makefile_obj_group(
        mf_vars,
        mf_unsupported,
        "LIBHACL_SHA2_OBJS",
        "unix: hacl_sha2 vs LIBHACL_SHA2_OBJS",
        set(hacl_sha2_srcs),
        errors,
    )

    # Verify Unix core select() branches and target attribution against LIBRARY_OBJS_OMIT_FROZEN / LIBRARY_OBJS.
    core_srcs_val = _require_rule_attr(build_rules, "core", attr="srcs")
    if not isinstance(core_srcs_val, SelectedList) or len(core_srcs_val.branches) != 1:
        raise SyncInputError("rule 'core' srcs must combine unconditional sources with one platform select()")
    all_listed_files.update(s for s in core_srcs_val.all_items() if not s.startswith(":"))

    expected_core_common = (
        set(srcs_vars["PARSER_SRCS"]) | set(srcs_vars["OBJECT_SRCS"]) | set(python_srcs) | set(module_srcs)
    )
    if diff := _format_diff(
        "unix: core unconditional srcs vs srcs.bzl", expected_core_common, set(core_srcs_val.common)
    ):
        errors.append(diff)

    expected_core_branches = {
        "@platforms//os:aix": (":config_c",),
        "@platforms//os:macos": (":config_c",),
        "//conditions:default": (":config_c", "Python/asm_trampoline.S"),
    }
    actual_core_branches = {k: tuple(sorted(v)) for k, v in core_srcs_val.branches[0].items()}
    if actual_core_branches != expected_core_branches:
        errors.append(
            f"[unix: core select() branches]\n  expected: {expected_core_branches}\n  actual:   {actual_core_branches}"
        )

    for rule_name, req_deps in (
        ("core", {":builtin_modules", ":core_with_defines"}),
        ("libpython", {":core", ":frozen", ":getpath"}),
    ):
        actual_deps = set(_require_rule_str_list(build_rules, rule_name, attr="deps"))
        if msg := _format_section(f"unix: {rule_name} deps", ("missing required deps", sorted(req_deps - actual_deps))):
            errors.append(msg)

    getpath_srcs = _require_rule_str_list(build_rules, "getpath")
    frozen_srcs = _require_rule_str_list(build_rules, "frozen")
    all_listed_files.update([*getpath_srcs, *frozen_srcs])
    if diff := _format_diff("unix: getpath srcs", {"Modules/getpath.c"}, set(getpath_srcs)):
        errors.append(diff)
    if diff := _format_diff("unix: frozen srcs", {"Python/frozen.c"}, set(frozen_srcs)):
        errors.append(diff)

    lib_omit_frozen_bazel = (
        set(core_srcs_val.common) | {config_c_out} | (set(core_with_defines) - {"Python/dynload_shlib.c"})
    )
    lib_specials = frozenset({"_MODOBJS_", "@PERF_TRAMPOLINE_OBJ@", "Python/$(DYNLOADFILE)"})
    _check_makefile_obj_group(
        mf_vars,
        mf_unsupported,
        "LIBRARY_OBJS_OMIT_FROZEN",
        "unix: core + core_with_defines vs LIBRARY_OBJS_OMIT_FROZEN",
        lib_omit_frozen_bazel,
        errors,
        allow_autoconf=True,
        allowed_specials=lib_specials,
    )
    _check_makefile_obj_group(
        mf_vars,
        mf_unsupported,
        "LIBRARY_OBJS",
        "unix: libpython vs LIBRARY_OBJS",
        lib_omit_frozen_bazel | set(getpath_srcs) | set(frozen_srcs),
        errors,
        allow_autoconf=True,
        allowed_specials=lib_specials,
    )


def _check_unix_setup_and_frozen(
    cpython_root: Path,
    srcs_vars: dict[str, Any],
    build_rules: dict[str, dict[str, Any]],
    errors: list[str],
    all_listed_files: set[str],
) -> None:
    boot_up = parse_setup_file(cpython_root / "Modules" / "Setup.bootstrap.in")
    builtin_bzl: dict[str, list[str]] = srcs_vars["BUILTIN_MODULES"]
    if not isinstance(builtin_bzl, dict) or not builtin_bzl:
        raise SyncInputError("BUILTIN_MODULES must be a non-empty dict")
    if diff := _format_diff("unix: BUILTIN_MODULES vs Setup.bootstrap.in", set(boot_up), set(builtin_bzl)):
        errors.append(diff)
    expected_builtin_all: set[str] = set()
    for mod, srcs in sorted(builtin_bzl.items()):
        mod_srcs = _require_str_list(srcs, f"BUILTIN_MODULES[{mod!r}]")
        _check_duplicates(f"unix: BUILTIN_MODULES[{mod}]", mod_srcs, errors)
        all_listed_files.update(mod_srcs)
        expected_builtin_all.update(mod_srcs)
        if mod in boot_up:
            up_srcs, up_specials = boot_up[mod]
            if up_specials:
                errors.append(f"[unix: Setup.bootstrap.in {mod}]\n  unhandled tokens: {sorted(up_specials)}")
            if diff := _format_diff(f"unix: BUILTIN_MODULES[{mod}]", up_srcs, set(mod_srcs)):
                errors.append(diff)
    if diff := _format_diff(
        "unix: builtin_modules rule vs BUILTIN_MODULES",
        expected_builtin_all,
        set(_require_rule_str_list(build_rules, "builtin_modules")),
    ):
        errors.append(diff)

    stdlib_up = parse_setup_file(cpython_root / "Modules" / "Setup.stdlib.in")
    shared_bzl: dict[str, dict[str, Any]] = srcs_vars["SHARED_MODULES"]
    macos_bzl: dict[str, dict[str, Any]] = srcs_vars["MACOS_SHARED_MODULES"]
    if not isinstance(shared_bzl, dict) or not isinstance(macos_bzl, dict):
        raise SyncInputError("SHARED_MODULES and MACOS_SHARED_MODULES must be dicts")
    if msg := _format_section(
        "unix: SHARED_MODULES vs MACOS_SHARED_MODULES", ("duplicate modules", sorted(set(shared_bzl) & set(macos_bzl)))
    ):
        errors.append(msg)

    # Verify SHARED_MODULES and MACOS_SHARED_MODULES reach their cpython_shared_modules targets.
    if _require_rule_attr(build_rules, "common_modules", attr="modules") != shared_bzl:
        errors.append("[unix: common_modules]\n  modules attribute does not match SHARED_MODULES")
    if _require_rule_attr(build_rules, "macos_modules", attr="modules") != macos_bzl:
        errors.append("[unix: macos_modules]\n  modules attribute does not match MACOS_SHARED_MODULES")
    macos_compat = _require_rule_str_list(build_rules, "macos_modules", attr="target_compatible_with")
    if macos_compat != ["@platforms//os:macos"]:
        errors.append(
            f"[unix: macos_modules]\n  target_compatible_with expected ['@platforms//os:macos'], got {macos_compat}"
        )

    unix_shared = {**shared_bzl, **macos_bzl}
    if msg := _format_section(
        "unix: Setup.stdlib.in module coverage",
        ("unhandled upstream modules", sorted(set(stdlib_up) - set(unix_shared) - UNIX_EXCLUDED_STDLIB_MODULES)),
        ("stale Bazel modules (absent in Setup.stdlib.in)", sorted(set(unix_shared) - set(stdlib_up))),
        ("stale allowlist entries (absent in Setup.stdlib.in)", sorted(UNIX_EXCLUDED_STDLIB_MODULES - set(stdlib_up))),
        ("redundant allowlist entries (already built)", sorted(UNIX_EXCLUDED_STDLIB_MODULES & set(unix_shared))),
    ):
        errors.append(msg)

    for mod, cfg in sorted(unix_shared.items()):
        if not isinstance(cfg, dict) or "srcs" not in cfg:
            raise SyncInputError(f"Unix shared module {mod!r} missing 'srcs'")
        raw_srcs = cfg["srcs"]
        if mod not in stdlib_up:
            all_listed_files.update(
                raw_srcs.all_items()
                if isinstance(raw_srcs, SelectedList)
                else _require_str_list(raw_srcs, f"unix:{mod}")
            )
            continue

        up_srcs, up_specials = stdlib_up[mod]
        if isinstance(raw_srcs, SelectedList):
            mod_all = raw_srcs.all_items()
            _check_duplicates(f"unix: {mod}", mod_all, errors)
            all_listed_files.update(mod_all)
            if mod == "_ctypes" and "@MODULE__CTYPES_MALLOC_CLOSURE@" in up_specials:
                expected_sel = {
                    "@platforms//os:macos": ("Modules/_ctypes/malloc_closure.c",),
                    "//conditions:default": (),
                }
                if len(raw_srcs.branches) != 1 or raw_srcs.branches[0] != expected_sel:
                    errors.append(
                        f"[unix: _ctypes select() branches]\n  expected: {expected_sel}\n  actual:   {raw_srcs.branches}"
                    )
                if diff := _format_diff("unix: _ctypes (unconditional srcs)", up_srcs, set(raw_srcs.common)):
                    errors.append(diff)
                unhandled_specials = sorted(up_specials - {"@MODULE__CTYPES_MALLOC_CLOSURE@"})
            else:
                errors.append(f"[unix: {mod}]\n  unexpected select() in srcs: {raw_srcs.branches}")
                unhandled_specials = sorted(up_specials)
        else:
            mod_srcs = _require_str_list(raw_srcs, f"unix:{mod}['srcs']")
            _check_duplicates(f"unix: {mod}", mod_srcs, errors)
            all_listed_files.update(mod_srcs)
            if diff := _format_diff(f"unix: {mod}", up_srcs, set(mod_srcs)):
                errors.append(diff)
            unhandled_specials = []
            for tok in sorted(up_specials):
                if mod == "_sha2" and tok == "Modules/_hacl/libHacl_Hash_SHA2.a":
                    if ":hacl_sha2" not in cfg.get("deps", []):
                        errors.append("[unix: _sha2]\n  missing ':hacl_sha2' dep for Modules/_hacl/libHacl_Hash_SHA2.a")
                else:
                    unhandled_specials.append(tok)

        if msg := _format_section(f"unix: Setup.stdlib.in {mod}", ("unhandled tokens", unhandled_specials)):
            errors.append(msg)

    frozen_up = parse_freeze_modules(cpython_root / "Tools" / "build" / "freeze_modules.py", cpython_root)
    frozen_bzl = srcs_vars["FROZEN_MODULES"]
    if not isinstance(frozen_bzl, list) or not all(
        isinstance(item, tuple) and len(item) == 2 and all(isinstance(x, str) for x in item) for item in frozen_bzl
    ):
        raise SyncInputError("FROZEN_MODULES must be a list of (module, path) string tuples")
    _check_duplicates("unix: FROZEN_MODULES (names)", [m for m, _ in frozen_bzl], errors)
    all_listed_files.update(path for _, path in frozen_bzl)
    if diff := _format_diff(
        "unix: FROZEN_MODULES vs Tools/build/freeze_modules.py",
        {f"{m} -> {p}" for m, p in frozen_up},
        {f"{m} -> {p}" for m, p in frozen_bzl},
    ):
        errors.append(diff)
    expected_frozen_hdrs = {f":frozen_{m}" for m, _ in frozen_bzl}
    for rule_name in ("frozen", "win_frozen"):
        if diff := _format_diff(
            f"{rule_name} textual_hdrs vs FROZEN_MODULES",
            expected_frozen_hdrs,
            set(_require_rule_str_list(build_rules, rule_name, attr="textual_hdrs")),
        ):
            errors.append(diff)


def check_sync(cpython_root: Path, srcs_bzl: Path, windows_bzl: Path, cpython_build: Path) -> list[str]:
    """Validate Bazel CPython source lists against @cpython; return list of failure sections."""
    if not cpython_root.is_dir():
        raise SyncInputError(f"cpython root is not a directory: {cpython_root}")

    srcs_vars = load_bzl_vars(srcs_bzl, _REQUIRED_SRCS_VARS)
    win_vars = load_bzl_vars(
        windows_bzl,
        _REQUIRED_WINDOWS_VARS,
        extra_env={"LIBEXPAT_SRCS": srcs_vars["LIBEXPAT_SRCS"], "LIBMPDEC_SRCS": srcs_vars["LIBMPDEC_SRCS"]},
    )
    for var_name in ("WINDOWS_CORE_SRCS", "WINDOWS_BUILTIN_MODULE_SRCS"):
        _require_str_list(win_vars[var_name], var_name)
    build_rules = load_build_rules(cpython_build, {**srcs_vars, **win_vars})

    errors: list[str] = []
    all_listed_files: set[str] = set(win_vars["WINDOWS_CORE_SRCS"]) | set(win_vars["WINDOWS_BUILTIN_MODULE_SRCS"])
    _check_windows(cpython_root, win_vars, build_rules, errors, all_listed_files)
    _check_unix_makefile(cpython_root, srcs_vars, build_rules, errors, all_listed_files)
    _check_unix_setup_and_frozen(cpython_root, srcs_vars, build_rules, errors, all_listed_files)

    if msg := _format_section(
        "missing files in @cpython",
        ("absent from @cpython", sorted(p for p in all_listed_files if not (cpython_root / p).is_file())),
    ):
        errors.append(msg)
    return errors


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cpython-root", required=True, type=Path)
    parser.add_argument("--srcs-bzl", required=True, type=Path)
    parser.add_argument("--windows-bzl", required=True, type=Path)
    parser.add_argument("--cpython-build", required=True, type=Path)
    args = parser.parse_args(argv)

    try:
        errors = check_sync(args.cpython_root, args.srcs_bzl, args.windows_bzl, args.cpython_build)
    except SyncInputError as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 2

    if errors:
        print("CPython Bazel source-list sync mismatch detected:\n", file=sys.stderr)
        print("\n\n".join(errors), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
