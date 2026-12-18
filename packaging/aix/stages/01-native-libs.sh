#!/bin/sh
set -eu

# Source shared environment (defines STAGING, EMBEDDED, EMBEDDED_DESTDIR, etc.)
SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=/dev/null
. "$SCRIPT_DIR/../lib/env.sh"

STAGE_NAME="01-native-libs"
SENTINEL="$BUILD_DIR/.done/$STAGE_NAME"
LOG="$BUILD_DIR/logs/$STAGE_NAME.log"

# Redirect all output to log file (follow with: tail -f "$LOG")
mkdir -p "$BUILD_DIR/logs"
exec > "$LOG" 2>&1

log "=== Stage: $STAGE_NAME ==="

# --- Idempotency check ---
if [ -f "$SENTINEL" ]; then
    log "Already complete (sentinel: $SENTINEL) — skipping."
    exit 0
fi

# --- Input validation ---
: "${AGENT_VERSION:?AGENT_VERSION must be set}"
: "${STAGING:?STAGING must be set}"
: "${EMBEDDED:?EMBEDDED must be set}"
: "${EMBEDDED_DESTDIR:?EMBEDDED_DESTDIR must be set}"
: "${BUILD_DIR:?BUILD_DIR must be set}"
: "${NPROC:?NPROC must be set}"
: "${CC:?CC must be set}"
: "${CFLAGS:?CFLAGS must be set}"

# --- Cleanup on failure ---
CURRENT_LIB=
cleanup() {
    if [ $? -ne 0 ]; then
        log "ERROR: $STAGE_NAME failed (building: ${CURRENT_LIB:-unknown})."
        if [ -n "$CURRENT_LIB" ]; then
            log "Removing partial build directory for $CURRENT_LIB"
            rm -rf "$BUILD_DIR/build/$CURRENT_LIB"
        fi
    fi
}
trap cleanup EXIT

# --- Prepare source and build directories ---
mkdir -p "$BUILD_DIR/sources"
mkdir -p "$BUILD_DIR/build"
mkdir -p "$EMBEDDED_DESTDIR/bin"
mkdir -p "$EMBEDDED_DESTDIR/lib"
mkdir -p "$EMBEDDED_DESTDIR/lib/pkgconfig"
mkdir -p "$EMBEDDED_DESTDIR/include"
mkdir -p "$EMBEDDED_DESTDIR/share"

# ─── Version pins ──────────────────────────────────────────────────────────────
#
# Versions of built-from-source libraries are kept in sync with the Linux
# omnibus pipeline. Source of truth: deps/repos.MODULE.bazel.
#
# Libraries taken from AIX Toolbox (yum install <pkg>-devel) use whatever
# version is provided by the toolbox.
#
ZLIB_VERSION="1.3.2"
BZIP2_VERSION="1.0.8"
OPENSSL_VERSION="3.5.10"
OPENSSL_PATCH="openssl-3.5.10-aix-initfini-gcc.patch"
# The AIX patch of 3.5.10 is part of the cache key so that editing or dropping
# it rebuilds OpenSSL instead of restoring a stale archive from the cache
OPENSSL_CACHE_KEY="${OPENSSL_VERSION}-$(cksum < "$SCRIPT_DIR/../patches/$OPENSSL_PATCH" | cut -d' ' -f1)"
XZ_VERSION="5.8.4"
LIBXML2_VERSION="2.15.4"    # built from source (AIX Toolbox also available but we build)
LIBXML2_CONFIGURE_FLAGS="--without-python --with-schematron --disable-static"
# Flags are part of the cache key so a flag change rebuilds libxml2
LIBXML2_CACHE_KEY="${LIBXML2_VERSION}-$(echo "$LIBXML2_CONFIGURE_FLAGS" | cksum | cut -d' ' -f1)"
LIBXSLT_VERSION="1.1.45"   # built from source against the embedded libxml2
LIBXSLT_SHA256="9acfe68419c4d06a45c550321b3212762d92f41465062ca4ea19e632ee5d216e"
# Crypto off, as on Linux (deps/libxslt): libexslt would import libgcrypt.
LIBXSLT_CONFIGURE_FLAGS="--without-python --without-crypto --without-debugger --disable-static"
# Flags and the libxml2 cache key are part of the cache key, so a change to
# either rebuilds libxslt
LIBXSLT_CACHE_KEY="${LIBXSLT_VERSION}-$(echo "$LIBXSLT_CONFIGURE_FLAGS" | cksum | cut -d' ' -f1)-libxml2-${LIBXML2_CACHE_KEY}"

