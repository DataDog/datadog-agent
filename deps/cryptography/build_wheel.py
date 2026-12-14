"""Build a deterministic PEP 427 wheel for Python cryptography."""

import argparse
import base64
import hashlib
import pathlib
import tomllib
import zipfile

_FIXED_ZIP_TIME = (1980, 1, 1, 0, 0, 0)


def _sha256_record(data: bytes) -> str:
    digest = hashlib.sha256(data).digest()
    encoded = base64.urlsafe_b64encode(digest).rstrip(b"=").decode("ascii")
    return f"sha256={encoded}"


def _build_metadata_from_pyproject(pyproject_path: pathlib.Path, version: str) -> bytes:
    with pyproject_path.open("rb") as f:
        data = tomllib.load(f)
    project = data.get("project", {})
    lines = [
        "Metadata-Version: 2.1",
        f"Name: {project.get('name', 'cryptography')}",
        f"Version: {version}",
    ]
    if "description" in project:
        lines.append(f"Summary: {project['description']}")
    if "requires-python" in project:
        lines.append(f"Requires-Python: {project['requires-python']}")
    for dep in project.get("dependencies", []):
        lines.append(f"Requires-Dist: {dep}")
    return ("\n".join(lines) + "\n").encode("utf-8")


def _write_zip_entry(
    zf: zipfile.ZipFile,
    arcname: str,
    data: bytes,
    mode: int,
    records: list[tuple[str, str, str]],
) -> None:
    info = zipfile.ZipInfo(filename=arcname, date_time=_FIXED_ZIP_TIME)
    info.compress_type = zipfile.ZIP_DEFLATED
    info.external_attr = (0o100000 | mode) << 16
    zf.writestr(info, data)
    records.append((arcname, _sha256_record(data), str(len(data))))


def main() -> None:
    parser = argparse.ArgumentParser(fromfile_prefix_chars="@")
    parser.add_argument("--version", required=True)
    parser.add_argument("--platform-tag", required=True)
    parser.add_argument("--extension", required=True, type=pathlib.Path)
    parser.add_argument("--extension-name", required=True)
    parser.add_argument("--pkg-info", type=pathlib.Path)
    parser.add_argument("--pyproject", required=True, type=pathlib.Path)
    parser.add_argument("--output", required=True, type=pathlib.Path)
    parser.add_argument("--license", dest="licenses", action="append", default=[], type=pathlib.Path)
    parser.add_argument("--src", dest="srcs", action="append", default=[], type=pathlib.Path)
    args = parser.parse_args()

    dist_info = f"cryptography-{args.version}.dist-info"
    entries: list[tuple[str, bytes, int]] = []

    for src in args.srcs:
        parts = src.parts
        try:
            idx = parts.index("cryptography")
        except ValueError as exc:
            raise SystemExit(f"source file not under cryptography/: {src}") from exc
        rel = pathlib.PurePosixPath(*parts[idx:]).as_posix()
        entries.append((rel, src.read_bytes(), 0o644))

    ext_arcname = f"cryptography/hazmat/bindings/{args.extension_name}"
    entries.append((ext_arcname, args.extension.read_bytes(), 0o755))

    if args.platform_tag.startswith("win"):
        # Mirror omnibus's add-dll-directory.pth so CPython 3.8+'s restricted DLL search
        # finds Agent's libssl/libcrypto in embedded3/DLLs when loading _rust.pyd.
        pth_bytes = (
            b'import os, sys; _d = os.path.join(sys.base_prefix, "DLLs"); '
            b"os.path.isdir(_d) and os.add_dll_directory(_d)\n"
        )
        entries.append(("_cryptography_openssl_dlls.pth", pth_bytes, 0o644))

    if args.pkg_info and args.pkg_info.is_file():
        metadata_bytes = args.pkg_info.read_bytes()
    else:
        metadata_bytes = _build_metadata_from_pyproject(args.pyproject, args.version)
    entries.append((f"{dist_info}/METADATA", metadata_bytes, 0o644))

    wheel_bytes = (
        "Wheel-Version: 1.0\n"
        "Generator: bazel-cryptography\n"
        "Root-Is-Purelib: false\n"
        f"Tag: cp39-abi3-{args.platform_tag}\n"
    ).encode()
    entries.append((f"{dist_info}/WHEEL", wheel_bytes, 0o644))

    for lic in args.licenses:
        entries.append((f"{dist_info}/licenses/{lic.name}", lic.read_bytes(), 0o644))

    entries.sort(key=lambda item: item[0])

    args.output.parent.mkdir(parents=True, exist_ok=True)
    records: list[tuple[str, str, str]] = []
    with zipfile.ZipFile(args.output, "w", compression=zipfile.ZIP_DEFLATED) as zf:
        for arcname, data, mode in entries:
            _write_zip_entry(zf, arcname, data, mode, records)

        record_path = f"{dist_info}/RECORD"
        records.append((record_path, "", ""))
        record_bytes = "".join(f"{path},{digest},{size}\n" for path, digest, size in records).encode("utf-8")
        info = zipfile.ZipInfo(filename=record_path, date_time=_FIXED_ZIP_TIME)
        info.compress_type = zipfile.ZIP_DEFLATED
        info.external_attr = (0o100000 | 0o644) << 16
        zf.writestr(info, record_bytes)


if __name__ == "__main__":
    main()
