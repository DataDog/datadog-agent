"""Allowlist registries: YAML files listing the exceptions to a linter, each with a status and a reason."""

from __future__ import annotations

from collections import Counter
from collections.abc import Callable, Collection, Mapping
from dataclasses import dataclass, field
from enum import StrEnum
from pathlib import Path

import yaml

STATUSES = ("justified", "debt", "untriaged")

# Values identifying what an entry allows, in the order of the key fields of its registry
Key = tuple[str, ...]


class ErrorKind(StrEnum):
    INVALID_REGISTRY = "invalid_registry"
    INVALID_FIELDS = "invalid_fields"
    INVALID_VALUE = "invalid_value"
    INVALID_STATUS = "invalid_status"
    DUPLICATE_ENTRY = "duplicate_entry"
    UNLISTED = "unlisted"
    STALE_ENTRY = "stale_entry"


@dataclass(frozen=True)
class LintError:
    """A problem in a registry or in what it lists.

    `key` is None when it is unknown, and `entry` is the 1-based position of an invalid registry entry.
    """

    kind: str
    key: Key | None = None
    entry: int | None = None


@dataclass(frozen=True)
class Entry:
    key: Key
    status: str
    reason: str


@dataclass
class Registry:
    entries: list[Entry]
    errors: list[LintError] = field(default_factory=list)

    @classmethod
    def parse(cls, text: str, key_fields: Mapping[str, Callable[[str], str]]) -> Registry:
        """Parse the registry YAML `text`, keeping one error per invalid entry.

        `key_fields` maps each field identifying an entry to the function normalizing its value.
        """
        data = yaml.safe_load(text)
        raw_entries = data.get("entries") if isinstance(data, dict) else None
        if not isinstance(raw_entries, list):
            return cls([], [LintError(ErrorKind.INVALID_REGISTRY)])
        fields = _all_fields(key_fields)
        registry, seen = cls([]), set()
        for index, raw in enumerate(raw_entries, start=1):
            if not isinstance(raw, dict) or set(raw) != set(fields):
                registry.errors.append(LintError(ErrorKind.INVALID_FIELDS, entry=index))
                continue
            if not all(isinstance(raw[name], str) and raw[name].strip() for name in fields):
                registry.errors.append(LintError(ErrorKind.INVALID_VALUE, entry=index))
                continue
            key = tuple(normalize(raw[name]) for name, normalize in key_fields.items())
            if raw["status"] not in STATUSES:
                registry.errors.append(LintError(ErrorKind.INVALID_STATUS, key, index))
            elif key in seen:
                registry.errors.append(LintError(ErrorKind.DUPLICATE_ENTRY, key, index))
            else:
                seen.add(key)
                registry.entries.append(Entry(key, raw["status"], raw["reason"]))
        return registry

    def check(self, found: Collection[Key]) -> list[LintError]:
        """Return one error per key in `found` without an entry, and per entry whose key is not in `found`."""
        registered = {entry.key for entry in self.entries}
        errors = [LintError(ErrorKind.UNLISTED, key) for key in sorted(set(found) - registered)]
        errors += [LintError(ErrorKind.STALE_ENTRY, entry.key) for entry in self.entries if entry.key not in found]
        return errors


# === Output === #


def _all_fields(key_fields: Collection[str]) -> tuple[str, ...]:
    return (*key_fields, "status", "reason")


def format_invalid_entry(error: LintError, path: Path, key_fields: Collection[str]) -> str:
    """Return the message for an `error` found when parsing the registry at `path`."""
    if error.kind == ErrorKind.INVALID_REGISTRY:
        return f"{path.as_posix()}: expected a top-level 'entries' list"
    where = f"{path.as_posix()}: entry #{error.entry}"
    match error.kind:
        case ErrorKind.INVALID_FIELDS:
            return f"{where}: expected exactly the fields {', '.join(_all_fields(key_fields))}"
        case ErrorKind.INVALID_VALUE:
            return f"{where}: every field must be a non-empty string"
        case ErrorKind.INVALID_STATUS:
            return f"{where}: status must be one of {', '.join(STATUSES)}"
        case ErrorKind.DUPLICATE_ENTRY:
            return f"{where}: duplicate entry for {' '.join(error.key)}"
    raise ValueError(f"not a parsing error: {error}")


def format_summary(entries: Collection[Entry], name: str) -> str:
    """Return a one-line count of `entries` per status, calling them `name` exceptions."""
    counts = Counter(entry.status for entry in entries)
    return f"{len(entries)} {name} exceptions: " + ", ".join(f"{counts[s]} {s}" for s in STATUSES)
