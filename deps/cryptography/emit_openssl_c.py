"""Emit cryptography's CFFI _openssl.c file hermetically using build_openssl.py."""

import importlib.util
import os
import pathlib
import runpy
import sys

_WIN_MAX_PATH = 260
_WIN_EXTENDED_PREFIX = "\\\\?\\"
_WIN_EXTENDED_UNC_PREFIX = "\\\\?\\UNC\\"
_WIN_DEVICE_PREFIX = "\\\\.\\"


def _to_win32_extended_path(path: str) -> str:
    """Return a Win32 verbatim path suitable for os.path.realpath beyond MAX_PATH."""
    normalized = path.replace("/", "\\")
    if normalized.startswith((_WIN_EXTENDED_PREFIX, _WIN_DEVICE_PREFIX)):
        return normalized
    if normalized.startswith("\\\\"):
        return _WIN_EXTENDED_UNC_PREFIX + normalized[2:]
    return _WIN_EXTENDED_PREFIX + normalized


def _from_win32_extended_path(path: str) -> str:
    """Strip a Win32 verbatim drive or UNC prefix back to a standard path."""
    if path[: len(_WIN_EXTENDED_UNC_PREFIX)].upper() == _WIN_EXTENDED_UNC_PREFIX:
        return "\\\\" + path[len(_WIN_EXTENDED_UNC_PREFIX) :]
    if path.startswith(_WIN_EXTENDED_PREFIX):
        rest = path[len(_WIN_EXTENDED_PREFIX) :]
        if len(rest) >= 3 and rest[0].isascii() and rest[0].isalpha() and rest[1:3] == ":\\":
            return rest
    return path


def _preload_cffi_backend_win32() -> None:
    """Load _cffi_backend from its resolved realpath under Windows MAX_PATH before importing cffi."""
    spec = importlib.util.find_spec("_cffi_backend")
    if spec is None or not spec.origin:
        return

    extended_origin = _to_win32_extended_path(os.path.abspath(spec.origin))
    origin = _from_win32_extended_path(os.path.realpath(extended_origin))
    utf16_units = len(origin.encode("utf-16-le", "surrogatepass")) // 2
    if utf16_units >= _WIN_MAX_PATH:
        raise RuntimeError(
            f"resolved _cffi_backend path ({utf16_units} UTF-16 units) exceeds Windows MAX_PATH ({_WIN_MAX_PATH}): {origin}"
        )

    short_spec = importlib.util.spec_from_file_location("_cffi_backend", origin)
    if short_spec is None or short_spec.loader is None:
        return
    module = importlib.util.module_from_spec(short_spec)
    sys.modules["_cffi_backend"] = module
    try:
        short_spec.loader.exec_module(module)
    except Exception:
        sys.modules.pop("_cffi_backend", None)
        raise


def main() -> None:
    if len(sys.argv) != 3:
        raise SystemExit(f"usage: {sys.argv[0]} <build_openssl.py> <output_c_file>")

    script_path = os.path.abspath(sys.argv[1])
    output_path = pathlib.Path(sys.argv[2]).resolve()
    output_path.parent.mkdir(parents=True, exist_ok=True)

    os.environ["OUT_DIR"] = str(output_path.parent)
    os.environ["PYTHONDONTWRITEBYTECODE"] = "1"
    if sys.platform == "win32":
        _preload_cffi_backend_win32()
    runpy.run_path(script_path, run_name="__main__")

    generated = output_path.parent / "_openssl.c"
    if not generated.is_file():
        raise SystemExit(f"expected generated file {generated} was not created")
    if generated != output_path:
        generated.replace(output_path)


if __name__ == "__main__":
    main()
