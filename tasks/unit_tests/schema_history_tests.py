import json
import os
import subprocess
import tempfile
import textwrap
import unittest

from invoke.exceptions import Exit

import tasks.schema.history as history
import tasks.schema.locate as locate

_GIT_ENV = {
    "GIT_AUTHOR_NAME": "test",
    "GIT_AUTHOR_EMAIL": "test@example.com",
    "GIT_COMMITTER_NAME": "test",
    "GIT_COMMITTER_EMAIL": "test@example.com",
    "GIT_CONFIG_GLOBAL": os.devnull,
    "GIT_CONFIG_NOSYSTEM": "1",
}


class TestScanFind(unittest.TestCase):
    """The text scan must agree with a full parse, or give up with _Unsure."""

    TEXT = textwrap.dedent(
        """\
        # top comment
        properties:
          api_key:
            node_type: setting
            description: |-
              properties:
              not_a_key: true
            default: ''
          proxy:
            node_type: section
            properties:

              # comment between keys
              https:
                node_type: setting
                default: ''
          apm_config:
            $ref: apm_config.yaml
          inline_ref: {$ref: other.yaml}
          list_setting:
            env_vars:
            - DD_LIST
          empty_section:
            properties: {}
        """
    )

    def assertSameAsParse(self, path):
        import yaml

        parts = path.split(".")
        expected = history._parsed_find(yaml.safe_load(self.TEXT), parts)
        got = history._scan_find(self.TEXT, parts)
        if expected[1] is None:
            self.assertIsNone(got[1], path)
        else:
            self.assertEqual(got, expected, path)

    def test_matches_full_parse(self):
        for path in [
            "api_key",
            "proxy",
            "proxy.https",
            "apm_config",
            "apm_config.enabled",
            "inline_ref.foo",
            "list_setting",
            "empty_section",
            "empty_section.child",
            "not_a_key",
            "proxy.nope",
            "api_key.child",
        ]:
            self.assertSameAsParse(path)

    def test_stops_at_ref(self):
        self.assertEqual(history._scan_find(self.TEXT, ["apm_config", "enabled"]), (1, {"$ref": "apm_config.yaml"}))
        self.assertEqual(history._scan_find(self.TEXT, ["inline_ref", "x"]), (1, {"$ref": "other.yaml"}))

    def test_quoted_key_is_unsure(self):
        with self.assertRaises(history._Unsure):
            history._scan_find('properties:\n  "api_key":\n    default: 1\n', ["api_key"])

    def test_flow_style_properties_is_unsure(self):
        with self.assertRaises(history._Unsure):
            history._scan_find("properties: {api_key: {default: 1}}\n", ["api_key"])


class TestFirstRelease(unittest.TestCase):
    def setUp(self):
        self.resolver = history.ReleaseResolver(release_json=os.devnull)
        self.resolver._milestone = "7.90.0"

    def test_prefers_final_tag_of_earliest_release(self):
        tags = ["7.81.0-rc.2", "7.81.0", "7.81.0-rc.1", "7.82.0", "6.53.0", "7.81.0-devel"]
        self.assertEqual(self.resolver._first_release(tags), "7.81.0")

    def test_first_rc_when_not_released_yet(self):
        self.assertEqual(self.resolver._first_release(["7.87.0-rc.3", "7.87.0-rc.1"]), "7.87.0-rc.1")

    def test_patch_release_before_next_minor(self):
        self.assertEqual(self.resolver._first_release(["7.82.0", "7.81.1"]), "7.81.1")

    def test_unreleased_uses_milestone(self):
        self.assertEqual(self.resolver._first_release(["7.88.0-devel"]), "7.90.0 (unreleased)")


class TestDescribe(unittest.TestCase):
    def test_added_removed(self):
        self.assertEqual(history._describe(None, {"a": 1}), "added")
        self.assertEqual(history._describe({"a": 1}, None), "removed")

    def test_changed_keys(self):
        self.assertEqual(history._describe({"a": 1, "b": 2}, {"a": 2, "c": 3}), "changed: a, b +1 more")

    def test_section_children(self):
        old = {"description": "x", "properties": {"one": {"default": 1}, "two": {}}}
        new = {"description": "x", "properties": {"one": {"default": 2}, "two": {}}}
        self.assertEqual(history._describe(old, new), "changed: one")


