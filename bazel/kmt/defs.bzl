"""Rules and macros for packaging Kernel Matrix Testing (KMT) test bundles."""

load("@bazel_skylib//rules:common_settings.bzl", "BuildSettingInfo")
load("@rules_pkg//pkg:install.bzl", "pkg_install")
load("@rules_pkg//pkg:mappings.bzl", "pkg_attributes", "pkg_filegroup", "pkg_files", "strip_prefix")
load("@rules_pkg//pkg:providers.bzl", "PackageFilegroupInfo", "PackageFilesInfo")
load("@rules_pkg//pkg:tar.bzl", "pkg_tar")
load("//bazel/rules/ebpf:platform_install.bzl", "platform_pkg_filegroup")

_MODULE_PREFIX = "github.com/DataDog/datadog-agent/"

_PLATFORMS = {
    "arm64": "//bazel/platforms:linux_arm64",
    "x86_64": "//bazel/platforms:linux_x86_64",
}

_EXECUTABLE_TESTDATA_BASENAMES = {
    "heavy-sample": True,
    "libssl.so.amd64": True,
    "libssl.so.arm64": True,
    "pclntab_fixture": True,
}

def _is_executable_testdata(f):
    return (
        f.short_path.endswith(".sh") or
        f.short_path.endswith(".py") or
        f.basename in _EXECUTABLE_TESTDATA_BASENAMES
    )

def _kmt_testsuite_files_impl(ctx):
    exe = ctx.executable.test_target
    dest_prefix = ctx.attr.dest_prefix.rstrip("/")
    return [
        PackageFilegroupInfo(
            pkg_files = [
                (
                    PackageFilesInfo(
                        dest_src_map = {dest_prefix + "/testsuite": exe},
                        attributes = {"mode": "0755"},
                    ),
                    ctx.label,
                ),
            ],
            pkg_dirs = [],
            pkg_symlinks = [],
        ),
        DefaultInfo(files = depset(direct = [exe])),
    ]

kmt_testsuite_files = rule(
    implementation = _kmt_testsuite_files_impl,
    attrs = {
        "test_target": attr.label(
            mandatory = True,
            executable = True,
            cfg = "target",
            doc = "Go test target whose executable is staged as `testsuite`.",
        ),
        "dest_prefix": attr.string(
            mandatory = True,
            doc = "Destination directory prefix inside the KMT bundle.",
        ),
    },
    doc = "Stages a go_test binary as `<dest_prefix>/testsuite`.",
)

_KmtTestdataInfo = provider(
    doc = "Direct on-disk testdata files split by tracked executable mode.",
    fields = {
        "data_files": "depset[File]: non-executable (0644) testdata files.",
        "exec_files": "depset[File]: executable (0755) testdata files.",
    },
)

def _kmt_testdata_aspect_impl(target, ctx):
    if ctx.rule.kind == "filegroup":
        raw_files = getattr(ctx.rule.files, "srcs", [])
    else:
        td_prefix = target.label.package + "/testdata/"
        raw_files = [
            f
            for f in getattr(ctx.rule.files, "data", [])
            if f.short_path.startswith(td_prefix)
        ]

    data_files = []
    exec_files = []
    for f in raw_files:
        if _is_executable_testdata(f):
            exec_files.append(f)
        else:
            data_files.append(f)

    return [
        _KmtTestdataInfo(
            data_files = depset(direct = data_files),
            exec_files = depset(direct = exec_files),
        ),
    ]

_kmt_testdata_aspect = aspect(implementation = _kmt_testdata_aspect_impl)

def _kmt_testdata_split_impl(ctx):
    all_targets = ctx.attr.shared_testdata + ctx.attr.test_targets
    return [
        OutputGroupInfo(
            data = depset(transitive = [t[_KmtTestdataInfo].data_files for t in all_targets]),
            exec = depset(transitive = [t[_KmtTestdataInfo].exec_files for t in all_targets]),
        ),
    ]

