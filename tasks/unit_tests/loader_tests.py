import unittest
from unittest.mock import patch

from invoke import MockContext

from tasks.flavor import FipsBackend
from tasks.loader import build

FIPS_TAGS = {"goexperiment.systemcrypto", "requirefips"}


@patch("tasks.loader.get_build_flags", return_value=("ld", "gc", {}))
@patch("tasks.loader.go_build")
class TestLoaderBuild(unittest.TestCase):
    def build_tags(self, go_build, fips_backend):
        build(MockContext(), fips_backend=fips_backend)
        return go_build.call_args.kwargs["build_tags"]

    def test_fips_build_has_fips_tags(self, go_build, _):
        tags = self.build_tags(go_build, FipsBackend.msgo)
        for tag in FIPS_TAGS:
            self.assertIn(tag, tags)

    def test_default_build_has_no_fips_tags(self, go_build, _):
        tags = self.build_tags(go_build, FipsBackend.none)
        for tag in FIPS_TAGS:
            self.assertNotIn(tag, tags)


if __name__ == "__main__":
    unittest.main()
