//go:build linux && bpf

// Command chaos is a hostile agent for the stress target (testprog -chaos).
// It takes the target's runtime over a handoff socket, as dnagent does, and
// then, round after round until -duration, installs a random set of probes
// (method probes, with entry and return events, and line probes) on random
// functions of the packages the chaos workload runs, polls them for a random
// time while toggling them at random, and removes them. After every round
// it checks that the target is alive, that no probe run was aborted, that
// the output ring was drained, and that every byte of the target's program
// text matches the executable again.
//
// The target checks every result of its workload itself, so a probe that
// corrupted a register, a stack slot or an instruction shows up as a panic
// or a crash there.
package main

import (
	"bytes"
	"debug/dwarf"
	"debug/elf"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/driver"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/proto"
)

// defaultPkgs are the packages that testprog's chaos workload exercises.
const defaultPkgs = "encoding/json.,compress/flate.,compress/gzip.,regexp.," +
	"regexp/syntax.,sort.,slices.,strconv.,math/big.,fmt.,text/template.," +
	"text/template/parse.,bytes.,strings.,encoding/base64.,container/heap.," +
	"hash/crc32.,crypto/sha256.,unicode/utf8.,bufio.,sync.,os/exec.,time.," +
	"reflect.,main."

// candidate is a function the rounds may probe, with the lines a line
// probe may name.
type candidate struct {
	name  string
	lines []string // file:line
	// inlined holds the addresses of the function's line rows of other
	// files: code inlined from callees, such as a mutex's slow path, which
	// need not run on every call.
	inlined map[uint64]bool
	// inlinedLines holds the lines (file:line) of those rows.
	inlinedLines map[string]bool
}

