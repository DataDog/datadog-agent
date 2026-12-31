#!/bin/bash
# Runs the chaos agent (cmd/chaos) against testprog's chaos workload: random
# probes on random library functions and lines, installed and removed in
# rounds, while the target checks its own results:
#   ./run-chaos.sh [agent seconds] [target seconds]
# CHAOS_FLAGS and TARGET_FLAGS are passed to the agent and the target; LOAD
# and LIB are as in run-dn.sh. STORM=1 adds the target's -storm,
# STOPCONT=1 freezes the target at random moments, and STALL=1 the agent.
# STW=<duration> adds the target's -stw-storm: Go's world stops all the
# time, held stopped for up to that long.
# CONTEND=1 pins the target and the agents to one or two CPUs, shared with
# twice as many busy loops, and lowers the target's priority.
# When the agent fails because probes did not fire, the target's scheduler
# state (gostate.py, with gdb) goes to SCHED_DUMP if set, else to the output,
# with a SCHED VERDICT line in the output either way.
set -euo pipefail
cd "$(dirname "$0")"
asecs=${1:-60}
# The target runs until the agents are done (the file done appears), or
# for tsecs at the latest: the crashing agents (CRASHES) run first, and the
# last round can end well after the agent's deadline.
tsecs=${2:-$((2 * asecs + 120 + 10 * ${CRASHES:-0}))}
make -s -C runtime
mkdir -p bin
cgo=0
[ "${LOAD:-go}" = cgo ] && cgo=1
# -checklinkname=0: -stw-storm calls the runtime's stop-the-world directly.
CGO_ENABLED=$cgo go build -ldflags=-checklinkname=0 -o bin/testprog ./cmd/testprog
go build -tags bpf -o bin/chaos ./cmd/chaos
pin=()
tnice=()
spinners=()
if [ "${CONTEND:-0}" = 1 ]; then
  # Contended runs on one host (the two soaks of a box, or a soak and a
  # repro) must not share CPUs: one run's busy loops would outlast another's
  # agents, and its target, still starved, would look hung. Each run takes
  # a slot of two CPUs (0-1, 2-3, ...) under a lock, which the processes it
  # starts inherit, and waits while every slot is taken.
  slot=-1
  while [ $slot -lt 0 ]; do
    for ((s = 0; s + 1 < $(nproc); s += 2)); do
      exec 9>"/tmp/dynpoc-contend-$s.lock"
      if flock -n 9; then
        slot=$s
        break
      fi
    done
    [ $slot -lt 0 ] && sleep 1
  done
  ncont=$((1 + RANDOM % 2))
  cpus=$([ $ncont = 1 ] && echo $slot || echo $slot-$((slot + 1)))
  pin=(taskset -c "$cpus")
  tnice=(nice -n 10)
  for _ in $(seq 1 $((2 * ncont))); do
    "${pin[@]}" sh -c 'while :; do :; done' &
    spinners+=($!)
  done
  echo "contention: CPUs $cpus, ${#spinners[@]} busy loops"
  # The target gets little CPU: rounds wait longer for the hot probes, and
  # need not see every one of them fire. With about 5% of a CPU, a round
  # can end before the target has run some hot function at all, or before
  # it has computed its reference results and started the workers, and a
  # whole run can end with none of the probed code run (-starved). The run
  # still checks the target's results, that it exits, that a tenth of the
  # probes fire once the workers run, and that probes that ran made events.
  CHAOS_FLAGS="-fire-wait 30s -min-fired 0.1 -starved ${CHAOS_FLAGS:-} -want-all-fire=false"
  trap 'kill "${spinners[@]}" 2>/dev/null || true' EXIT
fi
out=$(mktemp)
alog=$(mktemp)
done=$(mktemp -u)
lib=$PWD/runtime/${LIB:-libdynpoc.so}
sock=$(mktemp -u /tmp/dynpoc.XXXXXX.sock)
# GOTRACEBACK=crash: the goroutine dump of a hung target (below) includes the
# stacks of the goroutines that are running.
(ulimit -c 0; exec env GOTRACEBACK=crash "${pin[@]}" "${tnice[@]}" ./bin/testprog -duration ${tsecs}s -until "$done" -load "$lib" -load-after 1s \
  -agent-socket "$sock" -chaos 8 $([ "${STORM:-0}" = 1 ] && echo -storm) \
  ${STW:+-stw-storm $STW} ${TARGET_FLAGS:-}) >"$out" 2>&1 &
tpid=$!
sleep 1
# STOPCONT=1 freezes the whole target (every thread, the runtime's
# included) for up to 200ms at random moments.
if [ "${STOPCONT:-0}" = 1 ]; then
  (while kill -0 $tpid 2>/dev/null; do
    sleep 0.$((RANDOM % 9 + 1))
    kill -STOP $tpid 2>/dev/null || break
    sleep 0.$(printf %03d $((RANDOM % 200)))
    kill -CONT $tpid 2>/dev/null
  done) &
  scpid=$!
