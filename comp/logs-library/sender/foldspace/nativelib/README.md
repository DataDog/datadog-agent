# Vendored libfoldspace_go

Prebuilt shared objects for the native foldspace library, linked by
`core_native.go` under the `foldspace` build tag.

Only compiled artifacts and the C header (`../foldspace_go.h`) live here. The
library's own sources stay in its repository.

## Provenance

| | |
|---|---|
| Source | `DataDog/foldspace-internal`, crate `bindings/go/native` (`foldspace-go-ffi`) |
| Commit | `cd52329d875c22a59bec11a3678addc96abdec02` (DataDog/foldspace-internal#232, which adds `fs-jsplit-stream` on top of #219; its library code is that of `17d636c`) |
| Rust | 1.94.0, per the library's `rust-toolchain.toml` |
| ABI | 1, as asserted against `FOLDSPACE_ABI_VERSION` at construction |

| Platform | sha256 |
|---|---|
| `linux_amd64/libfoldspace_go.so` | `fa21bf05cb2f2331003fdc4fea5957e899207f11491977f6301063ce02278218` |
| `linux_arm64/libfoldspace_go.so` | `35114d5c09cc26fd32a59ac7300f2d1784f54f781f4e9fb9c3c6a87498d37756` |

Platforms without a binary here cannot build the `foldspace` tag from this
directory. Windows and AIX exclude the tag in `tasks/build_tags.bzl`. Darwin
does not: it links a locally produced library through `CGO_LDFLAGS`.

## Regenerating

The header and the library are one artifact: the header declares the ABI a
particular revision exports, and a mismatch is caught at construction rather
than at link time. Take both from the same commit.

The agent links this library with the cross toolchains in the linux build
image (`CI_IMAGE_LINUX` in `.gitlab-ci.yml`), whose sysroots carry glibc 2.17
for `amd64` and 2.23 for `arm64`. A library linked against a newer glibc
references symbol versions those sysroots lack, and the agent link fails with
`undefined reference to ...@GLIBC_2.xx`. Build it with the same toolchains, in
the same image, so it inherits that floor.

Both arches build in an `arm64` container, using the image's cross compiler for
each target. `amd64` is cross-compiled rather than emulated, because QEMU
crashes gcc while building zstd's C sources. The paths are under `$HOME`
because that is the one directory every macOS Docker VM shares by default;
Colima shares nothing else.

```bash
git -C <foldspace> worktree add ~/fs-pin cd52329d875c22a59bec11a3678addc96abdec02

IMAGE="registry.ddbuild.io/ci/datadog-agent-buildimages/linux:$(awk '/^  CI_IMAGE_LINUX:/ {print $2}' .gitlab-ci.yml)"
docker run --rm --platform linux/arm64 \
  -v ~/fs-pin:/src:ro -v ~/fs-out:/out -w /src \
  -e CARGO_TARGET_DIR=/out/target \
  "$IMAGE" bash -lc '
    set -euo pipefail
    rustup target add x86_64-unknown-linux-gnu aarch64-unknown-linux-gnu
    for arch in x86_64 aarch64; do
      target_env=$(echo "${arch}_unknown_linux_gnu" | tr a-z A-Z)
      export "CARGO_TARGET_${target_env}_LINKER=${arch}-linux-gnu-gcc"
      export "CC_${arch}_unknown_linux_gnu=${arch}-linux-gnu-gcc"
      export "CXX_${arch}_unknown_linux_gnu=${arch}-linux-gnu-g++"
      export "AR_${arch}_unknown_linux_gnu=${arch}-linux-gnu-ar"
    done
    # A cdylib carries no SONAME by default, which leaves the linker recording
    # whatever path it resolved at build time.
    export RUSTFLAGS="-C link-arg=-Wl,-soname,libfoldspace_go.so"
    for target in x86_64-unknown-linux-gnu aarch64-unknown-linux-gnu; do
      cargo build --locked --release --target "$target" -p foldspace-go-ffi
    done'
```

The image's `rustup` installs the toolchain the library's `rust-toolchain.toml`
pins. Check the result before vendoring it: the highest `GLIBC_` version under
"Version References" in `objdump -p libfoldspace_go.so` is at most 2.17 for
`amd64` and 2.23 for `arm64`.

On an `amd64` host, the same command runs with `--platform linux/amd64`: the
`amd64` image carries both cross compilers too, so neither arch is emulated.
The libraries vendored here at `cd52329d` were built that way, with Rust 1.94.0
and the image at `v149319103-032fc782`. Their highest `GLIBC_` references are
2.17 (`amd64`) and 2.18 (`arm64`). A build on one
host arch is not bit-identical to a build on the other, because cargo's
build-script directories, whose paths end up in the library, are hashed per
host, so record the checksums of what you vendor rather than expecting a
rebuild to match them.

Copy `libfoldspace_go.so` from each target's `release/` directory into the
matching directory here, and update the header, the commit and the checksums
above.