# These are sourced from AIX Toolbox (build from source fails on AIX)
LIBFFI_VERSION="3.4.4"     # yum install libffi-devel
NCURSES_VERSION="6.5"      # yum install ncurses-devel
READLINE_VERSION="8.2"     # yum install readline-devel
SQLITE_VERSION="3.54.1"    # built from source (amalgamation)
LIBICONV_VERSION="1.17"    # yum install libiconv
LIBUNWIND_VERSION="1.0"    # derived from /opt/freeware/lib/libgcc_s.a (GCC runtime)

# ─── Helpers ──────────────────────────────────────────────────────────────────

# AIX system tar does not support decompression flags (-z, -j, -J).
# Always decompress explicitly and pipe into tar xf -.
extract_gz() {
    gunzip -c "$1" | tar xf - -C "$2"
}

extract_xz() {
    xz -dc "$1" | tar xf - -C "$2"
}

# lib_done NAME VERSION — true if library is already installed to staging
lib_done() {
    [ -f "$BUILD_DIR/.done/01-lib-$1-$2" ]
}

# lib_mark NAME VERSION — record successful installation
lib_mark() {
    mkdir -p "$BUILD_DIR/.done"
    touch "$BUILD_DIR/.done/01-lib-$1-$2"
}

# ─── Per-library artifact cache ────────────────────────────────────────────────
#
# Built-from-source libraries (zlib, bzip2, OpenSSL, xz, sqlite, libxml2,
# libxslt) are archived after their first successful build. On subsequent clean
# builds, if the pinned version matches, the archive is restored directly into
# $STAGING — no recompile.
#
# Cache key: $LIB_CACHE/<name>-<version>.tar.gz (libxml2 adds a hash of its
# configure flags, OpenSSL a hash of its patch to the same end)
# Format:    cpio archive (relative to $STAGING), gzip-compressed.
#
# libxslt also hashes its configure flags and includes the libxml2 cache key.
#
# Toolbox libraries (libffi, ncurses, readline, libiconv) are not cached; they
# are simple file copies taking < 1 second.
#
mkdir -p "$LIB_CACHE"

# lib_cache_restore NAME VERSION
#   If a cache archive exists for NAME-VERSION, extract it into $STAGING,
#   mark the library done, and return 0. Returns 1 on cache miss.
lib_cache_restore() {
    _lcr_name=$1; _lcr_ver=$2
    _lcr_file="$LIB_CACHE/${_lcr_name}-${_lcr_ver}.tar.gz"
    if [ -f "$_lcr_file" ]; then
        log "${_lcr_name} ${_lcr_ver}: cache hit — restoring (skipping compile)"
        (cd "$STAGING" && gunzip -c "$_lcr_file" | cpio -idm 2>/dev/null)
        lib_mark "$_lcr_name" "$_lcr_ver"
        log "${_lcr_name} ${_lcr_ver}: restored from cache"
        return 0
    fi
    return 1
}

# lib_cache_save NAME VERSION PRE_TIMESTAMP_FILE
#   Pack all files added to $STAGING since PRE_TIMESTAMP_FILE into a cache
#   archive. Call immediately after make install, before lib_mark.
lib_cache_save() {
    _lcs_name=$1; _lcs_ver=$2; _lcs_pre=$3
    _lcs_file="$LIB_CACHE/${_lcs_name}-${_lcs_ver}.tar.gz"
    (cd "$STAGING" && find . -newer "$_lcs_pre" | cpio -o 2>/dev/null) | gzip > "$_lcs_file"
    log "${_lcs_name} ${_lcs_ver}: cached to $_lcs_file"
}

# stage_toolbox_lib LIB_NAME VERSION LIB64 HEADERS...
#   Copy a library and headers from AIX Toolbox into the staging tree.
#   LIB64 = full path of the 64-bit .a file
#   HEADERS = space-separated list of header source paths to copy
stage_toolbox_lib() {
    _name=$1; _ver=$2; _lib64=$3
    shift 3
    if lib_done "$_name" "$_ver"; then
        log "${_name} ${_ver} already staged — skipping"
        return 0
    fi
    log "Staging ${_name} ${_ver} (from AIX Toolbox)"
    if [ ! -f "$_lib64" ]; then
        log "ERROR: ${_name} library not found: $_lib64"
        log "       Install with: yum install ${_name}-devel"
        exit 1
    fi
    cp "$_lib64" "$EMBEDDED_DESTDIR/lib/"
    for _hdr in "$@"; do
        if [ -f "$_hdr" ]; then
            # Preserve one level of subdirectory (e.g. readline/readline.h)
            _subdir=$(dirname "$_hdr" | sed "s|/opt/freeware/include||")
            if [ -n "$_subdir" ] && [ "$_subdir" != "/" ] && [ "$_subdir" != "." ]; then
                mkdir -p "$EMBEDDED_DESTDIR/include/$_subdir"
                cp "$_hdr" "$EMBEDDED_DESTDIR/include/$_subdir/"
            else
                cp "$_hdr" "$EMBEDDED_DESTDIR/include/"
            fi
        fi
    done
    lib_mark "$_name" "$_ver"
    log "${_name} ${_ver} staged"
}

