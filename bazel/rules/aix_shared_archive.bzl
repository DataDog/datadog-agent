"""aix_shared_archive: wraps an XCOFF shared library into an AIX archive to link against."""

load("@rules_cc//cc:defs.bzl", "CcInfo", "cc_common")
load("@rules_cc//cc:find_cc_toolchain.bzl", "CC_TOOLCHAIN_ATTRS", "find_cc_toolchain", "use_cc_toolchain")
load("@rules_cc//cc/common:cc_shared_library_info.bzl", "CcSharedLibraryInfo")

_MEMBER = "shr_64.o"

def _libname(shared):
    name = shared.basename
    if not name.startswith("lib") or not name.endswith(".so"):
        fail("Expected a lib<name>.so shared library, got `{}`".format(name))
    return name[len("lib"):-len(".so")]

def _aix_shared_archive_impl(ctx):
    cc_toolchain = find_cc_toolchain(ctx)
    shared = ctx.file.input
    libname = _libname(shared)

    member = ctx.actions.declare_file("{}_member/{}".format(ctx.label.name, _MEMBER))
    ctx.actions.symlink(output = member, target_file = shared)

    archive = ctx.actions.declare_file("{}/lib{}.a".format(ctx.label.name, libname))
    ctx.actions.run(
        executable = cc_toolchain.ar_executable,
        arguments = ["-X64", "Drc", archive.path, member.path],
        inputs = depset([member], transitive = [cc_toolchain.all_files]),
        outputs = [archive],
        mnemonic = "AixSharedArchive",
        progress_message = "Archiving %{label}",
        toolchain = None,
    )

    linker_input = cc_common.create_linker_input(
        owner = ctx.label,
        user_link_flags = depset(["-L" + archive.dirname, "-l" + libname]),
        additional_inputs = depset([archive]),
    )
    providers = [
        DefaultInfo(files = depset([archive])),
        CcInfo(linking_context = cc_common.create_linking_context(linker_inputs = depset([linker_input]))),
    ]
    if CcSharedLibraryInfo in ctx.attr.input:
        shared_info = ctx.attr.input[CcSharedLibraryInfo]
        providers.append(CcSharedLibraryInfo(
            dynamic_deps = shared_info.dynamic_deps,
            exports = shared_info.exports,
            link_once_static_libs = shared_info.link_once_static_libs,
            linker_input = linker_input,
        ))
    return providers

aix_shared_archive = rule(
    implementation = _aix_shared_archive_impl,
    doc = """
        Wraps an XCOFF shared library lib<name>.so into lib<name>.a, with the library as its
        shr_64.o member, and links against it with -L<dir> -l<name>.

        On AIX, Go's cgo only accepts imports from archive members ("lib.a/member.o"), and
        the loader treats lib<name>.so and lib<name>.a(shr_64.o) as different modules. Every
        consumer of the library (cgo, and other shared libraries loaded in the same process)
        must therefore link against the archive.

        Provides CcInfo, for go_library cdeps and cc deps, and, when the input provides it,
        CcSharedLibraryInfo, for cc_shared_library dynamic_deps.
    """,
    attrs = {
        "input": attr.label(
            doc = "The lib<name>.so shared library to wrap",
            allow_single_file = [".so"],
            mandatory = True,
        ),
    } | CC_TOOLCHAIN_ATTRS,
    toolchains = use_cc_toolchain(),
    fragments = ["cpp"],
)
