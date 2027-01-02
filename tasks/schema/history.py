"""
Git history of a setting or section in the Agent configuration schemas.

Used by ``dda inv schema.locate --history``. For every commit that touched
``pkg/config/schema``, the setting is re-resolved from that commit's files
(following ``$ref`` sub-files), so the history survives the schema files being
moved or split. Only commits where the resolved node changes are reported, each
with the first Agent release that contains it.

Former names listed in the setting's ``renamed_from`` get their own history, so
the timeline of a setting from before a rename is not lost.
"""

import json
import os
import posixpath
import re
import subprocess
from dataclasses import dataclass, field
from functools import lru_cache

import yaml

from tasks.schema.merge_schema import _INLINE_STRIPPED_KEYS

SCHEMA_ROOT = "pkg/config/schema"

_LOADER = getattr(yaml, "CSafeLoader", yaml.SafeLoader)

_RELEASE_TAG_RE = re.compile(r"^7\.(\d+)\.(\d+)(?:-rc\.(\d+))?$")

# Changed keys listed per commit before collapsing the rest into "+N more".
_MAX_CHANGED_KEYS = 2


def repo_root():
    """Return the root of the git work tree containing the current directory."""
    return _repo_root(os.getcwd())


@lru_cache(maxsize=None)
def _repo_root(cwd):
    out = subprocess.run(["git", "rev-parse", "--show-toplevel"], cwd=cwd, capture_output=True, text=True, check=True)
    return os.path.realpath(out.stdout.strip())


def _git(*args):
    return subprocess.run(["git", *args], cwd=repo_root(), capture_output=True, text=True, check=True).stdout


def repo_path(path):
    """Return *path* relative to the repository root, with ``/`` separators (as git reports it)."""
    relative = os.path.relpath(os.path.realpath(path), repo_root())
    return relative.replace(os.sep, "/")


# ---------------------------------------------------------------------------
# Reading schema files at arbitrary commits
# ---------------------------------------------------------------------------


class _Unsure(Exception):
    """The text scan cannot tell where a key is; the whole file must be parsed."""


def _find_key(text, start, end, indent, key):
    """Return ``(line_start, value_start)`` of the ``<key>:`` line at exactly *indent* in ``text[start:end]``.

    Returns None when the key is absent. Raises _Unsure when the key may be
    written in another form at that position (quoted), which only a full parse
    can tell.
    """
    escaped = re.escape(key)
    match = re.compile(rf"^ {{{indent}}}{escaped}:(?=[ \t\n]|$)", re.M).search(text, start, end)
    if match:
        return match.start(), match.end()
    if re.compile(rf"^ {{{indent}}}[\"']{escaped}[\"'][ \t]*:", re.M).search(text, start, end):
        raise _Unsure
    return None


def _block_end(text, start, end, indent):
    """Return the offset of the first content line after the line at *start* indented at most *indent*."""
    line_end = text.find("\n", start, end)
    if line_end < 0:
        return end
    match = re.compile(rf"^ {{0,{indent}}}[^ \t\n#]", re.M).search(text, line_end + 1, end)
    return match.start() if match else end


def _first_content_indent(text, start, end):
    """Return the indent of the first content line in ``text[start:end]``, or None."""
    match = _CONTENT_LINE_RE.search(text, start, end)
    return len(match.group(1)) if match else None


_CONTENT_LINE_RE = re.compile(r"^( *)[^ \t\n#]", re.M)


def _only_comment(text, start, end):
    """True if ``text[start:end]`` (the rest of a line) holds nothing but blanks or a comment."""
    rest = text[start:end].split("\n", 1)[0].strip()
    return not rest or rest.startswith("#")


def _parse_block(text, start, end, indent, key):
    """Parse the ``<key>: ...`` block ``text[start:end]`` and return its value."""
    dedented = "\n".join(line[indent:] for line in text[start:end].split("\n"))
    parsed = yaml.load(dedented, Loader=_LOADER)
    if not isinstance(parsed, dict) or list(parsed) != [key]:
        raise _Unsure
    return parsed[key]