# ─── Open-file limit ──────────────────────────────────────────────────────────
# shellcheck disable=SC3045  # ulimit -n is supported by AIX sh (not POSIX sh)
ulimit -n 65536
# shellcheck disable=SC3045
log "Open-file limit raised to $(ulimit -n)"

# ─── Library build / stage functions ─────────────────────────────────────────
# Libraries are processed sequentially.
# Per-library sentinels allow re-runs to skip already-completed libraries.

# ── zlib (build from source) ──────────────────────────────────────────────────
if lib_done zlib "$ZLIB_VERSION"; then
    log "zlib ${ZLIB_VERSION} already installed — skipping"
elif lib_cache_restore zlib "$ZLIB_VERSION"; then
    :
else
    CURRENT_LIB="zlib-${ZLIB_VERSION}"
    log "Building zlib ${ZLIB_VERSION}"
    TARBALL="$BUILD_DIR/sources/zlib-${ZLIB_VERSION}.tar.gz"
    # Primary: GitHub releases (canonical, stable across versions)
    # Fallback: zlib.net (older releases moved to /fossils/)
    [ -f "$TARBALL" ] || curl -fSL -o "$TARBALL" \
        "https://github.com/madler/zlib/releases/download/v${ZLIB_VERSION}/zlib-${ZLIB_VERSION}.tar.gz" || \
        curl -fSL -o "$TARBALL" "https://zlib.net/fossils/zlib-${ZLIB_VERSION}.tar.gz" || \
        curl -fSL -o "$TARBALL" "https://zlib.net/zlib-${ZLIB_VERSION}.tar.gz"
    # Touch pre-timestamp before compile so install files are strictly newer (AIX has 1s mtime)
    _pre="$BUILD_DIR/.lib-pre-zlib"
    touch "$_pre"
    rm -rf "$BUILD_DIR/build/zlib-${ZLIB_VERSION}"
    extract_gz "$TARBALL" "$BUILD_DIR/build"
    cd "$BUILD_DIR/build/zlib-${ZLIB_VERSION}"
    # zlib's configure probes the compiler with a bare "$CC -c" (no CFLAGS), which fails under
    # OBJECT_MODE=64 (64-bit assembler vs gcc's default 32-bit dialect), so bake in -maix64.
    CC="$CC -maix64" ./configure --prefix="$EMBEDDED"
    make -j"$NPROC"
    make install DESTDIR="$STAGING"
    lib_cache_save zlib "$ZLIB_VERSION" "$_pre"
    rm -f "$_pre"
    cd "$BUILD_DIR"
    lib_mark zlib "$ZLIB_VERSION"
    log "zlib ${ZLIB_VERSION} done"
    CURRENT_LIB=
fi

# ── bzip2 (build from source, static only) ────────────────────────────────────
if lib_done bzip2 "$BZIP2_VERSION"; then
    log "bzip2 ${BZIP2_VERSION} already installed — skipping"
elif lib_cache_restore bzip2 "$BZIP2_VERSION"; then
    :
else
    CURRENT_LIB="bzip2-${BZIP2_VERSION}"
    log "Building bzip2 ${BZIP2_VERSION}"
    TARBALL="$BUILD_DIR/sources/bzip2-${BZIP2_VERSION}.tar.gz"
    [ -f "$TARBALL" ] || curl -fSL -o "$TARBALL" "https://sourceware.org/pub/bzip2/bzip2-${BZIP2_VERSION}.tar.gz"
    # Touch pre-timestamp before compile so install files are strictly newer (AIX has 1s mtime)
    _pre="$BUILD_DIR/.lib-pre-bzip2"
    touch "$_pre"
    rm -rf "$BUILD_DIR/build/bzip2-${BZIP2_VERSION}"
    extract_gz "$TARBALL" "$BUILD_DIR/build"
    cd "$BUILD_DIR/build/bzip2-${BZIP2_VERSION}"
    # AIX does not support Linux-style .so shared libs for bzip2 (gcc -shared + -Wl,-soname fails).
    # Build and install the static library only; Python links against libbz2.a at compile time.
    make CC="$CC" CFLAGS="$CFLAGS"
    make install PREFIX="$EMBEDDED" DESTDIR="$STAGING"
    lib_cache_save bzip2 "$BZIP2_VERSION" "$_pre"
    rm -f "$_pre"
    cd "$BUILD_DIR"
    lib_mark bzip2 "$BZIP2_VERSION"
    log "bzip2 ${BZIP2_VERSION} done"
    CURRENT_LIB=