_kmt_testdata_split = rule(
    implementation = _kmt_testdata_split_impl,
    attrs = {
        "test_targets": attr.label_list(
            aspects = [_kmt_testdata_aspect],
            doc = "Go test targets whose direct package-local testdata is staged.",
        ),
        "shared_testdata": attr.label_list(
            aspects = [_kmt_testdata_aspect],
            doc = "Explicit testdata filegroups staged unconditionally.",
        ),
    },
    doc = "Collects direct testdata files into 0644/0755 output groups without flattening runfiles.",
)

def kmt_sysprobe_testdata(name, test_targets, shared_testdata = []):
    """Stages all system-probe testdata fixtures via pkg_files, preserving tracked modes.

    Args:
      name: Name of the resulting pkg_filegroup target.
      test_targets: Canonical Go test targets whose direct package-local testdata is staged.
      shared_testdata: Explicit shared testdata filegroups (testutils and multi-package fixtures).
    """
    split_name = "_{}_split".format(name)
    data_fg = "_{}_data_fg".format(name)
    exec_fg = "_{}_exec_fg".format(name)
    data_pkg = "_{}_data".format(name)
    exec_pkg = "_{}_exec".format(name)

    _kmt_testdata_split(
        name = split_name,
        shared_testdata = shared_testdata,
        tags = ["manual"],
        test_targets = test_targets,
        testonly = True,
    )
    native.filegroup(
        name = data_fg,
        srcs = [":" + split_name],
        output_group = "data",
        tags = ["manual"],
        testonly = True,
    )
    native.filegroup(
        name = exec_fg,
        srcs = [":" + split_name],
        output_group = "exec",
        tags = ["manual"],
        testonly = True,
    )
    pkg_files(
        name = data_pkg,
        srcs = [":" + data_fg],
        attributes = pkg_attributes(mode = "0644"),
        prefix = "opt/system-probe-tests",
        strip_prefix = strip_prefix.from_root(""),
        tags = ["manual"],
        testonly = True,
    )
    pkg_files(
        name = exec_pkg,
        srcs = [":" + exec_fg],
        attributes = pkg_attributes(mode = "0755"),
        prefix = "opt/system-probe-tests",
        strip_prefix = strip_prefix.from_root(""),
        tags = ["manual"],
        testonly = True,
    )
    pkg_filegroup(
        name = name,
        srcs = [
            ":" + data_pkg,
            ":" + exec_pkg,
        ],
        tags = ["manual"],
        testonly = True,
    )

def _matches_package_filter(pkg, raw_filter):
    norm = raw_filter.strip().removeprefix(_MODULE_PREFIX).removeprefix("./").rstrip("/")
    if norm == "...":
        return True
    if norm.endswith("/..."):
        prefix = norm.removesuffix("/...")
        return pkg == prefix or pkg.startswith(prefix + "/")
    return pkg == norm

def _kmt_select_testsuites_impl(ctx):
    raw_filters = [f.strip() for f in ctx.attr._packages[BuildSettingInfo].value if f.strip()]
    if not raw_filters:
        selected = list(ctx.attr.testsuites.keys())
    else:
        matched_by_filter = {flt: False for flt in raw_filters}
        selected = []
        for target, pkg in ctx.attr.testsuites.items():
            hit = False
            for flt in raw_filters:
                if _matches_package_filter(pkg, flt):
                    matched_by_filter[flt] = True
                    hit = True
            if hit:
                selected.append(target)
        unmatched = [flt for flt, ok in matched_by_filter.items() if not ok]
        if unmatched:
            fail(
                "Package filter(s) {} matched no KMT system-probe test target in //bazel/kmt:SYSPROBE_TEST_TARGETS".format(
                    ", ".join(unmatched),
                ),
            )

    pkg_files = []
    pkg_dirs = []
    pkg_symlinks = []
    file_depsets = []
    for src in selected:
        fg = src[PackageFilegroupInfo]
        pkg_files.extend(fg.pkg_files)
        pkg_dirs.extend(fg.pkg_dirs)
        pkg_symlinks.extend(fg.pkg_symlinks)
        file_depsets.append(src[DefaultInfo].files)

    return [
        PackageFilegroupInfo(
            pkg_files = pkg_files,
            pkg_dirs = pkg_dirs,
            pkg_symlinks = pkg_symlinks,
        ),
        DefaultInfo(files = depset(transitive = file_depsets)),
    ]

