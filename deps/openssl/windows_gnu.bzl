"""Forwards CcInfo across a platform transition (platform_transition_filegroup only forwards DefaultInfo)."""

load("@rules_cc//cc:defs.bzl", "CcInfo", "cc_common")

_PLATFORMS = "//command_line_option:platforms"

_to_target_platform = transition(
    implementation = lambda _settings, attr: {_PLATFORMS: [str(attr.target_platform)]},
    inputs = [],
    outputs = [_PLATFORMS],
)

def _windows_gnu_cc_library_impl(ctx):
    dep = ctx.attr.dep[0]
    src_cc = dep[CcInfo]

    # Re-own linker_inputs to ctx.label so cc_shared_library's graph_structure_aspect
    # matches them instead of dropping inputs owned by the pre-transition target.
    reowned = [
        cc_common.create_linker_input(
            owner = ctx.label,
            libraries = depset(li.libraries),
            user_link_flags = li.user_link_flags,
            additional_inputs = depset(li.additional_inputs),
        )
        for li in src_cc.linking_context.linker_inputs.to_list()
    ]
    return [
        dep[DefaultInfo],
        CcInfo(
            compilation_context = src_cc.compilation_context,
            linking_context = cc_common.create_linking_context(
                linker_inputs = depset(reowned, order = "topological"),
            ),
        ),
    ]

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
