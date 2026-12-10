"""Unit tests for Windows path helpers in emit_openssl_c.py."""

import importlib.machinery
import importlib.util
import os
import sys
import types
import unittest
from unittest import mock

from deps.cryptography import emit_openssl_c


class TestWin32ExtendedPaths(unittest.TestCase):
    def test_drive_letter_roundtrip(self) -> None:
        self.assertEqual(
            emit_openssl_c._to_win32_extended_path(r"C:\bob\external\_cffi_backend.pyd"),
            r"\\?\C:\bob\external\_cffi_backend.pyd",
        )
        self.assertEqual(
            emit_openssl_c._to_win32_extended_path("C:/bob/external/_cffi_backend.pyd"),
            r"\\?\C:\bob\external\_cffi_backend.pyd",
        )
        self.assertEqual(
            emit_openssl_c._to_win32_extended_path(r"\\?\C:\bob\external\_cffi_backend.pyd"),
            r"\\?\C:\bob\external\_cffi_backend.pyd",
        )
        self.assertEqual(
            emit_openssl_c._from_win32_extended_path(r"\\?\C:\bob\external\_cffi_backend.pyd"),
            r"C:\bob\external\_cffi_backend.pyd",
        )
        self.assertEqual(
            emit_openssl_c._from_win32_extended_path(r"C:\bob\external\_cffi_backend.pyd"),
            r"C:\bob\external\_cffi_backend.pyd",
        )

    def test_unc_path_roundtrip(self) -> None:
        self.assertEqual(
            emit_openssl_c._to_win32_extended_path(r"\\server\share\bob\_cffi_backend.pyd"),
            r"\\?\UNC\server\share\bob\_cffi_backend.pyd",
        )
        self.assertEqual(
            emit_openssl_c._to_win32_extended_path("//server/share/bob/_cffi_backend.pyd"),
            r"\\?\UNC\server\share\bob\_cffi_backend.pyd",
        )
        self.assertEqual(
            emit_openssl_c._to_win32_extended_path(r"\\?\UNC\server\share\bob\_cffi_backend.pyd"),
            r"\\?\UNC\server\share\bob\_cffi_backend.pyd",
        )
        self.assertEqual(
            emit_openssl_c._from_win32_extended_path(r"\\?\UNC\server\share\bob\_cffi_backend.pyd"),
            r"\\server\share\bob\_cffi_backend.pyd",
        )
        self.assertEqual(
            emit_openssl_c._from_win32_extended_path(r"\\?\unc\server\share\bob\_cffi_backend.pyd"),
            r"\\server\share\bob\_cffi_backend.pyd",
        )

    def test_device_path_preserved(self) -> None:
        self.assertEqual(
            emit_openssl_c._to_win32_extended_path(r"\\.\pipe\demo"),
            r"\\.\pipe\demo",
        )
        self.assertEqual(
            emit_openssl_c._from_win32_extended_path(r"\\.\pipe\demo"),
            r"\\.\pipe\demo",
        )

    def test_preload_loads_resolved_short_path(self) -> None:
        long_origin = r"C:\bob\execroot\_main\\" + ("a" * 240) + r"\_cffi_backend.pyd"
        short_resolved = r"\\?\C:\bob\external\_cffi_backend.pyd"
        expected_load_path = r"C:\bob\external\_cffi_backend.pyd"

        fake_loader = mock.Mock()
        fake_spec = importlib.machinery.ModuleSpec("_cffi_backend", fake_loader, origin=expected_load_path)
        fake_module = types.ModuleType("_cffi_backend")

        with (
            mock.patch.object(
                importlib.util,
                "find_spec",
                return_value=importlib.machinery.ModuleSpec("_cffi_backend", None, origin=long_origin),
            ),
            mock.patch.object(os.path, "abspath", side_effect=lambda p: p),
            mock.patch.object(os.path, "realpath", return_value=short_resolved),
            mock.patch.object(importlib.util, "spec_from_file_location", return_value=fake_spec) as mock_spec_fn,
            mock.patch.object(importlib.util, "module_from_spec", return_value=fake_module),
            mock.patch.dict(sys.modules, {}, clear=False),
        ):
            emit_openssl_c._preload_cffi_backend_win32()
            mock_spec_fn.assert_called_once_with("_cffi_backend", expected_load_path)
            fake_loader.exec_module.assert_called_once_with(fake_module)
            self.assertIs(sys.modules["_cffi_backend"], fake_module)

    def test_preload_raises_when_resolved_path_exceeds_max_path(self) -> None:
        too_long = r"\\?\C:\bob\external\\" + ("a" * 250) + r"\_cffi_backend.pyd"
        with (
            mock.patch.object(
                importlib.util,
                "find_spec",
                return_value=importlib.machinery.ModuleSpec("_cffi_backend", None, origin=too_long),
            ),
            mock.patch.object(os.path, "abspath", side_effect=lambda p: p),
            mock.patch.object(os.path, "realpath", return_value=too_long),
            self.assertRaisesRegex(RuntimeError, "MAX_PATH"),
        ):
            emit_openssl_c._preload_cffi_backend_win32()


if __name__ == "__main__":
    unittest.main()
