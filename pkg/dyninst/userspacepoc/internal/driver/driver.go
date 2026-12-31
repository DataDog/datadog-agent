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
	"net"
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
func OpenTarget(exe string, bias uint64) (*Target, error) {
	t := &Target{Exe: exe}
	// Also on a panic, which the caller recovers from.
	ok := false
	defer func() {
		if !ok {
			_ = t.Close()
		}
	}()
	t0 := time.Now()
	var err error
	// binfo checks the executable's sizes before dyninst reads its DWARF,
	// which binfo then reads the runtime's offsets from.
	if t.Bin, err = binfo.OpenFile(exe); err != nil {
		return nil, err
	}
	t.Times.Mark("binfo", &t0)
	if t.obj, err = object.OpenElfFileWithDwarf(t.Exe); err != nil {
		return nil, err
	}
	if err = t.Bin.ReadRuntime(t.obj.DwarfData(), bias); err != nil {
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
	ok = true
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
	// TestGCFlag is the address of runtime.writeBarrier in the target, for
	// the test runtime's count of runs during a GC cycle (0: none).
	TestGCFlag uint64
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
// shm, through conn, the connection it was handed over on (see
// proto.Open). A previous session may have died with probes installed:
// Open takes over by removing them.
func Open(shm int, conn net.Conn) (*proto.Client, error) {
	c, err := proto.Open(shm, conn)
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
	return c, nil
}

// Reset restores every site the runtime behind c has patched, whichever
// session patched it, and discards the unread records. It returns the number
// of sites restored. A session whose state is unknown is dropped with
// Abandon, which also ends its lease.
func Reset(c *proto.Client) (int, error) {
	s := c.S
	n, err := c.Do(proto.OpReset, 0, proto.ResetAgent, 0, 0, nil)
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

// controlPackage is the last element of the import path of the package
// that runs the runtime's control goroutine (goload), whatever module
// vendors or copies it.
const controlPackage = "goload"

// funcPackage returns the import path of the package of the function named
// name: what comes before the first dot after the last slash, not counting
// the type arguments of an instantiation, which can hold slashes.
func funcPackage(name string) string {
	if i := strings.IndexByte(name, '['); i >= 0 {
		name = name[:i]
	}
	slash := strings.LastIndexByte(name, '/') + 1
	if dot := strings.IndexByte(name[slash:], '.'); dot >= 0 {
		return name[:slash+dot]
	}
	return name
}

// probeable returns an error if a probe in f could break the process.
// runtime.recovery is the exception, probed to see panics unwind frames:
// it runs on an ordinary goroutine stack. The control package's functions
// stop Go's world and call the runtime while it patches, so the runtime
// would patch code it is running.
func probeable(f *binfo.Func) error {
	if f.Name == "runtime.recovery" {
		return nil
	}
	for _, p := range runtimePackages {
		if strings.HasPrefix(f.Name, p) {
			return errors.New("functions of the Go runtime cannot be probed")
		}
	}
	if pkg := funcPackage(f.Name); pkg == controlPackage ||
		strings.HasSuffix(pkg, "/"+controlPackage) {
		return errors.New("functions of the probe runtime's control " +
			"package cannot be probed")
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
		hb, err := c.StartLease(opts.Lease)
		if err != nil {
			return nil, err
		}
		ses.hb = hb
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
		if ses.LeaseLost() || errors.Is(retErr, proto.ErrConn) {
			// The runtime restored every site and disabled every probe
			// before it closed the connection, or does so now that the
			// connection is closed.
			ses.stopLease()
			return
		}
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
	probeOf := attachProbes(cp.Program)
	if len(probeOf) != len(np.AttachPoints) {
		return nil, fmt.Errorf("%d process events for %d attach points",
			len(probeOf), len(np.AttachPoints))
	}
	// Each attach point's patch, planned before anything is sent.
	type point struct {
		fn string
		// alias is the earlier attach point whose site this one shares, or
		// -1.
		alias int
		p     *plan.Plan
	}
	pts := make([]point, len(np.AttachPoints))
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
		pts[i] = point{fn: fn, alias: -1}
		if j := slices.IndexFunc(np.AttachPoints[:i], func(o loader.BPFAttachPoint) bool {
			return o.PC == ap.PC
		}); j >= 0 {
			for pts[j].alias >= 0 {
				j = pts[j].alias
			}
			pts[i].alias = j
			log.Printf("%s: probe %d shares the site of probe %d (pc %#x)", fn,
				i, j, ap.PC)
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
		for k := range pts[:i] {
			o := pts[k].p
			if o != nil && p.Site < o.Site+uint64(o.Len) && o.Site < p.Site+uint64(p.Len) {
				return nil, fmt.Errorf("%s (attach pc %#x): patch [%#x, %#x) "+
					"overlaps the patch at %#x", fn, ap.PC, p.Site,
					p.Site+uint64(p.Len), o.Site)
			}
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
		pts[i].p = p
	}

	// The program, the probes' slots and their stubs, in one pipeline, and
	// then the stubs' code and the probes' settings in another: one request
	// at a time, an attach to a process starved of CPU took seconds (see
	// proto.Client.Pipeline). A request that fails leaves the later ones of
	// its pipeline to run: none of them makes a site reach a probe.
	name := func(n string) []byte {
		b := make([]byte, proto.DNNameMax)
		copy(b, n)
		return b
	}
	reqs := []proto.Req{proto.ConfigReq(proto.Config{
		OffGM: bin.Offsets.GM, OffMG0: bin.Offsets.MG0,
		OffGSchedSP: bin.Offsets.GSchedSP, OffGStackHi: bin.Offsets.GStackHi,
		OffGGoid: bin.Offsets.GGoid, OffMProcid: bin.Offsets.MProcid,
		OffGStackLo: bin.Offsets.GStackLo, OffMCurg: bin.Offsets.MCurg,
		OffMGsignal:         bin.Offsets.MGsignal,
		AsyncPreemptOffAddr: bin.AsyncPreemptOff,
		FaultLimit:          opts.FaultLimit,
		RunBudgetNs:         uint64(opts.RunBudget),
		TestGCFlag:          opts.TestGCFlag,
	})}
	// what names each request of the program, for its error.
	what := []string{""}
	for n, v := range np.Vars {
		reqs = append(reqs, proto.Req{Op: proto.OpDNVar, Arg: v, Data: name(n)})
		what = append(what, "var "+n)
	}
	var mapBytes int
	for _, m := range np.Maps {
		reqs = append(reqs, proto.Req{Op: proto.OpDNMap,
			Arg: uint64(m.ValueSize), Lo: uint64(m.MaxEntries), Data: name(m.Name)})
		what = append(what, "map "+m.Name)
		const chunk = proto.ReqData - proto.DNNameMax
		for off := 0; off < len(m.Data); off += chunk {
			end := min(off+chunk, len(m.Data))
			reqs = append(reqs, proto.Req{Op: proto.OpDNMapWrite,
				Addr: uint64(off), Data: append(name(m.Name), m.Data[off:end]...)})
			what = append(what, "map "+m.Name+" write")
		}
		mapBytes += len(m.Data)
	}
	setAt := make([]int, len(pts))
	allocAt := make([]int, len(pts))
	for i, ap := range np.AttachPoints {
		setAt[i] = len(reqs)
		reqs = append(reqs, proto.ProbeSetReq(i, proto.ProbeCfg{
			Cookie: ap.Cookie, InjectPC: ap.PC, TestInject: opts.Inject,
			TestEvery: opts.InjectEvery}))
		allocAt[i] = -1
		if pts[i].alias < 0 {
			allocAt[i] = len(reqs)
			reqs = append(reqs, proto.Req{Op: proto.OpAllocNear,
				Addr: pts[i].p.Site, Arg: stubSpace})
		}
	}
	rs := c.Pipeline(reqs)
	// Every stub that was handed out is the session's, which frees it if
	// the attach fails.
	for i, ap := range np.AttachPoints {
		pt := pts[i]
		if pt.alias >= 0 {
			o := ses.sites[pt.alias]
			ses.sites = append(ses.sites,
				site{o.p, nil, o.entry, 0, ap.PC, o.line, pt.alias, probeOf[i]})
		} else {
			var tramp uint64
			if rs[allocAt[i]].Err == nil {
				tramp = rs[allocAt[i]].Addr
			}
			ses.sites = append(ses.sites,
				site{pt.p, nil, cp.atPCs[ap.PC] == "", tramp, ap.PC,
					cp.atPCs[ap.PC] == "line", -1, probeOf[i]})
		}
		ses.unpatched = append(ses.unpatched, false)
		ses.live = append(ses.live, false)
	}
	for k, r := range rs {
		if r.Err != nil {
			if k < len(what) && what[k] != "" {
				return nil, fmt.Errorf("%s: %w", what[k], r.Err)
			}
			return nil, r.Err
		}
	}
	log.Printf("program loaded into the runtime: %d bytes of map data", mapBytes)
	ses.Times.Mark("load", &t0)

	reqs = reqs[:0]
	for i := range pts {
		pt := pts[i]
		id := uint32(i) | uint32(rs[setAt[i]].Addr)<<proto.ProbeIDBits
		if pt.alias >= 0 {
			// The site is not patched yet: the link can go in first.
			last := pt.alias
			for k := range pts[:i] {
				if pts[k].alias == pt.alias {
					last = k
				}
			}
			reqs = append(reqs, proto.ProbeEnableReq(i, true),
				proto.ProbeLinkReq(last, id+1))
			continue
		}
		p, tramp := pt.p, ses.sites[i].stub
		var stub, patch []byte
		var err error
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
		if err != nil {
			return nil, fmt.Errorf("%s: %w", pt.fn, err)
		}
		ses.sites[i].patch = patch
		reqs = append(reqs, proto.Req{Op: proto.OpWrite, Addr: tramp, Data: stub})
		var rm proto.Remap
		if !opts.NoFaultRemap {
			if !amd64 {
				if reloc, ok := p.DisplacedARM64(tramp); ok {
					rm.RelocPC, rm.OrigPC, rm.RelocLen = reloc, p.Site, 4
				} else {
					rm.RelocPC, rm.OrigPC, rm.RelocLen = p.PreARM64(tramp)
				}
			} else if reloc, n := p.DisplacedAMD64(tramp); p.IsLine() && n > 0 {
				rm.RelocPC, rm.OrigPC, rm.RelocLen = reloc, p.Site, n
			} else if !p.IsLine() {
				rm.RelocPC, rm.OrigPC, rm.RelocLen = p.PreAMD64(tramp)
			}
		}
		if p.Trap() {
			rm.TrapPC, rm.TrapStub = p.Site, tramp
		}
		if rm != (proto.Remap{}) {
			reqs = append(reqs, proto.ProbeRemapReq(i, rm))
		}
		reqs = append(reqs, proto.ProbeEnableReq(i, true))
	}
	if err := proto.FirstErr(c.Pipeline(reqs)); err != nil {
		return nil, err
	}
	// Every site goes in in one stop of the world, so that no call sees a
	// probe's entry patched without its returns, which would hold one of
	// its goroutine's few in-progress call slots for good.
	all := make([]int, len(ses.sites))
	for i := range all {
		all[i] = i
	}
	if err := ses.apply(all); err != nil {
		return nil, fmt.Errorf("patching the sites: %w", err)
	}
	ses.Times.Mark("patch", &t0)
	return ses, nil
}

// ErrLeaseLost says that the runtime removed the session's probes because
// the agent sent nothing for longer than the lease (it was stopped or
// starved): it restored every site, took back the stubs and closed the
// connection. The session can only be detached, and the client closed;
// the process hands its runtime over again.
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

// LeaseLost reports whether the session's lease expired. The runtime counts
// an expiry once its reset restored every site, so a lost lease leaves no
// site patched.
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
// runtime disabled stay unpatched. It changes every site in one stop of
// the world: if it fails, the sites are as they were, unless the session
// must be abandoned (see errFailed).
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
	if len(todo) == 0 {
		return nil
	}
	// A probe is enabled before its site is patched, so that probes at one
	// place see the same calls.
	reqs := make([]proto.Req, len(todo))
	for k, i := range todo {
		reqs[k] = proto.ProbeEnableReq(i, true)
	}
	rs := ses.C.Pipeline(reqs)
	err := proto.FirstErr(rs)
	for k, i := range todo {
		if rs[k].Err == nil {
			ses.unpatched[i] = false
		}
	}
	if err == nil {
		err = ses.apply(todo)
	}
	if err != nil && ses.failed == nil {
		// No site changed: the probes whose sites are not in place for
		// other probes are off again.
		reqs = reqs[:0]
		for _, i := range todo {
			if !ses.unpatched[i] && !ses.live[ses.primary(i)] {
				ses.unpatched[i] = true
				reqs = append(reqs, proto.ProbeEnableReq(i, false))
			}
		}
		if derr := proto.FirstErr(ses.C.Pipeline(reqs)); derr != nil {
			ses.failed = derr
		}
	}
	return err
}

// unpatch turns off the probes at the indexes idx and restores the sites
// that no other probe uses, all in one stop of the world. A probe is
// disabled once its site's patch is out (or stays for other probes), so
// that probes at one place see the same calls.
func (ses *Session) unpatch(idx []int) error {
	var todo []int
	for _, i := range idx {
		if !ses.unpatched[i] {
			todo = append(todo, i)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	for _, i := range todo {
		ses.unpatched[i] = true
	}
	if err := ses.apply(todo); err != nil {
		if ses.failed == nil {
			// No site changed.
			for _, i := range todo {
				ses.unpatched[i] = false
			}
		}
		return err
	}
	reqs := make([]proto.Req, len(todo))
	for k, i := range todo {
		reqs[k] = proto.ProbeEnableReq(i, false)
	}
	if err := proto.FirstErr(ses.C.Pipeline(reqs)); err != nil {
		ses.failed = err
		return err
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
// disabled the probes, restored the sites and taken back the stubs: Detach
// only updates the session's state and collects the records. If an earlier change of the patches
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
		// The runtime disabled the probes too.
		for i := range ses.sites {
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
	if errors.Is(err, proto.ErrConn) {
		// The runtime resets itself once it sees the connection end, and
		// the lease ends with the connection.
		ses.stopLease()
	}
	if err != nil {
		return n, err
	}
	ses.stopLease()
	return n, nil
}

// stopLease ends the session's lease, if it still holds one. A lease that
// cannot be ended (the connection failed) ends with the connection.
func (ses *Session) stopLease() {
	if ses.hb != nil {
		_ = ses.hb.Stop()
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
