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
# (the default, see goload) in half the runs, and with signals
# (DYNPOC_GOSTW=0) in the others. The other suites use the default.
# A run's knobs are not drawn independently: of SOAK_CANDIDATES (default 50)
# random draws, a run takes the one whose pairs of knob values have run the
# least so far, relative to how often each pair is meant to run, so rare
# combinations come up early instead of after hours. SOAK_HISTORY (default
# ~/.dynpoc-soak-history) keeps the knobs of every run, across soaks on the
# machine.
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
history=${SOAK_HISTORY:-$HOME/.dynpoc-soak-history}
candidates=${SOAK_CANDIDATES:-50}
touch "$history"
# knob <name> <values...> sets the variable <name> to one of the values,
# each listed value equally likely (a value listed twice is meant to run
# twice as often), or to forced_<name> when that is set. It records the
# choice in $line as <name>=<value>:<times listed>/<values listed>.
knob() {
  local name=$1 f=forced_$1 v x c=0
  shift
  if [ -n "${!f+x}" ]; then
    v=${!f}
  else
    local a=("$@")
    v=${a[RANDOM % $#]}
  fi
  for x; do [ "$x" = "$v" ] && c=$((c + 1)); done
  printf -v "$name" '%s' "$v"
  line+=" $name=$v:$c/$#"
}
# draw <kind> sets the knobs, desc and cmd of a run of that kind: of
# $candidates random draws, the one whose pairs of knob values have the
# fewest runs in $history, each pair's count divided by the share of runs
# it is meant to get. Kinds without knobs draw once.
draw() {
  local kind=$1 i best tok name
  local cands=()
  for ((i = 0; i < candidates; i++)); do
    line=""
    "draw_$kind"
    [ -z "$line" ] && return
    cands+=("$line")
  done
  best=$(printf '%s\n' "${cands[@]}" | awk -v kind="$kind" '
    function key(a, b) { return a < b ? a SUBSEP b : b SUBSEP a }
    !cands {
      if ($1 != kind) next
      for (i = 2; i <= NF; i++)
        for (j = i + 1; j <= NF; j++) count[key($i, $j)]++
      next
    }
    {
      for (i = 1; i <= NF; i++) {
        split($i, t, ":"); v[i] = t[1]
        split(t[2], r, "/"); share[i] = r[1] / r[2]
      }
      s = 0; pairs = 0
      for (i = 1; i <= NF; i++)
        for (j = i + 1; j <= NF; j++) {
          s += count[key(v[i], v[j])] / (share[i] * share[j]); pairs++
        }
      s = pairs ? s / pairs : 0
      if (FNR == 1 || s < bests) { bests = s; best = FNR }
    }
    END { print best }' "$history" cands=1 -)
  for tok in ${cands[best - 1]}; do
    name=${tok%%=*}
    tok=${tok#*=}
    printf -v "forced_$name" '%s' "${tok%:*}"
  done
  line=""
  "draw_$kind"
  for tok in $line; do unset "forced_${tok%%=*}"; done
}
draw_chaos() {
  knob storm 0 1 1
  knob stopcont 0 0 1
  knob stall 0 0 1
  knob contend 0 0 1
  knob crashes 0 0 0 1 3
  knob load go go cgo
  knob lib libdynpoc.so libdynpoc-test.so
  knob secs 60 120 180
  knob maxprobes 8 24 64
  knob linefrac 0.2 0.5 0.9
  knob maxround 200ms 800ms 3s
  knob rate 50 200 2000
  knob allfire 0 0 1
  knob async 0 0 1
  knob stw 0 0 200us 2ms
  knob gostw 0 1
  flags="-max-probes $maxprobes -line-frac $linefrac"
  flags+=" -max-round $maxround -rate $rate"
  # The sigjmp hot functions run only in their case, which chaos runs
  # leave out.
  [ "$allfire" = 1 ] && flags+=" -pkgs main.hot,-main.hotSigjmp -want-all-fire"
  godebug=""
  [ "$async" = 1 ] && godebug=asyncpreemptoff=1
  desc="chaos storm=$storm stopcont=$stopcont stall=$stall contend=$contend crashes=$crashes load=$load lib=$lib stw=$stw gostw=$gostw $secs""s $flags ${godebug}"
  cmd=(env GODEBUG=$godebug "STW=${stw#0}" DYNPOC_GOSTW=$gostw "SCHED_DUMP=$dir/run.sched.txt"
    STORM=$storm STOPCONT=$stopcont STALL=$stall CONTEND=$contend
    CRASHES=$crashes LOAD=$load LIB=$lib
    "CHAOS_FLAGS=$flags" ./run-chaos.sh "$secs")
}
draw_flood() {
  knob storm 0 1
  knob contend 0 0 1
  knob stall 0 0 1
  knob lib libdynpoc.so libdynpoc-test.so
  knob load go cgo
  cases=hot
  [ "$load" = cgo ] && knob cases hot hot,cgo hot,sigjmp hot,cgo,sigjmp
  knob secs 300 600
  knob maxprobes 8 24 64
  knob maxround 5s 20s 60s
  knob spinfrac 0 0 0.1
  knob dupfrac 0 0.2 0.5
  knob sweepfrac 0 0.3 1
  knob async 0 0 1
  knob stw 0 0 200us 2ms
  knob gostw 0 1
  # The cgo hot functions run only in their cases.
  pkgs=main.hot
  [[ ,$cases, == *,cgo,* ]] || pkgs+=,-main.hotCgo
  [[ ,$cases, == *,sigjmp,* ]] || pkgs+=,-main.hotSigjmp
  flags="-pkgs $pkgs -want-all-fire -max-probes $maxprobes"
  flags+=" -max-round $maxround -rate 1000000000"
  flags+=" -spin-frac $spinfrac -dup-frac $dupfrac -sweep-frac $sweepfrac"
  godebug=""
  [ "$async" = 1 ] && godebug=asyncpreemptoff=1
  desc="flood storm=$storm stall=$stall contend=$contend lib=$lib load=$load cases=$cases stw=$stw gostw=$gostw $secs""s $flags ${godebug}"
  cmd=(env GODEBUG=$godebug "STW=${stw#0}" DYNPOC_GOSTW=$gostw "SCHED_DUMP=$dir/run.sched.txt"
    STORM=$storm STALL=$stall CONTEND=$contend LIB=$lib LOAD=$load
    "TARGET_FLAGS=-chaos-cases $cases -chaos 16" "CHAOS_FLAGS=$flags"
    ./run-chaos.sh "$secs")
}
draw_real() {
  # shellcheck disable=SC2086
  knob prog ${REAL_PROGS:-etcd}
  knob storm 0 1 1
  knob stopcont 0 0 1
  knob stall 0 0 1
  knob crashes 0 0 1 3
  knob lib libdynpoc.so libdynpoc-test.so
  knob secs 180 300 600
  knob maxprobes 24 64
  knob linefrac 0.5 0.9
  knob maxround 800ms 3s 10s
  knob dupfrac 0.2 0.5
  knob sweepfrac 0 0 0.3
  knob async 0 0 1
  knob stw 0 0 200us 2ms
  knob gostw 0 1
  flags="-max-probes $maxprobes -line-frac $linefrac"
  flags+=" -max-round $maxround -dup-frac $dupfrac"
  flags+=" -sweep-frac $sweepfrac"
  godebug=""
  [ "$async" = 1 ] && godebug=asyncpreemptoff=1
  desc="real $prog storm=$storm stopcont=$stopcont stall=$stall crashes=$crashes lib=$lib stw=$stw gostw=$gostw $secs""s $flags ${godebug}"
  cmd=(env GODEBUG=$godebug "STW=${stw#0}" DYNPOC_GOSTW=$gostw "SCHED_DUMP=$dir/run.sched.txt"
    STORM=$storm STOPCONT=$stopcont STALL=$stall CRASHES=$crashes
    LIB=$lib "CHAOS_FLAGS=$flags" ./run-real.sh "$prog" "$secs")
}
draw_toggle() {
  desc="toggle 1ms tight"
  cmd=(env "AGENT_FLAGS=-show 0 -toggle-interval=1ms" "TARGET_FLAGS=-tight 6"
    ./run-dn.sh 30)
}
draw_faults() {
  desc="faults"
  cmd=(./run-faults.sh 5)
}
draw_crash() {
  desc="agent crash"
  cmd=(./run-crash.sh)
}
n=0
fails=0
quick_fails=0
total_runs=0
while [ "$(date +%s)" -lt $end ]; do
  n=$((n + 1))
  # shellcheck disable=SC2086
  kind=$(pick ${KINDS:-chaos chaos chaos chaos chaos flood flood flood toggle faults crash})
  draw "$kind"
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
  [ -n "$line" ] && echo "$kind$(echo "$line" | sed -E 's/:[0-9]+\/[0-9]+//g')" >>"$history"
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
