# Standard license texts

Plain-text license texts for the licenses allowed in Agent dependencies, so that Bazel
can use them without network access.

- `text/<name>`: one plain-text file per license:
  - `0BSD`, `Apache-2.0`, `BSD-2-Clause`, `BSD-2-Clause-Views`, `BSD-3-Clause`, `ISC`,
    `LGPL-2.0` (`LGPL-2.0-only`), `LGPL-2.1` (`LGPL-2.1-only`), `LGPL-3.0` (`LGPL-3.0-only`),
    `MIT`, `MPL-2.0`, and `UPL-1.0` are from
    `https://raw.githubusercontent.com/spdx/license-list-data/v3.27.0/text/<id>.txt`.
  - `Public-Domain` is from `https://raw.githubusercontent.com/xi2/xz/master/LICENSE`, the only
    component in `LICENSE-3rdparty.csv` with `Public Domain`.
  - `Python-2.0` is from `https://dd-agent-omnibus.s3.amazonaws.com/licenses/Python-2.0` and is
    used directly by `deps/cpython.BUILD.bazel`.
- `standard_licenses.bzl`: `STANDARD_LICENSES` (license id -> file), the license-kind mapping and
  `standard_license(id)`, derived from `STANDARD_LICENSES` in omnibus-ruby
  `lib/omnibus/licensing.rb` (last changed in f1254809).

## Bazel targets

`BUILD.bazel` declares a `license` (from `@package_metadata//licenses/rules:license.bzl`) for each
text, named after its file. The kind is `@rules_license//licenses/spdx:<file name>`, except:

- `SPDX_KIND_OVERRIDES` (in `standard_licenses.bzl`) maps omnibus names that differ from the SPDX
  id: `UPL` -> `UPL-1.0`.
- `NON_SPDX_KINDS` covers texts with no SPDX id (Public-Domain); it gets a local `license_kind`
  with a `LicenseRef-*` identifier.

`standard_license(id)` returns the `license` target for a license id.

## How omnibus uses these

- `LICENSES/THIRD-PARTY-<name>`: one per distinct `License` value in the project's
  `third_party_licenses` CSV (`LICENSE-3rdparty.csv`, Go modules).
- `LICENSES/<software>-<name>`: for a software definition that declares a license id but no
  `license_file` (today only `python3`, `Python-2.0`).
