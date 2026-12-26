#!/bin/bash
# Fault isolation: runs run-dn.sh with each kind of injected misbehavior in
# the probe runs, and checks that the target survives and the agent sees the
# aborts:
#   ./run-faults.sh [agent seconds]
# Each case runs with a fault limit high enough that the probes stay
# enabled (the runs keep misbehaving), except "disable", which uses the
# default limit of 1: the runtime disables each probe at its first aborted
# run and the agent unpatches it.
set -uo pipefail
cd "$(dirname "$0")"
secs=${1:-5}
# The injections need the runtime built with the test hooks.
export LIB=libdynpoc-test.so
fail=0
run() {
  name=$1
  shift
  echo "=== $name"
  if TARGET_FLAGS="${TARGET_FLAGS:-}" AGENT_FLAGS="$*" ./run-dn.sh "$secs" >"/tmp/faults.$name.log" 2>&1; then
    awk '/^hits|^aborted|disabled by the runtime/ && n++ < 4' "/tmp/faults.$name.log"
    echo "=== $name passed"
  else
    tail -25 "/tmp/faults.$name.log"
    echo "=== $name FAILED"
    fail=1
  fi
}
many="-fault-limit 1000000000"
run segv -inject segv -inject-every 1000 $many
run lock -inject lock -inject-every 1000 $many
run ring -inject ring -inject-every 1000 $many
run ring-committed -inject ring-committed -inject-every 1000 $many
run trap -inject trap -inject-every 1000 $many
run stack -inject stack -inject-every 5000 $many
run hang -inject hang -inject-every 20000 -run-budget 5ms $many
run disable -inject segv -inject-every 1000
# Reads of a bad address return an error to the program, as in BPF, without
# aborting the run.
TARGET_FLAGS=-bad-pointers run badread -expect-copy-faults
exit $fail
