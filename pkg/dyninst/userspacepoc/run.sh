#!/bin/bash
# Builds the runtime, target and agent, then runs one experiment:
#   ./run.sh <steady|toggle> [agent seconds] [target seconds]
set -euo pipefail
cd "$(dirname "$0")"
mode=${1:-steady}
asecs=${2:-10}
tsecs=${3:-$((asecs + 3))}
make -s -C runtime
mkdir -p bin
go build -o bin/testprog ./cmd/testprog
go build -o bin/agent ./cmd/agent
out=$(mktemp)
lib=$PWD/runtime/libdynpoc.so
# LOAD=dlopen starts the runtime from the running program, as a tracer would;
# the default is LD_PRELOAD.
if [ "${LOAD:-preload}" = dlopen ]; then
  ./bin/testprog -duration ${tsecs}s -dlopen "$lib" ${TARGET_FLAGS:-} >"$out" 2>&1 &
else
  LD_PRELOAD=$lib ./bin/testprog -duration ${tsecs}s ${TARGET_FLAGS:-} >"$out" 2>&1 &
fi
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
