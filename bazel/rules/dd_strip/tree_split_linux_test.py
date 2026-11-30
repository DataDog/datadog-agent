import os
import pathlib
import re
import subprocess
import unittest

from python.runfiles import Runfiles


class TestTreeStripping(unittest.TestCase):
    r = Runfiles.CreateOrRaise()
    original_root = pathlib.Path(r.Rlocation(os.environ["ORIGINAL"]))
    debug_root = pathlib.Path(r.Rlocation(os.environ["DEBUG"]))
    stripped_root = pathlib.Path(r.Rlocation(os.environ["STRIPPED"]))
    readelf_path = r.Rlocation(os.environ["READELF"])

    def _readelf(self, *args):
        return subprocess.run([self.readelf_path, *args], capture_output=True, text=True, check=True)

    def _assert_has_debug_info(self, path):
        self.assertRegex(self._readelf("-S", path).stdout, r"\s\.debug_info\s")

    def _assert_has_no_debug_info(self, path):
        self.assertNotRegex(self._readelf("-S", path).stdout, r"\s\.debug_info\s")

    def _assert_debuglink(self, path, filename):
        output = self._readelf("-p", ".gnu_debuglink", path).stdout
        self.assertRegex(output, rf"\s{re.escape(filename)}\s")

    def _assert_split_elf(self, relpath):
        relpath = pathlib.Path(relpath)
        self._assert_has_debug_info(self.original_root / relpath)
        self._assert_has_debug_info(self.debug_root / relpath.with_name(relpath.name + ".dbg"))
        self._assert_has_no_debug_info(self.stripped_root / relpath)
        self._assert_debuglink(self.stripped_root / relpath, relpath.name + ".dbg")

    def test_non_elf_file_is_copied_unchanged(self):
        relpath = pathlib.Path("lib/python/notelf.py")
        self.assertEqual(
            (self.original_root / relpath).read_bytes(),
            (self.stripped_root / relpath).read_bytes(),
        )

    def test_non_elf_file_has_no_dbg_twin(self):
        path = self.debug_root / "lib/python/notelf.py.dbg"
        self.assertFalse(path.exists(), f"expected '{path}' (dbg twin) to not exist, but it does")

    def test_elf_file_has_dbg_twin(self):
        self._assert_has_debug_info(self.debug_root / "test_binary.dbg")

    def test_stripped_elf_file_has_no_debug_info(self):
        self._assert_has_no_debug_info(self.stripped_root / "test_binary")

    def test_stripped_elf_file_has_debuglink_to_its_dbg_twin(self):
        self._assert_debuglink(self.stripped_root / "test_binary", "test_binary.dbg")

    def test_nested_elf_files(self):
        for relpath in ("lib/package_a/native.so", "lib/package_b/native.so"):
            with self.subTest(relpath=relpath):
                self._assert_split_elf(relpath)

    def test_stale_debuglink_is_replaced(self):
        relpath = pathlib.Path("test_stale_debuglink")
        # Verify the fixture really has an obsolete link before checking its replacement.
        self._assert_debuglink(self.original_root / relpath, relpath.name + ".old.dbg")
        self._assert_split_elf(relpath)

    def test_debug_tree_contains_only_dbg_files(self):
        non_dbg_paths = []
        for dirpath, _dirnames, filenames in self.debug_root.walk(on_error=_raise):
            non_dbg_paths.extend([(dirpath / fn) for fn in filenames if not fn.endswith(".dbg")])

        self.assertEqual(non_dbg_paths, [], f"Found non-dbg files in debug tree: {non_dbg_paths}")


def _raise(exc):
    raise exc


if __name__ == '__main__':
    unittest.main()
