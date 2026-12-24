#!/usr/bin/env bash
set -euo pipefail

# Lifecycle manager for the local macOS Buildbarn RBE PoC stack.
# Manages bb_storage, bb_scheduler, bb_frontend, bb_runner (1..4), and bb_worker.
# Compatible with stock macOS /bin/bash (3.2).

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(CDPATH='' cd -- "$SCRIPT_DIR/../../.." && pwd)
CONFIG_DIR="$SCRIPT_DIR/config"

WORK_DIR="${WORK_DIR:-$HOME/.cache/buildbarn-macos-poc.noindex}"
SOCKET_DIR="/tmp/bb"
RUNNER_SOCKET_DIR="$SOCKET_DIR/r"
NFS_SOCKET_DIR="$SOCKET_DIR/n"
OWNER_FILE="$SOCKET_DIR/.owner"
LOCK_FILE="$SOCKET_DIR/.lifecycle.lock"
MODE="${MODE:-native-4dir}"
SLOTS="${SLOTS:-4}"
SANDBOX_EXPLICIT="${SANDBOX+1}"
SANDBOX="${SANDBOX:-}"
ENABLE_FALLBACK_EXPLICIT="${ENABLE_FALLBACK+1}"
ENABLE_FALLBACK="${ENABLE_FALLBACK:-0}"
FALLBACK_AC_EXPLICIT="${FALLBACK_AC+1}"
FALLBACK_AC="${FALLBACK_AC:-0}"
UPSTREAM_FRONTEND_EXPLICIT="${UPSTREAM_FRONTEND+1}"
UPSTREAM_FRONTEND="${UPSTREAM_FRONTEND:-buildbarn-frontend-datadog-agent.us1.ddbuild.io:443}"
RUNNER_UID_BASE="${RUNNER_UID_BASE:-}"
RUNNER_GID="${RUNNER_GID:-}"
PREFLIGHT_TOKEN_FILE=""

usage() {
  cat <<'EOF'
Usage:
  stack.sh start [options]
  stack.sh stop [--work-dir <path.noindex>]
  stack.sh status [--work-dir <path.noindex>]
  stack.sh reset-worker [options]
  stack.sh verify-isolation [--work-dir <path.noindex>]
  stack.sh preflight-fallback [--upstream <host:port>] [--work-dir <path.noindex>]

Options:
  --mode <mode>            native-1dir | native-4dir | nfsv4.0-4dir | nfsv4.1-4dir (default: native-4dir)
  --slots <N>              Runner/concurrency count in 1..4 (default: 4; use 1 for Phase 1 smoke)
  --work-dir <dir>         Spotlight-excluded state root ending in .noindex
  --sandbox                Confine each bb_runner slot with macOS Seatbelt (default for nfsv4.*; rejected for native-*)
  --no-sandbox             Disable Seatbelt confinement (default for native-*; opt-out for nfsv4.* A/B debugging)
  --enable-fallback        Enable read-only readFallback in bb_storage (requires *.ddbuild.io upstream)
  --fallback-ac            Also enable AC readFallback (off by default)
  --upstream <host:port>   Upstream Datadog Buildbarn frontend (*.ddbuild.io)
EOF
}

if [[ $# -lt 1 ]]; then
  usage >&2
  exit 2
fi

ORIG_ARGS=("$@")
SUBCMD="$1"
shift

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode)
      MODE="$2"
      shift 2
      ;;
    --slots)
      SLOTS="$2"
      shift 2
      ;;
    --work-dir)
      WORK_DIR="$2"
      shift 2
      ;;
    --sandbox)
      SANDBOX=1
      SANDBOX_EXPLICIT=1
      shift
      ;;
    --no-sandbox)
      SANDBOX=0
      SANDBOX_EXPLICIT=1
      shift
      ;;
    --enable-fallback)
      ENABLE_FALLBACK=1
      ENABLE_FALLBACK_EXPLICIT=1
      shift
      ;;
    --fallback-ac)
      FALLBACK_AC=1
      FALLBACK_AC_EXPLICIT=1
      shift
      ;;
    --upstream)
      UPSTREAM_FRONTEND="$2"
      UPSTREAM_FRONTEND_EXPLICIT=1
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      >&2 echo "Unknown option: $1"
      usage >&2
      exit 2
      ;;
  esac
done

case "$MODE" in
  native-1dir|native-4dir|nfsv4.0-4dir|nfsv4.1-4dir) ;;
  *)
    >&2 echo "Error: invalid mode '$MODE' (expected native-1dir|native-4dir|nfsv4.0-4dir|nfsv4.1-4dir)."
    exit 2
    ;;
esac

if ! [[ "$SLOTS" =~ ^[1-4]$ ]]; then
  >&2 echo "Error: --slots must be an integer between 1 and 4 (got: '$SLOTS'; shared filePool is 16 GiB at 4 GiB/slot)."
  exit 2
fi

if [[ -z "$SANDBOX_EXPLICIT" ]]; then
  case "$MODE" in
    nfsv4.*) SANDBOX=1 ;;
    native-*) SANDBOX=0 ;;
  esac
fi

if [[ "$SANDBOX" != "0" && "$SANDBOX" != "1" ]]; then
  >&2 echo "Error: SANDBOX must be 0 or 1 (got: '$SANDBOX')."
  exit 2
fi

if [[ "$SUBCMD" == "start" || "$SUBCMD" == "reset-worker" ]]; then
  python3 - "$SLOTS" "$RUNNER_UID_BASE" "$RUNNER_GID" <<'PY' || exit 2
import re
import sys

slots_s, uid_base_s, gid_s = sys.argv[1:4]
MAX_ID = 2147483647

if not re.fullmatch(r"[1-4]", slots_s):
    sys.stderr.write(f"Error: --slots must be an integer between 1 and 4 (got: '{slots_s}').\n")
    sys.exit(2)
slots = int(slots_s)

if uid_base_s:
    if not re.fullmatch(r"[1-9][0-9]*", uid_base_s):
        sys.stderr.write(
            f"Error: RUNNER_UID_BASE must be a canonical positive decimal integer >= 1 (got: '{uid_base_s}').\n"
        )
        sys.exit(2)
    uid_base = int(uid_base_s)
    if uid_base + slots - 1 > MAX_ID:
        sys.stderr.write(
            f"Error: RUNNER_UID_BASE={uid_base_s} with slots={slots} out of valid range "
            f"[1..{MAX_ID - slots + 1}] (UID 0 and 32-bit overflow are rejected).\n"
        )
        sys.exit(2)

if gid_s:
    if not re.fullmatch(r"0|[1-9][0-9]*", gid_s):
        sys.stderr.write(
            f"Error: RUNNER_GID must be a canonical non-negative decimal integer (got: '{gid_s}').\n"
        )
        sys.exit(2)
    gid = int(gid_s)
    if gid > MAX_ID:
        sys.stderr.write(f"Error: RUNNER_GID={gid_s} out of valid range [0..{MAX_ID}].\n")
        sys.exit(2)
PY
  if [[ "$MODE" == native-* && "$SANDBOX" == "1" ]]; then
    >&2 echo "Error: --sandbox (SANDBOX=1) is not supported with '$MODE'."
    >&2 echo "Buildbarn's native build directory hardlinks shared CAS cache inodes under one UID, so Seatbelt cannot prevent actions from chmodding/mutating cached inputs."
    >&2 echo "Use --mode nfsv4.1-4dir (or nfsv4.0-4dir) for sandboxed isolation, or --no-sandbox for unisolated native baselines."
    exit 2
  fi
  if [[ "$MODE" == native-* && -n "$RUNNER_UID_BASE" ]]; then
    >&2 echo "Error: RUNNER_UID_BASE is not supported with '$MODE'."
    >&2 echo "Buildbarn's native build directory creates 0755 worker-owned directories that dedicated runner UIDs cannot write outputs into."
    >&2 echo "Use --mode nfsv4.1-4dir (or nfsv4.0-4dir) with RUNNER_UID_BASE."
    exit 2
  fi
fi

# Reject symlinked leaf WORK_DIR before resolving macOS parent aliases (/tmp -> /private/tmp).
canonicalize_work_dir() {
  python3 - "$1" <<'PY'
import os, sys

raw = os.path.expanduser(sys.argv[1])
raw_norm = os.path.normpath(raw)
if os.path.islink(raw_norm):
    sys.stderr.write(f"Error: WORK_DIR must not be a symlink: {raw_norm}\n")
    sys.exit(2)
resolved = os.path.realpath(raw_norm)
if not raw_norm.endswith(".noindex") or not resolved.endswith(".noindex"):
    sys.stderr.write(
        f"Error: WORK_DIR must end with .noindex to exclude Spotlight indexing (got: {sys.argv[1]}).\n"
    )
    sys.exit(2)
print(resolved)
PY
}
WORK_DIR=$(canonicalize_work_dir "$WORK_DIR") || exit $?

BIN_DIR="$WORK_DIR/bin"
LOG_DIR="$WORK_DIR/logs"
RUN_DIR="$WORK_DIR/run"
AUTH_DIR="$WORK_DIR/auth"

validate_trusted_upstream() {
  python3 - "$UPSTREAM_FRONTEND" <<'PY'
import re, sys

endpoint = sys.argv[1]
m = re.fullmatch(
    r"[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?"
    r"(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)*"
    r"\.ddbuild\.io:([0-9]{1,5})",
    endpoint,
    flags=re.ASCII,
)
if not m:
    sys.stderr.write(
        f"Error: refusing to send Datadog credentials to untrusted or malformed upstream '{endpoint}' "
        "(expected ASCII <host>.ddbuild.io:<port>).\n"
    )
    sys.exit(1)

port = int(m.group(1))
if not (1 <= port <= 65535):
    sys.stderr.write(
        f"Error: invalid port in upstream endpoint '{endpoint}' (must be 1..65535).\n"
    )
    sys.exit(1)
PY
}

validate_owned_dir() {
  python3 - "$1" <<'PY'
import os, stat, sys

path = sys.argv[1]
try:
    st = os.lstat(path)
except FileNotFoundError:
    sys.stderr.write(f"Error: expected directory does not exist: {path}\n")
    sys.exit(1)
if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
    sys.stderr.write(f"Error: refusing non-directory or symlink at {path}\n")
    sys.exit(1)
if st.st_uid != os.getuid():
    sys.stderr.write(
        f"Error: directory {path} is owned by UID {st.st_uid}, expected current UID {os.getuid()}\n"
    )
    sys.exit(1)
PY
}

