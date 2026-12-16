#!/bin/sh
set -eu

# Source shared environment (defines STAGING, EMBEDDED, EMBEDDED_DESTDIR, etc.)
SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=/dev/null
. "$SCRIPT_DIR/../lib/env.sh"

STAGE_NAME="11-assemble"
LOG="$BUILD_DIR/logs/$STAGE_NAME.log"

# Redirect all output to log file (follow with: tail -f "$LOG")
mkdir -p "$BUILD_DIR/logs"
exec > "$LOG" 2>&1

log "=== Stage: $STAGE_NAME ==="

# --- Input validation ---
: "${AGENT_VERSION:?AGENT_VERSION must be set}"
: "${AGENT_VRMF:?AGENT_VRMF must be set}"
: "${STAGING:?STAGING must be set}"
: "${EMBEDDED_DESTDIR:?EMBEDDED_DESTDIR must be set}"
: "${BUILD_DIR:?BUILD_DIR must be set}"

# --- Cleanup on failure ---
cleanup() {
    if [ $? -ne 0 ]; then
        log "ERROR: $STAGE_NAME failed. Removing partial outputs."
        # Remove only the files written by this stage; leave earlier stage outputs intact.
        rm -f "$STAGING/etc/datadog-agent/datadog.yaml.example"
        rm -rf "$STAGING/etc/datadog-agent/conf.d"
        rm -rf "$EMBEDDED_DESTDIR/share/installp"
    fi
}
trap cleanup EXIT

# ─── Step 1: Pre-flight — verify agent binary exists ──────────────────────────
#
# The agent binary is the primary deliverable. If it is absent the staging
# tree is incomplete and packaging will produce a broken BFF.

AGENT_BIN="$STAGING/opt/datadog-agent/bin/agent/agent-bin"
if [ ! -f "$AGENT_BIN" ]; then
    log "ERROR: agent binary not found at $AGENT_BIN"
    log "       Did Stage 04 (04-agent) complete successfully?"
    exit 1
fi
log "Pre-flight: agent binary found at $AGENT_BIN"

# ─── Step 1b: Check load-time dependencies of shipped libraries ───────────────
#
# Every library and Python extension must load on a host with only base AIX
# plus the package: no import by stored path (e.g. /opt/freeware/lib, which
# bypasses LIBPATH), and no import of a library the package does not ship.

log "Checking XCOFF imports of shipped libraries"
sh "$SCRIPT_DIR/../lib/check-xcoff-imports.sh" "$STAGING/opt/datadog-agent" \
    "$EMBEDDED_DESTDIR" "$STAGING/opt/datadog-agent/rtloader"

# ─── Step 2: Copy main config example ─────────────────────────────────────────
#
# Install the upstream datadog.yaml as a .example file so the operator can copy
# and edit it. The agent will not start without a real datadog.yaml; the .example
# suffix makes it clear that manual configuration is required.

log "Copying main config example"
mkdir -p "$STAGING/etc/datadog-agent"
cp "$AGENT_SRC/cmd/agent/dist/datadog.yaml" \
    "$STAGING/etc/datadog-agent/datadog.yaml.example"
log "Config example written to $STAGING/etc/datadog-agent/datadog.yaml.example"

# ─── Step 2b: Install default check configs ───────────────────────────────────
#
# Copy conf.yaml.default files for the system checks that work on AIX.
# These enable the checks automatically on first install without any operator
# action — the same behaviour as Linux packages.
# network is excluded: datadog_checks.network is not bundled in the embedded
# Python, so including its default config would produce a permanent loading
# error in agent status.

log "Installing check configs"
# inv agent.build (stage 04) populates bin/agent/dist/conf.d/ with the check
# configs for AIX_CORECHECKS (defined in tasks/core_checks.py).  Copy that
# output directly — no list to maintain here.
DIST_CONFD=$AGENT_SRC/bin/agent/dist/conf.d
STAGING_CONFD="$STAGING/etc/datadog-agent/conf.d"
if [ ! -d "$DIST_CONFD" ]; then
    log "ERROR: $DIST_CONFD not found — did Stage 04 complete successfully?"
    exit 1
