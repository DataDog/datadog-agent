"""Emit cryptography's CFFI _openssl.c file hermetically using build_openssl.py."""

import os
import pathlib
import runpy
import sys


def main() -> None:
    if len(sys.argv) != 3:
        raise SystemExit(f"usage: {sys.argv[0]} <build_openssl.py> <output_c_file>")

    script_path = os.path.abspath(sys.argv[1])
    output_path = pathlib.Path(sys.argv[2]).resolve()
    output_path.parent.mkdir(parents=True, exist_ok=True)

    os.environ["OUT_DIR"] = str(output_path.parent)
    os.environ["PYTHONDONTWRITEBYTECODE"] = "1"
    runpy.run_path(script_path, run_name="__main__")

    generated = output_path.parent / "_openssl.c"
    if not generated.is_file():
        raise SystemExit(f"expected generated file {generated} was not created")
    if generated != output_path:
        generated.replace(output_path)


if __name__ == "__main__":
    main()
