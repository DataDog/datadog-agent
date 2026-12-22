import os
import sys
import unittest
from unittest.mock import MagicMock, patch

from invoke.exceptions import Exit

from tasks.flavor import FipsBackend
from tasks.libs.common.go import (
    _with_fips_godebug_default,
    _with_msgo_embedded_lib_rpath,
    _with_pdb_extldflag,
    go_build,
)
from tasks.libs.common.utils import join_command


class TestGoBuild(unittest.TestCase):
    def setUp(self) -> None:
        super().setUp()
        self.ctx_mock = MagicMock()
        self.bazel_mock = self.enterContext(patch("tasks.libs.common.go.bazel", return_value=""))
        self.which_mock = self.enterContext(
            patch("tasks.libs.common.go.shutil.which", return_value="/usr/bin/bazelisk")
        )

    def test_default(self):
        go_build(self.ctx_mock, "main.go")

        self.bazel_mock.assert_called_once_with(
            "run",
            "@rules_go//go",
            "--",
            "-C",
            os.getcwd(),
            "build",
            "-trimpath",
            "main.go",
            capture_stderr=False,
            env={},
            fips_backend=FipsBackend.none,
        )

    def test_with_gcflags(self):
        go_build(self.ctx_mock, "main.go", gcflags="-gcflags=all=-N -l")

        self.bazel_mock.assert_called_once_with(
            "run",
            "@rules_go//go",
            "--",
            "-C",
            os.getcwd(),
            "build",
            "-gcflags=-gcflags=all=-N -l",
            "-trimpath",
            "main.go",
            capture_stderr=False,
            env={},
            fips_backend=FipsBackend.none,
        )

    def test_boringcrypto(self):
        go_build(self.ctx_mock, "main.go", env={"CGO_ENABLED": "1"}, fips_backend=FipsBackend.boringcrypto)

        self.bazel_mock.assert_called_once_with(
            "run",
            "@rules_go//go",
            "--",
            "-C",
            os.getcwd(),
            "build",
            "-trimpath",
            "main.go",
            capture_stderr=False,
            env={"CGO_ENABLED": "1", "GOEXPERIMENT": "boringcrypto"},
            fips_backend=FipsBackend.boringcrypto,
        )

    def test_fips140(self):
        go_build(self.ctx_mock, "main.go", env={"CGO_ENABLED": "0"}, fips_backend=FipsBackend.fips140)

        self.bazel_mock.assert_called_once_with(
            "run",
            "@rules_go//go",
            "--",
            "-C",
            os.getcwd(),
            "build",
            "-trimpath",
            "main.go",
            capture_stderr=False,
            env={"CGO_ENABLED": "0", "GOFIPS140": "certified"},
            fips_backend=FipsBackend.fips140,
        )

    @patch.dict("os.environ", {"GOOS": "linux"})
    def test_msgo_linux(self):
        go_build(
            self.ctx_mock,
            "main.go",
            env={"CGO_ENABLED": "0"},
            fips_backend=FipsBackend.msgo,
            install_path="/opt/datadog-agent",
        )

        self.bazel_mock.assert_called_once_with(
            "run",
            "@rules_go//go",
            "--",
            "-C",
            os.getcwd(),
            "build",
            "-ldflags=-r /opt/datadog-agent/embedded/lib -X runtime.godebugDefault=ms_tlsx25519=0",
            "-trimpath",
            "main.go",
            capture_stderr=False,
            env={"CGO_ENABLED": "0"},
            fips_backend=FipsBackend.msgo,
        )

    @patch.dict("os.environ", {"GOOS": "linux"})
    def test_msgo_linux_requires_install_path(self):
        with self.assertRaises(Exit):
            go_build(self.ctx_mock, "main.go", fips_backend=FipsBackend.msgo)
        self.bazel_mock.assert_not_called()

    @patch.dict("os.environ", {"GOOS": "windows"})
    def test_msgo_windows(self):
        go_build(self.ctx_mock, "main.go", env={"CGO_ENABLED": "1"}, fips_backend=FipsBackend.msgo)

        self.bazel_mock.assert_called_once_with(
            "run",
            "@rules_go//go",
            "--",
            "-C",
            os.getcwd(),
            "build",
            "-ldflags=-X runtime.godebugDefault=tlsmlkem=0",
            "-trimpath",
            "main.go",
            capture_stderr=False,
            env={"CGO_ENABLED": "1"},
            fips_backend=FipsBackend.msgo,
        )

    def test_without_bazel(self):
        self.which_mock.return_value = None

        go_build(self.ctx_mock, "main.go", gcflags="-gcflags=all=-N -l")

        self.bazel_mock.assert_not_called()
        self.ctx_mock.run.assert_called_once_with(
            join_command(["go", "build", "-gcflags=-gcflags=all=-N -l", "-trimpath", "main.go"]), env={}
        )

    @unittest.skipIf(sys.platform == "win32", "os.chown not available on Windows")
    @patch("os.path.exists")
    @patch("os.chown")
    @patch.dict("os.environ", {"HOST_UID": "1000", "HOST_GID": "1001"})
    def test_owner_correction(self, mock_chown, mock_exists):
        mock_exists.return_value = True

        go_build(self.ctx_mock, "main.go", bin_path="/tmp/test_binary")

        mock_exists.assert_called_once_with("/tmp/test_binary")
        mock_chown.assert_called_once_with("/tmp/test_binary", 1000, 1001)

    @unittest.skipIf(sys.platform == "win32", "os.chown not available on Windows")
    @patch("os.path.exists")
    @patch("os.chown")
    def test_default_no_owner_correction(self, mock_chown, mock_exists):
        mock_exists.return_value = True

        go_build(self.ctx_mock, "main.go", bin_path="/tmp/test_binary")

        mock_exists.assert_called_once_with("/tmp/test_binary")
        mock_chown.assert_not_called()

    @unittest.skipIf(sys.platform == "win32", "os.chown not available on Windows")
    @patch("os.path.exists")
    @patch("os.chown")
    def test_no_owner_correction_binary_not_exists(self, mock_chown, mock_exists):
        mock_exists.return_value = False

        go_build(self.ctx_mock, "main.go", bin_path="/tmp/test_binary")

        mock_exists.assert_called_once_with("/tmp/test_binary")
        mock_chown.assert_not_called()

    @unittest.skipIf(sys.platform == "win32", "os.chown not available on Windows")
    @patch("os.path.exists")
    @patch("os.chown")
    def test_no_owner_correction_no_bin_path(self, mock_chown, mock_exists):
        go_build(self.ctx_mock, "main.go")

        mock_exists.assert_not_called()
        mock_chown.assert_not_called()

    @unittest.skipIf(sys.platform == "win32", "os.chown not available on Windows")
    @patch("os.path.exists")
    @patch("os.chown")
    def test_no_owner_correction_build_failure(self, mock_chown, mock_exists):
        self.bazel_mock.side_effect = SystemExit(1)
        mock_exists.return_value = True

        with self.assertRaises(SystemExit):
            go_build(self.ctx_mock, "main.go", bin_path="/tmp/test_binary")

        mock_exists.assert_not_called()
        mock_chown.assert_not_called()


