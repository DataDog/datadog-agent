#!/bin/bash
# Runs the chaos agent (cmd/chaos) against a real program under load:
#   ./run-real.sh <program> [agent seconds]
# The program's source is fetched into $REAL_DIR (default ~/real), and
# realprog/dynpoc_load.go.txt is added to its main package so that it starts
# the runtime two seconds in, as the tracer would. Programs: etcd, tidb,
# cockroach. While the agent probes the program's packages, load generators
# run, the program's CPU profiler and goroutine dumps run (SIGPROF,
# tracebacks through probed frames), and a checker writes keys and reads
# them back. LIB is as in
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
export PATH=$PATH:/usr/local/go/bin:$HOME/go/bin:$HOME/bin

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
  # metrics: the server's counts of what a request waits for, for the
  # samples: proposals pending, slow applies, and the WAL's fsyncs and the
  # backend's commits (count and seconds in all).
  metrics() {
    curl -sf -m 1 "http://$ep/metrics" | awk '
      $1 == "etcd_server_proposals_pending" { p = $2 }
      $1 == "etcd_server_slow_apply_total" { a = $2 }
      $1 == "etcd_disk_wal_fsync_duration_seconds_count" { fc = $2 }
      $1 == "etcd_disk_wal_fsync_duration_seconds_sum" { fs = $2 }
      $1 == "etcd_disk_backend_commit_duration_seconds_count" { cc = $2 }
      $1 == "etcd_disk_backend_commit_duration_seconds_sum" { cs = $2 }
      END { printf "pending %s slow-applies %s fsyncs %s (%.1fs) commits %s (%.1fs)",
        p, a, fc, fs, cc, cs }' || echo "no metrics"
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
  cp realprog/sqlcheck_mysql.go.txt "$src/cmd/dynpoc-sqlcheck/driver.go"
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
cockroach)
  # A single CockroachDB node under its own workloads (TPC-C, kv, bank),
  # built as CockroachDB builds it: with Bazel, its fork of the Go runtime
  # and the bazel tag (goschedstats and grunning, which its admission
  # control needs, read the fork's run queue and goroutine times). Bazel
  # first writes the generated code into the tree, once; then each build
  # adds the loader's packages with their BUILD files, and links with
  # -checklinkname=0 for them and without stripping, since the agent needs
  # DWARF. Bazel runs on CRDB_CPUS CPUs (default 3), at a low priority.
  src=$real/cockroach
  [ -d "$src" ] || git clone -q --depth 1 --branch "${CRDB_REF:-v26.2.15}" \
    https://github.com/cockroachdb/cockroach "$src"
  ncpu=${CRDB_CPUS:-3}
  bz() { (cd "$src" && nice taskset -c 0-$((ncpu - 1)) bazel "$@"); }
  printf 'build --jobs=%s --local_resources=cpu=%s\nbuild --config=dev\n' \
    "$ncpu" "$ncpu" >"$src/.bazelrc.user"
  if [ ! -f "$src/.dynpoc-generated" ]; then
    bz run //pkg/gen:code && touch "$src/.dynpoc-generated"
  fi
  m=$src/pkg/cmd/cockroach-short
  inject "$m" github.com/cockroachdb/cockroach/pkg/cmd/cockroach-short
  i=github.com/cockroachdb/cockroach/pkg/cmd/cockroach-short/dynpoc
  for d in goload handoff; do
    cat >"$m/dynpoc/$d/BUILD.bazel" <<EOB
load("@io_bazel_rules_go//go:def.bzl", "go_library")

go_library(
    name = "$d",
    srcs = glob(["*.go", "*.s"]),
    importpath = "$i/$d",
    visibility = ["//pkg/cmd/cockroach-short:__pkg__"],
)
EOB
  done
  cat >"$m/BUILD.bazel" <<'EOB'
load("@io_bazel_rules_go//go:def.bzl", "go_binary", "go_library")

go_library(
    name = "cockroach-short_lib",
    srcs = ["main.go", "dynpoc_load.go", "dynpoc_stwstorm.go"],
    importpath = "github.com/cockroachdb/cockroach/pkg/cmd/cockroach-short",
    visibility = ["//visibility:private"],
    deps = [
        "//pkg/ccl",
        "//pkg/cli",
        "//pkg/cmd/cockroach-short/dynpoc/goload",
        "//pkg/cmd/cockroach-short/dynpoc/handoff",
    ],
)