func main() {
	listen := flag.String("listen", "", "Unix socket to take the target's runtime from")
	duration := flag.Duration("duration", 60*time.Second, "how long to run rounds")
	maxProbes := flag.Int("max-probes", 24, "most probes in a round")
	maxRound := flag.Duration("max-round", 800*time.Millisecond, "longest round")
	lineFrac := flag.Float64("line-frac", 0.5, "fraction of probes that are line probes")
	pkgs := flag.String("pkgs", defaultPkgs, "comma-separated function name "+
		"prefixes to pick probes from; a prefix after a - excludes the "+
		"functions it starts (say, of a test case the target does not run)")
	rate := flag.Float64("rate", 200, "snapshots per second per probe")
	refDepth := flag.Int("max-reference-depth", -1, "the snapshots' maximum "+
		"reference depth (negative: unset, as far as an event's size allows)")
	seed := flag.Int64("seed", 0, "random seed (0: from the clock)")
	lease := flag.Duration("lease", 2*time.Second, "the runtime's lease")
	spinFrac := flag.Float64("spin-frac", 0.3, "fraction of rounds whose "+
		"probe runs busy-wait now and then (libdynpoc-test.so only), so that "+
		"signals and stops land in the middle of runs")
	sweepFrac := flag.Float64("sweep-frac", 0, "fraction of rounds that "+
		"probe the entry and every line of whole functions, up to "+
		"-max-probes; with -want-all-fire, every line site of a function "+
		"that ran must fire")
	dupFrac := flag.Float64("dup-frac", 0.2, "fraction of a round's probes "+
		"that get a second probe at the same place")
	wantLeaseLost := flag.Bool("want-lease-lost", false, "fail unless the "+
		"runtime removed a session's probes after a missed lease (the "+
		"harness stops the agent, see STALL in run-chaos.sh)")
	starved := flag.Bool("starved", false, "the target may be starved of "+
		"CPU (CONTEND in run-chaos.sh): a run in which no probe on the "+
		"target's own code ran is reported instead of failing")
	minFired := flag.Float64("min-fired", 0.25, "fail unless this fraction "+
		"of the attached probes fired (a target starved of CPU runs little "+
		"of its code)")
	// A line site can run once per call: the setup of a loop on a for
	// line, in a function whose calls take seconds under the storm (the
	// cgo workload's hotCgoRun). 5s was too short for one.
	fireWait := flag.Duration("fire-wait", 20*time.Second, "with "+
		"-want-all-fire, how long a round waits for its probes to fire")
	wantGCRuns := flag.Bool("want-gc-runs", false, "fail unless a probe "+
		"ran during a GC cycle (libdynpoc-test.so only)")
	wantSigInProbe := flag.Bool("want-sig-in-probe", false, "fail unless a "+
		"watchdog signal interrupted a probe run or a stub")
	wantAllFire := flag.Bool("want-all-fire", false, "fail unless every "+
		"attached probe fired (with -pkgs main.hot)")
	hotFrac := flag.Float64("hot-frac", 0.7, "fraction of a round's probes "+
		"picked among those that fired in earlier rounds")
	crashMax := flag.Duration("crash-max", 0, "if not 0, SIGKILL the agent "+
		"at a random time up to this long after it takes the runtime, "+
		"wherever it is (installing, toggling, removing)")
	maxRSS := flag.Int("max-rss-mib", 8<<10, "fail once the agent's "+
		"resident memory passes this many MiB (0: no limit), before the "+
		"kernel's OOM killer picks a process of the host")
	heapProfile := flag.String("heap-profile", "", "with -max-rss-mib, "+
		"where to write the agent's heap profile when it fails")
	flag.Parse()
	if *listen == "" {
		log.Fatal("-listen is required")
	}
	if *seed == 0 {
		*seed = time.Now().UnixNano()
	}
	log.Printf("seed %d", *seed)
	if *maxRSS > 0 {
		go watchRSS(int64(*maxRSS)<<20, *heapProfile, *seed)
	}
	rng := rand.New(rand.NewSource(*seed))

	l, err := handoff.Listen(*listen)
	if err != nil {
		log.Fatal(err)
	}
	// The listener stays open: the target hands its runtime over again
	// after a lease expiry closes the connection.
	conn, err := l.Accept()
	if err != nil {
		log.Fatal(err)
	}
	// The first connection's executable stays open, for the target.
	first := conn
	defer first.Close()
	pid, exe := conn.PID, conn.ExePath()
	c, err := driver.Open(int(conn.Shm.Fd()), conn.Requests())
	if err != nil {
		log.Fatal(err)
	}
	s := c.S
	t, err := driver.OpenTarget(exe, s.ExeBias)
	if err != nil {
		log.Fatal(err)
	}
	cands := candidates(t.Bin.File(), t.Bin.Funcs(), strings.Split(*pkgs, ","))
	funcs := newFuncTable(t.Bin.Funcs())
	hot := hotSpecs{inlined: map[string]bool{}, logInlined: *wantAllFire}
	log.Printf("pid %d: %d candidate functions", pid, len(cands))
	text := textSegment(t.Bin.File(), s.ExeBias)
	// The addresses of testprog's counts of finished hotRun and hotCgoRun
	// calls and of the hotGC calls that collected, and of those that
	// started, 0 if none.
	var hotRunsAddr, cgoRunsAddr, gcRunsAddr uint64
	var hotStartsAddr, cgoStartsAddr, gcStartsAddr uint64
	readCount := func(addr uint64, name string) uint64 {
		if addr == 0 {
			return 0
		}
		v, err := readWord(pid, addr)
		if err != nil {
			log.Printf("reading %s: %v", name, err)
		}
		return v
	}
	hotRuns := func() uint64 { return readCount(hotRunsAddr, "main.hotRunsDone") }
	cgoRuns := func() uint64 { return readCount(cgoRunsAddr, "main.hotCgoRunsDone") }
	gcRuns := func() uint64 { return readCount(gcRunsAddr, "main.hotGCRunsDone") }
	hotStarts := func() uint64 { return readCount(hotStartsAddr, "main.hotRunsStarted") }
	cgoStarts := func() uint64 {
		return readCount(cgoStartsAddr, "main.hotCgoRunsStarted")
	}
	gcStarts := func() uint64 { return readCount(gcStartsAddr, "main.hotGCRunsStarted") }
	// The address of testprog's flag that its chaos workers started, 0 if
	// none.
	var workersAddr uint64
	// Reports whether the target started its chaos workers; true for a
	// target without the flag.
	workersStarted := func() bool {
		if workersAddr == 0 {
			return true
		}
		v, err := readWord(pid, workersAddr)
		if err != nil {
			log.Printf("reading main.chaosWorkersStarted: %v", err)
		}
		return err != nil || v != 0
	}
	// Lets the test runtime count the probe runs during a GC cycle.
	var gcFlag uint64
	if syms, err := t.Bin.File().Symbols(); err == nil {
		for _, sym := range syms {
			if sym.Name == "runtime.writeBarrier" {
				gcFlag = sym.Value + s.ExeBias
			}
			if sym.Name == "main.hotRunsDone" {
				hotRunsAddr = sym.Value + s.ExeBias
			}
			if sym.Name == "main.hotCgoRunsDone" {
				cgoRunsAddr = sym.Value + s.ExeBias
			}
			if sym.Name == "main.hotGCRunsDone" {
				gcRunsAddr = sym.Value + s.ExeBias
			}
			if sym.Name == "main.hotRunsStarted" {
				hotStartsAddr = sym.Value + s.ExeBias
			}
			if sym.Name == "main.hotCgoRunsStarted" {
				cgoStartsAddr = sym.Value + s.ExeBias
			}
			if sym.Name == "main.hotGCRunsStarted" {
				gcStartsAddr = sym.Value + s.ExeBias
			}
			if sym.Name == "main.chaosWorkersStarted" {
				workersAddr = sym.Value + s.ExeBias
			}
			if elf.ST_TYPE(sym.Info) == elf.STT_FUNC {
				textSyms = append(textSyms, sym)
			}
		}
		sort.Slice(textSyms, func(i, j int) bool { return textSyms[i].Value < textSyms[j].Value })
		exeBias = s.ExeBias
	}

	// How long the target may take to restore its sites and close the
	// connection after a lease expiry, and to hand its runtime over again.
	const restoreWait = 15 * time.Second
	sweeps := sweepStats{inlined: map[uint64]bool{}}
	for _, c := range cands {
		for pc := range c.inlined {
			sweeps.inlined[pc] = true
		}
		for l := range c.inlinedLines {
			hot.inlined[c.name+"@"+l] = true
		}
	}
	bad := map[string]string{} // function: why it cannot be probed
	var st struct {
		rounds, attached, compileErrs, attachErrs, toggles int
		// Rounds whose probes needed more attach points than a session
		// takes: trimmed dropped probes to fit, tooMany skipped the round.
		trimmed, tooMany int
		// Sessions whose lease expired while the agent was stopped.
		leaseLost int
		// Rounds that started before the target's workers did.
		early int
		// Rounds in which the target got less than minRoundCPU of CPU
		// while the probes were on.
		starvedRounds int

		events, decodeErrs, calls, returns, unwound int
		orphans, evictions                          int
		// largest is the size of the largest snapshot decoded, and
		// largestOf names its probe.
		largest   int
		largestOf string
		// hits adds up each round's probe hits: a slot's count restarts
		// when a later round attaches a probe to it.
		hits uint64
		// userHits leaves out runtime.recovery, which irgen probes in every
		// program with a function probe: it runs on each recovered panic,
		// and makes an event only when the unwound frames hold an open
		// call.
		userHits uint64
		probes   map[string]int
	}
	st.probes = map[string]int{}
	// failHook, once set, prints the runtime's state for a failure.
	var failHook func()
	fail := func(format string, args ...any) {
		log.Printf("FAIL (seed %d, round %d): %s", *seed, st.rounds,
			fmt.Sprintf(format, args...))
		if err := syscall.Kill(pid, 0); err != nil {
			log.Printf("the target is gone: %v", err)
		}
		if failHook != nil {
			failHook()
		}
		dumpThreads(pid)
		os.Exit(1)
	}
	checkTarget := func(when string) {
		if err := syscall.Kill(pid, 0); err != nil {
			fail("%s: the target is gone: %v", when, err)
		}
		if err := text.check(pid); err != nil {
			fail("%s: %v", when, err)
		}
	}
	// reconnect takes the runtime back after a lease expiry: the target
	// restores every site, closes the connection, and hands the same
	// runtime over again.
	reconnect := func(when string) {
		select {
		case <-c.Done():
		case <-time.After(restoreWait):
			fail("%s: the target kept the connection %v after the lease "+
				"expired", when, restoreWait)
		}
		if err := c.Close(); err != nil {
			log.Printf("%s: closing the connection: %v", when, err)
		}
		if conn != first {
			_ = conn.Close()
		}
		type accepted struct {
			conn *handoff.Conn
			err  error
		}
		ch := make(chan accepted, 1)
		go func() {
			nc, err := l.Accept()
			ch <- accepted{nc, err}
		}()
		var a accepted
		select {
		case a = <-ch:
		case <-time.After(restoreWait):
			fail("%s: the target did not hand its runtime over again "+
				"within %v", when, restoreWait)
		}
		if a.err != nil {
			fail("%s: accept: %v", when, a.err)
		}
		if a.conn.PID != pid || !sameFile(a.conn.Shm, first.Shm) {
			fail("%s: pid %d handed over another runtime", when, a.conn.PID)
		}
		conn = a.conn
		nc, err := driver.Open(int(conn.Shm.Fd()), conn.Requests())
		if err != nil {
			fail("%s: taking the runtime back: %v", when, err)
		}
		c, s = nc, nc.S
	}
	// The previous agent may have died with probes installed: opening the
	// runtime reset them.
	checkTarget("at start")
	if *crashMax > 0 {
		after := time.Duration(rng.Int63n(int64(*crashMax)))
		go func() {
			time.Sleep(after)
			log.Printf("crashing (SIGKILL) %v after taking the runtime", after)
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}()
	}
	deadline := time.Now().Add(*duration)
	// A round that goes on this long is stuck somewhere: the goroutines'
	// stacks say where.
	const stuckAfter = time.Minute
	var stuck *time.Timer
	for time.Now().Before(deadline) {
		st.rounds++
		if stuck != nil {
			stuck.Stop()
		}
		roundNo := st.rounds
		stuck = time.AfterFunc(stuckAfter, func() {
			log.Printf("round %d: still going after %v; goroutines:", roundNo,
				stuckAfter)
			_ = pprof.Lookup("goroutine").WriteTo(os.Stderr, 2 /* debug */)
		})
		sweep := rng.Float64() < *sweepFrac
		var specs []string
		if sweep {
			specs = sweepSpecs(rng, cands, bad, *maxProbes)
		} else {
			specs = pick(rng, cands, bad, hot.list, 1+rng.Intn(*maxProbes),
				*lineFrac, *hotFrac)
		}
		if len(specs) == 0 {
			fail("no probeable candidates left")
		}
		// The second probes count against -max-probes too: a round over
		// the session's limit would only be skipped.
		for _, sp := range specs {
			if len(specs) >= *maxProbes {
				break
			}
			if rng.Float64() < *dupFrac {
				specs = append(specs, sp)
			}
		}
		var defs []ir.ProbeDefinition
		var cp *driver.Compiled
		var err error
		for {
			defs, err = driver.ProbeDefsDepth(specs, *rate, *refDepth)
			if err != nil {
				fail("probe definitions: %v", err)
			}
			t0 := time.Now()
			cp, err = t.Compile(defs)
			if d := time.Since(t0); d > 5*time.Second {
				log.Printf("round %d: compiling %d probes took %v", st.rounds,
					len(defs), d.Round(time.Millisecond))
			}
			n := 0
			if err == nil {
				n = len(cp.Native.AttachPoints)
			}
			if n <= proto.MaxProbes || len(specs) == 1 {
				break
			}
			// An inlined function has an attach point for every copy, so
			// the probes may need more than a session takes: drop as many.
			st.trimmed++
			if st.trimmed <= 3 {
				log.Printf("round %d: %d probes need %d attach points, over "+
					"the %d a session takes; dropping some", st.rounds,
					len(defs), n, proto.MaxProbes)
			}
			specs = specs[:max(1, len(specs)-(n-proto.MaxProbes))]
		}
		if err != nil {
			st.compileErrs++
			log.Printf("round %d: compile %v: %v", st.rounds, specs, err)
			continue
		}
		if n := len(cp.Native.AttachPoints); n > proto.MaxProbes {
			st.tooMany++
			log.Printf("round %d: one probe needs %d attach points, over "+
				"the %d a session takes; skipped", st.rounds, n,
				proto.MaxProbes)
			continue
		}
		if failHook == nil {
			failHook = func() {
				ld := func(p *uint64) uint64 { return atomic.LoadUint64(p) }
				log.Printf("runtime: stw rounds %d, last %v, max %v (longest "+
					"wait %v); lease expiries %d, resets when a connection "+
					"ended %d, sites restored %d, signal reinstalls %d",
					ld(&s.StatSTWRounds), time.Duration(ld(&s.StatSTWLastNs)),
					time.Duration(ld(&s.StatSTWMaxNs)),
					time.Duration(ld(&s.StatSTWWaitMaxNs)),
					ld(&s.StatLeaseExpiries), ld(&s.StatClosedResets),
					ld(&s.StatSitesRestored), ld(&s.StatSigReinstalls))
			}
		}
		before := stats(s)
		opts := driver.Options{FaultLimit: 1, Lease: *lease, TestGCFlag: gcFlag}
		if rng.Float64() < *spinFrac {
			opts.Inject = proto.InjectSpin
			opts.InjectEvery = uint32(1 + rng.Intn(8))
		}
		ses, err := driver.Attach(c, cp, opts)
		if err != nil {
			if ses != nil {
				fail("attach failed and could not restore its sites: %v", err)
			}
			if errors.Is(err, driver.ErrLeaseLost) {
				log.Printf("round %d: attach: %v", st.rounds, err)
				st.leaseLost++
				reconnect("after a lease expiry")
				checkTarget("after a lease expiry")
				continue
			}
			if errors.Is(err, proto.ErrConn) {
				fail("attach: %v", err)
			}
			st.attachErrs++
			fn := blame(err, specs)
			if fn == "" {
				log.Printf("round %d: attach: %v", st.rounds, err)
			} else {
				log.Printf("round %d: attach: %v (not probing %s again)",
					st.rounds, err, fn)
				bad[fn] = err.Error()
			}
			checkTarget("after a failed attach")
			continue
		}
		st.attached++
		for _, sp := range specs {
			st.probes[sp]++
		}
		k, err := t.NewSink(cp.IR, "chaos")
		if err != nil {
			fail("sink: %v", err)
		}
		curSink.Store(k)
		k.DecodeMax = 2000
		// The decoder renders a fixed-size array in full, element by element:
		// 2,000 snapshots of etcd's bbolt cursors, with arrays of 8 KiB,
		// take minutes. Past a few seconds, the round only counts events.
		k.DecodeUntil = time.Now().Add(3 * time.Second)
		ses.OnDrop = k.HandleDrop
		start := time.Now()
		// Until the target starts its workers, it computes its reference
		// results one case at a time, so a round runs the code of one case
		// or two.
		early := !workersStarted()
		// The hotRun calls that ended while the probes were on: a toggle
		// can keep them off for a few of the calls, which end in bunches.
		var runsOn, cgoRunsOn, gcRunsOn uint64
		var onSince, cgoOnSince, gcOnSince uint64
		// Whether a call ran whole while the probes were on, starting and
		// ending in one stretch of them: more calls ended in a stretch than
		// had started when it began only if one that started in it ended.
		var runsWhole, cgoWhole, gcWhole bool
		var startsAtOn, cgoStartsAtOn, gcStartsAtOn uint64
		// The CPU time that the target used while the probes were on.
		var cpuOn, cpuAtOn time.Duration
		// The counts of starts are read once the probes are on: a call that
		// counts itself later passed its first line with them on, unless it
		// stopped from before the toggle to after the read in the few
		// instructions between the two.
		readCPU := func() time.Duration {
			d, err := targetCPU(pid)
			if err != nil {
				fail("the target's CPU time: %v", err)
			}
			return d
		}
		turnedOn := func() {
			cpuAtOn = readCPU()
			onSince, cgoOnSince, gcOnSince = hotRuns(), cgoRuns(), gcRuns()
			startsAtOn, cgoStartsAtOn, gcStartsAtOn = hotStarts(), cgoStarts(),
				gcStarts()
		}
		turningOff := func() {
			runs, cgo, gc := hotRuns(), cgoRuns(), gcRuns()
			cpuOn += readCPU() - cpuAtOn
			runsOn += runs - onSince
			cgoRunsOn += cgo - cgoOnSince
			gcRunsOn += gc - gcOnSince
			runsWhole = runsWhole || runs > startsAtOn
			cgoWhole = cgoWhole || cgo > cgoStartsAtOn
			gcWhole = gcWhole || gc > gcStartsAtOn
		}
		turnedOn()
		end := start.Add(time.Duration(rng.Int63n(int64(*maxRound))))
		on := true
		lost := false
	round:
		for {
			if now := time.Now(); !now.Before(end) {
				// With -want-all-fire, a round goes on until each of its
				// probes has fired: a line that runs once per call of the
				// workload can take a while to come round when other probes,
				// spinning, slow the loops it ends. A sweep goes on until
				// each line site of the functions that ran has fired too:
				// the probes stay on meanwhile, so that whole calls run with
				// them on.
				if !*wantAllFire || now.Sub(start) > *fireWait ||
					allFired(specs, firedFns(ses, funcs), hot.inlined) &&
						(!sweep || sweeps.linesFired(ses, funcs)) {
					break
				}
			}
			if _, err := ses.Poll(1<<16, k.Handle); errors.Is(err, driver.ErrLeaseLost) {
				log.Printf("round %d: poll: %v", st.rounds, err)
				lost = true
				break
			} else if err != nil {
				fail("poll: %v", err)
			}
			if ses.LeaseLost() {
				lost = true
				break
			}
			// Past the round's end, the probes stay on while the round waits
			// for them to fire: with a heavy decode, an iteration can take
			// long enough that a toggle would keep them off for the wait.
			pastEnd := !time.Now().Before(end)
			if pastEnd && !on || !pastEnd && rng.Intn(40) == 0 {
				if on {
					turningOff()
				}
				on = !on
				if err := ses.Toggle(on); errors.Is(err, driver.ErrLeaseLost) {
					log.Printf("round %d: toggle: %v", st.rounds, err)
					lost = true
					break round
				} else if err != nil {
					fail("toggle (on=%v): %v", on, err)
				}
				st.toggles++
				if on {
					turnedOn()
				}
			}
			time.Sleep(time.Duration(rng.Intn(2000)) * time.Microsecond)
		}
		// The lease can expire after the loop's last look, or during a
		// toggle that made no command, while STALL stops this process.
		lost = lost || ses.LeaseLost()
		if on {
			turningOff()
		}
		if lost {
			// The runtime restored the sites: the round's silent probes say
			// nothing about which code runs, but those that fired before
			// the expiry do. With the agent stalled past its lease most of
			// the time, the rounds that keep it are few and short, and
			// without these the specs known to fire could stay empty.
			st.leaseLost++
			hot.learn(specs, ses, funcs)
		} else {
			silent := *wantAllFire && !allFired(specs, firedFns(ses, funcs), hot.inlined)
			if silent {
				log.Printf("round %d: probes silent after %v", st.rounds,
					time.Since(start).Round(time.Millisecond))
			}
			// Some lines run once per call of a long call: hotRun's, whose
			// calls take 400 rounds of the other hot functions, those of the
			// cgo hot functions, run by each hotCgoRun call, whose callbacks
			// can each wait long for a P under a storm of stops of the
			// world, and hotGC's collecting lines, which run on one input in
			// 8 and wait for a GC. A probe on them says nothing in a round
			// in which no call ran whole while the probes were on: a call
			// that ends with them on can have started with them off, or
			// before the round.
			idle := map[string]bool{}
			if hotRunsAddr != 0 && !runsWhole {
				idle["main.hotRun"] = true
			}
			if gcRunsAddr != 0 && !gcWhole {
				idle["main.hotGC"] = true
			}
			if cgoRunsAddr != 0 && !cgoWhole {
				for _, fn := range []string{"main.hotCgoRun", "main.hotCgo",
					"main.hotCgoThread", "main.hotCgoBack"} {
					idle[fn] = true
				}
			}
			if silent {
				// Say whether the probes were in place, how often each ran,
				// and what the workload was doing.
				ss := ses.C.S
				log.Printf("round %d: %d functions fired: hotRun ends while on %d "+
					"(whole %v), in all %d; hotCgoRun ends while on %d "+
					"(whole %v), in all %d; hotGC collecting ends while on %d "+
					"(whole %v); lease expiries %d", st.rounds,
					len(firedFns(ses, funcs)), runsOn, runsWhole, hotRuns(),
					cgoRunsOn, cgoWhole, cgoRuns(), gcRunsOn, gcWhole,
					atomic.LoadUint64(&ss.StatLeaseExpiries))
				pcs, hits := ses.SiteHits()
				for i := range pcs {
					log.Printf("  site %#x (%s): hits %d, %s", pcs[i],
						funcs.name(pcs[i]), hits[i], slotState(ses, i))
				}
				if err := text.check(pid); err != nil {
					log.Printf("  %v", err)
				} else {
					log.Printf("  the target's text is unpatched")
				}
				dumpThreads(pid)
			}
			if early || cpuOn < minRoundCPU {
				// Its silent probes are on code that may not have run at
				// all; those that fired say which code runs.
				if early {
					st.early++
				} else {
					st.starvedRounds++
				}
				hot.learn(specs, ses, funcs)
			} else {
				hot.record(specs, ses, funcs, idle)
			}
			if sweep {
				sweeps.record(ses, funcs, idle)
			}
			if err := checkShared(ses); err != nil {
				fail("%v", err)
			}
		}
		pcs, siteHits := ses.SiteHits()
		var roundHits uint64
		for i, h := range siteHits {
			roundHits += h
			if funcs.name(pcs[i]) != "runtime.recovery" {
				st.userHits += h
			}
		}
		st.hits += roundHits
		log.Printf("round %d: %v, lease lost %v, %d probes, %d sites, "+
			"%d functions fired, %d site hits, target CPU %v", st.rounds,
			time.Since(start).Round(time.Millisecond), lost, len(specs),
			len(siteHits), len(firedFns(ses, funcs)), roundHits, cpuOn)
		if err := ses.Detach(k.Handle); err != nil {
			fail("detach: %v", err)
		}
		if ses.Unquiesced > 0 {
			fail("detach: %d probes still running after %v", ses.Unquiesced,
				driver.QuiesceTimeout)
		}
		k.Flush()
		st.events += k.Events
		st.decodeErrs += k.DecodeErrs
		st.calls += k.Calls
		st.returns += k.Returns
		st.unwound += k.PanicUnwound
		st.orphans += k.Orphans
		st.evictions += k.Evictions
		if k.Largest > 1<<20 {
			log.Printf("round %d: a snapshot of %d KiB: %s", st.rounds,
				k.Largest>>10, k.LargestOf)
		}
		if k.Largest > st.largest {
			st.largest, st.largestOf = k.Largest, k.LargestOf
		}
		// The lease can also expire while Detach ends it, if STALL stops
		// this process between Detach's last request and the end of the
		// lease: the runtime has no site left to restore then, but it
		// closes the connection.
		if !lost && ses.LeaseLost() {
			log.Printf("round %d: the lease expired while detaching", st.rounds)
			lost = true
			st.leaseLost++
		}
		if lost {
			reconnect("after a lease expiry")
		}
		after := stats(s)
		if d := after.sub(before); d.aborts > 0 || d.budget > 0 || d.disabled > 0 {
			fail("probes %v: %d runs aborted by faults, %d over budget, %d "+
				"probes disabled", specs, d.aborts, d.budget, d.disabled)
		}
		if cons, prod := atomic.LoadUint64(&s.OutRing.Cons), atomic.LoadUint64(&s.OutRing.Prod); cons != prod {
			fail("ring consumer stuck at %d of %d", cons, prod)
		}
		checkTarget("after detach")
	}
	if stuck != nil {
		stuck.Stop()
	}
	fmt.Printf("rounds %d, attached %d, compile errors %d, attach errors %d "+
		"(%d functions refused), rounds over the attach point limit %d "+
		"(skipped %d), "+
		"toggles %d, distinct probes %d\n",
		st.rounds, st.attached, st.compileErrs, st.attachErrs, len(bad),
		st.trimmed, st.tooMany, st.toggles, len(st.probes))
	fmt.Printf("hits %d, program runs %d, events %d, calls %d (with a "+
		"return %d, unwound by a panic %d), decode errors %d, int3 hits %d, "+
		"faults in displaced instructions %d, reads of bad addresses %d\n",
		st.hits, s.StatDNRuns, st.events, st.calls, st.returns, st.unwound,
		st.decodeErrs, s.StatTrapHits, s.StatFaultRemaps, s.StatCopyFaults)
	fmt.Printf("largest snapshot %d bytes: %s\n", st.largest, st.largestOf)
	fmt.Printf("ring drops: output %d, drop notices %d; returns without "+
		"an entry %d, calls decoded early for the buffer's budget %d\n",
		atomic.LoadUint64(&s.OutRing.Dropped),
		atomic.LoadUint64(&s.DropRing.Dropped), st.orphans, st.evictions)
	fmt.Printf("stop-the-world: rounds %d, max %v (longest wait %v, total "+
		"%v), over 10ms %d\n", s.StatSTWRounds,
		time.Duration(s.StatSTWMaxNs), time.Duration(s.StatSTWWaitMaxNs),
		time.Duration(s.StatSTWTotalNs), s.StatSTWOver10ms)
	fmt.Printf("sessions that lost their lease %d (runtime lease expiries "+
		"%d, resets when a connection ended %d)\n", st.leaseLost,
		s.StatLeaseExpiries, s.StatClosedResets)
	fmt.Printf("watchdog signals in probe runs or stubs %d; stubs freed %d, "+
		"reused %d (reclaims %d); probe runs during a GC cycle %d; "+
		"signals forwarded past a handler that never returned %d, faults "+
		"that every handler chained back %d; watchdog sleeps %d, wakes %d\n",
		s.StatSigInProbe, s.StatTrampFreed, s.StatTrampReused, s.StatReclaims,
		s.StatRunInGC, s.StatSigFwdStale, s.StatSigChainLoops,
		s.StatWatchdogSleeps, s.StatWatchdogWakes)
	reasons := map[string]int{}
	for _, why := range bad {
		_, r, _ := strings.Cut(why, ": ")
		reasons[r]++
	}
	for r, n := range reasons {
		fmt.Printf("refused %d: %s\n", n, r)
	}
	fmt.Printf("probes that fired %d of %d attached; specs known to fire %d; "+
		"rounds not counted: before the target's workers started %d, with "+
		"under %v of the target's CPU time %d\n", hot.fired, hot.attached,
		len(hot.list), st.early, minRoundCPU, st.starvedRounds)
	if hotRunsAddr != 0 {
		fmt.Printf("hot loops the target finished: %d\n", hotRuns())
	}
	switch {
	case st.attached == 0:
		fail("no round attached")
	case st.userHits > 0 && st.events == 0:
		fail("probes on the target's code ran %d times and produced no "+
			"events", st.userHits)
	case st.userHits == 0 && !*starved:
		fail("no probe on the target's code ran")
	case st.userHits == 0:
		fmt.Printf("no probe on the target's code ran (a starved target): " +
			"events are not checked\n")
	}
	if sweeps.rounds > 0 {
		sweeps.finish()
		fmt.Printf("sweeps: rounds %d, line sites %d, silent in a function "+
			"that ran %d\n", sweeps.rounds, sweeps.sites, len(sweeps.silent))
		for _, sl := range sweeps.silent {
			log.Printf("sweep: silent line site: %s", sl)
		}
		if *wantAllFire && len(sweeps.silent) > 0 {
			fail("%d line sites of sweeps did not fire", len(sweeps.silent))
		}
	}
	if *wantAllFire && hot.fired < hot.attached {
		counts := map[string]int{}
		for _, sp := range hot.silent {
			counts[sp]++
		}
		for sp, n := range counts {
			log.Printf("did not fire in %d rounds: %s", n, sp)
		}
		fail("only %d of %d attached probes fired", hot.fired, hot.attached)
	}
	// Probes on the code that only the workers run cannot fire before the
	// workers start.
	if !workersStarted() {
		fmt.Printf("the target never started its workers (it was still " +
			"computing its reference results): the fraction of probes " +
			"that fired is not checked\n")
	} else if hot.attached < minCounted {
		// A starved target can end a run with a round or two that count,
		// each too short for its code to come round: the fraction of a few
		// probes says nothing.
		fmt.Printf("only %d probes in rounds that count: the fraction of "+
			"probes that fired is not checked\n", hot.attached)
	} else if float64(hot.fired) < *minFired*float64(hot.attached) {
		fail("only %d of %d attached probes fired", hot.fired, hot.attached)
	}
	// A record that does not decode is one that the sink took for another
	// probe's, or a corrupt one.
	if st.decodeErrs > 0 {
		fail("%d decode errors", st.decodeErrs)
	}
	if *wantGCRuns && s.StatRunInGC == 0 {
		fail("no probe ran during a GC cycle")
	}
	if *wantLeaseLost && st.leaseLost == 0 {
		fail("no session lost its lease")
	}
	if *wantSigInProbe && s.StatSigInProbe == 0 {
		fail("no watchdog signal interrupted a probe run or a stub")
	}
	fmt.Println("chaos OK")
}

