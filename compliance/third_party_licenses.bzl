"""Ship the standard third-party license texts listed in LICENSE-3rdparty.csv.

This is the Bazel equivalent of omnibus' `third_party_licenses` mechanism: the
CSV lists every third-party component shipped in the go binaries, and the build
downloads one canonical license text per unique license name, to ship at
{install_dir}/LICENSES/THIRD-PARTY-<name>.

The repository rule reads LICENSE-3rdparty-names.txt, the manifest of unique
license names that //compliance:license_names derives from the
LICENSE-3rdparty.csv file.
"""

_BUILD_FILE_TMPL = """\
filegroup(
    name = "all_files",
    srcs = {files},
    visibility = ["//visibility:public"],
)
"""

def _license_name(name):
    # Simplified URL-encoding for the name based on what omnibus did
    return "THIRD-PARTY-" + name.replace(" ", "%20")

def _third_party_licenses_repository_impl(repo_ctx):
    content = repo_ctx.read(repo_ctx.attr.manifest)
    names = [line for line in content.splitlines() if line]

    to_download = {}
    files = []
    for name in sorted(names):
        spdx_name = name.replace(' ', '-')
        # This is a bit of a hack to go to the text files directly.
        files.append("@@//third_party/licenses:text/{name}".format(name=spdx_name))

    repo_ctx.file(
        "BUILD.bazel",
        _BUILD_FILE_TMPL.format(files = repr(sorted(set(files)))),
    )
    return repo_ctx.repo_metadata(reproducible = True)

third_party_licenses_repository = repository_rule(
    doc = "Downloads the standard third-party license texts named in the manifest derived from LICENSE-3rdparty.csv.",
    implementation = _third_party_licenses_repository_impl,
    attrs = {
        "manifest": attr.label(
            doc = "The manifest of unique license names derived from LICENSE-3rdparty.csv, e.g. //compliance:LICENSE-3rdparty-names.txt.",
            mandatory = True,
            allow_single_file = True,
        ),
    },
)
