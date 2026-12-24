"""Unit tests for license_names.py"""

import os
import tempfile
import unittest

from compliance.license_names import unique_licenses


class TestUniqueLicenses(unittest.TestCase):
    """Tests for the unique_licenses function."""

    def _write_csv(self, content):
        with tempfile.NamedTemporaryFile(mode="w", suffix=".csv", delete=False, newline="") as f:
            f.write(content)
            path = f.name
        self.addCleanup(os.remove, path)
        return path

    def test_unique_sorted_licenses(self):
        """Duplicates are removed and names are sorted."""
        csv = self._write_csv(
            "Component,Origin,License,Copyright\n"
            "core,pkg/b,MIT,Copyright (c) B\n"
            "core,pkg/a,Apache-2.0,Copyright (c) A\n"
            "core,pkg/c,MIT,Copyright (c) C\n"
        )
        self.assertEqual(unique_licenses(csv), ["Apache-2.0", "MIT"])

    def test_quoted_fields(self):
        """Quoted fields with embedded commas and newlines keep the License column intact."""
        csv = self._write_csv(
            "Component,Origin,License,Copyright\n"
            'core,pkg/a,MPL-2.0,"Copyright (c) 2016, Oracle"\n'
            'core,pkg/b,BSD-3-Clause,"multi\nline copyright"\n'
        )
        self.assertEqual(unique_licenses(csv), ["BSD-3-Clause", "MPL-2.0"])

    def test_public_domain_excluded(self):
        """Public Domain is not a license and has no text to ship."""
        csv = self._write_csv(
            "Component,Origin,License,Copyright\n"
            "core,pkg/a,MIT,Copyright (c) A\n"
            "core,pkg/b,Public Domain,Public Domain\n"
        )
        self.assertEqual(unique_licenses(csv), ["MIT"])


if __name__ == "__main__":
    unittest.main()
