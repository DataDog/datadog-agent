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
OWNER_FILE="$SOCKET_DIR/.owner"
LOCK_FILE="$SOCKET_DIR/.lifecycle.lock"
MODE="${MODE:-native-4dir}"
SLOTS="${SLOTS:-4}"
ENABLE_FALLBACK="${ENABLE_FALLBACK:-0}"
FALLBACK_AC="${FALLBACK_AC:-0}"
UPSTREAM_FRONTEND="${UPSTREAM_FRONTEND:-buildbarn-frontend-datadog-agent.us1.ddbuild.io:443}"
RUNNER_UID_BASE="${RUNNER_UID_BASE:-}"
RUNNER_GID="${RUNNER_GID:-}"

usage() {
  cat <<'EOF'
Usage:
  stack.sh start [options]
  stack.sh stop [--work-dir <path.noindex>]
  stack.sh status [--work-dir <path.noindex>]
  stack.sh reset-worker [options]
  stack.sh preflight-fallback [--upstream <host:port>] [--work-dir <path.noindex>]

Options:
  --mode <mode>            native-1dir | native-4dir | nfsv4.0-4dir | nfsv4.1-4dir (default: native-4dir)
  --slots <N>              Runner/concurrency count in 1..4 (default: 4; use 1 for Phase 1 smoke)
  --work-dir <dir>         Spotlight-excluded state root ending in .noindex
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
    --enable-fallback)
      ENABLE_FALLBACK=1
      shift
      ;;
    --fallback-ac)
      FALLBACK_AC=1
      shift
      ;;
    --upstream)
      UPSTREAM_FRONTEND="$2"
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

if [[ "$WORK_DIR" != *.noindex ]]; then
  >&2 echo "Error: WORK_DIR must end with .noindex to exclude Spotlight indexing (got: $WORK_DIR)."
  exit 1
fi

# Canonicalize WORK_DIR so owner-lock and mount-prefix comparisons match consistently.
canonicalize_work_dir() {
  python3 - "$1" <<'PY'
import os, sys
print(os.path.realpath(os.path.expanduser(sys.argv[1])))
PY
}
WORK_DIR=$(canonicalize_work_dir "$WORK_DIR")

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

