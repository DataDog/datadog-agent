"""Platform transition and VC runtime staging helpers for the Windows LLVM IR PGO smoke test."""

_PLATFORMS = "//command_line_option:platforms"
_WINDOWS_MSVC = str(Label("//bazel/platforms:windows_x86_64_msvc"))

_to_windows_msvc = transition(
    implementation = lambda _settings, _attr: {_PLATFORMS: [_WINDOWS_MSVC]},
    inputs = [],
    outputs = [_PLATFORMS],
)

def _windows_msvc_files_impl(ctx):
    return [DefaultInfo(files = depset(transitive = [src[DefaultInfo].files for src in ctx.attr.srcs]))]

windows_msvc_files = rule(
    implementation = _windows_msvc_files_impl,
    attrs = {
        "srcs": attr.label_list(
            cfg = _to_windows_msvc,
            mandatory = True,
        ),
    },
)

def _stage_dlls_by_suffix_impl(ctx):
    outputs = []
    for suffix, out_name in ctx.attr.mapping.items():
        matches = [f for f in ctx.files.srcs if f.path.endswith(suffix)]
        if len(matches) != 1:
            fail("Expected 1 file ending with %r, got %d" % (suffix, len(matches)))
        out = ctx.actions.declare_file(out_name)
        ctx.actions.symlink(output = out, target_file = matches[0])
        outputs.append(out)
    return [DefaultInfo(files = depset(outputs))]

stage_dlls_by_suffix = rule(
    implementation = _stage_dlls_by_suffix_impl,
    attrs = {
        "mapping": attr.string_dict(mandatory = True),
        "srcs": attr.label_list(
            allow_files = True,
            mandatory = True,
        ),
    },
)
