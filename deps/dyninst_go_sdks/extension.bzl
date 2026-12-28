"""Derive the dyninst fixture matrix and named, pinned Go toolchains from one manifest."""

load("@rules_go//go/private:sdk.bzl", "fetch_sdks_by_version", "go_download_sdk_rule")  # buildifier: disable=bzl-visibility
load(":toolchains.bzl", "parse_toolchains", "select_toolchains")

_MANIFEST = Label("//pkg/dyninst/testprogs:toolchains.json")
_HOST_PLATFORMS = ["linux_amd64", "linux_arm64", "darwin_amd64", "darwin_arm64"]

def _matrix_repo_impl(rctx):
    build = ["""package(default_visibility = ["//visibility:public"])

exports_files(["toolchains.json"])
"""]
    toolchains = []
    for version in rctx.attr.versions:
        key = version.replace(".", "_")
        sdk_name = "dyninst_" + key
        toolchains.append("struct(version = {version}, key = {key}, sdk_name = {sdk_name})".format(
            version = repr(version),
            key = repr(key),
            sdk_name = repr(sdk_name),
        ))

        # Unlike declare_bazel_toolchains, never match an empty sdk_name: these
        # SDKs must not become fallback compilers for the Agent or build tools.
        build.append("""config_setting(
    name = {name},
    flag_values = {{"@rules_go//go/toolchain:sdk_name": {sdk_name}}},
)
""".format(name = repr(key + "_selected"), sdk_name = repr(sdk_name)))
        for platform in _HOST_PLATFORMS:
            goos, goarch = platform.split("_")
            for arch in ["amd64", "arm64"]:
                build.append("""toolchain(
    name = {name},
    toolchain_type = "@rules_go//go:toolchain",
    exec_compatible_with = [{exec_os}, {exec_cpu}],
    target_compatible_with = ["@platforms//os:linux", {target_cpu}],
    target_settings = [{selected}],
    toolchain = {implementation},
)
""".format(
                    name = repr("{}_{}_linux_{}".format(key, platform, arch)),
                    exec_os = repr("@platforms//os:" + ("macos" if goos == "darwin" else goos)),
                    exec_cpu = repr("@platforms//cpu:" + ("aarch64" if goarch == "arm64" else "x86_64")),
                    target_cpu = repr("@platforms//cpu:" + ("aarch64" if arch == "arm64" else "x86_64")),
                    selected = repr(":" + key + "_selected"),
                    implementation = repr("@dyninst_go_sdk_{}_{}//:go_linux_{}-impl".format(key, platform, arch)),
                ))
    rctx.file("BUILD.bazel", "\n".join(build))
    rctx.file("toolchains.bzl", "TOOLCHAINS = [\n    " + ",\n    ".join(toolchains) + ",\n]\n")
    rctx.file("toolchains.json", rctx.attr.manifest)

_matrix_repo = repository_rule(
    implementation = _matrix_repo_impl,
    attrs = {
        "manifest": attr.string(mandatory = True),
        "versions": attr.string_list(mandatory = True),
    },
)

def _dyninst_go_sdks_impl(mctx):
    manifest = mctx.read(_MANIFEST)
    entries = parse_toolchains(manifest)
    versions = select_toolchains(entries, mctx.getenv("DYNINST_GO_TOOLCHAINS", ""))

    # Pin every manifest version, including optional ones, independently of the
    # selected matrix. One-off overrides may fetch SDKs but must not persist pins.
    manifest_versions = {entry["version"]: True for entry in entries}
    pinned = mctx.facts.get("sdks", {})
    facts = {}
    resolved = {}
    release_metadata = None
    for version in list(manifest_versions) + [v for v in versions if v not in manifest_versions]:
        sdks = pinned.get(version)
        if sdks == None:
            if release_metadata == None:
                release_metadata = fetch_sdks_by_version(mctx)
            available = release_metadata.get(version.removeprefix("go"), {})
            if any([platform not in available for platform in _HOST_PLATFORMS]):
                fail("Missing dyninst Go SDK archives for " + version)
            sdks = {platform: available[platform] for platform in _HOST_PLATFORMS}
        resolved[version] = sdks
        if version in manifest_versions:
            facts[version] = sdks
    for version in versions:
        sdks = resolved[version]
        key = version.replace(".", "_")
        for platform in _HOST_PLATFORMS:
            goos, goarch = platform.split("_")
            go_download_sdk_rule(
                name = "dyninst_go_sdk_{}_{}".format(key, platform),
                goarch = goarch,
                goos = goos,
                sdks = sdks,
                version = version.removeprefix("go"),
            )
    _matrix_repo(name = "dyninst_go_sdks", manifest = manifest, versions = versions)
    return mctx.extension_metadata(
        root_module_direct_deps = ["dyninst_go_sdks"],
        root_module_direct_dev_deps = [],
        reproducible = True,
        facts = {"sdks": facts},
    )

dyninst_go_sdks = module_extension(implementation = _dyninst_go_sdks_impl)
