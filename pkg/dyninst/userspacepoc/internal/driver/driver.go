// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

// Package driver compiles Live Debugger probes with dyninst's pipeline and
// installs them through the runtime of one process: it is what an agent
// does, in a separate process (cmd/dnagent) or in the target itself.
package driver

import (
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/DataDog/datadog-agent/pkg/dyninst/compiler"
	"github.com/DataDog/datadog-agent/pkg/dyninst/gotype"
	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/irgen"
	"github.com/DataDog/datadog-agent/pkg/dyninst/loader"
	"github.com/DataDog/datadog-agent/pkg/dyninst/object"
	"github.com/DataDog/datadog-agent/pkg/dyninst/rcjson"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/plan"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/proto"
)

// ProbeDefs makes a log probe per spec: a function name for an entry
// probe, or function@file:line for a line probe.
func ProbeDefs(specs []string, rate float64) ([]ir.ProbeDefinition, error) {
	return ProbeDefsDepth(specs, rate, -1 /* depth */)
}

// ProbeDefsDepth is ProbeDefs with the snapshots' maximum reference depth;
// a negative depth leaves it unset, which follows pointers as far as the
// event's size allows.
func ProbeDefsDepth(specs []string, rate float64, depth int) ([]ir.ProbeDefinition, error) {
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
		def := map[string]any{
			"id":              fmt.Sprintf("probe-%d", i),
			"version":         1,
			"type":            "LOG_PROBE",
			"where":           where,
			"captureSnapshot": true,
			"sampling":        map[string]any{"snapshotsPerSecond": rate},
			"template":        "hit " + spec,
			"segments":        []any{map[string]any{"str": "hit " + spec}},
		}
		if depth >= 0 {
			def["capture"] = map[string]any{"maxReferenceDepth": depth}
		}
		raw, err := json.Marshal(def)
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

// Timings are the durations of the steps of an install, in order.
type Timings []Timing

// Timing is the duration of one step.
type Timing struct {
	Step string
	D    time.Duration
}

// Mark records the time since *t0 as step, and resets *t0.
func (ts *Timings) Mark(step string, t0 *time.Time) {
	now := time.Now()
	*ts = append(*ts, Timing{step, now.Sub(*t0)})
	*t0 = now
}

func (ts Timings) String() string {
	var b strings.Builder
	for i, t := range ts {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s %v", t.Step, t.D.Round(time.Millisecond))
	}
	return b.String()
}

// Target is the executable of a process, read once for every compile of
// probes for it, since the executable does not change for the life of the
// process. It is safe for concurrent use.
type Target struct {
	Exe string
	Bin *binfo.Binary
	// Times are the durations of OpenTarget's steps.
	Times Timings

	obj    *object.ElfFileWithDwarf
	mm     *object.MMappingElfFile
	types  *gotype.Table
	symtab *object.GoSymbolTable
}

// OpenTarget reads the executable of a running process, at exe (a
// /proc/self/fd link to the descriptor the process passed, say) and loaded
// with the given bias: its symbols, DWARF, type table and symbol table.
func OpenTarget(exe string, bias uint64) (_ *Target, retErr error) {
	t := &Target{Exe: exe}
	defer func() {
		if retErr != nil {
			_ = t.Close()
		}
	}()
	t0 := time.Now()
	var err error
	if t.Bin, err = binfo.Open(exe, bias); err != nil {
		return nil, err
	}
	t.Times.Mark("binfo", &t0)
	if t.obj, err = object.OpenElfFileWithDwarf(t.Exe); err != nil {
		return nil, err
	}
	t.Times.Mark("open dwarf", &t0)
	if t.mm, err = object.OpenMMappingElfFile(t.Exe); err != nil {
		return nil, err
	}
	if t.types, err = gotype.NewTable(t.mm); err != nil {
		return nil, err
	}
	if t.symtab, err = object.OpenGoSymbolTable(t.Exe); err != nil {
		return nil, err
	}
	t.Times.Mark("types", &t0)
	return t, nil
}

// Close releases the target's mappings of the executable. Nothing compiled
// for it can be used afterwards.
func (t *Target) Close() error {
	var errs []error
	if t.symtab != nil {
		errs = append(errs, t.symtab.Close())
	}
	if t.mm != nil {
		errs = append(errs, t.mm.Close())
	}
	if t.obj != nil {
		errs = append(errs, t.obj.Close())
	}
	if t.Bin != nil {
		errs = append(errs, t.Bin.Close())
	}
	return errors.Join(errs...)
}

// Compiled is a set of probes compiled for one process.
type Compiled struct {
	// Times are the durations of the compile's steps.
	Times   Timings
	Target  *Target
	Exe     string
	Bin     *binfo.Binary
	IR      *ir.Program
	Program compiler.Program
	Native  *loader.NativeProgram
	// atPCs holds the injection points where the probe runs before the
	// instruction at the PC, with nothing to emulate: those of line and
	// return events, and the entries of inlined copies, by kind.
	atPCs map[uint64]string
}

// Compile compiles the probes for a running executable (see OpenTarget) with
// dyninst's pipeline. It reads the executable each time: a program that
// compiles more than once should open a Target and compile with it.
func Compile(exe string, bias uint64, defs []ir.ProbeDefinition) (*Compiled, error) {
	t, err := OpenTarget(exe, bias)
	if err != nil {
		return nil, err
	}
	cp, err := t.Compile(defs)
	if err != nil {
		return nil, err
	}
	cp.Times = append(slices.Clone(t.Times), cp.Times...)
	return cp, nil
}

// Compile compiles the probes for the target with dyninst's pipeline.
func (t *Target) Compile(defs []ir.ProbeDefinition) (*Compiled, error) {
	var ts Timings
	t0 := time.Now()
	irp, err := irgen.GenerateIR(1, t.obj, defs)
	if err != nil {
		return nil, err
	}
	ts.Mark("irgen", &t0)
	for _, is := range irp.Issues {
		log.Printf("probe issue: %+v", is)
	}
	smp, err := compiler.GenerateProgram(irp)
	if err != nil {
		return nil, err
	}
	ts.Mark("compile", &t0)
	np, err := loader.SerializeNative(smp)
	if err != nil {
		return nil, err
	}
	ts.Mark("serialize", &t0)
	atPCs := map[uint64]string{}
	for _, pr := range irp.Probes {
		_, line := pr.GetWhere().(ir.LineWhere)
		for _, inst := range pr.Instances {
			for _, ev := range inst.Events {
				for _, ip := range ev.InjectionPoints {
					switch {
					case ev.Kind == ir.EventKindReturn:
						atPCs[ip.PC] = "return"
					case line:
						atPCs[ip.PC] = "line"
					case ip.NoReturnReason == ir.NoReturnReasonInlined:
						// The copy has no prologue of its own, and the
						// enclosing function's code before it may call:
						// the probe runs at the copy's first instruction.
						atPCs[ip.PC] = "inlined"
					}
				}
			}
		}
	}
	return &Compiled{
		Times: ts, Target: t,
		Exe: t.Exe, Bin: t.Bin, IR: irp, Program: smp, Native: np,
		atPCs: atPCs,
	}, nil
}

// Options configure the runtime for a session.
type Options struct {
	// FaultLimit is the number of aborted runs after which the runtime
	// disables a probe.
	FaultLimit uint64
	// RunBudget is how long a probe run may take before the watchdog aborts
	// it (0: the runtime's default).
	RunBudget time.Duration
	// Lease, if not 0, makes the runtime remove the probes when the
	// session's heartbeat stops for this long.
	Lease time.Duration
	// Inject and InjectEvery make every InjectEvery-th run of each probe
	// misbehave (proto.Inject*), to test fault isolation.
	Inject      uint32
	InjectEvery uint32
	// NoFaultRemap does not tell the runtime where the displaced
	// instructions are, so that a fault in one is not reported at its
	// original PC.
	NoFaultRemap bool
	// LinePatch says how amd64 line probes may patch their site.
	LinePatch plan.AMD64Patch
}

type site struct {
	p     *plan.Plan
	patch []byte
	// entry is set for the site of an entry event.
	entry bool
	// stub is the address of the site's stub in trampoline memory.
	stub uint64
	// pc is the attach point's PC.
	pc uint64
	// line is set for the site of a line probe.
	line bool
	// alias is the index of the site whose patch and stub this probe
	// shares, being at the same place, or -1: the runtime runs the probes
	// of a site in turn (see dynpoc_probe.next).
	alias int
	// probe is the id of the Live Debugger probe the attach point belongs
	// to. The sites of one probe change in one stop of the world (see
	// Session.apply).
	probe uint32
}

// Session is a set of probes installed through the runtime.
type Session struct {
	C     *proto.Client
	sites []site
	// unpatched[i] is set while probe i is off; live[i], for a site that
	// is not an alias, while its patch is in place: while one of its probes
	// is on.
	unpatched []bool
	live      []bool
	// failed is the error of the first patch that sync could not change:
	// unpatched then says what the session wanted, not what is in place,
	// and the session can only be abandoned (see errFailed).
	failed error
	// hb is the session's lease while the session holds it, or nil.
	hb *proto.Lease
	// lease is set if the session has a lease, and expiries is the
	// runtime's count of lease expiries when it started.
	lease    bool
	expiries uint64
	// Unquiesced counts the probes whose runs Detach or a failed Attach
	// could not wait for (see quiesce).
	Unquiesced int
	// Times are the durations of Attach's steps.
	Times Timings
	// OnDrop, if set, receives the records of the drop notification ring.
	OnDrop func([]byte)
}

// Open connects to the runtime whose shared memory is the file descriptor
// shm (see proto.Open). A previous session may have died with probes
// installed: Open takes over by removing them.
func Open(shm int, timeout time.Duration) (*proto.Client, error) {
	c, err := proto.Open(shm, timeout)
	if err != nil {
		return nil, err
	}
	n, err := Reset(c)
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	if n > 0 {
		log.Printf("removed %d sites left by a previous agent", n)
	}
	// A lease left by a previous session protects nothing now, and would
	// otherwise expire while this agent has no session of its own.
	c.ClearLease()
	return c, nil
}

// Reset restores every site the runtime behind c has patched, whichever
// session patched it, and discards the unread records. It returns the number
// of sites restored. A session whose state is unknown is dropped with
// Abandon, which also ends its lease.
func Reset(c *proto.Client) (int, error) {
	s := c.S
	n, err := c.Do(proto.OpReset, 0, 0, 0, 0, nil)
	if err != nil {
		return 0, err
	}
	// The unread records came from a program the next session cannot
	// decode.
	for _, r := range []*proto.BRing{&s.OutRing, &s.DropRing} {
		atomic.StoreUint64(&r.Cons, atomic.LoadUint64(&r.Prod))
	}
	return int(n), nil
}

// runtimePackages are the packages whose code can run where a probe must
// not: on the signal stack, without a g, with signals blocked, or holding
// runtime locks.
var runtimePackages = []string{
	"runtime.", "runtime/internal/", "internal/runtime/", "internal/abi.",
	"internal/bytealg.", "internal/cpu.", "internal/chacha8rand.",
	"internal/goarch.", "internal/goos.",
}

// probeable returns an error if a probe in f could break the process.
// runtime.recovery is the exception, probed to see panics unwind frames:
// it runs on an ordinary goroutine stack.
func probeable(f *binfo.Func) error {
	if f.Name == "runtime.recovery" {
		return nil
	}
	for _, p := range runtimePackages {
		if strings.HasPrefix(f.Name, p) {
			return errors.New("functions of the Go runtime cannot be probed")
		}
	}
	if f.Flag&(binfo.FuncFlagAsm|binfo.FuncFlagSPWrite|binfo.FuncFlagTopFrame) != 0 {
		return errors.New("assembly functions and functions that write " +
			"the stack pointer cannot be probed")
	}
	return nil
}

// attachProbes returns, for each attach point of p's native program, the
// id of the Live Debugger probe it belongs to: SerializeNative lists the
// attach points in the order of p's process events.
func attachProbes(p compiler.Program) []uint32 {
	var ids []uint32
	for _, f := range p.Functions {
		if ev, ok := f.ID.(compiler.ProcessEvent); ok {
			ids = append(ids, ev.ProbeID)
		}
	}
	return ids
}

// stubSpace is the trampoline space each attach point's stub gets.
const stubSpace = 256

// Attach loads cp's program into the runtime behind c and patches its
// attach points. If it fails, it restores the sites it patched; if that
// fails too, it returns the session along with the error, and the caller
// must Abandon it.
func Attach(c *proto.Client, cp *Compiled, opts Options) (retSes *Session, retErr error) {
	s := c.S
	bin, np := cp.Bin, cp.Native
	amd64 := bin.Arch == elf.EM_X86_64
	if n := len(np.AttachPoints); n > proto.MaxProbes {
		return nil, fmt.Errorf("%d attach points; the runtime has room for %d",
			n, proto.MaxProbes)
	}
	t0 := time.Now()
	ses := &Session{C: c}
	if opts.Lease > 0 {
		ses.lease = true
		ses.expiries = atomic.LoadUint64(&s.StatLeaseExpiries)
		ses.hb = c.StartLease(opts.Lease)
	}
	defer func() {
		if retErr == nil {
			if retSes == nil {
				// A panic, which the caller recovers from: it resets the
				// runtime without this session, so nothing else would end
				// the heartbeat, which would go on after the caller unmaps
				// the shared memory.
				ses.stopLease()
			}
			return
		}
		retErr = ses.leaseErr(retErr)
		all := make([]int, len(ses.sites))
		for i := range all {
			all[i] = i
		}
		if err := ses.unpatch(all); err != nil {
			retErr = fmt.Errorf("%w; restoring the patched sites: %v", retErr, err)
			retSes = ses
			return
		}
		ses.freeStubs()
		ses.stopLease()
		// The ring holds the records of the probes that ran: they belong
		// to no session, and the next would take them for its own probes,
		// which reuse their ids.
		ses.quiesce()
		proto.PollRing(&s.OutRing, s.OutRingData[:], 1<<20, func([]byte) {})
		proto.PollRing(&s.DropRing, s.DropRingData[:], 1<<20, func([]byte) {})
	}()
	// A run of an earlier program, left in progress by a session that lost
	// its lease or whose Detach gave up waiting (Unquiesced), would run on
	// with this program's maps and settings, and its records would read as
	// this session's.
	if err := waitIdle(s); err != nil {
		return nil, err
	}
	for _, r := range []*proto.BRing{&s.OutRing, &s.DropRing} {
		atomic.StoreUint64(&r.Cons, atomic.LoadUint64(&r.Prod))
	}
	s.FaultLimit = opts.FaultLimit
	s.RunBudgetNs = uint64(opts.RunBudget)
	s.OffGM, s.OffMG0 = bin.Offsets.GM, bin.Offsets.MG0
	s.OffGSchedSP, s.OffGStackHi = bin.Offsets.GSchedSP, bin.Offsets.GStackHi
	s.OffGGoid, s.OffMProcid = bin.Offsets.GGoid, bin.Offsets.MProcid
	s.OffGStackLo, s.OffMCurg = bin.Offsets.GStackLo, bin.Offsets.MCurg
	s.OffMGsignal = bin.Offsets.MGsignal
	s.AsyncPreemptOffAddr = bin.AsyncPreemptOff
	if _, err := c.Do(proto.OpConfig, 0, 0, 0, 0, nil); err != nil {
		return nil, err
	}
	name := func(n string) []byte {
		b := make([]byte, proto.DNNameMax)
		copy(b, n)
		return b
	}
	for n, v := range np.Vars {
		if _, err := c.Do(proto.OpDNVar, 0, v, 0, 0, name(n)); err != nil {
			return nil, fmt.Errorf("var %s: %w", n, err)
		}
	}
	var mapBytes int
	for _, m := range np.Maps {
		if _, err := c.Do(proto.OpDNMap, 0, uint64(m.ValueSize), uint64(m.MaxEntries), 0, name(m.Name)); err != nil {
			return nil, fmt.Errorf("map %s: %w", m.Name, err)
		}
		const chunk = proto.CmdData - proto.DNNameMax
		for off := 0; off < len(m.Data); off += chunk {
			end := min(off+chunk, len(m.Data))
			if _, err := c.Do(proto.OpDNMapWrite, uint64(off), 0, 0, 0,
				append(name(m.Name), m.Data[off:end]...)); err != nil {
				return nil, fmt.Errorf("map %s write: %w", m.Name, err)
			}
		}
		mapBytes += len(m.Data)
	}
	log.Printf("program loaded into the runtime: %d bytes of map data", mapBytes)
	ses.Times.Mark("load", &t0)

	probeOf := attachProbes(cp.Program)
	if len(probeOf) != len(np.AttachPoints) {
		return nil, fmt.Errorf("%d process events for %d attach points",
			len(probeOf), len(np.AttachPoints))
	}
	// One entry trampoline per attach point.
	for i, ap := range np.AttachPoints {
		fn, err := bin.FuncAt(ap.PC)
		if err != nil {
			return nil, err
		}
		f, err := bin.LookupFuncCode(fn)
		if err != nil {
			return nil, err
		}
		if err := probeable(f); err != nil {
			return nil, fmt.Errorf("%s: %w", fn, err)
		}
		if j := slices.IndexFunc(ses.sites, func(o site) bool {
			return o.pc == ap.PC && o.alias < 0
		}); j >= 0 {
			pr := &s.Probes[i]
			gen := resetProbe(s, pr)
			pr.TestInject, pr.TestEvery = opts.Inject, opts.InjectEvery
			pr.Cookie = ap.Cookie
			pr.InjectPC = ap.PC
			pr.Enabled = 1
			// The site is not patched yet: the link can go in first.
			last := j
			for k, o := range ses.sites {
				if o.alias == j {
					last = k
				}
			}
			id := uint32(i) | gen<<proto.ProbeIDBits
			atomic.StoreUint32(&s.Probes[last].Next, id+1)
			log.Printf("%s: probe %d shares the site of probe %d (pc %#x)", fn,
				i, j, ap.PC)
			o := ses.sites[j]
			ses.sites = append(ses.sites,
				site{o.p, nil, o.entry, 0, ap.PC, o.line, j, probeOf[i]})
			ses.unpatched = append(ses.unpatched, false)
			ses.live = append(ses.live, false)
			continue
		}
		var p *plan.Plan
		at := cp.atPCs[ap.PC]
		if at == "" && ap.PC == f.Addr {
			// An entry event at the function's first instruction (that of
			// the runtime.recovery probe): nothing has run yet.
			at = "start"
		}
		if at != "" {
			// The probe runs at the line's or the return's PC itself, so
			// the program sees the registers and stack as they are: no
			// prologue to emulate.
			if amd64 {
				p, err = plan.AMD64At(f, ap.PC, opts.LinePatch)
			} else {
				p, err = plan.ARM64At(f.Addr, f.Code, ap.PC)
			}
		} else if amd64 {
			// An entry probe patches the stack-bound check, and its stub
			// runs the prologue up to the injection PC before the probe.
			p, err = plan.AMD64(f.Addr, f.Code, f.UnsafePoints, ap.PC)
		} else {
			p, err = plan.ARM64(f.Addr, f.Code, ap.PC)
		}
		if err != nil {
			return nil, fmt.Errorf("%s (attach pc %#x): %w", fn, ap.PC, err)
		}
		if amd64 && at != "" && !p.Trap() && opts.LinePatch == plan.PatchAuto &&
			slices.ContainsFunc(np.AttachPoints, func(o loader.BPFAttachPoint) bool {
				return o.PC > p.Site && o.PC < p.Site+uint64(p.Len)
			}) {
			// The jmp region would cover another probe's place: a one-byte
			// int3 at the line leaves that place to its own patch.
			if tp, err := plan.AMD64At(f, ap.PC, plan.PatchTrap); err == nil {
				p = tp
			}
		}
		overlap := func(p *plan.Plan) *site {
			for k := range ses.sites {
				o := &ses.sites[k]
				if p.Site < o.p.Site+uint64(o.p.Len) && o.p.Site < p.Site+uint64(p.Len) {
					return o
				}
			}
			return nil
		}
		if o := overlap(p); o != nil {
			return nil, fmt.Errorf("%s (attach pc %#x): patch [%#x, %#x) "+
				"overlaps the patch at %#x", fn, ap.PC, p.Site,
				p.Site+uint64(p.Len), o.p.Site)
		}
		kind := "entry"
		switch {
		case p.Trap():
			kind = at + ", int3"
		case at != "":
			kind = fmt.Sprintf("%s, %d-byte region", at, p.Len)
		}
		log.Printf("%s: entry %#x, patch site %#x (%s), injection pc %#x (+%d)",
			fn, f.Addr, p.Site, kind, ap.PC, ap.PC-f.Addr)
		pr := &s.Probes[i]
		gen := resetProbe(s, pr)
		pr.TestInject, pr.TestEvery = opts.Inject, opts.InjectEvery
		pr.Cookie = ap.Cookie
		pr.InjectPC = ap.PC
		tramp, err := c.Do(proto.OpAllocNear, p.Site, stubSpace, 0, 0, nil)
		if err != nil {
			return nil, err
		}
		var stub, patch []byte
		id := uint32(i) | gen<<proto.ProbeIDBits
		if amd64 {
			stub, err = p.StubAMD64(tramp, s.CommonAddr, id)
			if err == nil {
				patch, err = p.PatchAMD64(tramp)
			}
		} else {
			stub, err = p.StubARM64(tramp, s.CommonAddr, id)
			if err == nil {
				patch, err = p.PatchARM64(tramp)
			}
		}
		if err == nil && len(stub) > stubSpace {
			err = fmt.Errorf("stub of %d bytes", len(stub))
		}
		if err == nil {
			_, err = c.Do(proto.OpWrite, tramp, 0, 0, 0, stub)
		}
		if err != nil {
			// No patch branches to the stub yet: nothing can be in it.
			if _, ferr := c.Do(proto.OpFree, tramp, 0, 0, 0, nil); ferr != nil {
				log.Printf("freeing the stub at %#x: %v", tramp, ferr)
			}
			return nil, err
		}
		// RelocPC and TrapPC go last: the runtime's fault handler reads
		// them first, and again after the other fields (see setRemap).
		if !opts.NoFaultRemap {
			if !amd64 {
				if reloc, ok := p.DisplacedARM64(tramp); ok {
					setRemap(&pr.RelocPC, &pr.OrigPC, &pr.RelocLen, reloc, p.Site, 4)
				}
			} else if reloc, n := p.DisplacedAMD64(tramp); p.IsLine() && n > 0 {
				setRemap(&pr.RelocPC, &pr.OrigPC, &pr.RelocLen, reloc, p.Site, n)
			}
		}
		if p.Trap() {
			setRemap(&pr.TrapPC, &pr.TrapStub, nil, p.Site, tramp, 0)
		}
		pr.Enabled = 1
		ses.sites = append(ses.sites,
			site{p, patch, cp.atPCs[ap.PC] == "", tramp, ap.PC,
				cp.atPCs[ap.PC] == "line", -1, probeOf[i]})
		ses.unpatched = append(ses.unpatched, false)
		ses.live = append(ses.live, false)
	}
	// The sites of each Live Debugger probe go in together, so that no call
	// sees its entry patched without its returns, which would hold one of
	// its goroutine's few in-progress call slots for good.
	all := make([]int, len(ses.sites))
	for i := range all {
		all[i] = i
	}
	for _, g := range ses.groups(all) {
		if err := ses.apply(g); err != nil {
			return nil, fmt.Errorf("patching the sites of probe %d: %w",
				ses.sites[g[0]].probe, err)
		}
	}
	ses.Times.Mark("patch", &t0)
	return ses, nil
}

// ErrLeaseLost says that the runtime removed the session's probes because
// its heartbeat stopped for longer than the lease (the agent was stopped or
// starved): it restored every site and took back the stubs, and refuses
// to patch them again. The session can only be detached.
var ErrLeaseLost = errors.New("the lease expired")

// errFailed returns an error if an earlier change of the session's patches
// left them unknown: the command timed out, or the runtime could not put
// back a site it wrote. Abandon restores every site in one command.
func (ses *Session) errFailed() error {
	if ses.failed == nil {
		return nil
	}
	return fmt.Errorf("an earlier change of the patches failed, and the "+
		"session must be abandoned: %w", ses.failed)
}

// LeaseLost reports whether the session's lease expired.
func (ses *Session) LeaseLost() bool {
	return ses.lease &&
		atomic.LoadUint64(&ses.C.S.StatLeaseExpiries) != ses.expiries
}

// leaseErr wraps err in ErrLeaseLost if the lease expired.
func (ses *Session) leaseErr(err error) error {
	if err != nil && ses.LeaseLost() {
		return fmt.Errorf("%w: %w", ErrLeaseLost, err)
	}
	return err
}

// Sites is the number of patched attach points.
func (ses *Session) Sites() int { return len(ses.sites) }

// UnpatchDisabled unpatches the sites of the probes that the runtime
// disabled because their runs kept faulting. It fails if an earlier change
// of the patches failed, and so do Poll, Toggle and Detach, which call it
// first: the session must then be abandoned (see Abandon).
func (ses *Session) UnpatchDisabled() error {
	if err := ses.errFailed(); err != nil {
		return err
	}
	s := ses.C.S
	var idx []int
	for i := range ses.sites {
		pr := &s.Probes[i]
		if ses.unpatched[i] || atomic.LoadUint32(&pr.Disabled) == 0 {
			continue
		}
		log.Printf("probe %d disabled by the runtime after %d aborted runs "+
			"(last: signal %d at pc %#x, address %#x): unpatching", i,
			atomic.LoadUint64(&pr.Faults), pr.LastSig, pr.LastPC, pr.LastAddr)
		idx = append(idx, i)
	}
	return ses.unpatch(idx)
}

// primary returns the index of the site whose patch probe i uses.
func (ses *Session) primary(i int) int {
	if a := ses.sites[i].alias; a >= 0 {
		return a
	}
	return i
}

// groups splits the probe indexes idx into the sets that change together:
// the attach points of one Live Debugger probe, joined with those of the
// probes that share one of their sites, since probes at one place must see
// the same calls (see toggle and unpatch). The groups come in the order of
// each one's first index.
func (ses *Session) groups(idx []int) [][]int {
	// Union-find over the positions in idx.
	parent := make([]int, len(idx))
	find := func(a int) int {
		for parent[a] != a {
			parent[a] = parent[parent[a]]
			a = parent[a]
		}
		return a
	}
	union := func(a, b int) {
		a, b = find(a), find(b)
		if a < b {
			parent[b] = a
		} else if b < a {
			parent[a] = b
		}
	}
	byProbe := map[uint32]int{}
	byPrimary := map[int]int{}
	for x, i := range idx {
		parent[x] = x
		if y, ok := byProbe[ses.sites[i].probe]; ok {
			union(x, y)
		} else {
			byProbe[ses.sites[i].probe] = x
		}
		if y, ok := byPrimary[ses.primary(i)]; ok {
			union(x, y)
		} else {
			byPrimary[ses.primary(i)] = x
		}
	}
	var out [][]int
	at := map[int]int{}
	for x, i := range idx {
		r := find(x)
		g, ok := at[r]
		if !ok {
			g = len(out)
			at[r] = g
			out = append(out, nil)
		}
		out[g] = append(out[g], i)
	}
	return out
}

// apply brings the sites that the probes at idx use in line with
// unpatched, in one stop of the world: a site is patched while one of its
// probes is on. The runtime changes every site of the command or none, so
// a failed apply changed nothing, unless the command did not complete (it
// timed out) or the runtime could not put back a site it wrote: the
// session's patches are then unknown (see errFailed).
func (ses *Session) apply(idx []int) error {
	if err := ses.errFailed(); err != nil {
		return err
	}
	var js []int
	var recs []proto.PatchRec
	for _, i := range idx {
		j := ses.primary(i)
		if slices.Contains(js, j) {
			continue
		}
		on := false
		for k := range ses.sites {
			if ses.primary(k) == j && !ses.unpatched[k] {
				on = true
			}
		}
		if on == ses.live[j] {
			continue
		}
		st := ses.sites[j]
		b, expect := st.patch, st.p.Orig
		if !on {
			b, expect = expect, b
		}
		r := proto.PatchRec{Addr: st.p.Site, Lo: st.p.Site,
			Hi: st.p.Site + uint64(st.p.Len), Len: uint32(len(b)),
			Flags: proto.PatchExpect}
		copy(r.Data[:], b)
		copy(r.Expect[:], expect)
		js = append(js, j)
		recs = append(recs, r)
	}
	if err := ses.C.PatchSet(recs); err != nil {
		if e := syscall.Errno(0); !errors.As(err, &e) ||
			e == syscall.ENOTRECOVERABLE {
			ses.failed = err
		}
		return err
	}
	for _, j := range js {
		ses.live[j] = !ses.live[j]
	}
	return nil
}

// Toggle removes every site's patch (on false) or puts back those that
// Toggle removed (on true), leaving the probes loaded. Sites of probes the
// runtime disabled stay unpatched. It changes the sites of one Live
// Debugger probe at a time, each in one stop of the world: if it fails,
// the probes it did not get to stay as they were.
func (ses *Session) Toggle(on bool) error {
	return ses.leaseErr(ses.toggle(on))
}

func (ses *Session) toggle(on bool) error {
	if err := ses.UnpatchDisabled(); err != nil {
		return err
	}
	if !on {
		all := make([]int, len(ses.sites))
		for i := range all {
			all[i] = i
		}
		return ses.unpatch(all)
	}
	s := ses.C.S
	var todo []int
	for i := range ses.sites {
		if ses.unpatched[i] && atomic.LoadUint32(&s.Probes[i].Disabled) == 0 {
			todo = append(todo, i)
		}
	}
	// A probe is enabled before its site is patched, so that probes at one
	// place see the same calls.
	for _, g := range ses.groups(todo) {
		for _, i := range g {
			atomic.StoreUint64(&s.Probes[i].Enabled, 1)
			ses.unpatched[i] = false
		}
		if err := ses.apply(g); err != nil {
			if ses.failed == nil {
				// No site changed: the probes whose sites are not in place
				// for other probes are off again.
				for _, i := range g {
					if !ses.live[ses.primary(i)] {
						ses.unpatched[i] = true
						atomic.StoreUint64(&s.Probes[i].Enabled, 0)
					}
				}
			}
			return err
		}
	}
	return nil
}

// unpatch turns off the probes at the indexes idx and restores the sites
// that no other probe uses, one Live Debugger probe at a time, each in one
// stop of the world. A probe is disabled once its site's patch is out (or
// stays for other probes), so that probes at one place see the same calls.
func (ses *Session) unpatch(idx []int) error {
	s := ses.C.S
	var todo []int
	for _, i := range idx {
		if !ses.unpatched[i] {
			todo = append(todo, i)
		}
	}
	for _, g := range ses.groups(todo) {
		for _, i := range g {
			ses.unpatched[i] = true
		}
		if err := ses.apply(g); err != nil {
			if ses.failed == nil {
				// No site changed.
				for _, i := range g {
					ses.unpatched[i] = false
				}
			}
			return err
		}
		for _, i := range g {
			atomic.StoreUint64(&s.Probes[i].Enabled, 0)
		}
	}
	return nil
}

// QuiesceTimeout bounds how long Detach waits for the runs in progress of
// its probes, which a stopped target can hold up for good.
var QuiesceTimeout = 5 * time.Second

// quiesce waits until no run of the session's probes is in progress, so
// that each has written its records: the unpatched sites take no new
// calls, and a run that starts after its probe was disabled does nothing.
// It returns the number of probes whose runs were still in progress after
// QuiesceTimeout.
func (ses *Session) quiesce() int {
	deadline := time.Now().Add(QuiesceTimeout)
	for {
		busy := 0
		for i := range ses.sites {
			if atomic.LoadUint32(&ses.C.S.Probes[i].Inflight) != 0 {
				busy++
			}
		}
		if busy == 0 {
			return 0
		}
		if time.Now().After(deadline) {
			ses.Unquiesced += busy
			return busy
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// ErrRunsInFlight is the error of an Attach that found runs of an earlier
// program still in progress after QuiesceTimeout.
var ErrRunsInFlight = errors.New("runs of an earlier program are still in progress")

// waitIdle waits up to QuiesceTimeout for the runs in progress in every probe
// slot to end.
func waitIdle(s *proto.Shm) error {
	deadline := time.Now().Add(QuiesceTimeout)
	for i := 0; i < len(s.Probes); {
		if atomic.LoadUint32(&s.Probes[i].Inflight) == 0 {
			i++
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w (probe slot %d)", ErrRunsInFlight, i)
		}
		time.Sleep(100 * time.Microsecond)
	}
	return nil
}

// freeStubs gives the stubs of the unpatched sites back to the runtime,
// which reuses them once no thread can still be in one. A stub the runtime
// does not free (say, one that a reset after a missed lease already took
// back) is only lost space.
func (ses *Session) freeStubs() {
	for i, st := range ses.sites {
		if ses.live[i] || st.stub == 0 {
			continue
		}
		if _, err := ses.C.Do(proto.OpFree, st.stub, 0, 0, 0, nil); err != nil &&
			!errors.Is(err, syscall.ENOENT) {
			log.Printf("freeing the stub at %#x: %v", st.stub, err)
		}
		ses.sites[i].stub = 0
	}
}

// setRemap sets an entry of the runtime's fault handler's tables: key (a
// RelocPC or a TrapPC), which the handler matches against the faulting PC,
// and the fields that say where to send the thread (a, and b unless nil).
// The handler reads key, then the fields, then key again, and uses the
// entry only if key did not change: key is cleared before the fields
// change and set after. Every store is atomic, so that none becomes
// visible out of this order (on arm64 a plain store after an atomic one can
// become visible first).
func setRemap(key, a, b *uint64, k, va, vb uint64) {
	atomic.StoreUint64(key, 0)
	atomic.StoreUint64(a, va)
	if b != nil {
		atomic.StoreUint64(b, vb)
	}
	if k != 0 {
		atomic.StoreUint64(key, k)
	}
}

// resetProbe prepares the slot pr for a new probe and returns the slot's
// new generation. The slot's fault-handling metadata moves to the runtime's
// ring of retired entries first: a thread can still be in the previous
// probe's stub.
func resetProbe(s *proto.Shm, pr *proto.Probe) uint32 {
	atomic.StoreUint64(&pr.Enabled, 0)
	atomic.StoreUint32(&pr.Next, 0)
	if reloc, trap := atomic.LoadUint64(&pr.RelocPC), atomic.LoadUint64(&pr.TrapPC); reloc != 0 || trap != 0 {
		n := atomic.LoadUint64(&s.NRetired)
		e := &s.Retired[n%proto.MaxRetired]
		setRemap(&e.RelocPC, &e.OrigPC, &e.RelocLen, reloc,
			atomic.LoadUint64(&pr.OrigPC), atomic.LoadUint64(&pr.RelocLen))
		setRemap(&e.TrapPC, &e.TrapStub, nil, trap,
			atomic.LoadUint64(&pr.TrapStub), 0)
		atomic.StoreUint64(&s.NRetired, n+1)
	}
	setRemap(&pr.RelocPC, &pr.OrigPC, &pr.RelocLen, 0, 0, 0)
	setRemap(&pr.TrapPC, &pr.TrapStub, nil, 0, 0, 0)
	gen := (atomic.LoadUint32(&pr.Gen) + 1) & proto.ProbeGenMask
	// Every field but Inflight: a thread that entered an earlier probe's
	// stub can still be between its increment and decrement of the count
	// (probe_hit), and finds the generation changed.
	atomic.StoreUint64(&pr.Hits, 0)
	pr.Cookie, pr.InjectPC = 0, 0
	atomic.StoreUint64(&pr.Faults, 0)
	atomic.StoreUint32(&pr.Disabled, 0)
	pr.LastSig, pr.LastPC, pr.LastAddr = 0, 0, 0
	pr.TestInject, pr.TestEvery = 0, 0
	atomic.StoreUint32(&pr.Next, 0)
	pr.PadNext = 0
	atomic.StoreUint32(&pr.Gen, gen)
	return gen
}

// Poll unpatches disabled probes and passes up to max records of the
// output ring to fn, and those of the drop notification ring to OnDrop. It
// returns the number of records.
func (ses *Session) Poll(max int, fn func([]byte)) (int, error) {
	if err := ses.UnpatchDisabled(); err != nil {
		return 0, ses.leaseErr(err)
	}
	s := ses.C.S
	n := proto.PollRing(&s.OutRing, s.OutRingData[:], max, fn)
	if ses.OnDrop != nil {
		n += proto.PollRing(&s.DropRing, s.DropRingData[:], max, ses.OnDrop)
	}
	return n, nil
}

// Detach unpatches every site, ends the lease and passes the records left
// in the output ring to fn, and those of the drop notification ring to
// OnDrop. After an expired lease (ErrLeaseLost), the runtime has already
// restored the sites and taken back the stubs: Detach only disables the
// probes and collects their records. If an earlier change of the patches
// failed, Detach fails, and the session must be abandoned (see Abandon).
func (ses *Session) Detach(fn func([]byte)) error {
	s := ses.C.S
	all := make([]int, len(ses.sites))
	for i := range all {
		all[i] = i
	}
	err := ses.UnpatchDisabled()
	if err == nil {
		err = ses.unpatch(all)
	}
	if ses.LeaseLost() {
		for i := range ses.sites {
			atomic.StoreUint64(&s.Probes[i].Enabled, 0)
			ses.unpatched[i], ses.live[i] = true, false
			ses.sites[i].stub = 0
		}
	} else if err != nil {
		return err
	} else {
		ses.freeStubs()
	}
	ses.stopLease()
	ses.quiesce()
	proto.PollRing(&s.OutRing, s.OutRingData[:], 1<<20, fn)
	if ses.OnDrop != nil {
		proto.PollRing(&s.DropRing, s.DropRingData[:], 1<<20, ses.OnDrop)
	}
	return nil
}

// Abandon drops a session whose state is unknown (its Detach or a failed
// Attach could not restore its sites, or the code driving it panicked): it
// resets the runtime, which disables every probe and restores every
// patched site, and then ends the lease. It returns the number of sites
// restored. If the reset fails, the lease stays, so that the runtime
// still removes the probes if the agent dies, and Abandon can be called
// again.
func (ses *Session) Abandon() (int, error) {
	n, err := Reset(ses.C)
	if err != nil {
		return n, err
	}
	ses.stopLease()
	return n, nil
}

// stopLease ends the session's lease, if it still holds one.
func (ses *Session) stopLease() {
	if ses.hb != nil {
		ses.hb.Stop()
		ses.hb = nil
	}
}

// EndHeartbeat stops the heartbeat of the session's lease but keeps the
// lease: unless the agent starts another, the runtime removes the session's
// probes once it expires. It is for a session the agent drops without
// removing its probes, say because its process is going away.
func (ses *Session) EndHeartbeat() {
	if ses.hb != nil {
		ses.hb.EndHeartbeat()
		ses.hb = nil
	}
}

// SharesSite returns the index of the probe whose site probe i shares, or
// -1 (see site.alias). The indexes are those of SiteHits.
func (ses *Session) SharesSite(i int) int { return ses.sites[i].alias }

// Unpatched reports whether probe i is off: its site is unpatched, or
// stays patched only for the other probes that share it.
func (ses *Session) Unpatched(i int) bool { return ses.unpatched[i] }

// LineSite reports whether site i is that of a line probe.
func (ses *Session) LineSite(i int) bool { return ses.sites[i].line }

// Disabled reports whether the runtime disabled probe i for its faults.
func (ses *Session) Disabled(i int) bool {
	return atomic.LoadUint32(&ses.C.S.Probes[i].Disabled) != 0
}

// SiteHits returns the address of each site of the session and the hits of
// its probe.
func (ses *Session) SiteHits() (pcs, hits []uint64) {
	for i, st := range ses.sites {
		pcs = append(pcs, st.p.Site)
		hits = append(hits, atomic.LoadUint64(&ses.C.S.Probes[i].Hits))
	}
	return pcs, hits
}

// Stats are the runtime's counters for a session's probes.
type Stats struct {
	Hits   uint64
	Faults []uint64
}

// Stats reads the hit and fault counters of the session's probes.
func (ses *Session) Stats() Stats {
	var st Stats
	for i := range ses.sites {
		st.Hits += atomic.LoadUint64(&ses.C.S.Probes[i].Hits)
		st.Faults = append(st.Faults, atomic.LoadUint64(&ses.C.S.Probes[i].Faults))
	}
	return st
}
