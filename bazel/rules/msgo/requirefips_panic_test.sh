#!/usr/bin/env bash
set -euo pipefail

fips_bin="$(realpath -e "$1")"
libcrypto="$(realpath -e "$2")"
[[ -x "$fips_bin" ]] || { echo "FAIL: missing executable fixture: $fips_bin" >&2; exit 1; }
[[ -f "$libcrypto" ]] || { echo "FAIL: missing libcrypto: $libcrypto" >&2; exit 1; }
conf="$TEST_TMPDIR/openssl.cnf"
cat >"$conf" <<'EOF'
openssl_conf = openssl_init
[openssl_init]
providers = provider_sect
[provider_sect]
default = default_sect
[default_sect]
activate = 1
EOF

out=""
if out="$(env -i GO_OPENSSL_VERSION_OVERRIDE=3 LD_LIBRARY_PATH="$(dirname "$libcrypto")" LD_PRELOAD="$libcrypto" OPENSSL_CONF="$conf" OPENSSL_MODULES="$TEST_TMPDIR/no-modules" "$fips_bin" 2>&1)"; then
    echo "FAIL: expected requirefips panic, but binary exited 0" >&2
    exit 1
fi
grep -qF "FIPS mode requested (requirefips tag set) but not available" <<<"$out" || {
    echo "FAIL: unexpected output: $out" >&2
    exit 1
}
