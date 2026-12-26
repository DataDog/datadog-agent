#!/bin/bash
# Agent crash: an agent installs probes and is killed (SIGKILL) while they
# are installed. The target's control goroutine sees the connection end and
# the runtime removes the probes itself; the target hands its runtime to the
# next agent that listens, and a second agent works normally:
#   ./run-crash.sh
# AGENT_FLAGS passes extra flags to both agents (for example -funcs).
# The inspection step reads /proc/<pid>/mem, which needs ptrace access to
# the target (sudo, unless kernel.yama.ptrace_scope is 0).
set -euo pipefail
cd "$(dirname "$0")"
make -s -C runtime
mkdir -p bin
CGO_ENABLED=0 go build -ldflags=-checklinkname=0 -o bin/testprog ./cmd/testprog
if [ -z "${NO_BUILD_DNAGENT:-}" ]; then
  go build -tags bpf -o bin/dnagent ./cmd/dnagent
fi
out=$(mktemp)
sock=$(mktemp -u /tmp/dynpoc.XXXXXX.sock)
./bin/testprog -duration 20s -load "$PWD/runtime/libdynpoc.so" -load-after 0s \
  -agent-socket "$sock" >"$out" 2>&1 &
tpid=$!
sleep 1
set +e
echo "--- agent 1: crashes 2s after attaching (lease 500ms)"
./bin/dnagent -listen "$sock" -duration 30s -lease 500ms -crash-after 2s -show 0 ${AGENT_FLAGS:-} 2>&1 |
  grep -E "attached|crashing"
s1=${PIPESTATUS[0]}
echo "agent 1 exit $s1"
sleep 1
echo "--- inspection"
sudo ./bin/dnagent -listen "$sock" -inspect
s2=$?
echo "--- agent 2"
./bin/dnagent -listen "$sock" -duration 4s -show 0 ${AGENT_FLAGS:-} 2>&1 | grep -E "removed|^hits|^aborted|OK"
s3=${PIPESTATUS[0]}
wait $tpid
st=$?
set -e
echo "--- target (exit $st)"
awk '/target OK|fatal|panic/ && n++ < 5' "$out"
awk '/dynpoc:/ && n++ < 5' "$out"
rm -f "$out"; sudo rm -f "$sock"
# Agent 1 must have died of SIGKILL (137).
[ $s1 -eq 137 ] && [ $s2 -eq 0 ] && [ $s3 -eq 0 ] && [ $st -eq 0 ]
