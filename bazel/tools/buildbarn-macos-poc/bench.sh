#!/usr/bin/env bash
set -euo pipefail

# Repeatable 4-mode VFS-vs-native benchmark harness for macOS Buildbarn RBE.
# Uses an isolated --output_base inside WORK_DIR.noindex (never invokes `bazel clean`)
# and neutralizes tools/bazel auto-injected disk/remote caches.
# Compatible with stock macOS /bin/bash (3.2).

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(CDPATH='' cd -- "$SCRIPT_DIR/../../.." && pwd)
STACK_SH="$SCRIPT_DIR/stack.sh"
ANALYZER="$SCRIPT_DIR/analyze_bench.py"

WORK_DIR="${WORK_DIR:-$HOME/.cache/buildbarn-macos-poc.noindex}"
OUT_DIR=""
RUNS=5
SLOTS=4
MODES_CSV="native-1dir,native-4dir,nfsv4.0-4dir,nfsv4.1-4dir"
SCENARIOS_CSV="light,compile,warm"
# light: runfiles-heavy Python test action; compile/warm: pure-Go macOS compile-and-link binary target.
LIGHT_TARGET="//bazel/tests:does_python_work"
COMPILE_TARGET="//pkg/util/log:log_test"
BENCH_NO_SANDBOX=0
ENABLE_FALLBACK=0
UPSTREAM_FRONTEND="${UPSTREAM_FRONTEND:-buildbarn-frontend-datadog-agent.us1.ddbuild.io:443}"

usage() {
  cat <<'EOF'
Usage: bench.sh [options]

Options:
  --runs <N>               Measured runs per mode per scenario (default: 5)
  --slots <N>              Worker concurrency / runner slots in 1..4 (default: 4)
  --modes <csv>            Comma-separated modes (default: native-1dir,native-4dir,nfsv4.0-4dir,nfsv4.1-4dir)
  --scenarios <csv>        Comma-separated scenarios: light,compile,warm (default: light,compile,warm)
  --light-target <label>   Target for light/runfiles scenario (default: //bazel/tests:does_python_work)
  --compile-target <label> Pure-Go macOS compile-and-link target for compile/warm (default: //pkg/util/log:log_test)
  --work-dir <dir>         Spotlight-excluded state root (.noindex)
  --out-dir <dir>          Directory for logs, profiles, and reports
  --no-sandbox             Disable Seatbelt confinement on nfsv4.* modes (native-* is always unsandboxed)
  --enable-fallback        Enable bb_storage read-only readFallback to Datadog Buildbarn (*.ddbuild.io)
  --upstream <host:port>   Upstream Datadog Buildbarn frontend (*.ddbuild.io)
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --runs) RUNS="$2"; shift 2 ;;
    --slots) SLOTS="$2"; shift 2 ;;
    --modes) MODES_CSV="$2"; shift 2 ;;
    --scenarios) SCENARIOS_CSV="$2"; shift 2 ;;
    --light-target) LIGHT_TARGET="$2"; shift 2 ;;
    --compile-target) COMPILE_TARGET="$2"; shift 2 ;;
    --work-dir) WORK_DIR="$2"; shift 2 ;;
    --out-dir) OUT_DIR="$2"; shift 2 ;;
    --no-sandbox) BENCH_NO_SANDBOX=1; shift ;;
    --enable-fallback) ENABLE_FALLBACK=1; shift ;;
    --upstream) UPSTREAM_FRONTEND="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) >&2 echo "Unknown option: $1"; usage >&2; exit 2 ;;
  esac
done

if ! [[ "$SLOTS" =~ ^[1-4]$ ]]; then
  >&2 echo "Error: --slots must be an integer between 1 and 4 (got: '$SLOTS')."
  exit 2
fi

if [[ "$WORK_DIR" != *.noindex ]]; then
  >&2 echo "Error: WORK_DIR must end with .noindex (got: $WORK_DIR)."
  exit 1
fi
mkdir -p "$WORK_DIR"
WORK_DIR=$(CDPATH='' cd -- "$WORK_DIR" && pwd -P)
if [[ "$WORK_DIR" != *.noindex ]]; then
  >&2 echo "Error: canonicalized WORK_DIR must end with .noindex (got: $WORK_DIR)."
  exit 1
fi

if [[ -z "$OUT_DIR" ]]; then
  OUT_DIR="$WORK_DIR/bench-$(date +%Y%m%dT%H%M%S)"
fi
mkdir -p "$OUT_DIR"
OUT_DIR=$(CDPATH='' cd -- "$OUT_DIR" && pwd -P)