# Used ONLY before flock: creates $SOCKET_DIR atomically with mode 0700 if absent,
# verifies it is a real directory owned by the current UID, and never touches
# $RUNNER_SOCKET_DIR, $NFS_SOCKET_DIR, or an existing $SOCKET_DIR's mode bits.
bootstrap_lock_dir() {
  if [[ -L "$SOCKET_DIR" ]]; then
    >&2 echo "Error: refusing symlinked socket directory: $SOCKET_DIR"
    return 1
  fi
  if [[ ! -e "$SOCKET_DIR" ]]; then
    (umask 077 && mkdir "$SOCKET_DIR") 2>/dev/null || true
  fi
  validate_owned_dir "$SOCKET_DIR"
}

# Called ONLY after holding flock AND confirming $OWNER_FILE belongs to $WORK_DIR.
ensure_socket_dirs() {
  local d
  for d in "$SOCKET_DIR" "$RUNNER_SOCKET_DIR" "$NFS_SOCKET_DIR"; do
    if [[ -L "$d" ]]; then
      >&2 echo "Error: refusing symlinked socket directory: $d"
      return 1
    fi
    if [[ ! -e "$d" ]]; then
      (umask 077 && mkdir "$d") 2>/dev/null || true
    fi
    validate_owned_dir "$d"
  done
  # Keep kernel-facing NFSv4 sockets in a 0700 directory owned solely by bb_worker.
  chmod 700 "$NFS_SOCKET_DIR"
  if [[ -n "$RUNNER_UID_BASE" ]]; then
    # Dedicated per-slot UIDs need traverse permission on /tmp/bb to reach /tmp/bb/r,
    # while /tmp/bb/n remains inaccessible (0700).
    chmod 711 "$SOCKET_DIR"
    chmod 755 "$RUNNER_SOCKET_DIR"
  else
    chmod 700 "$SOCKET_DIR" "$RUNNER_SOCKET_DIR"
  fi
}

ensure_dirs() {
  mkdir -p "$WORK_DIR" "$LOG_DIR" "$RUN_DIR" "$AUTH_DIR"
  chmod 700 "$AUTH_DIR"
  touch "$WORK_DIR/.metadata_never_index"
  mkdir -p     "$WORK_DIR/storage/cas/persistent_state"     "$WORK_DIR/storage/ac/persistent_state"     "$WORK_DIR/storage/iscc/persistent_state"     "$WORK_DIR/storage/fsac/persistent_state"     "$WORK_DIR/worker/cas/persistent_state"
}

is_pid_alive() {
  local pid="$1"
  [[ -n "$pid" ]] && [[ "$pid" =~ ^[0-9]+$ ]] && kill -0 "$pid" 2>/dev/null
}

write_pidfile() {
  local pf="$1" pid="$2" expected="$3"
  local lstart
  lstart=$(ps -p "$pid" -o lstart= 2>/dev/null | sed 's/^[[:space:]]*//' || true)
  printf '%s\n%s\n%s\n' "$pid" "$expected" "$lstart" >"$pf"
}

pidfile_matches_process() {
  local pf="$1"
  [[ -f "$pf" ]] || return 1
  local pid expected recorded_lstart
  {
    IFS= read -r pid || true
    IFS= read -r expected || true
    IFS= read -r recorded_lstart || true
  } <"$pf"
  # Reject legacy/incomplete PID files lacking command or start-time identity.
  [[ -n "$pid" && -n "$expected" && -n "$recorded_lstart" ]] || return 1
  is_pid_alive "$pid" || return 1

  local cmd cur_lstart
  cmd=$(ps -p "$pid" -o command= 2>/dev/null || true)
  cur_lstart=$(ps -p "$pid" -o lstart= 2>/dev/null | sed 's/^[[:space:]]*//' || true)

  case "$cmd" in
    *"$expected"*) ;;
    *) return 1 ;;
  esac
  [[ -n "$cur_lstart" && "$cur_lstart" == "$recorded_lstart" ]] || return 1
  return 0
}

lifecycle_lock_is_held() {
  python3 - "$LOCK_FILE" <<'PY'
import fcntl, os, sys
try:
    st_fd = os.fstat(9)
    st_path = os.stat(sys.argv[1])
    if (st_fd.st_dev, st_fd.st_ino) != (st_path.st_dev, st_path.st_ino):
        sys.exit(1)
    fcntl.flock(9, fcntl.LOCK_EX | fcntl.LOCK_NB)
except OSError:
    sys.exit(1)
sys.exit(0)
PY
}

