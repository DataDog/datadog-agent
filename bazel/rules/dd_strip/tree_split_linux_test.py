import os
import pathlib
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
        path = self.debug_root / "test_binary.dbg"
        output = self._readelf("-S", path).stdout
        self.assertRegex(output, r"\s\.debug_info\s")

    def test_stripped_elf_file_has_no_debug_info(self):
        path = self.stripped_root / "test_binary"
        output = self._readelf("-S", path).stdout
        self.assertNotRegex(output, r"\s\.debug_info\s")

    def test_stripped_elf_file_has_debuglink_to_its_dbg_twin(self):
        path = self.stripped_root / "test_binary"
        output = self._readelf("-p", ".gnu_debuglink", path).stdout
        self.assertRegex(output, r"\stest_binary.dbg\s")

    def test_debug_tree_contains_only_dbg_files(self):
        non_dbg_paths = []
        for dirpath, _dirnames, filenames in self.debug_root.walk():
            non_dbg_paths.extend([(dirpath / fn) for fn in filenames if not fn.endswith(".dbg")])

        self.assertEqual(non_dbg_paths, [], f"Found non-dbg files in debug tree: {non_dbg_paths}")


if __name__ == '__main__':
    unittest.main()
