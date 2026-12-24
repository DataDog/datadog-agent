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
	"debug/elf"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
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
	flag.Parse()
	if *pid == 0 {
		log.Fatal("-pid is required")
	}
	t0 := time.Now()
	exe := fmt.Sprintf("/proc/%d/exe", *pid)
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

	c, err := proto.Open(*pid, 5*time.Second)
	if err != nil {
		log.Fatal(err)
	}
	s := c.S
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

	// Decode with dyninst's decoder.
	mm, err := object.OpenMMappingElfFile(exe)
	if err != nil {
		log.Fatal(err)
	}
	table, err := gotype.NewTable(mm)
	if err != nil {
		log.Fatal(err)
	}
	dec, err := decode.NewDecoder(irp, (*decode.GoTypeNameResolver)(table), bootTime())
	if err != nil {
		log.Fatal(err)
	}
	symtab, err := object.OpenGoSymbolTable(exe)
	if err != nil {
		log.Fatal(err)
	}
	sym, err := symbol.NewCachingSymbolicator(symbol.NewGoSymbolicator(&symtab.GoSymbolTable), 1000)
	if err != nil {
		log.Fatal(err)
	}
	missing := missingTypes{}
	perProbe := map[string]int{}
	var events, decodeErrs, bytes int
	shown := map[string]int{}
	handle := func(rec []byte) {
		events++
		bytes += len(rec)
		ev := append([]byte(nil), rec...)
		out, probe, err := dec.Decode(decode.Event{
			EntryOrLine: output.SingleEvent(ev),
			ServiceName: "dnagent",
		}, sym, missing, nil)
		if err != nil {
			decodeErrs++
			if decodeErrs <= 5 {
				log.Printf("decode error: %v", err)
			}
			return
		}
		id := probe.GetID()
		perProbe[id]++
		if shown[id] < *show {
			shown[id]++
			if pcs, err := output.Event(ev).StackPCs(); err == nil {
				log.Printf("%s stack pcs: %#x", id, pcs)
			}
			fmt.Printf("--- snapshot from %s:\n%s\n", id, out)
		}
	}
	deadline := time.Now().Add(*duration)
	for time.Now().Before(deadline) {
		if proto.PollRing(&s.OutRing, s.OutRingData[:], 1<<16, handle) == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	for i, st := range sites {
		s.Probes[i].Enabled = 0
		if _, err := c.Do(proto.OpPatch, st.p.Site, 0, st.p.Site, st.p.Site+uint64(st.p.Len), st.p.Orig); err != nil {
			log.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	proto.PollRing(&s.OutRing, s.OutRingData[:], 1<<20, handle)
	var hits uint64
	for i := range sites {
		hits += s.Probes[i].Hits
	}
	fmt.Printf("hits %d, program runs %d, events %d (%d bytes), decode errors %d, "+
		"ring drops %d, per probe %v, missing types %d, faults in displaced "+
		"instructions %d\n",
		hits, s.StatDNRuns, events, bytes, decodeErrs, s.OutRing.Dropped, perProbe,
		len(missing), s.StatFaultRemaps)
	if decodeErrs > 0 || events == 0 {
		os.Exit(1)
	}
	fmt.Println("dnagent OK")
}
