# shellcheck shell=sh
# lib/env.sh — shared environment sourced by every stage script
#
# Usage: . "$SCRIPT_DIR/../lib/env.sh"   (from a stages/NN-name.sh script)
#        . "$SCRIPT_DIR/lib/env.sh"      (from build.sh)
#
# This file is sourced, never executed directly. Callers control set -e/set -u.
# No validation of required variables is done here; each script validates its
# own inputs after sourcing this file.
# AGENT_SRC is resolved automatically from $0 — callers do not need to pre-set
# any variable before sourcing this file.

# AIX's default locale crashes invoke's stdout handler on gotestsum's unicode.
export PYTHONIOENCODING=utf-8
export LC_ALL=en_US.UTF-8

# ── Python version ────────────────────────────────────────────────────────────
PYTHON_VERSION="3.13.18"
PYTHON_MAJ_MIN="${PYTHON_VERSION%.*}"   # e.g. 3.13
export PYTHON_VERSION PYTHON_MAJ_MIN

# ── Rust SDK version ──────────────────────────────────────────────────────────
# IBM Rust SDK for AIX. The SDK is installed at /opt/freeware/lib/RustSDK/<ver>/bin.
# Used for the Python-extension build stages; saluki's own Rust version is
# installed separately by setup-host.sh. All stage scripts reference
# $RUST_VERSION; update only this one line to upgrade.
RUST_VERSION="1.96"
export RUST_VERSION

# ── Build tree layout ─────────────────────────────────────────────────────────

BUILD_DIR=/opt/dd-build
STAGING=$BUILD_DIR/staging

# ── Agent source tree ─────────────────────────────────────────────────────────
# AGENT_SRC is resolved by walking up from the current directory to the nearest
# .git ancestor. Scripts sourcing env.sh must be run from within the agent
# repo (relying on the cwd makes the resolution independent of how the caller
# is itself invoked).
_dir=$PWD
while [ "$_dir" != "/" ] && [ ! -e "$_dir/.git" ]; do
    _dir=$(dirname "$_dir")
done
if [ ! -e "$_dir/.git" ]; then
    printf 'ERROR: env.sh could not find a .git ancestor of %s\n' "$PWD" >&2
    printf '       Run the build from a checkout of the datadog-agent source repo.\n' >&2
    exit 1
fi
AGENT_SRC=$_dir
unset _dir
export AGENT_SRC

# ── Agent Data Plane (saluki) version ────────────────────────────────────────
# Pinned in deps/agent_data_plane/agent_data_plane.MODULE.bazel. Used by
# 00-checkout.sh to clone saluki at this tag, and by setup-host.sh to install
# the Rust SDK version saluki pins. Pre-set the variable to override.
if [ -z "${AGENT_DATA_PLANE_VERSION:-}" ]; then
    _adp_module="$AGENT_SRC/deps/agent_data_plane/agent_data_plane.MODULE.bazel"
    if [ -f "$_adp_module" ]; then
        AGENT_DATA_PLANE_VERSION=$(sed -n 's/^VERSION = "\(.*\)".*/\1/p' "$_adp_module" | head -1)
    fi
    if [ -z "${AGENT_DATA_PLANE_VERSION:-}" ]; then
        printf 'ERROR: env.sh could not read AGENT_DATA_PLANE_VERSION from %s\n' "$_adp_module" >&2
        printf '       Is the source tree complete? Pre-set the variable to override.\n' >&2
        exit 1
    fi
fi
unset _adp_module
export AGENT_DATA_PLANE_VERSION

# DESTDIR approach (critical — read before modifying):
#   EMBEDDED     = final install path baked into all binaries at configure time
#                  (sys.prefix, _sysconfigdata, XCOFF loader sections)
#   EMBEDDED_DESTDIR = where files actually land during the build (staging tree)
#
# All ./configure calls use --prefix=$EMBEDDED.
# All make install calls use DESTDIR=$STAGING.
# All compiler -I/-L flags point to $EMBEDDED_DESTDIR (where files are during build).
# Never pass $EMBEDDED_DESTDIR to --prefix; never pass $EMBEDDED to -L or -I.
EMBEDDED=/opt/datadog-agent/embedded
EMBEDDED_DESTDIR=$STAGING/opt/datadog-agent/embedded

