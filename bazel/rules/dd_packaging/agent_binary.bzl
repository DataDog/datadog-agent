"""Packaging declaration for a single Agent binary.

This macro centralizes the standard treatment a binary gets on its way into
a distributable package.  For one binary it generates a three-target chain:

    <binary>
      -> <name>_rpath      rewrite_rpath (always enabled on linux_fips; opt-in via patch_rpath elsewhere)
      -> <name>_stripped   dd_strip_symbols: split into a stripped binary and
                           a debug-symbols file
      -> <name>            pkg_files installing the stripped binary

The public target is the pkg_files one, so package filegroups reference it
exactly as they did when these declarations were hand-written. The
intermediates are generated plumbing with deterministic names, private to the
macro; `get_debug_symbols` finds the debug twin through the DdStripInfo
provider on the `<name>_stripped` target.

Binaries are linked unstripped (repo-wide `--strip=never`, see .bazelrc);
stripping happens exclusively in this chain. Non-packaging consumers of the
same binary (tests, `bazel run`, dev tooling) therefore keep full debug info
and intact Go providers.
"""

load("@rules_pkg//pkg:mappings.bzl", "pkg_attributes", "pkg_files")
load("//bazel/rules/dd_strip:dd_strip.bzl", "dd_strip_symbols")
load("//bazel/rules/rewrite_rpath:rewrite_rpath.bzl", "EMBEDDED_LIB_DIR", "rewrite_rpath")

def _agent_binary_for_package_impl(
        name,
        target,
        prefix,
        attributes = None,
        patch_rpath = None,
        use_relative_rpaths = False,
        target_compatible_with = None,
        visibility = None):
    """Packages one binary with the standard treatment chain.

    The chain is: rpath rewrite -> strip/symbol-split -> pkg_files.
    """

    # pkg_files places the binary at <prefix>/<binary basename> (its
    # strip_prefix defaults to files_only), so the directory it installs
    # into is always <install_dir>/<prefix>; derive the rpath-relevant
    # destination from the prefix instead of asking for it again.
    rewrite_rpath(
        name = name + "_rpath",
        destination = "{install_dir}/" + prefix,
        enabled = True if patch_rpath else select({
            "//packages/agent:linux_fips": True,
            "//conditions:default": False,
        }),
        inputs = [target],
        rpath = select({
            "//packages/agent:linux_fips": "{EMBEDDED_LIB_DIRS}",
            "//conditions:default": EMBEDDED_LIB_DIR,
        }),
        tags = ["manual"],
        target_compatible_with = target_compatible_with,
        toolchains = ["@@//bazel/rules/variables"],
        use_relative_rpaths = use_relative_rpaths,
    )

    stripped_name = name + "_stripped"
    dd_strip_symbols(
        name = stripped_name,
        src = ":" + name + "_rpath",
        tags = ["manual"],
        target_compatible_with = target_compatible_with,
    )

    pkg_files(
        name = name,
        srcs = [":" + stripped_name],
        attributes = attributes,
        prefix = prefix,
        target_compatible_with = target_compatible_with,
        visibility = visibility,
    )

agent_binary_for_package = macro(
    doc = """Packages one binary with the standard treatment chain.

The chain is: rpath rewrite -> strip/symbol-split -> pkg_files.
""",
    attrs = {
        "target": attr.label(
            doc = """Label of the binary to package (e.g. "//cmd/agent").""",
            mandatory = True,
            configurable = False,
        ),
        "prefix": attr.string(
            doc = """Install path of the binary, relative to the package root (passed to pkg_files).""",
            mandatory = True,
        ),
        "attributes": attr.string(
            doc = """File attributes of the installed binary, as built by pkg_attributes (passed to pkg_files).""",
            default = pkg_attributes(mode = "0755"),
        ),
        "patch_rpath": attr.bool(
            doc = """Whether to rewrite the binary's rpath for its install location.
When False (the default), rewriting is still enabled on //packages/agent:linux_fips.""",
            default = False,
            configurable = False,
        ),
        "use_relative_rpaths": attr.bool(
            doc = """Forwarded to rewrite_rpath; only used when rpath rewriting is enabled.""",
            default = False,
        ),
        "target_compatible_with": attr.label_list(
            doc = """Standard Bazel constraint, forwarded to every generated target.""",
        ),
    },
    implementation = _agent_binary_for_package_impl,
)