type counters struct{ hits, aborts, budget, disabled uint64 }

// curSink is the current round's sink, for watchRSS to tell what the agent
// is decoding.
var curSink atomic.Pointer[driver.Sink]

// watchRSS fails the run once the agent's resident memory passes limit
// bytes. It first writes a heap profile to profPath, if set, and the
// goroutines' stacks: the agent's memory grows with what it decodes, and the
// stacks and the probe being decoded say what that is.
func watchRSS(limit int64, profPath string, seed int64) {
	page := int64(os.Getpagesize())
	for range time.Tick(20 * time.Millisecond) {
		b, err := os.ReadFile("/proc/self/statm")
		if err != nil {
			log.Printf("watchRSS: %v", err)
			return
		}
		f := strings.Fields(string(b))
		if len(f) < 2 {
			log.Printf("watchRSS: bad statm %q", b)
			return
		}
		pages, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			log.Printf("watchRSS: bad statm %q", b)
			return
		}
		rss := pages * page
		if rss < limit {
			continue
		}
		decoding := "nothing"
		if k := curSink.Load(); k != nil {
			decoding = k.Decoding()
		}
		log.Printf("the agent's resident memory is %d MiB, over -max-rss-mib "+
			"%d; decoding %s; goroutines:", rss>>20, limit>>20, decoding)
		_ = pprof.Lookup("goroutine").WriteTo(os.Stderr, 2 /* debug */)
		if profPath != "" {
			if f, err := os.Create(profPath); err != nil {
				log.Printf("heap profile: %v", err)
			} else {
				if err := pprof.WriteHeapProfile(f); err != nil {
					log.Printf("heap profile: %v", err)
				}
				_ = f.Close()
				log.Printf("wrote the heap profile to %s", profPath)
			}
		}
		log.Printf("FAIL (seed %d): the agent's resident memory passed "+
			"-max-rss-mib %d", seed, limit>>20)
		os.Exit(1)
	}
}

