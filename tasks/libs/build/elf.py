from __future__ import annotations

import os
import platform
import shutil
import struct
import subprocess
import tempfile
from pathlib import Path

from invoke.exceptions import Exit

MBUCKETS_SECTION_NAME = ".dd_mbuckets"
MBUCKETS_SYMBOL_NAME = "runtime.mbuckets"

_ELF_MAGIC = b"\x7fELF"
_ELFDATA2LSB = 1
_ET_EXEC = 2
_ET_DYN = 3

_ELF_MACHINE_TRIPLETS: dict[int, tuple[str, ...]] = {
    62: ("x86_64-linux-gnu",),
    183: ("aarch64-linux-gnu",),
    40: ("arm-linux-gnueabihf", "arm-linux-gnueabi"),
    3: ("i686-linux-gnu",),
}

_NATIVE_MACHINE_MATCHES: dict[int, set[str]] = {
    62: {"x86_64", "amd64"},
    183: {"aarch64", "arm64"},
    40: {"arm", "armv6l", "armv7l", "armv8l"},
    3: {"i386", "i686", "x86"},
}


def read_elf_header(bin_path: str | Path) -> tuple[int, int] | None:
    """Return `(e_type, e_machine)` for little-endian ET_EXEC/ET_DYN ELFs, else None.

    Raises `OSError` on I/O failure and `Exit` for a non-little-endian ELF.
    """
    with open(bin_path, "rb") as f:
        header = f.read(20)

    if len(header) < 20 or header[:4] != _ELF_MAGIC:
        return None

    ei_data = header[5]
    if ei_data != _ELFDATA2LSB:
        raise Exit(f"{bin_path}: unsupported ELF data encoding {ei_data} (expected little-endian)", code=1)

    e_type, e_machine = struct.unpack("<HH", header[16:20])
    if e_type not in (_ET_EXEC, _ET_DYN):
        return None

    return e_type, e_machine


def find_symtab_symbol_vma(
    bin_path: str | Path,
    symbol: str = MBUCKETS_SYMBOL_NAME,
) -> tuple[bool, int | None]:
    """Return `(has_symtab, vma)` and require the VMA to be in the symbol's allocated section."""
    env = {**os.environ, "LC_ALL": "C"}
    proc = subprocess.run(
        ["readelf", "-SWs", str(bin_path)],
        capture_output=True,
        text=True,
        env=env,
    )
    if proc.returncode != 0:
        detail = proc.stderr.strip() or proc.stdout.strip()
        raise Exit(f"readelf -SWs failed for {bin_path}: {detail}", code=1)

    has_symtab = False
    in_symtab = False
    allocated_sections: dict[str, tuple[int, int]] = {}
    matches: list[tuple[str, int]] = []

    for raw_line in proc.stdout.splitlines():
        line = raw_line.strip()
        if line.startswith("["):
            index, _, rest = line[1:].partition("]")
            fields = rest.split()
            # A wide section row with a nonempty Flg column has ten fields after the index.
            if index.strip().isdigit() and len(fields) == 10 and "A" in fields[6]:
                allocated_sections[index.strip()] = (int(fields[2], 16), int(fields[4], 16))
            continue
        if line.startswith("Symbol table "):
            in_symtab = line.startswith("Symbol table '.symtab'")
            if in_symtab:
                has_symtab = True
            continue
        if not in_symtab:
            continue

        parts = line.split()
        if len(parts) < 8 or not parts[0].rstrip(":").isdigit():
            continue
        if parts[-1] != symbol or parts[-2] == "UND":
            continue

        try:
            vma = int(parts[1], 16)
        except ValueError as err:
            raise Exit(f"Invalid symbol address for {symbol} in {bin_path}: {parts[1]}", code=1) from err

        if vma == 0:
            raise Exit(f"Symbol {symbol} in {bin_path} has zero VMA", code=1)
        matches.append((parts[-2], vma))

    found_vma: int | None = None
    for index, vma in matches:
        section = allocated_sections.get(index)
        if section is None:
            raise Exit(f"Symbol {symbol} in {bin_path} has no allocated section (index {index})", code=1)
        addr, size = section
        if not addr <= vma < addr + size:
            raise Exit(f"Symbol {symbol} in {bin_path} has VMA {vma:#x} outside section {index}", code=1)
        if found_vma is not None and found_vma != vma:
            raise Exit(
                f"Ambiguous VMAs for {symbol} in {bin_path}: {found_vma:#x} vs {vma:#x}",
                code=1,
            )
        found_vma = vma

    return has_symtab, found_vma


