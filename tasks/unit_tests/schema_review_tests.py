import unittest

import tasks.schema.review as review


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
        body = review.render_report([], ["core_schema.yaml: [a] w1", "core_schema.yaml: [b] w2"], "abc")
        self.assertIn("> 2 schema warnings:", body)
        self.assertIn("> - core_schema.yaml: [a] w1", body)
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
    return review.review_warnings(review.compare_schemas({"core": base}, {"core": head}), checks)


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
            "  - To keep the description without making the setting public yet, ignore this warning.",
        )


class TestWarnNewSettingWithoutDocumentation(unittest.TestCase):
    def warned(self, base, head):
        changes = review.compare_schemas({"core": base}, {"core": head})
        return review.review_warnings(changes, [review.warn_new_setting_without_documentation])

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
        body = review.render_report([], ["first\n  - sub"], "abc")
        self.assertIn("> - first\n>     - sub\n", body)


if __name__ == "__main__":
    unittest.main()