def _is_ref(node):
    return isinstance(node, dict) and len(node) == 1 and "$ref" in node


def _scan_find(text, parts):
    """Text-scan equivalent of :func:`_parsed_find`, parsing only the block of the matched key.

    Relies on the schema being block-style YAML, where every ``properties``
    child starts with ``<name>:`` at the same indent. Raises _Unsure when that
    does not hold, so the caller falls back to a full parse.
    """
    start, end, indent = 0, len(text), 0
    for i, part in enumerate(parts):
        props = _find_key(text, start, end, indent, "properties")
        if props is None:
            return i, None
        if not _only_comment(text, props[1], end):
            if text[props[1] : end].split("\n", 1)[0].split("#", 1)[0].strip() == "{}":
                return i, None
            raise _Unsure  # flow-style mapping on the same line
        props_end = _block_end(text, props[0], end, indent)
        child = _first_content_indent(text, props[1], props_end)
        if child is None or child <= indent:
            return i, None
        key = _find_key(text, props[1], props_end, child, part)
        if key is None:
            return i, None
        key_end = _block_end(text, key[0], props_end, child)
        if i == len(parts) - 1:
            return i + 1, _parse_block(text, key[0], key_end, child, part)
        if not _only_comment(text, key[1], key_end):
            # Inline value: only a {$ref: ...} flow mapping can be followed.
            node = _parse_block(text, key[0], key_end, child, part)
            if _is_ref(node):
                return i + 1, node
            if isinstance(node, dict):
                raise _Unsure
            return i + 1, None
        body = _CONTENT_LINE_RE.search(text, key[1], key_end)
        if body is None:
            return i + 1, None
        if text.startswith("$ref:", body.end() - 1):
            node = _parse_block(text, key[0], key_end, child, part)
            if _is_ref(node):
                return i + 1, node
        start, end, indent = key[1], key_end, len(body.group(1))
    return len(parts), None


def _parsed_find(document, parts):
    """Walk *parts* under ``properties`` in a parsed *document*.

    Returns ``(consumed, node)``: the node of the last consumed part, stopping
    early at a ``$ref`` node. ``node`` is None when a part is missing.
    """
    node = document
    for i, part in enumerate(parts):
        props = node.get("properties") if isinstance(node, dict) else None
        if not isinstance(props, dict) or part not in props:
            return i, None
        node = props[part]
        if _is_ref(node):
            return i + 1, node
    return len(parts), node


class BlobReader:
    """Read schema files at a given commit through one ``git cat-file --batch`` process.

    Parsing a whole multi-thousand line schema file for each of its hundreds of
    revisions is slow, so :meth:`find` only parses the block of the requested
    key, and every result is cached by blob id.
    """

    def __init__(self):
        self._proc = subprocess.Popen(
            ["git", "cat-file", "--batch"], cwd=repo_root(), stdin=subprocess.PIPE, stdout=subprocess.PIPE
        )
        self._oids = {}
        self._texts = {}
        self._parsed = {}
        self._found = {}

    def close(self):
        self._proc.stdin.close()
        self._proc.wait()

    def __enter__(self):
        return self

    def __exit__(self, *_):
        self.close()

    def _oid(self, rev, path):
        """Return the blob id of *path* at *rev*, or None if it does not exist there."""
        if (rev, path) in self._oids:
            return self._oids[rev, path]
        self._proc.stdin.write(f"{rev}:{path}\n".encode())
        self._proc.stdin.flush()
        header = self._proc.stdout.readline().split()
        oid = None
        if header[-1] != b"missing":
            oid, size = header[0], int(header[2])
            data = self._proc.stdout.read(size)
            self._proc.stdout.read(1)  # trailing newline
            if oid not in self._texts:
                self._texts[oid] = data.decode()
        self._oids[rev, path] = oid
        return oid

    def exists(self, rev, path):
        return self._oid(rev, path) is not None

    def load(self, rev, path):
        """Return the fully parsed YAML of *path* at *rev*, or None if the file does not exist there."""
        oid = self._oid(rev, path)
        if oid is None:
            return None
        if oid not in self._parsed:
            self._parsed[oid] = yaml.load(self._texts[oid], Loader=_LOADER)
        return self._parsed[oid]

    def find(self, rev, path, parts):
        """Return ``(consumed, node)`` for *parts* in *path* at *rev* (see :func:`_parsed_find`)."""
        oid = self._oid(rev, path)
        if oid is None:
            return 0, None
        key = (oid, tuple(parts))
        if key not in self._found:
            try:
                self._found[key] = _scan_find(self._texts[oid], parts)
            except (_Unsure, yaml.YAMLError):
                self._found[key] = _parsed_find(self.load(rev, path), parts)
        return self._found[key]


