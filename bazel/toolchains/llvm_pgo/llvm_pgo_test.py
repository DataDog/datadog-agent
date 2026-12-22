"""Run the PGO-optimized Windows EXE+DLL smoke binary and assert exit status 0."""

import os
import subprocess
import unittest

from python.runfiles import Runfiles


class LlvmPgoTest(unittest.TestCase):
    def test_pgo_driver_runs(self):
        runfiles = Runfiles.Create()
        driver = runfiles.Rlocation(os.environ["DRIVER_PGO"])
        self.assertTrue(driver and os.path.isfile(driver), f"missing driver: {driver!r}")
        result = subprocess.run([driver], capture_output=True, text=True, check=False)
        self.assertEqual(result.returncode, 0, f"stdout={result.stdout!r} stderr={result.stderr!r}")


if __name__ == "__main__":
    unittest.main()