ensure_dirs() {
  mkdir -p "$WORK_DIR" "$LOG_DIR" "$RUN_DIR" "$AUTH_DIR"
  chmod 700 "$AUTH_DIR"
  touch "$WORK_DIR/.metadata_never_index"
  mkdir -p "$SOCKET_DIR"
  chmod 700 "$SOCKET_DIR"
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
  mkdir -p "$SOCKET_DIR"
  chmod 700 "$SOCKET_DIR"
  # Migrate any legacy directory lock from older runs.
  if [[ -d "$LOCK_FILE" ]]; then
    rm -rf "$LOCK_FILE"
  fi
  exec python3 -c '
import fcntl, os, sys, time

lock_path = sys.argv[1]
script = sys.argv[2]
args = sys.argv[3:]
fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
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

acquire_socket_owner() {
  mkdir -p "$SOCKET_DIR"
  chmod 700 "$SOCKET_DIR"
  if [[ -f "$OWNER_FILE" ]]; then
    local owner
    owner=$(cat "$OWNER_FILE" 2>/dev/null || true)
    if [[ -n "$owner" && "$owner" != "$WORK_DIR" ]]; then
      if work_dir_has_live_processes "$owner"; then
        >&2 echo "Error: $SOCKET_DIR and local Buildbarn ports (8980-8984/9980-9986) are owned by active WORK_DIR: $owner"
        >&2 echo "Stop that stack first: $0 stop --work-dir '$owner'"
        return 1
      fi
      echo "Reclaiming stale $SOCKET_DIR ownership from stopped WORK_DIR: $owner"
    fi
  fi
  local tmp_owner="$SOCKET_DIR/.owner.tmp.$$"
  (umask 077 && printf '%s\n' "$WORK_DIR" >"$tmp_owner")
  mv -f "$tmp_owner" "$OWNER_FILE"
}

is_socket_owner() {
  if [[ ! -f "$OWNER_FILE" ]]; then
    return 0
  fi
  local owner
  owner=$(cat "$OWNER_FILE" 2>/dev/null || true)
  [[ -z "$owner" || "$owner" == "$WORK_DIR" ]]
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
  for ((i = 0; i < 40; i++)); do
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

wait_http() {
  local name="$1" url="$2" pidfile="$3" timeout_secs="${4:-30}"
  local deadline=$((SECONDS + timeout_secs))
  while (( SECONDS < deadline )); do
    if curl -fsS --max-time 1 "$url" >/dev/null 2>&1; then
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
refresh_auth_header() {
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
' "$AUTH_DIR/authorization"
}

start_token_refresher() {
  refresh_auth_header
  (
    while true; do
      sleep 1800
      refresh_auth_header || true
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

start_runners_and_worker() {
  local n i build_dir sock metrics_port uid_val gid_val
  n=$(runner_count_for_mode)

  for ((i = 0; i < n; i++)); do
    build_dir="$WORK_DIR/worker/build-$i"
    sock="$SOCKET_DIR/runner-$i.sock"
    metrics_port=$((9990 + i))
    mkdir -p "$build_dir"
    if [[ "$MODE" == native-* ]]; then
      mkdir -p "$WORK_DIR/worker/cache-$i"
    fi
    rm -f "$sock" "$SOCKET_DIR/nfs-$i.sock"

    uid_val=""
    gid_val=""
    if [[ -n "$RUNNER_UID_BASE" ]]; then
      uid_val=$((RUNNER_UID_BASE + i))
      gid_val="${RUNNER_GID:-$(id -g)}"
    fi

    local runner_tmp="$WORK_DIR/worker/tmp-$i"
    mkdir -p "$runner_tmp"

    TMPDIR="$runner_tmp"       BB_RUNNER_SLOT="$i"       BB_RUNNER_BUILD_DIR="$build_dir"       BB_RUNNER_SOCKET="$sock"       BB_RUNNER_METRICS_PORT="$metrics_port"       BB_RUNNER_UID="$uid_val"       BB_RUNNER_GID="$gid_val"       nohup "$BIN_DIR/bb_runner" "$CONFIG_DIR/runner.jsonnet"       >"$LOG_DIR/bb_runner-$i.log" 2>&1 9>&- &
    write_pidfile "$RUN_DIR/bb_runner-$i.pid" "$!" "$BIN_DIR/bb_runner $CONFIG_DIR/runner.jsonnet"
  done

  for ((i = 0; i < n; i++)); do
    wait_socket "bb_runner-$i" "$SOCKET_DIR/runner-$i.sock" "$RUN_DIR/bb_runner-$i.pid" 15
    wait_http "bb_runner-$i" "http://127.0.0.1:$((9990 + i))/metrics" "$RUN_DIR/bb_runner-$i.pid" 15
  done

  BB_WORK_DIR="$WORK_DIR"     BB_MODE="$MODE"     BB_SLOTS="$SLOTS"     BB_SOCKET_DIR="$SOCKET_DIR"     nohup "$BIN_DIR/bb_worker" "$CONFIG_DIR/worker.jsonnet"     >"$LOG_DIR/bb_worker.log" 2>&1 9>&- &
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
  fi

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
  # Stop bb_worker first so in-process NFSv4 servers cleanly unmount.
  stop_pidfile "$RUN_DIR/bb_worker.pid"
  local pf
  for pf in "$RUN_DIR"/bb_runner-*.pid; do
    [[ -f "$pf" ]] || continue
    stop_pidfile "$pf"
  done
  stop_pidfile "$RUN_DIR/bb_scheduler.pid"
  unmount_stale_builds
  if is_socket_owner; then
    rm -f "$SOCKET_DIR"/runner-*.sock "$SOCKET_DIR"/nfs-*.sock
  fi
}

_stop_stack_locked() {
  local rc=0
  stop_worker_and_scheduler || rc=$?
  stop_pidfile "$RUN_DIR/bb_frontend.pid"
  stop_pidfile "$RUN_DIR/bb_storage.pid"
  stop_pidfile "$RUN_DIR/token-refresher.pid"
  rm -f "$RUN_DIR/state.env"
  rm -f "$AUTH_DIR/authorization" "$AUTH_DIR"/authorization.tmp.*
  unmount_stale_builds || rc=$?
  if is_socket_owner; then
    rm -f "$SOCKET_DIR"/runner-*.sock "$SOCKET_DIR"/nfs-*.sock "$OWNER_FILE"
  else
    echo "Note: leaving $SOCKET_DIR intact (owned by $(cat "$OWNER_FILE" 2>/dev/null || echo unknown))."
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

  BB_WORK_DIR="$WORK_DIR"     BB_ENABLE_FALLBACK="$ENABLE_FALLBACK"     BB_FALLBACK_AC="$FALLBACK_AC"     BB_UPSTREAM_FRONTEND="$UPSTREAM_FRONTEND"     nohup "$BIN_DIR/bb_storage" "$CONFIG_DIR/storage.jsonnet"     >"$LOG_DIR/bb_storage.log" 2>&1 9>&- &
  write_pidfile "$RUN_DIR/bb_storage.pid" "$!" "$BIN_DIR/bb_storage $CONFIG_DIR/storage.jsonnet"
  wait_http "bb_storage" "http://127.0.0.1:9981/metrics" "$RUN_DIR/bb_storage.pid" 30

  nohup "$BIN_DIR/bb_scheduler" "$CONFIG_DIR/scheduler.jsonnet"     >"$LOG_DIR/bb_scheduler.log" 2>&1 9>&- &
  write_pidfile "$RUN_DIR/bb_scheduler.pid" "$!" "$BIN_DIR/bb_scheduler $CONFIG_DIR/scheduler.jsonnet"
  wait_http "bb_scheduler" "http://127.0.0.1:9982/metrics" "$RUN_DIR/bb_scheduler.pid" 30

  nohup "$BIN_DIR/bb_storage" "$CONFIG_DIR/frontend.jsonnet"     >"$LOG_DIR/bb_frontend.log" 2>&1 9>&- &
  write_pidfile "$RUN_DIR/bb_frontend.pid" "$!" "$BIN_DIR/bb_storage $CONFIG_DIR/frontend.jsonnet"
  wait_http "bb_frontend" "http://127.0.0.1:9980/metrics" "$RUN_DIR/bb_frontend.pid" 30

  start_runners_and_worker

  cat >"$RUN_DIR/state.env" <<EOF
MODE=$MODE
SLOTS=$SLOTS
ENABLE_FALLBACK=$ENABLE_FALLBACK
FALLBACK_AC=$FALLBACK_AC
UPSTREAM_FRONTEND=$UPSTREAM_FRONTEND
WORK_DIR=$WORK_DIR
EOF

  STARTED_OK=1
  trap - EXIT INT TERM
  echo "macOS Buildbarn PoC stack started (mode=$MODE, slots=$SLOTS, fallback=$ENABLE_FALLBACK, frontend=grpc://127.0.0.1:8980)."
}

cmd_start() {
  _start_stack_locked
}

cmd_reset_worker() {
  acquire_socket_owner
  if [[ ! -f "$RUN_DIR/bb_storage.pid" ]] || ! pidfile_matches_process "$RUN_DIR/bb_storage.pid"; then
    echo "bb_storage not running; performing full start..."
    _start_stack_locked
    return
  fi

  stop_worker_and_scheduler
  # unmount_stale_builds inside stop_worker_and_scheduler fails closed before any rm -rf.
  rm -rf "$WORK_DIR/worker/cas" "$WORK_DIR"/worker/cache-* "$WORK_DIR/worker/filepool" "$WORK_DIR"/worker/build-* "$WORK_DIR"/worker/tmp-*
  mkdir -p "$WORK_DIR/worker/cas/persistent_state"

  nohup "$BIN_DIR/bb_scheduler" "$CONFIG_DIR/scheduler.jsonnet"     >"$LOG_DIR/bb_scheduler.log" 2>&1 9>&- &
  write_pidfile "$RUN_DIR/bb_scheduler.pid" "$!" "$BIN_DIR/bb_scheduler $CONFIG_DIR/scheduler.jsonnet"
  wait_http "bb_scheduler" "http://127.0.0.1:9982/metrics" "$RUN_DIR/bb_scheduler.pid" 30

  start_runners_and_worker

  cat >"$RUN_DIR/state.env" <<EOF
MODE=$MODE
SLOTS=$SLOTS
ENABLE_FALLBACK=$ENABLE_FALLBACK
FALLBACK_AC=$FALLBACK_AC
UPSTREAM_FRONTEND=$UPSTREAM_FRONTEND
WORK_DIR=$WORK_DIR
EOF
  echo "Worker & scheduler cold-reset complete (mode=$MODE, slots=$SLOTS; bb_storage kept warm)."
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
  echo "=== Sockets in $SOCKET_DIR ==="
  ls -la "$SOCKET_DIR" 2>/dev/null || true
}

cmd_preflight_fallback() {
  validate_trusted_upstream
  ensure_dirs
  local had_live_stack=0
  if work_dir_has_live_processes "$WORK_DIR"; then
    had_live_stack=1
  fi
  cleanup_preflight_auth() {
    if [[ "$had_live_stack" -eq 0 ]]; then
      rm -f "$AUTH_DIR/authorization" "$AUTH_DIR"/authorization.tmp.*
    fi
  }
  trap cleanup_preflight_auth EXIT
  trap 'cleanup_preflight_auth; exit 130' INT
  trap 'cleanup_preflight_auth; exit 143' TERM

  echo "1. Checking credential helper ($REPO_ROOT/bazel/tools/credential-helper)..."
  refresh_auth_header
  echo "   OK: obtained Authorization header via credential-helper (stored mode 0600)"

  echo "2. Checking REv2 GetCapabilities on $UPSTREAM_FRONTEND (instance=ci/datadog-agent)..."
  # grpcurl -expand-headers expands BB_AUTH_HEADER internally so tokens stay off argv.
  # shellcheck disable=SC2016
  BB_AUTH_HEADER=$(cat "$AUTH_DIR/authorization") \
    grpcurl -connect-timeout 5 -max-time 15 -expand-headers -H 'authorization: ${BB_AUTH_HEADER}' \
      -d '{"instance_name":"ci/datadog-agent"}' \
      "$UPSTREAM_FRONTEND" \
      build.bazel.remote.execution.v2.Capabilities/GetCapabilities

  echo "3. Checking authenticated FindMissingBlobs (read-only probe of empty blob SHA-256)..."
  # grpcurl -expand-headers expands BB_AUTH_HEADER internally so tokens stay off argv.
  # shellcheck disable=SC2016
  BB_AUTH_HEADER=$(cat "$AUTH_DIR/authorization") \
    grpcurl -connect-timeout 5 -max-time 15 -expand-headers -H 'authorization: ${BB_AUTH_HEADER}' \
      -d '{"instance_name":"ci/datadog-agent","blob_digests":[{"hash":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","size_bytes":"0"}]}' \
      "$UPSTREAM_FRONTEND" \
      build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs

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
  preflight-fallback) cmd_preflight_fallback ;;
  *)
    >&2 echo "Unknown subcommand: $SUBCMD"
    usage >&2
    exit 2
    ;;
esac
