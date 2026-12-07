import shutil
import tempfile
import unittest
from pathlib import Path

from tasks.checks import PREAMBLE_FILE_NAME, sync_specs
from tasks.checks import _render_spec_via_ddev as render_spec

TESTDATA = Path(__file__).parent / "testdata" / "spec_sync"


def _fake_render(rendered_files):
    """Build a render_func stub returning fixed files, with no ddev dependency."""

    def render(check, spec_path):
        return dict(rendered_files), []

    return render


class SpecSyncTestBase(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        self.assets = self.tmp / "assets"
        self.conf = self.tmp / "conf.d"
        (self.assets / "mycheck").mkdir(parents=True)
        (self.assets / "mycheck" / "spec.yaml").write_text("# spec\n", encoding="utf-8")
        (self.conf / "mycheck.d").mkdir(parents=True)
        self.target = self.conf / "mycheck.d" / "conf.yaml.default"

    def tearDown(self):
        shutil.rmtree(self.tmp)


class TestSpecSyncLogic(SpecSyncTestBase):
    def test_in_sync_passes(self):
        contents = "instances:\n  - {}\n"
        self.target.write_text(contents, encoding="utf-8")

        result = sync_specs(self.assets, self.conf, render_func=_fake_render({"conf.yaml.default": contents}))
        self.assertEqual(result.failures, [])
        self.assertEqual(result.check_count, 1)

    def test_out_of_sync_is_reported_then_fixed(self):
        contents = "instances:\n  - {}\n"
        self.target.write_text("instances:\n  - {tags: [x]}\n", encoding="utf-8")

        # Negative control: the drift is reported with a diff and the fix command.
        result = sync_specs(self.assets, self.conf, render_func=_fake_render({"conf.yaml.default": contents}))
        self.assertEqual(len(result.failures), 1)
        self.assertIn("is not in sync", result.failures[0])
        self.assertIn("checks.spec-sync --write", result.failures[0])
        self.assertIn("- {tags: [x]}", result.failures[0])
        self.assertEqual(result.actions, [])

        # Fix: --write rewrites the file, and a second run is clean.
        result = sync_specs(
            self.assets, self.conf, write=True, render_func=_fake_render({"conf.yaml.default": contents})
        )
        self.assertEqual(result.failures, [])
        self.assertTrue(self.target.read_text(encoding="utf-8") == contents)
        self.assertTrue(
            any("Updated" in action for action in result.actions),
            f"expected an update action, got {result.actions}",
        )

        result = sync_specs(self.assets, self.conf, render_func=_fake_render({"conf.yaml.default": contents}))
        self.assertEqual(result.failures, [])

    def test_missing_default_config_is_never_created(self):
        # A conf.yaml.default is loaded by the agent on every install, so creating
        # one enables the check by default: --write must refuse to create it.
        self.target.unlink(missing_ok=True)

        render = _fake_render({"conf.yaml.default": "x: 1\n"})
        result = sync_specs(self.assets, self.conf, write=True, render_func=render)
        self.assertEqual(len(result.failures), 1)
        self.assertIn("does not create one", result.failures[0])
        self.assertFalse(self.target.exists())
        self.assertEqual(result.actions, [])

    def test_missing_example_is_reported_and_created(self):
        self.target.unlink(missing_ok=True)
        (self.conf / "mycheck.d").rmdir()

        render = _fake_render({"conf.yaml.example": "x: 1\n"})
        result = sync_specs(self.assets, self.conf, render_func=render)
        self.assertEqual(len(result.failures), 1)
        self.assertIn("is missing", result.failures[0])

        # --write creates the file, including the check directory when needed.
        result = sync_specs(self.assets, self.conf, write=True, render_func=render)
        self.assertEqual(result.failures, [])
        self.assertEqual((self.conf / "mycheck.d" / "conf.yaml.example").read_text(encoding="utf-8"), "x: 1\n")
        self.assertTrue(any("Wrote" in action for action in result.actions))

    def test_spec_rendering_errors_are_failures(self):
        def render(check, spec_path):
            return {}, [f"{spec_path}: something is wrong"]

        result = sync_specs(self.assets, self.conf, render_func=render)
        self.assertEqual(result.failures, [f"{self.assets / 'mycheck' / 'spec.yaml'}: something is wrong"])

    def test_example_file_for_check_shipping_default_is_rejected(self):
        # A spec that renders conf.yaml.example while the check ships a
        # conf.yaml.default leaves the active configuration unchecked: the spec
        # must render it instead, and nothing else is rendered from that spec.
        self.target.write_text("instances:\n  - {}\n", encoding="utf-8")

        render = _fake_render({"conf.yaml.example": "instances:\n  - {}\n"})
        result = sync_specs(self.assets, self.conf, render_func=render)
        self.assertEqual(len(result.failures), 1)
        self.assertIn("ships a conf.yaml.default, but its spec does not render one", result.failures[0])

        # Even with --write, no conf.yaml.example must be created.
        result = sync_specs(self.assets, self.conf, write=True, render_func=render)
        self.assertEqual(len(result.failures), 1)
        self.assertFalse((self.conf / "mycheck.d" / "conf.yaml.example").exists())

    def test_default_is_still_checked_when_check_also_ships_example(self):
        # When a check ships both files, a spec rendering only the conf.yaml.example
        # must still be reported: the active conf.yaml.default would go unchecked.
        self.target.write_text("instances:\n  - {}\n", encoding="utf-8")
        (self.conf / "mycheck.d" / "conf.yaml.example").write_text("instances:\n  - {}\n", encoding="utf-8")

        result = sync_specs(self.assets, self.conf, render_func=_fake_render({"conf.yaml.example": "x: 1\n"}))
        self.assertTrue(any("does not render one" in failure for failure in result.failures), result.failures)

    def test_preamble_is_prepended(self):
        contents = "instances:\n  - {}\n"
        self.target.write_text(contents, encoding="utf-8")
        (self.assets / "mycheck" / PREAMBLE_FILE_NAME).write_text("## banner\n", encoding="utf-8")

        result = sync_specs(self.assets, self.conf, render_func=_fake_render({"conf.yaml.default": contents}))
        self.assertIn(f"{self.target} is not in sync", result.failures[0])
        self.assertIn("## banner", result.failures[0])

        sync_specs(self.assets, self.conf, write=True, render_func=_fake_render({"conf.yaml.default": contents}))
        self.assertEqual(self.target.read_text(encoding="utf-8"), f"## banner\n\n{contents}")

    def test_preamble_with_active_line_is_rejected(self):
        # A preamble is prepended after the spec is validated, so an uncommented
        # line could change the shipped configuration or invalidate its YAML.
        self.target.write_text("instances:\n  - {}\n", encoding="utf-8")
        (self.assets / "mycheck" / PREAMBLE_FILE_NAME).write_text(
            "## banner\ninstances:\n  - enabled: true\n", encoding="utf-8"
        )

        render = _fake_render({"conf.yaml.default": "instances:\n  - {}\n"})
        result = sync_specs(self.assets, self.conf, render_func=render)
        self.assertEqual(len(result.failures), 1)
        self.assertIn("preambles may only contain YAML comments", result.failures[0])

        # Even with --write, the invalid preamble must not reach the file.
        result = sync_specs(self.assets, self.conf, write=True, render_func=render)
        self.assertEqual(len(result.failures), 1)
        self.assertEqual(self.target.read_text(encoding="utf-8"), "instances:\n  - {}\n")

    def test_unknown_check_fails_closed(self):
        result = sync_specs(self.assets, self.conf, check="nosuchcheck", render_func=_fake_render({}))
        self.assertEqual(len(result.failures), 1)
        self.assertIn("no spec file found for check 'nosuchcheck'", result.failures[0])

    def test_missing_assets_dir_fails_closed(self):
        shutil.rmtree(self.assets)
        result = sync_specs(self.assets, self.conf, render_func=_fake_render({}))
        self.assertEqual(len(result.failures), 1)
        self.assertIn("configuration specs directory not found", result.failures[0])


class TestSpecSyncWithDdev(unittest.TestCase):
    """Exercises the real ddev renderer; requires datadog-checks-dev."""

    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        self.assets = self.tmp / "assets"
        self.conf = self.tmp / "conf.d"
        shutil.copytree(TESTDATA / "fixture_check", self.assets / "fixture_check")
        (self.conf / "fixture_check.d").mkdir(parents=True)

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def test_real_renderer_end_to_end(self):
        # Shipping a conf.yaml.default is a deliberate act, so it is created by
        # hand first; the task then keeps it in sync with the spec.
        (self.conf / "fixture_check.d" / "conf.yaml.default").write_text("instances:\n  - {}\n", encoding="utf-8")

        # Positive control: rewriting the file to the rendered content then syncing passes.
        result = sync_specs(self.assets, self.conf, write=True, render_func=render_spec)
        self.assertEqual(result.failures, [])
        contents = (self.conf / "fixture_check.d" / "conf.yaml.default").read_text(encoding="utf-8")
        self.assertIn("## @param frobnicate - boolean - optional - default: false", contents)
        self.assertIn("# frobnicate: false", contents)

        result = sync_specs(self.assets, self.conf, render_func=render_spec)
        self.assertEqual(result.failures, [])

        # Negative control: drift is caught by the real entry point.
        target = self.conf / "fixture_check.d" / "conf.yaml.default"
        target.write_text(contents.replace("default: false", "default: true"), encoding="utf-8")
        result = sync_specs(self.assets, self.conf, render_func=render_spec)
        self.assertEqual(len(result.failures), 1)
        self.assertIn("is not in sync", result.failures[0])

    def test_invalid_spec_is_rejected(self):
        shutil.copytree(TESTDATA / "bad_check", self.assets / "bad_check")
        (self.conf / "bad_check.d").mkdir()

        result = sync_specs(self.assets, self.conf, render_func=render_spec)
        self.assertTrue(any("must be a number" in failure for failure in result.failures), result.failures)
        # No configuration file must be written from an invalid spec.
        self.assertFalse((self.conf / "bad_check.d" / "conf.yaml.default").exists())


if __name__ == "__main__":
    unittest.main()
