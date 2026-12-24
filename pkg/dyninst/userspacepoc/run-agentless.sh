#!/bin/bash
# Agentless mode: testprog starts the runtime and drives it itself, with no
# agent process:
#   ./run-agentless.sh [probe seconds]
# LOAD=dlopen (the default) starts the runtime with dlopen from a cgo build,
# LOAD=go with the pure-Go loader from a static build, LOAD=preload with
# LD_PRELOAD. PROBES overrides the probes (the syntax of dnagent -funcs).
set -euo pipefail
cd "$(dirname "$0")"
secs=${1:-5}
probes=${PROBES:-main.probed,main.handle}
make -s -C runtime
mkdir -p bin
load=${LOAD:-dlopen}
# dyninst_native leaves dyninst's kernel loader, and with it the agent's eBPF
# and telemetry packages, out of the target.
if [ "$load" = go ]; then
  CGO_ENABLED=0 go build -tags bpf,dyninst_native -o bin/testprog-agentless ./cmd/testprog
else
  go build -tags bpf,dyninst_native -o bin/testprog-agentless ./cmd/testprog
fi
lib=$PWD/runtime/libdynpoc.so
out=$(mktemp)
snaps=$(mktemp)
flags="-duration $((secs + 5))s -agentless $probes -agentless-duration ${secs}s -agentless-out $snaps ${TARGET_FLAGS:-}"
set +e
if [ "$load" = preload ]; then
  LD_PRELOAD=$lib ./bin/testprog-agentless $flags >"$out" 2>&1
else
  ./bin/testprog-agentless -load "$lib" $flags >"$out" 2>&1
fi
status=$?
set -e
grep -v '^worker ' "$out" | grep -v '^20..../' | head -40
echo "--- $(wc -l <"$snaps") snapshots written; the first:"
head -1 "$snaps" | cut -c1-600
echo
rm -f "$out" "$snaps"
exit $status
