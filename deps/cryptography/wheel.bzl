"""Rules for packaging cryptography into a PEP 427 wheel."""

def _cdylib_output_impl(ctx):
    libs = [f for f in ctx.files.src if f.extension in ("so", "dylib", "dll")]
    if len(libs) != 1:
        fail("expected one shared library from {}, got {}".format(
            ctx.attr.src.label,
            [f.basename for f in ctx.files.src],
        ))
    return [DefaultInfo(files = depset(libs))]

# rust_shared_library emits both the .dll and its .dll.lib import library in
# DefaultInfo on Windows; filter to the single runtime shared library.
cdylib_output = rule(
    implementation = _cdylib_output_impl,
    attrs = {
        "src": attr.label(mandatory = True),
    },
)

def _cryptography_wheel_impl(ctx):
    wheel = ctx.actions.declare_file(
        "cryptography-{version}-cp39-abi3-{platform_tag}.whl".format(
            version = ctx.attr.version,
            platform_tag = ctx.attr.platform_tag,
        ),
    )

    args = ctx.actions.args()
    args.add("--version", ctx.attr.version)
    args.add("--platform-tag", ctx.attr.platform_tag)
    args.add("--extension", ctx.file.extension)
    args.add("--extension-name", ctx.file.extension.basename)
    args.add("--pyproject", ctx.file.pyproject)
    if ctx.file.pkg_info:
        args.add("--pkg-info", ctx.file.pkg_info)
    args.add("--output", wheel)
    args.add_all(ctx.files.license_files, before_each = "--license")
    args.add_all(ctx.files.srcs, before_each = "--src")
    args.use_param_file("@%s", use_always = True)
    args.set_param_file_format("multiline")

    inputs = ctx.files.srcs + ctx.files.license_files + [ctx.file.extension, ctx.file.pyproject]
    if ctx.file.pkg_info:
        inputs.append(ctx.file.pkg_info)

    ctx.actions.run(
        mnemonic = "BuildCryptographyWheel",
        inputs = inputs,
        outputs = [wheel],
        executable = ctx.executable._builder,
        arguments = [args],
        progress_message = "Packaging cryptography wheel %s" % wheel.basename,
    )

    return [DefaultInfo(files = depset([wheel]))]

cryptography_wheel = rule(
    implementation = _cryptography_wheel_impl,
    attrs = {
        "extension": attr.label(
            allow_single_file = True,
            mandatory = True,
        ),
        "license_files": attr.label_list(
            allow_files = True,
        ),
        "pkg_info": attr.label(
            allow_single_file = True,
        ),
        "platform_tag": attr.string(
            mandatory = True,
        ),
        "pyproject": attr.label(
            allow_single_file = True,
            mandatory = True,
        ),
        "srcs": attr.label_list(
            allow_files = True,
            mandatory = True,
        ),
        "version": attr.string(
            mandatory = True,
        ),
        "_builder": attr.label(
            cfg = "exec",
            default = Label("//deps/cryptography:build_wheel_tool"),
            executable = True,
        ),
    },
)
