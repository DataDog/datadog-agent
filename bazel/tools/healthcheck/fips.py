"""Go build tags check for Linux install trees.

In a FIPS build every Go binary must carry the FIPS build tags, and in any
other build none may. The tags come from `go version -m`, which reads the
Go build info and works on stripped binaries.
"""

import re
import subprocess

import file_type
from manifest import Manifest

FIPS_TAGS = ("goexperiment.systemcrypto", "requirefips")

_NOT_GO = "not a Go executable"
_RELOCATABLE_RE = re.compile(r"^\s*Type:\s+REL\b", re.MULTILINE)
_TAGS_PREFIX = "build\t-tags="


def build_tags(path: str, go_path: str) -> list[str] | None:
    """Return the build tags of a Go binary, or None if it is not a Go binary."""
    proc = subprocess.run([go_path, "version", "-m", path], capture_output=True, text=True)
    if proc.returncode:
        if _NOT_GO in proc.stdout + proc.stderr:
            return None
        raise RuntimeError(f"go version -m {path} failed: {(proc.stderr or proc.stdout).strip()}")
    for line in proc.stdout.splitlines():
        line = line.strip()
        if line.startswith(_TAGS_PREFIX):
            return line[len(_TAGS_PREFIX) :].split(",")
    return []


def tag_failures(dest_path: str, tags: list[str], fips: bool) -> list[str]:
    if fips:
        missing = [tag for tag in FIPS_TAGS if tag not in tags]
        return [f"{dest_path}: missing FIPS build tags {', '.join(missing)}"] if missing else []
    present = [tag for tag in FIPS_TAGS if tag in tags]
    return [f"{dest_path}: unexpected FIPS build tags {', '.join(present)}"] if present else []


def is_relocatable(path: str, readelf_path: str) -> bool:
    """Return True for an ELF object file (`.o`), which can't be a Go binary."""
    header = subprocess.run([readelf_path, "-h", path], capture_output=True, text=True, check=True).stdout
    return _RELOCATABLE_RE.search(header) is not None


def check(manifest: Manifest, fips: bool, go_path: str, readelf_path: str = "readelf") -> list[str]:
    failures: list[str] = []
    for dest_path, src_path in sorted(manifest.files.items()):
        if not file_type.is_elf(src_path) or is_relocatable(src_path, readelf_path):
            continue
        tags = build_tags(src_path, go_path)
        if tags is not None:
            failures += tag_failures(dest_path, tags, fips)
    return failures
