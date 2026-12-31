"""Validate the MSI option metadata in a compiled Datadog Agent MSI.

This module is intentionally invoke-free so it can be used both by `dda inv msi.*`
tasks and as a standalone Bazel `py_binary` (`//tasks:validate_msi_option_tables`).
It requires Windows: it reads the MSI database through the Windows Installer API.

Usage:
    validate_msi_option_tables <path/to/agent.msi> <path/to/MsiOptionCatalog.json>
"""

from __future__ import annotations

import ctypes
import json
import sys
from contextlib import contextmanager

try:
    import msilib
except ImportError:
    if sys.platform == "win32":
        raise
    msilib = None

# The payload property carrying the marshalled options to the deferred custom action.
MSI_OPTIONS_PAYLOAD = "dd_msi_options"
# Deferred actions that must receive the marshalled MSI options payload.
EXPECTED_MSI_OPTIONS_HANDOFF_ACTIONS = frozenset(
    {
        "InstallOciPackages",
        "RunPreRemoveHook",
        "RunPostInstallHook",
    }
)

_ERROR_NO_MORE_ITEMS = 259
_ERROR_MORE_DATA = 234
# CustomAction.Type bits: the low 6 bits select the action kind (51 = SetProperty),
# msidbCustomActionTypeHideTarget hides the action's CustomActionData from logs.
_CUSTOM_ACTION_KIND_MASK = 0x3F
_CUSTOM_ACTION_SET_PROPERTY = 51
_CUSTOM_ACTION_HIDE_TARGET = 0x2000


class MsiOptionTableError(Exception):
    """The compiled MSI does not match the option catalog."""


@contextmanager
def _msi_closing(obj):
    """MSI objects use Close() instead of close(), so contextlib.closing() does not apply."""
    try:
        yield obj
    finally:
        obj.Close()


def read_msi_property_value(msi: str, name: str) -> str | None:
    """Read a Property value using the MSI API, including values beyond msilib's buffer."""
    if sys.platform != "win32":
        raise MsiOptionTableError("Reading MSI tables requires Windows")
    msi_api = ctypes.WinDLL("msi")
    handle = ctypes.c_uint
    msi_api.MsiOpenDatabaseW.argtypes = [ctypes.c_wchar_p, ctypes.c_wchar_p, ctypes.POINTER(handle)]
    msi_api.MsiDatabaseOpenViewW.argtypes = [handle, ctypes.c_wchar_p, ctypes.POINTER(handle)]
    msi_api.MsiCreateRecord.argtypes = [ctypes.c_uint]
    msi_api.MsiCreateRecord.restype = handle
    msi_api.MsiRecordSetStringW.argtypes = [handle, ctypes.c_uint, ctypes.c_wchar_p]
    msi_api.MsiViewExecute.argtypes = [handle, handle]
    msi_api.MsiViewFetch.argtypes = [handle, ctypes.POINTER(handle)]
    msi_api.MsiRecordGetStringW.argtypes = [handle, ctypes.c_uint, ctypes.c_wchar_p, ctypes.POINTER(ctypes.c_uint)]
    msi_api.MsiCloseHandle.argtypes = [handle]
    msi_api.MsiViewClose.argtypes = [handle]

    database = handle()
    view = handle()
    row = handle()
    handles = []
    try:
        status = msi_api.MsiOpenDatabaseW(msi, None, ctypes.byref(database))
        if status:
            raise MsiOptionTableError(f"Could not open MSI database (Windows Installer error {status})")
        handles.append(database)
        query = "SELECT `Value` FROM `Property` WHERE `Property` = ?"
        status = msi_api.MsiDatabaseOpenViewW(database, query, ctypes.byref(view))
        if status:
            raise MsiOptionTableError(f"Could not query MSI Property table (Windows Installer error {status})")
        handles.append(view)
        parameter = msi_api.MsiCreateRecord(1)
        handles.append(parameter)
        status = msi_api.MsiRecordSetStringW(parameter, 1, name)
        if status:
            raise MsiOptionTableError(f"Could not set MSI query parameter (Windows Installer error {status})")
        status = msi_api.MsiViewExecute(view, parameter)
        if status:
            raise MsiOptionTableError(f"Could not execute MSI Property query (Windows Installer error {status})")
        status = msi_api.MsiViewFetch(view, ctypes.byref(row))
        if status == _ERROR_NO_MORE_ITEMS:
            return None
        if status:
            raise MsiOptionTableError(f"Could not fetch MSI Property row (Windows Installer error {status})")
        handles.append(row)
        length = ctypes.c_uint(0)
        status = msi_api.MsiRecordGetStringW(row, 1, None, ctypes.byref(length))
        if status not in (0, _ERROR_MORE_DATA):
            raise MsiOptionTableError(f"Could not read MSI Property value (Windows Installer error {status})")
        buffer = ctypes.create_unicode_buffer(length.value + 1)
        buffer_length = ctypes.c_uint(length.value + 1)
        status = msi_api.MsiRecordGetStringW(row, 1, buffer, ctypes.byref(buffer_length))
        if status:
            raise MsiOptionTableError(f"Could not read MSI Property value (Windows Installer error {status})")
        return buffer.value
    finally:
        if view.value:
            msi_api.MsiViewClose(view)
        for item in reversed(handles):
            if item.value if isinstance(item, ctypes.c_uint) else item:
                msi_api.MsiCloseHandle(item)


