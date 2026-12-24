// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

// Command dnagent runs Live Debugger probes on a target that has
// libdynpoc.so loaded, without eBPF. It uses dyninst's own pipeline (irgen,
// the stack-machine compiler, the loader's serialization and the decoder);
// the event program (pkg/dyninst/ebpf/event.c) runs natively inside the
// target, called from entry trampolines, and its ring buffer is in shared
// memory.
package main

import (
	"bytes"
	"debug/elf"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/dyninst/compiler"
	"github.com/DataDog/datadog-agent/pkg/dyninst/decode"
	"github.com/DataDog/datadog-agent/pkg/dyninst/gotype"
	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/irgen"
	"github.com/DataDog/datadog-agent/pkg/dyninst/loader"
	"github.com/DataDog/datadog-agent/pkg/dyninst/object"
	"github.com/DataDog/datadog-agent/pkg/dyninst/output"
	"github.com/DataDog/datadog-agent/pkg/dyninst/rcjson"
	"github.com/DataDog/datadog-agent/pkg/dyninst/symbol"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/plan"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/proto"
)

type missingTypes map[string]struct{}

func (m missingTypes) RecordMissingType(t string) { m[t] = struct{}{} }

// probeDefs makes a log probe per spec: a function name for an entry
// probe, or function@file:line for a line probe.
func probeDefs(specs []string, rate float64) ([]ir.ProbeDefinition, error) {
	var defs []ir.ProbeDefinition
	for i, spec := range specs {
		where := map[string]any{"methodName": spec}
		if fn, loc, ok := strings.Cut(spec, "@"); ok {
			file, line, ok := strings.Cut(loc, ":")
			if !ok {
				return nil, fmt.Errorf("line probe %q is not function@file:line", spec)
			}
			where = map[string]any{"methodName": fn, "sourceFile": file, "lines": []string{line}}
		}
		raw, err := json.Marshal(map[string]any{
			"id":              fmt.Sprintf("probe-%d", i),
			"version":         1,
			"type":            "LOG_PROBE",
			"where":           where,
			"captureSnapshot": true,
			"sampling":        map[string]any{"snapshotsPerSecond": rate},
			"template":        "hit " + spec,
			"segments":        []any{map[string]any{"str": "hit " + spec}},
		})
		if err != nil {
			return nil, err
		}
		p, err := rcjson.UnmarshalProbe(raw)
		if err != nil {
			return nil, err
		}
		if err := rcjson.Validate(p); err != nil {
			return nil, err
		}
		defs = append(defs, p)
	}
	return defs, nil
}

// sink decodes events with dyninst's decoder.
type sink struct {
	dec       *decode.Decoder
	sym       *symbol.CachingSymbolicator
	missing   missingTypes
	show      int
	decodeMax int
	shown     map[string]int
	perProbe  map[string]int

	events, decodeErrs, bytes int
}

func newSink(irp *ir.Program, exe string, show, decodeMax int) (*sink, error) {
	mm, err := object.OpenMMappingElfFile(exe)
	if err != nil {
		return nil, err
	}
	table, err := gotype.NewTable(mm)
	if err != nil {
		return nil, err
	}
	dec, err := decode.NewDecoder(irp, (*decode.GoTypeNameResolver)(table), bootTime())
	if err != nil {
		return nil, err
	}
	symtab, err := object.OpenGoSymbolTable(exe)
	if err != nil {
		return nil, err
	}
	sym, err := symbol.NewCachingSymbolicator(symbol.NewGoSymbolicator(&symtab.GoSymbolTable), 1000)
	if err != nil {
		return nil, err
	}
	return &sink{
		dec:       dec,
		sym:       sym,
		missing:   missingTypes{},
		show:      show,
		decodeMax: decodeMax,
		shown:     map[string]int{},
		perProbe:  map[string]int{},
	}, nil
}

func (k *sink) handle(rec []byte) {
	k.events++
	k.bytes += len(rec)
	if k.decodeMax >= 0 && k.events > k.decodeMax {
		return
	}
	ev := append([]byte(nil), rec...)
	out, probe, err := k.dec.Decode(decode.Event{
		EntryOrLine: output.SingleEvent(ev),
		ServiceName: "dnagent",
	}, k.sym, k.missing, nil)
	if err != nil {
		k.decodeErrs++
		if k.decodeErrs <= 5 {
			log.Printf("decode error: %v", err)
		}
		return
	}
	id := probe.GetID()
	k.perProbe[id]++
	if k.shown[id] < k.show {
		k.shown[id]++
		if pcs, err := output.Event(ev).StackPCs(); err == nil {
			log.Printf("%s stack pcs: %#x", id, pcs)
		}
		fmt.Printf("--- snapshot from %s:\n%s\n", id, out)
	}
}

func bootTime() time.Time {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return time.Now().Add(-time.Duration(ts.Nano()))
}

