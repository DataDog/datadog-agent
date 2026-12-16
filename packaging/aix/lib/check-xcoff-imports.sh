#!/bin/sh
# check-xcoff-imports.sh — fail if a shipped XCOFF object has a load-time
# dependency that the package does not provide.
#
# Usage: check-xcoff-imports.sh PKG_ROOT SCAN_DIR...
#
#   PKG_ROOT  root of the package tree (e.g. $STAGING/opt/datadog-agent).
#             Package imports must be reachable through agent-wrapper.sh's
#             LIBPATH or the importing object's index-0 search path.
#   SCAN_DIR  directories whose *.a, *.so and *.so.* files are checked.
#
# For every import entry in the loader section (`dump -X64 -H`), except
# index 0 (the default library search path, which legitimately lists
# /opt/freeware/lib), it fails on:
#   - a stored path (the PATH column is set). The loader uses that path
#     as-is and ignores LIBPATH, so the library the package ships next to the
#     object is never used. Example: IBM Toolbox's libxslt.a imports
#     "/opt/freeware/lib libxml2.a(libxml2.so.16)".
#   - a bare name that neither the package nor base AIX (/usr/lib, /lib)
#     provides, or whose archive lacks the imported member. Example: IBM
#     Toolbox's libexslt.a imports libgcrypt.a(libgcrypt.so.20). Files in
#     /usr/lib or /lib that are symlinks into /opt/freeware are AIX Toolbox
#     files, not base AIX, and do not count.
# Names in ALLOWED_MISSING are host software that the customer installs and
# the agent only uses if present.
set -eu

# libmqm.a: IBM MQ client, used by pymqi (ibm_mq check) from the host.
ALLOWED_MISSING="libmqm.a"

