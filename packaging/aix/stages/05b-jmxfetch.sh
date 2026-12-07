#!/bin/sh
set -eu

# Source shared environment (defines STAGING, BUILD_DIR, etc.)
SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=/dev/null
. "$SCRIPT_DIR/../lib/env.sh"

STAGE_NAME="05b-jmxfetch"
LOG="$BUILD_DIR/logs/$STAGE_NAME.log"

# JMXFetch fat JAR from Maven Central — GitHub releases carry no artifacts.
JMXFETCH_VERSION="0.52.1"
JMXFETCH_SHA256="6dafbc4951978182e1580aa0f04097868ab827357c0c49f71210d879870e75a2"
JMXFETCH_JAR="jmxfetch-${JMXFETCH_VERSION}-jar-with-dependencies.jar"
JMXFETCH_URL="https://repo1.maven.org/maven2/com/datadoghq/jmxfetch/${JMXFETCH_VERSION}/${JMXFETCH_JAR}"

# Same LICENSE file and pin as deps/maven/maven.MODULE.bazel.
JMXFETCH_LICENSE_SHA256="760a910fd92b093c99fa4997649ea450eb36e9a531d7cd9f02872ced181923fc"
JMXFETCH_LICENSE_URL="https://raw.githubusercontent.com/DataDog/jmxfetch/${JMXFETCH_VERSION}/LICENSE"

# sha256 via openssl — AIX has no sha256sum, and openssl ships with the OS.
sha256() {
    openssl dgst -sha256 "$1" | awk '{print $NF}'
}

# fetch_cached URL DEST SHA256 — download once, verify, keep in $BUILD_DIR/sources.
# A failed transfer never reaches the cache; retry the download instead.
fetch_cached() {
    _url=$1; _dest=$2; _sum=$3
    if [ ! -f "$_dest" ]; then
        _try=0
        while [ "$_try" -lt 2 ]; do
            log "Downloading $(basename "$_dest")"
            if curl -fSL -o "$_dest.tmp" "$_url" && mv "$_dest.tmp" "$_dest"; then
                break
            fi
            rm -f "$_dest.tmp" "$_dest"
            _try=$((_try + 1))
        done
        if [ ! -f "$_dest" ]; then
            log "ERROR: download failed for $(basename "$_dest")"
            return 1
        fi
    else
        log "Using cached $(basename "$_dest")"
    fi
    ACTUAL=$(sha256 "$_dest")
    if [ "$ACTUAL" != "$_sum" ]; then
        log "ERROR: checksum mismatch for $(basename "$_dest") (expected $_sum, got $ACTUAL)"
        rm -f "$_dest"
        return 1
    fi
    return 0
}

# Redirect all output to log file (follow with: tail -f $LOG)
mkdir -p "$BUILD_DIR/logs"
exec > "$LOG" 2>&1

log "=== Stage: $STAGE_NAME ==="

# --- Input validation ---
: "${STAGING:?STAGING must be set}"
: "${BUILD_DIR:?BUILD_DIR must be set}"

# --- Cleanup on failure ---
cleanup() {
    if [ $? -ne 0 ]; then
        log "ERROR: $STAGE_NAME failed. Removing partial outputs."
        rm -f "$STAGING/opt/datadog-agent/bin/agent/dist/jmx/jmxfetch.jar"
        rm -f "$STAGING/opt/datadog-agent/LICENSES/LICENSE-jmxfetch"
    fi
}
trap cleanup EXIT

SOURCES="$BUILD_DIR/sources"
mkdir -p "$SOURCES"

# ─── Step 1: Download jar and license ────────────────────────────────────────

fetch_cached "$JMXFETCH_URL" "$SOURCES/$JMXFETCH_JAR" "$JMXFETCH_SHA256"
fetch_cached "$JMXFETCH_LICENSE_URL" "$SOURCES/jmxfetch-${JMXFETCH_VERSION}-LICENSE" "$JMXFETCH_LICENSE_SHA256"

# ─── Step 2: Install into the staging tree ────────────────────────────────────
#
# Agent resolves the JAR at <agent dir>/dist/jmx/jmxfetch.jar and spawns it
# with the system `java` (IBM J9 8 at /usr/java8_64, on PATH via agent-wrapper.sh).
JMX_DIR="$STAGING/opt/datadog-agent/bin/agent/dist/jmx"
log "Installing JMXFetch jar to $JMX_DIR/jmxfetch.jar"
mkdir -p "$JMX_DIR"
rm -f "$JMX_DIR/jmxfetch.jar"
cp "$SOURCES/$JMXFETCH_JAR" "$JMX_DIR/jmxfetch.jar"
chmod 644 "$JMX_DIR/jmxfetch.jar"

# Third-party attribution, like the Bazel packages do for the jar.
LICENSES_DIR="$STAGING/opt/datadog-agent/LICENSES"
log "Installing JMXFetch license to $LICENSES_DIR/LICENSE-jmxfetch"
mkdir -p "$LICENSES_DIR"
cp "$SOURCES/jmxfetch-${JMXFETCH_VERSION}-LICENSE" "$LICENSES_DIR/LICENSE-jmxfetch"

log "=== $STAGE_NAME complete ==="
