#!/bin/bash
# Runs Live Debugger probes inside dd-trace-go, without system-probe: the
# fake agent serves probes through Remote Config in phases, the tracer in
# testprog applies them in process (tracerprobes), and the fake agent checks
# the snapshots and probe statuses it gets back.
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
CGO_ENABLED=$cgo go build -tags bpf,dyninst_native,tracer -o bin/testprog-tracer ./cmd/testprog
go build -tags bpf,test -o bin/fakeagent ./cmd/fakeagent
port=${PORT:-18126}
snaps=$(mktemp)
done=$(mktemp -u)
aout=$(mktemp)
tout=$(mktemp)
./bin/fakeagent -addr 127.0.0.1:$port -phases "$phases" -out "$snaps" -done "$done" >"$aout" 2>&1 &
apid=$!
sleep 0.5
set +e
DYNPOC_START_TRACER=1 \
  DD_TRACE_AGENT_URL=http://127.0.0.1:$port \
  DD_DYNAMIC_INSTRUMENTATION_ENABLED=true \
  DD_REMOTE_CONFIGURATION_ENABLED=true \
  DD_REMOTE_CONFIG_POLL_INTERVAL_SECONDS=0.2 \
  DD_SERVICE=testprog DD_ENV=poc DD_VERSION=1 DD_TRACE_STARTUP_LOGS=false \
  DD_LIVE_PROBES_RUNTIME=$PWD/runtime/libdynpoc.so \
  ./bin/testprog-tracer -until "$done" -duration $((total + 60))s ${TARGET_FLAGS:-} >"$tout" 2>&1
tstatus=$?
wait $apid
astatus=$?
set -e
echo "--- target (exit $tstatus)"
grep -v '^worker ' "$tout" | head -40
echo "--- fake agent (exit $astatus)"
cat "$aout"
echo "--- $(wc -l <"$snaps") snapshots; the first:"
head -1 "$snaps" | cut -c1-500
echo
rm -f "$snaps" "$aout" "$tout" "$done"
[ $tstatus -eq 0 ] && [ $astatus -eq 0 ]
