#!/usr/bin/env bash
# Sign an OCI package index and every child manifest it references using the
# immutable digests from the local OCI archive pushed by datadog-package.
#
# Usage: sign_oci_package.sh <repo> <oci-tar-path> <expected-index-digest>
set -euo pipefail

if [[ $# -ne 3 ]]; then
  echo "Usage: $0 <repo> <oci-tar-path> <expected-index-digest>" >&2
  exit 2
fi

repo="$1"
oci_tar="$2"
expected_index_digest="$3"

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

digests="$(
  python3 - "$oci_tar" "$expected_index_digest" << 'PY'
import hashlib, json, os, re, sys, tarfile

oci_tar, expected_digest = sys.argv[1], sys.argv[2]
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

seen = set()
children = []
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
        children.append(d)

print(actual_digest)
for d in children:
    print(d)
PY
)"

while IFS= read -r digest; do
  [[ -n "$digest" ]] || continue
  ddsign sign "${repo}@${digest}"
done <<< "$digests"