func stats(s *proto.Shm) counters {
	var hits uint64
	for i := range s.Probes {
		hits += atomic.LoadUint64(&s.Probes[i].Hits)
	}
	return counters{hits, atomic.LoadUint64(&s.StatAbortsFault),
		atomic.LoadUint64(&s.StatAbortsBudget),
		atomic.LoadUint64(&s.StatProbesDisabled)}
}

func (a counters) sub(b counters) counters {
	return counters{a.hits - b.hits, a.aborts - b.aborts, a.budget - b.budget,
		a.disabled - b.disabled}
}

// blame returns the function of specs that err names, if any.
func blame(err error, specs []string) string {
	msg := err.Error()
	for _, sp := range specs {
		fn, _, _ := strings.Cut(sp, "@")
		if strings.HasPrefix(msg, fn+":") || strings.HasPrefix(msg, fn+" (") {
			return fn
		}
	}
	return ""
}

// minRoundCPU is the least CPU time that the target must use, with a
// round's probes on, for the round's silent probes to count. A target
// starved by CONTEND gets a few percent of a CPU: in a round of 50ms, a
// millisecond or two, in which code off its hottest paths does not run.
const minRoundCPU = 100 * time.Millisecond

// targetCPU returns the CPU time that process pid used, in all its threads.
func targetCPU(pid int) (time.Duration, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	// The fields after the command name, which can hold spaces, start
	// with the state (field 3); utime and stime are fields 14 and 15, in
	// clock ticks of 10ms.
	i := bytes.LastIndexByte(b, ')')
	f := strings.Fields(string(b[i+1:]))
	if i < 0 || len(f) < 13 {
		return 0, fmt.Errorf("/proc/%d/stat: %q", pid, b)
	}
	ut, err := strconv.ParseUint(f[11], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("/proc/%d/stat: utime: %v", pid, err)
	}
	stt, err := strconv.ParseUint(f[12], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("/proc/%d/stat: stime: %v", pid, err)
	}
	return time.Duration(ut+stt) * 10 * time.Millisecond, nil
}