go_binary(
    name = "cockroach-short",
    embed = [":cockroach-short_lib"],
    exec_properties = {"Pool": "large"},
    gc_linkopts = ["-checklinkname=0"],
    visibility = ["//visibility:public"],
)
EOB
  # The checker is a client and needs none of that: the go tool builds it,
  # with the Go release CockroachDB's module asks for.
  mkdir -p "$src/pkg/cmd/dynpoc-sqlcheck"
  cp realprog/sqlcheck.go.txt "$src/pkg/cmd/dynpoc-sqlcheck/main.go"
  cp realprog/sqlcheck_pgx.go.txt "$src/pkg/cmd/dynpoc-sqlcheck/driver.go"
  crgo=${CRDB_GO:-go1.25.14}
  command -v "$crgo" >/dev/null || {
    go install "golang.org/dl/$crgo@latest" && "$crgo" download
  }
  bz build --strip=never --norun_validations //pkg/cmd/cockroach-short
  cp -f "$src/_bazel/bin/pkg/cmd/cockroach-short/cockroach-short_/cockroach-short" \
    "$poc/bin/cockroach"
  (cd "$src" && "$crgo" build -o "$poc/bin/sqlcheck-pg" ./pkg/cmd/dynpoc-sqlcheck)
  aflags=(-max-reference-depth 3 -min-fired 0.02)
  c=github.com/cockroachdb/cockroach/pkg
  pkgs="$c/kv/kvserver.,$c/kv/kvserver/concurrency,$c/kv/kvserver/batcheval"
  pkgs+=",$c/kv/kvclient/kvcoord,$c/storage.,$c/raft.,$c/util/hlc"
  pkgs+=",$c/sql/pgwire.,$c/sql/colexec,$c/sql/rowexec,$c/sql/row."
  pkgs+=",$c/sql/opt/xform,$c/sql/sem/tree,$c/sql/catalog/descs"
  pkgs+=",github.com/cockroachdb/pebble.,github.com/cockroachdb/pebble/sstable"
  # CRDB_PORT and CRDB_HTTP_PORT let a second run share the host.
  port=${CRDB_PORT:-26257} hport=${CRDB_HTTP_PORT:-8080}
  url="postgresql://root@127.0.0.1:$port?sslmode=disable"
  sqlcheck=(bin/sqlcheck-pg -driver pgx -dsn "$url")
  wl() { bin/cockroach workload "$@"; }
  start() {
    exec bin/cockroach start-single-node --insecure --store "path=$data" \
      --listen-addr "127.0.0.1:$port" --http-addr "127.0.0.1:$hport" \
      --cache 512MiB --max-sql-memory 1GiB \
      --log 'sinks: {stderr: {filter: WARNING}}'
  }
  setup() {
    local i
    for i in $(seq 1 120); do
      "${sqlcheck[@]}" -round 0 -rows 1 >/dev/null 2>&1 && break
      kill -0 $ppid 2>/dev/null || died "while starting"
      [ "$i" -eq 120 ] && fail "the server took no connections in 120s"
      sleep 1
    done
    echo "the server took connections after ${i}s"
    wl init tpcc --warehouses 4 "$url" >/dev/null || fail "tpcc init failed"
    wl init kv "$url" >/dev/null || fail "kv init failed"
    wl init bank --rows 1000 "$url" >/dev/null || fail "bank init failed"
  }
  load() {
    case $((RANDOM % 4)) in
    0 | 1) wl run tpcc --warehouses 4 --workers 16 --wait=false \
      --duration 60s "$url" ;;
    2) wl run kv --concurrency 32 --read-percent 50 --duration 60s "$url" ;;
    3) wl run bank --rows 1000 --concurrency 16 --duration 60s "$url" ;;
    esac
  }
  check() {
    "${sqlcheck[@]}" -round "$1"
  }
  # After the agent, with the load stopped: TPC-C's consistency checks,
  # which a wrong result in any of its transactions breaks.
  final() {
    wl check tpcc --warehouses 4 "$url"
  }
  profile() {
    curl -sf -o /dev/null "http://127.0.0.1:$hport/debug/pprof/profile?seconds=5" || true
    curl -sf -o /dev/null "http://127.0.0.1:$hport/debug/pprof/goroutine?debug=2" || true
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
# killtree <pid>: stops the process and its descendants, each before its
# children are listed so that none starts another, then kills them all. The
# checker needs it: its etcdctl, a child or (in a command substitution) a
# grandchild, retries for up to 20 s, and one that outlives the run writes
# into the next run's server, which listens on the same port.
killtree() {
  local p ps=() todo=("$@")
  while [ ${#todo[@]} -gt 0 ]; do
    p=${todo[0]}
    todo=("${todo[@]:1}")
    kill -STOP "$p" 2>/dev/null || continue
    ps+=("$p")
    todo+=($(pgrep -P "$p" || true))
  done
  if [ ${#ps[@]} -gt 0 ]; then
    kill "${ps[@]}" 2>/dev/null || true
    kill -CONT "${ps[@]}" 2>/dev/null || true
  fi
}
cleanup() {
  # Stop the loops first, so that they start nothing new, then kill what
  # they started (benchmarks, curl) and them.
  if [ -n "${cpid:-}" ]; then
    killtree "$cpid"
  fi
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
# Once a second, the host's load and pressure, the program's state and CPU
# time (clock ticks) and, if the program has them, its metrics: a failed
# check prints those of its time.
smp=$(mktemp)
(while :; do
  st=$(sed 's/.*) //' /proc/$ppid/stat 2>/dev/null | awk '{ print $1, $12 + $13 }')
  l="$(date +%T) load $(cut -d' ' -f1 /proc/loadavg)"
  l+=" pressure cpu $(awk 'NR == 1 { print $2 }' /proc/pressure/cpu 2>/dev/null)"
  l+=" io $(awk 'NR == 1 { print $2 }' /proc/pressure/io 2>/dev/null)"
  l+=" program $st"
  declare -F metrics >/dev/null && l+=" $(metrics)"
  echo "$l"
  sleep 1
done) >>"$smp" 2>/dev/null &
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
killtree $cpid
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
  # The time from 20s before the first failed request to 2s after the last
  # (HH:MM:SS; the program logs in UTC, as the hosts run).
  first=$(grep -m1 -oE '^[0-9:]{8}\.[0-9]+ .* failed' "$chk" | cut -c1-8 || true)
  last=$(grep -oE '^[0-9:]{8}\.[0-9]+ .* failed' "$chk" | tail -1 | cut -c1-8 || true)
  if [ -n "$first" ]; then
    from=$(date -u -d "$first 20 seconds ago" +%T)
    to=$(date -u -d "$last 2 seconds" +%T)
    echo "--- samples from $from to $to"
    awk -v a="$from" -v b="$to" '$1 >= a && $1 <= b' "$smp"
    echo "--- the program's warnings from $from to $to, by message"
    grep -E '"level":"(warn|error)"' "$out" |
      sed -n 's/.*"ts":"[0-9-]*T\([0-9:]*\)[^"]*".*"msg":"\([^"]*\)".*/\1 \2/p' |
      awk -v a="$from" -v b="$to" '$1 >= a && $1 <= b {
          m = substr($0, 10); if (!(m in n)) { f[m] = $1; o[++k] = m }
          n[m]++; e[m] = $1 }
        END { for (i = 1; i <= k; i++) printf "%5d %s-%s %s\n", n[o[i]], f[o[i]], e[o[i]], o[i] }' ||
      true
    echo "--- the first of them"
    grep -E '"level":"(warn|error)"' "$out" |
      awk -v a="$from" -v b="$to" '{ t = $0; sub(/.*"ts":"[0-9-]*T/, "", t); t = substr(t, 1, 8) }
        t >= a && t <= b && n++ < 15' | cut -c1-400 || true
  fi
  echo "--- the program's last warnings"
  grep -E '"level":"(warn|error)"' "$out" | tail -10 | cut -c1-400 || true
else
  tail -3 "$chk"
fi
fatal=0
grep -qE "^panic|fatal error|unexpected signal|SIGSEGV" "$out" && fatal=1
rm -f "$out" "$chk" "$smp"
# The checker is killed on success (143) and exits 1 on a bad read.
[ $astatus -eq 0 ] && [ $alive -eq 1 ] && [ $fatal -eq 0 ] && [ $cstatus -ne 1 ] &&
  [ $fstatus -eq 0 ]
