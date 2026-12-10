"""The shared dyninst manifest's schema and toolchain selection."""

load("@rules_go//go/private:sdk.bzl", "parse_version")  # buildifier: disable=bzl-visibility

def supports_agent(version, minimum):
    """Whether a fixture SDK meets the Agent workspace's Go version requirement."""
    version = parse_version(version.removeprefix("go"))
    minimum = parse_version(minimum)

    # A release candidate does not satisfy the corresponding stable release.
    return version[:3] > minimum[:3] or (version[:3] == minimum[:3] and len(version) == 3)

def _decimal(value):
    return bool(value) and value.isdigit() and (len(value) == 1 or not value.startswith("0"))

def _valid_version(version):
    if type(version) != "string" or not version.startswith("go1."):
        return False
    suffix = version.removeprefix("go1.")
    for prerelease in ["beta", "rc"]:
        parts = suffix.split(prerelease)
        if len(parts) == 2:
            return _decimal(parts[0]) and _decimal(parts[1])
    parts = suffix.split(".")
    return len(parts) == 2 and all([_decimal(part) for part in parts])

def parse_toolchains(content):
    """Decode and validate the manifest, failing closed before declaring SDKs.

    Args:
      content: The JSON manifest's contents.

    Returns:
      The validated manifest entries, in declaration order.
    """
    entries = json.decode(content)
    if type(entries) != "list" or not entries:
        fail("The dyninst toolchain manifest must be a nonempty list")
    seen = {}
    have_default = False
    have_metadata = False
    for entry in entries:
        if type(entry) != "dict" or sorted(entry.keys()) != ["default", "module_metadata", "version"]:
            fail("Each dyninst toolchain needs version, default, and module_metadata fields")
        version = entry["version"]
        if not _valid_version(version):
            fail("Invalid dyninst toolchain version: {}".format(version))
        if version in seen:
            fail("Duplicate dyninst toolchain: " + version)
        seen[version] = True
        if type(entry["default"]) != "bool":
            fail("The default flag must be a boolean for " + version)
        if entry["module_metadata"] not in ["", "optional", "required"]:
            fail("Invalid module_metadata policy for " + version)
        if entry["module_metadata"] == "required" and not entry["default"]:
            fail("Required module-metadata fixtures must be built by default: " + version)
        have_default = have_default or entry["default"]
        have_metadata = have_metadata or bool(entry["module_metadata"])
    if not have_default or not have_metadata:
        fail("Dyninst toolchains must include default and module-metadata entries")
    return entries

def select_toolchains(entries, override):
    """Select defaults, or explicitly requested (possibly unlisted) compilers.

    Args:
      entries: Validated manifest entries.
      override: Comma-separated toolchains, or empty to select the defaults.

    Returns:
      The selected Go toolchain names, in declaration or override order.
    """
    if not override:
        return [entry["version"] for entry in entries if entry["default"]]
    versions = override.split(",")
    seen = {}
    for version in versions:
        if not _valid_version(version):
            fail("Invalid dyninst toolchain override: " + version)
        if version in seen:
            fail("Duplicate dyninst toolchain override: " + version)
        seen[version] = True
    return versions
