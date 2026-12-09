"""Derive the dyninst fixture matrix and pinned SDK downloads from one manifest."""

# As in //bazel/rules/msgo:extension.bzl, only download SDKs; do not register
# Agent Go toolchains or create unused toolchain repositories.
load("@rules_go//go/private:sdk.bzl", "fetch_sdks_by_version", "go_download_sdk_rule")  # buildifier: disable=bzl-visibility
load(":toolchains.bzl", "parse_toolchains", "select_toolchains")

_MANIFEST = Label("//pkg/dyninst/testprogs:toolchains.json")
_HOST_PLATFORMS = ["linux_amd64", "linux_arm64", "darwin_amd64", "darwin_arm64"]

def _matrix_repo_impl(rctx):
    # The SDK repos and this hub share the extension's repository mapping.
    aliases = ["package(default_visibility = [\"//visibility:public\"])\n"]
    for platform in _HOST_PLATFORMS:
        goos, goarch = platform.split("_")
        aliases.append("""config_setting(
    name = {name},
    constraint_values = [{os}, {cpu}],
)
""".format(
            name = repr(platform),
            os = repr("@platforms//os:" + ("macos" if goos == "darwin" else goos)),
            cpu = repr("@platforms//cpu:" + ("aarch64" if goarch == "arm64" else "x86_64")),
        ))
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
            actual = {
                ":" + platform: "@dyninst_go_sdk_{}_{}//:{}".format(key, platform, target)
                for platform in _HOST_PLATFORMS
            }
            aliases.append("""alias(
    name = {name},
    actual = select({actual}, no_match_error = "dyninst Go SDKs require Linux or macOS on x86_64 or arm64"),
    tags = ["manual"],
)
""".format(name = repr(key + "_" + suffix), actual = repr(actual)))
    aliases.append("exports_files([\"toolchains.json\"])\n")
    rctx.file("BUILD.bazel", "\n".join(aliases))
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

    # Facts lock the exact archives, not just version names. Retain previously
    # pinned versions when experimenting with --repo_env=DYNINST_GO_TOOLCHAINS.
    facts = dict(mctx.facts.get("sdks", {}))
    release_metadata = None
    for version in versions:
        sdks = facts.get(version)
        if sdks == None:
            if release_metadata == None:
                release_metadata = fetch_sdks_by_version(mctx)
            available = release_metadata.get(version.removeprefix("go"), {})
            if any([platform not in available for platform in _HOST_PLATFORMS]):
                fail("Missing dyninst Go SDK archives for " + version)
            sdks = {platform: available[platform] for platform in _HOST_PLATFORMS}
            facts[version] = sdks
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
