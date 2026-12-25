#!/bin/bash
# Measures the cost of a probe hit, with the event program running in the
# runtime and in eBPF from uprobes:
#   BPF_OBJ=<dyninst_event.o> ./run-bench.sh [goroutines] [work] [modes]
# benchprog runs for 15s; an agent attaches about 2s in and stays 11s.
# Each mode reports the median calls/s from 4s to 11s, and the time per call
# of one goroutine: the difference from "base" is the cost of a hit.
# "work" spaces the calls out with a loop, so that every hit can take a
# snapshot without filling the ring. The modes:
#   base     no runtime, no probe
#   rt       the runtime loaded (with the Go loader), no probe
#   rt-1k    the runtime, a probe at 1000 snapshots/s (most hits throttled)
#   ebpf-1k  a uprobe, 1000 snapshots/s
#   rt-all   the runtime, a snapshot on every hit
#   ebpf-all a uprobe, a snapshot on every hit
# The eBPF modes need sudo and BPF_OBJ, built from //pkg/dyninst/ebpf.
set -euo pipefail
cd "$(dirname "$0")"
g=${1:-1}
work=${2:-0}
modes=${3:-base rt rt-1k ebpf-1k rt-all ebpf-all}
make -s -C runtime
mkdir -p bin
CGO_ENABLED=0 go build -o bin/benchprog ./cmd/benchprog
if [ -z "${NO_BUILD_DNAGENT:-}" ]; then
  go build -tags bpf -o bin/dnagent ./cmd/dnagent
fi
lib=$PWD/runtime/libdynpoc.so
# The loader opens only objects that root owns and others cannot write.
bpfdir=/tmp/dynpoc-bench-bpf
if [ -n "${BPF_OBJ:-}" ]; then
  sudo install -D -o root -g root -m 0644 "$BPF_OBJ" $bpfdir/co-re/dyninst_event.o
fi
median() {
  awk '$1 == "rate" && $2 >= 4 && $2 <= 11 { print $3 }' "$1" | sort -n |
    awk -v g="$g" '{ a[NR] = $1 } END { m = a[int((NR + 1) / 2)];
      printf "%.0f calls/s, %.2f ns per call", m, 1e9 * g / m }'
}
# FUNCS overrides the probe (for example a line probe, main.probed@main.go:34)
# and AGENT_FLAGS adds dnagent flags.
agentflags="-funcs ${FUNCS:-main.probed} -duration 11s -show 0 -decode 1000 ${AGENT_FLAGS:-}"
fail=0
sock=$(mktemp -u /tmp/dynpoc.XXXXXX.sock)
for mode in $modes; do
  load=() agent=()
  case $mode in
  base) ;;
  rt) load=(-load "$lib") ;;
  rt-1k) load=(-load "$lib" -agent-socket "$sock") agent=(./bin/dnagent -listen "$sock" -rate 1000) ;;
  ebpf-1k) agent=(sudo ./bin/dnagent -ebpf -bpf-dir $bpfdir -rate 1000) ;;
  rt-all) load=(-load "$lib" -agent-socket "$sock") agent=(./bin/dnagent -listen "$sock" -rate 1e9) ;;
  ebpf-all) agent=(sudo ./bin/dnagent -ebpf -bpf-dir $bpfdir -rate 1e9) ;;
  *) echo "unknown mode $mode"; exit 2 ;;
  esac
  out=/tmp/bench.$mode.target.log
  aout=/tmp/bench.$mode.agent.log
  : >"$aout"
  ./bin/benchprog "${load[@]}" -g "$g" -work "$work" -duration 15s >"$out" 2>&1 &
  tpid=$!
  sleep 1
  # The eBPF agent attaches uprobes to the target by pid.
  [[ $mode == ebpf-* ]] && agent+=(-pid $tpid)
  if [ ${#agent[@]} -gt 0 ] && ! "${agent[@]}" $agentflags >"$aout" 2>&1; then
    echo "$mode: agent failed"
    tail -15 "$aout"
    fail=1
  fi
  wait $tpid || { echo "$mode: target failed"; tail -15 "$out"; fail=1; }
  rm -f "$sock"
  echo "$mode: $(median "$out")"
  grep -E "^hits|^ebpf:|^aborted" "$aout" || true
done
exit $fail
