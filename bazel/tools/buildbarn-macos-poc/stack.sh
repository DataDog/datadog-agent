#!/usr/bin/env bash
set -euo pipefail

# Lifecycle manager for the local macOS Buildbarn RBE PoC stack.
# Manages bb_storage, bb_scheduler, bb_frontend, bb_runner (1..4), and bb_worker.

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(CDPATH='' cd -- "$SCRIPT_DIR/../../.." && pwd)
CONFIG_DIR="$SCRIPT_DIR/config"

WORK_DIR="${WORK_DIR:-$HOME/.cache/buildbarn-macos-poc.noindex}"
SOCKET_DIR="/tmp/bb"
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
  --slots <N>              Runner/concurrency count (default: 4; use 1 for Phase 1 smoke)
  --work-dir <dir>         Spotlight-excluded state root ending in .noindex
  --enable-fallback        Enable read-only readFallback in bb_storage
  --fallback-ac            Also enable AC readFallback (off by default)
  --upstream <host:port>   Upstream Datadog Buildbarn frontend
EOF
}

if [[ $# -lt 1 ]]; then
  usage >&2
  exit 2
fi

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

if [[ "$WORK_DIR" != *.noindex ]]; then
  >&2 echo "Error: WORK_DIR must end with .noindex to exclude Spotlight indexing (got: $WORK_DIR)."
  exit 1
fi

BIN_DIR="$WORK_DIR/bin"
LOG_DIR="$WORK_DIR/logs"
RUN_DIR="$WORK_DIR/run"
AUTH_DIR="$WORK_DIR/auth"

ensure_dirs() {
  mkdir -p "$WORK_DIR" "$LOG_DIR" "$RUN_DIR" "$AUTH_DIR"
  chmod 700 "$AUTH_DIR"
  touch "$WORK_DIR/.metadata_never_index"
  mkdir -p "$SOCKET_DIR"
  chmod 700 "$SOCKET_DIR"
  mkdir -p \
    "$WORK_DIR/storage/cas/persistent_state" \
    "$WORK_DIR/storage/ac/persistent_state" \
    "$WORK_DIR/storage/iscc/persistent_state" \
    "$WORK_DIR/storage/fsac/persistent_state" \
    "$WORK_DIR/worker/cas/persistent_state"
}

unmount_stale_builds() {
  local mp
  while IFS= read -r mp; do
    [[ -n "$mp" ]] || continue
    echo "Unmounting stale mount: $mp"
    /sbin/umount -f "$mp" 2>/dev/null || /sbin/umount "$mp" 2>/dev/null || true
  done < <(mount | awk -v prefix="$WORK_DIR/worker/build-" 'index($3, prefix) == 1 { print $3 }')
}

is_pid_alive() {
  local pid="$1"
  [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null
}

stop_pidfile() {
  local pf="$1"
  [[ -f "$pf" ]] || return 0
  local pid name
  pid=$(cat "$pf" 2>/dev/null || true)
  name=$(basename "$pf" .pid)
  if is_pid_alive "$pid"; then
    kill -TERM "$pid" 2>/dev/null || true
    local i
    for ((i = 0; i < 40; i++)); do
      if ! is_pid_alive "$pid"; then
        break
      fi
      sleep 0.1
    done
    if is_pid_alive "$pid"; then
      echo "Force-killing $name (pid $pid)"
      kill -KILL "$pid" 2>/dev/null || true
    fi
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
      local pid
      pid=$(cat "$pidfile" 2>/dev/null || true)
      if ! is_pid_alive "$pid"; then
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
      local pid
      pid=$(cat "$pidfile" 2>/dev/null || true)
      if ! is_pid_alive "$pid"; then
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

refresh_auth_header() {
  local helper="$REPO_ROOT/bazel/tools/credential-helper"
  if [[ ! -x "$helper" ]]; then
    >&2 echo "Error: credential helper not executable at $helper"
    return 1
  fi
  local raw auth_val tmp
  raw=$(printf '{"uri":"https://%s"}' "$UPSTREAM_FRONTEND" | "$helper")
  auth_val=$(python3 - "$raw" <<'PY'
import json, sys
data = json.loads(sys.argv[1])
vals = data.get("headers", {}).get("Authorization", [])
if not vals:
    sys.exit(1)
print(vals[0], end="")
PY
  )
  if [[ -z "$auth_val" ]]; then
    >&2 echo "Error: credential helper returned no Authorization header"
    return 1
  fi
  tmp="$AUTH_DIR/authorization.tmp.$$"
  umask 077
  printf '%s' "$auth_val" >"$tmp"
  mv -f "$tmp" "$AUTH_DIR/authorization"
}

start_token_refresher() {
  refresh_auth_header
  (
    while true; do
      sleep 1800
      refresh_auth_header || true
    done
  ) >"$LOG_DIR/token-refresher.log" 2>&1 &
  echo $! >"$RUN_DIR/token-refresher.pid"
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

    TMPDIR="$runner_tmp" \
      BB_RUNNER_SLOT="$i" \
      BB_RUNNER_BUILD_DIR="$build_dir" \
      BB_RUNNER_SOCKET="$sock" \
      BB_RUNNER_METRICS_PORT="$metrics_port" \
      BB_RUNNER_UID="$uid_val" \
      BB_RUNNER_GID="$gid_val" \
      "$BIN_DIR/bb_runner" "$CONFIG_DIR/runner.jsonnet" \
      >"$LOG_DIR/bb_runner-$i.log" 2>&1 &
    echo $! >"$RUN_DIR/bb_runner-$i.pid"
  done

  for ((i = 0; i < n; i++)); do
    wait_socket "bb_runner-$i" "$SOCKET_DIR/runner-$i.sock" "$RUN_DIR/bb_runner-$i.pid" 15
    wait_http "bb_runner-$i" "http://127.0.0.1:$((9990 + i))/metrics" "$RUN_DIR/bb_runner-$i.pid" 15
  done

  BB_WORK_DIR="$WORK_DIR" \
    BB_MODE="$MODE" \
    BB_SLOTS="$SLOTS" \
    BB_SOCKET_DIR="$SOCKET_DIR" \
    "$BIN_DIR/bb_worker" "$CONFIG_DIR/worker.jsonnet" \
    >"$LOG_DIR/bb_worker.log" 2>&1 &
  echo $! >"$RUN_DIR/bb_worker.pid"
  wait_http "bb_worker" "http://127.0.0.1:9986/metrics" "$RUN_DIR/bb_worker.pid" 30

  if [[ "$MODE" == nfsv4.* ]]; then
    local deadline=$((SECONDS + 20))
    local mounted=0
    while (( SECONDS < deadline )); do
      mounted=$(mount | awk -v prefix="$WORK_DIR/worker/build-" 'index($3, prefix) == 1 { c++ } END { print c+0 }')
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

  # Wait until bb_scheduler reports expected worker threads registered.
  local deadline=$((SECONDS + 20))
  local expected_workers="$SLOTS"
  while (( SECONDS < deadline )); do
    local workers_json
    if workers_json=$(grpcurl -plaintext -d '{"filter":{"all":{"platform_queue_name":{"instance_name_prefix":"ci/datadog-agent","platform":{"properties":[{"name":"ISA","value":"arm64"},{"name":"OSFamily","value":"macos"}]}},"size_class":0}},"page_size":100}' 127.0.0.1:8984 buildbarn.buildqueuestate.BuildQueueState/ListWorkers 2>/dev/null); then
      local count
      count=$(python3 - "$workers_json" <<'PY'
import json, sys
data = json.loads(sys.argv[1] or "{}")
print(len(data.get("workers", [])))
PY
      )
      if [[ "$count" -ge "$expected_workers" ]]; then
        echo "Registered $count worker thread(s) on bb_scheduler (mode=$MODE, slots=$SLOTS)"
        return 0
      fi
    fi
    sleep 0.25
  done
  >&2 echo "Warning: bb_worker is up, but scheduler worker registration check timed out (expected $expected_workers)"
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
  rm -f "$SOCKET_DIR"/runner-*.sock "$SOCKET_DIR"/nfs-*.sock
}

cmd_stop() {
  stop_worker_and_scheduler
  stop_pidfile "$RUN_DIR/bb_frontend.pid"
  stop_pidfile "$RUN_DIR/bb_storage.pid"
  stop_pidfile "$RUN_DIR/token-refresher.pid"
  rm -f "$RUN_DIR/state.env"
  unmount_stale_builds
  rm -f "$SOCKET_DIR"/runner-*.sock "$SOCKET_DIR"/nfs-*.sock
  echo "Stopped macOS Buildbarn PoC stack."
}

cmd_start() {
  local bin
  for bin in bb_storage bb_scheduler bb_worker bb_runner; do
    if [[ ! -x "$BIN_DIR/$bin" ]]; then
      >&2 echo "Error: missing $BIN_DIR/$bin — run $SCRIPT_DIR/fetch-binaries.sh first."
      exit 1
    fi
  done

  cmd_stop >/dev/null 2>&1 || true
  ensure_dirs
  unmount_stale_builds

  # Trap cleanup if startup fails mid-way.
  STARTED_OK=0
  cleanup_on_error() {
    if [[ "${STARTED_OK:-0}" -eq 0 ]]; then
      >&2 echo "Startup failed; cleaning up partial stack..."
      cmd_stop >/dev/null 2>&1 || true
    fi
  }
  trap cleanup_on_error EXIT INT TERM

  if [[ "$ENABLE_FALLBACK" == "1" ]]; then
    start_token_refresher
  fi

  BB_WORK_DIR="$WORK_DIR" \
    BB_ENABLE_FALLBACK="$ENABLE_FALLBACK" \
    BB_FALLBACK_AC="$FALLBACK_AC" \
    BB_UPSTREAM_FRONTEND="$UPSTREAM_FRONTEND" \
    "$BIN_DIR/bb_storage" "$CONFIG_DIR/storage.jsonnet" \
    >"$LOG_DIR/bb_storage.log" 2>&1 &
  echo $! >"$RUN_DIR/bb_storage.pid"
  wait_http "bb_storage" "http://127.0.0.1:9981/metrics" "$RUN_DIR/bb_storage.pid" 30

  "$BIN_DIR/bb_scheduler" "$CONFIG_DIR/scheduler.jsonnet" \
    >"$LOG_DIR/bb_scheduler.log" 2>&1 &
  echo $! >"$RUN_DIR/bb_scheduler.pid"
  wait_http "bb_scheduler" "http://127.0.0.1:9982/metrics" "$RUN_DIR/bb_scheduler.pid" 30

  "$BIN_DIR/bb_storage" "$CONFIG_DIR/frontend.jsonnet" \
    >"$LOG_DIR/bb_frontend.log" 2>&1 &
  echo $! >"$RUN_DIR/bb_frontend.pid"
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

cmd_reset_worker() {
  if [[ ! -f "$RUN_DIR/bb_storage.pid" ]] || ! is_pid_alive "$(cat "$RUN_DIR/bb_storage.pid")"; then
    echo "bb_storage not running; performing full start..."
    cmd_start
    return
  fi

  stop_worker_and_scheduler
  rm -rf "$WORK_DIR/worker/cas" "$WORK_DIR"/worker/cache-* "$WORK_DIR/worker/filepool" "$WORK_DIR"/worker/build-* "$WORK_DIR"/worker/tmp-*
  mkdir -p "$WORK_DIR/worker/cas/persistent_state"

  "$BIN_DIR/bb_scheduler" "$CONFIG_DIR/scheduler.jsonnet" \
    >"$LOG_DIR/bb_scheduler.log" 2>&1 &
  echo $! >"$RUN_DIR/bb_scheduler.pid"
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
  echo "=== Processes ==="
  local pf pid name
  for pf in "$RUN_DIR"/*.pid; do
    [[ -f "$pf" ]] || continue
    pid=$(cat "$pf" 2>/dev/null || true)
    name=$(basename "$pf" .pid)
    if is_pid_alive "$pid"; then
      echo "  UP   $name (pid=$pid)"
    else
      echo "  DEAD $name (stale pid=$pid)"
    fi
  done
  echo "=== Mounts under $WORK_DIR/worker/build-* ==="
  mount | awk -v prefix="$WORK_DIR/worker/build-" 'index($3, prefix) == 1 { print "  " $0 }' || true
  echo "=== Sockets in $SOCKET_DIR ==="
  ls -la "$SOCKET_DIR" 2>/dev/null || true
}

cmd_preflight_fallback() {
  ensure_dirs
  echo "1. Checking credential helper ($REPO_ROOT/bazel/tools/credential-helper)..."
  refresh_auth_header
  local auth_header
  auth_header=$(cat "$AUTH_DIR/authorization")
  echo "   OK: obtained Authorization header via credential-helper"

  echo "2. Checking REv2 GetCapabilities on $UPSTREAM_FRONTEND (instance=ci/datadog-agent)..."
  grpcurl -H "authorization: $auth_header" \
    -d '{"instance_name":"ci/datadog-agent"}' \
    "$UPSTREAM_FRONTEND" \
    build.bazel.remote.execution.v2.Capabilities/GetCapabilities

  echo "3. Checking authenticated FindMissingBlobs (read-only probe of empty blob SHA-256)..."
  grpcurl -H "authorization: $auth_header" \
    -d '{"instance_name":"ci/datadog-agent","blob_digests":[{"hash":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855","size_bytes":"0"}]}' \
    "$UPSTREAM_FRONTEND" \
    build.bazel.remote.execution.v2.ContentAddressableStorage/FindMissingBlobs

  echo "Preflight passed: $UPSTREAM_FRONTEND is reachable and authenticated (read-only)."
}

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