# Acquire kernel-held fcntl.flock(LOCK_EX) on FD 9 and exec /bin/bash directly so
# the mutating stack.sh process itself owns the lock FD (zero wrapper process).
# Every background daemon launch closes FD 9 (9>&-) so daemons never hold the lock.
run_with_lifecycle_lock() {
  bootstrap_lock_dir
  if [[ -L "$LOCK_FILE" ]]; then
    >&2 echo "Error: refusing symlinked lifecycle lock: $LOCK_FILE"
    exit 1
  fi
  # Migrate any legacy directory lock from older runs.
  if [[ -d "$LOCK_FILE" ]]; then
    rm -rf "$LOCK_FILE"
  fi
  exec python3 -c '
import fcntl, os, sys, time

lock_path = sys.argv[1]
script = sys.argv[2]
args = sys.argv[3:]
fd = os.open(lock_path, os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
deadline = time.monotonic() + 15.0
while True:
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        break
    except BlockingIOError:
        if time.monotonic() >= deadline:
            sys.stderr.write(f"Error: timed out waiting for lifecycle lock {lock_path}.\n")
            sys.exit(1)
        time.sleep(0.1)

if fd != 9:
    os.dup2(fd, 9)
    os.close(fd)
os.set_inheritable(9, True)
os.environ["BB_STACK_LOCKED"] = "1"
os.execv("/bin/bash", ["/bin/bash", script, *args])
' "$LOCK_FILE" "$0" ${ORIG_ARGS[@]+"${ORIG_ARGS[@]}"}
}

work_dir_has_live_processes() {
  local dir="$1"
  local pf
  for pf in "$dir/run"/*.pid; do
    [[ -f "$pf" ]] || continue
    if pidfile_matches_process "$pf"; then
      return 0
    fi
  done
  return 1
}

# Read and validate $OWNER_FILE using O_RDONLY | O_NOFOLLOW + fstat.
# Exit codes:
#   0 = regular file owned by current UID; prints single-line owner path to stdout
#   3 = file does not exist (unowned)
#   1 = error (symlink, non-regular file, foreign UID, unreadable, or empty/corrupt)
read_verified_owner_file() {
  python3 - "$1" <<'PY'
import errno
import os
import stat
import sys

path = sys.argv[1]
try:
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
except FileNotFoundError:
    sys.exit(3)
except OSError as exc:
    if exc.errno == errno.ELOOP:
        sys.stderr.write(f"Error: refusing symlinked owner file: {path}\n")
    else:
        sys.stderr.write(f"Error: cannot open owner file {path}: {exc}\n")
    sys.exit(1)

try:
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode):
        sys.stderr.write(f"Error: refusing non-regular owner file: {path}\n")
        sys.exit(1)
    if st.st_uid != os.getuid():
        sys.stderr.write(
            f"Error: owner file {path} is owned by UID {st.st_uid}, expected current UID {os.getuid()}\n"
        )
        sys.exit(1)
    max_bytes = 8192
    if st.st_size > max_bytes:
        sys.stderr.write(f"Error: oversized owner file {path} ({st.st_size} > {max_bytes} bytes)\n")
        sys.exit(1)
    chunks = []
    total = 0
    while total <= max_bytes:
        chunk = os.read(fd, max_bytes + 1 - total)
        if not chunk:
            break
        chunks.append(chunk)
        total += len(chunk)
    if total > max_bytes:
        sys.stderr.write(f"Error: oversized owner file {path} (> {max_bytes} bytes)\n")
        sys.exit(1)
    raw = b"".join(chunks).decode("utf-8", errors="strict")
except UnicodeDecodeError as exc:
    sys.stderr.write(f"Error: corrupt owner file {path}: {exc}\n")
    sys.exit(1)
finally:
    os.close(fd)

lines = [line.strip() for line in raw.splitlines() if line.strip()]
if len(lines) != 1:
    sys.stderr.write(f"Error: empty or malformed owner file {path}\n")
    sys.exit(1)
print(lines[0])
PY
}

acquire_socket_owner() {
  validate_owned_dir "$SOCKET_DIR"
  local owner="" rc=0
  owner=$(read_verified_owner_file "$OWNER_FILE") || rc=$?
  if [[ "$rc" -eq 0 ]]; then
    if [[ "$owner" != "$WORK_DIR" ]]; then
      if work_dir_has_live_processes "$owner"; then
        >&2 echo "Error: $SOCKET_DIR and local Buildbarn ports (8980-8984/9980-9986) are owned by active WORK_DIR: $owner"
        >&2 echo "Stop that stack first: $0 stop --work-dir '$owner'"
        return 1
      fi
      echo "Reclaiming stale $SOCKET_DIR ownership from stopped WORK_DIR: $owner"
    fi
  elif [[ "$rc" -ne 3 ]]; then
    return 1
  fi
  local tmp_owner="$SOCKET_DIR/.owner.tmp.$$"
  (umask 077 && printf '%s\n' "$WORK_DIR" >"$tmp_owner")
  mv -f "$tmp_owner" "$OWNER_FILE"
  ensure_socket_dirs
}

# Check ownership of $SOCKET_DIR / $OWNER_FILE.
# Exit codes:
#   0 = owned by $WORK_DIR or unowned (missing)
#   2 = validly owned by another WORK_DIR (prints that owner path to stdout)
#   1 = security/integrity error (symlink, foreign UID, non-regular or corrupt .owner)
check_socket_ownership() {
  if [[ -L "$SOCKET_DIR" ]]; then
    >&2 echo "Error: refusing symlinked socket directory: $SOCKET_DIR"
    return 1
  fi
  if [[ -e "$SOCKET_DIR" ]]; then
    validate_owned_dir "$SOCKET_DIR" || return 1
  fi
  local owner="" rc=0
  owner=$(read_verified_owner_file "$OWNER_FILE") || rc=$?
  if [[ "$rc" -eq 3 ]]; then
    return 0
  elif [[ "$rc" -ne 0 ]]; then
    return 1
  fi
  if [[ "$owner" == "$WORK_DIR" ]]; then
    return 0
  fi
  printf '%s\n' "$owner"
  return 2
}

safe_clean_socket_dir() {
  local dir="$1"
  shift
  if [[ -L "$dir" ]]; then
    >&2 echo "Error: refusing symlinked socket directory during cleanup: $dir"
    return 1
  fi
  if [[ ! -e "$dir" ]]; then
    return 0
  fi
  validate_owned_dir "$dir" || return 1
  local pat f
  for pat in "$@"; do
    for f in "$dir"/$pat; do
      [[ -e "$f" || -L "$f" ]] || continue
      rm -f "$f"
    done
  done
}

# Parse macOS `mount` output without splitting mountpoints on whitespace.
list_owned_mounts() {
  mount | python3 -c '
import sys
prefix = sys.argv[1]
for line in sys.stdin:
    line = line.rstrip("\n")
    if " on " not in line or " (" not in line:
        continue
    _, rest = line.split(" on ", 1)
    mp, _ = rest.rsplit(" (", 1)
    if mp.startswith(prefix):
        print(mp)
' "$WORK_DIR/worker/build-"
}

unmount_stale_builds() {
  local mp
  while IFS= read -r mp; do
    [[ -n "$mp" ]] || continue
    echo "Unmounting mount: $mp"
    /sbin/umount -f "$mp" 2>/dev/null || /sbin/umount "$mp" 2>/dev/null || true
  done < <(list_owned_mounts)

  local remaining
  remaining=$(list_owned_mounts)
  if [[ -n "$remaining" ]]; then
    >&2 echo "Error: failed to unmount owned build directory mount(s); refusing to proceed:"
    >&2 printf '  %s\n' "$remaining"
    return 1
  fi
  return 0
}

stop_pidfile() {
  local pf="$1"
  local max_tenths="${2:-40}"
  [[ -f "$pf" ]] || return 0
  local pid name
  IFS= read -r pid <"$pf" || true
  name=$(basename "$pf" .pid)

  if ! pidfile_matches_process "$pf"; then
    if is_pid_alive "$pid"; then
      >&2 echo "Warning: skipping pidfile $pf (pid $pid no longer matches expected $name process)."
    fi
    rm -f "$pf"
    return 0
  fi

  kill -TERM "$pid" 2>/dev/null || true
  local i
  for ((i = 0; i < max_tenths; i++)); do
    if ! is_pid_alive "$pid"; then
      break
    fi
    sleep 0.1
  done
  if is_pid_alive "$pid" && pidfile_matches_process "$pf"; then
    echo "Force-killing $name (pid $pid)"
    kill -KILL "$pid" 2>/dev/null || true
  fi
  rm -f "$pf"
}

require_grpcurl() {
  if ! command -v grpcurl >/dev/null 2>&1; then
    >&2 echo "Error: 'grpcurl' is not installed or not on PATH (required for bb_scheduler worker registration and preflight-fallback). Install with: brew install grpcurl"
    return 1
  fi
}

# Fail closed before launching a TCP-listening daemon if any of its loopback ports are already occupied.
assert_tcp_ports_free() {
  local name="$1"
  shift
  local port lsof_out
  for port in "$@"; do
    lsof_out=$(lsof -nP -iTCP:"$port" -sTCP:LISTEN 2>/dev/null || true)
    if [[ -n "$lsof_out" ]]; then
      >&2 echo "Error: cannot start $name; TCP port $port is already occupied:"
      >&2 echo "$lsof_out"
      return 1
    fi
    # Catch listeners owned by another UID (invisible to unprivileged lsof) via a loopback connect probe.
    if python3 -c '
import socket, sys
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s.settimeout(0.2)
try:
    sys.exit(0 if s.connect_ex(("127.0.0.1", int(sys.argv[1]))) == 0 else 1)
finally:
    s.close()
' "$port"; then
      >&2 echo "Error: cannot start $name; TCP port 127.0.0.1:$port is already accepting connections (listener owned by another user)."
      return 1
    fi
  done
}

wait_http() {
  local name="$1" url="$2" pidfile="$3" timeout_secs="${4:-30}"
  local port=""
  port=$(python3 -c '
from urllib.parse import urlparse
import sys
p = urlparse(sys.argv[1]).port
print(p if p else "")
' "$url")
  local deadline=$((SECONDS + timeout_secs))
  while (( SECONDS < deadline )); do
    if curl -fsS --max-time 1 "$url" >/dev/null 2>&1; then
      if [[ ! -f "$pidfile" ]] || ! pidfile_matches_process "$pidfile"; then
        >&2 echo "Error: $url responded, but $name pidfile ($pidfile) does not match a live expected process (stale listener?)."
        return 1
      fi
      local pid="" listener_pids="" matched=0 lp
      IFS= read -r pid <"$pidfile" || true
      if [[ -n "$port" ]]; then
        listener_pids=$(lsof -nP -iTCP:"$port" -sTCP:LISTEN -Fp 2>/dev/null | sed -n 's/^p//p' || true)
        for lp in $listener_pids; do
          if [[ "$lp" == "$pid" ]]; then
            matched=1
            break
          fi
        done
        if [[ "$matched" -ne 1 ]]; then
          >&2 echo "Error: $url responded, but TCP port $port is not owned by $name pid $pid (listeners: ${listener_pids:-none/foreign-uid})."
          return 1
        fi
      fi
      return 0
    fi
    if [[ -f "$pidfile" ]]; then
      if ! pidfile_matches_process "$pidfile"; then
        >&2 echo "Error: $name exited prematurely. Recent log:"
        >&2 tail -n 40 "$LOG_DIR/$name.log" 2>/dev/null || true
        return 1
      fi
    fi
    sleep 0.2
  done
  >&2 echo "Error: timed out waiting for $name at $url. Recent log:"
  >&2 tail -n 40 "$LOG_DIR/$name.log" 2>/dev/null || true
  return 1
}

wait_socket() {
  local name="$1" sock="$2" pidfile="$3" timeout_secs="${4:-15}"
  local deadline=$((SECONDS + timeout_secs))
  while (( SECONDS < deadline )); do
    if [[ -S "$sock" ]]; then
      return 0
    fi
    if [[ -f "$pidfile" ]]; then
      if ! pidfile_matches_process "$pidfile"; then
        >&2 echo "Error: $name exited prematurely. Recent log:"
        >&2 tail -n 40 "$LOG_DIR/$name.log" 2>/dev/null || true
        return 1
      fi
    fi
    sleep 0.1
  done
  >&2 echo "Error: timed out waiting for socket $sock for $name"
  return 1
}

# Writes Authorization header atomically via stdin so tokens never appear on any CLI argv.
# bb_storage's addMetadataJmespathExpression.files reloads this file every 60s
# (github.com/buildbarn/bb-storage/pkg/jmespath/expression.go) and retains the
# previous value if a reload fails, so atomic os.replace updates live without restart.
refresh_auth_header() {
  local target="${1:-$AUTH_DIR/authorization}"
  validate_trusted_upstream
  local helper="$REPO_ROOT/bazel/tools/credential-helper"
  if [[ ! -x "$helper" ]]; then
    >&2 echo "Error: credential helper not executable at $helper"
    return 1
  fi
  printf '{"uri":"https://%s"}' "$UPSTREAM_FRONTEND" \
    | "$helper" \
    | python3 -c '
import json, os, sys
target = sys.argv[1]
raw = sys.stdin.read()
if not raw.strip():
    sys.stderr.write("Error: credential helper produced empty output\n")
    sys.exit(1)
data = json.loads(raw)
vals = data.get("headers", {}).get("Authorization", [])
if not vals or not vals[0]:
    sys.stderr.write("Error: credential helper returned no Authorization header\n")
    sys.exit(1)
tmp = f"{target}.tmp.{os.getpid()}"
fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
try:
    with os.fdopen(fd, "w", encoding="utf-8") as fh:
        fh.write(vals[0])
    os.replace(tmp, target)
except Exception:
    if os.path.exists(tmp):
        os.unlink(tmp)
    raise
' "$target"
}

start_token_refresher() {
  refresh_auth_header
  (
    while true; do
      sleep 1800
      if ! refresh_auth_header; then
        printf '[%s] Warning: auth token refresh failed; bb_storage will keep the previous token until a future refresh succeeds (reloaded every 60s).
' \
          "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >&2
      fi
    done
  ) >"$LOG_DIR/token-refresher.log" 2>&1 9>&- &
  write_pidfile "$RUN_DIR/token-refresher.pid" "$!" "stack.sh"
}

runner_count_for_mode() {
  if [[ "$MODE" == "native-1dir" ]]; then
    echo 1
  else
    echo "$SLOTS"
  fi
}

write_seatbelt_profile() {
  local slot="$1" build_dir="$2" runner_tmp="$3" sock="$4" metrics_port="$5" profile_path="$6"
  python3 - "$slot" "$build_dir" "$runner_tmp" "$sock" "$metrics_port" "$profile_path" \
    "$WORK_DIR" "$RUNNER_SOCKET_DIR" "$NFS_SOCKET_DIR" "$HOME" "$RUNNER_UID_BASE" <<'PY'
import os, sys

(
    slot_str,
    build_dir,
    runner_tmp,
    sock,
    metrics_port,
    profile_path,
    work_dir,
    runner_sock_dir,
    nfs_sock_dir,
    home_dir,
    runner_uid_base,
) = sys.argv[1:12]
slot = int(slot_str)


def sb_escape(path: str) -> str:
    if "\n" in path or "\r" in path or "\x00" in path:
        raise ValueError(f"Refusing control character in Seatbelt path: {path!r}")
    return path.replace("\\", "\\\\").replace('"', '\\"')


def path_variants(path: str):
    out = []
    for candidate in (path, os.path.realpath(path)):
        if candidate and candidate not in out:
            out.append(candidate)
    # Handle /tmp -> /private/tmp and /var -> /private/var even before leaf creation.
    if path.startswith("/tmp/") or path == "/tmp":
        priv = "/private" + path
        if priv not in out:
            out.append(priv)
    elif path.startswith("/var/") or path == "/var":
        priv = "/private" + path
        if priv not in out:
            out.append(priv)
    return out


def emit_filters(kind: str, paths) -> str:
    items = []
    seen = set()
    for p in paths:
        for v in path_variants(p):
            if v not in seen:
                seen.add(v)
                items.append(f'  ({kind} "{sb_escape(v)}")')
    return "\n".join(items)


sibling_slots = [j for j in range(4) if j != slot]
sibling_dirs = []
sibling_socks = []
for j in sibling_slots:
    sibling_dirs.extend([
        os.path.join(work_dir, "worker", f"build-{j}"),
        os.path.join(work_dir, "worker", f"tmp-{j}"),
        os.path.join(work_dir, "worker", f"cache-{j}"),
    ])
    sibling_socks.append(os.path.join(runner_sock_dir, f"runner-{j}.sock"))

denied_subpaths = [
    nfs_sock_dir,
    os.path.join(work_dir, "auth"),
    os.path.join(work_dir, "storage"),
    os.path.join(work_dir, "worker", "cas"),
    os.path.join(work_dir, "worker", "filepool"),
    os.path.join(work_dir, "logs"),
    os.path.join(work_dir, "run"),
    *sibling_dirs,
    os.path.join(home_dir, ".ssh"),
    os.path.join(home_dir, ".aws"),
    os.path.join(home_dir, ".config", "gh"),
    os.path.join(home_dir, ".config", "gcloud"),
    os.path.join(home_dir, ".docker"),
    os.path.join(home_dir, ".kube"),
    os.path.join(home_dir, ".gnupg"),
    os.path.join(home_dir, "Library", "Keychains"),
]
denied_literals = [
    *sibling_socks,
    os.path.join(home_dir, ".netrc"),
    os.path.join(home_dir, ".vault-token"),
    os.path.join(home_dir, ".git-credentials"),
    os.path.join(home_dir, ".npmrc"),
    os.path.join(home_dir, ".pypirc"),
]

unix_deny_clauses = []
seen_unix = set()
for v in path_variants(nfs_sock_dir):
    if ("subpath", v) not in seen_unix:
        seen_unix.add(("subpath", v))
        unix_deny_clauses.append(f'  (remote unix-socket (subpath "{sb_escape(v)}"))')
for s in [*sibling_socks, os.path.join(home_dir, ".docker", "run", "docker.sock")]:
    for v in path_variants(s):
        if ("literal", v) not in seen_unix:
            seen_unix.add(("literal", v))
            unix_deny_clauses.append(f'  (remote unix-socket (literal "{sb_escape(v)}"))')
unix_deny_clauses.append('  (remote unix-socket (regex #"^/(private/)?tmp/com\\.apple\\.launchd\\.[^/]+/"))')

lines = [
    "(version 1)",
    f"; Per-slot macOS Seatbelt profile for bb_runner-{slot} (inherited across fork/exec).",
    "(allow default)",
    "",
    "; 1. Default-deny filesystem writes; allowlist only slot build/tmp dirs, own socket, and safe devices.",
    "(deny file-write*)",
    "(allow file-write*",
    emit_filters("subpath", [build_dir, runner_tmp, "/dev/fd"]),
    emit_filters("literal", [
        sock,
        "/dev/null",
        "/dev/zero",
        "/dev/stdout",
        "/dev/stderr",
        "/dev/dtracehelper",
        "/dev/tty",
        "/dev/urandom",
        "/dev/random",
    ]),
    ")",
    "",
    "; 2. Explicit read/write and UNIX socket connect denials (even under a shared dev UID).",
    "(deny file-read* file-write*",
    emit_filters("subpath", denied_subpaths),
    emit_filters("literal", denied_literals),
    ")",
    "(deny network-outbound",
    "\n".join(unix_deny_clauses),
    ")",
    "",
    "; 3. Network isolation: deny IP except bb_runner's own loopback diagnostics listener.",
    "(deny network-outbound (remote ip))",
    "(deny network-inbound (local ip))",
    "(deny network-bind (local ip))",
    f'(allow network-bind (local ip "localhost:{metrics_port}"))',
    f'(allow network-inbound (local ip "localhost:{metrics_port}"))',
    "",
]

if not runner_uid_base:
    lines.extend([
        "; 4. Process and signal isolation (each sandbox-exec invocation is a distinct XNU sandbox).",
        "(deny signal)",
        "(allow signal (target same-sandbox))",
        "(deny process-info*)",
        "(allow process-info* (target same-sandbox))",
        "",
    ])
else:
    lines.extend([
        "; 4. RUNNER_UID_BASE is set: OS UID separation + cleanProcessTable isolate processes.",
        "",
    ])

tmp_path = f"{profile_path}.tmp.{os.getpid()}"
fd = os.open(tmp_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
try:
    with os.fdopen(fd, "w", encoding="utf-8") as fh:
        fh.write("\n".join(lines))
    os.replace(tmp_path, profile_path)
except Exception:
    if os.path.exists(tmp_path):
        os.unlink(tmp_path)
    raise
PY
}

# Safely create/verify a child directory under $WORK_DIR/worker using dir_fd + O_NOFOLLOW.
# When uid and gid are provided, applies fchown + fchmod 0700 on the open directory FD (zero TOCTOU).
prepare_slot_tmp_dir() {
  python3 - "$1" "$2" "$3" "$4" <<'PY'
import errno
import os
import stat
import sys

parent, name, uid_s, gid_s = sys.argv[1:5]
if "/" in name or name in ("", ".", ".."):
    sys.stderr.write(f"Error: invalid slot directory name: {name!r}\n")
    sys.exit(1)

os.makedirs(parent, exist_ok=True)
try:
    pfd = os.open(parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
except OSError as exc:
    sys.stderr.write(f"Error: refusing unsafe parent directory {parent}: {exc}\n")
    sys.exit(1)

fd = None
try:
    pst = os.fstat(pfd)
    if not stat.S_ISDIR(pst.st_mode):
        sys.stderr.write(f"Error: parent {parent} is not a directory\n")
        sys.exit(1)
    if pst.st_uid != os.getuid():
        sys.stderr.write(
            f"Error: parent directory {parent} is owned by UID {pst.st_uid}, expected {os.getuid()}\n"
        )
        sys.exit(1)

    try:
        os.mkdir(name, 0o700, dir_fd=pfd)
    except FileExistsError:
        pass

    try:
        fd = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=pfd)
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            sys.stderr.write(f"Error: refusing symlinked slot directory: {os.path.join(parent, name)}\n")
        else:
            sys.stderr.write(f"Error: refusing unsafe slot directory {os.path.join(parent, name)}: {exc}\n")
        sys.exit(1)

    st = os.fstat(fd)
    if not stat.S_ISDIR(st.st_mode):
        sys.stderr.write(f"Error: {os.path.join(parent, name)} is not a directory\n")
        sys.exit(1)

    if uid_s:
        uid = int(uid_s)
        gid = int(gid_s)
        if st.st_uid not in (os.getuid(), uid):
            sys.stderr.write(
                f"Error: slot directory {os.path.join(parent, name)} is owned by unexpected UID {st.st_uid}, "
                f"expected launcher UID {os.getuid()} or target UID {uid}\n"
            )
            sys.exit(1)
        os.fchown(fd, uid, gid)
        os.fchmod(fd, 0o700)
    else:
        if st.st_uid != os.getuid():
            sys.stderr.write(
                f"Error: slot directory {os.path.join(parent, name)} is owned by UID {st.st_uid}, "
                f"expected {os.getuid()}\n"
            )
            sys.exit(1)
        if name.startswith("tmp-"):
            os.fchmod(fd, 0o700)
finally:
    if fd is not None:
        os.close(fd)
    os.close(pfd)
PY
}

start_runners_and_worker() {
  local n i build_dir sock metrics_port uid_val gid_val sb_profile
  n=$(runner_count_for_mode)
  ensure_socket_dirs

  for ((i = 0; i < n; i++)); do
    build_dir="$WORK_DIR/worker/build-$i"
    sock="$RUNNER_SOCKET_DIR/runner-$i.sock"
    metrics_port=$((9990 + i))
    prepare_slot_tmp_dir "$WORK_DIR/worker" "build-$i" "" ""
    if [[ "$MODE" == native-* ]]; then
      prepare_slot_tmp_dir "$WORK_DIR/worker" "cache-$i" "" ""
    fi
    rm -f "$sock" "$NFS_SOCKET_DIR/nfs-$i.sock"

    uid_val=""
    gid_val=""
    if [[ -n "$RUNNER_UID_BASE" ]]; then
      uid_val=$((10#$RUNNER_UID_BASE + i))
      gid_val="${RUNNER_GID:-$(id -g)}"
    fi

    local runner_tmp="$WORK_DIR/worker/tmp-$i"
    prepare_slot_tmp_dir "$WORK_DIR/worker" "tmp-$i" "$uid_val" "$gid_val"

    assert_tcp_ports_free "bb_runner-$i" "$metrics_port"
    sb_profile="$RUN_DIR/sandbox-slot-$i.sb"
    local -a runner_cmd=("$BIN_DIR/bb_runner" "$CONFIG_DIR/runner.jsonnet")
    if [[ "$SANDBOX" == "1" ]]; then
      write_seatbelt_profile "$i" "$build_dir" "$runner_tmp" "$sock" "$metrics_port" "$sb_profile"
      runner_cmd=(/usr/bin/sandbox-exec -f "$sb_profile" "${runner_cmd[@]}")
    else
      rm -f "$sb_profile"
    fi
    nohup /usr/bin/env -i \
      PATH=/usr/bin:/bin \
      HOME="$HOME" \
      TMPDIR="$runner_tmp" \
      BB_RUNNER_SLOT="$i" \
      BB_RUNNER_BUILD_DIR="$build_dir" \
      BB_RUNNER_SOCKET="$sock" \
      BB_RUNNER_METRICS_PORT="$metrics_port" \
      BB_RUNNER_UID="$uid_val" \
      BB_RUNNER_GID="$gid_val" \
      "${runner_cmd[@]}" \
      >"$LOG_DIR/bb_runner-$i.log" 2>&1 9>&- &
    write_pidfile "$RUN_DIR/bb_runner-$i.pid" "$!" "$BIN_DIR/bb_runner $CONFIG_DIR/runner.jsonnet"
  done

  for ((i = 0; i < n; i++)); do
    wait_socket "bb_runner-$i" "$RUNNER_SOCKET_DIR/runner-$i.sock" "$RUN_DIR/bb_runner-$i.pid" 15
    wait_http "bb_runner-$i" "http://127.0.0.1:$((9990 + i))/metrics" "$RUN_DIR/bb_runner-$i.pid" 15
  done

  assert_tcp_ports_free "bb_worker" 9986
  nohup /usr/bin/env -i \
    PATH=/usr/bin:/bin:/usr/sbin:/sbin \
    HOME="$HOME" \
    TMPDIR="$RUN_DIR" \
    BB_WORK_DIR="$WORK_DIR" \
    BB_MODE="$MODE" \
    BB_SLOTS="$SLOTS" \
    BB_SOCKET_DIR="$SOCKET_DIR" \
    "$BIN_DIR/bb_worker" "$CONFIG_DIR/worker.jsonnet" \
    >"$LOG_DIR/bb_worker.log" 2>&1 9>&- &
  write_pidfile "$RUN_DIR/bb_worker.pid" "$!" "$BIN_DIR/bb_worker $CONFIG_DIR/worker.jsonnet"
  wait_http "bb_worker" "http://127.0.0.1:9986/metrics" "$RUN_DIR/bb_worker.pid" 30

  if [[ "$MODE" == nfsv4.* ]]; then
    local deadline=$((SECONDS + 20))
    local mounted=0
    while (( SECONDS < deadline )); do
      mounted=$(list_owned_mounts | awk 'NF { c++ } END { print c+0 }')
      if [[ "$mounted" -ge "$n" ]]; then
        break
      fi
      sleep 0.2
    done
    if [[ "$mounted" -lt "$n" ]]; then
      >&2 echo "Error: expected $n NFSv4 mounts under $WORK_DIR/worker/build-*, found $mounted"
      >&2 tail -n 40 "$LOG_DIR/bb_worker.log" 2>/dev/null || true
      return 1
    fi
    for ((i = 0; i < n; i++)); do
      wait_socket "bb_worker" "$NFS_SOCKET_DIR/nfs-$i.sock" "$RUN_DIR/bb_worker.pid" 10
      chmod 600 "$NFS_SOCKET_DIR/nfs-$i.sock"
    done
  fi

  require_grpcurl
  # Fail closed until all expected workerId slots/threads register on bb_scheduler.
  local deadline=$((SECONDS + 20))
  local expected_distinct_slots="$n"
  local last_diag="(no response from bb_scheduler)"
  while (( SECONDS < deadline )); do
    local workers_json
    if workers_json=$(grpcurl -plaintext -connect-timeout 2 -max-time 3 -d '{"filter":{"all":{"platform_queue_name":{"instance_name_prefix":"ci/datadog-agent","platform":{"properties":[{"name":"ISA","value":"arm64"},{"name":"OSFamily","value":"macos"}]}},"size_class":0}},"page_size":100}' 127.0.0.1:8984 buildbarn.buildqueuestate.BuildQueueState/ListWorkers 2>/dev/null); then
      last_diag=$(printf '%s' "$workers_json" | python3 -c '
import json, sys
mode = sys.argv[1]
exp_distinct = int(sys.argv[2])
exp_threads = int(sys.argv[3])
data = json.loads(sys.stdin.read() or "{}")
workers = data.get("workers", [])
slots = sorted({w.get("id", {}).get("slot", "") for w in workers if w.get("id", {}).get("slot", "") != ""})
expected_slots = [str(i) for i in range(exp_distinct)]
threads = sorted({w.get("id", {}).get("thread", "") for w in workers if w.get("id", {}).get("thread", "") != ""})
if mode == "native-1dir":
    if exp_threads == 1:
        ok = (slots == ["0"]) and (len(workers) == 1)
    else:
        expected_threads = [str(i) for i in range(exp_threads)]
        ok = (slots == ["0"]) and (len(workers) == exp_threads) and (threads == expected_threads)
else:
    ok = (slots == expected_slots) and (len(workers) == exp_distinct)
status = "OK" if ok else "WAIT"
exp_s = ",".join(expected_slots)
seen_s = ",".join(slots)
seen_t = ",".join(threads)
print(f"{status} workers={len(workers)} expected_slots={exp_s} seen_slots={seen_s} seen_threads={seen_t} target_concurrency={exp_threads}")
' "$MODE" "$expected_distinct_slots" "$SLOTS")
      case "$last_diag" in
        "OK "*)
          echo "Registered workers on bb_scheduler (mode=$MODE, slots=$SLOTS): $last_diag"
          return 0
          ;;
      esac
    fi
    sleep 0.25
  done
  >&2 echo "Error: timed out waiting for distinct workerId slots on bb_scheduler (mode=$MODE, slots=$SLOTS): $last_diag"
  >&2 tail -n 40 "$LOG_DIR/bb_worker.log" 2>/dev/null || true
  return 1
}

stop_worker_and_scheduler() {
  local rc=0
  # Stop bb_worker first with a 15s grace window so all 4 NFSv4 mounts unmount cleanly.
  stop_pidfile "$RUN_DIR/bb_worker.pid" 150
  local pf
  for pf in "$RUN_DIR"/bb_runner-*.pid; do
    [[ -f "$pf" ]] || continue
    stop_pidfile "$pf"
  done
  stop_pidfile "$RUN_DIR/bb_scheduler.pid"
  rm -f "$RUN_DIR"/sandbox-slot-*.sb "$RUN_DIR"/sandbox-slot-*.sb.tmp.*
  unmount_stale_builds || rc=$?
  local own_rc=0
  check_socket_ownership >/dev/null || own_rc=$?
  if [[ "$own_rc" -eq 0 ]]; then
    safe_clean_socket_dir "$RUNNER_SOCKET_DIR" "runner-*.sock" || rc=$?
    safe_clean_socket_dir "$NFS_SOCKET_DIR" "nfs-*.sock" || rc=$?
    safe_clean_socket_dir "$SOCKET_DIR" "runner-*.sock" "nfs-*.sock" || rc=$?
  elif [[ "$own_rc" -eq 1 ]]; then
    rc=1
  fi
  return "$rc"
}

_stop_stack_locked() {
  local rc=0
  stop_worker_and_scheduler || rc=$?
  stop_pidfile "$RUN_DIR/bb_frontend.pid"
  stop_pidfile "$RUN_DIR/bb_storage.pid"
  stop_pidfile "$RUN_DIR/token-refresher.pid"
  rm -f "$RUN_DIR/state.env" "$RUN_DIR/storage.env" "$RUN_DIR"/storage.env.tmp.*
  rm -f "$AUTH_DIR/authorization" "$AUTH_DIR"/authorization.tmp.*
  unmount_stale_builds || rc=$?
  local other_owner="" own_rc=0
  other_owner=$(check_socket_ownership) || own_rc=$?
  if [[ "$own_rc" -eq 0 ]]; then
    local clean_rc=0
    safe_clean_socket_dir "$RUNNER_SOCKET_DIR" "runner-*.sock" || clean_rc=$?
    safe_clean_socket_dir "$NFS_SOCKET_DIR" "nfs-*.sock" || clean_rc=$?
    safe_clean_socket_dir "$SOCKET_DIR" "runner-*.sock" "nfs-*.sock" || clean_rc=$?
    if [[ "$clean_rc" -ne 0 ]]; then
      rc="$clean_rc"
    else
      rm -f "$OWNER_FILE"
      rmdir "$RUNNER_SOCKET_DIR" "$NFS_SOCKET_DIR" 2>/dev/null || true
    fi
  elif [[ "$own_rc" -eq 2 ]]; then
    echo "Note: leaving $SOCKET_DIR intact (owned by $other_owner)."
  else
    rc=1
  fi
  if [[ "$rc" -ne 0 ]]; then
    return "$rc"
  fi
  echo "Stopped macOS Buildbarn PoC stack."
}

cmd_stop() {
  _stop_stack_locked
}

_start_stack_locked() {
  local bin
  for bin in bb_storage bb_scheduler bb_worker bb_runner; do
    if [[ ! -x "$BIN_DIR/$bin" ]]; then
      >&2 echo "Error: missing $BIN_DIR/$bin — run $SCRIPT_DIR/fetch-binaries.sh first."
      exit 1
    fi
  done

  require_grpcurl

  if [[ "$ENABLE_FALLBACK" == "1" ]]; then
    validate_trusted_upstream
  fi

  acquire_socket_owner
  _stop_stack_locked >/dev/null 2>&1 || true
  ensure_dirs
  acquire_socket_owner
  unmount_stale_builds

  STARTED_OK=0
  CLEANUP_DONE=0
  cleanup_on_error() {
    if [[ "${CLEANUP_DONE:-0}" -eq 1 ]]; then
      return 0
    fi
    CLEANUP_DONE=1
    if [[ "${STARTED_OK:-0}" -eq 0 ]]; then
      >&2 echo "Startup failed; cleaning up partial stack..."
      _stop_stack_locked >/dev/null 2>&1 || true
    fi
  }
  trap cleanup_on_error EXIT
  trap 'cleanup_on_error; exit 130' INT
  trap 'cleanup_on_error; exit 143' TERM

  if [[ "$ENABLE_FALLBACK" == "1" ]]; then
    start_token_refresher
  fi

  assert_tcp_ports_free "bb_storage" 8981 9981
  nohup /usr/bin/env -i \
    PATH=/usr/bin:/bin \
    HOME="$HOME" \
    TMPDIR="$RUN_DIR" \
    BB_WORK_DIR="$WORK_DIR" \
    BB_ENABLE_FALLBACK="$ENABLE_FALLBACK" \
    BB_FALLBACK_AC="$FALLBACK_AC" \
    BB_UPSTREAM_FRONTEND="$UPSTREAM_FRONTEND" \
    "$BIN_DIR/bb_storage" "$CONFIG_DIR/storage.jsonnet" \
    >"$LOG_DIR/bb_storage.log" 2>&1 9>&- &
  write_pidfile "$RUN_DIR/bb_storage.pid" "$!" "$BIN_DIR/bb_storage $CONFIG_DIR/storage.jsonnet"
  wait_http "bb_storage" "http://127.0.0.1:9981/metrics" "$RUN_DIR/bb_storage.pid" 30
  write_storage_env

  assert_tcp_ports_free "bb_scheduler" 7982 8982 8983 8984 9982
  nohup /usr/bin/env -i \
    PATH=/usr/bin:/bin \
    HOME="$HOME" \
    TMPDIR="$RUN_DIR" \
    "$BIN_DIR/bb_scheduler" "$CONFIG_DIR/scheduler.jsonnet" \
    >"$LOG_DIR/bb_scheduler.log" 2>&1 9>&- &
  write_pidfile "$RUN_DIR/bb_scheduler.pid" "$!" "$BIN_DIR/bb_scheduler $CONFIG_DIR/scheduler.jsonnet"
  wait_http "bb_scheduler" "http://127.0.0.1:9982/metrics" "$RUN_DIR/bb_scheduler.pid" 30

  assert_tcp_ports_free "bb_frontend" 8980 9980
  nohup /usr/bin/env -i \
    PATH=/usr/bin:/bin \
    HOME="$HOME" \
    TMPDIR="$RUN_DIR" \
    "$BIN_DIR/bb_storage" "$CONFIG_DIR/frontend.jsonnet" \
    >"$LOG_DIR/bb_frontend.log" 2>&1 9>&- &
  write_pidfile "$RUN_DIR/bb_frontend.pid" "$!" "$BIN_DIR/bb_storage $CONFIG_DIR/frontend.jsonnet"
  wait_http "bb_frontend" "http://127.0.0.1:9980/metrics" "$RUN_DIR/bb_frontend.pid" 30

  start_runners_and_worker

  write_state_env

  STARTED_OK=1
  trap - EXIT INT TERM
  echo "macOS Buildbarn PoC stack started (mode=$MODE, slots=$SLOTS, sandbox=$SANDBOX, fallback=$ENABLE_FALLBACK, frontend=grpc://127.0.0.1:8980)."
}

write_storage_env() {
  local tmp="$RUN_DIR/storage.env.tmp.$$"
  cat >"$tmp" <<EOF
ENABLE_FALLBACK=$ENABLE_FALLBACK
FALLBACK_AC=$FALLBACK_AC
UPSTREAM_FRONTEND=$UPSTREAM_FRONTEND
EOF
  mv -f "$tmp" "$RUN_DIR/storage.env"
}

write_state_env() {
  local effective_gid=""
  if [[ -n "$RUNNER_UID_BASE" ]]; then
    effective_gid="${RUNNER_GID:-$(id -g)}"
  fi
  cat >"$RUN_DIR/state.env" <<EOF
MODE=$MODE
SLOTS=$SLOTS
SANDBOX=$SANDBOX
RUNNER_UID_BASE=$RUNNER_UID_BASE
RUNNER_GID=$effective_gid
ENABLE_FALLBACK=$ENABLE_FALLBACK
FALLBACK_AC=$FALLBACK_AC
UPSTREAM_FRONTEND=$UPSTREAM_FRONTEND
WORK_DIR=$WORK_DIR
EOF
}

cmd_start() {
  _start_stack_locked
}

cmd_reset_worker() {
  validate_owned_dir "$WORK_DIR"
  acquire_socket_owner
  if [[ ! -f "$RUN_DIR/bb_storage.pid" ]] || ! pidfile_matches_process "$RUN_DIR/bb_storage.pid" \
    || [[ ! -f "$RUN_DIR/bb_frontend.pid" ]] || ! pidfile_matches_process "$RUN_DIR/bb_frontend.pid"; then
    echo "bb_storage or bb_frontend not running; performing full start..."
    _start_stack_locked
    return
  fi

  # Require and preserve live bb_storage fallback settings from $RUN_DIR/storage.env (never deleted by reset-worker).
  if [[ ! -f "$RUN_DIR/storage.env" || -L "$RUN_DIR/storage.env" ]]; then
    >&2 echo "Error: live bb_storage is running without $RUN_DIR/storage.env; cannot verify fallback settings. Run '$0 stop --work-dir $WORK_DIR' and '$0 start' to recreate storage state."
    return 2
  fi
  local st_enable_fallback="" st_fallback_ac="" st_upstream="" key val
  while IFS='=' read -r key val; do
    case "$key" in
      ENABLE_FALLBACK) st_enable_fallback="$val" ;;
      FALLBACK_AC) st_fallback_ac="$val" ;;
      UPSTREAM_FRONTEND) st_upstream="$val" ;;
    esac
  done <"$RUN_DIR/storage.env"
  if [[ -z "$st_enable_fallback" || -z "$st_fallback_ac" || -z "$st_upstream" ]]; then
    >&2 echo "Error: incomplete storage state in $RUN_DIR/storage.env; run '$0 stop --work-dir $WORK_DIR' and '$0 start' to recreate storage state."
    return 2
  fi
  if [[ -n "$ENABLE_FALLBACK_EXPLICIT" && "$ENABLE_FALLBACK" != "$st_enable_fallback" ]]; then
    >&2 echo "Error: reset-worker keeps live bb_storage running (ENABLE_FALLBACK=$st_enable_fallback), which conflicts with requested ENABLE_FALLBACK=$ENABLE_FALLBACK. Run '$0 start' to change fallback settings."
    return 2
  fi
  if [[ -n "$FALLBACK_AC_EXPLICIT" && "$FALLBACK_AC" != "$st_fallback_ac" ]]; then
    >&2 echo "Error: reset-worker keeps live bb_storage running (FALLBACK_AC=$st_fallback_ac), which conflicts with requested FALLBACK_AC=$FALLBACK_AC. Run '$0 start' to change fallback settings."
    return 2
  fi
  if [[ -n "$UPSTREAM_FRONTEND_EXPLICIT" && "$UPSTREAM_FRONTEND" != "$st_upstream" ]]; then
    >&2 echo "Error: reset-worker keeps live bb_storage running (UPSTREAM_FRONTEND=$st_upstream), which conflicts with requested UPSTREAM_FRONTEND=$UPSTREAM_FRONTEND. Run '$0 start' to change upstream settings."
    return 2
  fi
  ENABLE_FALLBACK="$st_enable_fallback"
  FALLBACK_AC="$st_fallback_ac"
  UPSTREAM_FRONTEND="$st_upstream"

  require_grpcurl

  # Invalidate stale state immediately so a partial/failed reset never looks healthy.
  rm -f "$RUN_DIR/state.env"
  RESET_OK=0
  RESET_CLEANUP_DONE=0
  cleanup_reset_on_error() {
    if [[ "${RESET_CLEANUP_DONE:-0}" -eq 1 ]]; then
      return 0
    fi
    RESET_CLEANUP_DONE=1
    if [[ "${RESET_OK:-0}" -eq 0 ]]; then
      >&2 echo "Worker reset failed; rolling back worker and scheduler (keeping bb_storage warm)..."
      stop_worker_and_scheduler >/dev/null 2>&1 || true
      rm -f "$RUN_DIR/state.env" "$RUN_DIR"/sandbox-slot-*.sb "$RUN_DIR"/sandbox-slot-*.sb.tmp.*
    fi
  }
  trap cleanup_reset_on_error EXIT
  trap 'cleanup_reset_on_error; exit 130' INT
  trap 'cleanup_reset_on_error; exit 143' TERM

  stop_worker_and_scheduler
  # unmount_stale_builds inside stop_worker_and_scheduler fails closed before any rm -rf.
  if [[ -L "$WORK_DIR" ]]; then
    >&2 echo "Error: refusing symlinked WORK_DIR during reset-worker: $WORK_DIR"
    return 1
  fi
  if [[ -L "$WORK_DIR/worker" || -e "$WORK_DIR/worker" ]]; then
    validate_owned_dir "$WORK_DIR/worker"
    local p
    for p in "$WORK_DIR/worker/cas" "$WORK_DIR/worker/filepool" "$WORK_DIR"/worker/cache-* "$WORK_DIR"/worker/build-* "$WORK_DIR"/worker/tmp-*; do
      if [[ -L "$p" ]]; then
        >&2 echo "Error: refusing symlinked worker path during reset-worker: $p"
        return 1
      fi
    done
    rm -rf "$WORK_DIR/worker/cas" "$WORK_DIR"/worker/cache-* "$WORK_DIR/worker/filepool" "$WORK_DIR"/worker/build-* "$WORK_DIR"/worker/tmp-*
  fi
  mkdir -p "$WORK_DIR/worker/cas/persistent_state"

  assert_tcp_ports_free "bb_scheduler" 7982 8982 8983 8984 9982
  nohup /usr/bin/env -i \
    PATH=/usr/bin:/bin \
    HOME="$HOME" \
    TMPDIR="$RUN_DIR" \
    "$BIN_DIR/bb_scheduler" "$CONFIG_DIR/scheduler.jsonnet" \
    >"$LOG_DIR/bb_scheduler.log" 2>&1 9>&- &
  write_pidfile "$RUN_DIR/bb_scheduler.pid" "$!" "$BIN_DIR/bb_scheduler $CONFIG_DIR/scheduler.jsonnet"
  wait_http "bb_scheduler" "http://127.0.0.1:9982/metrics" "$RUN_DIR/bb_scheduler.pid" 30

  start_runners_and_worker

  write_state_env
  RESET_OK=1
  trap - EXIT INT TERM
  echo "Worker & scheduler cold-reset complete (mode=$MODE, slots=$SLOTS, sandbox=$SANDBOX; bb_storage kept warm)."
}

cmd_status() {
  echo "=== State ($RUN_DIR/state.env) ==="
  cat "$RUN_DIR/state.env" 2>/dev/null || echo "(stopped)"
  echo "=== Socket dir owner ($OWNER_FILE) ==="
  cat "$OWNER_FILE" 2>/dev/null || echo "(unowned)"
  echo "=== Processes ==="
  local pf pid name
  for pf in "$RUN_DIR"/*.pid; do
    [[ -f "$pf" ]] || continue
    IFS= read -r pid <"$pf" || true
    name=$(basename "$pf" .pid)
    if pidfile_matches_process "$pf"; then
      echo "  UP   $name (pid=$pid)"
    else
      echo "  DEAD $name (stale pid=$pid)"
    fi
  done
  echo "=== Mounts under $WORK_DIR/worker/build-* ==="
  list_owned_mounts | sed 's/^/  /' || true
  echo "=== Runner sockets in $RUNNER_SOCKET_DIR ==="
  ls -ld "$RUNNER_SOCKET_DIR" 2>/dev/null || true
  ls -la "$RUNNER_SOCKET_DIR" 2>/dev/null || true
  echo "=== NFSv4 sockets in $NFS_SOCKET_DIR ==="
  ls -ld "$NFS_SOCKET_DIR" 2>/dev/null || true
  ls -la "$NFS_SOCKET_DIR" 2>/dev/null || true
  echo "=== Seatbelt profiles in $RUN_DIR ==="
  ls -la "$RUN_DIR"/sandbox-slot-*.sb 2>/dev/null || echo "  (none)"
}

cmd_verify_isolation() {
  local state_file="$RUN_DIR/state.env"
  local sb_profile="$RUN_DIR/sandbox-slot-0.sb"
  if [[ ! -f "$state_file" ]]; then
    >&2 echo "Error: stack does not appear to be running (missing $state_file)."
    return 1
  fi

  local st_mode="" st_slots="" st_sandbox="" st_uid_base="" st_gid="" key val
  while IFS='=' read -r key val; do
    case "$key" in
      MODE) st_mode="$val" ;;
      SLOTS) st_slots="$val" ;;
      SANDBOX) st_sandbox="$val" ;;
      RUNNER_UID_BASE) st_uid_base="$val" ;;
      RUNNER_GID) st_gid="$val" ;;
    esac
  done <"$state_file"

  if [[ "$st_sandbox" != "1" ]]; then
    >&2 echo "Error: running stack has SANDBOX=${st_sandbox:-0} (mode=$st_mode); Seatbelt isolation is active on nfsv4.* without --no-sandbox."
    return 1
  fi
  if ! [[ "$st_slots" =~ ^[1-4]$ ]]; then
    >&2 echo "Error: invalid SLOTS='$st_slots' in $state_file."
    return 1
  fi
  local expected_runners="$st_slots"
  if [[ "$st_mode" == "native-1dir" ]]; then
    expected_runners=1
  fi

  local svc i rpid runner_pids=""
  for svc in bb_frontend bb_worker; do
    if ! pidfile_matches_process "$RUN_DIR/$svc.pid"; then
      >&2 echo "Error: $svc is not running under $WORK_DIR."
      return 1
    fi
  done
  for ((i = 0; i < expected_runners; i++)); do
    if [[ ! -f "$RUN_DIR/sandbox-slot-$i.sb" ]]; then
      >&2 echo "Error: missing Seatbelt profile $RUN_DIR/sandbox-slot-$i.sb."
      return 1
    fi
    if ! pidfile_matches_process "$RUN_DIR/bb_runner-$i.pid"; then
      >&2 echo "Error: bb_runner-$i is not running under $WORK_DIR."
      return 1
    fi
    IFS= read -r rpid <"$RUN_DIR/bb_runner-$i.pid" || true
    if [[ -n "$runner_pids" ]]; then
      runner_pids="$runner_pids,$rpid"
    else
      runner_pids="$rpid"
    fi
  done
  local worker_pid
  IFS= read -r worker_pid <"$RUN_DIR/bb_worker.pid" || true

  echo "Verifying live confinement for all $expected_runners runner slot(s) + slot-0 functional probes ($sb_profile, mode=$st_mode, slots=$st_slots, uid_base=${st_uid_base:-none})..."

  python3 - "$sb_profile" "$st_mode" "$st_slots" "$st_uid_base" "$st_gid" \
    "$WORK_DIR" "$RUNNER_SOCKET_DIR" "$NFS_SOCKET_DIR" "$worker_pid" "$runner_pids" <<'PY'
import ctypes
import errno
import os
import re
import socket
import stat
import subprocess
import sys

(
    sb_profile,
    st_mode,
    st_slots_str,
    st_uid_base,
    st_gid,
    work_dir,
    runner_sock_dir,
    nfs_sock_dir,
    worker_pid_str,
    runner_pids_csv,
) = sys.argv[1:11]
runner_pids = [int(p) for p in runner_pids_csv.split(",") if p]
MAX_ID = 2147483647
if not re.fullmatch(r"[1-4]", st_slots_str):
    sys.stderr.write(f"Error: invalid SLOTS='{st_slots_str}' in state.env.\n")
    sys.exit(1)
st_slots = int(st_slots_str)
worker_pid = int(worker_pid_str)
failed = 0
drop_uid = None
drop_gid = None

if st_uid_base:
    if not re.fullmatch(r"[1-9][0-9]*", st_uid_base):
        sys.stderr.write(f"Error: invalid RUNNER_UID_BASE='{st_uid_base}' in state.env.\n")
        sys.exit(1)
    uid_base_val = int(st_uid_base)
    if uid_base_val + st_slots - 1 > MAX_ID:
        sys.stderr.write(
            f"Error: RUNNER_UID_BASE='{st_uid_base}' with SLOTS={st_slots} out of valid range in state.env.\n"
        )
        sys.exit(1)
    if not st_gid or not re.fullmatch(r"0|[1-9][0-9]*", st_gid) or int(st_gid) > MAX_ID:
        sys.stderr.write(f"Error: missing or invalid effective RUNNER_GID='{st_gid}' in state.env.\n")
        sys.exit(1)
    if os.geteuid() != 0:
        sys.stderr.write(
            f"Error: RUNNER_UID_BASE={st_uid_base} (effective GID {st_gid}) recorded in state.env; "
            "run verify-isolation as root so action-facing probes can drop to slot-0 credentials.\n"
        )
        sys.exit(1)
    drop_uid = uid_base_val
    drop_gid = int(st_gid)

# Read the 0600 Seatbelt profile as the launcher so dropped-UID children do not need file read access.
with open(sb_profile, "r", encoding="utf-8") as _sb_fh:
    profile_text = _sb_fh.read()


def ok(msg: str) -> None:
    print(f"  PASS: {msg}")


def bad(msg: str) -> None:
    global failed
    sys.stderr.write(f"  FAIL: {msg}\n")
    failed = 1


def run_in_sandbox(code: str, *args: str) -> subprocess.CompletedProcess:
    kwargs = {"capture_output": True, "text": True}
    if drop_uid is not None:
        kwargs["user"] = drop_uid
        kwargs["group"] = drop_gid
        kwargs["extra_groups"] = []
    return subprocess.run(
        ["/usr/bin/sandbox-exec", "-p", profile_text, sys.executable, "-c", code, *args],
        **kwargs,
    )


def check_dir_mode(path: str, expected_mode: int) -> None:
    try:
        st = os.lstat(path)
    except OSError as exc:
        bad(f"stat {path} failed: {exc}")
        return
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
        bad(f"{path} is not a regular directory")
        return
    mode = stat.S_IMODE(st.st_mode)
    if mode == expected_mode:
        ok(f"{path} permissions are {mode:04o}")
    else:
        bad(f"{path} permissions expected {expected_mode:04o}, got {mode:04o}")


DENIED_RC = 42


def assert_denied(res: subprocess.CompletedProcess, label: str, allowed_errnos=("EPERM", "EACCES")) -> None:
    err_name = res.stdout.strip()
    if res.returncode == DENIED_RC and err_name in allowed_errnos:
        ok(f"{label} denied ({err_name})")
    elif res.returncode == 0:
        bad(f"sandbox unexpectedly allowed: {label}")
    else:
        bad(
            f"{label} did not return {'/'.join(allowed_errnos)} "
            f"(rc={res.returncode}, out={err_name!r}, err={res.stderr.strip()!r})"
        )


def check_read_denied(path: str, label: str) -> None:
    # Confirm path exists and is readable outside the sandbox first (no false PASS on ENOENT).
    try:
        os.listdir(path)
    except OSError as exc:
        bad(f"precheck failed: {label} is not readable outside sandbox ({exc})")
        return
    res = run_in_sandbox(
        """
import errno, os, sys
try:
    os.listdir(sys.argv[1])
    sys.exit(0)
except OSError as e:
    print(errno.errorcode.get(e.errno, str(e.errno)))
    sys.exit(42 if e.errno in (errno.EPERM, errno.EACCES) else 43)
""",
        path,
    )
    assert_denied(res, f"reading {label}")


def check_unix_connect_denied(sock_path: str, label: str, expected_mode=None) -> None:
    try:
        st = os.lstat(sock_path)
    except OSError as exc:
        bad(f"precheck failed: {label} missing ({exc})")
        return
    if not stat.S_ISSOCK(st.st_mode):
        bad(f"precheck failed: {label} is not a UNIX socket")
        return
    if expected_mode is not None:
        mode = stat.S_IMODE(st.st_mode)
        if mode == expected_mode:
            ok(f"{label} permissions are {mode:04o}")
        else:
            bad(f"{label} permissions expected {expected_mode:04o}, got {mode:04o}")
    # Unconfined liveness precheck: confirm a live listener accepts connections outside sandbox.
    probe = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    probe.settimeout(1.0)
    try:
        probe.connect(sock_path)
    except OSError as exc:
        bad(f"precheck failed: {label} is not accepting connections outside sandbox ({exc})")
        return
    finally:
        probe.close()
    res = run_in_sandbox(
        """
import errno, socket, sys
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.settimeout(1.0)
try:
    s.connect(sys.argv[1])
    sys.exit(0)
except OSError as e:
    print(errno.errorcode.get(e.errno, str(e.errno)))
    sys.exit(42 if e.errno in (errno.EPERM, errno.EACCES) else 43)
finally:
    s.close()
""",
        sock_path,
    )
    assert_denied(res, f"connecting to {label}")


def check_tcp_connect_denied(host: str, port: int, label: str) -> None:
    # Confirm the target TCP endpoint is genuinely reachable outside the sandbox first.
    try:
        s = socket.create_connection((host, port), timeout=1.0)
        s.close()
    except OSError as exc:
        bad(f"precheck failed: {label} ({host}:{port}) unreachable outside sandbox ({exc})")
        return
    res = run_in_sandbox(
        """
import errno, socket, sys
try:
    s = socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=1.0)
    s.close()
    sys.exit(0)
except OSError as e:
    print(errno.errorcode.get(e.errno, str(e.errno)))
    sys.exit(42 if e.errno in (errno.EPERM, errno.EACCES) else 43)
""",
        host,
        str(port),
    )
    assert_denied(res, f"outbound TCP to {label} ({host}:{port})")


# 0. Verify EVERY live bb_runner-<i> PID is actually Seatbelt-confined in the kernel.
libsystem = ctypes.CDLL("/usr/lib/libSystem.B.dylib", use_errno=True)
libsystem.sandbox_check.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int]
libsystem.sandbox_check.restype = ctypes.c_int
for slot_idx, rpid in enumerate(runner_pids):
    rc = libsystem.sandbox_check(rpid, None, 0)
    if rc == 1:
        ok(f"live bb_runner-{slot_idx} (pid={rpid}) is Seatbelt-confined (sandbox_check=1)")
    elif rc == 0:
        bad(f"live bb_runner-{slot_idx} (pid={rpid}) is NOT Seatbelt-confined (sandbox_check=0)")
    else:
        bad(f"sandbox_check failed for live bb_runner-{slot_idx} (pid={rpid}, rc={rc}, errno={ctypes.get_errno()})")

# 1. Kernel-facing NFSv4 socket directory and socket permissions + denials.
check_dir_mode(nfs_sock_dir, 0o700)
check_read_denied(nfs_sock_dir, nfs_sock_dir)
if st_mode.startswith("nfsv4."):
    check_unix_connect_denied(
        os.path.join(nfs_sock_dir, "nfs-0.sock"),
        os.path.join(nfs_sock_dir, "nfs-0.sock"),
        expected_mode=0o600,
    )

# 2. Sensitive worker/auth state and credential read denials.
check_read_denied(os.path.join(work_dir, "auth"), os.path.join(work_dir, "auth"))
check_read_denied(os.path.join(work_dir, "worker", "cas"), os.path.join(work_dir, "worker", "cas"))
def extract_deny_rw_blocks(sb_text: str):
    """Extract balanced (deny file-read* file-write* ...) s-expressions from a Seatbelt profile."""
    blocks = []
    needle = "(deny file-read* file-write*"
    idx = 0
    while True:
        start = sb_text.find(needle, idx)
        if start == -1:
            break
        depth = 0
        in_str = False
        escaped = False
        end = -1
        for pos in range(start, len(sb_text)):
            ch = sb_text[pos]
            if in_str:
                if escaped:
                    escaped = False
                elif ch == "\\":
                    escaped = True
                elif ch == '"':
                    in_str = False
            else:
                if ch == '"':
                    in_str = True
                elif ch == "(":
                    depth += 1
                elif ch == ")":
                    depth -= 1
                    if depth == 0:
                        end = pos + 1
                        break
        if end == -1:
            break
        blocks.append(sb_text[start:end])
        idx = end
    return blocks


home_dir = os.path.expanduser("~")
vault_token = os.path.join(home_dir, ".vault-token")
vault_token_variants = [vault_token]
vault_token_real = os.path.realpath(vault_token)
if vault_token_real != vault_token:
    vault_token_variants.append(vault_token_real)

deny_rw_blocks = extract_deny_rw_blocks(profile_text)
missing_vt_variants = [
    v for v in vault_token_variants
    if not any(f'(literal "{v}")' in blk for blk in deny_rw_blocks)
]
if missing_vt_variants:
    bad(f"{vault_token} missing from (deny file-read* file-write* ...) in {sb_profile}: {missing_vt_variants}")
elif os.path.exists(vault_token):
    try:
        with open(vault_token, "rb") as _vt:
            _vt.read(1)
    except OSError as exc:
        bad(f"precheck failed: {vault_token} is not readable outside sandbox ({exc})")
    else:
        res = run_in_sandbox(
            """
import errno, sys
try:
    with open(sys.argv[1], "rb") as fh:
        fh.read(1)
    sys.exit(0)
except OSError as e:
    print(errno.errorcode.get(e.errno, str(e.errno)))
    sys.exit(42 if e.errno in (errno.EPERM, errno.EACCES) else 43)
""",
            vault_token,
        )
        assert_denied(res, f"reading {vault_token}")
else:
    # Never create or unlink the real ~/.vault-token path. Rule membership in the
    # active (deny file-read* file-write* ...) form is verified above; also run a
    # read-only functional denial check against an existing denylisted $HOME path if present.
    ok(f"{vault_token} absent on host; verified in active (deny file-read* file-write* ...) rule (no host file touched)")
    for cred_rel in (".ssh", ".aws", ".config/gh", ".kube", ".gnupg", "Library/Keychains"):
        cred_path = os.path.join(home_dir, cred_rel)
        if os.path.isdir(cred_path):
            check_read_denied(cred_path, cred_path)
            break

# 3. Sibling slot isolation when >= 2 slots.
if st_mode != "native-1dir" and st_slots >= 2:
    check_read_denied(
        os.path.join(work_dir, "worker", "build-1"),
        f"sibling {os.path.join(work_dir, 'worker', 'build-1')}",
    )
    check_unix_connect_denied(
        os.path.join(runner_sock_dir, "runner-1.sock"),
        f"sibling {os.path.join(runner_sock_dir, 'runner-1.sock')}",
    )

# 4. External filesystem write denial (must be EPERM/EACCES).
outside_probe = f"/tmp/bb-sandbox-probe-{os.getpid()}"
if os.path.exists(outside_probe):
    os.unlink(outside_probe)
res = run_in_sandbox(
    """
import errno, sys
try:
    with open(sys.argv[1], "w") as fh:
        fh.write("x")
    sys.exit(0)
except OSError as e:
    print(errno.errorcode.get(e.errno, str(e.errno)))
    sys.exit(42 if e.errno in (errno.EPERM, errno.EACCES) else 43)
""",
    outside_probe,
)
if os.path.exists(outside_probe):
    os.unlink(outside_probe)
assert_denied(res, "writing outside build-0/tmp-0")

# 5. Outbound TCP denials (zero public internet traffic: bb_frontend + controlled ephemeral listener).
check_tcp_connect_denied("127.0.0.1", 8980, "bb_frontend")
listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
listener.bind(("127.0.0.1", 0))
listener.listen(4)
try:
    ephemeral_port = listener.getsockname()[1]
    check_tcp_connect_denied("127.0.0.1", ephemeral_port, "ephemeral local TCP listener")
finally:
    listener.close()

# 6. Process signal isolation against bb_worker (confirmed signalable outside sandbox first).
try:
    os.kill(worker_pid, 0)
except OSError as exc:
    bad(f"precheck failed: bb_worker (pid={worker_pid}) not signalable outside sandbox ({exc})")
else:
    res = run_in_sandbox(
        """
import errno, os, sys
try:
    os.kill(int(sys.argv[1]), 0)
    sys.exit(0)
except OSError as e:
    print(errno.errorcode.get(e.errno, str(e.errno)))
    sys.exit(42 if e.errno == errno.EPERM else 43)
""",
        str(worker_pid),
    )
    cred_note = f" as slot-0 uid={drop_uid} gid={drop_gid}" if drop_uid is not None else ""
    assert_denied(res, f"signaling bb_worker (pid={worker_pid}){cred_note}", allowed_errnos=("EPERM",))

# 7. Positive NFSv4 mount check: slot-0 build-0 is backed by nfs-0.sock and readable inside sandbox.
if st_mode.startswith("nfsv4."):
    build0 = os.path.join(work_dir, "worker", "build-0")
    nfs0 = os.path.join(nfs_sock_dir, "nfs-0.sock")
    mount_out = subprocess.run(["mount"], capture_output=True, text=True).stdout
    expected_entry = f"<{nfs0}>:/ on {build0} ("
    if expected_entry in mount_out:
        ok(f"NFSv4 mount active ({nfs0} -> {build0})")
    else:
        bad(f"expected NFSv4 mount entry '{expected_entry}' not found")
    res = run_in_sandbox(
        """
import os, sys
os.listdir(sys.argv[1])
""",
        build0,
    )
    if res.returncode == 0:
        ok(f"reading own slot-0 mount {build0} allowed")
    else:
        bad(f"sandbox blocked reading own slot-0 mount {build0} (rc={res.returncode}, err={res.stderr.strip()!r})")

# 8. Positive check: writing inside slot-0's own tmp-0 and /dev/fd, /dev/stdout, /dev/stderr succeeds.
res_dev = run_in_sandbox(
    """
import os, sys
for p in ("/dev/stdout", "/dev/stderr", "/dev/fd/1", "/dev/fd/2"):
    with open(p, "wb") as fh:
        fh.write(b"")
"""
)
if res_dev.returncode == 0:
    ok("writing to /dev/stdout, /dev/stderr, and /dev/fd/{1,2} allowed")
else:
    bad(f"sandbox blocked writing to /dev/stdout|/dev/stderr|/dev/fd (rc={res_dev.returncode}, err={res_dev.stderr.strip()!r})")

inside_probe = os.path.join(work_dir, "worker", "tmp-0", f".isolation-probe-{os.getpid()}")
res = run_in_sandbox(
    """
import os, sys
with open(sys.argv[1], "w") as fh:
    fh.write("ok")
with open(sys.argv[1], "r") as fh:
    assert fh.read() == "ok"
os.unlink(sys.argv[1])
""",
    inside_probe,
)
if res.returncode == 0:
    ok("writing inside slot-0 tmp-0 allowed")
else:
    if os.path.exists(inside_probe):
        os.unlink(inside_probe)
    bad(f"sandbox blocked writing inside slot-0 tmp-0 (rc={res.returncode}, err={res.stderr.strip()})")

if failed:
    sys.stderr.write("Isolation verification FAILED.\n")
    sys.exit(1)
print("Isolation verification PASSED.")
PY
}

cleanup_preflight_auth() {
  if [[ -n "${PREFLIGHT_TOKEN_FILE:-}" ]]; then
    rm -f "$PREFLIGHT_TOKEN_FILE" "$PREFLIGHT_TOKEN_FILE".tmp.*
    PREFLIGHT_TOKEN_FILE=""
  fi
}

cmd_preflight_fallback() {
  require_grpcurl
  validate_trusted_upstream
  ensure_dirs
  # Use a script-level global so the EXIT trap stays valid after function return under Bash 3.2 + set -u,
  # and keep preflight isolated from any live stack's auth/authorization file.
  PREFLIGHT_TOKEN_FILE=$(umask 077 && mktemp "$AUTH_DIR/.preflight-authorization.XXXXXX")
  trap cleanup_preflight_auth EXIT
  trap 'cleanup_preflight_auth; exit 130' INT
  trap 'cleanup_preflight_auth; exit 143' TERM

  echo "1. Checking credential helper ($REPO_ROOT/bazel/tools/credential-helper)..."
  refresh_auth_header "$PREFLIGHT_TOKEN_FILE"
  echo "   OK: obtained Authorization header via credential-helper (stored mode 0600 in isolated temp file)"

  echo "2. Checking REv2 GetCapabilities on $UPSTREAM_FRONTEND (instance=ci/datadog-agent)..."
  # grpcurl -expand-headers expands BB_AUTH_HEADER internally so tokens stay off argv.
  # shellcheck disable=SC2016
  BB_AUTH_HEADER=$(cat "$PREFLIGHT_TOKEN_FILE") \
    grpcurl -connect-timeout 5 -max-time 15 -expand-headers -H 'authorization: ${BB_AUTH_HEADER}' \
      -d '{"instance_name":"ci/datadog-agent"}' \
      "$UPSTREAM_FRONTEND" \
      build.bazel.remote.execution.v2.Capabilities/GetCapabilities

  echo "3. Checking authenticated FindMissingBlobs (read-only probe of empty blob SHA-256)..."
  # grpcurl -expand-headers expands BB_AUTH_HEADER internally so tokens stay off argv.
  # shellcheck disable=SC2016
  BB_AUTH_HEADER=$(cat "$PREFLIGHT_TOKEN_FILE") \
    grpcurl -connect-timeout 5 -max-time 15 -expand-headers -H 'authorization: ${BB_AUTH_HEADER}' \
      -d '{"instance_name":"ci/datadog-agent","blob_digests":[{"hash":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","size_bytes":"0"}]}' \
      "$UPSTREAM_FRONTEND" \
      build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs

  cleanup_preflight_auth
  trap - EXIT INT TERM
  echo "Preflight passed: $UPSTREAM_FRONTEND is reachable and authenticated (read-only)."
}

case "$SUBCMD" in
  start|stop|reset-worker)
    if [[ "${BB_STACK_LOCKED:-0}" != "1" ]] || ! lifecycle_lock_is_held; then
      run_with_lifecycle_lock
    fi
    unset BB_STACK_LOCKED
    ;;
esac

case "$SUBCMD" in
  start) cmd_start ;;
  stop) cmd_stop ;;
  status) cmd_status ;;
  reset-worker) cmd_reset_worker ;;
  verify-isolation) cmd_verify_isolation ;;
  preflight-fallback) cmd_preflight_fallback ;;
  *)
    >&2 echo "Unknown subcommand: $SUBCMD"
    usage >&2
    exit 2
    ;;
esac
