"""Build native rules_go fixtures across named SDKs and Linux target platforms."""

load("@dyninst_go_sdks//:toolchains.bzl", _TOOLCHAINS = "TOOLCHAINS")
load("@rules_go//go:def.bzl", "GoArchive", "go_cross_binary")
load("@rules_pkg//pkg:mappings.bzl", "pkg_attributes", "pkg_files", "strip_prefix")

_ARCHS = ["amd64", "arm64"]
_SDK_NAME = str(Label("@rules_go//go/toolchain:sdk_name"))
_GO_DEBUG = str(Label("@rules_go//go/config:debug"))
_GO_MSAN = str(Label("@rules_go//go/config:msan"))
_GO_PURE = str(Label("@rules_go//go/config:pure"))
_GO_RACE = str(Label("@rules_go//go/config:race"))
_GO_TAGS = str(Label("@rules_go//go/config:tags"))

def _fixture_transition_impl(_settings, attr):
    # Fixtures are optimized, unstripped, pure-Go applications even when the
    # inspecting Agent/test is built with debugging or race instrumentation.
    # Snapshot tests (e.g. pkg/dyninst/irgen) compare against what these
    # binaries contain, so they must not change with pipeline-wide flags either:
    # --config=e2e-coverage would instrument them (its instrumentation_filter
    # covers //pkg/...) and --config=release would embed VCS stamps in them.
    return {
        _SDK_NAME: attr.sdk_name,
        _GO_DEBUG: False,
        _GO_MSAN: False,
        _GO_PURE: True,
        _GO_RACE: False,
        _GO_TAGS: ["test", "bpf"],
        "//command_line_option:collect_code_coverage": False,
        "//command_line_option:stamp": False,
        "//command_line_option:strip": "never",
    }

_fixture_transition = transition(
    implementation = _fixture_transition_impl,
    inputs = [],
    outputs = [
        _SDK_NAME,
        _GO_DEBUG,
        _GO_MSAN,
        _GO_PURE,
        _GO_RACE,
        _GO_TAGS,
        "//command_line_option:collect_code_coverage",
        "//command_line_option:stamp",
        "//command_line_option:strip",
    ],
)

def _dyninst_testprog_binary_impl(ctx):
    out = ctx.actions.declare_file(
        "binaries/arch={},toolchain={}/{}".format(
            ctx.attr.goarch,
            ctx.attr.toolchain_version,
            ctx.attr.prog,
        ),
    )

    # rules_go owns every compilation/link action. This rule only selects the
    # named SDK and preserves the output layout consumed by Invoke and KMT.
    binary = ctx.attr.binary[0][DefaultInfo].files.to_list()[0]
    ctx.actions.symlink(output = out, target_file = binary)
    return [DefaultInfo(files = depset([out])), ctx.attr.binary[0][GoArchive]]

_dyninst_testprog_binary = rule(
    implementation = _dyninst_testprog_binary_impl,
    attrs = {
        "binary": attr.label(
            cfg = _fixture_transition,
            mandatory = True,
        ),
        "goarch": attr.string(
            mandatory = True,
            values = _ARCHS,
        ),
        "prog": attr.string(mandatory = True),
        "sdk_name": attr.string(mandatory = True),
        "toolchain_version": attr.string(mandatory = True),
        "_allowlist_function_transition": attr.label(
            default = "@bazel_tools//tools/allowlists/function_transition_allowlist",
        ),
    },
)

def dyninst_testprogs_binaries(name, progs, visibility = ["//visibility:public"]):
    """Declare native fixture builds, filegroups, and the existing package mapping.

    Args:
      name: Name of the public pkg_files target.
      progs: Dict mapping program names to native go_binary labels.
      visibility: Visibility of the public pkg_files target and filegroups.
    """
    generated_targets = []
    for prog, binary in sorted(progs.items()):
        program_targets = []
        for arch in _ARCHS:
            for tc in _TOOLCHAINS:
                target_name = "{}_{}_{}_{}".format(name, prog, arch, tc.key)
                go_cross_binary(
                    name = target_name + "_cross",
                    compilation_mode = "opt",
                    platform = "@rules_go//go/toolchain:linux_" + arch,
                    sdk_version = tc.version.removeprefix("go"),
                    target = binary,
                    tags = ["manual"],
                    visibility = ["//visibility:private"],
                )
                _dyninst_testprog_binary(
                    name = target_name,
                    binary = ":" + target_name + "_cross",
                    goarch = arch,
                    prog = prog,
                    sdk_name = tc.sdk_name,
                    tags = ["manual"],
                    toolchain_version = tc.version,
                    visibility = ["//visibility:private"],
                )
                program_targets.append(":" + target_name)
        native.filegroup(
            name = name + "_" + prog,
            srcs = program_targets,
            tags = ["manual"],
            visibility = visibility,
        )
        generated_targets.extend(program_targets)

    native.filegroup(
        name = name + "_files",
        srcs = generated_targets,
        tags = ["manual"],
        visibility = visibility,
    )
    pkg_files(
        name = name,
        srcs = generated_targets,
        attributes = pkg_attributes(mode = "0755"),
        strip_prefix = strip_prefix.from_pkg(),
        tags = ["manual"],
        visibility = visibility,
    )