def resolve_objcopy(e_machine: int) -> str:
    """Resolve an `objcopy` executable suitable for `e_machine`."""
    env_objcopy = os.environ.get("OBJCOPY")
    if env_objcopy:
        resolved = shutil.which(env_objcopy)
        if resolved is None:
            raise Exit(f"OBJCOPY={env_objcopy!r} not found or not executable", code=1)
        return resolved

    triplets = _ELF_MACHINE_TRIPLETS.get(e_machine, ())
    triplet_cmds = [f"{triplet}-objcopy" for triplet in triplets]

    host_machine = platform.machine().lower()
    is_native = host_machine in _NATIVE_MACHINE_MATCHES.get(e_machine, set())
    candidates = ["objcopy", *triplet_cmds] if is_native else [*triplet_cmds, "objcopy"]

    for cmd in candidates:
        resolved = shutil.which(cmd)
        if resolved is not None:
            return resolved

    raise Exit(f"Could not find objcopy for ELF e_machine={e_machine} (tried: {', '.join(candidates)})", code=1)


def _run_objcopy(objcopy: str, bin_path: Path, *args: str) -> None:
    proc = subprocess.run([objcopy, *args], capture_output=True, text=True)
    if proc.returncode != 0:
        detail = proc.stderr.strip() or proc.stdout.strip()
        raise Exit(f"{objcopy} {args[0]} failed for {bin_path}: {detail}", code=1)


def embed_mbuckets_section(bin_path: str | Path, *, strip: bool = False) -> None:
    """Embed the `runtime.mbuckets` VMA into `.dd_mbuckets`, then optionally strip the ELF."""
    header = read_elf_header(bin_path)
    if header is None:
        raise Exit(f"{bin_path}: expected an ELF executable or PIE", code=1)

    _, e_machine = header

    if shutil.which("readelf") is None:
        raise Exit(f"readelf not found on PATH; cannot embed {MBUCKETS_SECTION_NAME} in {bin_path}", code=1)

    objcopy = resolve_objcopy(e_machine)

    has_symtab, vma = find_symtab_symbol_vma(bin_path)
    if not has_symtab:
        raise Exit(f"{bin_path} has no .symtab; cannot embed {MBUCKETS_SECTION_NAME}", code=1)

    if vma is None:
        raise Exit(f"Symbol {MBUCKETS_SYMBOL_NAME} not found in .symtab of {bin_path}", code=1)

    bin_path = Path(bin_path)
    with tempfile.TemporaryDirectory(prefix=f".{bin_path.name}.dd_mbuckets_", dir=bin_path.parent) as tmp_dir:
        payload_path = Path(tmp_dir, "payload.bin")
        payload_path.write_bytes(struct.pack("<Q", vma))
        out_path = Path(tmp_dir, bin_path.name)

        _run_objcopy(
            objcopy,
            bin_path,
            "--remove-section",
            MBUCKETS_SECTION_NAME,
            "--add-section",
            f"{MBUCKETS_SECTION_NAME}={payload_path}",
            "--set-section-flags",
            f"{MBUCKETS_SECTION_NAME}=readonly",
            str(bin_path),
            str(out_path),
        )
        if strip:
            # Like Omnibus's strip step; LLVM --strip-all drops non-ALLOC metadata.
            _run_objcopy(objcopy, bin_path, "--strip-debug", "--strip-unneeded", str(out_path))

        shutil.copymode(bin_path, out_path)
        os.replace(out_path, bin_path)