@dataclass
class _State:
    """A setting resolved at one commit.

    ``deps`` holds every file read to resolve it: when a commit changes none of
    them, the setting is unchanged and does not need to be resolved again.
    """

    node: object
    deps: frozenset
    has_schema: bool


def _strip_inline_keys(node):
    if isinstance(node, dict):
        return {k: v for k, v in node.items() if k not in _INLINE_STRIPPED_KEYS}
    return node


def _resolve_refs(reader, rev, node, base_dir, deps):
    """Inline every ``$ref`` found in *node*, reading the targets at *rev*."""
    if isinstance(node, dict):
        if _is_ref(node):
            target = posixpath.normpath(posixpath.join(base_dir, node["$ref"]))
            deps.add(target)
            sub = _strip_inline_keys(reader.load(rev, target))
            return _resolve_refs(reader, rev, sub, posixpath.dirname(target), deps)
        return {k: _resolve_refs(reader, rev, v, base_dir, deps) for k, v in node.items()}
    if isinstance(node, list):
        return [_resolve_refs(reader, rev, v, base_dir, deps) for v in node]
    return node


def resolve_at(reader, rev, top_paths, parts):
    """Resolve the dotted *parts* at *rev*.

    *top_paths* lists every path the schema top file had over time; the first
    one present at *rev* is used.
    """
    deps = set(top_paths)
    top = next((path for path in top_paths if reader.exists(rev, path)), None)
    if top is None:
        return _State(None, frozenset(deps), has_schema=False)

    current_file = top
    remaining = list(parts)
    while True:
        consumed, node = reader.find(rev, current_file, remaining)
        if node is None:
            return _State(None, frozenset(deps), has_schema=True)
        remaining = remaining[consumed:]
        if not _is_ref(node):
            break
        current_file = posixpath.normpath(posixpath.join(posixpath.dirname(current_file), node["$ref"]))
        deps.add(current_file)
        if not remaining:
            node = _strip_inline_keys(reader.load(rev, current_file))
            break
    node = _resolve_refs(reader, rev, node, posixpath.dirname(current_file), deps)
    return _State(node, frozenset(deps), has_schema=True)


# ---------------------------------------------------------------------------
# Commit list
# ---------------------------------------------------------------------------


@dataclass
class Commit:
    sha: str
    parents: list
    date: str
    subject: str
    changed: set = field(default_factory=set)


def list_commits(root=SCHEMA_ROOT):
    """Return every commit that touched *root*, parents before children.

    Parents are the rewritten ones from path-limited history (the nearest
    ancestor that also touched *root*). Renames are disabled so a moved file
    shows up under both its old and new path.
    """
    out = _git(
        "log",
        "--topo-order",
        "--reverse",
        "--parents",
        "--no-renames",
        "--name-only",
        "--date=short",
        "--format=%x1e%H %P%x1f%ad%x1f%s",
        "--",
        root,
    )
    commits = []
    for record in out.split("\x1e")[1:]:
        header, _, files = record.partition("\n")
        hashes, date, subject = header.split("\x1f", 2)
        sha, *parents = hashes.split()
        commits.append(Commit(sha, parents, date, subject, {f for f in files.splitlines() if f}))
    return commits


