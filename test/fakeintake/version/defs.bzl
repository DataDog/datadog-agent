"""A filegroup building its files without stripping, as CI publishes the image from Linux, whatever the host's flags."""

load("@with_cfg.bzl", "with_cfg")

unstripped_filegroup, _unstripped_filegroup = (
    with_cfg(native.filegroup)
        .set("strip", "never")  # .bazelrc strips on macOS only
        .build()
)
