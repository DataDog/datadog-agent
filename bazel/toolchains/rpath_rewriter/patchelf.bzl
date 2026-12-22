"""Toolchain rules providing the hermetic Go elfrpath rpath rewriter."""

def _elfrpath_rewriter_impl(ctx):
    out = ctx.actions.declare_file(ctx.label.name)
    ctx.actions.symlink(
        output = out,
        target_file = ctx.executable.elfrpath,
        is_executable = True,
    )
    return DefaultInfo(
        executable = out,
        files = depset([out]),
    )

patchelf_rpath_rewriter = rule(
    implementation = _elfrpath_rewriter_impl,
    attrs = {
        "elfrpath": attr.label(
            doc = "Label of the elfrpath executable.",
            cfg = "exec",
            executable = True,
            mandatory = True,
        ),
    },
)

patchelf_tree_rpath_rewriter = patchelf_rpath_rewriter