func main() {
	pid := flag.Int("pid", 0, "target pid")
	funcs := flag.String("funcs", "main.probed,main.handle", "comma-separated probes: "+
		"function names for entry probes, function@file:line for line probes (arm64 only)")
	rate := flag.Float64("rate", 1000, "snapshots per second per probe")
	duration := flag.Duration("duration", 5*time.Second, "how long to probe")
	show := flag.Int("show", 2, "snapshots to print per probe")
	noRemap := flag.Bool("no-fault-remap", false, "do not tell the runtime "+
		"where the displaced instructions are, so a fault in one is not "+
		"reported at its original PC (shows that the remapping is needed)")
	inject := flag.String("inject", "none", "test fault isolation: every "+
		"-inject-every-th hit of each probe, the probe run does one of "+
		"segv, hang, lock (segv holding a map or ring lock), ring (segv "+
		"with a ring record reserved), trap, stack (stack overflow)")
	injectEvery := flag.Uint("inject-every", 1000, "see -inject")
	faultLimit := flag.Uint64("fault-limit", 1, "aborted runs after which "+
		"the runtime disables a probe")
	runBudget := flag.Duration("run-budget", 0, "how long a probe run may "+
		"take before the watchdog aborts it (0: the runtime's default, 20ms)")
	expectCopyFaults := flag.Bool("expect-copy-faults", false, "fail unless "+
		"the program read a bad address (with testprog -bad-pointers)")
	lease := flag.Duration("lease", 2*time.Second, "the runtime removes the "+
		"probes if the agent's heartbeat stops for this long (0: never)")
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
	flag.Parse()
	if *pid == 0 {
		log.Fatal("-pid is required")
	}
	injectMode, ok := proto.InjectByName[*inject]
	if !ok {
		log.Fatalf("unknown -inject %q", *inject)
	}
	t0 := time.Now()
	exe := fmt.Sprintf("/proc/%d/exe", *pid)
	if *inspect {
		c, err := proto.Open(*pid, 5*time.Second)
		if err != nil {
			log.Fatal(err)
		}
		if !inspectTarget(c, *pid, exe) {
			os.Exit(1)
		}
		fmt.Println("inspect OK")
		return
	}
	bin, err := binfo.Open(*pid)
	if err != nil {
		log.Fatal(err)
	}
	amd64 := bin.Arch == elf.EM_X86_64

	// Compile the probes with dyninst's pipeline. Return probes and the
	// runtime.recovery probe need patch sites other than function entries,
	// which the runtime does not support yet.
	defs, err := probeDefs(strings.Split(*funcs, ","), *rate)
	if err != nil {
		log.Fatal(err)
	}
	obj, err := object.OpenElfFileWithDwarf(exe)
	if err != nil {
		log.Fatal(err)
	}
	irp, err := irgen.GenerateIR(1, obj, defs,
		irgen.WithSkipReturnEvents(true),
		irgen.WithSkipRuntimeRecoveryProbe(true),
	)
	if err != nil {
		log.Fatal(err)
	}
	for _, is := range irp.Issues {
		log.Printf("probe issue: %+v", is)
	}
	smp, err := compiler.GenerateProgram(irp)
	if err != nil {
		log.Fatal(err)
	}
	np, err := loader.SerializeNative(smp)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("compiled %d probes: %d vars, %d maps, %d attach points (%v)",
		len(irp.Probes), len(np.Vars), len(np.Maps), len(np.AttachPoints), time.Since(t0))
	// The injection points of line probes.
	linePCs := map[uint64]bool{}
	for _, pr := range irp.Probes {
		if _, ok := pr.GetWhere().(ir.LineWhere); !ok {
			continue
		}
		for _, inst := range pr.Instances {
			for _, ev := range inst.Events {
				for _, ip := range ev.InjectionPoints {
					linePCs[ip.PC] = true
				}
			}
		}
	}

	k, err := newSink(irp, exe, *show, *decodeMax)
	if err != nil {
		log.Fatal(err)
	}
	if *ebpfMode {
		if !runEBPF(smp, *pid, *bpfDir, *duration, k) {
			os.Exit(1)
		}
		return
	}

	c, err := proto.Open(*pid, 5*time.Second)
	if err != nil {
		log.Fatal(err)
	}
	s := c.S
	// A previous agent may have died with probes installed: take over by
	// removing them.
	if n, err := c.Do(proto.OpReset, 0, 0, 0, 0, nil); err != nil {
		log.Fatal(err)
	} else if n > 0 {
		log.Printf("removed %d sites left by a previous agent", n)
	}
	// Records the previous agent left unread came from its program, which
	// this agent cannot decode.
	for _, r := range []*proto.BRing{&s.OutRing, &s.DropRing} {
		atomic.StoreUint64(&r.Cons, atomic.LoadUint64(&r.Prod))
	}
	stopLease := func() {}
	if *lease > 0 {
		stopLease = c.StartLease(*lease)
	}
	s.FaultLimit = *faultLimit
	s.RunBudgetNs = uint64(*runBudget)
	s.OffGM, s.OffMG0 = bin.Offsets.GM, bin.Offsets.MG0
	s.OffGSchedSP, s.OffGStackHi = bin.Offsets.GSchedSP, bin.Offsets.GStackHi
	s.OffGGoid, s.OffMProcid = bin.Offsets.GGoid, bin.Offsets.MProcid
	if _, err := c.Do(proto.OpConfig, 0, 0, 0, 0, nil); err != nil {
		log.Fatal(err)
	}
	name := func(n string) []byte {
		b := make([]byte, proto.DNNameMax)
		copy(b, n)
		return b
	}
	for n, v := range np.Vars {
		if _, err := c.Do(proto.OpDNVar, 0, v, 0, 0, name(n)); err != nil {
			log.Fatalf("var %s: %v", n, err)
		}
	}
	var mapBytes int
	for _, m := range np.Maps {
		if _, err := c.Do(proto.OpDNMap, 0, uint64(m.ValueSize), uint64(m.MaxEntries), 0, name(m.Name)); err != nil {
			log.Fatalf("map %s: %v", m.Name, err)
		}
		const chunk = proto.CmdData - proto.DNNameMax
		for off := 0; off < len(m.Data); off += chunk {
			end := min(off+chunk, len(m.Data))
			if _, err := c.Do(proto.OpDNMapWrite, uint64(off), 0, 0, 0,
				append(name(m.Name), m.Data[off:end]...)); err != nil {
				log.Fatalf("map %s write: %v", m.Name, err)
			}
		}
		mapBytes += len(m.Data)
	}
	log.Printf("program loaded into the runtime: %d bytes of map data", mapBytes)

	// One entry trampoline per attach point.
	type site struct {
		p     *plan.Plan
		patch []byte
	}
	var sites []site
	for i, ap := range np.AttachPoints {
		fn, err := bin.FuncAt(ap.PC)
		if err != nil {
			log.Fatal(err)
		}
		f, err := bin.LookupFuncCode(fn)
		if err != nil {
			log.Fatal(err)
		}
		var p *plan.Plan
		var fx *plan.Effects
		if linePCs[ap.PC] {
			// The probe runs at the line's PC itself, so the program sees
			// the registers and stack as they are: no prologue to emulate.
			if amd64 {
				log.Fatalf("%s (attach pc %#x): line probes are arm64-only", fn, ap.PC)
			}
			p, err = plan.ARM64At(f.Addr, f.Code, ap.PC)
			fx = &plan.Effects{}
		} else if amd64 {
			p, err = plan.AMD64(f.Addr, f.Code, f.UnsafePoints)
			if err == nil {
				fx, err = plan.PrologueAMD64(f.Addr, f.Code, p.HandlerPC(true), ap.PC)
			}
		} else {
			p, err = plan.ARM64(f.Addr, f.Code)
			if err == nil {
				fx, err = plan.PrologueARM64(f.Addr, f.Code, p.HandlerPC(false), ap.PC)
			}
		}
		if err != nil {
			log.Fatalf("%s (attach pc %#x): %v", fn, ap.PC, err)
		}
		log.Printf("%s: entry %#x, patch site %#x, injection pc %#x (+%d), "+
			"prologue effects %+v", fn, f.Addr, p.Site, ap.PC, ap.PC-f.Addr, *fx)
		pr := &s.Probes[i]
		*pr = proto.Probe{}
		pr.TestInject, pr.TestEvery = injectMode, uint32(*injectEvery)
		pr.Mode = proto.ModeDyninst
		pr.Cookie = ap.Cookie
		pr.InjectPC = ap.PC
		pr.SPDelta = fx.SPDelta
		pr.FPOff = fx.FPOff
		pr.FPSet = 0
		if fx.FPSet {
			pr.FPSet = 1
		}
		pr.NStores = uint32(len(fx.Stores))
		for j, st := range fx.Stores {
			pr.Stores[j] = proto.FXStore{SPOff: st.SPOff, Reg: uint32(st.Reg)}
		}
		tramp, err := c.Do(proto.OpAllocNear, p.Site, 4096, 0, 0, nil)
		if err != nil {
			log.Fatal(err)
		}
		var stub, patch []byte
		if amd64 {
			stub, err = p.StubAMD64(tramp, s.CommonAddr, uint32(i))
			if err == nil {
				patch, err = p.PatchAMD64(tramp)
			}
		} else {
			stub, err = p.StubARM64(tramp, s.CommonAddr, uint32(i))
			if err == nil {
				patch, err = p.PatchARM64(tramp)
			}
		}
		if err != nil {
			log.Fatal(err)
		}
		if _, err := c.Do(proto.OpWrite, tramp, 0, 0, 0, stub); err != nil {
			log.Fatal(err)
		}
		if !amd64 && !*noRemap {
			pr.RelocPC, pr.OrigPC = p.DisplacedARM64(tramp), p.Site
		}
		pr.Enabled = 1
		if _, err := c.Do(proto.OpPatch, p.Site, 0, p.Site, p.Site+uint64(p.Len), patch); err != nil {
			log.Fatal(err)
		}
		sites = append(sites, site{p, patch})
	}
	log.Printf("attached in %v", time.Since(t0))
	if *crashAfter > 0 {
		go func() {
			time.Sleep(*crashAfter)
			log.Printf("crashing (SIGKILL) with %d probes installed", len(sites))
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		}()
	}

	handle := k.handle
	// The runtime disables a probe whose runs keep faulting; its site is
	// then unpatched here.
	unpatched := make([]bool, len(sites))
	unpatchDisabled := func() {
		for i, st := range sites {
			pr := &s.Probes[i]
			if unpatched[i] || atomic.LoadUint32(&pr.Disabled) == 0 {
				continue
			}
			log.Printf("probe %d disabled by the runtime after %d aborted runs "+
				"(last: signal %d at pc %#x, address %#x): unpatching", i,
				atomic.LoadUint64(&pr.Faults), pr.LastSig, pr.LastPC, pr.LastAddr)
			if _, err := c.Do(proto.OpPatch, st.p.Site, 0, st.p.Site,
				st.p.Site+uint64(st.p.Len), st.p.Orig); err != nil {
				log.Fatal(err)
			}
			unpatched[i] = true
		}
	}
	deadline := time.Now().Add(*duration)
	for time.Now().Before(deadline) {
		unpatchDisabled()
		if proto.PollRing(&s.OutRing, s.OutRingData[:], 1<<16, handle) == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	unpatchDisabled()
	for i, st := range sites {
		if unpatched[i] {
			continue
		}
		s.Probes[i].Enabled = 0
		if _, err := c.Do(proto.OpPatch, st.p.Site, 0, st.p.Site, st.p.Site+uint64(st.p.Len), st.p.Orig); err != nil {
			log.Fatal(err)
		}
	}
	stopLease()
	time.Sleep(50 * time.Millisecond)
	proto.PollRing(&s.OutRing, s.OutRingData[:], 1<<20, handle)
	var hits uint64
	var faults []uint64
	for i := range sites {
		hits += s.Probes[i].Hits
		faults = append(faults, s.Probes[i].Faults)
	}
	fmt.Printf("hits %d, program runs %d, events %d (%d bytes), decode errors %d, "+
		"ring drops %d, per probe %v, missing types %d, faults in displaced "+
		"instructions %d\n",
		hits, s.StatDNRuns, k.events, k.bytes, k.decodeErrs, s.OutRing.Dropped,
		k.perProbe, len(k.missing), s.StatFaultRemaps)
	aborts := s.StatAbortsFault + s.StatAbortsBudget
	fmt.Printf("aborted runs: %d by faults, %d over budget (watchdog signals "+
		"%d); per probe %v; probes disabled by the runtime %d; reads of bad "+
		"addresses %d\n",
		s.StatAbortsFault, s.StatAbortsBudget, s.StatWatchdogSignals, faults,
		s.StatProbesDisabled, s.StatCopyFaults)
	// dyninst's decoder rejects a snapshot whose captured pointers lead to
	// an unreadable address ("root data item marked as a failed read"), with
	// eBPF as well, so those runs tolerate decode errors.
	failed := (k.decodeErrs > 0 && !*expectCopyFaults) || k.events == 0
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
// active site does not. It returns whether every site checked out.
func inspectTarget(c *proto.Client, pid int, exe string) bool {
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
		live := make([]byte, st.Len)
		if _, err := mem.ReadAt(live, int64(st.Addr)); err != nil {
			log.Fatal(err)
		}
		file := make([]byte, st.Len)
		for _, p := range f.Progs {
			if p.Type == elf.PT_LOAD && st.Addr >= p.Vaddr &&
				st.Addr+uint64(st.Len) <= p.Vaddr+p.Filesz {
				if _, err := p.ReadAt(file, int64(st.Addr-p.Vaddr)); err != nil {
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
		if atomic.LoadUint64(&s.Probes[i].Enabled) != 0 {
			enabled++
		}
	}
	fmt.Printf("lease %v, lease expiries %d, sites restored %d, enabled "+
		"probes %d, handler calls %d\n", time.Duration(s.LeaseNs),
		s.StatLeaseExpiries, s.StatSitesRestored, enabled, s.StatHandlerCalls)
	return ok
}
