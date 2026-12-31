from __future__ import annotations

import re
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from invoke.exceptions import Exit

from tasks.renovate import (
    ANSIBLE_COLLECTION_ARCHIVE_URLS,
    ANSIBLE_COLLECTION_TEST_FILE,
    _aws_s3_object_exists,
    _extract_call_names,
    _extract_urls,
    _parse_deps_dir,
    _parse_top_level_namespace,
    _pin_ansible_collection_hash,
    _pinned_ansible_collection,
    ansible_collection_s3_key,
)


class TestParseTopLevelNamespace(unittest.TestCase):
    def test_simple_string(self):
        text = 'foo = "bar"\nhttp_archive(\n    name = "x",\n)\n'
        ns = _parse_top_level_namespace(text)
        self.assertEqual(ns["foo"], "bar")

    def test_tuple(self):
        text = 'ver = ("3", "45", "00")\nhttp_archive(\n    name = "x",\n)\n'
        ns = _parse_top_level_namespace(text)
        self.assertEqual(ns["ver"], ("3", "45", "00"))

    def test_derived_variable(self):
        text = (
            'ver = ("3", "45", "00")\n'
            'amalgamation = "sqlite-amalgamation-{}00".format("".join(ver))\n'
            'http_archive(\n    name = "x",\n)\n'
        )
        ns = _parse_top_level_namespace(text)
        # "".join(("3","45","00")) = "34500", then + "00" suffix = "3450000"
        self.assertEqual(ns["amalgamation"], "sqlite-amalgamation-3450000")

    def test_stops_before_http_archive(self):
        # Variables defined inside a block must not bleed into the namespace.
        text = 'top = "yes"\n' 'http_archive(\n' '    name = "x",\n' '    inside = "no",\n' ')\n'
        ns = _parse_top_level_namespace(text)
        self.assertIn("top", ns)
        self.assertNotIn("inside", ns)

    def test_stops_before_http_file(self):
        text = 'top = "yes"\nhttp_file(\n    name = "x",\n)\n'
        ns = _parse_top_level_namespace(text)
        self.assertIn("top", ns)

    def test_invalid_expression_skipped(self):
        # An unresolvable expression must not raise — just be absent from namespace.
        text = 'good = "ok"\nbad = unknown_var + 1\nhttp_archive(\n    name = "x",\n)\n'
        ns = _parse_top_level_namespace(text)
        self.assertEqual(ns["good"], "ok")
        self.assertNotIn("bad", ns)

    def test_empty_preamble(self):
        text = 'http_archive(\n    name = "x",\n    url = "https://example.com/x.tar.gz",\n)\n'
        ns = _parse_top_level_namespace(text)
        self.assertEqual(ns, {})


class TestExtractUrls(unittest.TestCase):
    def test_plain_literal_url(self):
        body = '    url = "https://example.com/pkg-1.0.tar.gz",\n'
        self.assertEqual(_extract_urls(body), ["https://example.com/pkg-1.0.tar.gz"])

    def test_multiple_literal_urls(self):
        body = (
            '    urls = [\n'
            '        "https://mirror.example.com/pkg-1.0.tar.gz",\n'
            '        "https://github.com/org/pkg/releases/download/v1.0/pkg-1.0.tar.gz",\n'
            '    ],\n'
        )
        urls = _extract_urls(body)
        self.assertEqual(len(urls), 2)
        self.assertIn("https://mirror.example.com/pkg-1.0.tar.gz", urls)
        self.assertIn("https://github.com/org/pkg/releases/download/v1.0/pkg-1.0.tar.gz", urls)

    def test_no_urls_no_namespace(self):
        body = '    url = "https://example.com/{}.zip".format(ver),\n'
        self.assertEqual(_extract_urls(body), [])

    def test_template_url_resolved_via_namespace(self):
        # Mirrors the sqlite3 pattern: url = ".../{}.zip".format(amalgamation)
        ns = {"amalgamation": "sqlite-amalgamation-345000"}
        body = '    url = "https://www.sqlite.org/2025/{}.zip".format(amalgamation),\n'
        urls = _extract_urls(body, ns)
        self.assertEqual(urls, ["https://www.sqlite.org/2025/sqlite-amalgamation-345000.zip"])

    def test_template_urls_list_comprehension_resolved(self):
        # Mirrors the sqlite3_license pattern:
        #   urls = [url.format(ver_str) for url in ("https://.../{}/LICENSE.md",)]
        ns = {"ver_str": "3.45.0"}
        body = (
            '    urls = [u.format(ver_str) for u in (\n'
            '        "https://raw.githubusercontent.com/sqlite/sqlite/version-{}/LICENSE.md",\n'
            '    )],\n'
        )
        urls = _extract_urls(body, ns)
        self.assertEqual(
            urls,
            ["https://raw.githubusercontent.com/sqlite/sqlite/version-3.45.0/LICENSE.md"],
        )

    def test_template_url_unresolvable_skipped(self):
        # Unknown variable — must not raise, must return empty list.
        ns: dict = {}
        body = '    url = "https://example.com/{}".format(unknown_var),\n'
        self.assertEqual(_extract_urls(body, ns), [])

    def test_literal_takes_priority_over_namespace(self):
        # If there are plain literals, we never try to eval anything.
        ns = {"ver": "1.0"}
        body = '    url = "https://example.com/pkg-1.0.tar.gz",\n'
        self.assertEqual(_extract_urls(body, ns), ["https://example.com/pkg-1.0.tar.gz"])


