// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

// Command dnagent runs Live Debugger probes on a target that has
// libdynpoc.so loaded, without eBPF. It listens on a Unix socket for the
// target to hand its runtime over (package handoff), as the agent does,
// and probes the first target that does. It uses dyninst's own pipeline (irgen,
// the stack-machine compiler, the loader's serialization and the decoder);
// the event program (pkg/dyninst/ebpf/event.c) runs natively inside the
// target, called from entry trampolines, and its ring buffer is in shared
// memory.
package main

import (
	"bytes"
	"debug/elf"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/DataDog/datadog-agent/pkg/dyninst/output"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/driver"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/plan"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/proto"
)

func main() {
	listen := flag.String("listen", "", "Unix socket to take the target's "+
		"runtime on")
	pid := flag.Int("pid", 0, "for -ebpf: the target pid")
	funcs := flag.String("funcs", "main.probed,main.handle,main.scaled", "comma-separated probes: "+
		"function names for entry probes, function@file:line for line probes")
	linePatch := flag.String("line-patch", "auto", "how amd64 line probes "+
		"patch their site: jmp (only where a safe region exists), int3, or "+
		"auto (jmp where it is safe, int3 elsewhere)")
	rate := flag.Float64("rate", 1000, "snapshots per second per probe")
	duration := flag.Duration("duration", 5*time.Second, "how long to probe")
	show := flag.Int("show", 2, "snapshots to print per probe")
	noRemap := flag.Bool("no-fault-remap", false, "do not tell the runtime "+
		"where the displaced instructions are, so a fault in one is not "+
		"reported at its original PC (shows that the remapping is needed)")
	inject := flag.String("inject", "none", "test fault isolation: every "+
		"-inject-every-th hit of each probe, the probe run does one of "+
		"segv, hang, lock (segv holding a map or ring lock), ring (segv "+
		"with a ring record reserved), ring-committed (segv right after a "+
		"ring record is committed), trap, stack (stack overflow)")
	injectEvery := flag.Uint("inject-every", 1000, "see -inject")
	faultLimit := flag.Uint64("fault-limit", 1, "aborted runs after which "+
		"the runtime disables a probe")
	runBudget := flag.Duration("run-budget", 0, "how long a probe run may "+
		"take before the watchdog aborts it (0: the runtime's default, 20ms)")
	expectCopyFaults := flag.Bool("expect-copy-faults", false, "fail unless "+
		"the program read a bad address (with testprog -bad-pointers)")
	lease := flag.Duration("lease", 2*time.Second, "the runtime removes the "+
		"probes if the agent sends nothing for this long (0: never)")
	crashAfter := flag.Duration("crash-after", 0, "test: SIGKILL the agent "+
		"this long after attaching")
	inspect := flag.Bool("inspect", false, "only report the runtime's "+
		"patched sites, comparing the live text with the binary (reads "+
		"/proc/<pid>/mem, which needs ptrace access), and its fault and "+
		"lease counters")
	ebpfMode := flag.Bool("ebpf", false, "run the probes with dyninst's eBPF "+
		"loader and uprobes instead of the runtime, for comparison (needs "+
		"root; the target needs no runtime)")
	bpfDir := flag.String("bpf-dir", "", "for -ebpf: the directory holding "+
		"co-re/dyninst_event.o")
	decodeMax := flag.Int("decode", -1, "decode at most this many events "+
		"and only count the rest (negative: decode all)")
	toggle := flag.Duration("toggle-interval", 0, "if not 0, remove and "+
		"restore every probe's patch with this period, to stress the patching")
	flag.Parse()
	if *ebpfMode == (*pid == 0) || *ebpfMode == (*listen != "") {
		log.Fatal("-ebpf takes -pid; otherwise -listen is required")
	}
	injectMode, ok := proto.InjectByName[*inject]
	if !ok {
		log.Fatalf("unknown -inject %q", *inject)
	}
	var c *proto.Client
	var conn *handoff.Conn
	var exe string
	var bias uint64
	if *ebpfMode {
		exe = fmt.Sprintf("/proc/%d/exe", *pid)
	} else {
		l, err := handoff.Listen(*listen)
		if err != nil {
			log.Fatal(err)
		}
		conn, err = l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		_ = l.Close()
		// Also keeps the executable's descriptor from being collected.
		defer conn.Close()
		log.Printf("pid %d handed over its runtime", conn.PID)
		*pid, exe = conn.PID, conn.ExePath()
		open := driver.Open
		if *inspect {
			// The target's sites are reported as they are, not reset.
			open = proto.Open
		}
		if c, err = open(int(conn.Shm.Fd()), conn.Requests()); err != nil {
			log.Fatal(err)
		}
		bias = c.S.ExeBias
	}
	t0 := time.Now()
	if *inspect {
		if !inspectTarget(c, *pid, exe, c.S.ExeBias) {
			os.Exit(1)
		}
		fmt.Println("inspect OK")
		return
	}
	defs, err := driver.ProbeDefs(strings.Split(*funcs, ","), *rate)
	if err != nil {
		log.Fatal(err)
	}
	cp, err := driver.Compile(exe, bias, defs)
	if err != nil {
		log.Fatal(err)
	}
	np := cp.Native
	log.Printf("compiled %d probes: %d vars, %d maps, %d attach points (%v: %v)",
		len(cp.IR.Probes), len(np.Vars), len(np.Maps), len(np.AttachPoints),
		time.Since(t0), cp.Times)

	k, err := driver.NewSink(cp.IR, exe, "dnagent")
	if err != nil {
		log.Fatal(err)
	}
	k.DecodeMax = *decodeMax
	shown := map[string]int{}
	k.Out = func(id string, ev, out []byte) {
		if shown[id] >= *show {
			return
		}
		shown[id]++
		if pcs, err := output.Event(ev).StackPCs(); err == nil {
			log.Printf("%s stack pcs: %#x", id, pcs)
		}
		fmt.Printf("--- snapshot from %s:\n%s\n", id, out)
	}
	if *ebpfMode {
		if !runEBPF(cp.Program, *pid, *bpfDir, *duration, k) {
			os.Exit(1)
		}
		return
	}

	s := c.S
	lp, err := plan.ParseAMD64Patch(*linePatch)
	if err != nil {
		log.Fatal(err)
	}
	ses, err := driver.Attach(c, cp, driver.Options{
		FaultLimit:   *faultLimit,
		RunBudget:    *runBudget,
		Lease:        *lease,
		Inject:       injectMode,
		InjectEvery:  uint32(*injectEvery),
		NoFaultRemap: *noRemap,
		LinePatch:    lp,
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("attached in %v (%v)", time.Since(t0), ses.Times)
	if *crashAfter > 0 {
		go func() {
			time.Sleep(*crashAfter)
			log.Printf("crashing (SIGKILL) with %d probes installed", ses.Sites())
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}()
	}

	ses.OnDrop = k.HandleDrop
	deadline := time.Now().Add(*duration)
	toggles, on := 0, true
	var slowest time.Duration
	nextToggle := time.Now().Add(*toggle)
	for time.Now().Before(deadline) {
		n, err := ses.Poll(1<<16, k.Handle)
		if err != nil {
			log.Fatal(err)
		}
		if *toggle > 0 && time.Now().After(nextToggle) {
			on = !on
			st := time.Now()
			if err := ses.Toggle(on); err != nil {
				log.Fatalf("toggle (on=%v): %v", on, err)
			}
			slowest = max(slowest, time.Since(st))
			toggles++
			nextToggle = time.Now().Add(*toggle)
		} else if n == 0 {
			sleep := time.Millisecond
			if *toggle > 0 {
				sleep = min(sleep, 200*time.Microsecond)
			}
			time.Sleep(sleep)
		}
	}
	if err := ses.Detach(k.Handle); err != nil {
		log.Fatal(err)
	}
	k.Flush()
	st := ses.Stats()
	hits, faults := st.Hits, st.Faults
	fmt.Printf("hits %d, program runs %d, events %d (%d bytes), decode errors %d, "+
		"ring drops %d, per probe %v, missing types %d, faults in displaced "+
		"instructions %d, int3 hits %d\n",
		hits, s.StatDNRuns, k.Events, k.Bytes, k.DecodeErrs, s.OutRing.Dropped,
		k.PerProbe, len(k.Missing), s.StatFaultRemaps, s.StatTrapHits)
	fmt.Printf("calls %d, with a return %d, unwound by a panic %d; drop "+
		"notifications %v; events by pairing %v\n", k.Calls, k.Returns,
		k.PanicUnwound, k.Drops, k.Pairing)
	fmt.Printf("stop-the-world: rounds %d, last %v, max %v (longest wait "+
		"%v), over 10ms %d; toggles %d, slowest %v\n", s.StatSTWRounds,
		time.Duration(s.StatSTWLastNs), time.Duration(s.StatSTWMaxNs),
		time.Duration(s.StatSTWWaitMaxNs), s.StatSTWOver10ms, toggles, slowest)
	aborts := s.StatAbortsFault + s.StatAbortsBudget
	fmt.Printf("aborted runs: %d by faults, %d over budget (watchdog signals "+
		"%d); per probe %v; probes disabled by the runtime %d; reads of bad "+
		"addresses %d\n",
		s.StatAbortsFault, s.StatAbortsBudget, s.StatWatchdogSignals, faults,
		s.StatProbesDisabled, s.StatCopyFaults)
	// dyninst's decoder rejects a snapshot whose captured pointers lead to
	// an unreadable address ("root data item marked as a failed read"), with
	// eBPF as well, so those runs tolerate decode errors.
	failed := (k.DecodeErrs > 0 && !*expectCopyFaults) || k.Events == 0
	if cons, prod := atomic.LoadUint64(&s.OutRing.Cons), atomic.LoadUint64(&s.OutRing.Prod); cons != prod {
		// Every probe is removed and the ring was drained: a record that is
		// still busy was abandoned, and the consumer can never pass it.
		log.Printf("ring consumer stuck at %d of %d", cons, prod)
		failed = true
	}
	if *expectCopyFaults && s.StatCopyFaults == 0 {
		log.Print("no reads of bad addresses")
		failed = true
	}
	switch {
	case injectMode == proto.InjectNone && aborts > 0:
		log.Print("runs were aborted without injection")
		failed = true
	case injectMode != proto.InjectNone && aborts == 0:
		log.Print("no aborted runs despite injection")
		failed = true
	case injectMode != proto.InjectHang && s.StatAbortsBudget > 0:
		// A lock an aborted run failed to release shows up as runs
		// spinning until the watchdog stops them.
		log.Print("runs went over budget")
		failed = true
	}
	if failed {
		os.Exit(1)
	}
	fmt.Println("dnagent OK")
}

// inspectTarget reports the sites the runtime has patched, checking that
// the live text of each restored site matches the binary and that of each
// active site does not. It returns whether every site checked out. bias is
// the executable's load bias: a site's address is its file address plus
// bias.
func inspectTarget(c *proto.Client, pid int, exe string, bias uint64) bool {
	s := c.S
	f, err := elf.Open(exe)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	mem, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	if err != nil {
		log.Fatal(err)
	}
	defer mem.Close()
	ok := true
	for i := 0; i < int(atomic.LoadUint32(&s.NSites)); i++ {
		st := s.Sites[i]
		st.Active = atomic.LoadUint32(&s.Sites[i].Active)
		live := make([]byte, st.Len)
		if _, err := mem.ReadAt(live, int64(st.Addr)); err != nil {
			log.Fatal(err)
		}
		file := make([]byte, st.Len)
		va := st.Addr - bias
		for _, p := range f.Progs {
			if p.Type == elf.PT_LOAD && va >= p.Vaddr &&
				va+uint64(st.Len) <= p.Vaddr+p.Filesz {
				if _, err := p.ReadAt(file, int64(va-p.Vaddr)); err != nil {
					log.Fatal(err)
				}
			}
		}
		same := bytes.Equal(live, file)
		state, cmp := "restored", "matches"
		if st.Active != 0 {
			state = "patched"
		}
		if !same {
			cmp = "differs from"
		}
		fmt.Printf("site %#x (%d bytes): %s, live text %s the binary\n",
			st.Addr, st.Len, state, cmp)
		if same == (st.Active != 0) {
			ok = false
		}
	}
	enabled := 0
	for i := range s.Probes {
		if atomic.LoadUint32(&s.Probes[i].Enabled) != 0 {
			enabled++
		}
	}
	fmt.Printf("lease expiries %d, resets when a connection ended %d, sites "+
		"restored %d, enabled probes %d, handler calls %d\n",
		s.StatLeaseExpiries, s.StatClosedResets, s.StatSitesRestored, enabled,
		s.StatHandlerCalls)
	return ok
}
