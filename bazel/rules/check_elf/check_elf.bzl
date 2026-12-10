"""check_elf_test / check_elf_gate: verify ELF dynamic metadata on a Linux binary.

Checks an ELF binary for GLIBC symbol version floor violations (maximum allowed
GLIBC_<major>.<minor>[.<patch>] version) and/or forbidden DT_RPATH / DT_RUNPATH
entries.
"""

load("@bazel_skylib//rules:build_test.bzl", "build_test")
load("@rules_pkg//pkg:providers.bzl", "PackageFilesInfo")

# Matches the Linux glibc toolchain floors (2.17 on x86_64/armv7, 2.23 on arm64;
# see bazel/toolchains/glibc_static/BUILD.bazel).
LINUX_MAX_GLIBC = select({
    "@platforms//cpu:arm64": "2.23",
    "//conditions:default": "2.17",
})

# Forbids DT_RPATH/DT_RUNPATH on non-FIPS Linux builds; FIPS builds keep RPATH
# to dlopen embedded OpenSSL.
FORBID_RPATH_NON_FIPS = select({
    "//packages/agent:linux_fips": False,
    "//conditions:default": True,
})

def _register_check_elf(ctx, binary):
    if not ctx.attr.max_glibc and not ctx.attr.forbid_rpath:
        fail("check_elf requires at least one of max_glibc or forbid_rpath")

    out = ctx.actions.declare_file(ctx.label.name + ".status")

    args = ctx.actions.args()
    args.add("--binary", binary)
    args.add("--output", out)
    if ctx.attr.max_glibc:
        args.add("--max-glibc", ctx.attr.max_glibc)
    if ctx.attr.forbid_rpath:
        args.add("--forbid-rpath")

    ctx.actions.run(
        executable = ctx.executable._checker,
        arguments = [args],
        inputs = [binary],
        outputs = [out],
        mnemonic = "CheckElf",
        progress_message = "Checking ELF metadata in %s" % binary.short_path,
    )
    return out

def _check_elf_impl(ctx):
    out = _register_check_elf(ctx, ctx.file.binary)
    return [DefaultInfo(files = depset([out]))]

check_elf = rule(
    implementation = _check_elf_impl,
    attrs = {
        "binary": attr.label(
            mandatory = True,
            allow_single_file = True,
            doc = "The ELF binary target to inspect. Must produce exactly one default output file.",
        ),
        "max_glibc": attr.string(
            default = "",
            doc = "Maximum allowed GLIBC version (e.g. '2.17'). Empty disables the GLIBC floor check.",
        ),
        "forbid_rpath": attr.bool(
            default = False,
            doc = "If True, fail when DT_RPATH or DT_RUNPATH is present in the binary.",
        ),
        "_checker": attr.label(
            default = "//bazel/rules/check_elf",
            executable = True,
            cfg = "exec",
        ),
    },
)

def _check_elf_gate_impl(ctx):
    src = ctx.attr.srcs
    providers = [src[DefaultInfo]]
    if PackageFilesInfo in src:
        providers.append(src[PackageFilesInfo])
    if ctx.target_platform_has_constraint(ctx.attr._linux_constraint[platform_common.ConstraintValueInfo]):
        out = _register_check_elf(ctx, ctx.file.srcs)
        providers.append(OutputGroupInfo(_validation = depset([out])))
    return providers

check_elf_gate = rule(
    implementation = _check_elf_gate_impl,
    doc = """Wraps a single-file binary or pkg_files target and attaches CheckElf as
    a build-time _validation action on Linux (no-op pass-through on non-Linux).""",
    attrs = {
        # Named srcs so _collect_dd_strip_aspect (get_debug_symbols) walks through it.
        "srcs": attr.label(
            mandatory = True,
            allow_single_file = True,
            doc = "Single-file binary or pkg_files target to check and pass through unchanged.",
        ),
        "max_glibc": attr.string(
            default = "",
            doc = "Maximum allowed GLIBC version (e.g. '2.17'). Empty disables the GLIBC floor check.",
        ),
        "forbid_rpath": attr.bool(
            default = False,
            doc = "If True, fail when DT_RPATH or DT_RUNPATH is present in the binary.",
        ),
        "_checker": attr.label(
            default = "//bazel/rules/check_elf",
            executable = True,
            cfg = "exec",
        ),
        "_linux_constraint": attr.label(
            default = "@platforms//os:linux",
        ),
    },
)

def check_elf_test(name, binary, max_glibc = "", forbid_rpath = False, **kwargs):
    """Verifies ELF dynamic metadata constraints on a Linux binary.

    Args:
      name: test target name.
      binary: label of the ELF binary target to inspect. Must produce exactly
        one default output file.
      max_glibc: string (or select()) specifying the maximum allowed GLIBC
        version (e.g. "2.17"). Empty disables the check.
      forbid_rpath: bool (or select()) forbidding DT_RPATH and DT_RUNPATH
        entries when True.
      **kwargs: forwarded to the underlying build_test (e.g.
        target_compatible_with, tags).
    """
    check_name = name + "_check"
    check_kwargs = {}
    if "target_compatible_with" in kwargs:
        check_kwargs["target_compatible_with"] = kwargs["target_compatible_with"]

    check_elf(
        name = check_name,
        binary = binary,
        max_glibc = max_glibc,
        forbid_rpath = forbid_rpath,
        testonly = True,
        tags = ["manual"],
        **check_kwargs
    )
    build_test(
        name = name,
        targets = [":" + check_name],
        **kwargs
    )
