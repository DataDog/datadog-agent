"""Licenses we declared for external code, from package_metadata and license() targets.

A rule's package_metadata attribute (usually set by package(default_package_metadata))
names package_metadata targets, whose attributes include license() targets with an
SPDX kind and the license text. Someone wrote that declaration when the dependency
was imported, after reading its license, so it records which side of a dual license we
use.

The declarations are read from the output of the aspects in declared.bzl, which walk
the configured build graph. cquery --noimplicit_deps keeps the package_metadata
attribute but not the edge, so the cquery output alone does not have them.
"""

import collections
import json
import os
import re

# Flags for `bazel build <roots>` that run the aspects and build what they write.
ASPECT_FLAGS = [
    "--aspects=//compliance/license_inventory:declared.bzl%gather_declarations,"
    "//compliance/license_inventory:declared.bzl%write_declarations",
    "--output_groups=declared_licenses",
]
ASPECT_OUTPUT_SUFFIX = ".declared_licenses.json"

_PACKAGE_METADATA_KIND = "package_metadata"
# Attribute kinds that hold a license, as in //compliance:gather_licenses.py:
#   build.bazel.attribute.license: @package_metadata//licenses license().
#   build.bazel.rules_license.license: legacy @rules_license LicenseInfo.
#   bazel-contrib.supply-chain.attribute.license: @rules_license license() from our fork.
_LICENSE_KINDS = (
    "build.bazel.attribute.license",
    "build.bazel.rules_license.license",
    "bazel-contrib.supply-chain.attribute.license",
)
_RULES_LICENSE_SPDX_PREFIX = re.compile(r"^@*rules_license\+?//licenses/spdx:")

# Values of a report row's "status".
NOT_DECLARED = "not declared"
DECLARED = "declared"
TEXT_DIFFERS = "declared, text differs"
FILE_DIFFERS = "declared, file differs"
MISMATCH_STATUSES = (TEXT_DIFFERS, FILE_DIFFERS)

Declaration = collections.namedtuple("Declaration", ["label", "kinds", "text", "text_path"])

_VARIANT_RE = re.compile(r"(?:-only|-or-later|\+)$")


def license_family(spdx_id):
    """'GPL-2.0-or-later WITH Classpath-exception-2.0' -> 'GPL-2.0'.

    A declaration names the license; whether "-only" or "-or-later" applies, and
    exceptions that only grant more, do not make it a different license.
    """
    base = spdx_id.split(" WITH ", 1)[0].strip()
    return _VARIANT_RE.sub("", base)


_VERSIONED_RE = re.compile(r"^(.*)-(\d+(?:\.\d+)*)$")


def _grants(found_id, declared_id):
    """True when code under found_id may be used under declared_id.

    The same license does. So does an "-or-later" grant of an earlier version of the
    same license: LGPL-2.0-or-later code may be used under LGPL-2.1.
    """
    found, declared = license_family(found_id), license_family(declared_id)
    if found == declared:
        return True
    base = found_id.split(" WITH ", 1)[0].strip()
    if not base.endswith(("-or-later", "+")):
        return False
    fm, dm = _VERSIONED_RE.match(found), _VERSIONED_RE.match(declared)
    if not fm or not dm or fm.group(1) != dm.group(1):
        return False
    version = lambda v: tuple(int(p) for p in v.split("."))  # noqa: E731
    return version(fm.group(2)) <= version(dm.group(2))


def covers(declared_ids, found_ids):
    """True when one of the found licenses allows a license we declared.

    A text or file naming several licenses offers a choice (or adds terms we read
    elsewhere), so it agrees with a declaration of any of them.
    """
    return any(_grants(f, d) for f in found_ids for d in declared_ids)


