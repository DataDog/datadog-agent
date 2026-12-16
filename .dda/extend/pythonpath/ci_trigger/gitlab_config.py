# SPDX-FileCopyrightText: 2026-present Datadog, Inc. <dev@datadoghq.com>
#
# SPDX-License-Identifier: MIT
"""Load the GitLab CI configuration locally: `include: local`, `extends` and `!reference`.

The GitLab lint API would need a GitLab token, which the command must not require. Only what the
command needs is resolved: job definitions (`needs`, `stage`, `rules`, `variables`, `parallel`).
"""

from __future__ import annotations

import copy
import itertools
import re
import subprocess
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path, PurePosixPath

import yaml

RESERVED_KEYS = frozenset(
    {
        "default",
        "include",
        "stages",
        "variables",
        "workflow",
        "image",
        "services",
        "cache",
        "before_script",
        "after_script",
        "spec",
    }
)

# "name: [a, b]" (parallel matrix) or "name 1/3" (parallel N)
_MATRIX_SUFFIX = re.compile(r": \[.*\]$")
_PARALLEL_SUFFIX = re.compile(r" \d+/\d+$")


class GitlabConfigError(Exception):
    pass


class Reference(list):
    """A `!reference [job, key, ...]` node, resolved after loading."""


class _Loader(yaml.SafeLoader):
    pass


_Loader.add_constructor("!reference", lambda loader, node: Reference(loader.construct_sequence(node)))


def base_job_name(pipeline_job_name: str) -> str:
    """Name of the configuration job a pipeline job comes from."""
    return _PARALLEL_SUFFIX.sub("", _MATRIX_SUFFIX.sub("", pipeline_job_name))


@dataclass(frozen=True)
class Need:
    job: str
    optional: bool = False


def file_reader(root: Path, ref: str | None = None) -> Callable[[str], str | None]:
    """Read repo files at `ref` through git when given, else from the working tree."""
    root = Path(root)

    def read(path: str) -> str | None:
        if ref is None:
            file = root / path
            return file.read_text(encoding="utf-8") if file.is_file() else None
        result = subprocess.run(["git", "show", f"{ref}:{path}"], cwd=root, capture_output=True, text=True, check=False)
        return result.stdout if result.returncode == 0 else None

    return read


def file_lister(root: Path, ref: str | None = None) -> Callable[[], list[str]]:
    root = Path(root)

    def list_files() -> list[str]:
        args = ["git", "ls-tree", "-r", "--name-only", ref] if ref else ["git", "ls-files"]
        result = subprocess.run(args, cwd=root, capture_output=True, text=True, check=False)
        if result.returncode != 0:
            raise GitlabConfigError(f"`{' '.join(args)}` failed: {result.stderr.strip()}")
        return result.stdout.splitlines()

    return list_files


def _deep_merge(base: dict, override: dict) -> dict:
    """GitLab `extends` semantics: hashes merge deeply, everything else is replaced."""
    merged = copy.deepcopy(base)
    for key, value in override.items():
        if isinstance(value, dict) and isinstance(merged.get(key), dict):
            merged[key] = _deep_merge(merged[key], value)
        else:
            merged[key] = copy.deepcopy(value)
    return merged


def _include_paths(include, list_files: Callable[[], list[str]]) -> list[tuple[str, list | None]]:
    """The local files an `include` pulls in, each with the `rules` of its include entry (or None)."""
    if include is None:
        return []
    entries = include if isinstance(include, list) else [include]
    paths: list[tuple[str, list | None]] = []
    for entry in entries:
        if isinstance(entry, str):
            local = entry if not entry.startswith(("http://", "https://")) else None
        elif isinstance(entry, dict):
            local = entry.get("local")
        else:
            local = None
        if not local:
            # remote/project/template/component includes are not followed
            continue
        local = local.lstrip("/")
        rules = entry.get("rules") if isinstance(entry, dict) else None
        if any(c in local for c in "*?["):
            # GitLab: `*` does not cross directories, `**` does.
            regex = re.compile(
                "^" + re.escape(local).replace(r"\*\*", ".*").replace(r"\*", "[^/]*").replace(r"\?", "[^/]") + "$"
            )
            paths.extend((p, rules) for p in sorted(p for p in list_files() if regex.match(p)))
        else:
            paths.append((local, rules))
    return paths


