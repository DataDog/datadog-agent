#!/bin/bash
# Runs the chaos agent (cmd/chaos) against a real program under load:
#   ./run-real.sh <program> [agent seconds]
# The program's source is fetched into $REAL_DIR (default ~/real), and
# realprog/dynpoc_load.go.txt is added to its main package so that it starts
# the runtime two seconds in, as the tracer would. Programs: etcd, tidb. While the
# agent probes the program's packages, load generators run, the program's
# CPU profiler and goroutine dumps run (SIGPROF, tracebacks through probed
# frames), and a checker writes keys and reads them back. LIB is as in
# run-dn.sh; CHAOS_FLAGS goes to the agent. STORM=1 sends signals to the
# program's threads, STOPCONT=1 freezes the program at random moments,
# STALL=1 freezes the agent past its lease, and CRASHES=<n> first runs n
# agents that kill themselves (see run-chaos.sh). STW=<duration> runs
# testprog's stop-the-world storm in the program (see run-chaos.sh). The run
# fails if the agent
# fails, the program dies or logs a fatal error, or a read returns a value
# other than the one written.
set -euo pipefail
cd "$(dirname "$0")"
prog=${1:?program}
asecs=${2:-300}
poc=$PWD
real=${REAL_DIR:-$HOME/real}
mkdir -p "$real" bin
export PATH=$PATH:/usr/local/go/bin

