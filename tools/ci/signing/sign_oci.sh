#!/usr/bin/env bash
set -euo pipefail

archive=$1
repository="registry.ddbuild.io/ci/remote-updates/${OCI_PRODUCT:?OCI_PRODUCT is required}"
workdir=$(mktemp -d)
trap 'rm -rf "$workdir"' EXIT

# datadog-package pushes the archive's index.json verbatim. Use those bytes
# instead of resolving a version tag that another pipeline can overwrite.
tar -xOf "$archive" index.json > "$workdir/index.json"
index_hash=$(sha256sum "$workdir/index.json")
digests=$(python3 - "$workdir/index.json" <<'PY'
import json
import re
import sys

with open(sys.argv[1]) as index:
    digests = {manifest["digest"] for manifest in json.load(index)["manifests"]}
if not digests or not all(re.fullmatch(r"sha256:[0-9a-f]{64}", digest) for digest in digests):
    sys.exit("Invalid OCI manifest digests")
print(*sorted(digests), sep="\n")
PY
)

# The Agent deployment image does not include ddsign.
curl -fsSL --retry 3 -o "$workdir/ddsign.tar.gz" \
  https://binaries.ddbuild.io/dd-source/domains/seceng/sit/apps/image-integrity/ddsign/release/ddsign-v1.11.19-linux-amd64.tar.gz
echo "de08372ca5cfb879ac8e951d4cf5d3dc7799b7d0a578952619dabbaaf303c751  $workdir/ddsign.tar.gz" | sha256sum -c -
tar -xzf "$workdir/ddsign.tar.gz" -C "$workdir" ddsign-linux-amd64

# Turnstile checks each platform separately, including the FIPS variants.
for digest in "sha256:${index_hash%% *}" $digests; do
  "$workdir/ddsign-linux-amd64" sign --require-gitlab-claims "$repository@$digest"
done
