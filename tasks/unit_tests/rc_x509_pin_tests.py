import re
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]


class TestRcX509Pin(unittest.TestCase):
    def test_ffi_crate_and_go_module_versions_agree(self):
        # Bazel links the Go client against the rc-x509-ffi crate from crates.io,
        # whose C ABI must match the libdd-rc Go module in go.mod, which ships the
        # header.
        go_mod = (REPO_ROOT / "go.mod").read_text()
        cargo = (REPO_ROOT / "Cargo.toml").read_text()
        module = (REPO_ROOT / "deps/libdd_rc/libdd_rc.MODULE.bazel").read_text()

        crate = re.search(r'^rc-x509-ffi = \{ version = "=(\d+\.\d+\.\d+)"', cargo, re.MULTILINE)
        self.assertIsNotNone(crate, "rc-x509-ffi isn't pinned to an exact crates.io version in Cargo.toml")
        version = crate.group(1)

        # go.mod pins a Go module version, which the module file records next
        # to the crate version whose ABI it matches.
        go_version = re.search(r"github\.com/DataDog/libdd-rc/ffi-hosts/go (\S+)", go_mod)
        self.assertIsNotNone(go_version, "libdd-rc Go module not found in go.mod")
        pairing = re.search(
            r"rc-x509-ffi (\d+\.\d+\.\d+)\s*#\s*implements the C ABI of the libdd-rc Go module\s*#?\s*ffi-hosts/go/(v\S+)",
            module,
        )
        self.assertIsNotNone(pairing, "libdd_rc.MODULE.bazel doesn't record which Go module the crate matches")
        self.assertEqual(pairing.group(1), version, "libdd_rc.MODULE.bazel records another rc-x509-ffi version")
        self.assertEqual(
            pairing.group(2),
            go_version.group(1),
            f"go.mod pins libdd-rc {go_version.group(1)}, but rc-x509-ffi {version} matches {pairing.group(2)}",
        )