fi
mkdir -p "$STAGING_CONFD"
cp -r "$DIST_CONFD/." "$STAGING_CONFD/"
log "Check configs installed from $DIST_CONFD"

# ─── Step 2c: Install sitecustomize.py ────────────────────────────────────────
#
# On AIX, pydantic_core's bundled libunwind.a(libunwind.so.1) has an undefined
# reference to __xlcxx_personality_v0 (from the XLC++ ABI library libc++abi.a).
# GCC-compiled Python does not load libc++abi.a automatically, so importing
# pydantic_core fails with "Could not load dynamic library" at runtime.
#
# sitecustomize.py is executed by Python on every startup before any user code.
# We use it to pre-load /usr/lib/libc++abi.a with RTLD_GLOBAL so that
# __xlcxx_personality_v0 is available when pydantic_core (or any other C++
# extension using libunwind) is imported.

SITECUSTOMIZE_SRC="$SCRIPT_DIR/../sitecustomize.py"
PYTHON_LIB_DIR="$EMBEDDED_DESTDIR/lib/python${PYTHON_MAJ_MIN}"
if [ ! -f "$SITECUSTOMIZE_SRC" ]; then
    log "ERROR: sitecustomize.py not found at $SITECUSTOMIZE_SRC"
    exit 1
fi
if [ ! -d "$PYTHON_LIB_DIR" ]; then
    log "ERROR: Python lib dir not found at $PYTHON_LIB_DIR"
    log "       Did Stage 02 (02-python) complete successfully?"
    exit 1
fi
cp "$SITECUSTOMIZE_SRC" "$PYTHON_LIB_DIR/sitecustomize.py"
# Remove any stale .pyc that may have been compiled against an older version of
# this file in a previous build. The .pyc is not needed in the BFF — Python
# regenerates it on first import on the target host.
rm -f "$PYTHON_LIB_DIR/__pycache__"/sitecustomize.*.pyc
log "sitecustomize.py installed to $PYTHON_LIB_DIR/sitecustomize.py"

# ─── Step 3: Create required empty directories ────────────────────────────────
#
# mkinstallp will include these directories in the package so that installp
# creates them on the target system. The agent and its postinst script expect
# them to exist at runtime.

log "Creating required runtime directories"
mkdir -p "$STAGING/var/log/datadog"
chmod 750 "$STAGING/var/log/datadog"
mkdir -p "$STAGING/var/run/datadog"
mkdir -p "$STAGING/opt/datadog-agent/run"
mkdir -p "$STAGING/opt/datadog-agent/checks.d"
mkdir -p "$STAGING/opt/datadog-agent/conf.d"
mkdir -p "$STAGING/etc/datadog-agent/checks.d"
log "Runtime directories created"

# ─── Step 4: Copy package lifecycle scripts into the staging tree ──────────────
#
# mkinstallp requires lifecycle scripts to be present at their final installed
# path inside the staging tree. The gen.template.in references them at
# /opt/datadog-agent/embedded/share/installp/<name>. They must be executable.
#
# Fail clearly if any script is missing rather than producing a BFF that silently
# has no pre/post install hooks.

log "Copying package lifecycle scripts"
SCRIPTS_DIR="$EMBEDDED_DESTDIR/share/installp"
mkdir -p "$SCRIPTS_DIR"
# mkinstallp checks lifecycle scripts at their absolute installed path, not
# relative to the staging tree. Copy them to BOTH the staging tree (so they
# are included in the BFF) AND the installed path (so mkinstallp can find
# them when building the BFF on the same host that will run the agent).
SCRIPTS_INSTALLED="$EMBEDDED/share/installp"
mkdir -p "$SCRIPTS_INSTALLED"
PKGSCRIPTS_SRC="$SCRIPT_DIR/../package-scripts"

