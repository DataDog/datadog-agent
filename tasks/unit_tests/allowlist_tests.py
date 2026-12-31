import unittest
from pathlib import Path

from tasks.libs.linter.allowlist import (
    Entry,
    ErrorKind,
    LintError,
    Registry,
    format_invalid_entry,
    format_summary,
)

KEY_FIELDS = {"file": str.lower, "name": str}


class TestParse(unittest.TestCase):
    def test_valid(self):
        registry = Registry.parse(
            "entries:\n- file: A\n  name: F\n  status: justified\n  reason: Needs it.\n", KEY_FIELDS
        )
        self.assertEqual(registry.errors, [])
        self.assertEqual(registry.entries, [Entry(("a", "F"), "justified", "Needs it.")])

    def test_missing_entries_list(self):
        for text in ("", "foo: 1\n", "entries: foo\n"):
            with self.subTest(text=text):
                registry = Registry.parse(text, KEY_FIELDS)
                self.assertEqual(registry.entries, [])
                self.assertEqual(registry.errors, [LintError(ErrorKind.INVALID_REGISTRY)])

    def test_invalid_entries(self):
        for case, error in (
            ("{file: a, name: F, status: debt}", LintError(ErrorKind.INVALID_FIELDS, entry=1)),
            ("{file: a, name: F, status: debt, reason: x, extra: y}", LintError(ErrorKind.INVALID_FIELDS, entry=1)),
            ("just-a-string", LintError(ErrorKind.INVALID_FIELDS, entry=1)),
            ("{file: a, name: F, status: debt, reason: '  '}", LintError(ErrorKind.INVALID_VALUE, entry=1)),
            ("{file: a, name: 3, status: debt, reason: x}", LintError(ErrorKind.INVALID_VALUE, entry=1)),
            ("{file: a, name: F, status: fine, reason: x}", LintError(ErrorKind.INVALID_STATUS, ("a", "F"), 1)),
        ):
            with self.subTest(case=case):
                registry = Registry.parse(f"entries:\n- {case}\n", KEY_FIELDS)
                self.assertEqual(registry.entries, [])
                self.assertEqual(registry.errors, [error])

    def test_duplicate_entry(self):
        registry = Registry.parse(
            "entries:\n"
            "- {file: a, name: F, status: justified, reason: x}\n"
            "- {file: A, name: F, status: debt, reason: y}\n",
            KEY_FIELDS,
        )
        self.assertEqual(registry.entries, [Entry(("a", "F"), "justified", "x")])
        self.assertEqual(registry.errors, [LintError(ErrorKind.DUPLICATE_ENTRY, ("a", "F"), 2)])


class TestCheck(unittest.TestCase):
    def test_check(self):
        registry = Registry([Entry(("listed",), "debt", "x"), Entry(("old",), "debt", "x")])
        self.assertEqual(
            registry.check({("listed",), ("new",)}),
            [LintError(ErrorKind.UNLISTED, ("new",)), LintError(ErrorKind.STALE_ENTRY, ("old",))],
        )


class TestOutput(unittest.TestCase):
    def test_invalid_entry(self):
        for error, expected in (
            (LintError(ErrorKind.INVALID_REGISTRY), "r.yaml: expected a top-level 'entries' list"),
            (
                LintError(ErrorKind.INVALID_FIELDS, entry=2),
                "r.yaml: entry #2: expected exactly the fields file, name, status, reason",
            ),
            (LintError(ErrorKind.INVALID_VALUE, entry=2), "r.yaml: entry #2: every field must be a non-empty string"),
            (
                LintError(ErrorKind.INVALID_STATUS, ("a", "F"), 2),
                "r.yaml: entry #2: status must be one of justified, debt, untriaged",
            ),
            (LintError(ErrorKind.DUPLICATE_ENTRY, ("a", "F"), 2), "r.yaml: entry #2: duplicate entry for a F"),
        ):
            with self.subTest(kind=error.kind):
                self.assertEqual(format_invalid_entry(error, Path("r.yaml"), KEY_FIELDS), expected)

    def test_other_errors_are_rejected(self):
        with self.assertRaises(ValueError):
            format_invalid_entry(LintError(ErrorKind.UNLISTED, ("a", "F")), Path("r.yaml"), KEY_FIELDS)

    def test_summary(self):
        entries = [Entry(("a",), "debt", "x"), Entry(("b",), "untriaged", "y")]
        self.assertEqual(format_summary(entries, "test"), "2 test exceptions: 0 justified, 1 debt, 1 untriaged")
