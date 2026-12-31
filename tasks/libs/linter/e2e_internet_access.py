"""Checks that every E2E Internet access opt-in is listed in the allowlist registry."""

from __future__ import annotations

import functools
from collections.abc import Collection, Iterable
from dataclasses import dataclass
from enum import StrEnum
from pathlib import Path

from tasks.libs.linter.allowlist import ErrorKind, LintError, Registry, format_invalid_entry

REPO_ROOT = Path(__file__).resolve().parents[3]
REGISTRY_PATH = Path("test/new-e2e/internet-access.yaml")
SCANNED_DIRS = (Path("test/new-e2e"), Path("test/e2e-framework"))
POLICY_DOC = Path("test/new-e2e/codereview_guideline.md")
KEY_FIELDS = {"file": lambda file: Path(file).as_posix(), "function": str}
_IDENT = "WithInternetAccess"
_IDENT_NODES = {"identifier", "field_identifier"}
_FUNC_NODES = {"function_declaration", "method_declaration"}


# === Scope === #


def normalize_paths(paths: Iterable[str], root: Path) -> list[Path]:
    """Return `paths` relative to `root`; relative paths resolve from the working directory.

    `root` and its ancestors become ".", and other paths outside `root` are dropped.
    """
    root = root.resolve()
    normalized = []
    for path in paths:
        absolute = Path(path).resolve()
        if root.is_relative_to(absolute):
            normalized.append(Path("."))
        elif absolute.is_relative_to(root):
            normalized.append(absolute.relative_to(root))
    return normalized


def select_scope(paths: Iterable[Path]) -> list[Path] | None:
    """Return the normalized `paths` that can contain scanned Go files, or None when a full scan is needed.

    A full scan is needed when `paths` is empty, includes the registry, or includes a directory containing every scanned directory.
    """
    paths = list(paths)
    if not paths or REGISTRY_PATH in paths:
        return None
    scope = []
    for path in paths:
        if all(directory.is_relative_to(path) for directory in SCANNED_DIRS):
            return None
        if any(path.is_relative_to(directory) or directory.is_relative_to(path) for directory in SCANNED_DIRS):
            scope.append(path)
    return scope


def _in_scope(file: Path, scope: Collection[Path] | None) -> bool:
    return scope is None or any(file.is_relative_to(path) for path in scope)


# === Parsing === #


@dataclass(frozen=True)
class Usage:
    file: Path
    function: str | None
    line: int


def scan(root: Path, scope: Collection[Path] | None) -> list[Usage]:
    """Return every WithInternetAccess usage in the scanned Go files under `root`, restricted to `scope` unless None."""
    paths = set()
    for base in SCANNED_DIRS if scope is None else scope:
        path = root / base
        if path.is_dir():
            paths.update(child for child in path.rglob("*.go") if child.is_file())
        elif path.suffix == ".go" and path.is_file():
            paths.add(path)
    usages = []
    for path in sorted(paths):
        usages.extend(_find_usages(path, path.relative_to(root)))
    return usages


@functools.cache
def _parser():
    import tree_sitter_go
    from tree_sitter import Language, Parser

    return Parser(Language(tree_sitter_go.language()))


def _find_usages(path: Path, file: Path) -> list[Usage]:
    source = path.read_bytes()
    if _IDENT.encode() not in source:
        return []
    usages = []
    stack = [_parser().parse(source).root_node]
    while stack:
        node = stack.pop()
        if node.type in _IDENT_NODES and node.text.decode() == _IDENT:
            usages.append(Usage(file, _enclosing_function(node), node.start_point[0] + 1))
        stack.extend(reversed(node.children))
    return usages


def _enclosing_function(node) -> str | None:
    while node is not None and node.type not in _FUNC_NODES:
        node = node.parent
    if node is None:
        return None
    name = node.child_by_field_name("name").text.decode()
    receiver = node.child_by_field_name("receiver")
    if receiver is None:
        return name
    receiver_type = receiver.named_children[0].child_by_field_name("type")
    while receiver_type.type != "type_identifier":
        receiver_type = receiver_type.child_by_field_name("type") or receiver_type.named_children[0]
    return f"{receiver_type.text.decode()}.{name}"


# === Checks === #


class UsageErrorKind(StrEnum):
    OUTSIDE_FUNCTION = "outside_function"


@dataclass(frozen=True)
class UsageError(LintError):
    """A problem with a usage found at `line`."""

    line: int | None = None


def check_usages(registry: Registry, usages: Iterable[Usage], scope: Collection[Path] | None = None) -> list[LintError]:
    """Return one error per usage outside a function, unregistered usage, or stale entry within `scope`.

    A `scope` of None checks every entry for staleness.
    """
    errors: list[LintError] = []
    lines: dict[tuple[str, ...], int] = {}
    for usage in usages:
        if usage.function is None:
            errors.append(UsageError(UsageErrorKind.OUTSIDE_FUNCTION, (usage.file.as_posix(),), line=usage.line))
        else:
            lines.setdefault((usage.file.as_posix(), usage.function), usage.line)
    for error in registry.check(lines):
        if error.kind == ErrorKind.UNLISTED:
            errors.append(UsageError(error.kind, error.key, line=lines[error.key]))
        elif _in_scope(Path(error.key[0]), scope):
            errors.append(error)
    return errors


# === Output === #


def format_error(error: LintError) -> str:
    """Return the message to show to the user for `error`."""
    match error:
        case UsageError(kind=UsageErrorKind.OUTSIDE_FUNCTION, key=(file,), line=line):
            return f"{file}:{line}: {_IDENT} used outside a function; move it into one"
        case UsageError(kind=ErrorKind.UNLISTED, key=(file, function), line=line):
            return (
                f"{file}:{line}: {function} uses {_IDENT} but is not listed in {REGISTRY_PATH.as_posix()}.\n"
                f"Remove the Internet dependency (see {POLICY_DOC.as_posix()}), or request an exception from "
                f"@DataDog/agent-devx by adding:\n"
                f"- file: {file}\n  function: {function}\n  status: justified\n"
                f"  reason: <why this test needs Internet access>"
            )
        case LintError(kind=ErrorKind.STALE_ENTRY, key=(file, function)):
            return f"{REGISTRY_PATH.as_posix()}: stale entry {file} {function} matches no {_IDENT} usage; remove it"
    return format_invalid_entry(error, REGISTRY_PATH, KEY_FIELDS)
