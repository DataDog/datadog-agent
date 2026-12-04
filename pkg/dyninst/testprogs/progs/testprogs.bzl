"""Starlark rule and macro for building pkg/dyninst/testprogs/progs across Go toolchains and Linux arches."""

load("@rules_pkg//pkg:mappings.bzl", "pkg_attributes", "pkg_files", "strip_prefix")

_TOOLCHAINS = [
    struct(
        version = "go1.23.11",
        key = "go1_23_11",
        go_bin = "//deps/dyninst_go_sdks:go1_23_11_bin",
        go_sdk_files = "//deps/dyninst_go_sdks:go1_23_11_files",
    ),
    struct(
        version = "go1.24.3",
        key = "go1_24_3",
        go_bin = "//deps/dyninst_go_sdks:go1_24_3_bin",
        go_sdk_files = "//deps/dyninst_go_sdks:go1_24_3_files",
    ),
    struct(
        version = "go1.25.0",
        key = "go1_25_0",
        go_bin = "//deps/dyninst_go_sdks:go1_25_0_bin",
        go_sdk_files = "//deps/dyninst_go_sdks:go1_25_0_files",
    ),
    struct(
        version = "go1.26rc1",
        key = "go1_26rc1",
        go_bin = "//deps/dyninst_go_sdks:go1_26rc1_bin",
        go_sdk_files = "//deps/dyninst_go_sdks:go1_26rc1_files",
    ),
    struct(
        version = "go1.27.3",
        key = "go1_27_3",
        go_bin = "//deps/dyninst_go_sdks:go1_27_3_bin",
        go_sdk_files = "//deps/dyninst_go_sdks:go1_27_3_files",
    ),
]

_ARCHS = ["amd64", "arm64"]

# Linux-only POSIX /bin/sh action (no bashisms): cmd/go requires absolute
# GOROOT, GOCACHE, GOMODCACHE, and -o paths resolved from $PWD at execution
# time, and external-module programs unpack gomodcache.tar into a per-action
# scratch directory.
_BUILD_SCRIPT = """
set -eu
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
ABS_GOROOT="$PWD/$1"
ABS_OUT="$PWD/$2"
PROGS_DIR="$3"
PROG="$4"
GOARCH="$5"
MODCACHE_TAR="${6:-}"
mkdir -p "$WORK/gocache" "$WORK/gomodcache" "$WORK/gopath" "$WORK/home"
if [ -n "$MODCACHE_TAR" ]; then
    tar -xzf "$PWD/$MODCACHE_TAR" -C "$WORK/gomodcache"
fi
export GOROOT="$ABS_GOROOT"
export GOCACHE="$WORK/gocache"
export GOMODCACHE="$WORK/gomodcache"
export GOPATH="$WORK/gopath"
export HOME="$WORK/home"
export CGO_ENABLED=0
export GOOS=linux
export GOARCH="$GOARCH"
export GOTOOLCHAIN=local
export GOWORK=off
export GOPROXY=off
"$ABS_GOROOT/bin/go" build \\
    -C "$PROGS_DIR" \\
    -o "$ABS_OUT" \\
    -trimpath \\
    -buildvcs=false \\
    -mod=readonly \\
    -tags test,bpf \\
    "-ldflags=-extldflags '-static'" \\
    "./$PROG"
"""

def _dyninst_testprog_binary_impl(ctx):
    out = ctx.actions.declare_file(
        "binaries/arch={},toolchain={}/{}".format(
            ctx.attr.goarch,
            ctx.attr.toolchain_version,
            ctx.attr.prog,
        ),
    )

    go_bin = ctx.executable.go_bin
    goroot_rel = go_bin.dirname.rsplit("/", 1)[0]
    progs_dir = ctx.file.go_mod.dirname

    direct_inputs = [ctx.file.go_mod, ctx.file.go_sum]
    args = ctx.actions.args()
    args.add(goroot_rel)
    args.add(out)
    args.add(progs_dir)
    args.add(ctx.attr.prog)
    args.add(ctx.attr.goarch)
    if ctx.file.gomodcache_tar != None:
        direct_inputs.append(ctx.file.gomodcache_tar)
        args.add(ctx.file.gomodcache_tar)

    inputs = depset(
        direct = direct_inputs,
        transitive = [src[DefaultInfo].files for src in ctx.attr.srcs],
    )
    tools = depset(
        direct = [go_bin],
        transitive = [ctx.attr.go_sdk_files[DefaultInfo].files],
    )

    ctx.actions.run_shell(
        outputs = [out],
        inputs = inputs,
        tools = tools,
        arguments = [args],
        command = _BUILD_SCRIPT,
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
    """Declares 80 manual dyninst testprog build targets and packages them in a manual pkg_files target.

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
                    target_compatible_with = ["@platforms//os:linux"],
                    toolchain_version = tc.version,
                    visibility = ["//visibility:private"],
                )
                generated_targets.append(":" + target_name)

    pkg_files(
        name = name,
        srcs = generated_targets,
        attributes = pkg_attributes(mode = "0755"),
        strip_prefix = strip_prefix.from_pkg(),
        tags = ["manual"],
        target_compatible_with = ["@platforms//os:linux"],
        visibility = visibility,
    )
