import json
import os
import tempfile
import unittest
from unittest.mock import MagicMock, patch

from invoke import Context
from invoke.exceptions import Exit

import tasks.schema.review as review


def warning(message, path="a", kind="added", **fields):
    return review.ReviewWarning("check", review.Change(kind, "core", path, "setting"), message, **fields)


def setting(**fields):
    return {"node_type": "setting", "type": "boolean", "default": False, **fields}


def schema(**properties):
    return {"properties": properties}


def section(**properties):
    return {"node_type": "section", "type": "object", "properties": properties}


class TestCompareSchemas(unittest.TestCase):
    def compare(self, base, head):
        return review.compare_schemas({"core": base}, {"core": head})

    def test_same_schemas_have_no_change(self):
        s = schema(a=setting(), logs=section(b=setting()))
        self.assertEqual(self.compare(s, s), [])

    def test_added_and_removed_nested_settings(self):
        changes = self.compare(schema(logs=section(old=setting())), schema(logs=section(new=setting())))
        self.assertEqual([(c.kind, c.path) for c in changes], [("added", "logs.new"), ("removed", "logs.old")])

    def test_changed_setting_lists_its_changed_keys(self):
        changes = self.compare(schema(a=setting()), schema(a=setting(default=True, description="d")))
        self.assertEqual(
            [(c.kind, c.path, c.changed_keys) for c in changes], [("changed", "a", ["default", "description"])]
        )

    def test_section_children_changes_are_not_section_changes(self):
        changes = self.compare(schema(logs=section(a=setting())), schema(logs=section(a=setting(default=True))))
        self.assertEqual([c.path for c in changes], ["logs.a"])

    def test_changed_property_of_an_object_setting(self):
        def obj(item_type):
            return {"node_type": "setting", "type": "object", "default": {}, "properties": {"x": {"type": item_type}}}

        changes = self.compare(schema(a=obj("string")), schema(a=obj("integer")))
        self.assertEqual([(c.kind, c.path, c.changed_keys) for c in changes], [("changed", "a", ["properties"])])

    def test_renamed_setting(self):
        changes = self.compare(schema(old=setting()), schema(new=setting(default=True, renamed_from={"old": "7.80.0"})))
        self.assertEqual(len(changes), 1)
        self.assertEqual(
            (changes[0].kind, changes[0].former_paths, changes[0].changed_keys), ("renamed", ["old"], ["default"])
        )

    def test_removed_setting_merged_into_an_existing_one_is_renamed(self):
        changes = self.compare(
            schema(old=setting(), new=setting()), schema(new=setting(default=True, renamed_from={"old": "7.80.0"}))
        )
        self.assertEqual(
            [(c.kind, c.path, c.former_paths, c.changed_keys) for c in changes],
            [("renamed", "new", ["old"], ["default"])],
        )
        self.assertEqual(review.review_warnings(changes, [review.warn_removed_setting]), [])

    def test_several_removed_settings_renamed_into_one(self):
        changes = self.compare(
            schema(a=setting(), b=setting()), schema(new=setting(renamed_from={"a": "7.80.0", "b": "7.80.0"}))
        )
        self.assertEqual([(c.kind, c.path, c.former_paths) for c in changes], [("renamed", "new", ["a", "b"])])
        self.assertIn("| renamed | `new` | core | from `a`, `b` |", review.render_report(changes, [], "abc"))
        self.assertEqual(review.review_warnings(changes, [review.warn_removed_setting]), [])

    def test_renamed_from_a_setting_still_present_is_an_addition(self):
        changes = self.compare(
            schema(old=setting()), schema(old=setting(), new=setting(renamed_from={"old": "7.80.0"}))
        )
        self.assertEqual([(c.kind, c.path) for c in changes], [("added", "new")])

    def test_schema_missing_from_base(self):
        changes = review.compare_schemas({}, {"system-probe": schema(a=setting())})
        self.assertEqual([(c.kind, c.schema) for c in changes], [("added", "system-probe")])


