"""Collect the external repositories that contribute code to a target.

This is an independent view of the build graph, used to check SBOM coverage. It
does not use any supply-chain providers: it records, for each language, the
external repositories that have a library in the target configuration. Nodes in
an exec configuration (codegen tools, build scripts, proc macros) are skipped,
because their code does not end up in what we ship.
"""

visibility("private")

_GO_KINDS = ["go_binary", "go_library", "go_source"]
_RUST_KINDS = ["rust_binary", "rust_library", "rust_static_library", "rust_shared_library"]
_C_KINDS = ["cc_binary", "cc_library", "cc_import", "cmake", "configure_make", "make", "meson"]

_ComponentsInfo = provider(
    doc = "External repositories with code reachable in the target configuration.",
    fields = {
        "go": "depset of repository names",
        "rust": "depset of repository names",
        "c": "depset of repository names",
    },
)

def _is_exec(ctx):
    return "-exec" in ctx.bin_dir.path

def _collect_aspect_impl(target, ctx):
    if _is_exec(ctx):
        return [_ComponentsInfo(go = depset(), rust = depset(), c = depset())]

    direct = {"go": [], "rust": [], "c": []}
    repo = target.label.repo_name
    if repo:
        kind = ctx.rule.kind
        if kind in _GO_KINDS:
            direct["go"].append(repo)
        elif kind in _RUST_KINDS:
            # One git repository can hold many crates, so keep the target name.
            direct["rust"].append(repo + "|" + target.label.name)
        elif kind in _C_KINDS:
            direct["c"].append(repo)

    transitive = {"go": [], "rust": [], "c": []}
    for attr_name in dir(ctx.rule.attr):
        value = getattr(ctx.rule.attr, attr_name)
        deps = value if type(value) == "list" else [value]
        for dep in deps:
            if type(dep) == "Target" and _ComponentsInfo in dep:
                info = dep[_ComponentsInfo]
                transitive["go"].append(info.go)
                transitive["rust"].append(info.rust)
                transitive["c"].append(info.c)

    return [_ComponentsInfo(
        go = depset(direct["go"], transitive = transitive["go"]),
        rust = depset(direct["rust"], transitive = transitive["rust"]),
        c = depset(direct["c"], transitive = transitive["c"]),
    )]

_collect_aspect = aspect(
    implementation = _collect_aspect_impl,
    attr_aspects = ["*"],
)

def _expected_components_impl(ctx):
    info = ctx.attr.target[_ComponentsInfo]
    out = ctx.actions.declare_file(ctx.attr.name + ".json")
    ctx.actions.write(out, json.encode_indent({
        "c": sorted(info.c.to_list()),
        "go": sorted(info.go.to_list()),
        "rust": sorted(info.rust.to_list()),
    }))
    return [DefaultInfo(files = depset([out]))]

expected_components = rule(
    implementation = _expected_components_impl,
    doc = "Writes a JSON file listing the external repositories, per language, that contribute code to `target`.",
    attrs = {
        "target": attr.label(aspects = [_collect_aspect], mandatory = True),
    },
)
