"""Rules for installing integrations and their dependencies."""

load("@bazel_skylib//rules:common_settings.bzl", "BuildSettingInfo")
load("@cpython_versions//:constants.bzl", "PYTHON_MAJOR_MINOR")
load("@rules_pkg//pkg:providers.bzl", "PackageFilesInfo")

def _pyproject_wheel_impl(ctx):
    # The output of the rule is a directory containing the wheel.
    # This avoids having to figure out the appropriate wheel name that the build will produce.
    output = ctx.attr.output or ctx.attr.name
    wheel_dir = ctx.actions.declare_directory(output)

    inputs = depset(ctx.files.srcs + [ctx.file.pyproject])

    args = ctx.actions.args()
    args.add("--src", ctx.file.pyproject.dirname)
    args.add("--output-dir", wheel_dir.path)
    args.add_all(ctx.attr.exclude, before_each = "--exclude")

    ctx.actions.run(
        mnemonic = "BuildPythonWheel",
        inputs = inputs,
        outputs = [wheel_dir],
        executable = ctx.executable._builder,
        arguments = [args],
        progress_message = "Building Python wheel for %{label}",
    )

    return DefaultInfo(files = depset([wheel_dir]))

def _install_wheels_impl(ctx):
    output = ctx.attr.output or ctx.attr.name
    runtime_dir = ctx.actions.declare_directory(output + "_runtime")
    bin_dir = ctx.actions.declare_directory(output + "_bin")
    manifest = ctx.actions.declare_file(output + "_manifest.txt")

    args = ctx.actions.args()
    install_dir = ctx.attr.install_dir[BuildSettingInfo].value.rstrip("/")
    script_interpreter = install_dir + "/" + ctx.attr.script_interpreter_relative_path.lstrip("/")
    platform = "windows" if _is_windows_target(ctx) else "posix"

    args.add("--runtime-output", runtime_dir.path)
    args.add("--bin-output", bin_dir.path)
    args.add("--manifest-output", manifest.path)
    args.add("--entrypoints-dirname", ctx.attr.entrypoints_dirname)
    args.add("--python-version", ctx.attr.python_version)
    args.add("--interpreter", script_interpreter)
    args.add("--platform", platform)
    if ctx.file.duplicates:
        args.add("--duplicates", ctx.file.duplicates)
    args.add_all(ctx.files.srcs)
    args.use_param_file("@%s", use_always = True)
    args.set_param_file_format("multiline")

    ctx.actions.run(
        mnemonic = "InstallPythonWheels",
        inputs = ctx.files.srcs + ctx.files.duplicates,
        outputs = [runtime_dir, bin_dir, manifest],
        executable = ctx.executable._installer,
        arguments = [args],
        progress_message = "Installing Python wheels for %{label}",
    )

    return [
        DefaultInfo(
            files = depset([runtime_dir, bin_dir]),
        ),
        OutputGroupInfo(
            runtime = depset([runtime_dir]),
            bin = depset([bin_dir]),
            manifest = depset([manifest]),
        ),
    ]

def _pkg_installed_manifest_impl(ctx):
    manifest = ctx.attr.src[OutputGroupInfo].manifest.to_list()[0]
    dests = [dest for dest, src in ctx.attr.runtime_files[PackageFilesInfo].dest_src_map.items() if src.is_directory]
    if len(dests) != 1:
        fail("%s must map exactly one directory, found %d" % (ctx.attr.runtime_files.label, len(dests)))
    runtime_dest = dests[0]
    out = ctx.outputs.out

    args = ctx.actions.args()
    args.add("--manifest", manifest)
    args.add("--prefix", "./" + runtime_dest)
    args.add("--output", out)

    ctx.actions.run(
        mnemonic = "PkgInstalledManifest",
        inputs = [manifest],
        outputs = [out],
        executable = ctx.executable._prefixer,
        arguments = [args],
        progress_message = "Writing installed files manifest for %{label}",
    )

    return [
        PackageFilesInfo(
            dest_src_map = {runtime_dest + "/" + out.basename: out},
            attributes = {"mode": "0644"},
        ),
        DefaultInfo(files = depset([out])),
    ]

def _is_windows_target(ctx):
    return ctx.target_platform_has_constraint(ctx.attr._windows_constraint[platform_common.ConstraintValueInfo])

