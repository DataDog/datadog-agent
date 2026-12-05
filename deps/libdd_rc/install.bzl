"""pkg_install of the rc-x509 build inputs, plus one per target platform.

Modelled on ebpf_pkg_install (bazel/rules/ebpf/platform_install.bzl): the
native install builds for the host, and the per-platform ones transition only
the library, so the installer itself still runs on the host.
"""

load("@bazel_lib//lib:transitions.bzl", "platform_transition_filegroup")
load("@rules_pkg//pkg:install.bzl", "pkg_install")
load("@rules_pkg//pkg:mappings.bzl", "pkg_files")

# Keep in sync with RC_X509_INSTALL_PLATFORMS in tasks/agent.py.
_PLATFORMS = {
    "linux_arm64": "@@//bazel/platforms:linux_arm64",
    "linux_x86_64": "@@//bazel/platforms:linux_x86_64",
    "macos_arm64": "@@//bazel/platforms:macos_arm64",
    "macos_x86_64": "@@//bazel/platforms:macos_x86_64",
    "windows_x86_64": "@@//bazel/platforms:windows_x86_64",
}

def rc_x509_ffi_pkg_install(name, headers, library, **kwargs):
    """Declares a pkg_install of `headers` and `library`, plus `name`_<platform> installs for each supported target platform.

    The library is installed under lib/. The per-platform installs are manual,
    so wildcard builds skip them; they are staged on request only.

    Args:
      name: name of the native install, and prefix of the per-platform ones.
      headers: pkg_files of the headers to install.
      library: the static library to install under lib/.
      **kwargs: forwarded to pkg_install.
    """
    pkg_files(
        name = name + "_library",
        srcs = [library],
        prefix = "lib",
        tags = ["manual"],
        visibility = ["//visibility:private"],
    )
    pkg_install(name = name, srcs = [headers, ":{}_library".format(name)], **kwargs)
    for platform, target_platform in _PLATFORMS.items():
        platform_transition_filegroup(
            name = "{}_{}_library_transitioned".format(name, platform),
            srcs = [library],
            tags = ["manual"],
            target_platform = target_platform,
            visibility = ["//visibility:private"],
        )
        pkg_files(
            name = "{}_{}_library".format(name, platform),
            srcs = [":{}_{}_library_transitioned".format(name, platform)],
            prefix = "lib",
            tags = ["manual"],
            visibility = ["//visibility:private"],
        )
        pkg_install(
            name = "{}_{}".format(name, platform),
            srcs = [headers, ":{}_{}_library".format(name, platform)],
            tags = ["manual"],
            **kwargs
        )
