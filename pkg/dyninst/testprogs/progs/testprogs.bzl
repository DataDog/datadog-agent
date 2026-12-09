"""Starlark rule and macro for building pkg/dyninst/testprogs/progs across Go toolchains and Linux arches."""

load("@dyninst_go_sdks//:toolchains.bzl", _TOOLCHAINS = "TOOLCHAINS")
load("@rules_pkg//pkg:mappings.bzl", "pkg_attributes", "pkg_files", "strip_prefix")

_ARCHS = ["amd64", "arm64"]

def _dyninst_testprog_binary_impl(ctx):
    out = ctx.actions.declare_file(
        "binaries/arch={},toolchain={}/{}".format(
            ctx.attr.goarch,
            ctx.attr.toolchain_version,
            ctx.attr.prog,
        ),
    )

    go_bin = ctx.executable.go_bin
    progs_dir = ctx.file.go_mod.dirname

    direct_inputs = [ctx.file.go_mod, ctx.file.go_sum]
    args = ctx.actions.args()
    args.add("-go-bin", go_bin)
    args.add("-out", out)
    args.add("-progs-dir", progs_dir)
    args.add("-prog", ctx.attr.prog)
    args.add("-goarch", ctx.attr.goarch)
    if ctx.file.gomodcache_tar != None:
        direct_inputs.append(ctx.file.gomodcache_tar)
        args.add("-gomodcache-tar", ctx.file.gomodcache_tar)

    inputs = depset(
        direct = direct_inputs,
        transitive = [src[DefaultInfo].files for src in ctx.attr.srcs],
    )
    tools = depset(
        direct = [go_bin],
        transitive = [ctx.attr.go_sdk_files[DefaultInfo].files],
    )

    ctx.actions.run(
        executable = ctx.executable._builder,
        outputs = [out],
        inputs = inputs,
        tools = tools,
        arguments = [args],
        env = {"PATH": ""},
        mnemonic = "DyninstTestprogBuild",
        progress_message = "Building dyninst testprog {} ({}, {})".format(
            ctx.attr.prog,
            ctx.attr.goarch,
            ctx.attr.toolchain_version,
        ),
    )

    return [DefaultInfo(files = depset([out]))]

dyninst_testprog_binary = rule(
    implementation = _dyninst_testprog_binary_impl,
    attrs = {
        "go_bin": attr.label(
            allow_single_file = True,
            cfg = "exec",
            executable = True,
            mandatory = True,
        ),
        "go_mod": attr.label(
            allow_single_file = True,
            mandatory = True,
        ),
        "go_sdk_files": attr.label(
            cfg = "exec",
            mandatory = True,
        ),
        "go_sum": attr.label(
            allow_single_file = True,
            mandatory = True,
        ),
        "goarch": attr.string(
            mandatory = True,
            values = ["amd64", "arm64"],
        ),
        "gomodcache_tar": attr.label(
            allow_single_file = True,
        ),
        "prog": attr.string(
            mandatory = True,
        ),
        "srcs": attr.label_list(
            allow_files = True,
            mandatory = True,
        ),
        "toolchain_version": attr.string(
            mandatory = True,
        ),
        "_builder": attr.label(
            cfg = "exec",
            default = "//deps/dyninst_go_sdks/build_testprog",
            executable = True,
        ),
    },
)

def dyninst_testprogs_binaries(
        name,
        progs,
        gomodcache_progs = [],
        go_mod = ":go.mod",
        go_sum = ":go.sum",
        gomodcache_tar = "@dyninst_testprogs_gomodcache//:gomodcache.tar.gz",
        visibility = ["//visibility:public"]):
    """Declares the default dyninst fixture matrix and packages it in a manual pkg_files target.

    Args:
      name: Name of the public pkg_files target.
      progs: Dict mapping program directory name to list of source labels.
      gomodcache_progs: Program names that require the pre-downloaded module cache.
      go_mod: Label of the progs go.mod file.
      go_sum: Label of the progs go.sum file.
      gomodcache_tar: Label of the deterministic gomodcache.tar.gz archive.
      visibility: Visibility of the public pkg_files target.
    """
    generated_targets = []
    for prog, srcs in sorted(progs.items()):
        modcache = gomodcache_tar if prog in gomodcache_progs else None
        program_targets = []
        for arch in _ARCHS:
            for tc in _TOOLCHAINS:
                target_name = "{}_{}_{}_{}".format(name, prog, arch, tc.key)
                dyninst_testprog_binary(
                    name = target_name,
                    go_bin = tc.go_bin,
                    go_mod = go_mod,
                    go_sdk_files = tc.go_sdk_files,
                    go_sum = go_sum,
                    goarch = arch,
                    gomodcache_tar = modcache,
                    prog = prog,
                    srcs = srcs,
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
