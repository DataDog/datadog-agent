#!/usr/bin/env bash
# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.
set -euo pipefail

if [[ $# -ne 1 || -z "$1" ]]; then
  echo 'Usage: check-trace-mappings.sh <commit-sha>' >&2
  exit 1
fi

sha256_of() {
  if command -v sha256sum > /dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

# Verify mappings mirror the same version published by Semantic Core.
mapping=pkg/trace/semantics/mappings.json
entry=$(git ls-tree "$1" -- "$mapping")
read -r mode kind blob _ <<< "$entry"
[[ "$mode" == 100644 && "$kind" == blob ]] || {
  echo 'Mappings must exist as a regular, non-executable file' >&2
  exit 1
}

directory=$(mktemp -d)
trap 'rm -rf "$directory"' EXIT
git cat-file blob "$blob" > "$directory/candidate.json"
version=$(jq -er '.version | select(type == "string")' "$directory/candidate.json") || {
  echo 'Mappings must be valid JSON with a string "version" field' >&2
  exit 1
}
[[ "$version" =~ ^v[0-9]{14}-([0-9]+|[0-9a-f]{8})$ ]] || {
  echo 'Unsupported Semantic Core artifact version' >&2
  exit 1
}

key="prod/versions/apm-rc-mappings/apm-rc-mappings.${version}.json"
if ! aws s3api get-object \
  --bucket dd-semantic-core-context \
  --key "$key" \
  --expected-bucket-owner 464622532012 \
  --region us-east-1 \
  "$directory/published.json" > /dev/null; then
  echo "Failed to fetch published Semantic Core artifact s3://dd-semantic-core-context/${key} (missing from archive or access denied)" >&2
  exit 1
fi

candidate_hash=$(sha256_of "$directory/candidate.json")
published_hash=$(sha256_of "$directory/published.json")
[[ "$candidate_hash" == "$published_hash" ]] || {
  echo "Mappings differ from published Semantic Core artifact ${version}" >&2
  exit 1
}
echo "Mappings match published Semantic Core artifact ${version} (SHA-256 ${candidate_hash})"
