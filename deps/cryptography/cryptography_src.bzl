"""Repository rule to fetch the Python cryptography sdist matching INTEGRATIONS_CORE_VERSION."""

load("@cpython_versions//:constants.bzl", "PYTHON_MAJOR_MINOR")
load("//bazel/repo:release_json.bzl", "read_effective_release_json")

_HEX_DIGITS = "0123456789abcdefABCDEF"

def _is_full_commit_hash(ref):
    if len(ref) != 40:
        return False
    for char in ref.elems():
        if char not in _HEX_DIGITS:
            return False
    return True

def _normalize_pep503(name):
    parts = []
    in_sep = False
    for ch in name.lower().elems():
        if ch in ("-", "_", "."):
            if not in_sep:
                parts.append("-")
                in_sep = True
        else:
            parts.append(ch)
            in_sep = False
    return "".join(parts)

def _extract_cryptography_version(lockfile_content):
    for raw_line in lockfile_content.splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        parts = line.split(" @ ", 1)
        if len(parts) != 2:
            continue
        if _normalize_pep503(parts[0].strip()) != "cryptography":
            continue
        url = parts[1].strip().split("#", 1)[0]
        filename = url.split("/")[-1]
        if not filename.endswith(".whl"):
            fail("Expected wheel filename for cryptography in lockfile, got: " + filename)

        # PEP 427 wheel filename: {distribution}-{version}(-{build tag})?-{py}-{abi}-{plat}.whl
        wheel_parts = filename.removesuffix(".whl").split("-")
        if len(wheel_parts) not in (5, 6):
            fail("Unexpected wheel filename format for cryptography: " + filename)
        return wheel_parts[1]
    fail("Could not find cryptography entry in integrations-core lockfile")

def _cryptography_src_impl(rctx):
    python_version = rctx.attr.python_version
    lockfile_name = "linux-x86_64_{}.txt".format(python_version)

    release_info = read_effective_release_json(rctx, rctx.attr._release_info)
    commit = release_info["dependencies"]["INTEGRATIONS_CORE_VERSION"]

    rctx.download(
        url = "{base_url}/raw/{commit}/.deps/resolved/{lockfile_name}".format(
            base_url = rctx.attr.base_url,
            commit = commit,
            lockfile_name = lockfile_name,
        ),
        output = "_lockfile.txt",
    )
    version = _extract_cryptography_version(rctx.read("_lockfile.txt"))
    rctx.delete("_lockfile.txt")

    pypi_url = "https://files.pythonhosted.org/packages/source/c/cryptography/cryptography-{}.tar.gz".format(version)
    github_url = "https://github.com/pyca/cryptography/archive/refs/tags/{}.tar.gz".format(version)

    sha256 = rctx.attr.known_sha256s.get(version, "")
    download_kwargs = {
        "stripPrefix": "cryptography-{}".format(version),
    }
    if sha256:
        download_kwargs["url"] = pypi_url
        download_kwargs["sha256"] = sha256
    else:
        download_kwargs["url"] = [pypi_url, github_url]

    rctx.download_and_extract(**download_kwargs)

    rctx.file(
        "constants.bzl",
        'VERSION = "{version}"\nURL = "{url}"\n'.format(version = version, url = pypi_url),
    )
    rctx.file("BUILD.bazel", rctx.read(rctx.attr.build_file))

    reproducible = _is_full_commit_hash(commit) and bool(sha256)
    return rctx.repo_metadata(reproducible = reproducible)

cryptography_src = repository_rule(
    implementation = _cryptography_src_impl,
    attrs = {
        "base_url": attr.string(
            default = "https://github.com/DataDog/integrations-core",
            doc = "Base URL of the integrations-core repository.",
        ),
        "build_file": attr.label(
            allow_single_file = True,
            default = "//deps/cryptography:cryptography.BUILD.bazel",
            doc = "BUILD file applied to the fetched cryptography source tree.",
        ),
        "known_sha256s": attr.string_dict(
            default = {},
            doc = "Optional map of cryptography version to PyPI sdist sha256 for reproducible fetches.",
        ),
        "python_version": attr.string(
            default = PYTHON_MAJOR_MINOR,
            doc = "Python major.minor version used to select the integrations-core lockfile.",
        ),
        "_release_info": attr.label(
            allow_single_file = True,
            default = "//:release.json",
        ),
    },
    doc = "Fetches the Python cryptography sdist matching INTEGRATIONS_CORE_VERSION in release.json.",
)