def license_ids(attr):
    """The SPDX ids a license attribute declares.

    Handles the formats //compliance:gather_licenses.py reads:
      - @package_metadata: 'kind': {'identifier': 'Zlib', ...}
      - @package_metadata with expressions: 'expression': {'operator': 'OR', 'operands': [...]}
      - @rules_license: 'license_kinds': [{'identifier': '@rules_license+//licenses/spdx:Zlib', ...}]
    The ids of an expression are listed without its operators, so an AND reads as a choice.
    """
    if attr.get("expression"):
        return sorted(set(_expression_ids(attr["expression"])))
    if isinstance(attr.get("kind"), dict):
        return [attr["kind"]["identifier"]]
    return sorted(_RULES_LICENSE_SPDX_PREFIX.sub("", k["identifier"]) for k in attr.get("license_kinds", []))


def _expression_ids(node):
    if "kind" in node:
        yield node["kind"]["identifier"] + ("-or-later" if node.get("or_later") else "")
        return
    for operand in node.get("operands", ()):
        yield from _expression_ids(operand)


class Declarations:
    """Maps target labels to the license() declarations in their package_metadata."""

    def __init__(self):
        self.by_target = {}

    @classmethod
    def from_aspect_files(cls, paths, execroot, repo_mapping=None):
        """Reads the files write_declarations wrote. Paths inside them are relative to execroot.

        The aspects write canonical labels. repo_mapping is the main repository's mapping of
        apparent to canonical names (`bazel mod dump_repo_mapping ''`), used to key targets
        the way cquery prints them.
        """
        apparent = {}
        for name, canonical in sorted((repo_mapping or {}).items(), reverse=True):
            apparent[canonical] = name
        decls = cls()
        parsed = {}

        def load(path):
            if path not in parsed:
                with open(os.path.join(execroot, path), encoding="utf-8") as f:
                    parsed[path] = json.load(f)
            return parsed[path]

        def license_declarations(path, kind):
            if kind == _PACKAGE_METADATA_KIND:
                return [
                    d for k, p in sorted(load(path).get("attributes", {}).items()) for d in license_declarations(p, k)
                ]
            if kind not in _LICENSE_KINDS:
                return []
            attr = load(path)
            text = attr.get("text") or attr.get("license_text")
            path = _source_path(execroot, text) if text else None
            return [
                Declaration(normalize_label(attr["label"], apparent), license_ids(attr), _repo_relative(text), path)
            ]

        for aspect_file in paths:
            with open(aspect_file, encoding="utf-8") as f:
                data = json.load(f)
            kinds = data["kinds"]
            for target, files in data["targets"].items():
                found = decls.by_target.setdefault(normalize_label(target, apparent), [])
                for path in files:
                    for d in license_declarations(path, kinds[path]):
                        if d not in found:
                            found.append(d)
        return decls

    def for_target(self, label):
        """The declarations behind a rule's package_metadata."""
        return self.by_target.get(label, [])


def _source_path(execroot, path):
    """Where a source file is on disk. Outside a sandbox, external/ is under the output base."""
    if path.startswith("external/"):
        in_output_base = os.path.join(os.path.dirname(os.path.dirname(execroot)), path)
        if not os.path.exists(os.path.join(execroot, path)) and os.path.exists(in_output_base):
            return in_output_base
    return os.path.join(execroot, path)


def _repo_relative(path):
    """'external/+http_archive+zstd/LICENSE' -> 'LICENSE'. Other paths are already relative to their repository."""
    if path and path.startswith("external/"):
        return path.split("/", 2)[2] if path.count("/") >= 2 else path
    return path


def normalize_label(label, apparent=None):
    """Writes a canonical label the way cquery prints it.

    '@@//a/b:c' -> '//a/b:c', and '@@+http_archive+zstd//:zstd' -> '@zstd//:zstd' when the main
    repository sees that repository as @zstd. apparent maps canonical to apparent names.
    """
    for prefix in ("@@//", "@//"):
        if label.startswith(prefix):
            return "//" + label[len(prefix) :]
    if label.startswith("@@") and "//" in label:
        repo, rest = label[2:].split("//", 1)
        name = (apparent or {}).get(repo)
        if name:
            return f"@{name}//{rest}"
    return label
