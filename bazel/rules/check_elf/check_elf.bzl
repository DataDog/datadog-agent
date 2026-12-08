"""check_elf_test: verify ELF dynamic metadata on a Linux binary.

Checks an ELF binary for GLIBC symbol version floor violations (maximum allowed
GLIBC_<major>.<minor>[.<patch>] version) and/or forbidden DT_RPATH / DT_RUNPATH
entries.
"""

load("@bazel_skylib//rules:build_test.bzl", "build_test")

def _check_elf_impl(ctx):
    if not ctx.attr.max_glibc and not ctx.attr.forbid_rpath:
        fail("check_elf requires at least one of max_glibc or forbid_rpath")

    binary = ctx.file.binary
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
