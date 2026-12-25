#!/bin/bash
# Runs stress tests in a loop until a deadline, each with a random
# configuration, and keeps the log of every failure:
#   ./soak.sh <hours> [dir]
# Most runs are chaos runs (run-chaos.sh) mixing the target's storm, freezes
# of the target or the agent, agents that kill themselves, CPU contention,
# cgo and static loading, and the agent's probe counts, rates and round
# lengths. Flood runs keep the target's workers in the hot functions and
# long rounds of unthrottled probes on them, for billions of probe runs
# over a soak. The others are the toggle, fault and agent-crash suites.
# Chaos, flood and real runs stop the world for patches with Go's own stop
# (DYNPOC_GOSTW=1, see goload) in half the runs, and with signals in the
# others.
# KINDS overrides the mix, as a space-separated list of kinds to pick from;
# "real" runs run-real.sh against one of REAL_PROGS (default etcd), and only
# KINDS selects it. dir (default /tmp/soak-<time>) gets summary.txt, with one
# line per run and the probe programs it ran, and fail-<n>.log for each
# failure, with fail-<n>.sched.txt, the target's scheduler state, when its
# probes did not fire (see run-chaos.sh).
set -uo pipefail
cd "$(dirname "$0")"
hours=${1:?hours}
dir=${2:-/tmp/soak-$(date +%Y%m%d-%H%M%S)}
mkdir -p "$dir"
end=$(($(date +%s) + hours * 3600))
pick() { local a=("$@"); echo "${a[RANDOM % ${#a[@]}]}"; }
n=0
fails=0
quick_fails=0
total_runs=0
while [ "$(date +%s)" -lt $end ]; do
  n=$((n + 1))
  # shellcheck disable=SC2086
  kind=$(pick ${KINDS:-chaos chaos chaos chaos chaos flood flood flood toggle faults crash})
  case $kind in
  chaos)
    storm=$(pick 0 1 1)
    stopcont=$(pick 0 0 1)
    stall=$(pick 0 0 1)
    contend=$(pick 0 0 1)
    crashes=$(pick 0 0 0 1 3)
    load=$(pick go go cgo)
    lib=$(pick libdynpoc.so libdynpoc-test.so)
    secs=$(pick 60 120 180)
    flags="-max-probes $(pick 8 24 64) -line-frac $(pick 0.2 0.5 0.9)"
    flags+=" -max-round $(pick 200ms 800ms 3s) -rate $(pick 50 200 2000)"
    # The sigjmp hot functions run only in their case, which chaos runs
    # leave out.
    flags+=$(pick "" "" " -pkgs main.hot,-main.hotSigjmp -want-all-fire")
    godebug=$(pick "" "" asyncpreemptoff=1)
    stw=$(pick "" "" 200us 2ms)
    gostw=$(pick 0 1)
    desc="chaos storm=$storm stopcont=$stopcont stall=$stall contend=$contend crashes=$crashes load=$load lib=$lib stw=${stw:-0} gostw=$gostw $secs""s $flags ${godebug}"
    cmd=(env GODEBUG=$godebug STW=$stw DYNPOC_GOSTW=$gostw "SCHED_DUMP=$dir/run.sched.txt"
      STORM=$storm STOPCONT=$stopcont STALL=$stall CONTEND=$contend
      CRASHES=$crashes LOAD=$load LIB=$lib
      "CHAOS_FLAGS=$flags" ./run-chaos.sh "$secs")
    ;;
  flood)
    storm=$(pick 0 1)
    contend=$(pick 0 0 1)
    stall=$(pick 0 0 1)
    lib=$(pick libdynpoc.so libdynpoc-test.so)
    load=$(pick go cgo)
    cases=hot
    [ "$load" = cgo ] && cases=$(pick hot hot,cgo hot,sigjmp hot,cgo,sigjmp)
    secs=$(pick 300 600)
    # The cgo hot functions run only in their cases.
    pkgs=main.hot
    [[ ,$cases, == *,cgo,* ]] || pkgs+=,-main.hotCgo
    [[ ,$cases, == *,sigjmp,* ]] || pkgs+=,-main.hotSigjmp
    flags="-pkgs $pkgs -want-all-fire -max-probes $(pick 8 24 64)"
    flags+=" -max-round $(pick 5s 20s 60s) -rate 1000000000"
    flags+=" -spin-frac $(pick 0 0 0.1) -dup-frac $(pick 0 0.2 0.5)"
    flags+=" -sweep-frac $(pick 0 0.3 1)"
    godebug=$(pick "" "" asyncpreemptoff=1)
    stw=$(pick "" "" 200us 2ms)
    gostw=$(pick 0 1)
    desc="flood storm=$storm stall=$stall contend=$contend lib=$lib load=$load cases=$cases stw=${stw:-0} gostw=$gostw $secs""s $flags ${godebug}"
    cmd=(env GODEBUG=$godebug STW=$stw DYNPOC_GOSTW=$gostw "SCHED_DUMP=$dir/run.sched.txt"
      STORM=$storm STALL=$stall CONTEND=$contend LIB=$lib LOAD=$load
      "TARGET_FLAGS=-chaos-cases $cases -chaos 16" "CHAOS_FLAGS=$flags"
      ./run-chaos.sh "$secs")
    ;;
  real)
    # shellcheck disable=SC2086
    prog=$(pick ${REAL_PROGS:-etcd})
    storm=$(pick 0 1 1)
    stopcont=$(pick 0 0 1)
    stall=$(pick 0 0 1)
    crashes=$(pick 0 0 1 3)
    lib=$(pick libdynpoc.so libdynpoc-test.so)
    secs=$(pick 180 300 600)
    flags="-max-probes $(pick 24 64) -line-frac $(pick 0.5 0.9)"
    flags+=" -max-round $(pick 800ms 3s 10s) -dup-frac $(pick 0.2 0.5)"
    flags+=" -sweep-frac $(pick 0 0 0.3)"
    godebug=$(pick "" "" asyncpreemptoff=1)
    stw=$(pick "" "" 200us 2ms)
    gostw=$(pick 0 1)
    desc="real $prog storm=$storm stopcont=$stopcont stall=$stall crashes=$crashes lib=$lib stw=${stw:-0} gostw=$gostw $secs""s $flags ${godebug}"
    cmd=(env GODEBUG=$godebug STW=$stw DYNPOC_GOSTW=$gostw "SCHED_DUMP=$dir/run.sched.txt"
      STORM=$storm STOPCONT=$stopcont STALL=$stall CRASHES=$crashes
      LIB=$lib "CHAOS_FLAGS=$flags" ./run-real.sh "$prog" "$secs")
    ;;
  toggle)
    desc="toggle 1ms tight"
    cmd=(env "AGENT_FLAGS=-show 0 -toggle-interval=1ms" "TARGET_FLAGS=-tight 6"
      ./run-dn.sh 30)
    ;;
  faults)
    desc="faults"
    cmd=(./run-faults.sh 5)
    ;;
  crash)
    desc="agent crash"
    cmd=(./run-crash.sh)
    ;;
  esac
  # A full disk fails every run within a second: stop instead.
  free_kb=$(df -Pk / | awk 'NR == 2 {print $4}')
  if [ "$free_kb" -lt $((2 * 1024 * 1024)) ]; then
    echo "SOAK ABORTED: less than 2 GiB free on /" | tee -a "$dir/summary.txt"
    exit 1
  fi
  log=$dir/run.log
  rm -f "$dir/run.sched.txt"
  start=$(date +%s)
  # No run takes 40 minutes, even contended; one that does is stuck (on a
  # full disk, a TiDB setup hung for an hour). timeout exits with 124.
  timeout -k 60 2400 "${cmd[@]}" >"$log" 2>&1
  status=$?
  secs_taken=$(($(date +%s) - start))
  seed=$(grep -oE 'seed -?[0-9]+' "$log" | tail -1)
  runs=$(grep -oE 'program runs [0-9]+' "$log" | awk '{s += $3} END {print s + 0}')
  total_runs=$((total_runs + runs))
  if [ $status -eq 0 ]; then
    result=ok
    quick_fails=0
  else
    if [ $secs_taken -lt 10 ]; then
      quick_fails=$((quick_fails + 1))
    else
      quick_fails=0
    fi
    fails=$((fails + 1))
    result="FAIL $status (fail-$n.log)"
    cp "$log" "$dir/fail-$n.log"
    # The target's scheduler state, which run-chaos.sh takes when probes
    # did not fire.
    [ -f "$dir/run.sched.txt" ] && mv "$dir/run.sched.txt" "$dir/fail-$n.sched.txt"
  fi
  echo "$(date +%H:%M:%S) #$n ${secs_taken}s $result: runs $runs (total $total_runs): $desc ${seed:-}" |
    tee -a "$dir/summary.txt"
  # A setup problem, such as a build failure, fails every run: stop early.
  if [ $n -ge 3 ] && [ $fails -eq $n ]; then
    echo "SOAK ABORTED: the first $n runs failed" | tee -a "$dir/summary.txt"
    exit 1
  fi
  # So does a broken setup that appears mid-soak.
  if [ $quick_fails -ge 5 ]; then
    echo "SOAK ABORTED: 5 runs in a row failed within 10s" | tee -a "$dir/summary.txt"
    exit 1
  fi
done
echo "SOAK DONE: $n runs, $fails failed, $total_runs probe programs run" | tee -a "$dir/summary.txt"