class TestRenderReport(unittest.TestCase):
    def test_nothing_to_report_is_empty(self):
        self.assertEqual(review.render_report([], [], "abc"), "")

    def test_changes_table(self):
        changes = review.compare_schemas(
            {"core": schema(a=setting(), gone=setting(), long=setting(description="x"))},
            {
                "core": schema(
                    a=setting(default=True), new=setting(visibility="public"), long=setting(description="y" * 100)
                )
            },
        )
        body = review.render_report(changes, [], "abc")
        self.assertIn("**1 added, 1 removed, 2 changed**", body)
        self.assertIn("| changed | `a` | core | default: `false` → `true` |", body)
        self.assertIn("| added | `new` | core | `boolean`, default: `false`, public facing |", body)
        self.assertIn("| changed | `long` | core | description |", body)
        self.assertIn("| removed | `gone` | core |  |", body)
        self.assertNotIn("<details>", body)
        self.assertNotIn("[!WARNING]", body)

    def test_sections_are_marked(self):
        changes = review.compare_schemas(
            {"core": schema(logs=section(a=setting()))},
            {"core": schema(logs={**section(a=setting()), "visibility": "public"})},
        )
        body = review.render_report(changes, [], "abc")
        self.assertIn('| changed | `logs` (section) | core | now public facing |', body)

    def test_setting_no_longer_public_facing(self):
        changes = review.compare_schemas(
            {"core": schema(a=setting(visibility="public"))}, {"core": schema(a=setting())}
        )
        self.assertIn("| changed | `a` | core | no longer public facing |", review.render_report(changes, [], "abc"))

    def test_hidden_added_setting_has_no_visibility(self):
        changes = review.compare_schemas({"core": schema()}, {"core": schema(a=setting())})
        self.assertIn("| added | `a` | core | `boolean`, default: `false` |", review.render_report(changes, [], "abc"))

    def test_added_sections_have_no_row(self):
        changes = review.compare_schemas({"core": schema()}, {"core": schema(logs=section(a=setting()))})
        body = review.render_report(changes, [], "abc")
        self.assertIn("**1 added**", body)
        self.assertIn("| added | `logs.a` | core |", body)
        self.assertNotIn("`logs` (section)", body)

    def test_removed_sections_keep_their_row(self):
        changes = review.compare_schemas({"core": schema(logs=section(a=setting()))}, {"core": schema()})
        self.assertIn("| removed | `logs` (section) | core |", review.render_report(changes, [], "abc"))

    def test_many_changes_are_folded(self):
        head = schema(**{f"s{i}": setting() for i in range(review._MAX_UNFOLDED_ROWS + 1)})
        body = review.render_report(review.compare_schemas({"core": schema()}, {"core": head}), [], "abc")
        self.assertIn("<details>", body)

    def test_warnings_only(self):
        body = review.render_report([], [warning("w1"), warning("w2")], "abc")
        self.assertIn("> 2 schema warnings:", body)
        self.assertIn("> - w1", body)
        self.assertIn("No setting or section changes.", body)

    def test_backtick_in_value_keeps_the_code_span(self):
        changes = review.compare_schemas(
            {"core": schema(a=setting(default="a"))}, {"core": schema(a=setting(default="`x`"))}
        )
        self.assertIn('default: `"a"` → `` "`x`" ``', review.render_report(changes, [], "abc"))

    def test_pipe_in_value_is_escaped(self):
        changes = review.compare_schemas(
            {"core": schema(a=setting(default="a"))}, {"core": schema(a=setting(default="a|b"))}
        )
        self.assertIn('`"a\\|b"`', review.render_report(changes, [], "abc"))


def warnings_between(base, head, checks=None):
    return [w.message for w in review.review_warnings(review.compare_schemas({"core": base}, {"core": head}), checks)]


def description_warnings_between(base, head):
    return warnings_between(base, head, [review.warn_description_without_public_visibility])