if [ $# -lt 2 ]; then
    printf 'Usage: %s PKG_ROOT SCAN_DIR...\n' "$0" >&2
    exit 2
fi
PKG_ROOT=$(cd "$1" && pwd)
shift

# Base AIX has no mktemp.
_tmp="${TMPDIR:-/tmp}/xcoff-imports.$$"
umask 077
mkdir "$_tmp"
trap 'rm -rf "$_tmp"' EXIT

# Read the wrapper's literal search paths without evaluating shell code or
# inheriting the build host's LIBPATH. Host Toolbox libraries do not count.
SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
WRAPPER_LIBPATH=$(sed -n 's/^export LIBPATH=\([^$]*\).*/\1/p' "$SCRIPT_DIR/../agent-wrapper.sh")
if [ -z "$WRAPPER_LIBPATH" ]; then
    printf 'ERROR: could not read agent-wrapper.sh library search paths\n' >&2
    exit 1
fi

# One line per import entry: OBJECT|INDEX|PATH|BASE|MEMBER|SEARCH_PATH
# dump prints a "<file>:" or "<file>[<member>]:" header per object, then an
# "Import File Strings" table with columns INDEX PATH BASE MEMBER; PATH and
# MEMBER may be empty. A PATH always contains "/", a BASE never does.
# Keep enumeration and dump outside pipelines: sh has no pipefail, and an
# unreadable object or missing scan directory must not silently pass the gate.
find "$@" -type f \( -name '*.a' -o -name '*.so' -o -name '*.so.*' \) > "$_tmp/files"
sort -u "$_tmp/files" > "$_tmp/sorted-files"
: > "$_tmp/dump"
while IFS= read -r _f; do
    if ! dump -X64 -H "$_f" >> "$_tmp/dump"; then
        printf 'ERROR: could not inspect XCOFF imports of %s\n' "$_f" >&2
        exit 1
    fi
done < "$_tmp/sorted-files"
awk '
    /^\/.*:$/                       { obj = substr($0, 1, length($0) - 1); inimp = 0; search = ""; next }
    /\*\*\*Import File Strings\*\*\*/ { inimp = 1; next }
    inimp && $1 == "INDEX"          { next }
    inimp && $1 ~ /^[0-9]+$/ {
        if (NF >= 2 && $2 ~ /\//) { p = $2; b = $3; m = $4 } else { p = ""; b = $2; m = $3 }
        if ($1 == "0") search = p
        print obj "|" $1 "|" p "|" b "|" m "|" search
        next
    }
    inimp && NF > 0                 { inimp = 0 }
' "$_tmp/dump" > "$_tmp/imports"

if [ ! -s "$_tmp/imports" ]; then
    printf 'ERROR: no XCOFF import entries found under: %s\n' "$*" >&2
    exit 1
fi

# AIX sh (ksh88) applies set -e inside a function even when the caller tests
# its status, so the helpers below test every command that may fail with if.

# member_in ARCHIVE MEMBER — true if ARCHIVE is an archive containing MEMBER
member_in() {
    if ar -X64 -t "$1" 2>/dev/null | grep -qxF "$2"; then
        return 0
    fi
    return 1
}

# resolves BASE MEMBER SEARCH_PATH — check only runtime-reachable directories.
# Final install paths are mapped into PKG_ROOT for inspection of a staged tree;
# build-only paths and arbitrary host directories cannot satisfy an import.
resolves() {
    _base=$1; _member=$2
    printf '%s\n' "$WRAPPER_LIBPATH:$3:/usr/lib:/lib" | tr ':' '\n' > "$_tmp/search-dirs"
    while IFS= read -r _d; do
        case "$_d" in
            /opt/datadog-agent|/opt/datadog-agent/*) _c="$PKG_ROOT${_d#/opt/datadog-agent}/$_base" ;;
            /usr/lib|/lib)
                _c="$_d/$_base"
                if [ ! -f "$_c" ]; then
                    continue
                fi
                case $(ls -ld "$_c" 2>/dev/null) in
                    *"-> "*opt/freeware/*) continue ;;
                esac
                ;;
            *) continue ;;
        esac
        # A dangling symlink in the package cannot satisfy an import.
        if [ -f "$_c" ] && { [ -z "$_member" ] || member_in "$_c" "$_member"; }; then
            return 0
        fi
    done < "$_tmp/search-dirs"
    return 1
}

_fail=0

# Stored paths
awk -F'|' '$2 != "0" && $3 != "" { print }' "$_tmp/imports" > "$_tmp/stored"
while IFS='|' read -r _obj _idx _path _base _member _search; do
    printf 'ERROR: %s imports %s/%s%s by stored path; the loader ignores LIBPATH for it\n' \
        "$_obj" "$_path" "$_base" "${_member:+($_member)}" >&2
    _fail=1
done < "$_tmp/stored"

# Bare names. "." and ".." are the loading module and the main program.
# Keep search paths distinct: one object's private path cannot resolve
# another object's import. Group identical paths to avoid repeated ar calls.
awk -F'|' '$2 != "0" && $3 == "" && $4 != "." && $4 != ".." { print $4 "|" $5 "|" $6 }' "$_tmp/imports" \
    | sort -u > "$_tmp/bare"
while IFS='|' read -r _base _member _search; do
    case " $ALLOWED_MISSING " in
        *" $_base "*) continue ;;
    esac
    if resolves "$_base" "$_member" "$_search"; then
        continue
    fi
    # AIX awk limits -v string arguments to 399 bytes; loader paths can be longer.
    XCOFF_SEARCH="$_search" awk -F'|' -v b="$_base" -v m="$_member" \
        '$2 != "0" && $3 == "" && $4 == b && $5 == m && $6 == ENVIRON["XCOFF_SEARCH"] { print $1 }' "$_tmp/imports" \
        | sort -u | while IFS= read -r _obj; do
            printf 'ERROR: %s imports %s%s, which neither the package nor base AIX provides on its runtime search path\n' \
                "$_obj" "$_base" "${_member:+($_member)}" >&2
        done
    _fail=1
done < "$_tmp/bare"

_nobj=$(cut -d'|' -f1 "$_tmp/imports" | sort -u | wc -l | tr -d ' ')
if [ "$_fail" -ne 0 ]; then
    printf 'XCOFF import check FAILED (%s objects checked)\n' "$_nobj" >&2
    exit 1
fi
printf 'XCOFF import check passed (%s objects checked)\n' "$_nobj"
