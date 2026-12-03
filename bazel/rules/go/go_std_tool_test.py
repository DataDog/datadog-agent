# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.

"""Integration tests for the go_std_tool rule and //internal/tools:test2json."""

import json
import os
import struct
import subprocess
import unittest
from pathlib import Path

from python.runfiles import runfiles

_ELF_MAGIC = b"\x7fELF"
_ELFCLASS64 = 2
_ELFDATA2LSB = 1
_EM_X86_64 = 62
_EM_AARCH64 = 183

_MZ_MAGIC = b"MZ"
_PE_MAGIC = b"PE\x00\x00"
_IMAGE_FILE_MACHINE_AMD64 = 0x8664


def _resolve_env_rlocation(env_var: str) -> Path:
    rlocation = os.environ.get(env_var)
    if not rlocation:
        raise AssertionError(f"missing required environment variable {env_var}")
    r = runfiles.Create()
    if r is None:
        raise AssertionError("failed to initialize Bazel runfiles")
    resolved = r.Rlocation(rlocation)
    if not resolved or not os.path.exists(resolved):
        raise AssertionError(f"runfile not found for {env_var}={rlocation!r} (resolved={resolved!r})")
    return Path(resolved)


class GoStdToolTest(unittest.TestCase):
    def _assert_elf_arch(self, path: Path, expected_machine: int) -> None:
        header = path.read_bytes()[:20]
        self.assertGreaterEqual(len(header), 20, f"{path} is too short to be an ELF binary")
        self.assertEqual(header[:4], _ELF_MAGIC, f"{path} does not have ELF magic")
        self.assertEqual(header[4], _ELFCLASS64, f"{path} is not 64-bit ELF")
        self.assertEqual(header[5], _ELFDATA2LSB, f"{path} is not little-endian ELF")
        (machine,) = struct.unpack_from("<H", header, 18)
        self.assertEqual(machine, expected_machine, f"unexpected ELF e_machine for {path}")

    def test_native_test2json_parses_transcript(self) -> None:
        binary = _resolve_env_rlocation("NATIVE_TEST2JSON")
        transcript = (
            "=== RUN   TestAlpha\n"
            "--- PASS: TestAlpha (0.01s)\n"
            "=== RUN   TestBeta\n"
            "--- FAIL: TestBeta (0.02s)\n"
            "FAIL\n"
        )
        proc = subprocess.run(
            [str(binary)],
            input=transcript.encode("utf-8"),
            capture_output=True,
            check=False,
        )
        stderr = proc.stderr.decode("utf-8", errors="replace")
        stdout = proc.stdout.decode("utf-8")
        self.assertEqual(proc.returncode, 0, f"test2json failed: stderr={stderr!r}")
        self.assertEqual(stderr, "")

        events = [json.loads(line) for line in stdout.splitlines() if line.strip()]
        action_pairs = [(e.get("Action"), e.get("Test")) for e in events if e.get("Action") != "output"]
        self.assertEqual(
            action_pairs,
            [
                ("start", None),
                ("run", "TestAlpha"),
                ("pass", "TestAlpha"),
                ("run", "TestBeta"),
                ("fail", "TestBeta"),
                ("fail", None),
            ],
        )
        outputs = "".join(e["Output"] for e in events if e.get("Action") == "output")
        self.assertEqual(outputs, transcript)

    def test_cross_compiled_linux_amd64_artifact(self) -> None:
        self._assert_elf_arch(_resolve_env_rlocation("LINUX_AMD64_TEST2JSON"), _EM_X86_64)

    def test_cross_compiled_linux_arm64_artifact(self) -> None:
        self._assert_elf_arch(_resolve_env_rlocation("LINUX_ARM64_TEST2JSON"), _EM_AARCH64)

    def test_cross_compiled_windows_amd64_artifact(self) -> None:
        path = _resolve_env_rlocation("WINDOWS_AMD64_TEST2JSON")
        data = path.read_bytes()
        self.assertGreaterEqual(len(data), 0x40, f"{path} is too short to be a PE binary")
        self.assertEqual(data[:2], _MZ_MAGIC, f"{path} does not have MZ DOS header")
        (pe_offset,) = struct.unpack_from("<I", data, 0x3C)
        self.assertGreaterEqual(len(data), pe_offset + 6, f"{path} is truncated before PE header")
        self.assertEqual(data[pe_offset : pe_offset + 4], _PE_MAGIC, f"{path} does not have PE signature")
        (machine,) = struct.unpack_from("<H", data, pe_offset + 4)
        self.assertEqual(machine, _IMAGE_FILE_MACHINE_AMD64, f"unexpected PE machine for {path}")


if __name__ == "__main__":
    unittest.main()