class TestReviewWarnings(unittest.TestCase):
    def test_every_change_is_checked(self):
        checked = []
        changes = review.compare_schemas(
            {"core": schema(same=setting(), changed=setting(), gone=setting())},
            {"core": schema(same=setting(), changed=setting(default=True), new=setting())},
        )
        review.review_warnings(changes, [lambda c: checked.append(c.path) or []])
        self.assertEqual(checked, ["changed", "new", "gone"])

    def test_existing_settings_raise_no_warning(self):
        s = schema(a=setting(description="d"))
        self.assertEqual(warnings_between(s, s), [])


class TestWarnDescriptionWithoutPublicVisibility(unittest.TestCase):
    def test_hidden_setting_created_with_a_description(self):
        warnings = description_warnings_between(schema(), schema(logs=section(a=setting(description="d"))))
        self.assertEqual(len(warnings), 1)
        self.assertTrue(warnings[0].startswith("Setting 'logs.a' has a description"))

    def test_description_added_to_a_hidden_setting(self):
        self.assertEqual(len(description_warnings_between(schema(a=setting()), schema(a=setting(description="d")))), 1)

    def test_description_changed_on_a_hidden_setting(self):
        self.assertEqual(
            description_warnings_between(schema(a=setting(description="d")), schema(a=setting(description="e"))), []
        )

    def test_other_change_on_a_hidden_setting_with_a_description(self):
        self.assertEqual(
            description_warnings_between(
                schema(a=setting(description="d")), schema(a=setting(description="d", default=True))
            ),
            [],
        )

    def test_renamed_hidden_setting_keeping_its_description(self):
        base = schema(old=setting(description="d"))
        head = schema(new=setting(description="d", renamed_from={"old": "7.80.0"}))
        self.assertEqual(description_warnings_between(base, head), [])

    def test_public_setting_with_a_description(self):
        self.assertEqual(
            description_warnings_between(schema(), schema(a=setting(description="d", visibility="public"))), []
        )

    def test_hidden_setting_without_a_description(self):
        self.assertEqual(description_warnings_between(schema(), schema(a=setting(), b=setting(description=""))), [])

    def test_hidden_section_with_a_description(self):
        self.assertEqual(description_warnings_between(schema(), schema(logs={**section(), "description": "d"})), [])

    def test_message(self):
        (warning,) = description_warnings_between(schema(), schema(a=setting(description="d")))
        self.assertEqual(
            warning,
            "Setting 'a' has a description but no `visibility: public`. Descriptions are meant for users, and only "
            "public settings show theirs in the configuration examples shipped with the Agent "
            "(datadog.yaml.example and system-probe.yaml.example).\n"
            "  - To make this setting public, add `visibility: public`.\n"
            "  - To leave a note for Agent developers, use the `comment` key instead of `description`.\n"
            "  - To keep the description without making the setting public yet, resolve this comment.",
        )


class TestWarnNewSettingWithoutDocumentation(unittest.TestCase):
    def warned(self, base, head):
        return warnings_between(base, head, [review.warn_new_setting_without_documentation])

    def test_new_setting_without_description_or_comment(self):
        (warning,) = self.warned(schema(), schema(logs=section(a=setting())))
        self.assertTrue(warning.startswith("Setting 'logs.a' has neither a `description` nor a `comment`."))

    def test_new_setting_with_description_or_comment(self):
        self.assertEqual(self.warned(schema(), schema(a=setting(description="d"), b=setting(comment="c"))), [])

    def test_existing_and_renamed_settings(self):
        self.assertEqual(self.warned(schema(a=setting()), schema(a=setting(default=True))), [])
        self.assertEqual(self.warned(schema(old=setting()), schema(new=setting(renamed_from={"old": "7.80.0"}))), [])

    def test_new_section(self):
        self.assertEqual(self.warned(schema(), schema(logs=section(a=setting(comment="c")))), [])


