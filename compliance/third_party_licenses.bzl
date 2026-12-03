"""Ship the standard third-party license texts listed in LICENSE-3rdparty.csv.

This is the Bazel equivalent of omnibus' `third_party_licenses` mechanism: the
CSV lists every third-party component shipped in the go binaries, and the build
downloads one canonical license text per unique license name, to ship at
{install_dir}/LICENSES/THIRD-PARTY-<name>.

The repository rule reads LICENSE-3rdparty-names.txt, the manifest of unique
license names that //compliance:license_names derives from the
LICENSE-3rdparty.csv file.

The rule then downloads the license texts and exposes them as
@third_party_licenses//:all_files.

Behavior notes:
  * Only licenses that the agent actually uses are listed below; add entries
    on demand, pinning the sha256 of the file in the bucket.
  * Licenses in _KNOWN_MISSING_LICENSES have no file in the bucket. They are
    skipped, mirroring omnibus (which only logs a warning), but the sentinel
    makes a *new* unexpected gap a hard error instead of a silent skip.
  * A license that is neither in the map nor in _KNOWN_MISSING_LICENSES fails
    the repository: unexpected gaps must be a conscious decision, not a silent
    skip.
"""

# Maps a license name to (url, sha256) of its canonical text.
_STANDARD_LICENSE_URLS = {
    "0BSD": (
        "https://dd-agent-omnibus.s3.amazonaws.com/licenses/0BSD",
        "a35a94d41083144ff21b5a74ab114c9f8ef06b28ddecfce2e9532ca7a6e96d10",
    ),
    "Apache-2.0": (
        "https://dd-agent-omnibus.s3.amazonaws.com/licenses/Apache-2.0",
        "cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30",
    ),
    "BSD-2-Clause": (
        "https://dd-agent-omnibus.s3.amazonaws.com/licenses/BSD-2-Clause",
        "6801a9c0a008bc4eb306e6185f09f2bd42ebe9a054d45976a5ee5a55b348f025",
    ),
    "BSD-3-Clause": (
        "https://dd-agent-omnibus.s3.amazonaws.com/licenses/BSD-3-Clause",
        "a1a1fc3506ac17ea10337ff4967902375ce0db894a0e8dc3f005c68cb7b344c7",
    ),
    "ISC": (
        "https://dd-agent-omnibus.s3.amazonaws.com/licenses/ISC",
        "2e0465e60a023a07ad6b8ed6722d23de71dfdf0846318a1abe9d55ffa284f844",
    ),
    "MIT": (
        "https://dd-agent-omnibus.s3.amazonaws.com/licenses/MIT",
        "a50332a90c1148fbdb43b7ee319e63cece1668dc366b026ec7c8bbb7f13f261b",
    ),
    "MPL-2.0": (
        "https://dd-agent-omnibus.s3.amazonaws.com/licenses/MPL-2.0",
        "5e95ca0b8eae8ac6b72378d4d1c9e73ad3b8cc1c05ddd87103b1f66feca8d693",
    ),
    "Public Domain": (
        "https://dd-agent-omnibus.s3.amazonaws.com/licenses/Public-Domain",
        "d86c6b541a2583422a644078e57106f638eeced95332ea0fcef5ba4159594435",
    ),
    "UPL-1.0": (
        "https://dd-agent-omnibus.s3.amazonaws.com/licenses/UPL",
        "952d7c945404febde7a9e82406f4912244f5764b9968eaa1bbcb819d411cc6c3",
    ),
}

# Licenses that appear in the CSV but that we know that we don't have a source license for.
_KNOWN_MISSING_LICENSES = [
    "BSD-2-Clause-Views",
]

_LICENSE_NOT_FOUND_ERROR_TMPL = (
    "third_party_licenses: LICENSE-3rdparty.csv uses a license(s) with no standard license file: {}. " +
    "Add an entry (url + sha256) to _STANDARD_LICENSE_URLS in //compliance:third_party_licenses.bzl, " +
    "or add the name to _KNOWN_MISSING_LICENSES to mark it as known exception and skip it."
)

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
    for name in names:
        if name in _STANDARD_LICENSE_URLS:
            to_download[name] = _STANDARD_LICENSE_URLS[name]
        elif name not in _KNOWN_MISSING_LICENSES:
            fail(_LICENSE_NOT_FOUND_ERROR_TMPL.format(name))

    files = []
    for name in sorted(to_download):
        url, sha256 = to_download[name]
        out = _license_name(name)
        repo_ctx.download(
            url = url,
            output = out,
            sha256 = sha256,
        )
        files.append(out)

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
