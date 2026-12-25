#!/bin/bash
# Runs Live Debugger probes on a dd-trace-go program, without system-probe:
# the tracer in testprog starts the probe runtime and hands it to the fake
# agent (tracerprobes), which serves probes through Remote Config in phases,
# runs them as the agent would (agentprobes), and checks the snapshots and
# probe statuses that reach its intake.
#   ./run-tracer.sh
# PHASES overrides the phases (see cmd/fakeagent -phases); LOAD=cgo builds
# testprog with cgo (the runtime still starts with the Go loader).
set -euo pipefail
cd "$(dirname "$0")"
phases=${PHASES:-"2s=;4s=main.probed,main.handle,!main.noSuchFunction;4s=main.probed,main.lineTarget@lines.go:18,main.lineTarget@lines.go:20;3s="}
total=0
IFS=';' read -ra ps <<<"$phases"
for p in "${ps[@]}"; do
  d=${p%%=*}
  total=$((total + ${d%s}))
done
make -s -C runtime
mkdir -p bin
cgo=0
[ "${LOAD:-go}" = cgo ] && cgo=1
CGO_ENABLED=$cgo go build -tags tracer -ldflags=-checklinkname=0 -o bin/testprog-tracer ./cmd/testprog
go build -tags bpf,test -o bin/fakeagent ./cmd/fakeagent
port=${PORT:-18126}
snaps=$(mktemp)
done=$(mktemp -u)
aout=$(mktemp)
tout=$(mktemp)
sock=$(mktemp -u /tmp/dynpoc.XXXXXX.sock)
./bin/fakeagent -addr 127.0.0.1:$port -probes-socket "$sock" -phases "$phases" \
  -out "$snaps" -done "$done" >"$aout" 2>&1 &
apid=$!
sleep 0.5
set +e
DYNPOC_START_TRACER=1 \
  DD_TRACE_AGENT_URL=http://127.0.0.1:$port \
  DD_DYNAMIC_INSTRUMENTATION_ENABLED=true \
  DD_REMOTE_CONFIGURATION_ENABLED=true \
  DD_REMOTE_CONFIG_POLL_INTERVAL_SECONDS=0.2 \
  DD_SERVICE=testprog DD_ENV=poc DD_VERSION=1 DD_TRACE_STARTUP_LOGS=false \
  DD_LIVE_PROBES_RUNTIME=$PWD/runtime/libdynpoc.so DD_LIVE_PROBES_SOCKET="$sock" \
  ./bin/testprog-tracer -until "$done" -duration $((total + 60))s ${TARGET_FLAGS:-} >"$tout" 2>&1
tstatus=$?
wait $apid
astatus=$?
set -e
echo "--- target (exit $tstatus)"
awk '!/^worker / && n++ < 40' "$tout"
echo "--- fake agent (exit $astatus)"
cat "$aout"
echo "--- $(wc -l <"$snaps") snapshots; the first:"
head -1 "$snaps" | cut -c1-500
echo
rm -f "$snaps" "$aout" "$tout" "$done" "$sock"
[ $tstatus -eq 0 ] && [ $astatus -eq 0 ]