class TestWarnRemovedSetting(unittest.TestCase):
    def warned(self, base, head):
        return warnings_between(base, head, [review.warn_removed_setting])

    def test_removed_private_setting(self):
        (warning,) = self.warned(schema(logs=section(a=setting(), b=setting())), schema(logs=section(b=setting())))
        self.assertTrue(warning.startswith("Setting 'logs.a' is removed."))
        self.assertIn("is accepted: resolve this comment.", warning)
        self.assertNotIn("cannot be removed", warning)

    def test_removed_public_setting(self):
        (warning,) = self.warned(schema(a=setting(visibility="public")), schema())
        self.assertIn("  - This setting is public (`visibility: public`): it cannot be removed.\n", warning)
        self.assertNotIn("resolve this comment", warning)

    def test_removed_section_warns_about_its_settings_only(self):
        self.assertEqual(len(self.warned(schema(logs=section(a=setting(), b=setting())), schema())), 2)

    def test_renamed_and_kept_settings(self):
        self.assertEqual(self.warned(schema(old=setting()), schema(new=setting(renamed_from={"old": "7.80.0"}))), [])
        self.assertEqual(self.warned(schema(a=setting()), schema(a=setting(default=True))), [])

    def test_message(self):
        (warning,) = self.warned(schema(a=setting()), schema())
        self.assertEqual(
            warning,
            "Setting 'a' is removed. Removing a setting that customers use, or that is publicly documented, is a "
            "backward-incompatible change and is not accepted: configurations that set it would stop working as "
            "expected.\n"
            "  - Removing an experimental setting, or a private setting that customers never used, is accepted: "
            "resolve this comment.\n"
            "  - To rename or move a setting, please use the native solution provided by the schema: list the old name "
            "in `renamed_from` on the new setting. The Agent keeps reading the old name from configuration files and "
            "environment variables, with a deprecation warning. See the [schema documentation for `renamed_from`]"
            "(https://datadoghq.dev/datadog-agent/impl/framework/config/reference/keyword/#renamed_from).",
        )

    def test_other_checks_ignore_removed_settings(self):
        base = schema(a=setting(description="d"), b=setting())
        checks = [review.warn_description_without_public_visibility, review.warn_new_setting_without_documentation]
        self.assertEqual(warnings_between(base, schema(), checks), [])


class TestRenderWarnings(unittest.TestCase):
    def test_multi_line_warning_stays_in_its_list_item(self):
        body = review.render_report([], [warning("first\n  - sub")], "abc")
        self.assertIn("> - first\n>     - sub\n", body)

    def test_warning_posted_as_a_review_comment_is_a_pointer(self):
        body = review.render_report([], [warning("long message", file="f.yaml", line=3)], "abc")
        self.assertIn("> - `a`: see the review comment on `f.yaml` line 3.", body)
        self.assertNotIn("long message", body)

    def test_removed_node_pointer_is_a_line_of_the_merge_base(self):
        body = review.render_report([], [warning("m", kind="removed", file="f.yaml", line=3)], "abc")
        self.assertIn("> - `a`: see the review comment on `f.yaml` line 3 of the merge base.", body)


CORE_SCHEMA = """\
properties:
  top:
    node_type: setting
    type: boolean
    default: false
  logs_config:
    $ref: logs.yaml
"""

LOGS_SCHEMA = """\
node_type: section
properties:
  a:
    node_type: setting
    type: boolean
    default: false
    description: d
"""