fi

# ── OpenSSL (build from source) ───────────────────────────────────────────────
if lib_done openssl "$OPENSSL_CACHE_KEY"; then
    log "OpenSSL ${OPENSSL_CACHE_KEY} already installed — skipping"
elif lib_cache_restore openssl "$OPENSSL_CACHE_KEY"; then
    :
else
    CURRENT_LIB="openssl-${OPENSSL_VERSION}"
    log "Building OpenSSL ${OPENSSL_VERSION}"
    TARBALL="$BUILD_DIR/sources/openssl-${OPENSSL_VERSION}.tar.gz"
    # openssl.org/source redirects to GitHub for recent releases; use GitHub directly
    [ -f "$TARBALL" ] || curl -fSL -o "$TARBALL" \
        "https://github.com/openssl/openssl/releases/download/openssl-${OPENSSL_VERSION}/openssl-${OPENSSL_VERSION}.tar.gz" || \
        curl -fSL -o "$TARBALL" "https://www.openssl.org/source/openssl-${OPENSSL_VERSION}.tar.gz"
    # Touch pre-timestamp before compile so install files are strictly newer (AIX has 1s mtime)
    _pre="$BUILD_DIR/.lib-pre-openssl"
    touch "$_pre"
    rm -rf "$BUILD_DIR/build/openssl-${OPENSSL_VERSION}"
    extract_gz "$TARBALL" "$BUILD_DIR/build"
    cd "$BUILD_DIR/build/openssl-${OPENSSL_VERSION}"
    # Fix the AIX regression of 3.5.10 (-binitfini breaks gcc targets and
    # module unload tears down libcrypto). See the patch file header and
    # openssl/openssl#34201, openssl/openssl#34188. Drop when past 3.5.10.
    patch -p1 < "$SCRIPT_DIR/../patches/$OPENSSL_PATCH"
    # Hardening flags match the Linux omnibus/bazel build (deps/openssl.BUILD.bazel
    # DEFAULT_CONFIG): strip legacy/weak algorithms and the GOST engine.
    # no-zlib (not zlib-dynamic like Linux, on purpose): shared zlib can't be
    # dlopen'd on AIX.
    # -Wl,-blibpath: bake the install-time library search path into the XCOFF
    # loader section of every OpenSSL binary and shared library (notably the
    # `openssl` CLI). Without it, running `openssl` directly from a plain shell
    # fails with "Dependent module /usr/lib/libssl.a(libssl64.so.3) could not be
    # loaded" because the AIX loader finds the system libssl.a first (which has
    # no libssl64.so.3 member). $EMBEDDED (not $EMBEDDED_DESTDIR) is used
    # because -blibpath is the runtime search path, resolved on the installed
    # host where the libs live at $EMBEDDED/lib. The freeware and system paths
    # are kept as fallbacks for libgcc_s etc.
    ./Configure aix64-gcc \
        --prefix="$EMBEDDED" \
        --openssldir="$EMBEDDED/ssl" \
        --libdir=lib \
        -Wl,-brtl \
        -Wl,-blibpath:"$EMBEDDED"/lib:/opt/freeware/lib64:/opt/freeware/lib:/usr/lib:/lib \
        shared \
        no-docs \
        no-idea \
        no-mdc2 \
        no-rc5 \
        no-ssl3 \
        no-gost \
        no-filenames \
        no-zlib
    make -j"$NPROC"
    make install_sw DESTDIR="$STAGING"
    lib_cache_save openssl "$OPENSSL_CACHE_KEY" "$_pre"
    rm -f "$_pre"
    cd "$BUILD_DIR"
    lib_mark openssl "$OPENSSL_CACHE_KEY"
    log "OpenSSL ${OPENSSL_CACHE_KEY} done"
    CURRENT_LIB=
fi

# ── xz (build from source) ────────────────────────────────────────────────────
if lib_done xz "$XZ_VERSION"; then
    log "xz ${XZ_VERSION} already installed — skipping"
elif lib_cache_restore xz "$XZ_VERSION"; then
    :
