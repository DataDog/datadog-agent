#!/bin/sh
set -eu

# Source shared environment (defines STAGING, BUILD_DIR, AGENT_VRMF, log(), etc.)
SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=/dev/null
. "$SCRIPT_DIR/lib/env.sh"

STAGE_NAME="package"

log "=== Stage: $STAGE_NAME ==="

# --- Input validation ---
: "${AGENT_VERSION:?AGENT_VERSION must be set}"
: "${AGENT_BUILD:?AGENT_BUILD must be set}"
: "${AGENT_VRMF:?AGENT_VRMF must be set}"
: "${STAGING:?STAGING must be set}"
: "${BUILD_DIR:?BUILD_DIR must be set}"

# --- Cleanup on failure ---
cleanup() {
    if [ $? -ne 0 ]; then
        log "ERROR: $STAGE_NAME failed. Removing partial outputs."
        rm -f "$BFF_PATH"
    fi
}
trap cleanup EXIT

# ─── Step 1: Pre-flight — verify staging tree is assembled ────────────────────
#
# The package must contain the main agent, ADP, ADP license artifacts, and the
# postinst lifecycle script. If any are absent the staging tree is incomplete
# and mkinstallp will produce a broken or empty BFF.

AGENT_BIN="$STAGING/opt/datadog-agent/bin/agent/agent"
if [ ! -f "$AGENT_BIN" ]; then
    log "ERROR: agent binary not found at $AGENT_BIN"
    log "       Did Stage 04 (04-agent) complete successfully?"
    exit 1
fi
log "Pre-flight: agent binary found at $AGENT_BIN"

ADP_BIN="$STAGING/opt/datadog-agent/embedded/bin/agent-data-plane"
if [ ! -f "$ADP_BIN" ]; then
    log "ERROR: agent-data-plane binary not found at $ADP_BIN"
    log "       Did Stage 05 (05-agent-data-plane) complete successfully?"
    exit 1
fi
log "Pre-flight: agent-data-plane binary found at $ADP_BIN"

ADP_LICENSE="$STAGING/opt/datadog-agent/LICENSES/LICENSE-agent-data-plane-3rdparty.csv"
if [ ! -f "$ADP_LICENSE" ]; then
    log "ERROR: ADP third-party license CSV not found at $ADP_LICENSE"
    log "       Did Stage 05 (05-agent-data-plane) complete successfully?"
    exit 1
fi
log "Pre-flight: ADP third-party license CSV found at $ADP_LICENSE"

ADP_THIRD_PARTY_COUNT=$(find "$STAGING/opt/datadog-agent/LICENSES" -name 'THIRD-PARTY-*' | wc -l | tr -d ' ')
if [ "$ADP_THIRD_PARTY_COUNT" -eq 0 ]; then
    log "ERROR: no ADP THIRD-PARTY-* license artifacts found under $STAGING/opt/datadog-agent/LICENSES"
    log "       Did Stage 05 (05-agent-data-plane) complete successfully?"
    exit 1
fi
log "Pre-flight: ADP THIRD-PARTY license artifacts found ($ADP_THIRD_PARTY_COUNT paths)"

POSTINST="$STAGING/opt/datadog-agent/embedded/share/installp/postinst"
if [ ! -f "$POSTINST" ]; then
    log "ERROR: postinst script not found at $POSTINST"
    log "       Did Stage 11 (11-assemble) complete successfully?"
    exit 1
fi
log "Pre-flight: postinst script found at $POSTINST"

# ─── Step 2: Generate the mkinstallp template with VRMF and full file list ────
#
# gen.template.in contains two placeholder tokens:
#   AGENT_VRMF_PLACEHOLDER — replaced with the four-component VRMF (e.g. 7.78.0.1)
#   __FILE_LIST__          — replaced with a complete list of all files/dirs to package
#
# AIX mkinstallp USRFiles requires individual file/directory paths; listing a
# directory path alone only packages the directory entry, not its contents.
# We use find to enumerate every path under each package directory and strip the
# staging prefix so each line is the absolute installed path (e.g. /opt/datadog-agent/bin/agent/agent).

log "Generating gen.template with VRMF=${AGENT_VRMF}"

FILELIST="$BUILD_DIR/.pkg_filelist.tmp"
: > "$FILELIST"

# ─── Step 2a: Payload for paths installp cannot represent ─────────────────────
# mkinstallp splits file-list lines on whitespace, so files with spaces/parens
# in their names can't be tracked — but they're load-bearing (setuptools' vendored
# "Lorem ipsum.txt" is read at import time). Ship them as a tar payload that
# postinst extracts; prerm/unconfig remove them via the manifest since installp
# doesn't track them. Payload and manifest have space-free names, so the find
# walk below includes them like any other file.

