"""Shim to run a tool with the hermetic Go SDK's `go` first in $PATH, from the current working directory.

A (thin) wrapper is unavoidable because prepending to the inherited PATH cannot be expressed declaratively.
The environment the tool declares for `bazel run` (`RunEnvironmentInfo`), e.g. through `native_binary`'s `env`, is kept.
The SDK's `go` is used over @rules_go//go, because the latter changes the current directory again, breaking subcommands.
`RUNFILES_DIR` points the tool at the shim's runfiles, as it has none of its own.
The `go` attribute replaces the SDK's `go` with another build of it, e.g. a patched one.

References:
- https://github.com/bazel-contrib/bazel-lib/blob/main/lib/private/bats.bzl (is_windows)
- https://github.com/bazel-contrib/rules_multitool/blob/main/multitool/private/run_in.bzl (template)
"""

load("@bazel_skylib//lib:paths.bzl", "paths")

_GO_TOOLCHAIN = "@rules_go//go:toolchain"

def _impl(ctx):
    is_windows = ctx.target_platform_has_constraint(ctx.attr._windows_constraint[platform_common.ConstraintValueInfo])
    sdk = ctx.toolchains[_GO_TOOLCHAIN].sdk
    go = ctx.executable.go or sdk.go
    if go.basename != "go{}".format(".exe" if is_windows else ""):
        fail("{} must be named `go` for $PATH lookups".format(ctx.attr.go.label))
    go_dir = paths.dirname(go.short_path)
    template = ctx.file._template_bat if is_windows else ctx.file._template_sh
    tool = ctx.executable.tool.short_path
    wrapper = ctx.actions.declare_file("{}.{}".format(ctx.label.name, template.extension))
    ctx.actions.expand_template(
        is_executable = True,
        output = wrapper,
        substitutions = {
            "{{go_dir}}": go_dir.replace("/", "\\") if is_windows else go_dir,
            "{{tool}}": tool.replace("/", "\\") if is_windows else tool,
        },
        template = template,
    )
    return [DefaultInfo(
        executable = wrapper,
        runfiles = ctx.runfiles(
            [go, ctx.executable.tool],
            transitive_files = depset(transitive = [sdk.headers, sdk.libs, sdk.srcs, sdk.tools]),
        ).merge(ctx.attr.tool[DefaultInfo].default_runfiles),
    )] + ([ctx.attr.tool[RunEnvironmentInfo]] if RunEnvironmentInfo in ctx.attr.tool else [])

go_shim = rule(
    implementation = _impl,
    attrs = {
        "_template_bat": attr.label(allow_single_file = True, default = ":template.bat"),
        "_template_sh": attr.label(allow_single_file = True, default = ":template.sh"),
        "_windows_constraint": attr.label(default = "@platforms//os:windows"),
        "go": attr.label(allow_files = True, cfg = "exec", executable = True),
        "tool": attr.label(allow_files = True, cfg = "exec", executable = True, mandatory = True),
    },
    executable = True,
    toolchains = [_GO_TOOLCHAIN],
)