_DEPENDENCY_WHEELS_REPOS = {
    Label("//:linux_x86_64"): "@integration_dependency_wheels_linux_x86_64",
    Label("//:linux_arm64"): "@integration_dependency_wheels_linux_aarch64",
    Label("//:macos_x86_64"): "@integration_dependency_wheels_macos_x86_64",
    Label("//:macos_arm64"): "@integration_dependency_wheels_macos_aarch64",
    Label("//:windows_x86_64"): "@integration_dependency_wheels_windows_x86_64",
}

def _dependency_wheels_select(target, as_list):
    return select(
        {
            setting: [Label(repo + "//:" + target)] if as_list else Label(repo + "//:" + target)
            for setting, repo in _DEPENDENCY_WHEELS_REPOS.items()
        },
        no_match_error = "No integration dependency lockfile repo is configured for this target platform.",
    )

def dependency_wheels():
    return _dependency_wheels_select("dependency_wheels", as_list = True)

def dependency_wheels_duplicates():
    return _dependency_wheels_select("duplicate_libs.json", as_list = False)

def dependency_wheels_links():
    return _dependency_wheels_select("duplicate_lib_links", as_list = True)

pyproject_wheel = rule(
    implementation = _pyproject_wheel_impl,
    attrs = {
        "srcs": attr.label_list(allow_files = True, mandatory = True),
        "pyproject": attr.label(
            allow_single_file = True,
            mandatory = True,
            doc = "Acts as an anchor to reference the source directory",
        ),
        "output": attr.string(
            doc = "Name of the output wheel directory. Defaults to the rule name.",
        ),
        "exclude": attr.string_list(
            doc = "Additional hatchling wheel-target exclusion patterns to apply while building the wheel.",
        ),
        "_builder": attr.label(
            default = ":build_wheel_tool",
            executable = True,
            cfg = "exec",
            doc = "Executable target for the wheel build frontend.",
        ),
    },
    doc = "Builds a wheel from a pyproject.toml-based, hatchling-built Python source package.",
)

install_wheels = rule(
    implementation = _install_wheels_impl,
    attrs = {
        "srcs": attr.label_list(allow_files = [".whl"]),
        "duplicates": attr.label(
            allow_single_file = [".json"],
            doc = """JSON object mapping installed files, relative to the runtime output, to the identical
            file they duplicate, relative to their directory. Those files are removed after installation
            and expected to be shipped as symlinks instead.""",
        ),
        "output": attr.string(
            doc = "Name of the output directory. Defaults to the rule name.",
        ),
        "entrypoints_dirname": attr.string(
            mandatory = True,
            doc = """Folder name where entry points are to be installed.
            This is used so that relative paths to them on RECORD entries are accurate.
            """,
        ),
        "python_version": attr.string(
            default = PYTHON_MAJOR_MINOR,
            doc = "Target Python major.minor version, used to compute the site-packages path.",
        ),
        "install_dir": attr.label(
            default = Label("//:install_dir"),
        ),
        "script_interpreter_relative_path": attr.string(
            mandatory = True,
            doc = "Interpreter path relative to `install_dir`.",
        ),
        "_installer": attr.label(
            default = ":install_wheels_tool",
            executable = True,
            cfg = "exec",
            doc = "Executable target for the wheel installation tool.",
        ),
        "_windows_constraint": attr.label(default = "@platforms//os:windows"),
    },
    doc = "Installs the wheels given in `srcs` into the Agent embedded Python layout.",
)

pkg_installed_manifest = rule(
    implementation = _pkg_installed_manifest_impl,
    attrs = {
        "src": attr.label(
            providers = [OutputGroupInfo],
            mandatory = True,
            doc = "`install_wheels` target providing the `manifest` output group.",
        ),
        "runtime_files": attr.label(
            providers = [PackageFilesInfo],
            mandatory = True,
            doc = "Package mapping of the runtime directory, used to resolve its install path. Must map exactly one directory.",
        ),
        "out": attr.output(
            mandatory = True,
            doc = "Output manifest file. Its basename is also the installed name, next to the runtime directory content.",
        ),
        "_prefixer": attr.label(
            default = ":prefix_manifest_tool",
            executable = True,
            cfg = "exec",
        ),
    },
    doc = """Writes the list of files installed by the package for the `src` runtime, prefixed with its install path.

    Provides `PackageFilesInfo` installing the list in the runtime install directory.
    """,
)