def _has_msi_property(db, name: str) -> bool:
    if sys.platform != "win32":
        raise MsiOptionTableError("Reading MSI tables requires Windows")
    with _msi_closing(db.OpenView("SELECT `Property` FROM `Property` WHERE `Property` = ?")) as view:
        record = msilib.CreateRecord(1)
        record.SetString(1, name)
        view.Execute(record)
        return view.Fetch() is not None


def _read_msi_row(db, query: str, key: str):
    if sys.platform != "win32":
        raise MsiOptionTableError("Reading MSI tables requires Windows")
    with _msi_closing(db.OpenView(query)) as view:
        record = msilib.CreateRecord(1)
        record.SetString(1, key)
        view.Execute(record)
        return view.Fetch()


def _msi_options_handoff_actions(db) -> list[str]:
    """Return deferred action names whose CustomActionData reads the option payload."""
    actions = []
    with _msi_closing(db.OpenView("SELECT `Type`, `Source`, `Target` FROM `CustomAction`")) as view:
        view.Execute(None)
        row = view.Fetch()
        while row is not None:
            action_type = row.GetInteger(1)
            source = row.GetString(2)
            target = row.GetString(3) or ""
            # A SetProperty custom action populates CustomActionData; its Source is the
            # deferred action whose data it sets.
            if (
                action_type & _CUSTOM_ACTION_KIND_MASK
            ) == _CUSTOM_ACTION_SET_PROPERTY and MSI_OPTIONS_PAYLOAD in target:
                if not source:
                    raise MsiOptionTableError("MSI_OPTIONS CustomActionData handoff has no recipient action")
                actions.append(source)
            row = view.Fetch()
    return actions


def validate_msi_option_tables(msi: str, option_manifest: str) -> None:
    """Verify the compiled MSI metadata and action-data redaction against the Go catalog.

    Raises MsiOptionTableError on the first mismatch.
    """
    # Also tells mypy, which checks this file on Linux, that the Windows-only APIs below are reachable only on Windows.
    if sys.platform != "win32" or msilib is None:
        raise MsiOptionTableError("Validating MSI option tables requires Windows")

    with open(option_manifest, encoding="utf-8") as manifest_file:
        options = json.load(manifest_file)
    if not options:
        raise MsiOptionTableError(f"MSI option manifest {option_manifest} lists no options")

    try:
        db_handle = msilib.OpenDatabase(msi, msilib.MSIDBOPEN_READONLY)
    except msilib.MSIError as e:
        raise MsiOptionTableError(f"Could not open MSI database {msi}: {e}") from e

    with _msi_closing(db_handle) as db:
        hidden = set((read_msi_property_value(msi, "MsiHiddenProperties") or "").split(";"))
        secure = set((read_msi_property_value(msi, "SecureCustomProperties") or "").split(";"))
        for option in options:
            name = option["Name"]
            if name not in secure:
                raise MsiOptionTableError(f"MSI option {name} is not secure across the client-to-server boundary")
            should_hide = option["Secret"]
            if (name in hidden) != should_hide:
                classification = "hidden" if should_hide else "not hidden"
                raise MsiOptionTableError(f"MSI option {name} should be {classification} in the MSI metadata")
            # A default value would be passed to every deferred action that references the property.
            if _has_msi_property(db, name):
                raise MsiOptionTableError(f"MSI option {name} unexpectedly has a Property-table row")

        if "SITE" not in secure:
            raise MsiOptionTableError("MSI site selection is not secure across the client-to-server boundary")
        if _has_msi_property(db, MSI_OPTIONS_PAYLOAD):
            raise MsiOptionTableError("Deferred MSI option payload unexpectedly has a Property-table row")
        if MSI_OPTIONS_PAYLOAD not in hidden:
            raise MsiOptionTableError("Deferred MSI option payload is not included in MsiHiddenProperties")
        handoff_actions = _msi_options_handoff_actions(db)
        missing_actions = sorted(EXPECTED_MSI_OPTIONS_HANDOFF_ACTIONS - set(handoff_actions))
        if missing_actions:
            raise MsiOptionTableError(
                f"Missing CustomActionData handoff referencing {MSI_OPTIONS_PAYLOAD} for: {', '.join(missing_actions)}"
            )
        for action_name in handoff_actions:
            action = _read_msi_row(db, "SELECT `Type` FROM `CustomAction` WHERE `Action` = ?", action_name)
            if not action:
                raise MsiOptionTableError(f"MSI_OPTIONS CustomActionData recipient {action_name} is not registered")
            if not (action.GetInteger(1) & _CUSTOM_ACTION_HIDE_TARGET):
                raise MsiOptionTableError(
                    f"MSI_OPTIONS CustomActionData recipient {action_name} does not have a hidden target"
                )


def main(argv: list[str]) -> int:
    if len(argv) != 2:
        print(__doc__, file=sys.stderr)
        return 2
    try:
        validate_msi_option_tables(argv[0], argv[1])
    except (MsiOptionTableError, OSError, ValueError, KeyError) as e:
        print(f"MSI option table validation failed: {e}", file=sys.stderr)
        return 1
    print("MSI option hidden/secure lists, absence of Property rows, and all MSI_OPTIONS handoff targets verified")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