else
    CURRENT_LIB="xz-${XZ_VERSION}"
    log "Building xz ${XZ_VERSION}"
    TARBALL="$BUILD_DIR/sources/xz-${XZ_VERSION}.tar.gz"
    # tukaani.org redirects to GitHub; use GitHub directly
    [ -f "$TARBALL" ] || curl -fSL -o "$TARBALL" \
        "https://github.com/tukaani-project/xz/releases/download/v${XZ_VERSION}/xz-${XZ_VERSION}.tar.gz" || \
        curl -fSL -o "$TARBALL" "https://tukaani.org/xz/xz-${XZ_VERSION}.tar.gz"
    # Touch pre-timestamp before compile so install files are strictly newer (AIX has 1s mtime)
    _pre="$BUILD_DIR/.lib-pre-xz"
    touch "$_pre"
    rm -rf "$BUILD_DIR/build/xz-${XZ_VERSION}"
    extract_gz "$TARBALL" "$BUILD_DIR/build"
    cd "$BUILD_DIR/build/xz-${XZ_VERSION}"
    ./configure \
        --prefix="$EMBEDDED" \
        --disable-static
    make -j"$NPROC"
    make install DESTDIR="$STAGING"
    lib_cache_save xz "$XZ_VERSION" "$_pre"
    rm -f "$_pre"
    cd "$BUILD_DIR"
    lib_mark xz "$XZ_VERSION"
    log "xz ${XZ_VERSION} done"
    CURRENT_LIB=
fi

# ── libffi (AIX Toolbox: yum install libffi-devel) ────────────────────────────
#
# libffi source build fails on AIX: configure explicitly rejects powerpc64-ibm-aix
# and the autoconf bootstrap also fails. The AIX Toolbox provides a working
# 64-bit libffi. We stage it into the embedded tree so it ships with the package.
#
stage_toolbox_lib libffi "$LIBFFI_VERSION" \
    /opt/freeware/lib64/libffi.a \
    /opt/freeware/include/ffi.h \
    /opt/freeware/include/ffi_common.h \
    /opt/freeware/include/ffitarget.h
# Write pkg-config file
if [ ! -f "$EMBEDDED_DESTDIR/lib/pkgconfig/libffi.pc" ]; then
    cat > "$EMBEDDED_DESTDIR/lib/pkgconfig/libffi.pc" <<PCEOF
prefix=$EMBEDDED
exec_prefix=\${prefix}
libdir=\${exec_prefix}/lib
includedir=\${prefix}/include
Name: libffi
Description: Library supporting Foreign Function Interfaces
Version: ${LIBFFI_VERSION}
Libs: -L\${libdir} -lffi
Cflags: -I\${includedir}
PCEOF
fi

# ── ncurses (AIX Toolbox: yum install ncurses-devel) ─────────────────────────
#
# ncurses source build fails on AIX: the ar command gets an "unknown" format
# argument from ncurses's configure, causing the archive creation to fail.
# The AIX Toolbox provides ncurses 6.5 with both narrow and wide-char variants.
#
if lib_done ncurses "$NCURSES_VERSION"; then
    log "ncurses ${NCURSES_VERSION} already staged — skipping"
