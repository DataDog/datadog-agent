"""Write the fakeintake image tag: a hash of the server binary, the Dockerfile, and the cgo code.

The server binary is built without cgo to be host-independent, so the cgo code it lacks stands in for the cgo part:
pkg/zstd/zstd_cgo.go and the go.sum lines of github.com/DataDog/zstd, the only module the image links through cgo.
"""

import hashlib
import sys

CGO_MODULE = b"github.com/DataDog/zstd "


def main(server, zstd_cgo, dockerfile, go_sum, output):
    with open(go_sum, "rb") as f:
        cgo_lines = b"".join(line for line in f if line.startswith(CGO_MODULE))
    if not cgo_lines:
        sys.exit(f"{go_sum} has no {CGO_MODULE!r} entry")
    with open(server, "rb") as f:
        # BLAKE2b sizes its digest natively, unlike a truncated sha256 that could pass for an OCI image digest
        digest = hashlib.file_digest(f, lambda: hashlib.blake2b(digest_size=8))
    for path in zstd_cgo, dockerfile:
        with open(path, "rb") as f:
            digest.update(f.read())
    digest.update(cgo_lines)
    with open(output, "w", newline="\n") as f:
        print(digest.hexdigest(), file=f)


if __name__ == "__main__":
    main(*sys.argv[1:])
