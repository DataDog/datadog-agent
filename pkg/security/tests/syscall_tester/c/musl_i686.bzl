"""Compile a static i686 musl binary with the Bootlin cross gcc."""

def _musl_i686_cc_binary_impl(ctx):
    out = ctx.actions.declare_file(ctx.attr.name)
    args = ctx.actions.args()
    args.add(ctx.file._toolchain_tarball)
    args.add(out)
    args.add_all(ctx.files.srcs)

    # Execution is constrained to Linux x86_64 via exec_compatible_with, where
    # POSIX /bin/sh and tar+xz unpack the Bootlin tarball on a case-sensitive
    # filesystem (avoiding client-side extraction failures on macOS under RBE).
    ctx.actions.run_shell(
        inputs = [ctx.file._toolchain_tarball] + ctx.files.srcs,
        outputs = [out],
        arguments = [args],
        command = """set -eu
tarball=$1
out=$2
shift 2
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
tar -xJf "$tarball" --strip-components=1 -C "$tmp" \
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
)
