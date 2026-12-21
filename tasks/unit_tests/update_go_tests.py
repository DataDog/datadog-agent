import re
import unittest

from tasks.update_go import (
    PATTERN_MAJOR_MINOR,
    PATTERN_MAJOR_MINOR_BUGFIX,
    _get_major_minor_version,
    _get_pattern,
)


class TestUpdateGo(unittest.TestCase):
    def test_get_minor_version(self):
        self.assertEqual(_get_major_minor_version("1.2.3"), "1.2")

    def test_release_version_pattern(self):
        pattern = _get_pattern("", "", is_bugfix=True)
        for version in ("1.26.11", "1.28.0", "1.28rc1"):
            with self.subTest(version=version):
                self.assertIsNotNone(re.fullmatch(pattern, version))
        for version in ("1.28", "1x28x1", "1.28rc", "1.28rc1junk", "1.28.0junk"):
            with self.subTest(version=version):
                self.assertIsNone(re.fullmatch(pattern, version))

    def test_get_pattern(self):
        self.assertEqual(_get_pattern("p+e", "p.st", is_bugfix=True), rf'(p\+e){PATTERN_MAJOR_MINOR_BUGFIX}(p\.st)')
        self.assertEqual(_get_pattern("p(re)", "p*st", is_bugfix=False), rf'(p\(re\)){PATTERN_MAJOR_MINOR}(p\*st)')