# Note: postrm is intentionally excluded. On AIX, installp removes tracked files
# *before* running post-remove scripts, so a postrm stored at
# /opt/datadog-agent/embedded/share/installp/postrm would be deleted before it
# could be called. All deinstallation cleanup is handled by unconfig, which is
# stored in liblpp.a and runs reliably before file removal.
for script in preinst postinst config unconfig prerm; do
    SRC="$PKGSCRIPTS_SRC/$script"
    if [ ! -f "$SRC" ]; then
        log "ERROR: package script not found: $SRC"
        log "       All five lifecycle scripts (preinst postinst config unconfig prerm)"
        log "       must exist under packaging/aix/package-scripts/ before running this stage."
        exit 1
    fi
    cp "$SRC" "$SCRIPTS_DIR/$script"
    chmod 755 "$SCRIPTS_DIR/$script"
    cp "$SRC" "$SCRIPTS_INSTALLED/$script"
    chmod 755 "$SCRIPTS_INSTALLED/$script"
    log "  Staging:   $SCRIPTS_DIR/$script"
    log "  Installed: $SCRIPTS_INSTALLED/$script"
done
log "All package lifecycle scripts installed"

# render-datadog-config.py is a helper invoked by the "config" script above
# (not a lifecycle script itself), staged alongside them for the same reason:
# it must exist at its final installed path for "config" to find it at
# install time.
RENDER_SCRIPT_SRC="$PKGSCRIPTS_SRC/render-datadog-config.py"
if [ ! -f "$RENDER_SCRIPT_SRC" ]; then
    log "ERROR: render-datadog-config.py not found: $RENDER_SCRIPT_SRC"
    exit 1
fi
cp "$RENDER_SCRIPT_SRC" "$SCRIPTS_DIR/render-datadog-config.py"
cp "$RENDER_SCRIPT_SRC" "$SCRIPTS_INSTALLED/render-datadog-config.py"
log "render-datadog-config.py installed to $SCRIPTS_DIR and $SCRIPTS_INSTALLED"

# ─── Step 5: Set correct ownership ────────────────────────────────────────────
#
# mkinstallp records the owning uid:gid of every file and directory in the
# generated BFF. If files are owned by a build user rather than root, installp
# will install them with that non-root ownership on the target system, which
# causes permission errors at runtime. chown -h (portable spelling: -Rh) also
# fixes symbolic link ownership without following the link target.

# ─── Step 5b: Remove build-only static archives ──────────────────────────────
#
# Static archives (.a without a shared member) in embedded/lib are build-time
# artefacts used when compiling Python and its C extensions. Nothing in the
# installed package needs them at runtime — all consumers link statically.
#
# Shipping these archives is actively harmful: the agent wrapper puts
# embedded/lib first in LIBPATH, so they shadow the system libraries of the
# same name. When a user runs `pip install ibm_db` (or any C extension that
# depends on e.g. libz), the linker finds our static-only libz.a first,
# has no shared member to use for dynamic linking, and fails. Removing the
# archives lets the linker fall through to the system versions (zlibNX, etc.)
# which are proper shared libraries.
for _lib in \
    "$EMBEDDED_DESTDIR/lib/libz.a" \
    "$EMBEDDED_DESTDIR/lib/libbz2.a" \
; do
    if [ -f "$_lib" ]; then
        log "Removing build-only static archive: $_lib"
        rm -f "$_lib"
    fi
done

log "Setting root ownership on staging tree"
chown -Rh 0:0 "$STAGING/opt" "$STAGING/etc" "$STAGING/var"
log "Ownership set"

# ─── Step 6: Print staging tree size summary ──────────────────────────────────
#
# Provides a quick sanity check that key components were built and are present.
# du -s prints single-directory totals in 512-byte blocks (AIX default).
# Use || true so a missing optional directory (e.g. rtloader if not yet built)
# does not abort the summary.

log "Staging tree size summary:"
du -s \
    "$STAGING/opt/datadog-agent/bin" \
    "$STAGING/opt/datadog-agent/embedded/lib" \
    "$STAGING/opt/datadog-agent/rtloader" 2>/dev/null || true

log "=== $STAGE_NAME complete ==="