// minCounted is the fewest probes, in rounds that count, whose fraction
// that fired (-min-fired) is checked.
const minCounted = 10

// hotSpecs tracks the probe specs that fired: rounds pick most of their
// probes among them, so that the chaos is about code that runs.
type hotSpecs struct {
	list     []string
	known    map[string]bool
	fired    int // Attached probes that fired at least once.
	attached int
	silent   []string // Specs of the attached probes that did not fire.
	// inlined holds the specs of lines inlined from callees, such as a
	// mutex's slow path, which need not run at all.
	inlined map[string]bool
	// logInlined logs the silent probes on them that are left out (in a
	// real program, many of a round's probes are).
	logInlined bool
}

// record adds the specs of the round whose probe fired: a site's hits count
// for the function that contains it, which has one spec per round.
// The probes of a silent function in idle, which did not run to its end
// during the round, and silent probes on lines inlined from callees, are
// left out.
func (h *hotSpecs) record(specs []string, ses *driver.Session, funcs funcTable,
	idle map[string]bool) {
	if h.known == nil {
		h.known = map[string]bool{}
	}
	fired := firedFns(ses, funcs)
	for _, sp := range specs {
		fn, _, _ := strings.Cut(sp, "@")
		if !fired[fn] && idle[fn] {
			log.Printf("silent, but few calls of its workload ended in the round: %s", sp)
			continue
		}
		if !fired[fn] && h.inlined[sp] {
			if h.logInlined {
				log.Printf("silent, but its line is inlined from a callee: %s", sp)
			}
			continue
		}
		h.attached++
		if !fired[fn] {
			h.silent = append(h.silent, sp)
			continue
		}
		h.fired++
		if !h.known[sp] {
			h.known[sp] = true
			h.list = append(h.list, sp)
		}
	}
}

