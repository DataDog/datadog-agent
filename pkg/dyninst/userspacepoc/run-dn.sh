#!/bin/bash
# Runs Live Debugger probes through dyninst's pipeline with the event program
# running natively in the target:
#   ./run-dn.sh [agent seconds] [target seconds]
set -euo pipefail
cd "$(dirname "$0")"
asecs=${1:-5}
tsecs=${2:-$((asecs + 5))}
make -s -C runtime
mkdir -p bin
go build -o bin/testprog ./cmd/testprog
go build -tags bpf -o bin/dnagent ./cmd/dnagent
out=$(mktemp)
LD_PRELOAD=$PWD/runtime/libdynpoc.so ./bin/testprog -duration ${tsecs}s ${TARGET_FLAGS:-} >"$out" 2>&1 &
tpid=$!
sleep 1
set +e
./bin/dnagent -pid $tpid -duration ${asecs}s ${AGENT_FLAGS:-}
astatus=$?
wait $tpid
tstatus=$?
set -e
echo "--- target (exit $tstatus)"
grep -v '^worker ' "$out" | head -40
rm -f "$out" /dev/shm/dynpoc.$tpid
[ $astatus -eq 0 ] && [ $tstatus -eq 0 ]