OUTPUT_BASE="$WORK_DIR/bazel-output-base"
if [[ -L "$OUTPUT_BASE" ]]; then
  >&2 echo "Error: refusing to use symlinked output base: $OUTPUT_BASE"
  exit 1
fi
IFS=',' read -r -a MODES <<< "$MODES_CSV"
IFS=',' read -r -a SCENARIOS <<< "$SCENARIOS_CSV"

SAMPLER_PID=""
CLEANUP_DONE=0
cleanup() {
  if [[ "${CLEANUP_DONE:-0}" -eq 1 ]]; then
    return 0
  fi
  CLEANUP_DONE=1
  if [[ -n "$SAMPLER_PID" ]]; then
    kill "$SAMPLER_PID" 2>/dev/null || true
    wait "$SAMPLER_PID" 2>/dev/null || true
  fi
  DD_BAZEL_REMOTE_CACHE=off bazel --output_base="$OUTPUT_BASE" --max_idle_secs=5 shutdown >/dev/null 2>&1 || true
  env -u SANDBOX "$STACK_SH" stop --work-dir "$WORK_DIR" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

start_cpu_rss_sampler() {
  local csv_out="$1"
  echo "ts,process,cpu_pct,rss_kib" >"$csv_out"
  (
    while true; do
      local ts
      ts=$(date +%s)
      ps -axo pcpu=,rss=,comm= | awk -v ts="$ts" '
        {
          pcpu = $1
          rss_val = $2
          cmd = $0
          sub(/^[[:space:]]*[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]+/, "", cmd)
          sub(/[[:space:]]+$/, "", cmd)
          sub(".*/", "", cmd)
          if (cmd == "kernel_task" || cmd == "bb_worker" || cmd == "bb_runner" || cmd == "bb_storage") {
            cpu[cmd] += pcpu
            rss[cmd] += rss_val
          }
        }
        END {
          for (k in cpu) {
            printf "%s,%s,%.2f,%.0f\n", ts, k, cpu[k], rss[k]
          }
        }
      ' >>"$csv_out" 2>/dev/null || true
      # macOS ps hides PID 0 (kernel_task); sample it via top so NFS client kernel CPU is recorded.
      top -l 2 -s 0 -stats pid,cpu,command -pid 0 2>/dev/null | awk -v ts="$ts" '
        $1 == "0" && $3 == "kernel_task" { val = $2 }
        END { if (val != "") printf "%s,kernel_task,%.2f,0\n", ts, val + 0 }
      ' >>"$csv_out" 2>/dev/null || true
      sleep 0.5
    done
  ) &
  SAMPLER_PID=$!
}

stop_cpu_rss_sampler() {
  if [[ -n "$SAMPLER_PID" ]]; then
    kill "$SAMPLER_PID" 2>/dev/null || true
    wait "$SAMPLER_PID" 2>/dev/null || true
    SAMPLER_PID=""
  fi
}

run_bazel_isolated() {
  local scenario="$1" target="$2" exec_log="$3" profile="$4"
  local verb="build"
  local -a extra_flags=()
  if [[ "$scenario" == "light" ]] && [[ "$target" == "//bazel/tests:does_python_work" || "$target" == *_test ]]; then
    verb="test"
  elif [[ "$scenario" != "light" ]]; then
    extra_flags=(--@rules_go//go/config:pure)
  fi
  (
    cd "$REPO_ROOT"
    DD_BAZEL_REMOTE_CACHE=off bazel       --output_base="$OUTPUT_BASE"       --max_idle_secs=5       "$verb"       --announce_rc       --disk_cache=       --remote_grpc_service_config=       --noremote_cache_compression       --remote_cache=grpc://127.0.0.1:8980       --remote_executor=grpc://127.0.0.1:8980       --remote_instance_name=ci/datadog-agent       --jobs="$SLOTS"       --spawn_strategy=remote       --noremote_local_fallback       --noremote_accept_cached       --remote_download_outputs=minimal       --extra_execution_platforms=//bazel/tools/buildbarn-macos-poc:macos_arm64_rbe       --execution_log_compact_file="$exec_log"       --profile="$profile"       ${extra_flags[@]+"${extra_flags[@]}"}       "$target"
  )
}

safe_rm_under_output_base() {
  local target
  for target in "$@"; do
    [[ -e "$target" || -L "$target" ]] || continue
    python3 - "$WORK_DIR" "$OUTPUT_BASE" "$target" <<'PY'
import os, sys

work_dir = os.path.realpath(sys.argv[1])
output_base = sys.argv[2]
target = sys.argv[3]

if os.path.islink(output_base):
    sys.stderr.write(f"Error: refusing to reset symlinked output base: {output_base}\n")
    sys.exit(1)

canonical_output_base = os.path.realpath(output_base)
if not canonical_output_base.startswith(work_dir + os.sep):
    sys.stderr.write(
        f"Error: output base escapes WORK_DIR ({work_dir}): {output_base} -> {canonical_output_base}\n"
    )
    sys.exit(1)

rel = os.path.relpath(target, output_base)
if rel in (".", "..") or rel.startswith(".." + os.sep) or os.path.isabs(rel):
    sys.stderr.write(f"Error: target is not inside OUTPUT_BASE ({output_base}): {target}\n")
    sys.exit(1)

# Reject any symlinked intermediate directory or symlinked leaf between OUTPUT_BASE and target.
cur = output_base
for part in rel.split(os.sep):
    cur = os.path.join(cur, part)
    if os.path.islink(cur):
        sys.stderr.write(f"Error: refusing to traverse or remove symlink component: {cur}\n")
        sys.exit(1)

resolved = os.path.realpath(target)
if not resolved.startswith(canonical_output_base + os.sep):
    sys.stderr.write(
        f"Error: target resolves outside OUTPUT_BASE ({canonical_output_base}): {target} -> {resolved}\n"
    )
    sys.exit(1)
PY
    rm -rf "$target"
  done
}

# Clear only the isolated output base's local action cache & outputs after shutting down its server
# (keeps external/ repos warm and obeys the repo's ban on `bazel clean`).
reset_isolated_action_cache() {
  if [[ -L "$OUTPUT_BASE" ]]; then
    >&2 echo "Error: refusing to reset symlinked output base: $OUTPUT_BASE"
    return 1
  fi
  (
    cd "$REPO_ROOT"
    DD_BAZEL_REMOTE_CACHE=off bazel --output_base="$OUTPUT_BASE" --max_idle_secs=5 shutdown >/dev/null
  )
  local -a targets=("$OUTPUT_BASE/action_cache")
  local d
  for d in "$OUTPUT_BASE/execroot"/*/bazel-out; do
    [[ -e "$d" || -L "$d" ]] || continue
    targets+=("$d")
  done
  safe_rm_under_output_base "${targets[@]}"
}

# Always unset inherited SANDBOX so stack.sh cleanly applies per-mode defaults
# (SANDBOX=1 on nfsv4.*, SANDBOX=0 on native-*) or explicit --no-sandbox.
invoke_stack() {
  env -u SANDBOX "$STACK_SH" "$@"
}

read_effective_sandbox() {
  local state_file="$WORK_DIR/run/state.env"
  local val="" key raw
  if [[ ! -f "$state_file" ]]; then
    >&2 echo "Error: missing $state_file after stack start/reset."
    return 1
  fi
  while IFS='=' read -r key raw; do
    if [[ "$key" == "SANDBOX" ]]; then
      val="$raw"
    fi
  done <"$state_file"
  if [[ "$val" != "0" && "$val" != "1" ]]; then
    >&2 echo "Error: unexpected SANDBOX='$val' in $state_file."
    return 1
  fi
  printf '%s' "$val"
}

STACK_EXTRA_ARGS=()
if [[ "$BENCH_NO_SANDBOX" -eq 1 ]]; then
  STACK_EXTRA_ARGS+=(--no-sandbox)
fi
if [[ "$ENABLE_FALLBACK" -eq 1 ]]; then
  STACK_EXTRA_ARGS+=(--enable-fallback --upstream "$UPSTREAM_FRONTEND")
fi

echo "Starting Buildbarn stack (initial mode=${MODES[0]}, slots=$SLOTS, no_sandbox=$BENCH_NO_SANDBOX, fallback=$ENABLE_FALLBACK)..."
invoke_stack start --mode "${MODES[0]}" --slots "$SLOTS" --work-dir "$WORK_DIR" ${STACK_EXTRA_ARGS[@]+"${STACK_EXTRA_ARGS[@]}"}

echo "Pre-warming isolated output base and local bb_storage..."
for scenario in "${SCENARIOS[@]}"; do
  case "$scenario" in
    light) tgt="$LIGHT_TARGET" ;;
    compile|warm) tgt="$COMPILE_TARGET" ;;
    *) >&2 echo "Unknown scenario: $scenario"; exit 2 ;;
  esac
  run_bazel_isolated "$scenario" "$tgt" "$OUT_DIR/warmup-$scenario.binpb.zst" "$OUT_DIR/warmup-$scenario.profile.gz" >/dev/null
done

num_modes=${#MODES[@]}
for ((run = 1; run <= RUNS; run++)); do
  for ((m = 0; m < num_modes; m++)); do
    idx=$(( (m + run - 1) % num_modes ))
    mode="${MODES[$idx]}"

    for scenario in "${SCENARIOS[@]}"; do
      case "$scenario" in
        light)
          tgt="$LIGHT_TARGET"
          invoke_stack reset-worker --mode "$mode" --slots "$SLOTS" --work-dir "$WORK_DIR" ${STACK_EXTRA_ARGS[@]+"${STACK_EXTRA_ARGS[@]}"}
          reset_isolated_action_cache
          ;;
        compile)
          tgt="$COMPILE_TARGET"
          invoke_stack reset-worker --mode "$mode" --slots "$SLOTS" --work-dir "$WORK_DIR" ${STACK_EXTRA_ARGS[@]+"${STACK_EXTRA_ARGS[@]}"}
          reset_isolated_action_cache
          ;;
        warm)
          tgt="$COMPILE_TARGET"
          # Always run an identical preconditioning pass on the active mode regardless of scenario order.
          invoke_stack reset-worker --mode "$mode" --slots "$SLOTS" --work-dir "$WORK_DIR" ${STACK_EXTRA_ARGS[@]+"${STACK_EXTRA_ARGS[@]}"}
          reset_isolated_action_cache
          run_bazel_isolated "$scenario" "$tgt" "$OUT_DIR/prewarm-$mode-$scenario-r$run.binpb.zst" "$OUT_DIR/prewarm-$mode-$scenario-r$run.profile.gz" >/dev/null
          reset_isolated_action_cache
          ;;
      esac

      effective_sandbox=$(read_effective_sandbox)
      stem="$scenario-$mode-r$run"
      exec_log="$OUT_DIR/$stem.binpb.zst"
      profile="$OUT_DIR/$stem.profile.gz"
      cpu_csv="$OUT_DIR/$stem.cpu.csv"
      prom_before="$OUT_DIR/$stem.storage.before.prom"
      prom_after="$OUT_DIR/$stem.storage.after.prom"

      curl -fsS http://127.0.0.1:9981/metrics >"$prom_before"
      start_cpu_rss_sampler "$cpu_csv"

      echo "=== Run $run/$RUNS | mode=$mode | scenario=$scenario | target=$tgt ==="
      t0=$(python3 -c 'import time; print(time.monotonic_ns())')
      run_bazel_isolated "$scenario" "$tgt" "$exec_log" "$profile" >"$OUT_DIR/$stem.bazel.log" 2>&1
      t1=$(python3 -c 'import time; print(time.monotonic_ns())')

      stop_cpu_rss_sampler
      curl -fsS http://127.0.0.1:9981/metrics >"$prom_after"

      wall_ms=$(python3 -c "print(round(($t1 - $t0) / 1e6, 2))")
      echo "    wall_ms=$wall_ms"

      python3 - "$OUT_DIR/run-$stem.json" "$scenario" "$mode" "$run" "$wall_ms"         "$effective_sandbox" "$(basename "$exec_log")" "$(basename "$profile")" "$(basename "$cpu_csv")"         "$(basename "$prom_before")" "$(basename "$prom_after")" <<'PY'
import json, sys
out, scenario, mode, run, wall_ms, effective_sandbox, exec_log, profile, cpu_csv, pb, pa = sys.argv[1:12]
payload = {
    "scenario": scenario,
    "mode": mode,
    "run": int(run),
    "sandbox": effective_sandbox == "1",
    "wall_ms": float(wall_ms),
    "exec_log": exec_log,
    "profile": profile,
    "cpu_rss_csv": cpu_csv,
    "storage_metrics_before": pb,
    "storage_metrics_after": pa,
}
with open(out, "w", encoding="utf-8") as fh:
    json.dump(payload, fh, indent=2)
    fh.write("\n")
PY
    done
  done
done

ANALYZER_ARGS=(
  "$OUT_DIR"
  --markdown-out "$OUT_DIR/report.md"
  --json-out "$OUT_DIR/report.json"
)
if [[ "$ENABLE_FALLBACK" -eq 1 ]]; then
  ANALYZER_ARGS+=(--check-zero-upstream-writes)
fi

python3 "$ANALYZER" ${ANALYZER_ARGS[@]+"${ANALYZER_ARGS[@]}"}
cat "$OUT_DIR/report.md"
echo "Full benchmark artifacts saved in $OUT_DIR"
