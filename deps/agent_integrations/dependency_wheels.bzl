"""Repository rule to retrieve target-platform integration dependency wheels."""

load("@cpython_versions//:constants.bzl", "PYTHON_MAJOR_MINOR")
load("//bazel/repo:release_json.bzl", "read_effective_release_json")

def _lockfile_name(os, arch, python_version):
    """Returns the target-platform lockfile name."""
    if os not in ("linux", "macos", "windows"):
        fail("Unsupported OS: " + os)

    if arch not in ("x86_64", "aarch64"):
        fail("Unsupported architecture: " + arch)

    return "{}-{}_{}.txt".format(os, arch, python_version)

_HEX_DIGITS = "0123456789abcdefABCDEF"

def is_full_commit_hash(ref):
    """Returns whether ref is a 40-character Git commit hash.

    Args:
      ref: Git ref string to inspect.

    Returns:
      True if ref is a 40-character hexadecimal commit hash.
    """
    if len(ref) != 40:
        return False

    for char in ref.elems():
        if char not in _HEX_DIGITS:
            return False

    return True

def _parse_lockfile(content, wheels_storage):
    """Parse a PEP 440 direct-reference lockfile.

    Each non-blank, non-comment line has the form:
        package-name @ URL#sha256=HASH

    ${INTEGRATIONS_WHEELS_STORAGE} placeholders in URLs are substituted with wheels_storage.
    Returns a list of structs with fields: name, url, sha256, filename.
    """
    wheels = []
    for line in content.splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue

        parts = line.split(" @ ", 1)
        if len(parts) != 2:
            fail("Unexpected lockfile line: " + line)

        name = parts[0].strip()
        url_with_hash = parts[1].strip().replace("${INTEGRATIONS_WHEELS_STORAGE}", wheels_storage)

        url_parts = url_with_hash.split("#sha256=", 1)
        if len(url_parts) != 2:
            fail("Missing #sha256= fragment in lockfile line: " + line)

        url = url_parts[0]
        sha256 = url_parts[1]
        filename = url.split("/")[-1]

        wheels.append(struct(
            name = name,
            url = url,
            sha256 = sha256,
            filename = filename,
        ))

    return wheels

def normalize_pep503_name(name):
    """Normalizes a Python package name per PEP 503.

    Args:
      name: Python distribution name string.

    Returns:
      Lowercase name with runs of '-', '_', and '.' collapsed to '-'.
    """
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

def filter_excluded_wheels(wheels, exclude_packages):
    """Filters lockfile wheel structs whose PEP 503-normalized name is in exclude_packages.

    Args:
      wheels: list of lockfile wheel structs with a name field.
      exclude_packages: list of package names to exclude (PEP 503 normalized).

    Returns:
      Filtered list of wheel structs.
    """
    if not exclude_packages:
        return wheels
    excluded = {normalize_pep503_name(pkg): True for pkg in exclude_packages}
    return [w for w in wheels if normalize_pep503_name(w.name) not in excluded]

_LIB_EXTENSIONS = (".a", ".bundle", ".dll", ".dylib", ".pyd")

def _is_shared_lib(path):
    """Mirrors the library name pattern of `tasks/omnibus.py:deduplicate_files`."""
    if path.endswith(_LIB_EXTENSIONS):
        return True
    _, sep, version = path.rpartition(".so")
    if not sep:
        return False
    return not version or (version.startswith(".") and all([p.isdigit() for p in version[1:].split(".")]))

def _unquote_csv_field(field):
    if len(field) >= 2 and field.startswith("\"") and field.endswith("\""):
        return field[1:-1].replace("\"\"", "\"")
    return field

def _csv_rows(content):
    rows = []
    pending = None
    for line in content.splitlines():
        row = line if pending == None else pending + "\n" + line
        if row.count("\"") % 2:
            pending = row
            continue
        pending = None
        rows.append(row)
    if pending != None:
        fail("Unterminated quoted field in RECORD: {}".format(pending))
    return rows

def parse_record(content, data_dir):
    """Parses the files a wheel RECORD installs in site-packages.

    Args:
      content: the RECORD file content.
      data_dir: the wheel's `.data` directory name, whose entries are installed elsewhere.

    Returns:
      Structs with `path`, `digest` and `size` fields for each file that has a hash.
    """
    entries = []
    for row in _csv_rows(content):
        if not row:
            continue
        path, digest, size = [_unquote_csv_field(f) for f in row.rsplit(",", 2)]
        if not digest or not size or path.startswith(data_dir + "/"):
            continue
        if "tests" in path.split("/")[:-1]:
            continue
        entries.append(struct(path = path, digest = digest, size = int(size)))
    return entries

def _relative_target(link, target):
    """Equivalent of os.path.relpath(target, os.path.dirname(link)) for relative POSIX paths."""
    link_dir = link.split("/")[:-1]
    target_parts = target.split("/")
    common = 0
    for a, b in zip(link_dir, target_parts[:-1]):
        if a != b:
            break
        common += 1
    return "/".join([".."] * (len(link_dir) - common) + target_parts[common:])

