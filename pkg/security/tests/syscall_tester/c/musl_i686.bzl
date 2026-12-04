"""Compile a static i686 musl binary with the Bootlin cross gcc."""

def _musl_i686_cc_binary_impl(ctx):
    out = ctx.actions.declare_file(ctx.attr.name)
    args = ctx.actions.args()
    args.add("--tarball", ctx.file._toolchain_tarball)
    args.add("--output", out)
    args.add_all(ctx.files.srcs)

    # Unpack the http_file tarball and run i686-linux-gcc via a hermetic Python
    # tool on the Linux x86_64 execution platform (case-sensitive filesystem,
    # zero ambient host tar/xz/PATH dependencies).
    ctx.actions.run(
        executable = ctx.executable._compile,
        arguments = [args],
        inputs = [ctx.file._toolchain_tarball] + ctx.files.srcs,
        outputs = [out],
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
        "_compile": attr.label(
            default = "//pkg/security/tests/syscall_tester/c:musl_i686_compile",
            executable = True,
            cfg = "exec",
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
