#!/bin/bash
# Builds the runtime, target and agent, then runs one experiment:
#   ./run.sh <steady|toggle> [agent seconds] [target seconds]
set -euo pipefail
cd "$(dirname "$0")"
mode=${1:-steady}
asecs=${2:-10}
tsecs=${3:-$((asecs + 3))}
export GOWORK=off GOFLAGS=-mod=mod
make -s -C runtime
mkdir -p bin
go build -o bin/target ./cmd/target
go build -o bin/agent ./cmd/agent
out=$(mktemp)
LD_PRELOAD=$PWD/runtime/libdynpoc.so ./bin/target -duration ${tsecs}s ${TARGET_FLAGS:-} >"$out" 2>&1 &
tpid=$!
sleep 1
set +e
./bin/agent -pid $tpid -mode "$mode" -duration ${asecs}s ${AGENT_FLAGS:-}
astatus=$?
wait $tpid
tstatus=$?
set -e
echo "--- target (exit $tstatus)"
grep -v '^worker ' "$out" | head -40
rm -f "$out" /dev/shm/dynpoc.$tpid
[ $astatus -eq 0 ] && [ $tstatus -eq 0 ]