class GitlabConfig:
    def __init__(self, raw: dict, include_rules: dict[str, list[tuple[list, ...]]] | None = None):
        self.raw = raw
        self._resolved: dict[str, dict] = {}
        # Top-level key -> the ways its file was included: for each, the `include:rules` of the include entries
        # it was pulled in through. The key is part of the pipeline when one of them is.
        self._include_rules = include_rules or {}
        # Keys merged from files included under different `include:rules`: which definition applies depends on
        # which files the pipeline includes, so their merged definition can't be trusted
        self.mixed_origins: frozenset[str] = frozenset()

    @classmethod
    def load(
        cls,
        read: Callable[[str], str | None],
        list_files: Callable[[], list[str]],
        entry_point: str = ".gitlab-ci.yml",
    ) -> GitlabConfig:
        merged: dict = {}
        # key -> [(file, include rules chain)], one entry per way the defining file was included
        origins: dict[str, list[tuple[str, tuple[list, ...]]]] = {}

        # GitLab merges a file each time it is included, in order: the last inclusion wins.
        def load_file(path: str, stack: tuple[str, ...] = (), include_rules: tuple[list, ...] = ()) -> None:
            path = str(PurePosixPath(path))
            if path in stack:
                raise GitlabConfigError(f"include cycle: {' -> '.join((*stack, path))}")
            content = read(path)
            if content is None:
                raise GitlabConfigError(f"included file not found: {path}")
            # A file can have a `spec:` header document before the content.
            documents = [d for d in yaml.load_all(content, Loader=_Loader) if d]
            for document in documents:
                if not isinstance(document, dict) or set(document) == {"spec"}:
                    continue
                for included, rules in _include_paths(document.get("include"), list_files):
                    load_file(
                        included,
                        (*stack, path),
                        (*include_rules, rules) if rules is not None else include_rules,
                    )
                for key, value in document.items():
                    if key == "include":
                        continue
                    origins.setdefault(key, []).append((path, include_rules))
                    if isinstance(value, dict) and isinstance(merged.get(key), dict):
                        merged[key] = _deep_merge(merged[key], value)
                    else:
                        merged[key] = value

        load_file(entry_point)
        include_rules, mixed = {}, set()
        for key, entries in origins.items():
            chains = {repr(chain): chain for _, chain in entries}
            if len({path for path, _ in entries}) > 1 and len(chains) > 1:
                # Different files define the key under different conditions
                mixed.add(key)
            if all(chain for chain in chains.values()):
                include_rules[key] = list(chains.values())
        config = cls(merged, include_rules)
        config.mixed_origins = frozenset(mixed)
        return config

    # -- jobs -----------------------------------------------------------------

    def include_rules(self, name: str) -> list[tuple[list, ...]]:
        """How the file defining `name` was included: for each inclusion, its chain of `include:rules`.

        Empty when the file is included unconditionally at least once.
        """
        return [
            tuple(self._resolve_references(rules, ("include", name)) for rules in chain)
            for chain in self._include_rules.get(name, [])
        ]

    @property
    def job_names(self) -> list[str]:
        return sorted(
            name
            for name, value in self.raw.items()
            if not name.startswith(".") and name not in RESERVED_KEYS and isinstance(value, dict)
        )

    def job(self, name: str) -> dict:
        """The job with `extends` applied and `!reference` resolved."""
        if name not in self._resolved:
            self._resolved[name] = self._resolve_references(self._extended(name, ()), (name,))
        return self._resolved[name]

    def instance_names(self, name: str) -> list[str]:
        """The names of the pipeline jobs `name` creates: one per `parallel` index or `parallel:matrix` combination."""
        parallel = self.job(name).get("parallel")
        if parallel is None:
            return [name]
        if isinstance(parallel, int):
            return [f"{name} {index}/{parallel}" for index in range(1, parallel + 1)]
        if isinstance(parallel, dict) and "matrix" in parallel:
            names = []
            for entry in _flatten(parallel["matrix"]):
                if not isinstance(entry, dict):
                    raise GitlabConfigError(f"{name}: unexpected parallel:matrix entry {entry!r}")
                values = [value if isinstance(value, list) else [value] for value in entry.values()]
                names += [f"{name}: [{', '.join(str(v) for v in combo)}]" for combo in itertools.product(*values)]
            return names
        raise GitlabConfigError(f"{name}: unsupported `parallel: {parallel!r}`")

    def needs(self, name: str) -> list[Need] | None:
        """The jobs `name` needs, or None when it has no `needs:` (it waits on all earlier stages)."""
        needs = self.job(name).get("needs")
        if needs is None:
            return None
        result = []
        for need in _flatten(needs):
            if isinstance(need, str):
                result.append(Need(need))
            elif isinstance(need, dict) and "job" in need and "pipeline" not in need and "project" not in need:
                result.append(Need(need["job"], optional=bool(need.get("optional", False))))
        return result

    def _extended(self, name: str, stack: tuple[str, ...]) -> dict:
        if name in stack:
            raise GitlabConfigError(f"`extends` cycle: {' -> '.join((*stack, name))}")
        node = self.raw.get(name)
        if not isinstance(node, dict):
            raise GitlabConfigError(f"unknown job or template {name!r}")
        parents = node.get("extends") or []
        if isinstance(parents, str):
            parents = [parents]
        result: dict = {}
        for parent in parents:
            result = _deep_merge(result, self._extended(parent, (*stack, name)))
        own = {k: v for k, v in node.items() if k != "extends"}
        return _deep_merge(result, own)

    def _lookup(self, path: list, stack: tuple) -> object:
        head, *keys = path
        if head in self.raw and isinstance(self.raw[head], dict):
            value: object = self._extended(head, ())
        else:
            value = self.raw.get(head)
        for key in keys:
            if not isinstance(value, dict) or key not in value:
                raise GitlabConfigError(f"!reference {list(path)} does not resolve")
            value = value[key]
        return self._resolve_references(value, (*stack, tuple(path)))

    def _resolve_references(self, value, stack: tuple):
        if isinstance(value, Reference):
            if tuple(value) in stack:
                raise GitlabConfigError(f"!reference cycle on {list(value)}")
            return self._lookup(list(value), stack)
        if isinstance(value, dict):
            return {k: self._resolve_references(v, stack) for k, v in value.items()}
        if isinstance(value, list):
            return [self._resolve_references(v, stack) for v in value]
        return value


def _flatten(items) -> list:
    """GitLab flattens nested arrays produced by `!reference` (up to 10 levels)."""
    flat = []
    for item in items if isinstance(items, list) else [items]:
        if isinstance(item, list):
            flat.extend(_flatten(item))
        else:
            flat.append(item)
    return flat
