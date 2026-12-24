#!/bin/sh
set -eu

# Source shared environment (defines STAGING, EMBEDDED, EMBEDDED_DESTDIR, etc.)
SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=/dev/null
. "$SCRIPT_DIR/../lib/env.sh"

STAGE_NAME="08-checks-base"
SENTINEL="$BUILD_DIR/.done/$STAGE_NAME"

log "=== Stage: $STAGE_NAME ==="

# --- Idempotency check ---
if [ -f "$SENTINEL" ]; then
    log "Already complete (sentinel: $SENTINEL) — skipping."
    exit 0
fi

# --- Input validation ---
: "${STAGING:?STAGING must be set}"
: "${EMBEDDED_DESTDIR:?EMBEDDED_DESTDIR must be set}"
: "${BUILD_DIR:?BUILD_DIR must be set}"
: "${INTEGRATIONS_CORE:?INTEGRATIONS_CORE must be set}"

PIP=$EMBEDDED_DESTDIR/bin/pip${PYTHON_MAJ_MIN}

# --- Pre-flight checks ---
if [ ! -x "$PIP" ]; then
    log "ERROR: $PIP not found — did Stage 02 (02-python) complete successfully?"
    exit 1
fi

if [ ! -f "$INTEGRATIONS_CORE/datadog_checks_base/pyproject.toml" ]; then
    log "ERROR: $INTEGRATIONS_CORE/datadog_checks_base/pyproject.toml not found"
    log "       Did Stage 00 (00-checkout) clone integrations-core at the correct commit?"
    exit 1
fi

if [ ! -f "$INTEGRATIONS_CORE/datadog_checks_downloader/pyproject.toml" ]; then
    log "ERROR: $INTEGRATIONS_CORE/datadog_checks_downloader/pyproject.toml not found"
    log "       Did Stage 00 (00-checkout) clone integrations-core at the correct commit?"
    exit 1
fi

# Step 1c pulls securesystemslib[pynacl]; pynacl must come from Stage 06 —
# pip can't build it here (its isolated cffi fails to link with .__lwsync).
if ! "$EMBEDDED_DESTDIR/bin/python${PYTHON_MAJ_MIN}" -c 'import nacl.bindings' 2>/dev/null; then
    log "ERROR: pynacl is not installed in the embedded Python"
    log "       Re-run Stage 06 to build it: rm $BUILD_DIR/.done/06-python-extensions"
    exit 1
fi

# --- Cleanup on failure ---
# pip installs are not easy to roll back; the sentinel not being written is
# sufficient to trigger a re-run.
cleanup() {
    if [ $? -ne 0 ]; then
        log "ERROR: $STAGE_NAME failed."
        log "       Re-run after fixing the error by deleting the sentinel:"
        log "       rm $SENTINEL"
        log "       Common causes:"
        log "         - Native deps (pydantic-core, cryptography, pynacl) not installed: ensure Stages 06 and 07 completed"
        log "         - Network access required for transitive pure-Python deps from PyPI"
        log "         - integrations-core not checked out: ensure INTEGRATIONS_CORE=$INTEGRATIONS_CORE is correct"
    fi
}
trap cleanup EXIT

# ─── Step 1: Install datadog-checks-base ──────────────────────────────────────
#
# Install datadog-checks-base from the pinned integrations-core checkout with
# full dependency resolution. pip resolves all transitive pure-Python deps
# (pyyaml, requests, prometheus_client, etc.) from PyPI. Native deps
# (pydantic-core, cryptography) were already installed from Stages 06-07 at
# satisfying versions; pip detects they satisfy the requirements and does not
# attempt to download or rebuild them.

log "Installing datadog-checks-base from $INTEGRATIONS_CORE/datadog_checks_base"
$PIP install "$INTEGRATIONS_CORE/datadog_checks_base"
log "datadog-checks-base installed successfully"

