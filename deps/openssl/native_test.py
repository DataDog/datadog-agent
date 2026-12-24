"""Check the staged OpenSSL prefix without relying on the system installation."""

import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

from python.runfiles import runfiles


class OpenSSLTest(unittest.TestCase):
    def test_installation(self):
        prefix = Path(runfiles.Create().Rlocation(os.environ["PREFIX"]))
        windows = sys.platform == "win32"
        cli = prefix / "bin" / ("openssl.exe" if windows else "openssl")
        for header in ("ssl.h", "configuration.h", "opensslv.h"):
            self.assertTrue((prefix / "include" / "openssl" / header).is_file(), header)
        suffix = ".lib" if windows else ".dylib" if sys.platform == "darwin" else ".so"
        for lib in ("libssl", "libcrypto"):
            self.assertTrue((prefix / "lib" / (lib + suffix)).is_file(), lib)

        version = subprocess.check_output([cli, "version"], text=True)
        self.assertIn(f"Library: OpenSSL {os.environ['VERSION']} ", version)
        version_all = subprocess.check_output([cli, "version", "-a"], text=True)
        self.assertIn(os.environ["EXPECTED_COMPILER"], version_all.splitlines())
        # Loading the provider catches unresolved symbols that a DSO link can miss.
        modules = prefix / "lib" / "ossl-modules"
        output = subprocess.check_output(
            [cli, "list", "-provider-path", modules, "-provider", "legacy", "-providers"], text=True
        )
        self.assertIn("legacy", output)

        engines = [p.name for p in (prefix / "lib" / "engines-3").iterdir()]
        self.assertTrue(engines)
        for forbidden in ("ossltest", "dasync"):
            self.assertFalse(any(name.startswith(forbidden) for name in engines), engines)

        for header in (prefix / "include" / "openssl").glob("*.h"):
            text = header.read_text(errors="replace")
            self.assertNotIn("execroot", text, header.name)
            self.assertNotIn("sandbox", text, header.name)

        if not windows:
            self.assertTrue((prefix / "ssl" / "openssl.cnf").is_file(), "ssl/openssl.cnf")
            env = {k: v for k, v in os.environ.items() if k != "OPENSSL_CONF"}
            with tempfile.TemporaryDirectory() as tmpdir:
                subprocess.check_call(
                    [
                        cli,
                        "req",
                        "-new",
                        "-newkey",
                        "ec",
                        "-pkeyopt",
                        "ec_paramgen_curve:P-256",
                        "-nodes",
                        "-subj",
                        "/CN=test",
                        "-keyout",
                        str(Path(tmpdir) / "key.pem"),
                        "-out",
                        str(Path(tmpdir) / "req.pem"),
                    ],
                    env=env,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )


if __name__ == "__main__":
    unittest.main()
