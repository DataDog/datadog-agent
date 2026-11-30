import shlex
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from invoke.context import Context
from invoke.exceptions import Exit

from tasks.system_probe import build_sysprobe_binary


@unittest.skipUnless(sys.platform == "linux", "Linux system-probe build flags")
class TestBuildSysprobeBinary(unittest.TestCase):
    @patch.dict("os.environ", {"GOOS": "linux"})
    @patch("tasks.libs.common.utils.get_version_ldflags", return_value="")
    @patch("tasks.libs.common.utils.get_rtloader_paths", return_value=([], "", ""))
    @patch("tasks.system_probe.get_default_build_tags", side_effect=lambda **_: [])
    @patch("tasks.system_probe.embed_mbuckets_section")
    @patch("tasks.system_probe.go_build")
    def test_defers_stripping_until_after_link(self, go_build, embed, *_):
        with tempfile.TemporaryDirectory() as tmp:
            binary = Path(tmp) / "bin" / "system-probe"

            def link(*_, bin_path, post_link, **_kwargs):
                self.assertEqual(bin_path.parent.parent, binary.parent)
                self.assertEqual(bin_path.name, binary.name)
                bin_path.write_bytes(b"raw")
                self.assertFalse(binary.exists())
                post_link(bin_path)
                self.assertFalse(binary.exists())

            go_build.side_effect = link
            embed.side_effect = lambda path, **_: path.write_bytes(b"embedded")
            for strip_binary, static in ((False, False), (True, False), (False, True)):
                with self.subTest(strip_binary=strip_binary, static=static):
                    embed.reset_mock()
                    build_sysprobe_binary.body(Context(), binary=str(binary), strip_binary=strip_binary, static=static)
                    kwargs = go_build.call_args.kwargs
                    ldflags = shlex.split(kwargs["ldflags"])
                    self.assertNotIn("-s", ldflags)
                    self.assertNotIn("-w", ldflags)
                    if static:
                        self.assertIn("-linkmode=external", ldflags)
                        extldflags = next((f for f in ldflags if f.startswith("-extldflags=")), "")
                        self.assertIn("-static", extldflags.split())
                    embed.assert_called_once_with(kwargs["bin_path"], strip=strip_binary or static)
                    self.assertEqual(binary.read_bytes(), b"embedded")
                    self.assertEqual(list(binary.parent.iterdir()), [binary])

    @patch.dict("os.environ", {"GOOS": "linux"})
    @patch("tasks.system_probe.get_build_flags", return_value=("", "", {}))
    @patch("tasks.system_probe.get_default_build_tags", return_value=[])
    @patch("tasks.system_probe.embed_mbuckets_section")
    @patch("tasks.system_probe.go_build")
    def test_failed_embedding_does_not_publish_binary(self, go_build, embed, *_):
        failure = Exit("embedding failed", code=1)
        embed.side_effect = failure

        def link(*_, bin_path, post_link, **_kwargs):
            Path(bin_path).write_bytes(b"raw binary")
            post_link(bin_path)

        go_build.side_effect = link
        with tempfile.TemporaryDirectory() as tmp:
            binary = Path(tmp) / "system-probe"
            with self.assertRaises(Exit) as result:
                build_sysprobe_binary.body(Context(), binary=str(binary))
            self.assertIs(result.exception, failure)
            self.assertEqual(list(binary.parent.iterdir()), [])
