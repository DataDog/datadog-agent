# Standard license texts

Snapshot of the license texts for the licenses allowed in Agent dependencies, so that Bazel
can use them without network access to S3.

The allowed licenses are 0BSD, Apache-2.0, BSD-2-Clause, BSD-2-Clause-Views, BSD-3-Clause, ISC,
LGPL-2.0, LGPL-2.1, LGPL-3.0, MIT, MPL-2.0, Public Domain and UPL-1.0.

- `text/<name>`: one file per license, copied byte for byte on 2026-11-09 from the object of the
  same name in `https://dd-agent-omnibus.s3.amazonaws.com/licenses/` (except
  `BSD-2-Clause-Views`, see below). `text/Python-2.0` is used directly by `deps/cpython.BUILD.bazel`.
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

## Known issues (not fixed here)

- Most S3 objects are opensource.org HTML pages rather than license text. Of the files here, only
  Apache-2.0, LGPL-2.0, LGPL-3.0, MIT, Python-2.0 and BSD-2-Clause-Views are plain text.
- The MIT text is a template (`<YEAR>, <COPYRIGHT HOLDER>`), and it is not the SPDX wording.

## Additions not in omnibus

These ids appear in `LICENSE-3rdparty.csv`, but omnibus could not resolve them, so it shipped
no text:

| Id | Text | Used by |
|---|---|---|
| `UPL-1.0` | `UPL` (S3) | oracle/oci-go-sdk |
| `Public Domain` | `Public-Domain` (S3) | xi2/xz |
| `BSD-2-Clause-Views` | SPDX license-list-data v3.27.0 | rcrowley/go-metrics |