SPACEFILES_DIR="$STAGING/opt/datadog-agent/embedded/share/installp"
SPACEFILES_LIST="$SPACEFILES_DIR/space-files.txt"
SPACEFILES_TAR="$SPACEFILES_DIR/space-files.tar"
EXCLUDED="$BUILD_DIR/.pkg_excluded.tmp"
: > "$EXCLUDED"
for pkg_dir in opt/datadog-agent etc/datadog-agent var/log/datadog var/run/datadog; do
    if [ -d "$STAGING/$pkg_dir" ]; then
        find "$STAGING/$pkg_dir" -print | sed "s|^$STAGING/||" | grep '[ ()]' >> "$EXCLUDED" || true
    fi
done

if [ -s "$EXCLUDED" ]; then
    log "Packaging $(wc -l < "$EXCLUDED" | tr -d ' ') space/paren-named files via postinst payload:"
    sed 's/^/  /' "$EXCLUDED" >&2
    mkdir -p "$SPACEFILES_DIR"
    # Manifest of installed (absolute) paths; prerm/unconfig use it for removal.
    sed 's|^|/|' "$EXCLUDED" > "$SPACEFILES_LIST"
    # Create the tar with the embedded Python: AIX tar has no files-from option
    # and rejects PAX headers, so force plain ustar via tarfile.
    SPACEFILES_TAR="$SPACEFILES_TAR" STAGING="$STAGING" EXCLUDED="$EXCLUDED" \
        "$EMBEDDED_DESTDIR/bin/python${PYTHON_MAJ_MIN}" - <<'PYEOF'
import os
import tarfile

with open(os.environ["EXCLUDED"]) as f:
    paths = [line.rstrip("\n") for line in f if line.strip()]
with tarfile.open(os.environ["SPACEFILES_TAR"], "w", format=tarfile.USTAR_FORMAT) as tar:
    for path in paths:
        # find already enumerates every path; don't recurse into directories.
        tar.add(os.path.join(os.environ["STAGING"], path), arcname=path, recursive=False)
PYEOF
else
    log "No space/paren-named files to payload"
    # Remove any stale payload from a previous package.sh run.
    rm -f "$SPACEFILES_LIST" "$SPACEFILES_TAR"
fi

for pkg_dir in opt/datadog-agent etc/datadog-agent var/log/datadog var/run/datadog; do
    if [ -d "$STAGING/$pkg_dir" ]; then
        # Paths with spaces or parentheses are shipped via the payload above.
        find "$STAGING/$pkg_dir" -print | sed "s|^$STAGING||" | grep -v '[ ()]' >> "$FILELIST"
    fi
done
FILE_COUNT=$(wc -l < "$FILELIST" | tr -d ' ')
log "File list generated: $FILE_COUNT paths"

# Build gen.template: substitute VRMF and expand __FILE_LIST__ with the file list
{
    while IFS= read -r tmpl_line; do
        case "$tmpl_line" in
            '__FILE_LIST__')
                cat "$FILELIST"
                ;;
            *'AGENT_VRMF_PLACEHOLDER'*)
                printf '%s\n' "$tmpl_line" | sed "s/AGENT_VRMF_PLACEHOLDER/${AGENT_VRMF}/g"
                ;;
            *)
                printf '%s\n' "$tmpl_line"
                ;;
        esac
    done < "$SCRIPT_DIR/gen.template.in"
} > "$STAGING/gen.template"
log "Template written to $STAGING/gen.template ($FILE_COUNT file entries)"

# ─── Step 3: Run mkinstallp to generate the BFF ───────────────────────────────
#
# mkinstallp writes its output to $STAGING/tmp/datadog-agent.<VRMF>.bff.
# The -d flag specifies the staging root (all paths in USRFiles are relative to
# this directory). The -T flag specifies the template file.
#
# mkinstallp requires the tmp/ subdirectory to exist; create it explicitly so
# the error message is clear if it fails rather than getting a cryptic mkdir
# failure from inside mkinstallp.
#
# Remove any .info directory left by a previous failed mkinstallp run; mkinstallp
# refuses to overwrite its own control files and exits with error 0503-844.

log "Running mkinstallp (this may take a few minutes for large packages)"
rm -rf "$STAGING/.info"
mkdir -p "$STAGING/tmp"
/usr/sbin/mkinstallp -d "$STAGING" -T "$STAGING/gen.template"
log "mkinstallp completed"

# ─── Step 4: Copy BFF to final artifact name ──────────────────────────────────
#
# mkinstallp names the output file after the package name and VRMF.
# Rename to the canonical artifact name used by CI and release tooling:
#   datadog-agent-<AGENT_VERSION>-<AGENT_BUILD>.aix.ppc64.bff
# e.g. datadog-agent-7.78.0-1.aix.ppc64.bff

BFF_SRC="$STAGING/tmp/datadog-agent.${AGENT_VRMF}.bff"
if [ ! -f "$BFF_SRC" ]; then
    log "ERROR: expected BFF not found at $BFF_SRC"
    log "       Check mkinstallp output above for errors."
    exit 1
fi

mv "$BFF_SRC" "$BFF_PATH"
ls -l "$BFF_PATH"
log "Package ready: $BFF_PATH"

log "=== $STAGE_NAME complete ==="