def top_file_paths(top_file):
    """Return every repository-relative path *top_file* had in history, current path first."""
    top_file = repo_path(top_file)
    followed = _git("log", "--follow", "--name-only", "--format=", "--", top_file)
    # --follow misses moves that also rewrote much of the file: any former file
    # with the same name under the schema root is also a former location.
    same_name = _git("log", "--name-only", "--format=", "--", f":(glob){SCHEMA_ROOT}/**/{posixpath.basename(top_file)}")
    paths = [top_file]
    for line in (followed + same_name).splitlines():
        if line and line not in paths:
            paths.append(line)
    return paths


# ---------------------------------------------------------------------------
# Agent release lookup
# ---------------------------------------------------------------------------


class ReleaseResolver:
    """Map a commit to the first Agent 7 release containing it, based on local tags."""

    def __init__(self, release_json=None):
        self._cache = {}
        self._milestone = None
        try:
            with open(release_json or os.path.join(repo_root(), "release.json")) as f:
                self._milestone = json.load(f).get("current_milestone")
        except (OSError, ValueError):
            pass

    def unreleased_label(self):
        return f"{self._milestone} (unreleased)" if self._milestone else "unreleased"

    def version(self, sha):
        if sha not in self._cache:
            self._cache[sha] = self._first_release(_git("tag", "--contains", sha, "--list", "7.*").split())
        return self._cache[sha]

    def _first_release(self, tags):
        """Return the earliest release among *tags*: its final tag if present, else its first rc."""
        releases = {}
        for tag in tags:
            m = _RELEASE_TAG_RE.match(tag)
            if m:
                rc = float("inf") if m[3] is None else int(m[3])
                releases.setdefault((int(m[1]), int(m[2])), []).append((rc, tag))
        if not releases:
            return self.unreleased_label()
        candidates = releases[min(releases)]
        final = [tag for rc, tag in candidates if rc == float("inf")]
        return final[0] if final else min(candidates)[1]


# ---------------------------------------------------------------------------
# History computation
# ---------------------------------------------------------------------------


def _changed_keys(old, new):
    """Return the sorted keys whose value differs between two node dicts.

    For sections, changes under ``properties`` are reported by child name.
    """
    if not isinstance(old, dict) or not isinstance(new, dict):
        return []
    keys = []
    for key in sorted(set(old) | set(new)):
        if old.get(key) == new.get(key):
            continue
        if key == "properties" and isinstance(old.get(key), dict) and isinstance(new.get(key), dict):
            keys.extend(
                sorted(child for child in set(old[key]) | set(new[key]) if old[key].get(child) != new[key].get(child))
            )
            continue
        keys.append(key)
    return keys


def _describe(old, new):
    if old is None:
        return "added"
    if new is None:
        return "removed"
    keys = _changed_keys(old, new)
    if not keys:
        return "changed"
    shown = ", ".join(keys[:_MAX_CHANGED_KEYS])
    if len(keys) > _MAX_CHANGED_KEYS:
        shown += f" +{len(keys) - _MAX_CHANGED_KEYS} more"
    return f"changed: {shown}"