fi
set +e
# CRASHES=n first runs n agents that SIGKILL themselves at a random moment
# of their first 3 seconds; each next agent checks that the runtime removed
# the dead agent's patches.
for i in $(seq 1 ${CRASHES:-0}); do
  "${pin[@]}" ./bin/chaos -listen "$sock" -duration 10s -crash-max 3s -lease 300ms \
    -seed $((RANDOM + 1)) ${CHAOS_FLAGS:-} 2>&1 | grep -E "seed|crashing|FAIL"
  s=${PIPESTATUS[0]}
  if [ $s -ne 137 ]; then
    echo "crashing agent $i exited $s"
    kill $tpid 2>/dev/null
    exit 1
  fi
done
# STALL=1 freezes the agent for up to 1s every 1 to 3 seconds, past its
# 300ms lease most of the time: the runtime removes its probes, and the
# agent must notice when it resumes.
stall=()
[ "${STALL:-0}" = 1 ] && stall=(-lease 300ms -want-lease-lost)
# The test runtime counts the probe runs during a GC cycle, which the hot
# workload's probes must see.
want=()
[ "${LIB:-}" = libdynpoc-test.so ] && [[ "${CHAOS_FLAGS:-}" == *main.hot* ]] &&
  want=(-want-gc-runs)
# Under STORM, a SIGURG that lands in a probe run or a stub must come: Go's
# preemption sends them, as does the storm. With async preemption off and
# CONTEND, only the storm's are left, sent by a goroutine of the target that
# gets as little CPU as the rest of it, and a run can see none.
if [ "${STORM:-0}" = 1 ] && ! { [ "${CONTEND:-0}" = 1 ] &&
  [[ "${GODEBUG:-}" == *asyncpreemptoff=1* ]]; }; then
  want+=(-want-sig-in-probe)
fi
"${pin[@]}" ./bin/chaos -listen "$sock" -duration ${asecs}s \
  "${stall[@]}" "${want[@]}" \
  ${CHAOS_FLAGS:-} >"$alog" 2>&1 &
apid=$!
# The agent's output, as it comes; this tail exits once the agent has and
# it has printed the rest.
tail -n +1 -f --pid=$apid "$alog" &
tailpid=$!
if [ "${STALL:-0}" = 1 ]; then
  (while kill -0 $apid 2>/dev/null; do
    sleep $((RANDOM % 3 + 1))
    kill -STOP $apid 2>/dev/null || break
    sleep 0.$(printf %03d $((RANDOM % 1000)))
    kill -CONT $apid 2>/dev/null
  done) &
  stpid=$!
fi
wait $apid
astatus=$?
wait $tailpid
[ -n "${stpid:-}" ] && kill $stpid 2>/dev/null
[ -n "${scpid:-}" ] && kill $scpid 2>/dev/null
kill -CONT $tpid 2>/dev/null
# Probes that did not fire: in a target with a stuck scheduler (a thread
# waiting for an extra M in a signal handler, a P held by an M that cannot
# run it), or in one that is only slow. Its scheduler state tells them
# apart; it is read before the target is told to exit, twice, 2s apart, and
# the verdict keeps what both readings found.
gostate() {
  local cmd=(gdb -q -p $tpid -batch -x gostate.py "$@") g
  # The target allows any process of its user to trace it
  # (PR_SET_PTRACER_ANY); sudo is for hosts that refuse anyway.
  g=$(timeout 120 "${cmd[@]}" 2>&1)
  if ! grep -q "^m[0-9]* procid" <<<"$g"; then
    g=$(timeout 120 sudo -n "${cmd[@]}" 2>&1 || echo "$g")
  fi
  echo "$g"
}
if [ $astatus -ne 0 ] && grep -qE "did not fire|attached probes fired" "$alog" &&
  kill -0 $tpid 2>/dev/null; then
  sdump=${SCHED_DUMP:-$(mktemp)}
  verdict="SCHED VERDICT: unknown (no gdb)"
  {
    echo "scheduler state of target $tpid at $(date +%T):"
    for t in /proc/$tpid/task/*; do
      echo "  T ${t##*/} $(grep -E '^(State|SigBlk|SigPnd)' $t/status 2>/dev/null |
        tr '\n' ' ')wchan $(cat $t/wchan 2>/dev/null)"
    done
    if command -v gdb >/dev/null; then
      gostate -ex "thread apply all bt 12" | tee "$sdump.1"
      sleep 2
      echo "second reading at $(date +%T):"
      gostate | tee "$sdump.2"
    fi
  } >"$sdump" 2>&1
  if [ -f "$sdump.2" ]; then
    if grep -q "^m[0-9]* procid" "$sdump.2"; then
      both=$(comm -12 <(grep "^SCHED STUCK" "$sdump.1" | sort) \
        <(grep "^SCHED STUCK" "$sdump.2" | sort))
      list() { grep "^SCHED STUCK $1: " <<<"$both" | cut -d' ' -f4- | paste -sd';' - | sed 's/;/; /g'; }
      verdict="SCHED VERDICT: badsignal/needm/lockextra: $(list needm | grep . || echo none);"
      verdict+=" Ps held by Ms that cannot run them: $(list p | grep . || echo none)"
    else
      verdict="SCHED VERDICT: unknown (gdb could not read the target)"
    fi
    rm -f "$sdump.1" "$sdump.2"
  fi
  if [ -n "${SCHED_DUMP:-}" ]; then
    echo "$verdict (full state in $SCHED_DUMP)"
  else
    sed 's/^/  G /' "$sdump"
    echo "$verdict"
    rm -f "$sdump"
  fi
