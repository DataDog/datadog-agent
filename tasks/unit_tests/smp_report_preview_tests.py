import json
import re
import tempfile
import unittest
from pathlib import Path

from tasks.libs.testing.smp_report_preview import gallery, line_counts, validate
from tasks.libs.testing.smp_report_preview_cases import Case


class TestReportLines(unittest.TestCase):
    def test_nested_collapsed_sections(self):
        markdown = (
            "Heading\n\n<details>\n<summary>Outer</summary>\nHidden\n"
            "<details>\n<summary>Inner</summary>\nAlso hidden\n</details>\n</details>\nTail\n"
        )
        self.assertEqual(line_counts(markdown), "11 total / ~3 visible lines")

    def test_open_sections_and_multiline_summary(self):
        markdown = (
            '<details open>\n<summary>Open</summary>\nVisible\n<details>\n<summary>\n'
            'Collapsed\n</summary>\nHidden\n</details>\nStill visible\n</details>\n'
        )
        self.assertEqual(line_counts(markdown), "11 total / ~4 visible lines")

    def test_inline_tags_do_not_duplicate_lines(self):
        markdown = 'Text <strong>bold</strong> text\n<details><summary>Summary</summary>Hidden</details>Tail\n'
        self.assertEqual(line_counts(markdown), "2 total / ~2 visible lines")
        self.assertEqual(line_counts(""), "0 total / ~0 visible lines")


class TestReportValidation(unittest.TestCase):
    def test_raw_html_table_is_valid(self):
        case = Case("example", "Example report", {"experiments": []}, {"job": "passed"})
        markdown = "Passed\n\n<table><tr><td>Example</td></tr></table>\n"
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            (directory / "decision.json").write_text(json.dumps(case.decision))
            (directory / "pr_report_comment.json").write_text(
                json.dumps({"header": "Regression Detector", "message": markdown})
            )
            self.assertEqual(validate(markdown, markdown, case, directory), [])


class TestReportGallery(unittest.TestCase):
    def write_gallery(self, rows):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            gallery(directory, rows, "a" * 40, "b" * 40, "smp example")
            return (directory / "index.html").read_text()

    def test_validation_errors_then_changes_then_unchanged(self):
        def row(name, before, after, *, base_errors=(), head_errors=()):
            case = Case(name, "Example report", {}, {"job": "passed"})
            return case, (before, before, base_errors), (after, after, head_errors)

        document = self.write_gallery(
            [
                row("unchanged", "Same", "Same"),
                row("changed", "Before", "After"),
                row("head-error", "Same", "Same", head_errors=["Missing verdict"]),
                row("base-error", "Before", "After", base_errors=["Missing verdict"]),
                row("also-changed", "Old", "New"),
            ]
        )
        expected = ["head-error", "base-error", "changed", "also-changed", "unchanged"]
        self.assertEqual(re.findall(r'<section id="([^"]+)"', document), expected)
        navigation = document.split("<nav>", 1)[1].split("</nav>", 1)[0]
        self.assertEqual(re.findall(r'href="#([^"]+)"', navigation), expected)
        self.assertIn("No changes.", document)
        self.assertNotIn(" characters", document)

    def test_colored_diff_escapes_report_text(self):
        case = Case("changed", "Example report", {}, {"job": "passed"})
        before = "Old line\nRemoved line\n"
        after = 'New line\n<script>alert("example")</script>\n'
        document = self.write_gallery([(case, (before, "", []), (after, "", []))])
        self.assertIn('class="diff_sub"', document)
        self.assertIn('class="diff_add"', document)
        self.assertIn("&lt;script&gt;", document)
        self.assertNotIn('<script>alert(', document)
        self.assertIn("total / ~", document)
        self.assertEqual(document.count("<iframe sandbox"), 2)
