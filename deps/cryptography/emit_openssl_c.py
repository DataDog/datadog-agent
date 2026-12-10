"""Emit cryptography's CFFI _openssl.c file hermetically using build_openssl.py."""

import importlib.util
import os
import pathlib
import runpy
import shutil
import sys
import tempfile

_WIN_SAFE_PATH_LEN = 220
_WIN_EXTENDED_PREFIX = "\\\\?\\"


def _preload_cffi_backend_win32() -> None:
    """Load _cffi_backend from a path under Windows MAX_PATH before importing cffi."""
    spec = importlib.util.find_spec("_cffi_backend")
    if spec is None or not spec.origin:
        return

    abs_origin = os.path.abspath(spec.origin)
    extended_origin = abs_origin if abs_origin.startswith(_WIN_EXTENDED_PREFIX) else _WIN_EXTENDED_PREFIX + abs_origin
    origin = os.path.realpath(extended_origin).removeprefix(_WIN_EXTENDED_PREFIX)
    if len(origin) >= _WIN_SAFE_PATH_LEN:
        # Leave the copied .pyd in Bazel's action temp dir; Windows keeps mapped DLLs locked until process exit.
        temp_dir = tempfile.mkdtemp(prefix="cffi_backend_")
        dst = os.path.join(temp_dir, os.path.basename(origin))
        shutil.copy2(extended_origin, dst)
        origin = dst

    short_spec = importlib.util.spec_from_file_location("_cffi_backend", origin)
    if short_spec is None or short_spec.loader is None:
        return
    module = importlib.util.module_from_spec(short_spec)
    sys.modules["_cffi_backend"] = module
    short_spec.loader.exec_module(module)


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