class TestWarningLocation(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        for name, content in (("core_schema.yaml", CORE_SCHEMA), ("logs.yaml", LOGS_SCHEMA)):
            with open(os.path.join(self.dir, name), "w") as f:
                f.write(content)

    def locate(self, path, key=None, schema="core"):
        w = review.ReviewWarning("check", review.Change("added", schema, path, "setting"), "m", key)
        return review.warning_location(w, self.dir)

    def test_setting_line(self):
        self.assertEqual(self.locate("top"), ("core_schema.yaml", 2))

    def test_setting_in_a_sub_file(self):
        self.assertEqual(self.locate("logs_config.a"), ("logs.yaml", 3))

    def test_key_line(self):
        self.assertEqual(self.locate("logs_config.a", "description"), ("logs.yaml", 7))

    def test_missing_key_falls_back_to_the_setting_line(self):
        self.assertEqual(self.locate("logs_config.a", "comment"), ("logs.yaml", 3))

    def test_unknown_setting_or_schema(self):
        self.assertIsNone(self.locate("logs_config.b"))
        self.assertIsNone(self.locate("a", schema="system-probe"))


DIFF = """\
diff --git a/pkg/a.yaml b/pkg/a.yaml
--- a/pkg/a.yaml
+++ b/pkg/a.yaml
@@ -10,2 +10,3 @@ properties:
   x:
+    y: 1
   z:
@@ -40 +41 @@
-a
+b
diff --git a/pkg/gone.yaml b/pkg/gone.yaml
deleted file mode 100644
--- a/pkg/gone.yaml
+++ /dev/null
@@ -1,2 +0,0 @@
-a
-b
diff --git a/pkg/empty.yaml b/pkg/empty.yaml
--- a/pkg/empty.yaml
+++ b/pkg/empty.yaml
@@ -3 +2,0 @@
-a
"""


class TestDiffLines(unittest.TestCase):
    def test_new_side_lines_of_the_hunks(self):
        self.assertEqual(
            review.diff_lines(DIFF),
            {
                "LEFT": {"pkg/a.yaml": {10, 11, 40}, "pkg/gone.yaml": {1, 2}, "pkg/empty.yaml": {3}},
                "RIGHT": {"pkg/a.yaml": {10, 11, 12, 41}, "pkg/empty.yaml": set()},
            },
        )


class TestReviewComments(unittest.TestCase):
    def test_only_warnings_on_a_changed_line_are_posted(self):
        on_diff, off_diff, unknown = warning("w1", "on"), warning("w2", "off"), warning("w3", "unknown")
        locations = {"on": ("f.yaml", 3), "off": ("f.yaml", 9)}
        file = os.path.join(review.SCHEMA_DIR, "f.yaml")
        with patch.object(review, "warning_location", lambda w, _: locations.get(w.change.path)):
            review.anchor_warnings([on_diff, off_diff, unknown], {"LEFT": {}, "RIGHT": {file: {3, 4}}})
        self.assertEqual((on_diff.file, on_diff.line), (file, 3))
        self.assertEqual([w.line for w in (off_diff, unknown)], [0, 0])

        (comment,) = review.review_comments([on_diff, off_diff, unknown])
        self.assertEqual(
            (comment["id"], comment["path"], comment["line"], comment["side"]), ("check:core:on", file, 3, "RIGHT")
        )
        self.assertTrue(comment["body"].startswith("<!-- config-schema-review-warning: check:core:on -->\n"))
        self.assertTrue(comment["body"].endswith("> **Config schema review**: w1"))

    def test_removed_node_is_found_in_the_merge_base_and_posted_on_its_old_line(self):
        removed = warning("w", "gone", kind="removed")
        file = os.path.join(review.SCHEMA_DIR, "f.yaml")
        dirs = []
        with patch.object(review, "warning_location", lambda w, d: dirs.append(d) or ("f.yaml", 5)):
            review.anchor_warnings([removed], {"LEFT": {file: {5}}, "RIGHT": {file: {5}}}, base_dir="base")
        self.assertEqual(dirs, ["base"])
        (comment,) = review.review_comments([removed])
        self.assertEqual((comment["path"], comment["line"], comment["side"]), (file, 5, "LEFT"))

    def test_removed_node_without_merge_base_is_not_posted(self):
        removed = warning("w", "gone", kind="removed")
        review.anchor_warnings([removed], {"LEFT": {}, "RIGHT": {}})
        self.assertEqual(review.review_comments([removed]), [])


def posted_comment(warning_id, path, line, body=None, reply=None, side="RIGHT", comment_id=0, user_type="Bot"):
    comment = MagicMock(id=comment_id, path=path, raw_data={"line": line, "side": side}, in_reply_to_id=reply)
    comment.user.type = user_type
    comment.body = body or f"{review._COMMENT_MARKER.format(warning_id)}\nold"
    return comment


class TestResolvedCommentIds(unittest.TestCase):
    def test_first_comments_of_the_resolved_threads_on_every_page(self):
        def page(threads, cursor=None):
            return {
                "data": {
                    "repository": {
                        "pullRequest": {
                            "reviewThreads": {
                                "nodes": [
                                    {"isResolved": r, "comments": {"nodes": [{"databaseId": i}] if i else []}}
                                    for r, i in threads
                                ],
                                "pageInfo": {"hasNextPage": cursor is not None, "endCursor": cursor},
                            }
                        }
                    }
                }
            }

        github = MagicMock()
        github.repo.full_name = "DataDog/datadog-agent"
        github.graphql.side_effect = [page([(True, 1), (False, 2)], "c1"), page([(True, 3), (True, None)])]
        self.assertEqual(review.resolved_comment_ids(github, MagicMock(number=7)), {1, 3})
        queries = [call.args[0] for call in github.graphql.call_args_list]
        self.assertIn('owner: "DataDog", name: "datadog-agent"', queries[0])
        self.assertIn("pullRequest(number: 7)", queries[0])
        self.assertNotIn("after:", queries[0])
        self.assertIn('after: "c1"', queries[1])

    def test_graphql_errors_fail(self):
        github = MagicMock()
        github.repo.full_name = "DataDog/datadog-agent"
        github.graphql.return_value = {"errors": [{"message": "nope"}]}
        with self.assertRaises(RuntimeError):
            review.resolved_comment_ids(github, MagicMock(number=7))


class TestPostReviewComments(unittest.TestCase):
    def post(self, comments, posted, head_sha="sha", pr=None, report_file="", resolved=()):
        with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as f:
            json.dump(comments, f)
        pr = pr or MagicMock()
        pr.head.sha = head_sha
        pr.get_review_comments.return_value = posted
        github = MagicMock()
        github.get_pr.return_value = pr
        with (
            patch("tasks.libs.ciproviders.github_api.GithubAPI", return_value=github),
            patch.dict(os.environ, {"CI_COMMIT_SHA": "sha"}),
            patch.object(review, "resolved_comment_ids", return_value=set(resolved)),
        ):
            review.post_review_comments(Context(), f.name, report_file=report_file, pr_id=1)
        return pr

    def test_new_comment(self):
        pr = self.post([{"id": "x", "path": "f.yaml", "line": 3, "side": "RIGHT", "body": "b"}], [])
        pr.create_review_comment.assert_called_once()
        self.assertEqual(pr.create_review_comment.call_args.args[2], "f.yaml")
        self.assertEqual(pr.create_review_comment.call_args.kwargs, {"line": 3, "side": "RIGHT"})

    def test_comment_on_the_same_line_is_updated(self):
        old = posted_comment("x", "f.yaml", 3)
        pr = self.post([{"id": "x", "path": "f.yaml", "line": 3, "side": "RIGHT", "body": "new"}], [old])
        old.edit.assert_called_once_with("new")
        old.delete.assert_not_called()
        pr.create_review_comment.assert_not_called()

    def test_resolved_comment_is_kept_when_its_line_moves(self):
        resolved, unresolved = (
            posted_comment("x", "f.yaml", None, comment_id=1),
            posted_comment("y", "f.yaml", 3, comment_id=2),
        )
        pr = self.post(
            [
                {"id": "x", "path": "f.yaml", "line": 4, "side": "RIGHT", "body": "b"},
                {"id": "y", "path": "f.yaml", "line": 5, "side": "RIGHT", "body": "b"},
            ],
            [resolved, unresolved],
            resolved={1},
        )
        resolved.delete.assert_not_called()
        resolved.edit.assert_not_called()
        unresolved.delete.assert_called_once()
        self.assertEqual(pr.create_review_comment.call_count, 1)
        self.assertEqual(pr.create_review_comment.call_args.kwargs, {"line": 5, "side": "RIGHT"})

    def test_resolved_comment_of_a_fixed_warning_is_deleted(self):
        fixed = posted_comment("x", "f.yaml", 3, comment_id=1)
        self.post([], [fixed], resolved={1})
        fixed.delete.assert_called_once()

    def test_comment_on_the_other_side_is_replaced(self):
        old = posted_comment("x", "f.yaml", 3, side="LEFT")
        pr = self.post([{"id": "x", "path": "f.yaml", "line": 3, "side": "RIGHT", "body": "b"}], [old])
        old.delete.assert_called_once()
        self.assertEqual(pr.create_review_comment.call_args.kwargs, {"line": 3, "side": "RIGHT"})

    def test_moved_or_outdated_comment_is_replaced(self):
        moved, outdated = posted_comment("x", "f.yaml", 3), posted_comment("y", "f.yaml", None)
        pr = self.post(
            [
                {"id": "x", "path": "f.yaml", "line": 4, "side": "RIGHT", "body": "b"},
                {"id": "y", "path": "f.yaml", "line": 5, "side": "RIGHT", "body": "b"},
            ],
            [moved, outdated],
        )
        moved.delete.assert_called_once()
        outdated.delete.assert_called_once()
        self.assertEqual(pr.create_review_comment.call_count, 2)

    def test_fixed_warning_comment_is_deleted_and_others_are_left(self):
        fixed = posted_comment("x", "f.yaml", 3)
        reply = posted_comment("x", "f.yaml", 3, reply=1)
        human = posted_comment("", "f.yaml", 3, body="looks good")
        self.post([], [fixed, reply, human])
        fixed.delete.assert_called_once()
        reply.delete.assert_not_called()
        human.delete.assert_not_called()

    def test_human_comment_holding_a_marker_is_left(self):
        pasted = posted_comment("x", "f.yaml", 3, user_type="User")
        pr = self.post([{"id": "x", "path": "f.yaml", "line": 4, "side": "RIGHT", "body": "b"}], [pasted])
        pasted.delete.assert_not_called()
        pasted.edit.assert_not_called()
        self.assertEqual(pr.create_review_comment.call_count, 1)

    def test_older_pipeline_posts_nothing(self):
        old = posted_comment("x", "f.yaml", 3)
        pr = MagicMock()
        with self.assertRaises(Exit) as raised:
            self.post([{"id": "y", "path": "f.yaml", "line": 3, "side": "RIGHT", "body": "b"}], [old], "newer", pr)
        self.assertEqual(raised.exception.code, review.STALE_PIPELINE_EXIT_CODE)
        pr.create_review_comment.assert_not_called()
        old.delete.assert_not_called()

    def test_failed_comment_fails_the_task_after_the_others(self):
        from github import GithubException

        pr = MagicMock()
        pr.create_review_comment.side_effect = GithubException(422, "line not in diff", None)
        comments = [{"id": i, "path": "f.yaml", "line": 3, "side": "RIGHT", "body": "b"} for i in ("x", "y")]
        with self.assertRaises(Exit):
            self.post(comments, [], pr=pr)
        self.assertEqual(pr.create_review_comment.call_count, 2)

    def test_failed_comment_puts_its_warning_back_in_the_summary(self):
        from github import GithubException

        posted, failed = warning("ok", "a", file="f.yaml", line=3), warning("full\n  - sub", "b", file="f.yaml", line=4)
        report = review.render_report([], [posted, failed], "abc")
        comments = review.review_comments([posted, failed])
        pr = MagicMock()
        pr.create_review_comment.side_effect = [None, GithubException(422, "line not in diff", None)]
        with tempfile.NamedTemporaryFile("w", suffix=".md", delete=False) as f:
            f.write(report)
        with self.assertRaises(Exit):
            self.post(comments, [], pr=pr, report_file=f.name)
        with open(f.name) as f:
            updated = f.read()
        self.assertIn("> - `a`: see the review comment on `f.yaml` line 3.", updated)
        self.assertNotIn("`b`: see the review comment", updated)
        self.assertIn("> - full\n>     - sub\n", updated)


if __name__ == "__main__":
    unittest.main()
