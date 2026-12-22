#!/usr/bin/env bash
set -euo pipefail

fips_bin="$(realpath -e "$1")"
[[ -x "$fips_bin" ]] || { echo "FAIL: missing executable fixture: $fips_bin" >&2; exit 1; }

out="$("$fips_bin")" || { echo "FAIL: fixture exited nonzero (FIPS mode not enabled by default): $out" >&2; exit 1; }
echo "$out"
grep -qF "fips enabled: true" <<<"$out" || {
    echo "FAIL: expected FIPS mode to be enabled by default, got: $out" >&2
    exit 1
}
# A v-prefixed version proves a validated snapshot is linked, not `latest` in-tree code.
grep -qE "module version: v[0-9]" <<<"$out" || {
    echo "FAIL: expected a validated module snapshot (v-prefixed version), got: $out" >&2
    exit 1
}
