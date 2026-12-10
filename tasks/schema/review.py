"""
Review of the Agent config schema changes of a PR, posted as a PR comment by CI.

``dda inv schema.review`` compares the settings and sections of the schemas of
HEAD with the ones of its merge base (added, removed, renamed and changed
nodes), and raises warnings about the nodes the PR changes. The report doesn't
block the PR: errors are enforced by ``dda inv schema.lint``.
"""

from __future__ import annotations

import glob
import json
import os
import tempfile
from dataclasses import dataclass, field

from invoke import task

from tasks.schema.lint import SCHEMA_DIR, walk_nodes
from tasks.schema.merge_schema import resolve_schema

_INTRO = "Changes to the Agent config schemas (`pkg/config/schema/yaml`). This report doesn't block the PR."

# Above this number of rows, the table of changes is folded.
_MAX_UNFOLDED_ROWS = 30

# Values longer than this are named but not shown, like descriptions.
_MAX_VALUE_LENGTH = 40


@dataclass
class Change:
    kind: str  # added, removed, renamed or changed
    schema: str
    path: str
    node_type: str
    base: dict | None = None
    head: dict | None = None
    former_path: str = ""
    changed_keys: list[str] = field(default_factory=list)


def schema_label(schema_file):
    """Return the name of a schema from its file name: core for core_schema.yaml."""
    return os.path.basename(schema_file).removesuffix("_schema.yaml")


def load_schemas(schema_dir):
    """Return the resolved schemas of *schema_dir*, by label."""
    paths = sorted(glob.glob(os.path.join(schema_dir, "*_schema.yaml")))
    return {schema_label(path): resolve_schema(path) for path in paths}


def flatten(schema):
    """Return the nodes of *schema* by dotted path, without the children of the sections.

    The properties of an object setting are part of the setting, so they are kept.
    """
    return {
        path: {k: v for k, v in node.items() if k != "properties" or node.get("node_type") != "section"}
        for path, node in walk_nodes(schema)
    }


def _changed_keys(base, head):
    return sorted(key for key in set(base) | set(head) if base.get(key) != head.get(key))


def compare_schemas(base_schemas, head_schemas):
    """Return the changes of the nodes of *head_schemas* compared with *base_schemas*."""
    changes = []
    for label in sorted(set(base_schemas) | set(head_schemas)):
        base = flatten(base_schemas.get(label, {}))
        head = flatten(head_schemas.get(label, {}))
        removed = set(base) - set(head)

        for path, node in head.items():
            node_type = node.get("node_type", "")
            if path in base:
                keys = _changed_keys(base[path], node)
                if keys:
                    changes.append(Change("changed", label, path, node_type, base[path], node, changed_keys=keys))
                continue
            former = next((name for name in node.get("renamed_from") or {} if name in removed), None)
            if former is None:
                changes.append(Change("added", label, path, node_type, head=node))
                continue
            removed.discard(former)
            old = base[former]
            keys = [key for key in _changed_keys(old, node) if key != "renamed_from"]
            changes.append(Change("renamed", label, path, node_type, old, node, former, keys))

        for path in sorted(removed):
            changes.append(Change("removed", label, path, base[path].get("node_type", ""), base=base[path]))
    return changes


# ---------------------------------------------------------------------------
# Warnings: each check takes a Change that isn't a removal, and returns a list of warning strings.
# ---------------------------------------------------------------------------


def warn_description_without_public_visibility(change):
    """Warn when a setting that isn't public gets a description, as it is added or later."""
    node, base = change.head, change.base or {}
    if node.get("node_type") != "setting" or node.get("visibility") == "public" or not node.get("description"):
        return []
    if base.get("description"):
        return []
    return [
        f"Setting '{change.path}' has a description but no `visibility: public`. Descriptions are meant for users, "
        "and only public settings show theirs in the configuration examples shipped with the Agent "
        "(datadog.yaml.example and system-probe.yaml.example).\n"
        "  - To make this setting public, add `visibility: public`.\n"
        "  - To leave a note for Agent developers, use the `comment` key instead of `description`.\n"
        "  - To keep the description without making the setting public yet, ignore this warning."
    ]


def warn_new_setting_without_documentation(change):
    """Warn when a setting is added without a description or a comment."""
    node = change.head
    if change.kind != "added" or node.get("node_type") != "setting" or node.get("description") or node.get("comment"):
        return []
    return [
        f"Setting '{change.path}' has neither a `description` nor a `comment`. Every setting should have one, so that "
        "nobody needs to read the code to know what it does.\n"
        "  - If the setting is public, or will be, add a `description`: it is meant for users.\n"
        "  - Otherwise, add a `comment`: it is meant for Agent developers."
    ]


WARNING_CHECKS = [warn_description_without_public_visibility, warn_new_setting_without_documentation]


