#!/usr/bin/env bash
# Sign immutable repo@sha256:... image references recorded in signing/*.ref.
#
# Usage: sign_oci_refs.sh <signing-dir>
set -euo pipefail

if [[ $# -ne 1 ]]; then
  echo "Usage: $0 <signing-dir>" >&2
  exit 2
fi

signing_dir="$1"
shopt -s nullglob
ref_files=("$signing_dir"/*.ref)
if [[ ${#ref_files[@]} -eq 0 ]]; then
  echo "ERROR: no signing ref files found under '$signing_dir'" >&2
  exit 1
fi

signed=0
for ref_file in "${ref_files[@]}"; do
  while IFS= read -r ref || [[ -n "$ref" ]]; do
    ref="${ref%$'\r'}"
    [[ -n "$ref" ]] || continue
    if [[ ! "$ref" =~ ^[^[:space:]@]+@sha256:[0-9a-f]{64}$ ]]; then
      echo "ERROR: invalid immutable ref in '$ref_file': '$ref'" >&2
      exit 1
    fi
    ddsign sign "$ref"
    signed=$((signed + 1))
  done < "$ref_file"
done

if [[ $signed -eq 0 ]]; then
  echo "ERROR: no image refs found in '$signing_dir'/*.ref" >&2
  exit 1
fi
