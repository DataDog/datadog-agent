# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.

"""Unpack the Bootlin musl_i686 tarball and compile a static i686 binary."""

import argparse
import os
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path

_EXCLUDED_TOP_DIRS = frozenset({"share", "debug-root"})


def _should_extract(member: tarfile.TarInfo) -> bool:
    parts = member.name.strip("/").split("/")
    if len(parts) < 2:
        return True
    rel = parts[1:]
    if rel[0] in _EXCLUDED_TOP_DIRS:
        return False
    if rel[0] == "lib" and len(rel) > 1 and rel[1].startswith("python"):
        return False
    if len(rel) >= 4 and rel[1:4] == ["sysroot", "usr", "share"]:
        return False
    return True


def _parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser()
    parser.add_argument("--tarball", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("srcs", nargs="+")
    return parser.parse_args(argv)


def main(argv: list[str]) -> int:
    args = _parse_args(argv)
    with tempfile.TemporaryDirectory() as tmp:
        tmp_path = Path(tmp)
        with tarfile.open(args.tarball, mode="r:xz") as archive:
            members = [m for m in archive.getmembers() if _should_extract(m)]
            archive.extractall(path=tmp_path, members=members, filter="tar")

        roots = [entry for entry in tmp_path.iterdir() if entry.is_dir()]
        if len(roots) != 1:
            raise RuntimeError(f"expected one top-level directory in {args.tarball}, found {len(roots)}")

        gcc = roots[0] / "bin" / "i686-linux-gcc"
        env = {k: v for k, v in os.environ.items() if k != "PATH"}
        result = subprocess.run(
            [str(gcc), "-static", "-o", str(args.output), *args.srcs],
            env=env,
            check=False,
        )
        return result.returncode


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