INTEGRATIONS_CORE=$BUILD_DIR/integrations-core
SALUKI_SRC=$BUILD_DIR/saluki
WHEEL_CACHE=$BUILD_DIR/wheel-cache
LIB_CACHE=$BUILD_DIR/lib-cache

# Number of available CPUs — nproc does not exist on AIX; lsdev is in /usr/sbin
NPROC=$(/usr/sbin/lsdev -Cc processor | wc -l | tr -d ' ')

export BUILD_DIR STAGING EMBEDDED EMBEDDED_DESTDIR INTEGRATIONS_CORE SALUKI_SRC WHEEL_CACHE LIB_CACHE NPROC

# ── PATH ─────────────────────────────────────────────────────────────────────
# Set PATH early (before the AGENT_VERSION detection below runs python3.12),
# so sourcing env.sh doesn't depend on the caller's PATH having /opt/freeware/bin.
PATH=$BUILD_DIR/bin:/opt/go/bin:/opt/freeware/bin:/usr/sbin:/usr/bin:/bin:$PATH
export PATH

# ── Agent version variables ───────────────────────────────────────────────────
# AGENT_VERSION: auto-detected from the source tree if not already set.
# AGENT_BUILD: required input — must be set by the caller (cannot be derived).
# AGENT_VRMF: four-component installp version string, derived here once both
#             AGENT_VERSION and AGENT_BUILD are known.

if [ -z "${AGENT_VERSION:-}" ]; then
    AGENT_VERSION=$(cd "$AGENT_SRC" && \
        python3.12 -m invoke agent.version --url-safe --include-git 2>&1)
    if [ -z "$AGENT_VERSION" ]; then
        printf 'ERROR: env.sh: invoke agent.version returned empty output from %s\n' "$AGENT_SRC" >&2
        exit 1
    fi
fi

if [ -n "${AGENT_BUILD:-}" ]; then
    AGENT_VRMF=$(printf '%s' "$AGENT_VERSION" | sed 's/\([0-9]*\.[0-9]*\.[0-9]*\).*/\1/').$(printf '%s' "$AGENT_BUILD" | sed 's/\..*//')

    # --- Output artifact path ---
    BFF_PATH="$BUILD_DIR/datadog-agent-${AGENT_VERSION}-${AGENT_BUILD}.aix.ppc64.bff"
fi

export AGENT_VERSION AGENT_BUILD AGENT_VRMF BFF_PATH

# ── Toolchain ─────────────────────────────────────────────────────────────────

# Private gcc/g++ -> gcc-8 symlinks in $BUILD_DIR/bin (first on PATH). This
# lets us set CC=gcc (the generic name) so Python records 'gcc' in
# _sysconfigdata_, and customers can build C extensions with any gcc version
# in their PATH. /opt/freeware/bin/gcc points to gcc-13 by default; using a
# private directory avoids clobbering that symlink.
mkdir -p "$BUILD_DIR/bin"
ln -sf /opt/freeware/bin/gcc-8 "$BUILD_DIR/bin/gcc"
ln -sf /opt/freeware/bin/g++-8 "$BUILD_DIR/bin/g++"

CC=gcc
CXX=g++
NM="/usr/bin/nm -X64"
ARFLAGS="-X64 -cru"
OBJECT_MODE=64
# gcc-8 checks AIX_OBJECT_MODE (not OBJECT_MODE) for startup-file selection.
# Without it, gcc-8 passes 32-bit /lib/crt0.o to ld, which ld running in
# 64-bit mode rejects. AIX_OBJECT_MODE=64 makes gcc-8 use /lib/crt0_64.o.
AIX_OBJECT_MODE=64

export CC CXX NM ARFLAGS OBJECT_MODE AIX_OBJECT_MODE

# ── Compiler/linker flags ─────────────────────────────────────────────────────
# -I and -L always reference $EMBEDDED_DESTDIR (staging), not $EMBEDDED (final path).

