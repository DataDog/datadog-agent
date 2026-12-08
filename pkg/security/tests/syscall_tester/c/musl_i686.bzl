"""Compile a static i686 musl binary with the Bootlin cross gcc."""

_TAR_TOOLCHAIN = "@tar.bzl//tar/toolchain:type"

def _musl_i686_cc_binary_impl(ctx):
    out = ctx.actions.declare_file(ctx.attr.name)
    tar_toolchain = ctx.toolchains[_TAR_TOOLCHAIN]
    bsdtar = tar_toolchain.tarinfo.binary

    args = ctx.actions.args()
    args.add(bsdtar)
    args.add(ctx.file._toolchain_tarball)
    args.add(out)
    args.add_all(ctx.files.srcs)

    # Execution is constrained to Linux x86_64 via exec_compatible_with so the
    # Bootlin archive unpacks on a case-sensitive filesystem (avoiding macOS
    # client-side extraction failures under --config=rbe) using the pinned
    # bsdtar from @tar.bzl's exec toolchain (built-in liblzma, no host tar/xz).
    ctx.actions.run_shell(
        inputs = [ctx.file._toolchain_tarball] + ctx.files.srcs,
        tools = [tar_toolchain.default.files],
        outputs = [out],
        arguments = [args],
        env = tar_toolchain.tarinfo.default_env,
        command = """set -eu
bsdtar=$1
tarball=$2
out=$3
shift 3
tmp="${TMPDIR:-/tmp}/musl_i686.$$"
rm -rf "$tmp"
mkdir -p "$tmp"
trap 'rm -rf "$tmp"' EXIT
"$bsdtar" -xf "$tarball" --strip-components=1 -C "$tmp" \
    --exclude='*/share' \
    --exclude='*/lib/python*' \
    --exclude='*/debug-root'
"$tmp/bin/i686-linux-gcc" -static -o "$out" "$@"
""",
        mnemonic = "MuslI686Compile",
        progress_message = "Compiling %{label} for i686-linux-musl",
    )
    return DefaultInfo(
        files = depset([out]),
        executable = out,
    )

musl_i686_cc_binary = rule(
    implementation = _musl_i686_cc_binary_impl,
    attrs = {
        "srcs": attr.label_list(
            allow_files = [".c"],
            mandatory = True,
        ),
        "_toolchain_tarball": attr.label(
            default = "@bootlin_i686_musl//file",
            allow_single_file = True,
            cfg = "exec",
        ),
    },
    executable = True,
    exec_compatible_with = [
        "@platforms//cpu:x86_64",
        "@platforms//os:linux",
    ],
    toolchains = [_TAR_TOOLCHAIN],
)