class TestExtractCallNames(unittest.TestCase):
    PATH = Path("deps/repos.MODULE.bazel")

    def test_comment_with_apostrophe_does_not_swallow_following_blocks(self):
        # Regression test: an apostrophe inside a `#` comment (e.g. "policy's")
        # used to be mistaken for the start of a string literal, which made the
        # depth-counting scanner consume the rest of the file, silently
        # dropping every http_archive block after it, such as "systemd" here.
        text = (
            'http_archive(\n'
            '    name = "foo",\n'
            "    # This dep's source is mirrored, per some policy.\n"
            '    url = "https://example.com/foo.tar.gz",\n'
            ')\n'
            '\n'
            'http_archive(\n'
            '    name = "bar",\n'
            ')\n'
        )
        self.assertEqual(_extract_call_names(text, "http_archive", self.PATH), {"foo", "bar"})


class TestParseDepsDir(unittest.TestCase):
    def test_discovers_openssl_archive_alongside_http_rules(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            deps_dir = Path(tmpdir)
            (deps_dir / "openssl").mkdir()
            (deps_dir / "openssl" / "openssl.MODULE.bazel").write_text(
                'openssl_archive = use_repo_rule("//deps/openssl:openssl_repo.bzl", "openssl_archive")\n'
                'openssl_archive(\n'
                '    name = "openssl",\n'
                '    sha256 = "deadbeef",\n'
                ')\n'
            )
            (deps_dir / "repos.MODULE.bazel").write_text(
                'http_archive(\n    name = "zlib",\n)\nhttp_file(\n    name = "cacert_pem",\n)\n'
            )
            self.assertEqual(_parse_deps_dir(deps_dir), {"openssl", "zlib", "cacert_pem"})


class TestSqliteIntegration(unittest.TestCase):
    """End-to-end: namespace parsed from a sqlite-style preamble resolves both blocks."""

    PREAMBLE = (
        'sqlite_ver = ("3", "45", "00")\n'
        'sqlite_amalgamation = "sqlite-amalgamation-{}00".format("".join(sqlite_ver))\n'
    )

    SQLITE3_BODY = (
        '    name = "sqlite3",\n'
        '    strip_prefix = sqlite_amalgamation,\n'
        '    url = "https://www.sqlite.org/2025/{}.zip".format(sqlite_amalgamation),\n'
    )

    SQLITE3_LICENSE_BODY = (
        '    name = "sqlite3_license",\n'
        '    urls = [url.format(".".join([v.replace("00", "0") for v in sqlite_ver])) for url in (\n'
        '        "https://raw.githubusercontent.com/sqlite/sqlite/version-{}/LICENSE.md",\n'
        '    )],\n'
    )

    def _ns(self):
        return _parse_top_level_namespace(self.PREAMBLE + "http_archive(\n)\n")

    def test_sqlite3_url_resolved(self):
        ns = self._ns()
        urls = _extract_urls(self.SQLITE3_BODY, ns)
        # amalgamation = "sqlite-amalgamation-3450000" (join("3","45","00") + "00")
        self.assertEqual(urls, ["https://www.sqlite.org/2025/sqlite-amalgamation-3450000.zip"])

    def test_sqlite3_license_url_resolved(self):
        ns = self._ns()
        urls = _extract_urls(self.SQLITE3_LICENSE_BODY, ns)
        # ".".join(["3","45","0"]) = "3.45.0"
        self.assertEqual(
            urls,
            ["https://raw.githubusercontent.com/sqlite/sqlite/version-3.45.0/LICENSE.md"],
        )


class TestPinAnsibleCollectionHash(unittest.TestCase):
    OLD_SHA = "a" * 64
    NEW_SHA = "b" * 64

    def _go_file(self, version: str, entries: str) -> str:
        return (
            "package installer\n\n"
            "var datadogCollectionSourceSHA256 = map[string]string{\n"
            f"{entries}"
            "}\n\n"
            "func f() {\n"
            "\tif collectionVersion == \"\" {\n"
            f'\t\tcollectionVersion = "{version}"\n'
            "\t}\n"
            "}\n"
        )

    def _hasher(self):
        calls = []

        def hash_archive(urls):
            calls.append(urls)
            return self.NEW_SHA

        return hash_archive, calls

    def test_pins_bumped_version(self):
        hash_archive, calls = self._hasher()
        text = self._go_file("6.6.0", f'\t"6.5.0": "{self.OLD_SHA}",\n')

        new_text = _pin_ansible_collection_hash(text, hash_archive)

        self.assertEqual(new_text, self._go_file("6.6.0", f'\t"6.6.0": "{self.NEW_SHA}",\n'))
        self.assertEqual(
            calls,
            [
                [
                    "https://github.com/ansible-collections/Datadog/archive/refs/tags/6.6.0.tar.gz",
                    "https://github.com/ansible-collections/Datadog/archive/refs/tags/v6.6.0.tar.gz",
                ]
            ],
        )

    def test_pinned_version_is_left_alone(self):
        hash_archive, calls = self._hasher()
        text = self._go_file("6.5.0", f'\t"6.5.0": "{self.OLD_SHA}",\n')

        self.assertEqual(_pin_ansible_collection_hash(text, hash_archive), text)
        self.assertEqual(calls, [])

    def test_pins_into_empty_map(self):
        hash_archive, _ = self._hasher()
        text = self._go_file("6.6.0", "")

        new_text = _pin_ansible_collection_hash(text, hash_archive)

        self.assertEqual(new_text, self._go_file("6.6.0", f'\t"6.6.0": "{self.NEW_SHA}",\n'))

    def test_accepts_gofmt_aligned_entries(self):
        # gofmt pads shorter keys when a manually pinned override sits next to
        # the Renovate-managed version (e.g. 6.5.0 vs 6.10.0).
        hash_archive, calls = self._hasher()
        entries = f'\t"6.5.0":  "{self.OLD_SHA}",\n\t"6.10.0": "{self.OLD_SHA}",\n'
        text = self._go_file("6.11.0", entries)

        new_text = _pin_ansible_collection_hash(text, hash_archive)

        self.assertEqual(new_text, self._go_file("6.11.0", f'\t"6.11.0": "{self.NEW_SHA}",\n'))
        self.assertEqual(len(calls), 1)

    def test_rejects_missing_version(self):
        hash_archive, _ = self._hasher()
        text = self._go_file("6.5.0", "").replace("collectionVersion = ", "collectionVersion := ")

        with self.assertRaises(Exit):
            _pin_ansible_collection_hash(text, hash_archive)

    def test_rejects_missing_map(self):
        hash_archive, _ = self._hasher()
        text = self._go_file("6.5.0", "").replace("datadogCollectionSourceSHA256", "otherMap")

        with self.assertRaises(Exit):
            _pin_ansible_collection_hash(text, hash_archive)

    def test_rejects_unexpected_map_content(self):
        hash_archive, calls = self._hasher()
        text = self._go_file("6.6.0", f'\t// a comment\n\t"6.5.0": "{self.OLD_SHA}",\n')

        with self.assertRaises(Exit):
            _pin_ansible_collection_hash(text, hash_archive)
        self.assertEqual(calls, [])

    def test_real_test_file_has_the_expected_shape(self):
        # Guards the format the deps-tidy job rewrites. It doesn't require the
        # current version to be pinned, so a Renovate bump doesn't fail here
        # before deps-tidy pins it.
        hash_archive, _ = self._hasher()
        _pin_ansible_collection_hash(ANSIBLE_COLLECTION_TEST_FILE.read_text(), hash_archive)

    def test_s3_key_shape_matches_the_upload_task(self):
        # The e2e host downloads the archive from the E2E artifact bucket at the
        # key the upload-datadog-dd-collection workflow writes to
        # (tasks/renovate.py ANSIBLE_COLLECTION_S3_KEY_TEMPLATE): both must
        # agree on its shape.
        text = ANSIBLE_COLLECTION_TEST_FILE.read_text()
        fmt = re.search(r'return fmt\.Sprintf\("fleet/ansible-collections-Datadog-%s\.tar\.gz", version\)', text)
        self.assertIsNotNone(
            fmt, "expected datadogCollectionSourceKey to build fleet/ansible-collections-Datadog-<version>.tar.gz"
        )

    def test_github_fallback_urls_match_the_refresh_task(self):
        # The checksum-pinned GitHub fallback must try the same URLs, in the
        # same order, as the refresh task that pins the archive sha256.
        text = ANSIBLE_COLLECTION_TEST_FILE.read_text()
        tags = re.findall(r"^for tag in (.+); do$", text, re.MULTILINE)
        urls = re.findall(r'^\turl="([^"]+)"$', text, re.MULTILINE)
        self.assertEqual(len(tags), 1, "expected 1 `for tag in ...; do` line in the Go fallback script")
        self.assertEqual(len(urls), 1, 'expected 1 `url="..."` line in the Go fallback script')

        version = "1.2.3"
        go_urls = [urls[0].replace("$tag", tag.replace("%[2]s", version)) for tag in tags[0].split()]
        self.assertEqual(go_urls, [url.format(version=version) for url in ANSIBLE_COLLECTION_ARCHIVE_URLS])


class TestPinnedAnsibleCollection(unittest.TestCase):
    SHA = "c" * 64

    def _go_file(self, version: str, entries: str) -> str:
        return (
            "package installer\n\n"
            "var datadogCollectionSourceSHA256 = map[string]string{\n"
            f"{entries}"
            "}\n\n"
            "func f() {\n"
            "\tif collectionVersion == \"\" {\n"
            f'\t\tcollectionVersion = "{version}"\n'
            "\t}\n"
            "}\n"
        )

    def test_returns_version_and_sha(self):
        text = self._go_file("6.6.0", f'\t"6.6.0": "{self.SHA}",\n')
        self.assertEqual(_pinned_ansible_collection(text), ("6.6.0", self.SHA))

    def test_rejects_unpinned_version(self):
        text = self._go_file("6.6.0", f'\t"6.5.0": "{self.SHA}",\n')
        with self.assertRaises(Exit):
            _pinned_ansible_collection(text)

    def test_s3_key_is_versioned_under_fleet_prefix(self):
        self.assertEqual(
            ansible_collection_s3_key("6.6.0"),
            "fleet/ansible-collections-Datadog-6.6.0.tar.gz",
        )


class TestAwsS3ObjectExists(unittest.TestCase):
    def _run(self, **kwargs):
        with mock.patch("tasks.renovate.subprocess.run", **kwargs):
            return _aws_s3_object_exists("bucket", "fleet/key.tar.gz")

    def test_existing_object(self):
        result = mock.Mock(returncode=0, stdout="{}", stderr="")
        self.assertTrue(self._run(return_value=result))

    def test_missing_object_404(self):
        result = mock.Mock(
            returncode=254, stdout="", stderr="An error occurred (404) when calling the HeadObject operation: Not Found"
        )
        self.assertFalse(self._run(return_value=result))

    def test_missing_object_403_without_list_bucket(self):
        # HeadObject on a missing key returns 403 when the caller lacks
        # s3:ListBucket (the collection writer role only has Get/PutObject).
        result = mock.Mock(
            returncode=254, stdout="", stderr="An error occurred (403) when calling the HeadObject operation: Forbidden"
        )
        self.assertFalse(self._run(return_value=result))

    def test_access_denied_is_treated_as_absent(self):
        result = mock.Mock(
            returncode=254, stdout="", stderr="An error occurred (AccessDenied) when calling the HeadObject operation"
        )
        self.assertFalse(self._run(return_value=result))

    def test_other_error_aborts(self):
        result = mock.Mock(returncode=254, stdout="", stderr="An error occurred (500) InternalError")
        with self.assertRaises(Exit):
            self._run(return_value=result)


if __name__ == "__main__":
    unittest.main()
