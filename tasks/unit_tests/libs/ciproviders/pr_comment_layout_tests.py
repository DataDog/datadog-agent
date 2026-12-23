import unittest

from tasks.libs.ciproviders.pr_comment_layout import Link, Status, details, links_line, render


class TestStatus(unittest.TestCase):
    def test_symbols(self):
        self.assertEqual(
            [str(status) for status in Status],
            ["✅", "❌", "⚠️", "➖", "⏳"],
        )


class TestLinksLine(unittest.TestCase):
    def test_links(self):
        self.assertEqual(
            links_line([Link("Job", "https://job"), Link("Dashboard", "https://dashboard")]),
            "[Job](https://job) · [Dashboard](https://dashboard)",
        )

    def test_skips_links_without_url(self):
        self.assertEqual(
            links_line([Link("Job", None), Link("Pipeline", ""), Link("Dashboard", "https://dashboard")]),
            "[Dashboard](https://dashboard)",
        )

    def test_no_links(self):
        self.assertEqual(links_line([Link("Job", None)]), "")


class TestDetails(unittest.TestCase):
    def test_collapsed(self):
        self.assertEqual(
            details("2 gates", "\n| a | b |\n|--|--|\n"),
            "<details>\n<summary>2 gates</summary>\n\n| a | b |\n|--|--|\n\n</details>\n",
        )


class TestRender(unittest.TestCase):
    def test_full(self):
        self.assertEqual(
            render(
                Status.FAILED,
                "Failed",
                "1 gate over its limit",
                links=[Link("Job", "https://job"), Link("Runbook", "https://runbook")],
                sections=[details("1 failing gate", "table"), details("2 passing gates", "table")],
                note="Fix the size or request an exception.",
            ),
            "❌ **Failed**: 1 gate over its limit\n"
            "Fix the size or request an exception.\n"
            "[Job](https://job) · [Runbook](https://runbook)\n"
            "\n"
            "<details>\n<summary>1 failing gate</summary>\n\ntable\n\n</details>\n"
            "<details>\n<summary>2 passing gates</summary>\n\ntable\n\n</details>\n",
        )

    def test_neutral(self):
        self.assertEqual(render(Status.NEUTRAL, "No significant change"), "\u2796 **No significant change**\n")

    def test_result_only(self):
        self.assertEqual(render(Status.PENDING, "Running"), "⏳ **Running**\n")

    def test_skips_empty_parts(self):
        self.assertEqual(
            render(Status.PASSED, "Passed", "all good", links=[Link("Job", None)], sections=["", "raw section"]),
            "✅ **Passed**: all good\n\nraw section\n",
        )

    def test_never_open(self):
        body = render(Status.WARNING, "Incomplete", sections=[details("s", "b")])
        self.assertNotIn("<details open", body)
