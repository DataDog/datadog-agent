"""Write the fakeintake image tag: a hash of the server binary, the Dockerfile, and the cgo code.

The server binary is built without cgo to be host-independent, so the cgo code it lacks stands in for the cgo part:
pkg/zstd/zstd_cgo.go and the go.sum lines of github.com/DataDog/zstd, the only module the image links through cgo.
"""

import argparse
import hashlib
import sys

CGO_MODULE = b"github.com/DataDog/zstd "


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go-sum", required=True, help=f"go.sum to take the {CGO_MODULE.decode().strip()} lines from")
    parser.add_argument("--output", required=True)
    parser.add_argument("files", nargs="+", help="files to hash whole")
    args = parser.parse_args()
    with open(args.go_sum, "rb") as f:
        cgo_lines = b"".join(line for line in f if line.startswith(CGO_MODULE))
    if not cgo_lines:
        sys.exit(f"{args.go_sum} has no {CGO_MODULE!r} entry")
    # BLAKE2b sizes its digest natively, unlike a truncated sha256 that could pass for an OCI image digest
    digest = hashlib.blake2b(digest_size=8)
    for path in args.files:
        with open(path, "rb") as f:
            digest.update(f.read())
    digest.update(cgo_lines)
    with open(args.output, "w", newline="\n") as f:
        print(digest.hexdigest(), file=f)


if __name__ == "__main__":
    main()