CFLAGS="-maix64"
CXXFLAGS="-maix64"
# -Wl,-bbigtoc: remove the 64KB TOC limit (required for large libs like OpenSSL and Python)
# -Wl,-brtl:    enable runtime linking for dlopen support
LDFLAGS="-maix64 -Wl,-brtl -Wl,-bbigtoc -L$EMBEDDED_DESTDIR/lib"
CPPFLAGS="-I$EMBEDDED_DESTDIR/include"

export CFLAGS CXXFLAGS LDFLAGS CPPFLAGS

# ── PATH and Go toolchain ─────────────────────────────────────────────────────

GOPATH="$BUILD_DIR/gopath"
GOROOT=/opt/go
CGO_ENABLED=1
CGO_CFLAGS="-I/opt/freeware/include"
CGO_LDFLAGS="-L/opt/freeware/lib -L/opt/freeware/lib64"
GOPROXY=https://proxy.golang.org,direct
# Use the locally installed Go toolchain — prevents auto-download of a newer
# toolchain version (go.mod may require a newer patch than is installed).
# Auto-download spawns extra processes and consumes significant memory on AIX.
GOTOOLCHAIN=local
# On hosts with at least 4 GiB of RAM, allow one compiler (go build, rustc)
# per 4 GiB of memory and cap each Go compiler's heap at 3 GiB, leaving 1 GiB
# of margin for each. Uncapped rustc processes exhaust paging space on small
# hosts during cold agent-data-plane builds and get SIGKILLed.
_mem_kb=$(lsattr -El sys0 -a realmem 2>/dev/null | awk '{print $2}')
if [ -n "$_mem_kb" ] && [ "$_mem_kb" -ge 4194304 ]; then
    GOFLAGS="-p=$((_mem_kb / 4194304))"
    GOMEMLIMIT=3GiB
    CARGO_BUILD_JOBS=$((_mem_kb / 4194304))
    export GOFLAGS GOMEMLIMIT CARGO_BUILD_JOBS
fi
unset _mem_kb
# Redirect the Go build cache off /tmp (which is only 12 GB) to the larger
# build volume so that large packages like datadogV2 don't exhaust /tmp.
GOCACHE=/opt/dd-build/gocache
# Keep Cargo's registry and cache on the build volume. Some Python packages
# build Rust extensions through Cargo, and its default root-owned location can
# exhaust the smaller root filesystem.
CARGO_HOME=$BUILD_DIR/cargo-home
# Give the build its own temp dir instead of the shared /tmp, so it is not
# affected by a full /tmp or by unrelated files other processes leave there
# (which can, for example, confuse cargo's workspace-root lookup during
# wheel builds).
TMPDIR=/opt/dd-build/buildtmp
# Keep pip's cache on the build volume: jobs run as root (HOME=/) and pip
# would default its cache to /.cache/pip on the small root filesystem.
# setup-host.sh also exports this before its own pip bootstrap, which runs
# before this file is sourced.
PIP_CACHE_DIR=$BUILD_DIR/pip-cache
mkdir -p "$GOCACHE" "$CARGO_HOME" "$TMPDIR" "$PIP_CACHE_DIR"

export PATH GOPATH GOROOT CGO_ENABLED CGO_CFLAGS CGO_LDFLAGS GOPROXY GOTOOLCHAIN GOCACHE CARGO_HOME TMPDIR PIP_CACHE_DIR

# ── Utility functions ─────────────────────────────────────────────────────────

# log MESSAGE ...
#   Print a timestamped log line to stdout.
log() {
    printf '[%s] %s\n' "$(date '+%Y-%m-%dT%H:%M:%S')" "$*"
}

# sentinel_done STAGE_NAME
#   Returns 0 (true) if the stage sentinel file exists, 1 (false) otherwise.
sentinel_done() {
    [ -f "$BUILD_DIR/.done/$1" ]
}

# sentinel_mark STAGE_NAME
#   Create the sentinel file that marks STAGE_NAME as complete.
sentinel_mark() {
    mkdir -p "$BUILD_DIR/.done"
    touch "$BUILD_DIR/.done/$1"
}
