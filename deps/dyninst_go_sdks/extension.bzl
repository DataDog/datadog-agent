"""Derive the dyninst fixture matrix and its SDK repositories from one manifest."""

load("@rules_go//go:deps.bzl", "go_download_sdk")

_MANIFEST = Label("//pkg/dyninst/testprogs:toolchains.json")
_ARCHS = ["amd64", "arm64"]

def _matrix_repo_impl(rctx):
    # The SDK repos and this hub share the extension's repository mapping.
    aliases = ["package(default_visibility = [\"//visibility:public\"])\n"]
    toolchains = []
    for version in rctx.attr.versions:
        key = version.replace(".", "_")
        toolchains.append("struct(version = {version}, key = {key}, go_bin = Label({bin}), go_sdk_files = Label({files}))".format(
            version = repr(version),
            key = repr(key),
            bin = repr(":" + key + "_bin"),
            files = repr(":" + key + "_files"),
        ))
        for suffix, target in [("bin", "bin/go"), ("files", "files")]:
            aliases.append("""alias(
    name = {name},
    actual = select({{
        "@platforms//cpu:aarch64": "@dyninst_go_sdk_{key}_linux_arm64//:{target}",
        "@platforms//cpu:x86_64": "@dyninst_go_sdk_{key}_linux_amd64//:{target}",
    }}, no_match_error = "dyninst Go SDKs require Linux x86_64 or arm64"),
    tags = ["manual"],
    target_compatible_with = ["@platforms//os:linux"],
)
""".format(name = repr(key + "_" + suffix), key = key, target = target))
    rctx.file("BUILD.bazel", "\n".join(aliases))
    rctx.file("toolchains.bzl", "TOOLCHAINS = [\n    " + ",\n    ".join(toolchains) + ",\n]\n")

_matrix_repo = repository_rule(
    implementation = _matrix_repo_impl,
    attrs = {"versions": attr.string_list(mandatory = True)},
)

def _dyninst_go_sdks_impl(mctx):
    entries = json.decode(mctx.read(_MANIFEST))
    versions = []
    seen = {}
    for entry in entries:
        version = entry["version"]
        if not version.startswith("go1.") or version in seen:
            fail("Invalid or duplicate dyninst toolchain: " + version)
        seen[version] = True
        if not entry["default"]:
            continue
        versions.append(version)
        key = version.replace(".", "_")
        for arch in _ARCHS:
            go_download_sdk(
                name = "dyninst_go_sdk_{}_linux_{}".format(key, arch),
                goarch = arch,
                goos = "linux",
                register_toolchains = False,
                version = version.removeprefix("go"),
            )
    if not versions:
        fail("The dyninst default toolchain matrix must not be empty")
    _matrix_repo(name = "dyninst_go_sdks", versions = versions)
    return mctx.extension_metadata(
        root_module_direct_deps = ["dyninst_go_sdks"],
        root_module_direct_dev_deps = [],
        reproducible = True,
    )

dyninst_go_sdks = module_extension(implementation = _dyninst_go_sdks_impl)