class TestHistoryInGitRepo(unittest.TestCase):
    """Builds a git repo whose schema is moved, split, and has a setting renamed."""

    OLD_TOP = "pkg/config/schema/core_schema.yaml"
    TOP = "pkg/config/schema/yaml/core_schema.yaml"

    def setUp(self):
        self._tempdir = tempfile.TemporaryDirectory()
        self.dir = os.path.realpath(self._tempdir.name)
        self._cwd = os.getcwd()
        self._env = {k: os.environ.get(k) for k in _GIT_ENV}
        os.environ.update(_GIT_ENV)
        os.chdir(self.dir)
        self._git("init", "-q")
        self._write("release.json", json.dumps({"current_milestone": "7.3.0"}))

        self._write(
            self.OLD_TOP,
            """\
            properties:
              api_key:
                node_type: setting
                default: ''
              old_flag:
                node_type: setting
                default: false
              gone:
                node_type: setting
                default: 1
              apm_config:
                node_type: section
                properties:
                  enabled:
                    node_type: setting
                    default: false
            """,
        )
        self.c1 = self._commit("Add schema")
        self._git("tag", "7.1.0")

        self._write(self.OLD_TOP, self._read(self.OLD_TOP).replace("default: ''", "default: 'x'"))
        self.c2 = self._commit("Change api_key default")

        # Move the top file and split apm_config into a sub-file: no semantic change except 'gone'.
        os.makedirs("pkg/config/schema/yaml")
        self._git("mv", self.OLD_TOP, self.TOP)
        self._write(
            self.TOP,
            """\
            properties:
              api_key:
                node_type: setting
                default: 'x'
              old_flag:
                node_type: setting
                default: false
              apm_config:
                $ref: apm_config.yaml
            """,
        )
        self._write(
            "pkg/config/schema/yaml/apm_config.yaml",
            """\
            node_type: section
            properties:
              enabled:
                node_type: setting
                default: false
            """,
        )
        self.c3 = self._commit("Move and split the schema, remove gone")
        self._git("tag", "7.2.0-rc.1")

        self._write(
            self.TOP,
            """\
            properties:
              api_key:
                node_type: setting
                default: 'x'
              new_flag:
                node_type: setting
                default: false
                renamed_from:
                  old_flag: "7.3.0"
              apm_config:
                $ref: apm_config.yaml
            """,
        )
        self._write(
            "pkg/config/schema/yaml/apm_config.yaml",
            self._read("pkg/config/schema/yaml/apm_config.yaml").replace("default: false", "default: true"),
        )
        self.c4 = self._commit("Rename old_flag and enable APM")
        # Absolute path: locate._compose caches by path, and the relative one is also the real schema's.
        self.schemas = [("core", os.path.join(self.dir, self.TOP))]

    def tearDown(self):
        os.chdir(self._cwd)
        for key, value in self._env.items():
            if value is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = value
        self._tempdir.cleanup()

    def _git(self, *args):
        return subprocess.run(["git", *args], capture_output=True, text=True, check=True).stdout.strip()

    def _write(self, path, content):
        os.makedirs(os.path.dirname(path) or ".", exist_ok=True)
        with open(path, "w") as f:
            f.write(textwrap.dedent(content))

    def _read(self, path):
        with open(path) as f:
            return f.read()

    def _commit(self, message):
        self._git("add", "-A")
        self._git("commit", "-q", "--no-verify", "-m", message)
        return self._git("rev-parse", "--short=11", "HEAD")

    def _history(self, setting):
        return history.setting_history(setting, self.schemas[0][1])

    def _changes(self, events):
        return [(e["commit"][:11], e["version"], e["change"]) for e in events]

    def test_setting_followed_across_move(self):
        h = self._history("api_key")
        self.assertEqual(h["introduced_in"], "7.1.0")
        self.assertTrue(h["predates_schema"])
        self.assertEqual(
            self._changes(h["commits"]),
            [(self.c1, "7.1.0", "added"), (self.c2, "7.2.0-rc.1", "changed: default")],
        )

    def test_setting_followed_across_split(self):
        h = self._history("apm_config.enabled")
        self.assertEqual(
            self._changes(h["commits"]),
            [(self.c1, "7.1.0", "added"), (self.c4, "7.3.0 (unreleased)", "changed: default")],
        )

    def test_renamed_setting_lists_former_name_history(self):
        h = self._history("new_flag")
        self.assertEqual(self._changes(h["commits"]), [(self.c4, "7.3.0 (unreleased)", "added")])
        self.assertFalse(h["predates_schema"])
        former = h["former_names"]["old_flag"]
        self.assertEqual(former["deprecated_in"], "7.3.0")
        self.assertEqual(
            self._changes(former["commits"]),
            [(self.c1, "7.1.0", "added"), (self.c4, "7.3.0 (unreleased)", "removed")],
        )

    def test_never_existing_setting_has_no_history(self):
        self.assertIsNone(self._history("nope"))

    def test_run_locate_with_former_name_redirects(self):
        out = locate.run_locate("old_flag", schemas=self.schemas, history=True)
        self.assertIn("'old_flag' was renamed to 'new_flag' (deprecated in 7.3.0).", out)
        self.assertIn(f"{self.TOP}:", out)
        self.assertIn("History of 'new_flag' [core]:", out)
        self.assertIn("Former name 'old_flag'", out)

    def test_run_locate_removed_setting(self):
        out = locate.run_locate("gone", schemas=self.schemas, history=True)
        self.assertIn("[core] 'gone' is no longer in the schema.", out)
        self.assertIn("<= 7.1.0 (present in the first schema commit", out)
        self.assertRegex(out, rf"{self.c3}\s+removed")

    def test_run_locate_json_includes_history(self):
        matches = json.loads(locate.run_locate("api_key", schemas=self.schemas, as_json=True, history=True))
        self.assertEqual(len(matches), 1)
        self.assertEqual(matches[0]["history"]["introduced_in"], "7.1.0")

    def test_run_locate_without_history_is_unchanged(self):
        with self.assertRaises(Exit):
            locate.run_locate("gone", schemas=self.schemas)
        self.assertNotIn("History", locate.run_locate("api_key", schemas=self.schemas))

    def test_run_locate_uncommitted_setting(self):
        self._write(self.TOP, self._read(self.TOP) + "  fresh:\n    node_type: setting\n    default: 1\n")
        out = locate.run_locate("fresh", schemas=self.schemas, history=True)
        self.assertIn("No history for 'fresh' [core]: it is not in any commit yet.", out)
        matches = json.loads(locate.run_locate("fresh", schemas=self.schemas, as_json=True, history=True))
        self.assertIsNone(matches[0]["history"])

    def test_history_rejects_patterns(self):
        with self.assertRaises(Exit):
            locate.run_locate("*flag", schemas=self.schemas, history=True)

    def test_history_outside_git_repo_fails_cleanly(self):
        with tempfile.TemporaryDirectory() as outside:
            os.chdir(outside)
            os.makedirs("s")
            self._write("s/core.yaml", "properties:\n  a:\n    node_type: setting\n")
            with self.assertRaises(Exit):
                locate.run_locate("a", schemas=[("core", "s/core.yaml")], history=True)