def name_history(setting, top_paths, commits, reader, releases):
    """Return the history of the dotted *setting* name in one schema.

    Returns ``(events, final_node, predates_schema)``. ``events`` is a list of
    dicts ``{version, date, commit, change, subject}`` oldest first.
    ``predates_schema`` is True when the setting was already present in the
    commit that created the schema top file.
    """
    parts = setting.split(".")
    states = {}
    events = []
    predates_schema = False
    state = None
    for commit in commits:
        parent_states = [states[p] for p in commit.parents if p in states]
        if len(commit.parents) == 1 and parent_states and not (commit.changed & parent_states[0].deps):
            states[commit.sha] = parent_states[0]
            state = parent_states[0]
            continue

        state = resolve_at(reader, commit.sha, top_paths, parts)
        states[commit.sha] = state
        previous = [s.node for s in parent_states] or [None]
        if all(state.node != node for node in previous):
            if previous[0] is None and state.node is not None and not events:
                predates_schema = not any(s.has_schema for s in parent_states)
            events.append(
                {
                    "version": releases.version(commit.sha),
                    "date": commit.date,
                    "commit": commit.sha,
                    "change": _describe(previous[0], state.node),
                    "subject": commit.subject,
                }
            )
    final_node = state.node if state is not None else None
    return events, final_node, predates_schema


def setting_history(setting, top_file, commits=None, reader=None, releases=None):
    """Return the history dict of *setting* in the schema rooted at *top_file*, or None if it never existed.

    The dict is ``{introduced_in, predates_schema, commits, former_names}``.
    ``former_names`` maps each ``renamed_from`` entry of the latest known node
    to ``{deprecated_in, commits}``.
    """
    commits = list_commits() if commits is None else commits
    releases = releases or ReleaseResolver()
    top_paths = top_file_paths(top_file)
    owned_reader = reader is None
    reader = reader or BlobReader()
    try:
        events, final_node, predates = name_history(setting, top_paths, commits, reader, releases)
        if not events:
            return None
        last_node = final_node if final_node is not None else _last_known_node(setting, top_paths, commits, reader)
        former = {}
        renamed_from = last_node.get("renamed_from") if isinstance(last_node, dict) else None
        if isinstance(renamed_from, dict):
            for old_name, deprecated_in in renamed_from.items():
                old_events, _, _ = name_history(old_name, top_paths, commits, reader, releases)
                former[old_name] = {"deprecated_in": str(deprecated_in), "commits": old_events}
    finally:
        if owned_reader:
            reader.close()

    first_added = next((e for e in events if e["change"] == "added"), events[0])
    return {
        "introduced_in": first_added["version"],
        "predates_schema": predates,
        "commits": events,
        "former_names": former,
    }


def _last_known_node(setting, top_paths, commits, reader):
    """Return the node of a removed *setting* as it was right before its removal."""
    parts = setting.split(".")
    for commit in reversed(commits):
        node = resolve_at(reader, commit.sha, top_paths, parts).node
        if node is not None:
            return node
    return None


# ---------------------------------------------------------------------------
# Rendering
# ---------------------------------------------------------------------------


def _render_events(events, indent="  "):
    rows = [("Version", "Date", "Commit", "Change", "")] + [
        (e["version"], e["date"], e["commit"][:11], e["change"], e["subject"]) for e in events
    ]
    widths = [max(len(row[i]) for row in rows) for i in range(4)]
    return "\n".join(
        (
            indent + "  ".join(cell.ljust(width) for cell, width in zip(row[:4], widths, strict=False)) + "  " + row[4]
        ).rstrip()
        for row in rows
    )


def render_history(setting, schema, history):
    """Render a history dict (see :func:`setting_history`) as human-readable text."""
    introduced = history["introduced_in"]
    if history["predates_schema"]:
        introduced = f"<= {introduced} (present in the first schema commit; the setting predates the schema)"
    lines = [
        f"History of '{setting}' [{schema}]:",
        f"  Introduced in: {introduced}",
        "",
        _render_events(history["commits"]),
    ]
    for old_name, former in history["former_names"].items():
        lines += ["", f"  Former name '{old_name}' (renamed_from says deprecated in {former['deprecated_in']}):"]
        lines.append(
            _render_events(former["commits"]) if former["commits"] else "    never present in the schema history"
        )
    return "\n".join(lines)
