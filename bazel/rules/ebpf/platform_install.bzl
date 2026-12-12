"""pkg_install for a payload built for a given platform.

`bazel run --platforms=X <pkg_install>` also builds the installer for X, which
cannot run on a host of another architecture. Transitioning only the payload
keeps the installer on the host.
"""

load("@rules_pkg//pkg:install.bzl", "pkg_install")
load(
    "@rules_pkg//pkg:providers.bzl",
    "PackageDirsInfo",
    "PackageFilegroupInfo",
    "PackageFilesInfo",
    "PackageSymlinkInfo",
)

_PLATFORMS = {
    "arm64": "//bazel/platforms:linux_arm64",
    "x86_64": "//bazel/platforms:linux_x86_64",
}

def _platform_transition_impl(_settings, attr):
    return {"//command_line_option:platforms": str(attr.platform)}

_platform_transition = transition(
    implementation = _platform_transition_impl,
    inputs = [],
    outputs = ["//command_line_option:platforms"],
)

def _platform_pkg_filegroup_impl(ctx):
    pkg_files = []
    pkg_dirs = []
    pkg_symlinks = []
    for src in ctx.attr.srcs:
        if PackageFilegroupInfo in src:
            fg = src[PackageFilegroupInfo]
            pkg_files.extend(fg.pkg_files)
            pkg_dirs.extend(fg.pkg_dirs)
            pkg_symlinks.extend(fg.pkg_symlinks)
        if PackageFilesInfo in src:
            pkg_files.append((src[PackageFilesInfo], src.label))
        if PackageDirsInfo in src:
            pkg_dirs.append((src[PackageDirsInfo], src.label))
        if PackageSymlinkInfo in src:
            pkg_symlinks.append((src[PackageSymlinkInfo], src.label))
    return [
        PackageFilegroupInfo(
            pkg_files = pkg_files,
            pkg_dirs = pkg_dirs,
            pkg_symlinks = pkg_symlinks,
        ),
        DefaultInfo(files = depset(transitive = [src[DefaultInfo].files for src in ctx.attr.srcs])),
    ]

platform_pkg_filegroup = rule(
    implementation = _platform_pkg_filegroup_impl,
    attrs = {
        "srcs": attr.label_list(
            mandatory = True,
            providers = [
                [PackageFilesInfo],
                [PackageFilegroupInfo],
                [PackageDirsInfo],
                [PackageSymlinkInfo],
            ],
            cfg = _platform_transition,
            doc = "rules_pkg packaging targets, built for `platform`.",
        ),
        "platform": attr.label(
            mandatory = True,
            providers = [platform_common.PlatformInfo],
            doc = "Platform the srcs are built for.",
        ),
    },
    doc = "Re-exports rules_pkg packaging targets built for another platform.",
)

def ebpf_pkg_install(name, srcs, **kwargs):
    """Declares a pkg_install of `srcs`, plus `name`_<cpu> installs of it for each supported target CPU.

    The per-CPU installs are manual, so wildcard builds skip them; they are staged on request only.

    Args:
      name: name of the native install, and prefix of the per-CPU ones.
      srcs: rules_pkg targets to install.
      **kwargs: forwarded to pkg_install.
    """
    pkg_install(name = name, srcs = srcs, **kwargs)
    for cpu, platform in _PLATFORMS.items():
        platform_pkg_filegroup(
            name = "{}_{}_payload".format(name, cpu),
            srcs = srcs,
            platform = platform,
            tags = ["manual"],
            visibility = ["//visibility:private"],
        )
        pkg_install(
            name = "{}_{}".format(name, cpu),
            srcs = [":{}_{}_payload".format(name, cpu)],
            tags = ["manual"],
            **kwargs
        )