class TestWithPDBExtldflag(unittest.TestCase):
    """
    The helper splices `-Wl,--pdb=...` into the existing
    `'-extldflags=...'` group emitted by ``get_build_flags`` — Go's linker
    honors only the last `-extldflags=`, so a clean append would silently
    drop other flags in that group.
    """

    def test_no_existing_ldflags(self):
        out = _with_pdb_extldflag("", "bin/agent/agent.exe")
        self.assertTrue(out.startswith("'-extldflags="))
        self.assertIn(os.path.abspath("bin/agent/agent.exe.pdb"), out)
        self.assertEqual(out.count("-extldflags="), 1)

    def test_existing_ldflags_no_extldflags(self):
        out = _with_pdb_extldflag("-X main.foo=bar", "bin/agent/agent.exe")
        self.assertIn("-X main.foo=bar", out)
        self.assertEqual(out.count("-extldflags="), 1)
        self.assertIn("-Wl,--pdb=", out)

    def test_splices_into_single_quoted_extldflags(self):
        ld = "-X main.foo=bar '-extldflags=-Wl,--version-script=foo.map -Wl,-z,lazy ' "
        out = _with_pdb_extldflag(ld, "bin/agent/agent.exe")
        # Must still have exactly one -extldflags= (Go honors the last).
        self.assertEqual(out.count("-extldflags="), 1)
        # Prior flags preserved inside the group.
        self.assertIn("-Wl,--version-script=foo.map", out)
        self.assertIn("-Wl,-z,lazy", out)
        # Our flag inserted before the closing quote.
        self.assertIn("-Wl,--pdb=", out)
        # Closing quote still present after the splice.
        self.assertIn("' ", out[out.index("-extldflags=") :])

    def test_uses_absolute_path(self):
        # Linker writes the PDB during link, before `go build` copies the
        # .exe to its final location — an absolute path means we don't
        # depend on the linker's CWD.
        out = _with_pdb_extldflag("", "bin/agent/agent.exe")
        self.assertIn(os.path.abspath("bin/agent/agent.exe.pdb"), out)


class TestWithFipsGodebugDefault(unittest.TestCase):
    def test_no_existing_ldflags(self):
        self.assertEqual(_with_fips_godebug_default("", "linux"), "-X runtime.godebugDefault=ms_tlsx25519=0")

    def test_appended_last(self):
        self.assertEqual(
            _with_fips_godebug_default("-X main.foo=bar -r /lib", "linux"),
            "-X main.foo=bar -r /lib -X runtime.godebugDefault=ms_tlsx25519=0",
        )

    def test_windows_keeps_mlkem_disabled(self):
        self.assertEqual(_with_fips_godebug_default("", "windows"), "-X runtime.godebugDefault=tlsmlkem=0")


class TestWithMsgoEmbeddedLibRpath(unittest.TestCase):
    """Go's linker honors only the last `-r`, so the helper merges them into one."""

    def test_no_existing_ldflags(self):
        self.assertEqual(_with_msgo_embedded_lib_rpath("", "/opt/datadog-agent"), "-r /opt/datadog-agent/embedded/lib")

    def test_oci_install_dir(self):
        out = _with_msgo_embedded_lib_rpath("-X main.foo=bar", "/opt/datadog-packages/datadog-agent/7.99.0-1")
        self.assertEqual(
            out,
            "-X main.foo=bar -r /opt/datadog-packages/datadog-agent/7.99.0-1/embedded/lib"
            ":/opt/datadog-packages/datadog-agent/stable/embedded/lib",
        )

    def test_merges_existing_rpath(self):
        ld = "-X main.foo=bar -r /opt/datadog-agent/embedded/lib:/rtloader/lib '-extldflags=-Wl,-z,lazy ' "
        out = _with_msgo_embedded_lib_rpath(ld, "/opt/datadog-agent")
        self.assertEqual(out.count("-r "), 1)
        self.assertTrue(out.endswith(" -r /opt/datadog-agent/embedded/lib:/rtloader/lib"))
        self.assertIn("'-extldflags=-Wl,-z,lazy '", out)
