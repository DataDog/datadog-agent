"""Transitions Windows MSVC consumers back to Windows GNU (MinGW) for @openssl, preserving FIPS."""

load("@rules_cc//cc/common:cc_info.bzl", "CcInfo")

_PLATFORMS = "//command_line_option:platforms"
_WINDOWS_GNU = Label("//bazel/platforms:windows_x86_64")
_WINDOWS_GNU_FIPS = Label("//bazel/platforms:windows_x86_64_fips")
_WINDOWS_MSVC_FIPS = Label("//bazel/platforms:windows_x86_64_msvc_fips")

def _to_windows_gnu_impl(settings, _attr):
    cur = settings[_PLATFORMS]
    if cur and Label(str(cur[0])) in (_WINDOWS_GNU_FIPS, _WINDOWS_MSVC_FIPS):
        return {_PLATFORMS: [str(_WINDOWS_GNU_FIPS)]}
    return {_PLATFORMS: [str(_WINDOWS_GNU)]}

_to_windows_gnu = transition(
    implementation = _to_windows_gnu_impl,
    inputs = [_PLATFORMS],
    outputs = [_PLATFORMS],
)

def _windows_gnu_cc_library_impl(ctx):
    dep = ctx.attr.dep[0]
    return [dep[DefaultInfo], dep[CcInfo]]

windows_gnu_cc_library = rule(
    implementation = _windows_gnu_cc_library_impl,
    doc = "Forwards CcInfo (headers and COFF import libraries) of a Windows GNU target to MSVC consumers, preserving FIPS.",
    attrs = {
        "dep": attr.label(
            cfg = _to_windows_gnu,
            mandatory = True,
            providers = [CcInfo],
        ),
    },
    provides = [CcInfo],
)

def _windows_gnu_filegroup_impl(ctx):
    files = depset(transitive = [src[DefaultInfo].files for src in ctx.attr.srcs])
    return [DefaultInfo(files = files)]

windows_gnu_filegroup = rule(
    implementation = _windows_gnu_filegroup_impl,
    doc = "Exposes files of Windows GNU targets to MSVC consumers, preserving FIPS.",
    attrs = {
        "srcs": attr.label_list(
            cfg = _to_windows_gnu,
            mandatory = True,
        ),
    },
)