fi
# The contention ends with the agents, so that a target still up below hung
# rather than waits for CPU.
[ ${#spinners[@]} -gt 0 ] && kill "${spinners[@]}" 2>/dev/null
touch "$done"
# The target stops within a second of done appearing; one that is still up
# after 60s hung: its threads' states and its goroutines go to the log. A
# target starved by CONTEND can still be computing its reference results,
# about 20,000 calls from C into Go, which took it up to a minute after
# the contention ended: it gets 180s.
hangsecs=$([ ${#spinners[@]} -gt 0 ] && echo 180 || echo 60)
for _ in $(seq 1 $((hangsecs * 10))); do
  kill -0 $tpid 2>/dev/null || break
  sleep 0.1
done
hung=0
if kill -0 $tpid 2>/dev/null; then
  hung=1
  echo "TARGET HUNG: still running ${hangsecs}s after the agents finished"
  for t in /proc/$tpid/task/*; do
    echo "  $(cut -d' ' -f1-3 $t/stat 2>/dev/null) wchan $(cat $t/wchan 2>/dev/null)" \
      "syscall $(cut -d' ' -f1 $t/syscall 2>/dev/null)" \
      "sigblk $(awk '$1 == "SigBlk:" { print $2 }' $t/status 2>/dev/null)"
  done
  # The scheduler state and every thread's stack, C frames included, as
  # above for probes that did not fire: a thread that blocks every signal,
  # as Go's needm does while it waits for an extra M (lockextra), prints
  # nothing on the SIGQUIT below.
  if command -v gdb >/dev/null; then
    echo "--- the target's scheduler state and threads (gdb)"
    gostate -ex "thread apply all bt 16" || true
  fi
  kill -QUIT $tpid 2>/dev/null
  sleep 5
  kill -KILL $tpid 2>/dev/null
fi
wait $tpid
tstatus=$?
set -e
echo "--- agent (exit $astatus)"
echo "--- target (exit $tstatus)"
# A hung target's goroutine dump is printed (its end), and so is the crash
# report of a target that died (its start, which names the signal and the
# thread). Otherwise, one process that reads all of its input: with
# pipefail, a head that exits early would fail the script with the writer's
# SIGPIPE.
if [ $hung = 1 ]; then
  tail -n 2000 "$out"
elif [ $tstatus -ne 0 ]; then
  awk '!/^worker / && n++ < 3000' "$out"
else
  awk '!/^worker / && n++ < 40' "$out"
fi
# golang/go#70529: a SIGPROF in cgocallbackg, between exitsyscall and the
# clearing of m.isExtraInC, records {pc, runtime._ExternalCode} with a Go
# runtime PC. If an earlier sample put that PC first in a longer inline
# expansion, StopCPUProfile panics: "stack too short to match cached
# location". testprog's C threads (case cgo) make such callbacks. A target
# that passed its checks and died of exactly that is reported, and passes.
known_go70529() {
  grep -q '^target OK$' "$out" || return 1
  local m pcs syms
  m=$(grep -m1 -oE '^panic: stack too short to match cached location; stk = \[0x[0-9a-f]+ 0x[0-9a-f]+\], l\.pcs = \[0x[0-9a-f]+( 0x[0-9a-f]+)+\]' "$out") ||
    return 1
  pcs=($(grep -oE '0x[0-9a-f]+' <<<"$m"))
  [ "${pcs[0]}" = "${pcs[2]}" ] || return 1
  syms=$(printf '%s\n' "${pcs[0]}" "${pcs[1]}" | go tool addr2line ./bin/testprog |
    sed -n '1p;3p')
  [ "$(sed -n 2p <<<"$syms")" = runtime._ExternalCode ] &&
    [[ "$(sed -n 1p <<<"$syms")" == runtime.* ]]
}
if [ $tstatus -ne 0 ] && [ $hung = 0 ] && known_go70529; then
  echo "KNOWN golang/go#70529: the target passed, then StopCPUProfile panicked"
  tstatus=0
fi
rm -f "$out" "$alog" "$sock" "$done"
[ $astatus -eq 0 ] && [ $tstatus -eq 0 ]
