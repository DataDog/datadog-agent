import os
import pathlib
import subprocess
import tempfile
import unittest

from python.runfiles import Runfiles

_NON_FIPS_OPENSSL_CONF = """\
openssl_conf = openssl_init

[openssl_init]
providers = provider_sect

[provider_sect]
default = default_sect

[default_sect]
activate = 1
"""


class RequireFipsPanicTest(unittest.TestCase):
    def test_panics_when_fips_provider_unavailable(self):
        r = Runfiles.CreateOrRaise()
        fips_bin = r.Rlocation(os.environ["FIPS_BIN"])
        libcrypto = pathlib.Path(r.Rlocation(os.environ["LIBCRYPTO"]))
        self.assertIsNotNone(fips_bin)
        self.assertTrue(libcrypto.is_file(), f"missing libcrypto: {libcrypto}")

        with tempfile.TemporaryDirectory() as tmp:
            openssl_conf = pathlib.Path(tmp) / "openssl.cnf"
            openssl_conf.write_text(_NON_FIPS_OPENSSL_CONF, encoding="utf-8")

            env = {
                "GO_OPENSSL_VERSION_OVERRIDE": "3",
                "LD_LIBRARY_PATH": str(libcrypto.parent),
                "LD_PRELOAD": str(libcrypto),
                "OPENSSL_CONF": str(openssl_conf),
                "OPENSSL_MODULES": str(pathlib.Path(tmp) / "no-modules"),
            }
            res = subprocess.run([fips_bin], capture_output=True, text=True, env=env, check=False)

        self.assertNotEqual(res.returncode, 0, f"expected non-zero exit, got 0 (stderr={res.stderr!r})")
        self.assertIn(
            "FIPS mode requested (requirefips tag set) but not available",
            res.stderr,
        )


if __name__ == "__main__":
    unittest.main()
