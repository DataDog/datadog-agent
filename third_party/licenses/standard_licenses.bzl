"""Lookup of standard license texts by license id.

Covers the licenses allowed for Agent dependencies, mapping each license id to a
plain-text file under `text/`. See README.md for provenance.
"""

# License id -> file name under text/.
STANDARD_LICENSES = {
    "0BSD": "0BSD",  # Zero Clause BSD License
    "Apache-2.0": "Apache-2.0",  # Apache License 2.0
    "BSD-2-Clause": "BSD-2-Clause",  # BSD 2-Clause "Simplified" or "FreeBSD" License
    "BSD-2-Clause-Views": "BSD-2-Clause-Views",  # BSD 2-Clause with views sentence
    "BSD-3-Clause": "BSD-3-Clause",  # BSD 3-Clause "New" or "Revised" License
    "ISC": "ISC",  # ISC License
    "LGPL-2.0": "LGPL-2.0",  # GNU Library General Public License version 2.0
    "LGPL-2.1": "LGPL-2.1",  # GNU Lesser General Public License version 2.1
    "LGPL-3.0": "LGPL-3.0",  # GNU Lesser General Public License version 3.0
    "MIT": "MIT",  # MIT license
    "MPL-2.0": "MPL-2.0",  # Mozilla Public License 2.0
    "Public Domain": "Public-Domain",
    "UPL-1.0": "UPL-1.0",  # Universal Permissive License
}

# File name under text/ -> (identifier, full name) for licenses that have no SPDX id. BUILD.bazel
# declares a license_kind named "kind_<file name>" for each.
NON_SPDX_KINDS = {
    "Public-Domain": ("LicenseRef-Public-Domain", "Public Domain"),
}

def license_kind_label(name):
    """Returns the license_kind label for the text file `name` under text/."""
    if name in NON_SPDX_KINDS:
        return ":kind_" + name
    return "@rules_license//licenses/spdx:" + name

def standard_license(license_id):
    """Returns the label of the `license` target for `license_id`.

    Unlike omnibus, which only warned, an unknown id is an error.

    Args:
      license_id: license id, e.g. "Apache-2.0".

    Returns:
      Label of a `license` target; its text is in its PackageAttributeInfo files.
    """
    name = STANDARD_LICENSES.get(license_id)
    if not name:
        fail("No standard license text for '%s'. Known ids: %s" % (license_id, ", ".join(sorted(STANDARD_LICENSES))))
    return Label("//third_party/licenses:" + name)
