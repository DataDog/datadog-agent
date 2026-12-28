def _aix_toolchain_impl(rctx):
    rctx.download_and_extract(url = rctx.attr.compiler_url, sha256 = rctx.attr.compiler_sha256)
    rctx.download_and_extract(url = rctx.attr.sysroot_url, sha256 = rctx.attr.sysroot_sha256)
    rctx.symlink(rctx.attr.build_file, "BUILD.bazel")

aix_toolchain = repository_rule(
    implementation = _aix_toolchain_impl,
    attrs = {
        "build_file": attr.label(mandatory = True),
        "compiler_sha256": attr.string(mandatory = True),
        "compiler_url": attr.string(mandatory = True),
        "sysroot_sha256": attr.string(mandatory = True),
        "sysroot_url": attr.string(mandatory = True),
    },
)
