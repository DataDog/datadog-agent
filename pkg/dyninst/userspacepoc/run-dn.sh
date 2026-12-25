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
# The target is a static binary built without cgo; LOAD=cgo builds it with
# cgo instead. Either way it starts the runtime with the Go loader, as a
# tracer would.
cgo=0
[ "${LOAD:-go}" = cgo ] && cgo=1
CGO_ENABLED=$cgo go build -ldflags=-checklinkname=0 -o bin/testprog ./cmd/testprog
# NO_BUILD_DNAGENT=1 uses an existing bin/dnagent (for example one
# cross-compiled elsewhere: it needs the whole agent module).
if [ -z "${NO_BUILD_DNAGENT:-}" ]; then
  go build -tags bpf -o bin/dnagent ./cmd/dnagent
fi
out=$(mktemp)
# LIB=libdynpoc-test.so runs the build with the test hooks (dnagent
# -inject, DYNPOC_NO_STW, DYNPOC_CLOBBER).
lib=$PWD/runtime/${LIB:-libdynpoc.so}
sock=$(mktemp -u /tmp/dynpoc.XXXXXX.sock)
./bin/testprog -duration ${tsecs}s -load "$lib" -agent-socket "$sock" ${TARGET_FLAGS:-} >"$out" 2>&1 &
tpid=$!
sleep 1
set +e
./bin/dnagent -listen "$sock" -duration ${asecs}s ${AGENT_FLAGS:-}
astatus=$?
wait $tpid
tstatus=$?
set -e
echo "--- target (exit $tstatus)"
awk '!/^worker / && n++ < 40' "$out"
rm -f "$out" "$sock"
[ $astatus -eq 0 ] && [ $tstatus -eq 0 ]
