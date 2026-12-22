"""Forwards CcInfo across a platform transition (platform_transition_filegroup only forwards DefaultInfo)."""

load("@rules_cc//cc/common:cc_info.bzl", "CcInfo")

_PLATFORMS = "//command_line_option:platforms"

_to_target_platform = transition(
    implementation = lambda _settings, attr: {_PLATFORMS: [str(attr.target_platform)]},
    inputs = [],
    outputs = [_PLATFORMS],
)

def _windows_gnu_cc_library_impl(ctx):
    dep = ctx.attr.dep[0]
    return [dep[DefaultInfo], dep[CcInfo]]

windows_gnu_cc_library = rule(
    implementation = _windows_gnu_cc_library_impl,
    doc = "Forwards CcInfo (headers and COFF import libraries) of a target built on target_platform.",
    attrs = {
        "dep": attr.label(
            cfg = _to_target_platform,
            mandatory = True,
            providers = [CcInfo],
        ),
        "target_platform": attr.label(mandatory = True),
    },
    provides = [CcInfo],
)