_kmt_select_testsuites = rule(
    implementation = _kmt_select_testsuites_impl,
    attrs = {
        "testsuites": attr.label_keyed_string_dict(
            mandatory = True,
            providers = [PackageFilegroupInfo],
            doc = "Map of kmt_testsuite_files target to its Go package path.",
        ),
        "_packages": attr.label(
            default = "//bazel/kmt:packages",
            providers = [BuildSettingInfo],
        ),
    },
    doc = "Selects kmt_testsuite_files targets matching //bazel/kmt:packages (or all when empty).",
)

def kmt_sysprobe_testsuites(name, targets):
    """Declares a kmt_testsuite_files target per test target and exposes a filterable bundle.

    Args:
      name: Name of the resulting filterable PackageFilegroupInfo target.
      targets: List of canonical Go test target labels.
    """
    testsuites = {}
    for target in targets:
        pkg = target.split(":")[0].removeprefix("//")
        ts_name = "sysprobe_testsuite_" + pkg.replace("/", "_")
        kmt_testsuite_files(
            name = ts_name,
            dest_prefix = "opt/system-probe-tests/" + pkg,
            tags = ["manual"],
            test_target = target,
            testonly = True,
        )
        testsuites[":" + ts_name] = pkg

    _kmt_select_testsuites(
        name = name,
        tags = ["manual"],
        testonly = True,
        testsuites = testsuites,
    )

def kmt_bundle_targets(
        name,
        srcs,
        install_prefix,
        tar_prefix = None,
        native_only_srcs = [],
        testonly = True):
    """Declares per-arch manual pkg_install and optional pkg_tar targets for a KMT bundle.

    Args:
      name: Base name for internal per-arch payload transition targets.
      srcs: rules_pkg targets comprising the bundle.
      install_prefix: Prefix for `<install_prefix>_{x86_64,arm64}` pkg_install targets.
      tar_prefix: Optional prefix for `<tar_prefix>_tar` and `<tar_prefix>_tar_{x86_64,arm64}`.
      native_only_srcs: Extra rules_pkg targets added only to the native (untransitioned) `<tar_prefix>_tar`.
      testonly: Whether generated targets are testonly.
    """
    if tar_prefix:
        pkg_tar(
            name = "{}_tar".format(tar_prefix),
            srcs = srcs + native_only_srcs,
            extension = "tar.gz",
            owner = "0.0",
            tags = ["manual"],
            target_compatible_with = ["@platforms//os:linux"],
            testonly = testonly,
        )
    for cpu, platform in _PLATFORMS.items():
        payload_name = "_{}_{}_payload".format(name, cpu)
        platform_pkg_filegroup(
            name = payload_name,
            platform = platform,
            srcs = srcs,
            tags = ["manual"],
            target_compatible_with = ["@platforms//os:linux"],
            testonly = testonly,
            visibility = ["//visibility:private"],
        )
        pkg_install(
            name = "{}_{}".format(install_prefix, cpu),
            srcs = [":" + payload_name],
            tags = ["manual"],
            testonly = testonly,
        )
        if tar_prefix:
            pkg_tar(
                name = "{}_tar_{}".format(tar_prefix, cpu),
                srcs = [":" + payload_name],
                extension = "tar.gz",
                owner = "0.0",
                tags = ["manual"],
                testonly = testonly,
            )