// learn adds the specs of the round whose probe fired to the specs known
// to fire, without counting the round's probes as attached.
func (h *hotSpecs) learn(specs []string, ses *driver.Session, funcs funcTable) {
	if h.known == nil {
		h.known = map[string]bool{}
	}
	fired := firedFns(ses, funcs)
	for _, sp := range specs {
		fn, _, _ := strings.Cut(sp, "@")
		if fired[fn] && !h.known[sp] {
			h.known[sp] = true
			h.list = append(h.list, sp)
		}
	}
}

// checkShared returns an error if, of two probes at the same place, one ran
// often and the other never: the stub runs every probe of its site.
func checkShared(ses *driver.Session) error {
	_, hits := ses.SiteHits()
	for i := range hits {
		j := ses.SharesSite(i)
		if j < 0 || ses.Disabled(i) || ses.Disabled(j) {
			continue
		}
		if (hits[j] >= 50 && hits[i] == 0) || (hits[i] >= 50 && hits[j] == 0) {
			return fmt.Errorf("probes %d and %d share a site, but ran %d "+
				"and %d times (%s; %s)", j, i, hits[j], hits[i],
				slotState(ses, j), slotState(ses, i))
		}
	}
	return nil
}

// slotState describes the runtime's view of probe i, for a failure report.
func slotState(ses *driver.Session, i int) string {
	pr := &ses.C.S.Probes[i]
	return fmt.Sprintf("probe %d: enabled %d, gen %d, inflight %d, "+
		"faults %d, unpatched %v", i, atomic.LoadUint32(&pr.Enabled),
		atomic.LoadUint32(&pr.Gen), atomic.LoadUint32(&pr.Inflight),
		atomic.LoadUint64(&pr.Faults), ses.Unpatched(i))
}

// firedFns returns the functions that contain a site of ses that was hit.
func firedFns(ses *driver.Session, funcs funcTable) map[string]bool {
	fired := map[string]bool{}
	pcs, hits := ses.SiteHits()
	for i, pc := range pcs {
		if hits[i] > 0 {
			fired[funcs.name(pc)] = true
		}
	}
	return fired
}

// allFired reports whether the function of each spec is in fired, other
// than the specs in inlined, whose lines need not run.
func allFired(specs []string, fired, inlined map[string]bool) bool {
	for _, sp := range specs {
		if fn, _, _ := strings.Cut(sp, "@"); !fired[fn] && !inlined[sp] {
			return false
		}
	}
	return true
}

// funcTable finds the function that contains a PC.
type funcTable []elf.Symbol

func newFuncTable(syms []elf.Symbol) funcTable {
	var t funcTable
	for _, s := range syms {
		if elf.ST_TYPE(s.Info) == elf.STT_FUNC && s.Size > 0 {
			t = append(t, s)
		}
	}
	sort.Slice(t, func(i, j int) bool { return t[i].Value < t[j].Value })
	return t
}

// addr returns the address of the function called name, 0 if none.
func (t funcTable) addr(name string) uint64 {
	for _, s := range t {
		if s.Name == name {
			return s.Value
		}
	}
	return 0
}

func (t funcTable) name(pc uint64) string {
	i := sort.Search(len(t), func(i int) bool { return t[i].Value > pc }) - 1
	if i < 0 || pc >= t[i].Value+t[i].Size {
		return ""
	}
	return t[i].Name
}

// pick returns n probe specs on distinct functions not in bad, a fraction
// hotFrac of them from hot when it has any.
func pick(rng *rand.Rand, cands []candidate, bad map[string]string,
	hot []string, n int, lineFrac, hotFrac float64) []string {
	var specs []string
	used := map[string]bool{}
	for tries := 0; len(specs) < n && tries < 20*n; tries++ {
		if len(hot) > 0 && rng.Float64() < hotFrac {
			sp := hot[rng.Intn(len(hot))]
			fn, _, _ := strings.Cut(sp, "@")
			if bad[fn] == "" && !used[fn] {
				used[fn] = true
				specs = append(specs, sp)
			}
			continue
		}
		c := cands[rng.Intn(len(cands))]
		if bad[c.name] != "" || used[c.name] {
			continue
		}
		used[c.name] = true
		if len(c.lines) > 0 && rng.Float64() < lineFrac {
			specs = append(specs, c.name+"@"+c.lines[rng.Intn(len(c.lines))])
		} else {
			specs = append(specs, c.name)
		}
	}
	return specs
}

// sweepSpecs returns specs for the entry and every line of functions of
// cands not in bad, taken in a random order, while they fit in n.
func sweepSpecs(rng *rand.Rand, cands []candidate, bad map[string]string,
	n int) []string {
	var specs []string
	for _, i := range rng.Perm(len(cands)) {
		c := cands[i]
		if bad[c.name] != "" || len(c.lines) == 0 {
			continue
		}
		if len(specs)+1+len(c.lines) > n {
			if len(specs) > 0 {
				break
			}
			continue
		}
		specs = append(specs, c.name)
		for _, l := range c.lines {
			specs = append(specs, c.name+"@"+l)
		}
	}
	return specs
}

// sweepStats checks the line sites of sweep rounds: a line site of the
// function's own source must fire in one of the sweep rounds in which its
// function ran. A line on a branch need not run in every round, and one
// inlined from a callee (a mutex's slow path) need not run at all.
type sweepStats struct {
	rounds, sites int
	inlined       map[uint64]bool
	fired         map[string]bool // function+offset of each line site
	silent        []string        // those that never fired, once
}

