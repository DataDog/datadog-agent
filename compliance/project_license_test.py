"""Unit tests for project_license.py"""

import os
import tempfile
import unittest

from compliance.project_license import main

# Realistic slice of LICENSE-3rdparty.csv: header, quoted copyright, and a
# duplicate origin row (last row wins, like omnibus).
_CSV = """Component,Origin,License,Copyright
core,pkg/b,MIT,Copyright (c) B
core,pkg/a,Apache-2.0,Copyright (c) A
core,pkg/c,MPL-2.0,"Copyright (c) 2016, Oracle"
core,pkg/b,0BSD,Copyright (c) B again
"""

_BODY = "Sample license\nSecond line\n"

_EXPECTED_WITH_CSV = (
    'agent 7.85.5 license: "Apache-2.0"\n'
    "\n"
    "Sample license\n"
    "Second line\n"
    "\n"
    'This product bundles the third-party transitive dependency pkg/a,\n'
    'which is available under a "Apache-2.0" License.\n'
    "\n"
    'This product bundles the third-party transitive dependency pkg/b,\n'
    'which is available under a "0BSD" License.\n'
    "\n"
    'This product bundles the third-party transitive dependency pkg/c,\n'
    'which is available under a "MPL-2.0" License.\n'
)

_EXPECTED_WITHOUT_CSV = 'agent 7.85.5 license: "Apache-2.0"\n\nSample license\nSecond line\n'


class TestMain(unittest.TestCase):
    """Tests running the tool end to end on real files."""

    def _run(self, with_csv):
        with tempfile.TemporaryDirectory() as tmp:
            text_path = os.path.join(tmp, "text")
            out_path = os.path.join(tmp, "out")
            with open(text_path, "w", encoding="utf-8") as f:
                f.write(_BODY)
            args = [
                "--name",
                "agent",
                "--version",
                "7.85.5",
                "--license",
                "Apache-2.0",
                "--license-text",
                text_path,
                "--out",
                out_path,
            ]
            if with_csv:
                csv_path = os.path.join(tmp, "csv")
                with open(csv_path, "w", encoding="utf-8") as f:
                    f.write(_CSV)
                args += ["--csv", csv_path]
            main(args)
            with open(out_path, encoding="utf-8") as f:
                return f.read()

    def test_with_csv(self):
        """Header, license text, then one stanza per unique origin, sorted, last row winning duplicates."""
        self.assertEqual(self._run(True), _EXPECTED_WITH_CSV)

    def test_without_csv(self):
        """Without a CSV the file stops after the license text."""
        self.assertEqual(self._run(False), _EXPECTED_WITHOUT_CSV)


if __name__ == "__main__":
    unittest.main()