# inject <src> <module>: adds the loader to the main package in <src>.
inject() {
  mkdir -p "$1/dynpoc/goload" "$1/dynpoc/handoff"
  cp goload/*.go goload/*.s "$1/dynpoc/goload/"
  rm -f "$1"/dynpoc/goload/*_test.go
  cp handoff/handoff.go "$1/dynpoc/handoff/"
  sed "s#MODULE#$2#" realprog/dynpoc_load.go.txt >"$1/dynpoc_load.go"
  cp cmd/testprog/stwstorm.go "$1/dynpoc_stwstorm.go"
}

aflags=()
case $prog in
etcd)
  src=$real/etcd
  [ -d "$src" ] || git clone -q --depth 1 --branch "${ETCD_REF:-v3.5.17}" \
    https://github.com/etcd-io/etcd "$src"
  inject "$src/server" go.etcd.io/etcd/server/v3
  (cd "$src/server" && go build -ldflags=-checklinkname=0 -o "$poc/bin/etcd" .)
  (cd "$src" && go build -o "$poc/bin/etcd-bench" ./tools/benchmark)
  (cd "$src/etcdctl" && go build -o "$poc/bin/etcdctl" .)
  pkgs="go.etcd.io/etcd/server/v3/etcdserver.,go.etcd.io/etcd/server/v3/mvcc"
  pkgs+=",go.etcd.io/etcd/raft/v3.,go.etcd.io/bbolt.,go.etcd.io/etcd/server/v3/wal"
  pkgs+=",go.etcd.io/etcd/server/v3/lease.,go.etcd.io/etcd/api/v3/"
  pkgs+=",google.golang.org/grpc.,google.golang.org/grpc/internal/transport."
  pkgs+=",github.com/gogo/protobuf/,golang.org/x/net/http2.,encoding/json."
  # ETCD_PORT and ETCD_PEER_PORT let a second run share the host.
  ep=127.0.0.1:${ETCD_PORT:-23790} peer=http://127.0.0.1:${ETCD_PEER_PORT:-23800}
  start() {
    exec bin/etcd --name s --data-dir "$data" --log-level warn --enable-pprof \
      --listen-client-urls "http://$ep" --advertise-client-urls "http://$ep" \
      --listen-peer-urls "$peer" --initial-advertise-peer-urls "$peer" \
      --initial-cluster "s=$peer" \
      --quota-backend-bytes 8589934592 --snapshot-count 5000 \
      --auto-compaction-mode revision --auto-compaction-retention 20000
  }
  load() {
    local b=(bin/etcd-bench --endpoints "$ep" --conns 8 --clients 64)
    case $((RANDOM % 5)) in
    0) "${b[@]}" put --key-size 16 --val-size 256 --total 50000 \
      --key-space-size 20000 ;;
    1) "${b[@]}" range k --total 30000 --consistency l ;;
    2) "${b[@]}" range k --total 30000 --consistency s ;;
    3) "${b[@]}" txn-put --total 20000 --key-space-size 5000 ;;
    4) "${b[@]}" watch-latency --put-total 5000 --streams 16 \
      --watchers-per-stream 4 ;;
    esac
  }
  # ctl <args>: etcdctl, retried: under the benchmark and heavy probes, a
  # request can take longer than etcdctl's 5 s. Fails if no try succeeds.
  ctl() {
    local try
    for try in 1 2 3; do
      if bin/etcdctl --endpoints "$ep" --command-timeout 20s "$@"; then
        return 0
      fi
      echo "$(date +%T.%N | cut -c1-12) etcdctl $1 failed (try $try)" >&2
    done
    return 1
  }
  # check <round>: writes keys whose values name the round, reads them back.
  # A request that keeps failing (etcd unavailable) and a wrong value fail
  # the check, separately.
  check() {
    local i
    for i in $(seq 1 50); do
      if ! ctl put "chk/$i" "r$1-$i" >/dev/null; then
        echo "CHECK FAILED: cannot put chk/$i"
        return 1
      fi
    done
    for i in $(seq 1 50); do
      local v
      if ! v=$(ctl get --print-value-only "chk/$i"); then
        echo "CHECK FAILED: cannot get chk/$i"
        return 1
      fi
      if [ "$v" != "r$1-$i" ]; then
        echo "CHECK FAILED: chk/$i is '$v', want 'r$1-$i'"
        return 1
      fi
    done
  }
  profile() {
    curl -sf -o /dev/null "http://$ep/debug/pprof/profile?seconds=5" || true
    curl -sf -o /dev/null "http://$ep/debug/pprof/goroutine?debug=2" || true
  }
  ;;
tidb)
  # TiDB with its embedded store (unistore), under TPC-C from go-tpc.
  src=$real/tidb
  [ -d "$src" ] || git clone -q --depth 1 --branch "${TIDB_REF:-v8.5.1}" \
    https://github.com/pingcap/tidb "$src"
  inject "$src/cmd/tidb-server" github.com/pingcap/tidb/cmd/tidb-server
  mkdir -p "$src/cmd/dynpoc-sqlcheck"
  cp realprog/sqlcheck.go.txt "$src/cmd/dynpoc-sqlcheck/main.go"
  (cd "$src" && go build -ldflags=-checklinkname=0 -o "$poc/bin/tidb-server" ./cmd/tidb-server &&
    go build -o "$poc/bin/sqlcheck" ./cmd/dynpoc-sqlcheck)
  [ -x "$poc/bin/go-tpc" ] || GOBIN=$poc/bin go install \
    github.com/pingcap/go-tpc/cmd/go-tpc@v1.0.10
  # Snapshots three references deep, as the UI asks by default. Deeper,
  # TiDB's pointer graphs make the decoder's output grow combinatorially: it
  # encodes an object again on every path to it (see the README).
  # Of the 56,000 functions in TiDB's probed packages, a TPC-C load runs
  # few: two to six in a hundred of the probes on functions picked at random
  # fire.
  aflags=(-max-reference-depth 3 -min-fired 0.02)
  t=github.com/pingcap/tidb/pkg
  pkgs="$t/executor,$t/expression,$t/planner/core,$t/session,$t/server"
  pkgs+=",$t/store/mockstore/unistore,$t/kv,$t/tablecodec,$t/util/codec"
  pkgs+=",$t/util/chunk,$t/table/tables,$t/sessiontxn,$t/parser."
  pkgs+=",github.com/pingcap/badger,github.com/tikv/client-go/v2/txnkv"
  pkgs+=",github.com/tikv/client-go/v2/internal/unionstore"
  # TIDB_PORT and TIDB_STATUS_PORT let a second run share the host.
  port=${TIDB_PORT:-4000} sport=${TIDB_STATUS_PORT:-10080}
  tpc=(bin/go-tpc -H 127.0.0.1 -P "$port" -D tpcc)
  sqlcheck=(bin/sqlcheck -dsn "root@tcp(127.0.0.1:$port)/")
  start() {
    exec bin/tidb-server -store unistore -path "$data" -host 127.0.0.1 \
      -P "$port" -status "$sport" -L error
  }
  # Before the agent: the TPC-C tables. load and final use them.
  # A fresh server bootstraps its system tables first, which under a stop-
  # the-world storm and a busy host can take over half a minute.
  setup() {
    local i
    for i in $(seq 1 120); do
      "${sqlcheck[@]}" -round 0 -rows 1 >/dev/null 2>&1 && break
      kill -0 $ppid 2>/dev/null || died "while starting"
      [ "$i" -eq 120 ] && fail "the server took no connections in 120s"
      sleep 1
    done
    echo "the server took connections after ${i}s"
    "${tpc[@]}" tpcc prepare --warehouses 4 -T 8 >/dev/null ||
      fail "tpcc prepare failed"
  }
  load() {
    case $((RANDOM % 3)) in
    0 | 1) "${tpc[@]}" tpcc run --warehouses 4 -T 16 --time 60s \
      --ignore-error ;;
    2) "${tpc[@]}" tpcc run --warehouses 4 -T 4 --time 30s --ignore-error \
      --wait ;;
    esac
  }
  check() {
    "${sqlcheck[@]}" -round "$1"
  }
  # After the agent, with the load stopped: TPC-C's consistency conditions,
  # which a wrong result in any of the transactions breaks.
  final() {
    "${tpc[@]}" tpcc check --warehouses 4 -T 4
  }
  profile() {
    curl -sf -o /dev/null "http://127.0.0.1:$sport/debug/pprof/profile?seconds=5" || true
    curl -sf -o /dev/null "http://127.0.0.1:$sport/debug/pprof/goroutine?debug=2" || true
  }
  ;;
*)
  echo "unknown program $prog" >&2
  exit 2
  ;;
esac

make -s -C runtime
go build -tags bpf -o bin/chaos ./cmd/chaos
go build -o bin/sigstorm ./cmd/sigstorm
lib=$PWD/runtime/${LIB:-libdynpoc.so}
sock=$(mktemp -u /tmp/dynpoc.XXXXXX.sock)
out=$(mktemp)
# The server's data directory, which start uses; cleanup removes it. A
# server's data grows to gigabytes in a run.
data=$(mktemp -d)
DYNPOC_LIB=$lib DYNPOC_SOCKET=$sock DYNPOC_STW_STORM=${STW:-} start >"$out" 2>&1 &
ppid=$!
bg=()
cleanup() {
  # Stop the loops first, so that they start nothing new, then kill what
  # they started (benchmarks, curl) and them.
  kill -STOP "${bg[@]}" 2>/dev/null || true
  for p in "${bg[@]}"; do
    pkill -P "$p" 2>/dev/null || true
  done
  kill "${bg[@]}" 2>/dev/null || true
  kill -CONT "${bg[@]}" 2>/dev/null || true
  kill -CONT $ppid 2>/dev/null || true
  kill $ppid 2>/dev/null || true
  wait $ppid 2>/dev/null || true
  rm -f "$sock"
  rm -rf "$data"
}
trap cleanup EXIT
# fail reports a failure and the end of the program's output.
fail() {
  echo "FAIL: $1"
  tail -20 "$out"
  exit 1
}
died() { fail "the program died $1"; }
# agent waits for the agent with the given pid, and kills it if the program
# dies first: an agent waits forever for a program to connect.
agent() {
  while kill -0 $1 2>/dev/null; do
    if ! kill -0 $ppid 2>/dev/null; then
      kill $1 2>/dev/null
      break
    fi
    sleep 1
  done
  wait $1
}
sleep 3
kill -0 $ppid 2>/dev/null || died "on start"
if declare -F setup >/dev/null; then
  setup
fi
for _ in 1 2; do
  (while :; do load >/dev/null 2>&1 || true; done) &
  bg+=($!)
done
(while :; do profile; sleep 1; done) &
bg+=($!)
chk=$(mktemp)
(r=0; while :; do
  r=$((r + 1))
  echo "$(date +%T) check $r" >>"$chk"
  check $r >>"$chk" 2>&1 || exit 1
  sleep 1
done) &
cpid=$!
if [ "${STORM:-0}" = 1 ]; then
  bin/sigstorm -pid $ppid &
  bg+=($!)
fi
if [ "${STOPCONT:-0}" = 1 ]; then
  (while :; do
    sleep 0.$((RANDOM % 9 + 1))
    kill -STOP $ppid 2>/dev/null || exit 0
    sleep 0.0$((RANDOM % 9 + 1))
    kill -CONT $ppid 2>/dev/null
  done) &
  bg+=($!)
fi
# The stop storm can keep Go's stop of the world untaken for 2s (see
# run-chaos.sh): the runtime then gives the change up with ETIME.
[ -n "${STW:-}" ] && aflags+=(-allow-busy)
set +e
for i in $(seq 1 ${CRASHES:-0}); do
  ./bin/chaos -listen "$sock" -duration 10s -crash-max 3s -lease 300ms \
    -pkgs "$pkgs" -seed $((RANDOM + 1)) "${aflags[@]}" ${CHAOS_FLAGS:-} \
    > >(grep -E "seed|crashing|FAIL") 2>&1 &
  agent $!
  kill -0 $ppid 2>/dev/null || died "after crashing agent $i"
done
stall=()
[ "${STALL:-0}" = 1 ] && stall=(-lease 300ms -want-lease-lost)
# Most of the candidate functions never run under the benchmark: a round
# picks a few at random, and the rest among those that fired before
# (-hot-frac), so a smaller fraction of them fires than in testprog.
./bin/chaos -listen "$sock" -duration ${asecs}s -pkgs "$pkgs" \
  -rate 1000000000 -min-fired 0.05 "${stall[@]}" "${aflags[@]}" ${CHAOS_FLAGS:-} &
apid=$!
bg+=($!)
if [ "${STALL:-0}" = 1 ]; then
  (while kill -0 $apid 2>/dev/null; do
    sleep $((RANDOM % 3 + 1))
    kill -STOP $apid 2>/dev/null || break
    sleep 0.$(printf %03d $((RANDOM % 1000)))
    kill -CONT $apid 2>/dev/null
  done) &
  bg+=($!)
fi
agent $apid
astatus=$?
kill -CONT $ppid 2>/dev/null
alive=1
kill -0 $ppid 2>/dev/null || alive=0
kill $cpid 2>/dev/null
wait $cpid
cstatus=$?
fstatus=0
if [ $alive = 1 ] && declare -F final >/dev/null; then
  kill -STOP "${bg[@]}" 2>/dev/null
  for p in "${bg[@]}"; do
    pkill -P "$p" 2>/dev/null
  done
  echo "--- final check"
  final 2>&1 | awk '{ print } /FAIL|fail|incorrect|Error/ { bad = 1 } END { exit bad }'
  fstatus=$?
fi
# After a failed check, one more write with the load and the agent gone
# tells a program that recovered from one that stays stuck, and the
# server's own warnings say what it was waiting for.
after=""
if [ $cstatus -eq 1 ] && [ $alive = 1 ] && [ "$prog" = etcd ]; then
  kill -STOP "${bg[@]}" 2>/dev/null
  for p in "${bg[@]}"; do
    pkill -P "$p" 2>/dev/null
  done
  kill -CONT $ppid 2>/dev/null
  if ctl put chk/after after >/dev/null 2>&1; then
    after="a put after the run: ok"
  else
    after="a put after the run: failed"
  fi
fi
set -e
echo "--- program (alive $alive)"
# One process that reads all of its input: with pipefail, a head that exits
# early would fail the script with the writer's SIGPIPE.
awk '/dynpoc|panic|fatal error|SIGSEGV|unexpected signal/ && n++ < 40' "$out"
echo "--- checker"
if [ $cstatus -eq 1 ]; then
  tail -12 "$chk"
  [ -n "$after" ] && echo "$after"
  echo "--- the program's last warnings"
  grep -E '"level":"(warn|error)"' "$out" | tail -30 | cut -c1-400
else
  tail -3 "$chk"
fi
fatal=0
grep -qE "^panic|fatal error|unexpected signal|SIGSEGV" "$out" && fatal=1
rm -f "$out" "$chk"
# The checker is killed on success (143) and exits 1 on a bad read.
[ $astatus -eq 0 ] && [ $alive -eq 1 ] && [ $fatal -eq 0 ] && [ $cstatus -ne 1 ] &&
  [ $fstatus -eq 0 ]
