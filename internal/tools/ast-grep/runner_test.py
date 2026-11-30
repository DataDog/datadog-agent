"""Integration tests for the aspect-facing ast-grep runner."""

from __future__ import annotations

import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

RUNNER = Path(__file__).with_name("runner.py")


class RunnerTests(unittest.TestCase):
    def _run(
        self,
        source_path: str,
        contents: str,
        *,
        ceilings: tuple[str, ...] = (),
        symlink: bool = False,
    ) -> tuple[int, str, str, bool]:
        with tempfile.TemporaryDirectory(prefix="ast-grep-runner-test-") as temp_name:
            workspace = Path(temp_name)
            target = workspace / source_path
            target.parent.mkdir(parents=True, exist_ok=True)
            if symlink:
                backing = workspace / "backing.go"
                backing.write_text(contents, encoding="utf-8")
                target.symlink_to(os.path.relpath(backing, target.parent))
            else:
                target.write_text(contents, encoding="utf-8")

            stamp = workspace / "runner.stamp"
            command = [
                sys.executable,
                str(RUNNER),
                "--ast-grep",
                str(AST_GREP),
                "--config",
                str(CONFIG),
            ]
            for rule in RULES:
                command.extend(("--rule", str(rule)))
            command.extend(("--stamp", str(stamp)))
            for ceiling in ceilings:
                command.extend(("--ceiling", ceiling))
            command.append(source_path)
            proc = subprocess.run(command, cwd=workspace, text=True, capture_output=True, check=False)
            return proc.returncode, proc.stdout, proc.stderr, stamp.is_file()

    def test_clean_source_passes(self) -> None:
        result = self._run("pkg/clean_test.go", "package p\nfunc TestClean() {}\n")
        self.assertEqual(result[0], 0, result[1] + result[2])
        self.assertTrue(result[3])

    def test_synctest_virtual_sleep_passes(self) -> None:
        source = '''package p
import (
    "testing"
    "testing/synctest"
    "time"
)
func TestVirtual(t *testing.T) {
    synctest.Test(t, func(t *testing.T) {
        time.Sleep(time.Second)
    })
}
'''
        result = self._run("pkg/virtual_test.go", source)
        self.assertEqual(result[0], 0, result[1] + result[2])
        self.assertTrue(result[3])

    def test_exact_count_matches_ceiling(self) -> None:
        source = 'package p\nimport "time"\nfunc TestOne() {\n    time.Sleep(time.Second)\n}\n'
        result = self._run("pkg/exact_test.go", source, ceilings=("pkg/exact_test.go=1",))
        self.assertEqual(result[0], 0, result[1] + result[2])
        self.assertTrue(result[3])

    def test_new_finding_fails_without_ceiling(self) -> None:
        source = 'package p\nimport "time"\nfunc TestNew() {\n    time.Sleep(time.Second)\n}\n'
        result = self._run("pkg/new_test.go", source)
        self.assertEqual(result[0], 1, result[1] + result[2])
        self.assertFalse(result[3])
        self.assertIn("actual 1, ceiling 0", result[2])
        self.assertIn("pkg/new_test.go:4:", result[2])

    def test_exceeding_ceiling_fails_with_actual_and_ceiling(self) -> None:
        source = '''package p
import "time"
func TestTwo() {
    time.Sleep(time.Second)
    time.Sleep(time.Second)
}
'''
        result = self._run("pkg/exceeds_test.go", source, ceilings=("pkg/exceeds_test.go=1",))
        self.assertEqual(result[0], 1, result[1] + result[2])
        self.assertFalse(result[3])
        self.assertIn("actual 2, ceiling 1", result[2])
        self.assertIn("pkg/exceeds_test.go:", result[2])

    def test_below_ceiling_instructs_allowlist_update(self) -> None:
        source = 'package p\nimport "time"\nfunc TestOne() {\n    time.Sleep(time.Second)\n}\n'
        result = self._run("pkg/below_test.go", source, ceilings=("pkg/below_test.go=2",))
        self.assertEqual(result[0], 1, result[1] + result[2])
        self.assertFalse(result[3])
        self.assertIn("actual 1, ceiling 2", result[2])
        self.assertIn(
            "lower or remove the entry in internal/tools/ast-grep/allowlists/no_test_time_sleep.bzl", result[2]
        )

    def test_explicit_symlink_source_is_scanned_with_original_path(self) -> None:
        source = 'package p\nimport "time"\nfunc TestLinked() {\n    time.Sleep(time.Second)\n}\n'
        result = self._run(
            "pkg/linked_test.go",
            source,
            ceilings=("pkg/linked_test.go=1",),
            symlink=True,
        )
        self.assertEqual(result[0], 0, result[1] + result[2])
        self.assertTrue(result[3])


if __name__ == "__main__":
    # Preserve the runfile symlinks to exercise rule staging in the runner.
    AST_GREP, CONFIG, *RULES = (Path(arg).absolute() for arg in sys.argv[1:])
    del sys.argv[1:]
    unittest.main()