def find_duplicate_libs(entries):
    """Maps each duplicate shared library to the relative path of the copy it should link to.

    Same rules as `tasks/omnibus.py:deduplicate_files`: non-empty library files grouped by content,
    keeping the shortest path (then the first in lexicographic order) as the original.

    Args:
      entries: structs with `path`, `digest` and `size` fields, `path` being relative to the install root.

    Returns:
      A dict from duplicate path to the link target, relative to the duplicate's directory.
    """
    by_content = {}
    for entry in entries:
        if entry.size == 0 or not _is_shared_lib(entry.path):
            continue
        by_content.setdefault((entry.digest, entry.size), set()).add(entry.path)

    duplicates = {}
    for paths in by_content.values():
        if len(paths) < 2:
            continue
        ordered = sorted(paths, key = lambda p: (len(p), p))
        for dup in ordered[1:]:
            duplicates[dup] = _relative_target(dup, ordered[0])
    return dict(sorted(duplicates.items()))

def _wheel_record_entries(rctx, wheel_path, site_packages):
    tmp = "_record_scan/" + wheel_path.basename
    rctx.extract(archive = wheel_path, output = tmp, type = "zip")
    dist_infos = [p for p in rctx.path(tmp).readdir() if p.basename.endswith(".dist-info") and p.get_child("RECORD").exists]
    if len(dist_infos) != 1:
        fail("Expected exactly one .dist-info directory with a RECORD in {}, got: {}".format(wheel_path.basename, dist_infos))
    data_dir = dist_infos[0].basename.removesuffix(".dist-info") + ".data"
    record = rctx.read(dist_infos[0].get_child("RECORD"))
    rctx.delete(tmp)
    return [
        struct(path = site_packages + "/" + e.path, digest = e.digest, size = e.size)
        for e in parse_record(record, data_dir)
    ]

def _render_links(duplicates):
    targets = []
    for i, (link, target) in enumerate(duplicates.items()):
        targets.append("""pkg_mklink(
    name = "duplicate_lib_link_{i}",
    link_name = {link},
    target = {target},
)
""".format(i = i, link = repr(link), target = repr(target)))
    labels = ", ".join(['":duplicate_lib_link_{}"'.format(i) for i in range(len(duplicates))])
    return "\n".join(targets), labels

def _integration_dependency_wheels_impl(rctx):
    python_version = rctx.attr.python_version
    lockfile_name = _lockfile_name(rctx.attr.os, rctx.attr.arch, python_version)

    release_info = read_effective_release_json(rctx, rctx.attr._release_info)

    commit = release_info["dependencies"]["INTEGRATIONS_CORE_VERSION"]
    reproducible = is_full_commit_hash(commit)
    rctx.download(
        url = "{base_url}/raw/{commit}/.deps/resolved/{lockfile_name}".format(
            base_url = rctx.attr.base_url,
            commit = commit,
            lockfile_name = lockfile_name,
        ),
        output = lockfile_name,
    )

    lockfile_content = rctx.read(lockfile_name)
    wheels = _parse_lockfile(lockfile_content, release_info["dependencies"]["INTEGRATIONS_WHEELS_STORAGE"])
    wheels = filter_excluded_wheels(wheels, rctx.attr.exclude_packages)

    for wheel in wheels:
        rctx.download(
            url = wheel.url,
            output = "wheelhouse/{}".format(wheel.filename),
            sha256 = wheel.sha256,
        )

    duplicates = {}
    if rctx.attr.os == "linux":
        site_packages = "lib/python{}/site-packages".format(python_version)
        entries = []
        for wheel in wheels:
            entries.extend(_wheel_record_entries(rctx, rctx.path("wheelhouse/{}".format(wheel.filename)), site_packages))
        rctx.delete("_record_scan")
        duplicates = find_duplicate_libs(entries)
    rctx.file("duplicate_libs.json", json.encode_indent(duplicates) + "\n")
    links, link_labels = _render_links(duplicates)

    wheel_srcs = ",".join(['"wheelhouse/{}"'.format(w.filename) for w in wheels])
    rctx.template(
        "BUILD.bazel",
        Label("//deps/agent_integrations:dependency_wheels.BUILD.bazel.tmpl"),
        substitutions = {
            "{wheel_srcs}": wheel_srcs,
            "{duplicate_lib_links}": links,
            "{duplicate_lib_link_labels}": link_labels,
        },
    )

    return rctx.repo_metadata(reproducible = reproducible)

integration_dependency_wheels = repository_rule(
    implementation = _integration_dependency_wheels_impl,
    attrs = {
        "base_url": attr.string(
            default = "https://github.com/DataDog/integrations-core",
            doc = "Base URL of the repository",
        ),
        "os": attr.string(
            mandatory = True,
            doc = "Target OS used to select the platform lockfile: linux, macos, or windows",
        ),
        "arch": attr.string(
            mandatory = True,
            doc = "Target architecture used to select the platform lockfile: x86_64 or aarch64",
        ),
        "exclude_packages": attr.string_list(
            default = [],
            doc = "Package names (PEP 503 normalized) to exclude from the lockfile.",
        ),
        "python_version": attr.string(
            default = PYTHON_MAJOR_MINOR,
            doc = "Python version string used to select the platform lockfile",
        ),
        "_release_info": attr.label(default = "//:release.json", allow_single_file = True),
    },
    doc =
        """Retrieves integration dependency wheels for a target platform and provides rules to
    install them in a Python environment.""",
)
