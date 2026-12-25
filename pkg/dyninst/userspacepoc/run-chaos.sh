#!/bin/bash
# Runs the chaos agent (cmd/chaos) against testprog's chaos workload: random
# probes on random library functions and lines, installed and removed in
# rounds, while the target checks its own results:
#   ./run-chaos.sh [agent seconds] [target seconds]
# CHAOS_FLAGS and TARGET_FLAGS are passed to the agent and the target; LOAD
# and LIB are as in run-dn.sh. STORM=1 adds the target's -storm, and
# STOPCONT=1 freezes the target at random moments.
set -euo pipefail
cd "$(dirname "$0")"
asecs=${1:-60}
# The target outlives the agent: the crashing agents (CRASHES) run first,
# and the last round can end after the agent's deadline.
tsecs=${2:-$((asecs + 30 + 10 * ${CRASHES:-0}))}
make -s -C runtime
mkdir -p bin
cgo=0
[ "${LOAD:-go}" = cgo ] && cgo=1
CGO_ENABLED=$cgo go build -o bin/testprog ./cmd/testprog
go build -tags bpf -o bin/chaos ./cmd/chaos
out=$(mktemp)
lib=$PWD/runtime/${LIB:-libdynpoc.so}
sock=$(mktemp -u /tmp/dynpoc.XXXXXX.sock)
./bin/testprog -duration ${tsecs}s -load "$lib" -load-after 1s \
  -agent-socket "$sock" -chaos 8 $([ "${STORM:-0}" = 1 ] && echo -storm) ${TARGET_FLAGS:-} >"$out" 2>&1 &
tpid=$!
sleep 1
# STOPCONT=1 freezes the whole target (every thread, the runtime's
# included) for up to 200ms at random moments.
if [ "${STOPCONT:-0}" = 1 ]; then
  (while kill -0 $tpid 2>/dev/null; do
    sleep 0.$((RANDOM % 9 + 1))
    kill -STOP $tpid 2>/dev/null || break
    sleep 0.$(printf %03d $((RANDOM % 200)))
    kill -CONT $tpid 2>/dev/null
  done) &
  scpid=$!
fi
set +e
# CRASHES=n first runs n agents that SIGKILL themselves at a random moment
# of their first 3 seconds; each next agent checks that the runtime removed
# the dead agent's patches.
for i in $(seq 1 ${CRASHES:-0}); do
  ./bin/chaos -listen "$sock" -duration 10s -crash-max 3s -lease 300ms \
    -seed $((RANDOM + 1)) ${CHAOS_FLAGS:-} 2>&1 | grep -E "seed|crashing|FAIL"
  s=${PIPESTATUS[0]}
  if [ $s -ne 137 ]; then
    echo "crashing agent $i exited $s"
    kill $tpid 2>/dev/null
    exit 1
  fi
done
./bin/chaos -listen "$sock" -duration ${asecs}s \
  $([ "${STORM:-0}" = 1 ] && echo -want-sig-in-probe) ${CHAOS_FLAGS:-}
astatus=$?
[ -n "${scpid:-}" ] && kill $scpid 2>/dev/null
kill -CONT $tpid 2>/dev/null
wait $tpid
tstatus=$?
set -e
echo "--- target (exit $tstatus)"
# One process that reads all of its input: with pipefail, a head that exits
# early would fail the script with the writer's SIGPIPE.
awk '!/^worker / && n++ < 40' "$out"
rm -f "$out" "$sock"
[ $astatus -eq 0 ] && [ $tstatus -eq 0 ]
