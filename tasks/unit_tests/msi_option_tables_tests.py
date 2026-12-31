from __future__ import annotations

import io
import json
import os
import sys
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout

try:
    import msilib
except ImportError:
    msilib = None

try:
    from tasks.libs.build import msi_option_tables
except ImportError:
    import msi_option_tables  # type: ignore[no-redef]


_DEFERRED_HIDDEN_ACTION_TYPE = 0x0C01 | 0x2000


def _create_minimal_msi(
    path: str,
    properties: list[tuple[str, str]],
    actions: list[tuple[str, int, str | None, str | None]],
) -> None:
    if sys.platform != "win32" or msilib is None:
        raise RuntimeError("Creating MSI databases requires Windows")
    db = msilib.OpenDatabase(path, msilib.MSIDBOPEN_CREATE)
    try:
        for ddl in (
            "CREATE TABLE `Property` (`Property` CHAR(72) NOT NULL, `Value` LONGCHAR NOT NULL PRIMARY KEY `Property`)",
            "CREATE TABLE `CustomAction` (`Action` CHAR(72) NOT NULL, `Type` SHORT NOT NULL, `Source` CHAR(72), `Target` CHAR(255) PRIMARY KEY `Action`)",
        ):
            view = db.OpenView(ddl)
            view.Execute(None)
            view.Close()

        for name, value in properties:
            view = db.OpenView("INSERT INTO `Property` (`Property`, `Value`) VALUES (?, ?)")
            record = msilib.CreateRecord(2)
            record.SetString(1, name)
            record.SetString(2, value)
            view.Execute(record)
            view.Close()

        for action, action_type, source, target in actions:
            view = db.OpenView("INSERT INTO `CustomAction` (`Action`, `Type`, `Source`, `Target`) VALUES (?, ?, ?, ?)")
            record = msilib.CreateRecord(4)
            record.SetString(1, action)
            record.SetInteger(2, action_type)
            if source is not None:
                record.SetString(3, source)
            if target is not None:
                record.SetString(4, target)
            view.Execute(record)
            view.Close()

        db.Commit()
    finally:
        db.Close()


class TestMsiOptionTablesCli(unittest.TestCase):
    def test_wrong_argument_count_returns_usage_error(self) -> None:
        stderr = io.StringIO()
        with redirect_stderr(stderr):
            rc = msi_option_tables.main([])
        self.assertEqual(rc, 2)


