"""
Review of the Agent config schema changes of a PR, posted as a PR comment by CI.

``dda inv schema.review`` compares the settings and sections of the schemas of
HEAD with the ones of its merge base (added, removed, renamed and changed
nodes), and raises warnings about the nodes the PR changes. The warnings are
posted as review comments on the schema lines that raise them, by
``dda inv schema.post-review-comments``. The report doesn't block the PR: errors
are enforced by ``dda inv schema.lint``.
"""

from __future__ import annotations

import glob
import json
import os
import re
import tempfile
from dataclasses import dataclass, field

from invoke import task
from invoke.exceptions import Exit

from tasks.schema.lint import SCHEMA_DIR, walk_nodes
from tasks.schema.locate import _mapping_entry, locate_composed
from tasks.schema.merge_schema import resolve_schema

_INTRO = "Changes to the Agent config schemas (`pkg/config/schema/yaml`). This report doesn't block the PR."

# Above this number of rows, the table of changes is folded.
_MAX_UNFOLDED_ROWS = 30

# Values longer than this are named but not shown, like descriptions.
_MAX_VALUE_LENGTH = 40

_RENAMED_FROM_DOC = "https://datadoghq.dev/datadog-agent/impl/framework/config/reference/keyword/#renamed_from"

# Exit code of schema.post-review-comments when the PR head is a newer commit: its pipeline posts the comments.
STALE_PIPELINE_EXIT_CODE = 3

# Identifies the review comments of a warning: the comments without it are never edited or deleted.
_COMMENT_MARKER = "<!-- config-schema-review-warning: {} -->"


@dataclass
class Change:
    kind: str  # added, removed, renamed or changed
    schema: str
    path: str
    node_type: str
    base: dict | None = None
    head: dict | None = None
    former_paths: list[str] = field(default_factory=list)
    changed_keys: list[str] = field(default_factory=list)


@dataclass
class ReviewWarning:
    check: str
    change: Change
    message: str
    # The key of the node the warning is about (description), or None for the node itself.
    key: str | None = None
    # The line raising the warning in the PR diff, when the warning is posted as a review comment on it: a line of
    # the merge base (LEFT) for a removed node, of HEAD (RIGHT) otherwise.
    file: str = ""
    line: int = 0

    @property
    def side(self):
        return "LEFT" if self.change.kind == "removed" else "RIGHT"

    @property
    def id(self):
        return f"{self.check}:{self.change.schema}:{self.change.path}"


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
            # The removed nodes listed in renamed_from are renamed, into a new node or merged into an existing one.
            formers = [name for name in node.get("renamed_from") or {} if name in removed]
            if formers:
                removed.difference_update(formers)
                old = base.get(path, base[formers[0]])
                keys = [key for key in _changed_keys(old, node) if key != "renamed_from"]
                changes.append(Change("renamed", label, path, node_type, old, node, formers, keys))
            elif path in base:
                keys = _changed_keys(base[path], node)
                if keys:
                    changes.append(Change("changed", label, path, node_type, base[path], node, changed_keys=keys))
            else:
                changes.append(Change("added", label, path, node_type, head=node))

        for path in sorted(removed):
            changes.append(Change("removed", label, path, base[path].get("node_type", ""), base=base[path]))
    return changes


# ---------------------------------------------------------------------------
# Warnings: each check takes a Change, and returns a list of warning strings.
# ---------------------------------------------------------------------------