# ─── Step 1b: Install datadog-checks-base [deps] extra packages ───────────────
#
# Read the [deps] extra directly from pyproject.toml and install everything
# except ddtrace. Versions are taken from pyproject.toml so they stay in sync
# with integrations-core automatically.
#
# ddtrace is skipped: it requires the cmake Python package as a build
# dependency, which itself cannot be built from source on AIX. ddtrace is a
# Datadog APM tracing library not needed for core infrastructure checks.
#
# jellyfish is a Rust extension that builds using the IBM Rust SDK.
# The Rust SDK must be on PATH.

log "Reading [deps] extra from $INTEGRATIONS_CORE/datadog_checks_base/pyproject.toml"
DEPS_FILE="$BUILD_DIR/.deps-extra.txt"
python3.12 << PYEOF > "$DEPS_FILE"
import tomllib, sys
with open("$INTEGRATIONS_CORE/datadog_checks_base/pyproject.toml", "rb") as f:
    t = tomllib.load(f)
deps = t["project"]["optional-dependencies"].get("deps", [])
for d in deps:
    # Skip ddtrace: requires cmake Python package which cannot be built on AIX
    if d.lower().startswith("ddtrace"):
        print(f"# skipped: {d}", file=sys.stderr)
        continue
    # Skip Windows-only deps
    if "sys_platform" in d and "win32" in d:
        continue
    print(d)
PYEOF
log "Deps to install ($(wc -l < "$DEPS_FILE") packages, ddtrace skipped):"
cat "$DEPS_FILE"

log "Installing datadog-checks-base [deps] (excluding ddtrace)"
# Pin maturin in the isolated build envs (jellyfish sdist): maturin 1.17.0 locks
# rustix 1.1.6, which fails to compile on AIX (termios/types.rs: expected u32,
# found i32). Keep in sync with the maturin pin in 06-python-extensions.sh.
# The pip pinned in 02-python.sh ignores PIP_CONSTRAINT in isolated build envs;
# only --build-constraint reaches them.
BUILD_CONSTRAINTS_FILE="$BUILD_DIR/.deps-build-constraints.txt"
echo "maturin==1.16.0" > "$BUILD_CONSTRAINTS_FILE"
# ARFLAGS="" prevents the cc-rs "ar -cru cq" double-operation conflict.
PATH="/opt/freeware/lib/RustSDK/${RUST_VERSION}/bin:$PATH" \
  ARFLAGS="" xargs "$PIP" install --no-cache-dir --build-constraint "$BUILD_CONSTRAINTS_FILE" < "$DEPS_FILE"
rm -f "$BUILD_CONSTRAINTS_FILE"
log "datadog-checks-base [deps] installed successfully"

# ─── Step 1c: Install datadog-checks-downloader ───────────────────────────────
# `agent integration install` downloads wheels via `python -m datadog_checks.downloader`;
# the other platforms ship it as a base package (deps/agent_integrations/source_packages.bzl).
# Install before the freeze so its deps land in constraints.txt.

log "Installing datadog-checks-downloader from $INTEGRATIONS_CORE/datadog_checks_downloader"
$PIP install "$INTEGRATIONS_CORE/datadog_checks_downloader[deps]"
# pip only warns if the [deps] extra is missing; fail instead.
"$EMBEDDED_DESTDIR/bin/python${PYTHON_MAJ_MIN}" -c 'import tuf, in_toto, securesystemslib, nacl.bindings' || {
    log "ERROR: datadog-checks-downloader installed without its TUF/in-toto stack"
    exit 1
}
log "datadog-checks-downloader installed successfully"

# ─── Step 2: Freeze installed state to constraints file ───────────────────────
#
# Freeze the complete installed state into a constraints file. Stage 09 passes
# this to every check install so pip pins all transitive deps to the exact same
# versions rather than resolving to whatever is latest on PyPI at build time.
# Any missing dep that has no AIX-compatible wheel will fail loudly here rather
# than silently at runtime.

log "Freezing installed packages to $STAGING/constraints.txt"
$PIP freeze > "$STAGING/constraints.txt"
log "Constraints written to $STAGING/constraints.txt ($(wc -l < "$STAGING/constraints.txt") packages)"

# --- Mark complete ---
mkdir -p "$(dirname "$SENTINEL")"
touch "$SENTINEL"
log "=== $STAGE_NAME complete ==="