func (w *sweepStats) record(ses *driver.Session, funcs funcTable,
	idle map[string]bool) {
	w.rounds++
	if w.fired == nil {
		w.fired = map[string]bool{}
	}
	fired := firedFns(ses, funcs)
	pcs, hits := ses.SiteHits()
	for i, pc := range pcs {
		if !ses.LineSite(i) || w.inlined[pc] {
			continue
		}
		fn := funcs.name(pc)
		key := fmt.Sprintf("%s+%#x", fn, pc-funcs.addr(fn))
		w.sites++
		if hits[i] > 0 {
			w.fired[key] = true
		} else if _, ok := w.fired[key]; !ok && fired[fn] && !idle[fn] &&
			!ses.Disabled(i) {
			w.fired[key] = false
		}
	}
}

// linesFired reports whether each enabled line site of ses in a function
// that fired has fired, other than those inlined from callees.
func (w *sweepStats) linesFired(ses *driver.Session, funcs funcTable) bool {
	fired := firedFns(ses, funcs)
	pcs, hits := ses.SiteHits()
	for i, pc := range pcs {
		if ses.LineSite(i) && !w.inlined[pc] && hits[i] == 0 &&
			!ses.Disabled(i) && fired[funcs.name(pc)] {
			return false
		}
	}
	return true
}

// finish lists the line sites that never fired.
func (w *sweepStats) finish() {
	for key, ok := range w.fired {
		if !ok {
			w.silent = append(w.silent, key)
		}
	}
	sort.Strings(w.silent)
}

// candidates returns the functions whose names start with one of the
// prefixes, with the lines of each other than that of its entry (the
// prologue's).
func candidates(f *elf.File, syms []elf.Symbol, prefixes []string) []candidate {
	var cs []candidate
	excluded := func(name string) bool {
		for _, p := range prefixes {
			if x, ok := strings.CutPrefix(p, "-"); ok && x != "" &&
				strings.HasPrefix(name, x) {
				return true
			}
		}
		return false
	}
	for _, sym := range syms {
		if sym.Size == 0 || strings.HasPrefix(sym.Name, "type:") ||
			excluded(sym.Name) {
			continue
		}
		for _, p := range prefixes {
			if p != "" && !strings.HasPrefix(p, "-") &&
				strings.HasPrefix(sym.Name, p) {
				cs = append(cs, candidate{name: sym.Name})
				break
			}
		}
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].name < cs[j].name })
	byName := map[string]int{}
	for i, c := range cs {
		byName[c.name] = i
	}
	// Function ranges, sorted, to find which one holds a line row.
	type span struct {
		lo, hi uint64
		idx    int
	}
	var spans []span
	for _, sym := range syms {
		if i, ok := byName[sym.Name]; ok {
			spans = append(spans, span{sym.Value, sym.Value + sym.Size, i})
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].lo < spans[j].lo })
	d, err := f.DWARF()
	if err != nil {
		log.Fatal(err)
	}
	entryLine := map[int]int{}
	entryFile := map[int]string{}
	seen := map[int]map[string]bool{}
	r := d.Reader()
	for {
		e, err := r.Next()
		if err != nil {
			log.Fatal(err)
		}
		if e == nil {
			break
		}
		if e.Tag != dwarf.TagCompileUnit {
			r.SkipChildren()
			continue
		}
		lr, err := d.LineReader(e)
		if err != nil || lr == nil {
			continue
		}
		var le dwarf.LineEntry
		for {
			if err := lr.Next(&le); err != nil {
				if !errors.Is(err, io.EOF) {
					log.Fatal(err)
				}
				break
			}
			if !le.IsStmt || le.EndSequence || le.File == nil {
				continue
			}
			k := sort.Search(len(spans), func(i int) bool { return spans[i].hi > le.Address })
			if k == len(spans) || le.Address < spans[k].lo {
				continue
			}
			i := spans[k].idx
			if le.Address == spans[k].lo {
				entryLine[i] = le.Line
				entryFile[i] = le.File.Name
				continue
			}
			loc := fmt.Sprintf("%s:%d", le.File.Name, le.Line)
			if le.File.Name != entryFile[i] {
				if cs[i].inlined == nil {
					cs[i].inlined = map[uint64]bool{}
					cs[i].inlinedLines = map[string]bool{}
				}
				cs[i].inlined[le.Address] = true
				cs[i].inlinedLines[loc] = true
			}
			if seen[i] == nil {
				seen[i] = map[string]bool{}
			}
			if !seen[i][loc] {
				seen[i][loc] = true
				cs[i].lines = append(cs[i].lines, loc)
			}
		}
	}
	for i := range cs {
		suffix := fmt.Sprintf(":%d", entryLine[i])
		cs[i].lines = slicesDelete(cs[i].lines, func(l string) bool {
			return entryLine[i] != 0 && strings.HasSuffix(l, suffix)
		})
		sort.Strings(cs[i].lines)
	}
	return cs
}

func slicesDelete(xs []string, del func(string) bool) []string {
	out := xs[:0]
	for _, x := range xs {
		if !del(x) {
			out = append(out, x)
		}
	}
	return out
}

// text is the executable's program text, to compare with the target's.
type text struct {
	addr uint64
	data []byte
}

func textSegment(f *elf.File, bias uint64) text {
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 {
			data := make([]byte, p.Filesz)
			if _, err := p.ReadAt(data, 0); err != nil {
				log.Fatal(err)
			}
			return text{p.Vaddr + bias, data}
		}
	}
	log.Fatal("no executable segment")
	return text{}
}

// readWord reads the 8 bytes at addr in the memory of process pid.
func readWord(pid int, addr uint64) (uint64, error) {
	mem, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	if err != nil {
		return 0, err
	}
	defer mem.Close()
	var b [8]byte
	if _, err := mem.ReadAt(b[:], int64(addr)); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b[:]), nil
}

// check compares the target's text with the executable's.
func (t text) check(pid int) error {
	mem, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	if err != nil {
		return err
	}
	defer mem.Close()
	live := make([]byte, len(t.data))
	if _, err := mem.ReadAt(live, int64(t.addr)); err != nil {
		return fmt.Errorf("reading the target's text: %w", err)
	}
	if bytes.Equal(live, t.data) {
		return nil
	}
	n, first := 0, -1
	for i := range live {
		if live[i] != t.data[i] {
			if first < 0 {
				first = i
			}
			n++
		}
	}
	return fmt.Errorf("the target's text differs from the executable in %d "+
		"bytes, the first at %#x", n, t.addr+uint64(first))
}

// dumpThreads prints what the kernel says each of the target's threads is
// doing: its name, state, wait channel and, where readable, its system call.
func dumpThreads(pid int) {
	dir := fmt.Sprintf("/proc/%d/task", pid)
	ents, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("threads: %v", err)
		return
	}
	var running []string
	for _, e := range ents {
		read := func(name string) string {
			b, err := os.ReadFile(dir + "/" + e.Name() + "/" + name)
			if err != nil {
				return "?"
			}
			return strings.TrimSpace(string(b))
		}
		stat := read("stat")
		// The name is in parentheses and may hold spaces; the state
		// follows it.
		if i := strings.LastIndexByte(stat, ')'); i >= 0 && i+3 <= len(stat) {
			stat = stat[:i+3]
		}
		sys := read("syscall")
		if f := strings.Fields(sys); len(f) > 3 {
			sys = strings.Join(f[:3], " ") + " ... pc " + f[len(f)-1]
		}
		log.Printf("thread %s: %s wchan %s syscall %s", e.Name(), stat,
			read("wchan"), sys)
		if strings.HasSuffix(stat, " R") {
			running = append(running, e.Name())
		}
	}
	sampleThreads(pid, running)
	askGoroutines(pid)
}

