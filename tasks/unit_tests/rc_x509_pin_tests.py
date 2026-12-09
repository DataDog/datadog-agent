import re
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]


class TestRcX509Pin(unittest.TestCase):
    def test_go_module_crates_and_source_archive_pin_the_same_release(self):
        # Go builds use the libdd-rc Go module from go.mod, Bazel builds the FFI
        # crate from a source archive, and the Rust crates come from crates.io.
        # All three must come from one libdd-rc release.
        go_mod = (REPO_ROOT / "go.mod").read_text()
        module = (REPO_ROOT / "deps/libdd_rc/libdd_rc.MODULE.bazel").read_text()
        overlay = (REPO_ROOT / "deps/libdd_rc/libdd_rc.BUILD.bazel").read_text()
        cargo = (REPO_ROOT / "deps/libdd_rc/Cargo.toml").read_text()

        commit = re.search(r'^LIBDD_RC_COMMIT = "([0-9a-f]{40})"$', module, re.MULTILINE)
        self.assertIsNotNone(commit, "LIBDD_RC_COMMIT not found in libdd_rc.MODULE.bazel")
        commit = commit.group(1)

        # The source archive and the embedded commit hash are built from the
        # constant, so no other copy of a commit can drift in the module file.
        for pattern, what in (
            (r'strip_prefix = "libdd-rc-" \+ LIBDD_RC_COMMIT,', "strip_prefix"),
            (r'libdd-rc/archive/" \+ LIBDD_RC_COMMIT \+ "\.tar\.gz"', "archive URL"),
            (r'"BUILD_GIT_COMMIT_HASH": LIBDD_RC_COMMIT', "BUILD_GIT_COMMIT_HASH"),
        ):
            self.assertRegex(module, pattern, f"the {what} doesn't use LIBDD_RC_COMMIT")
        self.assertEqual(
            # Whole 40-character tokens only, so the archive's sha256 doesn't match.
            re.findall(r"\b[0-9a-f]{40}\b", module),
            [commit],
            "libdd_rc.MODULE.bazel names a commit other than through LIBDD_RC_COMMIT",
        )

        # The overlay can't read the constant, so its package metadata repeats it.
        self.assertEqual(
            re.findall(r'package = "libdd-rc",\s*version = "([0-9a-f]{40})"', overlay),
            [commit],
            "the libdd-rc package metadata in libdd_rc.BUILD.bazel doesn't match LIBDD_RC_COMMIT",
        )

        # The crates come from crates.io, pinned to the versions released from the
        # same commit, which the comment above them records.
        self.assertNotRegex(cargo, r"libdd-rc\"?, rev", "Cargo.toml git-pins a libdd-rc crate")
        self.assertRegex(
            cargo,
            rf"\(v0\.2\.0-\d{{4}}-\d{{2}}-\d{{2}}\.{commit[:7]}\)",
            "Cargo.toml doesn't record the libdd-rc release it was pinned for",
        )
        for crate in ("rc-x509-client", "rc-x509-proto"):
            self.assertRegex(
                cargo,
                re.compile(rf'^{crate} = (\{{ version = )?"=\d+\.\d+\.\d+"', re.MULTILINE),
                f"{crate} isn't pinned to an exact crates.io version",
            )

        # go.mod pins a release version, which names no commit, so the module file
        # records the Go module tag that was cut on the same commit.
        go_version = re.search(r"github\.com/DataDog/libdd-rc/ffi-hosts/go (\S+)", go_mod)
        self.assertIsNotNone(go_version, "libdd-rc Go module not found in go.mod")
        tag = re.search(r"tagged\s*#\s*ffi-hosts/go/(v\S+) on the same commit", module)
        self.assertIsNotNone(tag, "libdd_rc.MODULE.bazel does not record the ffi-hosts/go tag for its pinned commit")
        self.assertEqual(
            go_version.group(1),
            tag.group(1),
            f"go.mod pins libdd-rc {go_version.group(1)}, but the Bazel source archive is the {tag.group(1)} commit",
        )
        release = re.search(r"libdd-rc release v0\.2\.0-\d{4}-\d{2}-\d{2}\.([0-9a-f]{7})", module)
        self.assertIsNotNone(release, "libdd_rc.MODULE.bazel does not record the libdd-rc release")
        self.assertEqual(release.group(1), commit[:7], "the recorded libdd-rc release isn't LIBDD_RC_COMMIT")
