"""Verify CPython Bazel source lists stay in sync with pinned @cpython upstream build files."""

from __future__ import annotations

import argparse
import ast
import re
import sys
import xml.etree.ElementTree as ET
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

# External-dependency MSBuild path macros replaced by Bazel dependencies (@zlib, @bzip2).
WINDOWS_EXTERNAL_MACRO_PREFIXES: dict[str, frozenset[str]] = {
    "pythoncore": frozenset({"$(zlibDir)/"}),
    "_bz2": frozenset({"$(bz2Dir)/"}),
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

_REQUIRED_WINDOWS_VARS = frozenset(
    {
        "WINDOWS_CORE_SRCS",
        "WINDOWS_BUILTIN_MODULE_SRCS",
        "WINDOWS_SHARED_MODULES",
    }
)

_AUTOCONF_GUARD_RE = re.compile(r"^@[A-Z0-9_]+@")
_MAKEFILE_VAR_RE = re.compile(r"^([A-Za-z0-9_]+)\s*=\s*(.*)$", re.MULTILINE)
_MAKEFILE_REF_RE = re.compile(r"^\$\(([A-Za-z0-9_]+)\)$")
_AUTOCONF_TOKEN_RE = re.compile(r"^@[A-Z0-9_]+@$")


class SyncInputError(Exception):
    """Raised when an input file is missing, unreadable, or malformed."""


def _read_text(path: Path) -> str:
    if not path.is_file():
        raise SyncInputError(f"missing required file: {path}")
    try:
        return path.read_text(encoding="utf-8")
    except OSError as exc:
        raise SyncInputError(f"cannot read {path}: {exc}") from exc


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
    if isinstance(node, ast.BinOp):
        left = _eval_starlark(node.left, env)
        right = _eval_starlark(node.right, env)
        if isinstance(node.op, ast.Add):
            return left + right
        if isinstance(node.op, ast.BitOr):
            return left | right
        raise SyncInputError(f"unsupported Starlark operator: {type(node.op).__name__}")
    if isinstance(node, ast.Subscript):
        return _eval_starlark(node.value, env)[_eval_starlark(node.slice, env)]
    if isinstance(node, ast.Compare) and len(node.ops) == 1 and len(node.comparators) == 1:
        left = _eval_starlark(node.left, env)
        right = _eval_starlark(node.comparators[0], env)
        op = node.ops[0]
        if isinstance(op, ast.Eq):
            return left == right
        if isinstance(op, ast.NotEq):
            return left != right
        if isinstance(op, ast.In):
            return left in right
        if isinstance(op, ast.NotIn):
            return left not in right
        raise SyncInputError(f"unsupported Starlark comparison: {type(op).__name__}")
    if isinstance(node, ast.ListComp) and len(node.generators) == 1:
        gen = node.generators[0]
        if not isinstance(gen.target, ast.Name):
            raise SyncInputError("unsupported list comprehension target in Starlark")
        items = _eval_starlark(gen.iter, env)
        result = []
        for item in items:
            local = dict(env)
            local[gen.target.id] = item
            if all(_eval_starlark(cond, local) for cond in gen.ifs):
                result.append(_eval_starlark(node.elt, local))
        return result
    if isinstance(node, ast.Call):
        if isinstance(node.func, ast.Name) and node.func.id == "select" and len(node.args) == 1:
            branches = _eval_starlark(node.args[0], env)
            if not isinstance(branches, dict):
                raise SyncInputError("select() argument must be a dict")
            flattened: list[Any] = []
            for val in branches.values():
                if isinstance(val, list):
                    flattened.extend(val)
                else:
                    flattened.append(val)
            return flattened
        if isinstance(node.func, ast.Attribute) and node.func.attr == "format":
            template = _eval_starlark(node.func.value, env)
            if not isinstance(template, str):
                raise SyncInputError(".format() target must be a string")
            args = [_eval_starlark(a, env) for a in node.args]
            kwargs = {kw.arg: _eval_starlark(kw.value, env) for kw in node.keywords if kw.arg}
            return template.format(*args, **kwargs)
        if isinstance(node.func, ast.Attribute) and node.func.attr == "items" and not node.args:
            target = _eval_starlark(node.func.value, env)
            if not isinstance(target, dict):
                raise SyncInputError(".items() target must be a dict")
            return list(target.items())
    raise SyncInputError(f"unsupported Starlark expression: {ast.dump(node)}")


def _parse_starlark_ast(path: Path) -> ast.Module:
    text = _read_text(path)
    try:
        return ast.parse(text, filename=str(path))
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
    missing = sorted(required - found)
    if missing:
        raise SyncInputError(f"{path} missing required variables: {', '.join(missing)}")
    return env


def _bind_target(target: ast.AST, value: Any, env: dict[str, Any]) -> None:
    if isinstance(target, ast.Name):
        env[target.id] = value
    elif isinstance(target, ast.Tuple | ast.List):
        if not isinstance(value, tuple | list) or len(target.elts) != len(value):
            raise SyncInputError("mismatched tuple unpacking in BUILD comprehension")
        for sub_target, sub_value in zip(target.elts, value, strict=True):
            _bind_target(sub_target, sub_value, env)
    else:
        raise SyncInputError(f"unsupported comprehension target: {ast.dump(target)}")


def _extract_rule_call(call: ast.Call, env: dict[str, Any], rules: dict[str, dict[str, Any]]) -> None:
    if not isinstance(call.func, ast.Name):
        return
    kind = call.func.id
    if kind not in {"cc_library", "cc_binary", "windows_rc", "expand_template"}:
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
    entry: dict[str, Any] = {"kind": kind}
    for attr in ("srcs", "src", "out", "template"):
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
            if not calls:
                continue
            for item in items:
                local = dict(env)
                _bind_target(gen.target, item, local)
                for call in calls:
                    if isinstance(call, ast.Call):
                        _extract_rule_call(call, local, rules)
    return rules


def parse_vcxproj(path: Path) -> tuple[set[str], set[str], set[str]]:
    """Return (repo_cl_srcs, macro_cl_srcs, repo_rc_srcs) from an MSBuild .vcxproj file."""
    text = _read_text(path)
    try:
        root = ET.fromstring(text)
    except ET.ParseError as exc:
        raise SyncInputError(f"invalid XML in {path}: {exc}") from exc

    expected_root = f"{{{MSBUILD_NS}}}Project"
    if root.tag != expected_root:
        raise SyncInputError(f"unexpected XML root in {path}: {root.tag!r} (expected {expected_root!r})")

    ns = {"ms": MSBUILD_NS}
    cl_srcs: set[str] = set()
    macro_srcs: set[str] = set()
    rc_srcs: set[str] = set()

    for item_group in root.findall("ms:ItemGroup", ns):
        for elem in item_group.findall("ms:ClCompile", ns):
            if _is_unconditionally_excluded(elem, ns):
                continue
            inc = elem.attrib.get("Include", "").strip()
            if not inc:
                continue
            norm = inc.replace("\\", "/")
            if norm.startswith("../"):
                cl_srcs.add(norm[3:])
            elif norm.startswith("$(mpdecimalDir)/"):
                cl_srcs.add("Modules/_decimal/" + norm[len("$(mpdecimalDir)/") :])
            elif "$(" in norm:
                macro_srcs.add(norm)
            else:
                cl_srcs.add(norm)

        for elem in item_group.findall("ms:ResourceCompile", ns):
            if _is_unconditionally_excluded(elem, ns):
                continue
            inc = elem.attrib.get("Include", "").strip()
            if not inc:
                continue
            norm = inc.replace("\\", "/")
            rc_srcs.add(norm[3:] if norm.startswith("../") else norm)

    return cl_srcs, macro_srcs, rc_srcs


def _is_unconditionally_excluded(elem: ET.Element, ns: dict[str, str]) -> bool:
    for ex in elem.findall("ms:ExcludedFromBuild", ns):
        if not ex.attrib.get("Condition") and (ex.text or "").strip().lower() == "true":
            return True
    return False


def parse_makefile_vars(path: Path) -> dict[str, list[str]]:
    text = _read_text(path)
    joined = re.sub(r"\\\r?\n", " ", text)
    variables: dict[str, list[str]] = {}
    for match in _MAKEFILE_VAR_RE.finditer(joined):
        variables[match.group(1)] = match.group(2).split()
    return variables


def expand_makefile_var(
    variables: dict[str, list[str]],
    name: str,
    *,
    _stack: tuple[str, ...] = (),
) -> list[str]:
    if name not in variables:
        raise SyncInputError(f"Makefile.pre.in missing required variable: {name}")
    if name in _stack:
        cycle = " -> ".join([*_stack, name])
        raise SyncInputError(f"cyclic Makefile variable expansion: {cycle}")
    expanded: list[str] = []
    for token in variables[name]:
        ref = _MAKEFILE_REF_RE.match(token)
        if ref and ref.group(1) in variables:
            expanded.extend(expand_makefile_var(variables, ref.group(1), _stack=(*_stack, name)))
        else:
            expanded.append(token)
    return expanded


def parse_setup_file(path: Path) -> dict[str, tuple[set[str], set[str]]]:
    """Parse Setup.bootstrap.in or Setup.stdlib.in into {mod: (c_srcs, special_tokens)}."""
    text = _read_text(path)
    joined = re.sub(r"\\\r?\n", " ", text)
    modules: dict[str, tuple[set[str], set[str]]] = {}
    for raw_line in joined.splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#") or line.startswith("*"):
            continue
        line = _AUTOCONF_GUARD_RE.sub("", line).strip()
        if not line:
            continue
        parts = line.split()
        mod = parts[0]
        if mod in modules:
            raise SyncInputError(f"duplicate module {mod!r} in {path}")
        srcs: set[str] = set()
        specials: set[str] = set()
        for tok in parts[1:]:
            if tok.startswith("-"):
                continue
            if tok.endswith(".c"):
                srcs.add(tok if tok.startswith("Modules/") else f"Modules/{tok}")
            elif tok.endswith(".a") or _AUTOCONF_TOKEN_RE.match(tok):
                specials.add(tok)
        if not srcs:
            raise SyncInputError(f"module {mod!r} in {path} has no .c sources")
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


def _extract_os_path_join(node: ast.AST) -> str | None:
    if (
        isinstance(node, ast.Call)
        and isinstance(node.func, ast.Attribute)
        and node.func.attr == "join"
        and len(node.args) >= 2
        and isinstance(node.args[0], ast.Name)
        and node.args[0].id == "ROOT_DIR"
    ):
        parts: list[str] = []
        for arg in node.args[1:]:
            if not (isinstance(arg, ast.Constant) and isinstance(arg.value, str)):
                return None
            parts.append(arg.value)
        return "/".join(parts)
    return None


def parse_freeze_modules(path: Path, cpython_root: Path) -> set[tuple[str, str]]:
    """Parse Tools/build/freeze_modules.py FROZEN specs into {(frozen_id, rel_py_path)}."""
    text = _read_text(path)
    try:
        tree = ast.parse(text, filename=str(path))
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
            else:
                joined = _extract_os_path_join(stmt.value)
                if joined is not None:
                    str_env[name] = joined

    if frozen_node is None or not isinstance(frozen_node, ast.List):
        raise SyncInputError(f"{path} missing top-level FROZEN list")

    seen: dict[str, str] = {}
    for entry in frozen_node.elts:
        if not (isinstance(entry, ast.Tuple) and len(entry.elts) == 2 and isinstance(entry.elts[1], ast.List)):
            raise SyncInputError(f"malformed FROZEN section entry in {path}")
        for spec_node in entry.elts[1].elts:
            spec = _eval_freeze_str(spec_node, str_env)
            _expand_frozen_spec(spec, cpython_root, seen)

    if not seen:
        raise SyncInputError(f"no frozen modules parsed from {path}")
    return set(seen.items())


def _expand_frozen_spec(spec: str, cpython_root: Path, seen: dict[str, str]) -> None:
    frozenid, _, remainder = spec.partition(":")
    _, _, pyfile = remainder.partition("=")
    frozenid = frozenid.strip()
    pyfile = pyfile.strip()

    if frozenid.startswith("<") and frozenid.endswith(">"):
        inner = frozenid[1:-1]
        if inner.endswith(".**.*"):
            pkg = inner[:-5]
            recursive = True
            include_children = True
        elif inner.endswith(".*"):
            pkg = inner[:-2]
            recursive = False
            include_children = True
        else:
            pkg = inner
            recursive = False
            include_children = False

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

    if pyfile:
        rel = pyfile.replace("\\", "/")
    else:
        rel = f"Lib/{frozenid.replace('.', '/')}.py"
    seen[frozenid] = rel


def _collect_frozen_submodules(
    pkg: str,
    pkg_dir: Path,
    cpython_root: Path,
    recursive: bool,
    seen: dict[str, str],
) -> None:
    for entry in sorted(pkg_dir.iterdir(), key=lambda p: p.name):
        if entry.name == "__pycache__":
            continue
        if entry.is_file() and entry.suffix == ".py" and entry.name != "__init__.py":
            mod_id = f"{pkg}.{entry.stem}"
            seen.setdefault(mod_id, entry.relative_to(cpython_root).as_posix())
        elif entry.is_dir() and (entry / "__init__.py").is_file():
            sub_pkg = f"{pkg}.{entry.name}"
            seen.setdefault(sub_pkg, (entry / "__init__.py").relative_to(cpython_root).as_posix())
            if recursive:
                _collect_frozen_submodules(sub_pkg, entry, cpython_root, recursive=True, seen=seen)


def _format_diff(
    target: str,
    upstream: set[str],
    bazel: set[str],
    *,
    missing_label: str = "missing (in upstream, absent in Bazel)",
    stale_label: str = "stale (in Bazel, absent in upstream)",
) -> str | None:
    missing = sorted(upstream - bazel)
    stale = sorted(bazel - upstream)
    if not missing and not stale:
        return None
    lines = [f"[{target}]"]
    if missing:
        lines.append(f"  {missing_label}:")
        lines.extend(f"    - {item}" for item in missing)
    if stale:
        lines.append(f"  {stale_label}:")
        lines.extend(f"    - {item}" for item in stale)
    return "\n".join(lines)


def _require_rule_srcs(rules: dict[str, dict[str, Any]], name: str, attr: str = "srcs") -> list[str]:
    if name not in rules or attr not in rules[name]:
        raise SyncInputError(f"cpython.BUILD.bazel missing rule {name!r} with attribute {attr!r}")
    val = rules[name][attr]
    if attr == "srcs":
        if not isinstance(val, list) or not all(isinstance(x, str) for x in val):
            raise SyncInputError(f"rule {name!r} attribute {attr!r} must be a list of strings")
        return val
    if not isinstance(val, str):
        raise SyncInputError(f"rule {name!r} attribute {attr!r} must be a string")
    return [val]


def _check_duplicates(label: str, items: list[str], errors: list[str]) -> None:
    seen: set[str] = set()
    dups: set[str] = set()
    for item in items:
        if item in seen:
            dups.add(item)
        seen.add(item)
    if dups:
        lines = [f"[{label}]", "  duplicate entries:"]
        lines.extend(f"    - {d}" for d in sorted(dups))
        errors.append("\n".join(lines))


def _check_windows(
    cpython_root: Path,
    win_vars: dict[str, Any],
    build_rules: dict[str, dict[str, Any]],
    excluded_vcxproj: frozenset[str],
    macro_prefixes: dict[str, frozenset[str]],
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
    unhandled = sorted(all_vcxproj - handled - excluded_vcxproj)
    stale_excluded = sorted(excluded_vcxproj - all_vcxproj)
    dead_excluded = sorted(excluded_vcxproj & handled)
    if unhandled or stale_excluded or dead_excluded:
        lines = ["[windows: PCbuild/*.vcxproj coverage]"]
        if unhandled:
            lines.append("  unhandled upstream .vcxproj (add to Bazel or WINDOWS_EXCLUDED_VCXPROJ):")
            lines.extend(f"    - PCbuild/{p}.vcxproj" for p in unhandled)
        if stale_excluded:
            lines.append("  stale allowlist entries (no longer exist upstream):")
            lines.extend(f"    - {p}" for p in stale_excluded)
        if dead_excluded:
            lines.append("  redundant allowlist entries (already built in Bazel):")
            lines.extend(f"    - {p}" for p in dead_excluded)
        errors.append("\n".join(lines))

    core_cl_list = (
        _require_rule_srcs(build_rules, "win_core")
        + _require_rule_srcs(build_rules, "win_builtin_modules")
        + _require_rule_srcs(build_rules, "win_core_with_defines")
        + _require_rule_srcs(build_rules, "win_getpath")
        + _require_rule_srcs(build_rules, "win_frozen")
    )
    _check_duplicates("windows: pythoncore", core_cl_list, errors)
    core_rc = set(_require_rule_srcs(build_rules, "win_libpython_res", attr="src"))
    all_listed_files.update(core_cl_list)
    all_listed_files.update(core_rc)

    targets: dict[str, tuple[set[str], set[str]]] = {
        "pythoncore": (set(core_cl_list), core_rc),
    }
    for proj, (code_rule, rc_rule) in _WINDOWS_STANDALONE_TARGETS.items():
        cl_list = _require_rule_srcs(build_rules, code_rule)
        rc_list = _require_rule_srcs(build_rules, rc_rule, attr="src")
        _check_duplicates(f"windows: {proj}", cl_list, errors)
        all_listed_files.update(cl_list)
        all_listed_files.update(rc_list)
        targets[proj] = (set(cl_list), set(rc_list))

    for mod, cfg in sorted(win_shared.items()):
        if not isinstance(cfg, dict) or not isinstance(cfg.get("srcs"), list):
            raise SyncInputError(f"WINDOWS_SHARED_MODULES[{mod!r}] missing 'srcs' list")
        mod_srcs: list[str] = cfg["srcs"]
        _check_duplicates(f"windows: {mod}", mod_srcs, errors)
        rule_srcs = _require_rule_srcs(build_rules, f"win_module_{mod}_lib")
        if set(rule_srcs) != set(mod_srcs):
            diff = _format_diff(
                f"windows: win_module_{mod}_lib vs WINDOWS_SHARED_MODULES", set(mod_srcs), set(rule_srcs)
            )
            if diff:
                errors.append(diff)
        rc_list = _require_rule_srcs(build_rules, f"win_module_{mod}_res", attr="src")
        all_listed_files.update(mod_srcs)
        all_listed_files.update(rc_list)
        targets[mod] = (set(mod_srcs), set(rc_list))

    stale_macro_targets = sorted(set(macro_prefixes) - set(targets))
    if stale_macro_targets:
        lines = ["[windows: external macro allowlist]", "  stale target entries (not built in Bazel):"]
        lines.extend(f"    - {p}" for p in stale_macro_targets)
        errors.append("\n".join(lines))

    for proj, (bazel_cl, bazel_rc) in sorted(targets.items()):
        vcxproj_path = pcbuild_dir / f"{proj}.vcxproj"
        if not vcxproj_path.is_file():
            errors.append(f"[windows: {proj}]\n  missing upstream project file: PCbuild/{proj}.vcxproj")
            continue
        up_cl, up_macros, up_rc = parse_vcxproj(vcxproj_path)

        allowed_prefixes = macro_prefixes.get(proj, frozenset())
        used_prefixes: set[str] = set()
        unknown_macros: list[str] = []
        for macro_src in sorted(up_macros):
            matched = [p for p in allowed_prefixes if macro_src.startswith(p)]
            if matched:
                used_prefixes.update(matched)
            else:
                unknown_macros.append(macro_src)
        stale_prefixes = sorted(allowed_prefixes - used_prefixes)
        if unknown_macros or stale_prefixes:
            lines = [f"[windows: {proj} external macros]"]
            if unknown_macros:
                lines.append("  unrecognized MSBuild macro sources:")
                lines.extend(f"    - {m}" for m in unknown_macros)
            if stale_prefixes:
                lines.append("  stale allowlisted macro prefixes (no longer used upstream):")
                lines.extend(f"    - {p}" for p in stale_prefixes)
            errors.append("\n".join(lines))

        cl_diff = _format_diff(f"windows: {proj} (ClCompile)", up_cl, bazel_cl)
        if cl_diff:
            errors.append(cl_diff)
        rc_diff = _format_diff(f"windows: {proj} (ResourceCompile)", up_rc, bazel_rc)
        if rc_diff:
            errors.append(rc_diff)


def _check_makefile_obj_group(
    variables: dict[str, list[str]],
    mf_var: str,
    target_label: str,
    bazel_srcs: set[str],
    errors: list[str],
    *,
    allow_autoconf: bool = False,
    allowed_specials: frozenset[str] = frozenset(),
) -> None:
    tokens = expand_makefile_var(variables, mf_var)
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

    if unexpected:
        lines = [f"[{target_label}]", f"  unexpected non-.o tokens in {mf_var}:"]
        lines.extend(f"    - {t}" for t in sorted(unexpected))
        errors.append("\n".join(lines))
    missing_specials = sorted(allowed_specials - seen_specials)
    if missing_specials:
        lines = [f"[{target_label}]", f"  stale expected tokens no longer in {mf_var}:"]
        lines.extend(f"    - {t}" for t in missing_specials)
        errors.append("\n".join(lines))

    diff = _format_diff(target_label, upstream_c, bazel_srcs)
    if diff:
        errors.append(diff)


def _check_unix(
    cpython_root: Path,
    srcs_vars: dict[str, Any],
    build_rules: dict[str, dict[str, Any]],
    excluded_stdlib_modules: frozenset[str],
    errors: list[str],
    all_listed_files: set[str],
) -> None:
    mf_vars = parse_makefile_vars(cpython_root / "Makefile.pre.in")

    for var_name, mf_var in (
        ("PARSER_SRCS", "PARSER_OBJS"),
        ("OBJECT_SRCS", "OBJECT_OBJS"),
        ("LIBMPDEC_SRCS", "LIBMPDEC_OBJS"),
        ("LIBEXPAT_SRCS", "LIBEXPAT_OBJS"),
    ):
        srcs_list = srcs_vars[var_name]
        if not isinstance(srcs_list, list) or not all(isinstance(s, str) for s in srcs_list):
            raise SyncInputError(f"{var_name} must be a list of strings")
        _check_duplicates(f"unix: {var_name}", srcs_list, errors)
        all_listed_files.update(srcs_list)
        _check_makefile_obj_group(
            mf_vars,
            mf_var,
            f"unix: {var_name} vs {mf_var}",
            set(srcs_list),
            errors,
            allowed_specials=frozenset({"@PERF_TRAMPOLINE_OBJ@"}) if mf_var == "OBJECT_OBJS" else frozenset(),
        )

    core_srcs = _require_rule_srcs(build_rules, "core")
    all_listed_files.update(s for s in core_srcs if not s.startswith(":"))
    if "Python/asm_trampoline.S" not in core_srcs:
        errors.append("[unix: core]\n  missing @PERF_TRAMPOLINE_OBJ@ source: Python/asm_trampoline.S")

    python_srcs = srcs_vars["PYTHON_SRCS"]
    if not isinstance(python_srcs, list) or not all(isinstance(s, str) for s in python_srcs):
        raise SyncInputError("PYTHON_SRCS must be a list of strings")
    _check_duplicates("unix: PYTHON_SRCS", python_srcs, errors)
    core_with_defines = _require_rule_srcs(build_rules, "core_with_defines")
    _check_duplicates("unix: core_with_defines", core_with_defines, errors)
    all_listed_files.update(python_srcs)
    all_listed_files.update(core_with_defines)

    overlap = sorted(set(python_srcs) & set(core_with_defines))
    if overlap:
        lines = ["[unix: PYTHON_SRCS vs core_with_defines]", "  duplicate sources across both targets:"]
        lines.extend(f"    - {s}" for s in overlap)
        errors.append("\n".join(lines))
    if "Python/dynload_shlib.c" not in core_with_defines:
        errors.append("[unix: core_with_defines]\n  missing Python/$(DYNLOADFILE) source: Python/dynload_shlib.c")

    python_combined = set(python_srcs) | {
        s for s in core_with_defines if s.startswith("Python/") and s != "Python/dynload_shlib.c"
    }
    _check_makefile_obj_group(
        mf_vars,
        "PYTHON_OBJS",
        "unix: PYTHON_SRCS + core_with_defines vs PYTHON_OBJS",
        python_combined,
        errors,
        allow_autoconf=True,
        allowed_specials=frozenset({"Python/$(DYNLOADFILE)"}),
    )

    module_srcs = srcs_vars["MODULE_SRCS"]
    if not isinstance(module_srcs, list) or not all(isinstance(s, str) for s in module_srcs):
        raise SyncInputError("MODULE_SRCS must be a list of strings")
    _check_duplicates("unix: MODULE_SRCS", module_srcs, errors)
    all_listed_files.update(module_srcs)
    config_c_out = _require_rule_srcs(build_rules, "config_c", attr="out")[0]
    config_c_tmpl = _require_rule_srcs(build_rules, "config_c", attr="template")[0]
    all_listed_files.add(config_c_tmpl)
    _check_makefile_obj_group(
        mf_vars,
        "MODULE_OBJS",
        "unix: MODULE_SRCS + config_c vs MODULE_OBJS",
        set(module_srcs) | {config_c_out},
        errors,
    )

    hacl_sha2_srcs = _require_rule_srcs(build_rules, "hacl_sha2")
    _check_duplicates("unix: hacl_sha2", hacl_sha2_srcs, errors)
    all_listed_files.update(hacl_sha2_srcs)
    _check_makefile_obj_group(
        mf_vars,
        "LIBHACL_SHA2_OBJS",
        "unix: hacl_sha2 vs LIBHACL_SHA2_OBJS",
        set(hacl_sha2_srcs),
        errors,
    )

    # Modules/Setup.bootstrap.in vs BUILTIN_MODULES
    boot_up = parse_setup_file(cpython_root / "Modules" / "Setup.bootstrap.in")
    builtin_bzl: dict[str, list[str]] = srcs_vars["BUILTIN_MODULES"]
    if not isinstance(builtin_bzl, dict) or not builtin_bzl:
        raise SyncInputError("BUILTIN_MODULES must be a non-empty dict")
    mod_diff = _format_diff("unix: BUILTIN_MODULES vs Setup.bootstrap.in", set(boot_up), set(builtin_bzl))
    if mod_diff:
        errors.append(mod_diff)
    for mod, srcs in sorted(builtin_bzl.items()):
        if not isinstance(srcs, list) or not all(isinstance(s, str) for s in srcs):
            raise SyncInputError(f"BUILTIN_MODULES[{mod!r}] must be a list of strings")
        _check_duplicates(f"unix: BUILTIN_MODULES[{mod}]", srcs, errors)
        all_listed_files.update(srcs)
        if mod in boot_up:
            up_srcs, up_specials = boot_up[mod]
            if up_specials:
                errors.append(f"[unix: Setup.bootstrap.in {mod}]\n  unhandled tokens: {sorted(up_specials)}")
            diff = _format_diff(f"unix: BUILTIN_MODULES[{mod}]", up_srcs, set(srcs))
            if diff:
                errors.append(diff)

    # Modules/Setup.stdlib.in vs SHARED_MODULES | MACOS_SHARED_MODULES
    stdlib_up = parse_setup_file(cpython_root / "Modules" / "Setup.stdlib.in")
    shared_bzl: dict[str, dict[str, Any]] = srcs_vars["SHARED_MODULES"]
    macos_bzl: dict[str, dict[str, Any]] = srcs_vars["MACOS_SHARED_MODULES"]
    if not isinstance(shared_bzl, dict) or not isinstance(macos_bzl, dict):
        raise SyncInputError("SHARED_MODULES and MACOS_SHARED_MODULES must be dicts")
    shared_overlap = sorted(set(shared_bzl) & set(macos_bzl))
    if shared_overlap:
        errors.append(
            "[unix: SHARED_MODULES vs MACOS_SHARED_MODULES]\n  duplicate modules:\n"
            + "\n".join(f"    - {m}" for m in shared_overlap)
        )
    unix_shared = {**shared_bzl, **macos_bzl}

    unhandled_stdlib = sorted(set(stdlib_up) - set(unix_shared) - excluded_stdlib_modules)
    stale_stdlib = sorted(set(unix_shared) - set(stdlib_up))
    stale_excl = sorted(excluded_stdlib_modules - set(stdlib_up))
    dead_excl = sorted(excluded_stdlib_modules & set(unix_shared))
    if unhandled_stdlib or stale_stdlib or stale_excl or dead_excl:
        lines = ["[unix: Setup.stdlib.in module coverage]"]
        if unhandled_stdlib:
            lines.append("  unhandled upstream modules (add to srcs.bzl or UNIX_EXCLUDED_STDLIB_MODULES):")
            lines.extend(f"    - {m}" for m in unhandled_stdlib)
        if stale_stdlib:
            lines.append("  stale Bazel modules (absent in Setup.stdlib.in):")
            lines.extend(f"    - {m}" for m in stale_stdlib)
        if stale_excl:
            lines.append("  stale allowlist entries (no longer in Setup.stdlib.in):")
            lines.extend(f"    - {m}" for m in stale_excl)
        if dead_excl:
            lines.append("  redundant allowlist entries (already built in srcs.bzl):")
            lines.extend(f"    - {m}" for m in dead_excl)
        errors.append("\n".join(lines))

    for mod, cfg in sorted(unix_shared.items()):
        if not isinstance(cfg, dict) or not isinstance(cfg.get("srcs"), list):
            raise SyncInputError(f"Unix shared module {mod!r} missing 'srcs' list")
        mod_srcs: list[str] = cfg["srcs"]
        _check_duplicates(f"unix: {mod}", mod_srcs, errors)
        all_listed_files.update(mod_srcs)
        if mod not in stdlib_up:
            continue
        up_srcs, up_specials = stdlib_up[mod]
        expected_srcs = set(up_srcs)
        unhandled_specials: list[str] = []
        for tok in sorted(up_specials):
            if mod == "_ctypes" and tok == "@MODULE__CTYPES_MALLOC_CLOSURE@":
                expected_srcs.add("Modules/_ctypes/malloc_closure.c")
            elif mod == "_sha2" and tok == "Modules/_hacl/libHacl_Hash_SHA2.a":
                if ":hacl_sha2" not in cfg.get("deps", []):
                    errors.append("[unix: _sha2]\n  missing ':hacl_sha2' dep for Modules/_hacl/libHacl_Hash_SHA2.a")
            else:
                unhandled_specials.append(tok)
        if unhandled_specials:
            lines = [f"[unix: Setup.stdlib.in {mod}]", "  unhandled tokens:"]
            lines.extend(f"    - {t}" for t in unhandled_specials)
            errors.append("\n".join(lines))
        diff = _format_diff(f"unix: {mod}", expected_srcs, set(mod_srcs))
        if diff:
            errors.append(diff)

    # Tools/build/freeze_modules.py vs FROZEN_MODULES
    frozen_up = parse_freeze_modules(cpython_root / "Tools" / "build" / "freeze_modules.py", cpython_root)
    frozen_bzl = srcs_vars["FROZEN_MODULES"]
    if not isinstance(frozen_bzl, list) or not all(
        isinstance(item, tuple) and len(item) == 2 and all(isinstance(x, str) for x in item) for item in frozen_bzl
    ):
        raise SyncInputError("FROZEN_MODULES must be a list of (module, path) string tuples")
    _check_duplicates("unix: FROZEN_MODULES (names)", [m for m, _ in frozen_bzl], errors)
    all_listed_files.update(path for _, path in frozen_bzl)
    frozen_diff = _format_diff(
        "unix: FROZEN_MODULES vs Tools/build/freeze_modules.py",
        {f"{m} -> {p}" for m, p in frozen_up},
        {f"{m} -> {p}" for m, p in frozen_bzl},
    )
    if frozen_diff:
        errors.append(frozen_diff)


def check_sync(
    cpython_root: Path,
    srcs_bzl: Path,
    windows_bzl: Path,
    cpython_build: Path,
    *,
    windows_excluded_vcxproj: frozenset[str] = WINDOWS_EXCLUDED_VCXPROJ,
    windows_external_macro_prefixes: dict[str, frozenset[str]] = WINDOWS_EXTERNAL_MACRO_PREFIXES,
    unix_excluded_stdlib_modules: frozenset[str] = UNIX_EXCLUDED_STDLIB_MODULES,
) -> list[str]:
    """Validate Bazel CPython source lists against @cpython; return list of failure sections."""
    if not cpython_root.is_dir():
        raise SyncInputError(f"cpython root is not a directory: {cpython_root}")

    srcs_vars = load_bzl_vars(srcs_bzl, _REQUIRED_SRCS_VARS)
    win_vars = load_bzl_vars(
        windows_bzl,
        _REQUIRED_WINDOWS_VARS,
        extra_env={
            "LIBEXPAT_SRCS": srcs_vars["LIBEXPAT_SRCS"],
            "LIBMPDEC_SRCS": srcs_vars["LIBMPDEC_SRCS"],
        },
    )
    build_rules = load_build_rules(cpython_build, {**srcs_vars, **win_vars})

    errors: list[str] = []
    for var_name in ("WINDOWS_CORE_SRCS", "WINDOWS_BUILTIN_MODULE_SRCS"):
        val = win_vars[var_name]
        if not isinstance(val, list) or not all(isinstance(s, str) for s in val):
            raise SyncInputError(f"{var_name} must be a list of strings")

    all_listed_files: set[str] = set()
    all_listed_files.update(win_vars["WINDOWS_CORE_SRCS"])
    all_listed_files.update(win_vars["WINDOWS_BUILTIN_MODULE_SRCS"])

    _check_windows(
        cpython_root,
        win_vars,
        build_rules,
        windows_excluded_vcxproj,
        windows_external_macro_prefixes,
        errors,
        all_listed_files,
    )
    _check_unix(
        cpython_root,
        srcs_vars,
        build_rules,
        unix_excluded_stdlib_modules,
        errors,
        all_listed_files,
    )

    missing_on_disk = sorted(p for p in all_listed_files if not (cpython_root / p).is_file())
    if missing_on_disk:
        lines = ["[missing files in @cpython]"]
        lines.extend(f"  - {p}" for p in missing_on_disk)
        errors.append("\n".join(lines))

    return errors


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cpython-root", required=True, type=Path)
    parser.add_argument("--srcs-bzl", required=True, type=Path)
    parser.add_argument("--windows-bzl", required=True, type=Path)
    parser.add_argument("--cpython-build", required=True, type=Path)
    args = parser.parse_args(argv)

    try:
        errors = check_sync(
            cpython_root=args.cpython_root,
            srcs_bzl=args.srcs_bzl,
            windows_bzl=args.windows_bzl,
            cpython_build=args.cpython_build,
        )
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
