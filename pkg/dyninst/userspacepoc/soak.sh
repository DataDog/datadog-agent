#!/bin/bash
# Runs stress tests in a loop until a deadline, each with a random
# configuration, and keeps the log of every failure:
#   ./soak.sh <hours> [dir]
# Most runs are chaos runs (run-chaos.sh) mixing the target's storm, freezes
# of the target or the agent, agents that kill themselves, CPU contention,
# cgo and static loading, and the agent's probe counts, rates and round
# lengths; the others are the toggle, fault and agent-crash suites. dir
# (default /tmp/soak-<time>) gets summary.txt, with one line per run, and
# fail-<n>.log for each failure.
set -uo pipefail
cd "$(dirname "$0")"
hours=${1:?hours}
dir=${2:-/tmp/soak-$(date +%Y%m%d-%H%M%S)}
mkdir -p "$dir"
end=$(($(date +%s) + hours * 3600))
pick() { local a=("$@"); echo "${a[RANDOM % ${#a[@]}]}"; }
n=0
fails=0
while [ "$(date +%s)" -lt $end ]; do
  n=$((n + 1))
  kind=$(pick chaos chaos chaos chaos chaos chaos toggle faults crash)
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
    flags+=$(pick "" "" " -pkgs main.hot -want-all-fire")
    desc="chaos storm=$storm stopcont=$stopcont stall=$stall contend=$contend crashes=$crashes load=$load lib=$lib $secs""s $flags"
    cmd=(env STORM=$storm STOPCONT=$stopcont STALL=$stall CONTEND=$contend
      CRASHES=$crashes LOAD=$load LIB=$lib
      "CHAOS_FLAGS=$flags" ./run-chaos.sh "$secs")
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
  log=$dir/run.log
  start=$(date +%s)
  "${cmd[@]}" >"$log" 2>&1
  status=$?
  secs_taken=$(($(date +%s) - start))
  seed=$(grep -oE 'seed -?[0-9]+' "$log" | tail -1)
  if [ $status -eq 0 ]; then
    result=ok
  else
    fails=$((fails + 1))
    result="FAIL $status (fail-$n.log)"
    cp "$log" "$dir/fail-$n.log"
  fi
  echo "$(date +%H:%M:%S) #$n ${secs_taken}s $result: $desc ${seed:-}" |
    tee -a "$dir/summary.txt"
  # A setup problem, such as a build failure, fails every run: stop early.
  if [ $n -ge 3 ] && [ $fails -eq $n ]; then
    echo "SOAK ABORTED: the first $n runs failed" | tee -a "$dir/summary.txt"
    exit 1
  fi
done
echo "SOAK DONE: $n runs, $fails failed" | tee -a "$dir/summary.txt"