// askGoroutines logs where the target's goroutines in package main are,
// from the dump that testprog writes on SIGPWR (see its dumpOnSignal); a
// target that has no such handler dies of the signal, so only testprog
// gets it.
func askGoroutines(pid int) {
	exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if filepath.Base(exe) != "testprog" {
		return
	}
	name := fmt.Sprintf("%s/testprog-%d-goroutines.txt", os.TempDir(), pid)
	os.Remove(name)
	if err := syscall.Kill(pid, syscall.SIGPWR); err != nil {
		return
	}
	var b []byte
	for i := 0; i < 50 && b == nil; i++ {
		time.Sleep(100 * time.Millisecond)
		b, _ = os.ReadFile(name)
	}
	os.Remove(name)
	if b == nil {
		log.Printf("goroutines: no dump from the target in 5s")
		return
	}
	// Each goroutine in package main, as its header, its top frame and its
	// innermost frame in main, counted by that summary.
	counts := map[string]int{}
	var order []string
	for _, g := range strings.Split(string(b), "\n\n") {
		lines := strings.Split(g, "\n")
		if len(lines) < 2 || !strings.HasPrefix(lines[0], "goroutine ") {
			continue
		}
		state := lines[0]
		if i := strings.IndexByte(state, '['); i >= 0 {
			state = state[i:]
		}
		top := lines[1]
		var inMain string
		for _, l := range lines[1:] {
			if strings.HasPrefix(l, "main.") {
				inMain = l
				break
			}
		}
		if inMain == "" {
			continue
		}
		key := fmt.Sprintf("%s %s ... %s", state, trimArgs(top), trimArgs(inMain))
		if counts[key] == 0 {
			order = append(order, key)
		}
		counts[key]++
	}
	for _, k := range order {
		log.Printf("goroutines: %3d %s", counts[k], k)
	}
}

// trimArgs drops the arguments of a frame line of a goroutine dump.
func trimArgs(frame string) string {
	if i := strings.LastIndexByte(frame, '('); i > 0 {
		return frame[:i]
	}
	return frame
}

// textSyms are the target's function symbols, sorted by address, and
// exeBias the offset of its text in memory: sampleThreads names the pcs it
// finds.
var (
	textSyms []elf.Symbol
	exeBias  uint64
)

// symbolize names the function at the in-memory pc, or the mapping it is in.
func symbolize(pid int, pc uint64) string {
	a := pc - exeBias
	k := sort.Search(len(textSyms), func(i int) bool { return textSyms[i].Value > a })
	if k > 0 {
		if s := textSyms[k-1]; a < s.Value+s.Size {
			return fmt.Sprintf("%s+%#x", s.Name, a-s.Value)
		}
	}
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 5 {
			continue
		}
		var lo, hi uint64
		if _, err := fmt.Sscanf(f[0], "%x-%x", &lo, &hi); err == nil && pc >= lo && pc < hi {
			name := "anonymous"
			if len(f) > 5 {
				name = f[5]
			}
			return fmt.Sprintf("%s %s+%#x", name, f[1], pc-lo)
		}
	}
	return "unmapped"
}

// detachThread detaches from tid, which this thread has seized and which may
// be running. A tracee that stays attached stops at every signal it gets,
// with nothing to resume it: a stop of the world would wait for it forever.
// PTRACE_DETACH needs the tracee stopped, so it is interrupted first; a stop
// for a signal on its way detaches with that signal, which it then gets.
func detachThread(tid int) error {
	const (
		ptraceDetach    = 0x11
		ptraceInterrupt = 0x4207
		eventStop       = 128 // PTRACE_EVENT_STOP
	)
	syscall.Syscall6(syscall.SYS_PTRACE, ptraceInterrupt, uintptr(tid), 0, 0, 0, 0)
	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(tid, &ws, syscall.WALL, nil); err != nil {
		return err
	}
	if !ws.Stopped() {
		return fmt.Errorf("status %#x", ws)
	}
	sig := ws.StopSignal()
	if sig == syscall.SIGTRAP && ws.TrapCause() == eventStop {
		sig = 0
	}
	if _, _, e := syscall.Syscall6(syscall.SYS_PTRACE, ptraceDetach,
		uintptr(tid), 0, uintptr(sig), 0, 0); e != 0 {
		return e
	}
	return nil
}

// sampleThreads logs where the threads tids of pid are, 10 times each 20ms
// apart: a running thread's /proc files do not show its pc. Each sample
// seizes the thread with ptrace, interrupts it, reads its registers and
// detaches, so that between samples the signals it gets reach it as usual.
// A signal it gets meanwhile stops it at that signal's delivery, and that
// pc is logged too.
func sampleThreads(pid int, tids []string) {
	if len(tids) > 4 {
		tids = tids[:4]
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const (
		ptraceSeize     = 0x4206
		ptraceInterrupt = 0x4207
		eventStop       = 128 // PTRACE_EVENT_STOP
	)
	for _, ts := range tids {
		tid, err := strconv.Atoi(ts)
		if err != nil {
			continue
		}
		var samples []string
		for n := 0; n < 10; n++ {
			if n > 0 {
				time.Sleep(20 * time.Millisecond)
			}
			if _, _, e := syscall.Syscall6(syscall.SYS_PTRACE, ptraceSeize,
				uintptr(tid), 0, 0, 0, 0); e != 0 {
				samples = append(samples, fmt.Sprintf("seize: %v", e))
				break
			}
			syscall.Syscall6(syscall.SYS_PTRACE, ptraceInterrupt, uintptr(tid), 0, 0, 0, 0)
			detached := false
			for tries := 0; tries < 100; tries++ {
				var ws syscall.WaitStatus
				if _, err := syscall.Wait4(tid, &ws, syscall.WALL, nil); err != nil {
					samples = append(samples, fmt.Sprintf("wait: %v", err))
					break
				}
				if !ws.Stopped() {
					samples = append(samples, fmt.Sprintf("status %#x", ws))
					break
				}
				var regs syscall.PtraceRegs
				where := "?"
				if err := syscall.PtraceGetRegs(tid, &regs); err == nil {
					pc, sp, lr := regsPC(&regs)
					where = fmt.Sprintf("pc %#x (%s) sp %#x lr %#x (%s)", pc,
						symbolize(pid, pc), sp, lr, symbolize(pid, lr))
				}
				if ws.StopSignal() == syscall.SIGTRAP && ws.TrapCause() == eventStop {
					samples = append(samples, where)
					syscall.PtraceDetach(tid)
					detached = true
					break
				}
				// A signal on its way to the thread: let it go on.
				samples = append(samples, fmt.Sprintf("at %v: %s", ws.StopSignal(), where))
				syscall.PtraceCont(tid, int(ws.StopSignal()))
			}
			if !detached {
				if err := detachThread(tid); err != nil {
					samples = append(samples, fmt.Sprintf("detach: %v", err))
				}
				break
			}
		}
		for _, smp := range samples {
			log.Printf("thread %d: %s", tid, smp)
		}
	}
}

// sameFile reports whether a and b are the same file.
func sameFile(a, b *os.File) bool {
	var sa, sb syscall.Stat_t
	return syscall.Fstat(int(a.Fd()), &sa) == nil &&
		syscall.Fstat(int(b.Fd()), &sb) == nil &&
		sa.Dev == sb.Dev && sa.Ino == sb.Ino
}
