"""Unit tests for prefix_manifest.py"""

import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from deps.agent_integrations import prefix_manifest


class TestPrefixManifest(unittest.TestCase):
    def test_adds_header_and_prefix(self):
        tmp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(tmp_dir.cleanup)
        tmp = Path(tmp_dir.name)
        manifest = tmp / "manifest.txt"
        manifest.write_text("lib/python3.13/site-packages/demo\nlib/python3.13/site-packages/demo/__init__.py\n")
        output = tmp / "out.txt"
        argv = ["prefix_manifest.py", "--manifest", str(manifest), "--prefix", "./embedded", "--output", str(output)]
        with mock.patch.object(sys, "argv", argv):
            prefix_manifest.main()
        self.assertEqual(
            output.read_text(),
            "# DO NOT REMOVE/MODIFY - used by package removal tasks\n"
            "./embedded/lib/python3.13/site-packages/demo\n"
            "./embedded/lib/python3.13/site-packages/demo/__init__.py\n",
        )


if __name__ == "__main__":
    unittest.main()
