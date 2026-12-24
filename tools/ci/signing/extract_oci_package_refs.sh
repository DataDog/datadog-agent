#!/usr/bin/env bash
# Verify an OCI package archive's index digest against the digest pushed by
# datadog-package and write immutable repo@sha256:... refs (index + every child
# manifest) to an output file for the dedicated docker_x64 signing job.
#
# Usage: extract_oci_package_refs.sh <repo> <oci-tar-path> <expected-index-digest> <output-file>
set -euo pipefail

if [[ $# -ne 4 ]]; then
  echo "Usage: $0 <repo> <oci-tar-path> <expected-index-digest> <output-file>" >&2
  exit 2
fi

repo="$1"
oci_tar="$2"
expected_index_digest="$3"
output_file="$4"

if [[ -z "$repo" || "$repo" == *@* ]]; then
  echo "ERROR: repo must be a repository path without a digest: '$repo'" >&2
  exit 1
fi

if [[ ! -f "$oci_tar" ]]; then
  echo "ERROR: OCI archive not found: '$oci_tar'" >&2
  exit 1
fi

if [[ ! "$expected_index_digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  echo "ERROR: expected index digest must be sha256:<64 hex>, got: '$expected_index_digest'" >&2
  exit 1
fi

mkdir -p "$(dirname "$output_file")"

python3 - "$repo" "$oci_tar" "$expected_index_digest" "$output_file" << 'PY'
import hashlib, json, os, re, sys, tarfile

repo, oci_tar, expected_digest, output_file = sys.argv[1:5]
digest_re = re.compile(r"^sha256:[0-9a-f]{64}$")
index_media_types = {
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
}

with tarfile.open(oci_tar, "r:*") as tf:
    member = next((m for m in tf.getmembers() if m.isfile() and os.path.normpath(m.name) == "index.json"), None)
    if member is None:
        sys.exit(f"ERROR: index.json not found in {oci_tar}")
    raw = tf.extractfile(member).read()

actual_digest = "sha256:" + hashlib.sha256(raw).hexdigest()
if actual_digest != expected_digest:
    sys.exit(f"ERROR: local index.json digest ({actual_digest}) != pushed digest ({expected_digest})")

doc = json.loads(raw)
manifests = doc.get("manifests")
if not isinstance(manifests, list) or not manifests:
    sys.exit(f"ERROR: index.json in {oci_tar} has no child manifests")

seen = {actual_digest}
refs = [f"{repo}@{actual_digest}"]
for entry in manifests:
    if not isinstance(entry, dict):
        sys.exit(f"ERROR: invalid manifest entry in {oci_tar}: {entry!r}")
    mt = entry.get("mediaType", "")
    if mt in index_media_types:
        sys.exit(f"ERROR: nested index manifest not supported: {mt}")
    d = entry.get("digest", "")
    if not digest_re.match(d):
        sys.exit(f"ERROR: invalid child manifest digest in {oci_tar}: {d!r}")
    if d not in seen:
        seen.add(d)
        refs.append(f"{repo}@{d}")

with open(output_file, "w", encoding="utf-8") as f:
    for ref in refs:
        f.write(ref + "\n")
PY
