"""A filegroup building its files for linux/amd64, without cgo or stripping, whatever the host's flags."""

load("@with_cfg.bzl", "with_cfg")

linux_amd64_cgo_off_unstripped_filegroup, _linux_amd64_cgo_off_unstripped_filegroup = (
    with_cfg(native.filegroup)
        .set("platforms", [Label("@rules_go//go/toolchain:linux_amd64")])  # carries @rules_go//go/toolchain:cgo_off
        .set("strip", "never")  # .bazelrc strips on macOS only
        .build()
)
