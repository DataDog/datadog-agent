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
# LOAD=go builds the target without cgo, as a static binary.
if [ "${LOAD:-preload}" = go ]; then
  CGO_ENABLED=0 go build -o bin/testprog ./cmd/testprog
else
  go build -o bin/testprog ./cmd/testprog
fi
# NO_BUILD_DNAGENT=1 uses an existing bin/dnagent (for example one
# cross-compiled elsewhere: it needs the whole agent module).
if [ -z "${NO_BUILD_DNAGENT:-}" ]; then
  go build -tags bpf -o bin/dnagent ./cmd/dnagent
fi
out=$(mktemp)
lib=$PWD/runtime/libdynpoc.so
# LOAD=dlopen and LOAD=go start the runtime from the running program, as a
# tracer would (with dlopen, or with the pure-Go loader in a static
# binary); the default is LD_PRELOAD.
if [ "${LOAD:-preload}" != preload ]; then
  ./bin/testprog -duration ${tsecs}s -load "$lib" ${TARGET_FLAGS:-} >"$out" 2>&1 &
else
  LD_PRELOAD=$lib ./bin/testprog -duration ${tsecs}s ${TARGET_FLAGS:-} >"$out" 2>&1 &
fi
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
