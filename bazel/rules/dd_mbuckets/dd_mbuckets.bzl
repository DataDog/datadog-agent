"""dd_embed_mbuckets: embed runtime.mbuckets VMA into a .dd_mbuckets ELF section."""

load("@rules_cc//cc:find_cc_toolchain.bzl", "CC_TOOLCHAIN_ATTRS", "find_cc_toolchain", "use_cc_toolchain")

# Match rules_go's strip policy, but apply it after embedding.
STRIP_AFTER_EMBEDDING = select({
    "//bazel/rules/dd_mbuckets:strip_always": True,
    "//bazel/rules/dd_mbuckets:strip_sometimes_fastbuild": True,
    "//conditions:default": False,
})

def _unstripped_input_impl(_settings, _attr):
    return {"//command_line_option:strip": "never"}

_unstripped_input = transition(
    implementation = _unstripped_input_impl,
    inputs = [],
    outputs = ["//command_line_option:strip"],
)

def _dd_embed_mbuckets_impl(ctx):
    src = ctx.file.src
    cc_toolchain = find_cc_toolchain(ctx)
    out_dir = ctx.label.name + "/"
    out = ctx.actions.declare_file(out_dir + src.basename)
    embedded = ctx.actions.declare_file(out_dir + "unstripped/" + src.basename) if ctx.attr.strip else out

    args = ctx.actions.args()
    args.add("--input", src)
    args.add("--output", embedded)
    args.add("--objcopy", cc_toolchain.objcopy_executable)

    ctx.actions.run(
        mnemonic = "DdEmbedMbuckets",
        progress_message = "Embedding .dd_mbuckets in %s" % src.short_path,
        executable = ctx.executable._embedder,
        arguments = [args],
        inputs = [src],
        tools = [cc_toolchain.all_files],
        outputs = [embedded],
    )

    if ctx.attr.strip:
        strip_args = ctx.actions.args()

        # Match dd_strip_symbols on Linux: LLVM --strip-all drops non-ALLOC metadata.
        strip_args.add_all(["--strip-debug", "--strip-unneeded", "-o", out, embedded])
        ctx.actions.run(
            mnemonic = "DdStripMbucketsBinary",
            progress_message = "Stripping %s after embedding .dd_mbuckets" % src.short_path,
            executable = cc_toolchain.strip_executable,
            arguments = [strip_args],
            inputs = [embedded],
            tools = [cc_toolchain.all_files],
            outputs = [out],
        )

    src_default = ctx.attr.src[0][DefaultInfo]
    return [
        DefaultInfo(
            files = depset([out]),
            executable = out,
            runfiles = getattr(src_default, "default_runfiles", None),
        ),
    ]

dd_embed_mbuckets = rule(
    implementation = _dd_embed_mbuckets_impl,
    doc = """Embeds the runtime.mbuckets VMA into a non-ALLOC .dd_mbuckets ELF section.

    Links the input with Bazel stripping disabled, and optionally strips the
    result after embedding. Package builds can split and strip it separately.""",
    attrs = {
        "src": attr.label(
            doc = "Linux ELF binary containing runtime.mbuckets when linked unstripped.",
            allow_single_file = True,
            cfg = _unstripped_input,
            mandatory = True,
        ),
        "strip": attr.bool(doc = "Strip the output after embedding."),
        "_allowlist_function_transition": attr.label(
            default = "@bazel_tools//tools/allowlists/function_transition_allowlist",
        ),
        "_embedder": attr.label(
            default = "//bazel/rules/dd_mbuckets/embedder",
            executable = True,
            cfg = "exec",
        ),
    } | CC_TOOLCHAIN_ATTRS,
    toolchains = use_cc_toolchain(),
    fragments = ["cpp"],
    executable = True,
)