else
    log "Staging ncurses ${NCURSES_VERSION} (from AIX Toolbox)"
    for lib in ncurses ncursesw; do
        [ -f "/opt/freeware/lib64/lib${lib}.a" ] && \
            cp "/opt/freeware/lib64/lib${lib}.a" "$EMBEDDED_DESTDIR/lib/"
    done
    for hdr in ncurses.h curses.h term.h termcap.h ncurses_dll.h; do
        [ -f "/opt/freeware/include/$hdr" ] && cp "/opt/freeware/include/$hdr" "$EMBEDDED_DESTDIR/include/"
    done
    mkdir -p "$EMBEDDED_DESTDIR/include/ncurses"
    for hdr in /opt/freeware/include/ncurses/*.h; do
        [ -f "$hdr" ] && cp "$hdr" "$EMBEDDED_DESTDIR/include/ncurses/"
    done
    # pkg-config
    for lib in ncurses ncursesw; do
        cat > "$EMBEDDED_DESTDIR/lib/pkgconfig/${lib}.pc" <<PCEOF
prefix=$EMBEDDED
exec_prefix=\${prefix}
libdir=\${exec_prefix}/lib
includedir=\${prefix}/include
Name: ${lib}
Description: Ncurses library
Version: ${NCURSES_VERSION}
Libs: -L\${libdir} -l${lib}
Cflags: -I\${includedir}
PCEOF
    done
    lib_mark ncurses "$NCURSES_VERSION"
    log "ncurses ${NCURSES_VERSION} staged"
fi

# ── readline (AIX Toolbox: yum install readline-devel) ───────────────────────
stage_toolbox_lib readline "$READLINE_VERSION" \
    /opt/freeware/lib64/libreadline.a \
    /opt/freeware/include/readline/readline.h \
    /opt/freeware/include/readline/history.h \
    /opt/freeware/include/readline/keymaps.h \
    /opt/freeware/include/readline/rlconf.h \
    /opt/freeware/include/readline/rlstdc.h \
    /opt/freeware/include/readline/rltypedefs.h \
    /opt/freeware/include/readline/tilde.h
[ -f /opt/freeware/lib64/libhistory.a ] && \
    cp /opt/freeware/lib64/libhistory.a "$EMBEDDED_DESTDIR/lib/"

# ── SQLite (build from source: amalgamation) ─────────────────────────────────
#
# The AIX Toolbox does not yet provide SQLite 3.53.0; the latest available is
# 3.51.0. Building from the official amalgamation keeps the version in sync
# with the Linux omnibus pipeline (source of truth: deps/repos.MODULE.bazel).
#
# Built as a shared library wrapped in a .a archive (AIX convention), so
# Python's configure link tests resolve correctly and the _sqlite3 module
# is built as a dynamic extension.
if lib_done sqlite "$SQLITE_VERSION"; then
    log "SQLite ${SQLITE_VERSION} already installed — skipping"
elif lib_cache_restore sqlite "$SQLITE_VERSION"; then
    :
else
    CURRENT_LIB="sqlite-${SQLITE_VERSION}"
    log "Building SQLite ${SQLITE_VERSION} (amalgamation)"
    _sqlite_parts=$(echo "$SQLITE_VERSION" | tr '.' ' ')
    _sqlite_major=$(echo "$_sqlite_parts" | awk '{print $1}')
    _sqlite_minor=$(echo "$_sqlite_parts" | awk '{print $2}')
    _sqlite_patch=$(echo "$_sqlite_parts" | awk '{print $3}')
    SQLITE_NUM=$(printf "%d%02d%02d" "$_sqlite_major" "$_sqlite_minor" "$_sqlite_patch")
    SQLITE_YEAR="2026"
    SQLITE_DIR="sqlite-autoconf-${SQLITE_NUM}00"
    TARBALL="$BUILD_DIR/sources/${SQLITE_DIR}.tar.gz"
    [ -f "$TARBALL" ] || curl -fSL -o "$TARBALL" \
        "https://www.sqlite.org/${SQLITE_YEAR}/${SQLITE_DIR}.tar.gz"
    _pre="$BUILD_DIR/.lib-pre-sqlite"
    touch "$_pre"
    rm -rf "$BUILD_DIR/build/${SQLITE_DIR}"
    extract_gz "$TARBALL" "$BUILD_DIR/build"
    cd "$BUILD_DIR/build/${SQLITE_DIR}"
    # Build as a shared library wrapped in a .a archive (AIX convention).
    # Python's configure link tests require a shared member to detect sqlite3.
    $CC "$CFLAGS" -DSQLITE_ENABLE_MATH_FUNCTIONS -shared -Wl,-brtl -Wl,-bexpall \
        sqlite3.c -lpthreads -lm -o libsqlite3.so.0
    ar -X64 -rcs "$EMBEDDED_DESTDIR/lib/libsqlite3.a" libsqlite3.so.0
    cp sqlite3.h sqlite3ext.h "$EMBEDDED_DESTDIR/include/"
    lib_cache_save sqlite "$SQLITE_VERSION" "$_pre"
    rm -f "$_pre"
    cd "$BUILD_DIR"
    lib_mark sqlite "$SQLITE_VERSION"
    log "SQLite ${SQLITE_VERSION} done"
    CURRENT_LIB=
fi

# ── libxml2 (build from source) ───────────────────────────────────────────────
if lib_done libxml2 "$LIBXML2_CACHE_KEY"; then
    log "libxml2 ${LIBXML2_VERSION} already installed — skipping"
elif lib_cache_restore libxml2 "$LIBXML2_CACHE_KEY"; then
    :
else
    CURRENT_LIB="libxml2-${LIBXML2_VERSION}"
    log "Building libxml2 ${LIBXML2_VERSION}"
    TARBALL="$BUILD_DIR/sources/libxml2-${LIBXML2_VERSION}.tar.xz"
    LIBXML2_MINOR=$(echo "$LIBXML2_VERSION" | sed 's/\.[0-9]*$//')
    [ -f "$TARBALL" ] || curl -fSL -o "$TARBALL" \
        "https://download.gnome.org/sources/libxml2/${LIBXML2_MINOR}/libxml2-${LIBXML2_VERSION}.tar.xz"
    # Touch pre-timestamp before compile so install files are strictly newer (AIX has 1s mtime)
    _pre="$BUILD_DIR/.lib-pre-libxml2"
    touch "$_pre"
    rm -rf "$BUILD_DIR/build/libxml2-${LIBXML2_VERSION}"
    extract_xz "$TARBALL" "$BUILD_DIR/build"
    cd "$BUILD_DIR/build/libxml2-${LIBXML2_VERSION}"
    # shellcheck disable=SC2086
    ./configure --prefix="$EMBEDDED" $LIBXML2_CONFIGURE_FLAGS
    make -j"$NPROC"
    make install DESTDIR="$STAGING"
    # lxml needs Schematron symbols from our libxml2
    dump -X64 -Tv "$EMBEDDED_DESTDIR/lib/libxml2.so" | grep -q 'EXP.*xmlSchematronParse$' \
        || { log "ERROR: libxml2.so does not export xmlSchematronParse"; exit 1; }
    lib_cache_save libxml2 "$LIBXML2_CACHE_KEY" "$_pre"
    rm -f "$_pre"
    cd "$BUILD_DIR"
    lib_mark libxml2 "$LIBXML2_CACHE_KEY"
    log "libxml2 ${LIBXML2_VERSION} done"
    CURRENT_LIB=
fi

# ── libxslt and libexslt (build from source) ─────────────────────────────────
#
# Built against the embedded libxml2. lxml links both libraries, and the
# ibm_was check needs lxml. IBM Toolbox's prebuilt copies cannot be shipped:
# they import /opt/freeware/lib/libxml2.a by stored path, which the loader
# resolves without LIBPATH, and libexslt also imports libgcrypt and
# libgpg-error, which the package does not ship.
#
# Set both LIBXML_CFLAGS and LIBXML_LIBS: libxslt configure gives these
# precedence over pkg-config and xml2-config, whose metadata may describe the
# Toolbox installation or the final prefix rather than the staging tree.
# The old source-build failure was recorded only as an include-path error;
# explicit staging paths avoid relying on build-host dependency discovery.
if lib_done libxslt "$LIBXSLT_CACHE_KEY"; then
    log "libxslt ${LIBXSLT_VERSION} already installed — skipping"
elif lib_cache_restore libxslt "$LIBXSLT_CACHE_KEY"; then
    :
else
    CURRENT_LIB="libxslt-${LIBXSLT_VERSION}"
    log "Building libxslt ${LIBXSLT_VERSION} against the embedded libxml2"
    TARBALL="$BUILD_DIR/sources/libxslt-${LIBXSLT_VERSION}.tar.xz"
    LIBXSLT_MINOR=$(echo "$LIBXSLT_VERSION" | sed 's/\.[0-9]*$//')
    [ -f "$TARBALL" ] || curl -fSL -o "$TARBALL" \
        "https://download.gnome.org/sources/libxslt/${LIBXSLT_MINOR}/libxslt-${LIBXSLT_VERSION}.tar.xz"
    # Verify cached sources too, before extraction. AIX has no sha256sum.
    _digest=$(openssl dgst -sha256 "$TARBALL")
    _actual=$(printf '%s\n' "$_digest" | awk '{print $NF}')
    if [ "$_actual" != "$LIBXSLT_SHA256" ]; then
        log "ERROR: libxslt source checksum mismatch (expected $LIBXSLT_SHA256, got $_actual)"
        rm -f "$TARBALL"
        exit 1
    fi
    # Touch pre-timestamp before compile so install files are strictly newer (AIX has 1s mtime)
    _pre="$BUILD_DIR/.lib-pre-libxslt"
    touch "$_pre"
    rm -rf "$BUILD_DIR/build/libxslt-${LIBXSLT_VERSION}"
    extract_xz "$TARBALL" "$BUILD_DIR/build"
    cd "$BUILD_DIR/build/libxslt-${LIBXSLT_VERSION}"
    # libtool writes configure's ARFLAGS into an unquoted shell assignment.
    # Keep it one word; OBJECT_MODE=64 already selects 64-bit archives.
    # shellcheck disable=SC2086
    ARFLAGS=-cru LIBXML_CFLAGS="-I$EMBEDDED_DESTDIR/include/libxml2" \
    LIBXML_LIBS="-L$EMBEDDED_DESTDIR/lib -lxml2" \
        ./configure --prefix="$EMBEDDED" $LIBXSLT_CONFIGURE_FLAGS
    make -j"$NPROC"
    # The automake dependency files list every header each object was
    # compiled with. Fail if none came from the staged libxml2 (or there is
    # no dependency tracking to check), or if any came from the Toolbox
    # libxml2, libxslt or libexslt headers in /opt/freeware/include.
    _deps=$(find . \( -name '*.Plo' -o -name '*.Po' \) -type f)
    # shellcheck disable=SC2086
    if [ -z "$_deps" ] || ! grep -l -F "$EMBEDDED_DESTDIR/include/libxml2/" $_deps >/dev/null; then
        log "ERROR: no libxslt object records the staged libxml2 headers"
        exit 1
    fi
    # shellcheck disable=SC2086
    if grep -l -E '/opt/freeware/include/lib(xml2|xslt|exslt)/' $_deps; then
        log "ERROR: libxslt was compiled against AIX Toolbox headers (files above)"
        exit 1
    fi
    make install DESTDIR="$STAGING"
    lib_cache_save libxslt "$LIBXSLT_CACHE_KEY" "$_pre"
    rm -f "$_pre"
    cd "$BUILD_DIR"
    lib_mark libxslt "$LIBXSLT_CACHE_KEY"
    log "libxslt ${LIBXSLT_VERSION} done"
    CURRENT_LIB=
fi

# ── libiconv (AIX Toolbox: yum install libiconv) ─────────────────────────────
#
# libxml2.so links against libiconv.a(libiconv.so.2). The AIX system
# /usr/lib/libiconv.a uses member shr4_64.o (different name), so it cannot
# satisfy this runtime dependency. Bundle the GNU toolbox version instead.
#
# Note: libintl.a (GNU gettext) is NOT bundled here. The toolbox libintl.so.8
# has a hardcoded path to /opt/freeware/lib/libiconv.a baked in at build time,
# so bundling it would still require /opt/freeware/lib/libiconv.a on the target.
# Instead, Python is configured with ac_cv_search_ngettext=no (in 02-python.sh)
# to suppress the libintl link entirely, since the agent does not use Python i18n.
stage_toolbox_lib libiconv "$LIBICONV_VERSION" \
    /opt/freeware/lib/libiconv.a

# ── libunwind (derived from GCC runtime libgcc_s.a) ──────────────────────────
#
# pydantic_core links against libunwind.a(libunwind.so.1). We build this
# archive by extracting the shared object from the GCC runtime libgcc_s.a
# (which contains all _Unwind_* symbols) and re-packaging it under the
# libunwind.so.1 member name that pydantic_core expects.
#
# This avoids the IBM XL C++ Runtime version (/usr/lib/libunwind.a) which
# needs __xlcxx_personality_v0 from libc++abi.a — absent on AIX 7.2 TL2-TL4.
# The GCC-derived version only depends on libc.a, making it fully portable.
if lib_done libunwind "$LIBUNWIND_VERSION"; then
    log "libunwind ${LIBUNWIND_VERSION} already staged — skipping"
else
    log "Staging libunwind ${LIBUNWIND_VERSION} (from libgcc_s.a)"
    GCC_LIBGCC_S=/opt/freeware/lib/libgcc_s.a
    if [ ! -f "$GCC_LIBGCC_S" ]; then
        log "ERROR: $GCC_LIBGCC_S not found — install GCC from the AIX Toolbox"
        exit 1
    fi
    _tmpdir="$BUILD_DIR/build/libunwind-tmp"
    rm -rf "$_tmpdir" && mkdir -p "$_tmpdir"
    (cd "$_tmpdir" && ar -X64 -x "$GCC_LIBGCC_S" shr.o)
    cp "$_tmpdir/shr.o" "$_tmpdir/libunwind.so.1"
    ar -X64 -rcs "$EMBEDDED_DESTDIR/lib/libunwind.a" "$_tmpdir/libunwind.so.1"
    rm -rf "$_tmpdir"
    lib_mark libunwind "$LIBUNWIND_VERSION"
    log "libunwind ${LIBUNWIND_VERSION} staged"
fi

# ─── Ensure standard directories exist ────────────────────────────────────────

log "Ensuring standard embedded directories exist"
mkdir -p "$EMBEDDED_DESTDIR/bin"
mkdir -p "$EMBEDDED_DESTDIR/lib"
mkdir -p "$EMBEDDED_DESTDIR/include"
mkdir -p "$EMBEDDED_DESTDIR/share"

# ─── Check load-time dependencies ─────────────────────────────────────────────
# Fail now rather than in 11-assemble, which repeats the check over the whole
# package once the Python extensions are built.
sh "$SCRIPT_DIR/../lib/check-xcoff-imports.sh" "$STAGING/opt/datadog-agent" "$EMBEDDED_DESTDIR"

# --- Mark complete ---
mkdir -p "$(dirname "$SENTINEL")"
touch "$SENTINEL"
log "=== $STAGE_NAME complete ==="
