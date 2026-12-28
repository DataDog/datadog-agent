"""Concatenate input files into an output file without invoking a shell."""

import pathlib
import sys

out = pathlib.Path(sys.argv[1])
out.write_bytes(b"".join(pathlib.Path(src).read_bytes() for src in sys.argv[2:]))
