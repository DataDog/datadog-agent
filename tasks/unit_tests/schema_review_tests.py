import json
import os
import tempfile
import unittest
from unittest.mock import MagicMock, patch

from invoke import Context
from invoke.exceptions import Exit

import tasks.schema.review as review


def warning(message, path="a", **fields):
    return review.ReviewWarning("check", review.Change("added", "core", path, "setting"), message, **fields)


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
            (changes[0].kind, changes[0].former_path, changes[0].changed_keys), ("renamed", "old", ["default"])
        )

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
    def test_only_changed_nodes_are_checked(self):
        checked = []
        changes = review.compare_schemas(
            {"core": schema(same=setting(), changed=setting(), gone=setting())},
            {"core": schema(same=setting(), changed=setting(default=True), new=setting())},
        )
        review.review_warnings(changes, [lambda c: checked.append(c.path) or []])
        self.assertEqual(checked, ["changed", "new"])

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


class TestRenderWarnings(unittest.TestCase):
    def test_multi_line_warning_stays_in_its_list_item(self):
        body = review.render_report([], [warning("first\n  - sub")], "abc")
        self.assertIn("> - first\n>     - sub\n", body)

    def test_warning_posted_as_a_review_comment_is_a_pointer(self):
        body = review.render_report([], [warning("long message", file="f.yaml", line=3)], "abc")
        self.assertIn("> - `a`: see the review comment on `f.yaml` line 3.", body)
        self.assertNotIn("long message", body)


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
        self.assertEqual(self.locate("top"), (os.path.join(self.dir, "core_schema.yaml"), 2))

    def test_setting_in_a_sub_file(self):
        self.assertEqual(self.locate("logs_config.a"), (os.path.join(self.dir, "logs.yaml"), 3))

    def test_key_line(self):
        self.assertEqual(self.locate("logs_config.a", "description"), (os.path.join(self.dir, "logs.yaml"), 7))

    def test_missing_key_falls_back_to_the_setting_line(self):
        self.assertEqual(self.locate("logs_config.a", "comment"), (os.path.join(self.dir, "logs.yaml"), 3))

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
        self.assertEqual(review.diff_lines(DIFF), {"pkg/a.yaml": {10, 11, 12, 41}, "pkg/empty.yaml": set()})


class TestReviewComments(unittest.TestCase):
    def test_only_warnings_on_a_changed_line_are_posted(self):
        on_diff, off_diff, unknown = warning("w1", "on"), warning("w2", "off"), warning("w3", "unknown")
        locations = {"on": ("f.yaml", 3), "off": ("f.yaml", 9)}
        with patch.object(review, "warning_location", lambda w, _: locations.get(w.change.path)):
            review.anchor_warnings([on_diff, off_diff, unknown], {"f.yaml": {3, 4}})
        self.assertEqual((on_diff.file, on_diff.line), ("f.yaml", 3))
        self.assertEqual([w.line for w in (off_diff, unknown)], [0, 0])

        (comment,) = review.review_comments([on_diff, off_diff, unknown])
        self.assertEqual((comment["id"], comment["path"], comment["line"]), ("check:core:on", "f.yaml", 3))
        self.assertTrue(comment["body"].startswith("<!-- config-schema-review-warning: check:core:on -->\n"))
        self.assertTrue(comment["body"].endswith("> **Config schema review**: w1"))


def posted_comment(warning_id, path, line, body=None, reply=None):
    comment = MagicMock(path=path, raw_data={"line": line}, in_reply_to_id=reply)
    comment.body = body or f"{review._COMMENT_MARKER.format(warning_id)}\nold"
    return comment


class TestPostReviewComments(unittest.TestCase):
    def post(self, comments, posted, head_sha="sha", pr=None):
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
        ):
            review.post_review_comments(Context(), f.name, pr_id=1)
        return pr

    def test_new_comment(self):
        pr = self.post([{"id": "x", "path": "f.yaml", "line": 3, "body": "b"}], [])
        pr.create_review_comment.assert_called_once()
        self.assertEqual(pr.create_review_comment.call_args.args[2], "f.yaml")
        self.assertEqual(pr.create_review_comment.call_args.kwargs, {"line": 3, "side": "RIGHT"})

    def test_comment_on_the_same_line_is_updated(self):
        old = posted_comment("x", "f.yaml", 3)
        pr = self.post([{"id": "x", "path": "f.yaml", "line": 3, "body": "new"}], [old])
        old.edit.assert_called_once_with("new")
        old.delete.assert_not_called()
        pr.create_review_comment.assert_not_called()

    def test_moved_or_outdated_comment_is_replaced(self):
        moved, outdated = posted_comment("x", "f.yaml", 3), posted_comment("y", "f.yaml", None)
        pr = self.post(
            [
                {"id": "x", "path": "f.yaml", "line": 4, "body": "b"},
                {"id": "y", "path": "f.yaml", "line": 5, "body": "b"},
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

    def test_older_pipeline_posts_nothing(self):
        old = posted_comment("x", "f.yaml", 3)
        pr = self.post([{"id": "y", "path": "f.yaml", "line": 3, "body": "b"}], [old], head_sha="newer")
        pr.create_review_comment.assert_not_called()
        old.delete.assert_not_called()

    def test_failed_comment_fails_the_task_after_the_others(self):
        from github import GithubException

        pr = MagicMock()
        pr.create_review_comment.side_effect = GithubException(422, "line not in diff", None)
        comments = [{"id": i, "path": "f.yaml", "line": 3, "body": "b"} for i in ("x", "y")]
        with self.assertRaises(Exit):
            self.post(comments, [], pr=pr)
        self.assertEqual(pr.create_review_comment.call_count, 2)


if __name__ == "__main__":
    unittest.main()