def warn_description_without_public_visibility(change):
    """Warn when a setting that isn't public gets a description, as it is added or later."""
    node, base = change.head, change.base or {}
    if (
        change.kind == "removed"
        or node.get("node_type") != "setting"
        or node.get("visibility") == "public"
        or not node.get("description")
    ):
        return []
    if base.get("description"):
        return []
    return [
        f"Setting '{change.path}' has a description but no `visibility: public`. Descriptions are meant for users, "
        "and only public settings show theirs in the configuration examples shipped with the Agent "
        "(datadog.yaml.example and system-probe.yaml.example).\n"
        "  - To make this setting public, add `visibility: public`.\n"
        "  - To leave a note for Agent developers, use the `comment` key instead of `description`.\n"
        "  - To keep the description without making the setting public yet, resolve this comment."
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


def warn_removed_setting(change):
    """Warn when a setting is removed: it breaks the configurations of the customers who set it."""
    node = change.base
    if change.kind != "removed" or node.get("node_type") != "setting":
        return []
    if node.get("visibility") == "public":
        exception = "  - This setting is public (`visibility: public`): it cannot be removed.\n"
    else:
        exception = (
            "  - Removing an experimental setting, or a private setting that customers never used, is accepted: "
            "resolve this comment.\n"
        )
    return [
        f"Setting '{change.path}' is removed. Removing a setting that customers use, or that is publicly documented, "
        "is a backward-incompatible change and is not accepted: configurations that set it would stop working as "
        "expected.\n"
        f"{exception}"
        "  - To rename or move a setting, please use the native solution provided by the schema: list the old name in "
        "`renamed_from` on the new setting. The Agent keeps reading the old name from configuration files and "
        "environment variables, with a deprecation warning. See the "
        f"[schema documentation for `renamed_from`]({_RENAMED_FROM_DOC})."
    ]


WARNING_CHECKS = [
    warn_description_without_public_visibility,
    warn_new_setting_without_documentation,
    warn_removed_setting,
]

# The key whose line a check's review comment goes on. The comment of the other checks goes on the node's own line.
_WARNING_KEYS = {warn_description_without_public_visibility: "description"}


def review_warnings(changes, checks=None):
    """Return the warnings of *checks* (WARNING_CHECKS by default) about the *changes*."""
    checks = WARNING_CHECKS if checks is None else checks
    return [
        ReviewWarning(check.__name__, c, message, _WARNING_KEYS.get(check))
        for c in changes
        for check in checks
        for message in check(c)
    ]


def warning_location(warning, schema_dir=SCHEMA_DIR):
    """Return the ``(file, line)`` of the schema source raising *warning* in *schema_dir*, or None if it isn't there.

    The file is relative to *schema_dir*.
    """
    top_file = os.path.join(schema_dir, f"{warning.change.schema}_schema.yaml")
    if not os.path.isfile(top_file):
        return None
    located = locate_composed(top_file, warning.change.path.split("."))
    if located is None:
        return None
    file, key_node, value_node = located
    entry = _mapping_entry(value_node, warning.key) if warning.key else None
    if entry is not None:
        key_node = entry[0]
    return os.path.relpath(file, schema_dir), key_node.start_mark.line + 1


_HUNK_HEADER = re.compile(r"^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@")


def diff_lines(diff):
    """Return the lines of the unified *diff* that a review comment can go on, by side (LEFT, RIGHT) and file."""
    lines = {"LEFT": {}, "RIGHT": {}}
    files = {}
    for row in diff.splitlines():
        for prefix, side in (("--- ", "LEFT"), ("+++ ", "RIGHT")):
            if row.startswith(prefix):
                path = row[len(prefix) :]
                files[side] = path[2:] if path.startswith(("a/", "b/")) else None
        match = _HUNK_HEADER.match(row)
        if not match:
            continue
        for side, start, count in (("LEFT", *match.group(1, 2)), ("RIGHT", *match.group(3, 4))):
            if files.get(side):
                start, count = int(start), int(count or 1)
                lines[side].setdefault(files[side], set()).update(range(start, start + count))
    return lines


def anchor_warnings(warnings, changed_lines, base_dir=None, head_dir=SCHEMA_DIR):
    """Set the file and line of the *warnings* raised by a line of *changed_lines* (see diff_lines).

    A removed node is found in the schemas of the merge base, extracted to *base_dir*, the others in *head_dir*.
    """
    for warning in warnings:
        schema_dir = base_dir if warning.side == "LEFT" else head_dir
        location = schema_dir and warning_location(warning, schema_dir)
        if not location:
            continue
        file = os.path.join(SCHEMA_DIR, location[0])
        if location[1] in changed_lines[warning.side].get(file, ()):
            warning.file, warning.line = file, location[1]


def review_comment_body(warning):
    return f"{_COMMENT_MARKER.format(warning.id)}\n" "> [!WARNING]\n> **Config schema review**: " + "\n> ".join(
        warning.message.splitlines()
    )


def review_comments(warnings):
    """Return the review comments to post for the *warnings* anchored on a line of the PR diff.

    Each one has the summary line pointing to it, and the summary line with the full warning, to use instead if the
    comment can't be posted.
    """
    return [
        {
            "id": w.id,
            "path": w.file,
            "line": w.line,
            "side": w.side,
            "body": review_comment_body(w),
            "summary_pointer": _summary_line(w),
            "summary_fallback": _summary_line(w, inline=False),
        }
        for w in warnings
        if w.line
    ]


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
    details = ["from " + ", ".join(f"`{p}`" for p in change.former_paths)] if change.kind == "renamed" else []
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


def _summary_line(warning, inline=True):
    return f"> - {_warning_item(warning, inline)}"


def _warning_item(warning, inline=True):
    if inline and warning.line:
        where = f"`{warning.file}` line {warning.line}" + (" of the merge base" if warning.side == "LEFT" else "")
        return f"`{warning.change.path}`: see the review comment on {where}."
    return _quote_lines(warning.message)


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
            *(_summary_line(w) for w in warnings),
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
def review(ctx, report_file="", comments_file="", baseline_ref=""):
    """
    Compares the config schemas of HEAD with the ones of its merge base, and raises warnings about the changed nodes.

    The Markdown report is printed and, if --report-file is set, written to that file, which is left empty when there
    is nothing to report. --comments-file is set to write, as JSON, the review comments of the warnings raised by a
    line of the diff with the merge base, for schema.post-review-comments; the report only points to them.
    --baseline-ref overrides the merge base.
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

        warnings = review_warnings(changes)
        if comments_file:
            diff = ctx.run(f"git diff --no-color --no-ext-diff -U3 {baseline_ref} -- {SCHEMA_DIR}", hide=True).stdout
            anchor_warnings(warnings, diff_lines(diff), base_dir)
            with open(comments_file, "w") as f:
                json.dump(review_comments(warnings), f, indent=2)

    body = render_report(changes, warnings, baseline_ref)
    print(body or f"No config schema change to report against the merge base {baseline_ref}")
    if report_file:
        with open(report_file, "w") as f:
            f.write(body)


_REVIEW_THREADS_QUERY = """
{
  repository(owner: "%s", name: "%s") {
    pullRequest(number: %d) {
      reviewThreads(first: 100%s) {
        nodes { isResolved comments(first: 1) { nodes { databaseId } } }
        pageInfo { hasNextPage endCursor }
      }
    }
  }
}
"""


def resolved_comment_ids(github, pr):
    """Return the IDs of the first comments of the resolved review threads of *pr*."""
    owner, name = github.repo.full_name.split("/")
    resolved, after = set(), ""
    while True:
        result = github.graphql(_REVIEW_THREADS_QUERY % (owner, name, pr.number, after))
        if result.get("errors"):
            raise RuntimeError(f"Failed to list the review threads of PR #{pr.number}: {result['errors']}")
        threads = result["data"]["repository"]["pullRequest"]["reviewThreads"]
        for thread in threads["nodes"]:
            if thread["isResolved"] and thread["comments"]["nodes"]:
                resolved.add(thread["comments"]["nodes"][0]["databaseId"])
        if not threads["pageInfo"]["hasNextPage"]:
            return resolved
        after = f', after: "{threads["pageInfo"]["endCursor"]}"'


@task
def post_review_comments(_, comments_file, report_file="", pr_id=0):
    """
    Posts the review comments written by schema.review --comments-file on the PR, at $CI_COMMIT_SHA.

    The comment of a warning already posted on the same line is updated, and the comments of the warnings that are
    gone are deleted. The comment of a warning that is on another line now is posted again, unless its thread is
    resolved: the warning was accepted. When a comment can't be posted, the summary line pointing to it in --report-file is replaced by
    the full warning. Exits with STALE_PIPELINE_EXIT_CODE, posting nothing, when the PR head isn't $CI_COMMIT_SHA.
    --pr-id defaults to the PR of $CI_COMMIT_BRANCH.
    """
    from github import GithubException

    from tasks.libs.ciproviders.github_api import GithubAPI

    with open(comments_file) as f:
        comments = json.load(f)

    github = GithubAPI()
    if pr_id:
        pr = github.get_pr(pr_id)
    else:
        prs = list(github.get_pr_for_branch(os.environ["CI_COMMIT_BRANCH"]))
        if len(prs) != 1:
            print(f"Expected 1 PR for branch {os.environ['CI_COMMIT_BRANCH']}, found {len(prs)}: no review comment")
            return
        pr = prs[0]

    sha = os.environ["CI_COMMIT_SHA"]
    if pr.head.sha != sha:
        # The lines are those of this commit: the pipeline of the PR head posts the comments.
        print(f"The PR head is {pr.head.sha}, not {sha}: no review comment")
        raise Exit(code=STALE_PIPELINE_EXIT_CODE)

    posted = {}
    for comment in pr.get_review_comments():
        match = re.search(_COMMENT_MARKER.format(r"(\S+)"), comment.body or "")
        # Only the comments of a bot: a human comment pasting a warning holds its marker too.
        if match and comment.in_reply_to_id is None and comment.user and comment.user.type == "Bot":
            posted[match.group(1)] = comment

    commit = github.repo.get_commit(sha)
    resolved = None
    failed = []
    for comment in comments:
        old = posted.pop(comment["id"], None)
        if (
            old
            and old.path == comment["path"]
            and old.raw_data.get("line") == comment["line"]
            and old.raw_data.get("side") == comment["side"]
        ):
            if old.body != comment["body"]:
                old.edit(comment["body"])
            continue
        if old:
            # Outdated, or on another line now.
            if resolved is None:
                resolved = resolved_comment_ids(github, pr)
            if old.id in resolved:
                continue
            old.delete()
        try:
            pr.create_review_comment(
                comment["body"], commit, comment["path"], line=comment["line"], side=comment["side"]
            )
        except GithubException as e:
            failed.append(comment)
            print(f"Could not comment on {comment['path']} line {comment['line']}: {e}")
    for old in posted.values():
        old.delete()
    if failed:
        if report_file:
            with open(report_file) as f:
                report = f.read()
            for comment in failed:
                report = report.replace(comment["summary_pointer"], comment["summary_fallback"])
            with open(report_file, "w") as f:
                f.write(report)
        raise Exit(code=1)
