"""A tool to strip binaries in a directory tree and splitting debug symbols into a mirror layout."""

import argparse
import pathlib
import shutil
import subprocess


def strip_file(objcopy, root, stripped_root, debug_root, filepath):
    """Create a stripped and a debug-only version of a file.

    `filepath` is the relative path of the file to strip (based on `root`),
    and the stripped and debug-only versions of the file are sent to the same
    relative path anchored in their respective roots.

    `objcopy` is a callable that runs the `objcopy` tool.
    """
    original = root / filepath
    stripped = stripped_root / filepath
    debug = debug_root / filepath.with_name(filepath.name + ".dbg")

    # Extract the debug info into its own file.
    debug.parent.mkdir(parents=True, exist_ok=True)
    objcopy("--only-keep-debug", original, debug)

    # Create the stripped version of the original binary.
    # Note that, unlike for the debug files, here the caller is expected
    # to have created the parent folders as needed.
    objcopy(
        "--strip-debug",
        "--strip-unneeded",
        # Prebuilt files sometimes ship their own (stale) .gnu_debuglink, causing --add-gnu-debuglink to fail;
        # removing the existing section unconditionally works (because it's a no-op when the section is absent).
        "--remove-section=.gnu_debuglink",
        f"--add-gnu-debuglink={debug}",
        original,
        stripped,
    )


def is_elf(path):
    """Identify whether a file is an ELF binary based on its magic number."""
    with open(path, mode="rb") as f:
        return f.read(4) == b"\x7fELF"


def _make_cmd(path_to_exe):
    def _cmd(*args):
        subprocess.run([path_to_exe, *args], check=True)

    return _cmd


def main():
    parser = argparse.ArgumentParser(
        description="""Strips symbols for an entire directory tree,
    creating a tree with the stripped versions of binaries (copying non-binary files unchanged)
    and another tree with the files containing the debug symbols of the stripped binaries
    (in a layout mirroring that of the input and the stripped trees)."""
    )
    parser.add_argument("--objcopy", help="path to the `objcopy` tool", required=True)
    parser.add_argument("--input", help="path to the input", required=True)
    parser.add_argument("--output-stripped", help="output path for the stripped tree", required=True)
    parser.add_argument("--output-debug", help="output path for the tree with debug-only files", required=True)

    args = parser.parse_args()

    root = pathlib.Path(args.input)
    stripped_root = pathlib.Path(args.output_stripped)
    debug_root = pathlib.Path(args.output_debug)
    objcopy = _make_cmd(args.objcopy)

    def _raise(exc):
        raise exc

    for dirpath, dirnames, filenames in root.walk(on_error=_raise):
        relpath = dirpath.relative_to(root)
        for dir_ in dirnames:
            (stripped_root / relpath / dir_).mkdir()

        for fn in filenames:
            src = dirpath / fn
            if is_elf(src):
                strip_file(
                    objcopy,
                    root=root,
                    stripped_root=stripped_root,
                    debug_root=debug_root,
                    filepath=relpath / fn,
                )
            else:
                shutil.copy(dirpath / fn, stripped_root / relpath / fn)


if __name__ == '__main__':
    main()