@unittest.skipUnless(sys.platform == "win32" and msilib is not None, "Validating MSI tables requires Windows")
class TestValidateMsiOptionTables(unittest.TestCase):
    def setUp(self) -> None:
        self._tmpdir = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmpdir.cleanup)
        self.manifest = os.path.join(self._tmpdir.name, "MsiOptionCatalog.json")
        with open(self.manifest, "w", encoding="utf-8") as f:
            json.dump(
                [
                    {"Name": "DD_HOSTNAME", "Secret": False},
                    {"Name": "DD_API_KEY", "Secret": True},
                ],
                f,
            )
        self.valid_properties: list[tuple[str, str]] = [
            ("SecureCustomProperties", "SITE;DD_HOSTNAME;DD_API_KEY"),
            ("MsiHiddenProperties", "DD_API_KEY;dd_msi_options"),
        ]
        self.valid_actions: list[tuple[str, int, str | None, str | None]] = [
            ("SetInstallOciPackages", 51, "InstallOciPackages", "MSI_OPTIONS=[dd_msi_options]"),
            ("InstallOciPackages", _DEFERRED_HIDDEN_ACTION_TYPE, "CA", "InstallOciPackages"),
            ("SetRunPreRemoveHook", 51, "RunPreRemoveHook", "MSI_OPTIONS=[dd_msi_options]"),
            ("RunPreRemoveHook", _DEFERRED_HIDDEN_ACTION_TYPE, "CA", "RunPreRemoveHook"),
            ("SetRunPostInstallHook", 51, "RunPostInstallHook", "MSI_OPTIONS=[dd_msi_options]"),
            ("RunPostInstallHook", _DEFERRED_HIDDEN_ACTION_TYPE, "CA", "RunPostInstallHook"),
        ]

    def _run_validator(
        self,
        name: str,
        properties: list[tuple[str, str]],
        actions: list[tuple[str, int, str | None, str | None]],
        manifest: str | None = None,
    ) -> tuple[int, str, str]:
        msi_path = os.path.join(self._tmpdir.name, f"{name}.msi")
        _create_minimal_msi(msi_path, properties, actions)
        stdout, stderr = io.StringIO(), io.StringIO()
        with redirect_stdout(stdout), redirect_stderr(stderr):
            rc = msi_option_tables.main([msi_path, manifest or self.manifest])
        return rc, stdout.getvalue(), stderr.getvalue()

    def test_valid_msi_passes(self) -> None:
        rc, stdout, stderr = self._run_validator("valid", self.valid_properties, self.valid_actions)
        self.assertEqual(rc, 0, stderr)
        self.assertIn("verified", stdout)

    def test_unhidden_handoff_target_fails(self) -> None:
        actions = [
            (action, (typ & ~0x2000) if action == "InstallOciPackages" else typ, src, tgt)
            for action, typ, src, tgt in self.valid_actions
        ]
        rc, _, stderr = self._run_validator("unhidden_target", self.valid_properties, actions)
        self.assertEqual(rc, 1)
        self.assertIn("does not have a hidden target", stderr)

    def test_missing_expected_handoff_action_fails(self) -> None:
        actions = [a for a in self.valid_actions if a[0] != "SetRunPostInstallHook"]
        rc, _, stderr = self._run_validator("missing_handoff", self.valid_properties, actions)
        self.assertEqual(rc, 1)
        self.assertIn("RunPostInstallHook", stderr)

    def test_unhidden_secret_option_fails(self) -> None:
        props = [
            ("SecureCustomProperties", "SITE;DD_HOSTNAME;DD_API_KEY"),
            ("MsiHiddenProperties", "dd_msi_options"),
        ]
        rc, _, stderr = self._run_validator("unhidden_secret", props, self.valid_actions)
        self.assertEqual(rc, 1)
        self.assertIn("DD_API_KEY should be hidden", stderr)

    def test_hidden_non_secret_option_fails(self) -> None:
        props = [
            ("SecureCustomProperties", "SITE;DD_HOSTNAME;DD_API_KEY"),
            ("MsiHiddenProperties", "DD_API_KEY;DD_HOSTNAME;dd_msi_options"),
        ]
        rc, _, stderr = self._run_validator("hidden_non_secret", props, self.valid_actions)
        self.assertEqual(rc, 1)
        self.assertIn("DD_HOSTNAME should be not hidden", stderr)

    def test_insecure_option_fails(self) -> None:
        props = [
            ("SecureCustomProperties", "SITE;DD_API_KEY"),
            ("MsiHiddenProperties", "DD_API_KEY;dd_msi_options"),
        ]
        rc, _, stderr = self._run_validator("insecure_option", props, self.valid_actions)
        self.assertEqual(rc, 1)
        self.assertIn("DD_HOSTNAME is not secure", stderr)

    def test_catalogued_option_property_row_fails(self) -> None:
        props = [*self.valid_properties, ("DD_HOSTNAME", "default")]
        rc, _, stderr = self._run_validator("property_row", props, self.valid_actions)
        self.assertEqual(rc, 1)
        self.assertIn("Property-table row", stderr)

    def test_unhidden_payload_property_fails(self) -> None:
        props = [
            ("SecureCustomProperties", "SITE;DD_HOSTNAME;DD_API_KEY"),
            ("MsiHiddenProperties", "DD_API_KEY"),
        ]
        rc, _, stderr = self._run_validator("unhidden_payload", props, self.valid_actions)
        self.assertEqual(rc, 1)
        self.assertIn("MsiHiddenProperties", stderr)

    def test_empty_manifest_and_missing_msi_fail_closed(self) -> None:
        empty_manifest = os.path.join(self._tmpdir.name, "empty.json")
        with open(empty_manifest, "w", encoding="utf-8") as f:
            json.dump([], f)
        rc, _, stderr = self._run_validator("empty_manifest", self.valid_properties, self.valid_actions, empty_manifest)
        self.assertEqual(rc, 1)
        self.assertIn("lists no options", stderr)

        stderr_buf = io.StringIO()
        with redirect_stderr(stderr_buf):
            rc = msi_option_tables.main([os.path.join(self._tmpdir.name, "missing.msi"), self.manifest])
        self.assertEqual(rc, 1)


if __name__ == "__main__":
    unittest.main()