def review_warnings(changes, checks=None):
    """Return the warnings of *checks* (WARNING_CHECKS by default) about the nodes added, renamed or changed."""
    checks = WARNING_CHECKS if checks is None else checks
    return [w for c in changes if c.kind != "removed" for check in checks for w in check(c)]


def _value(value):
    if value is None:
        return "—"
    text = json.dumps(value, sort_keys=True).replace("|", "\\|")
    # A code span holding a backtick needs a longer fence, padded with spaces.
    return f"`` {text} ``" if "`" in text else f"`{text}`"


def _short(value):
    return value is None or len(json.dumps(value, sort_keys=True)) <= _MAX_VALUE_LENGTH


def _key_change(key, base, head):
    old, new = base.get(key), head.get(key)
    if key == "visibility" and "public" in (old, new):
        return "now public facing" if new == "public" else "no longer public facing"
    if _short(old) and _short(new):
        return f"{key}: {_value(old)} → {_value(new)}"
    return key


def _node(change):
    # Only sections are marked, as most rows are settings.
    return f"`{change.path}` (section)" if change.node_type == "section" else f"`{change.path}`"


def _details(change):
    if change.kind == "added":
        node = change.head
        details = [f"`{node['type']}`"] if "type" in node else []
        if "default" in node:
            details.append(f"default: {_value(node['default'])}")
        if node.get("visibility") == "public":
            details.append("public facing")
        return ", ".join(details)
    if change.kind == "removed":
        return ""
    details = [f"from `{change.former_path}`"] if change.kind == "renamed" else []
    details += [_key_change(key, change.base, change.head) for key in change.changed_keys]
    return "<br>".join(details)


def _totals(changes):
    counts = {}
    for change in changes:
        counts[change.kind] = counts.get(change.kind, 0) + 1
    return ", ".join(f"{counts[kind]} {kind}" for kind in ("added", "removed", "renamed", "changed") if kind in counts)


def _quote_lines(text):
    """Continue a multi-line list item of a quote: its next lines are indented under the item."""
    return "\n>   ".join(text.splitlines())


def render_report(changes, warnings, baseline_ref):
    """Return the Markdown review, or an empty string when there is nothing to report."""
    # An added section always comes with the settings it contains, which the linter requires: they are its rows.
    changes = [c for c in changes if not (c.kind == "added" and c.node_type == "section")]
    if not changes and not warnings:
        return ""
    lines = [f"{_INTRO} Compared with the merge base {baseline_ref}.", ""]

    if warnings:
        lines += [
            f"> [!WARNING]\n> {len(warnings)} schema warning{'s' if len(warnings) > 1 else ''}:",
            *(f"> - {_quote_lines(w)}" for w in warnings),
            "",
        ]

    if changes:
        table = [
            "| Change | Node | Schema | Details |",
            "|---|---|---|---|",
            *(f"| {c.kind} | {_node(c)} | {c.schema} | {_details(c)} |" for c in changes),
        ]
        lines += [f"**{_totals(changes)}**", ""]
        if len(changes) > _MAX_UNFOLDED_ROWS:
            lines += ["<details><summary>Changes</summary>", "", *table, "", "</details>"]
        else:
            lines += table
    else:
        lines.append("No setting or section changes.")
    return "\n".join(lines) + "\n"


def _extract_schemas(ctx, ref, dest):
    """Extract the schema directory of *ref* into *dest*, and return its path, or None if *ref* has no schema."""
    if not ctx.run(f"git cat-file -e {ref}:{SCHEMA_DIR}", warn=True, hide=True).ok:
        return None
    ctx.run(f"git archive {ref} {SCHEMA_DIR} | tar -x -C {dest}", hide=True)
    return os.path.join(dest, SCHEMA_DIR)


@task
def review(ctx, report_file="", baseline_ref=""):
    """
    Compares the config schemas of HEAD with the ones of its merge base, and raises warnings about the changed nodes.

    The Markdown report is printed and, if --report-file is set, written to that file, which is left empty when there
    is nothing to report. --baseline-ref overrides the merge base.
    """
    from tasks.git import get_ancestor
    from tasks.libs.common.git import get_commit_sha, get_current_branch

    if not baseline_ref:
        baseline_ref = get_ancestor(ctx, os.environ.get("CI_COMMIT_REF_NAME") or get_current_branch(ctx))
    baseline_ref = get_commit_sha(ctx, commit=baseline_ref)

    with tempfile.TemporaryDirectory() as tmpdir:
        base_dir = _extract_schemas(ctx, baseline_ref, tmpdir)
        if base_dir is None:
            # Without a baseline, every node would be reported as added.
            print(f"The merge base {baseline_ref} has no config schema to compare with")
            changes = []
        else:
            changes = compare_schemas(load_schemas(base_dir), load_schemas(SCHEMA_DIR))

    body = render_report(changes, review_warnings(changes), baseline_ref)
    print(body or f"No config schema change to report against the merge base {baseline_ref}")
    if report_file:
        with open(report_file, "w") as f:
            f.write(body)
