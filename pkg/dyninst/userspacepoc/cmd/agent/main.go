// Command agent attaches an entry probe to a function in a running target
// that has libdynpoc.so loaded, consumes the events, and checks them against
// what the target is known to do (see cmd/testprog).
//
// It needs no privileges beyond running as the target's user: it reads
// /proc/<pid>/exe and /proc/<pid>/maps and talks to the runtime through
// /dev/shm/dynpoc.<pid>.
package main

import (
	"bytes"
	"debug/elf"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"time"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/plan"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/proto"
)

const probeID = 0

type checker struct {
	want     []byte
	steady   bool
	last     map[uint64]uint64
	events   uint64
	dups     uint64
	gaps     uint64
	gapSeqs  uint64
	badStr   uint64
	badGoid  uint64
	badFloat uint64
	examples []string
}

func (c *checker) note(format string, args ...any) {
	if len(c.examples) < 10 {
		c.examples = append(c.examples, fmt.Sprintf(format, args...))
	}
}

func (c *checker) event(ev *proto.Event) {
	c.events++
	if ev.NVals != 4 {
		c.note("event with %d values", ev.NVals)
		return
	}
	w, seq, slen := ev.Vals[0], ev.Vals[1], ev.Vals[2]
	if f := math.Float64frombits(ev.Vals[3]); f != float64(seq&1023)+0.5 {
		c.badFloat++
		c.note("worker %d seq %d: float %v", w, seq, f)
	}
	// The expected string is built in a reused buffer: at millions of
	// events a second, allocating here makes the agent fall behind and the
	// ring drop events.
	want := c.want[:0]
	switch {
	case w >= 2000:
		want = append(want, "fp"...)
	case w >= 1000:
		want = append(want, "tight"...)
	default:
		want = append(want, 'w')
		want = strconv.AppendUint(want, w, 10)
		want = append(want, '-')
		want = strconv.AppendUint(want, seq, 10)
	}
	c.want = want
	got := ev.Str[:ev.StrLen]
	if ev.Flags&proto.EvStrFault != 0 || uint64(len(want)) != slen || !bytes.Equal(got, want) {
		c.badStr++
		c.note("worker %d seq %d: string %q (len %d), want %q", w, seq, got, slen, want)
	}
	if ev.Goid == 0 || ev.Goid > 1<<40 {
		c.badGoid++
		c.note("worker %d seq %d: goid %d", w, seq, ev.Goid)
	}
	l, ok := c.last[w]
	switch {
	case !ok:
	case seq <= l:
		c.dups++
		c.note("worker %d: seq %d after %d", w, seq, l)
	case seq != l+1 && c.steady:
		c.gaps++
		c.gapSeqs += seq - l - 1
		c.note("worker %d: gap %d..%d", w, l+1, seq-1)
	}
	if !ok || seq > l {
		c.last[w] = seq
	}
}

func main() {
	pid := flag.Int("pid", 0, "target pid")
	fn := flag.String("func", "main.probed", "function to probe")
	mode := flag.String("mode", "steady", "steady: install once; toggle: install and remove repeatedly")
	duration := flag.Duration("duration", 10*time.Second, "how long to keep probing")
	interval := flag.Duration("toggle-interval", 5*time.Millisecond, "toggle period")
	wholeFunc := flag.Bool("check-whole-func", false, "make the runtime wait until "+
		"no thread is anywhere in the function, not just inside the patch region; "+
		"exercises the stop-the-world retry path")
	flag.Parse()
	if *pid == 0 {
		log.Fatal("-pid is required")
	}

	t0 := time.Now()
	bin, err := binfo.Open(*pid)
	if err != nil {
		log.Fatal(err)
	}
	f, err := bin.LookupFunc(*fn)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("%s at %#x (%d bytes), params %+v, offsets %+v", f.Name, f.Addr,
		len(f.Code), f.Params, bin.Offsets)

	var p *plan.Plan
	switch bin.Arch {
	case elf.EM_X86_64:
		p, err = plan.AMD64(f.Addr, f.Code, f.UnsafePoints)
	case elf.EM_AARCH64:
		p, err = plan.ARM64(f.Addr, f.Code)
	default:
		err = fmt.Errorf("unsupported arch %s", bin.Arch)
	}
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("patch site %#x len %d orig % x", p.Site, p.Len, p.Orig)
	for _, r := range f.UnsafePoints {
		if r.Start < p.Site+uint64(p.Len)+16 {
			log.Printf("  unsafe-point table: [%#x, %#x) = %d", r.Start, r.End, r.Value)
		}
	}

	c, err := proto.Open(*pid, 5*time.Second)
	if err != nil {
		log.Fatal(err)
	}
	s := c.S
	s.OffGM, s.OffMG0 = bin.Offsets.GM, bin.Offsets.MG0
	s.OffGSchedSP, s.OffGStackHi = bin.Offsets.GSchedSP, bin.Offsets.GStackHi
	s.OffGStackLo, s.OffMCurg = bin.Offsets.GStackLo, bin.Offsets.MCurg
	s.OffGGoid, s.OffMProcid = bin.Offsets.GGoid, bin.Offsets.MProcid
	if _, err := c.Do(proto.OpConfig, 0, 0, 0, 0, nil); err != nil {
		log.Fatal(err)
	}
	tramp, err := c.Do(proto.OpAllocNear, p.Site, 4096, 0, 0, nil)
	if err != nil {
		log.Fatal(err)
	}
	var stub, patch []byte
	if bin.Arch == elf.EM_X86_64 {
		stub, err = p.StubAMD64(tramp, s.CommonAddr, probeID)
		if err == nil {
			patch, err = p.PatchAMD64(tramp)
		}
	} else {
		stub, err = p.StubARM64(tramp, s.CommonAddr, probeID)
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
	log.Printf("trampoline at %#x (%d bytes), common at %#x, patch % x",
		tramp, len(stub), s.CommonAddr, patch)

	pr := &s.Probes[probeID]
	pr.NArgs = 0
	for _, prm := range f.Params {
		a := proto.Arg{Kind: proto.ArgInt, Reg0: uint32(prm.Regs[0])}
		switch prm.Kind {
		case binfo.ParamString:
			a = proto.Arg{Kind: proto.ArgString, Reg0: uint32(prm.Regs[0]), Reg1: uint32(prm.Regs[1])}
		case binfo.ParamFloat:
			a = proto.Arg{Kind: proto.ArgFloat, Reg0: uint32(prm.Regs[0])}
		}
		pr.Args[pr.NArgs] = a
		pr.NArgs++
	}
	pr.Enabled = 1

	ck := &checker{steady: *mode == "steady", last: map[uint64]uint64{}}
	lo, hi := p.Site, p.Site+uint64(p.Len)
	if *wholeFunc {
		lo, hi = f.Addr-1, f.Addr+uint64(len(f.Code))
	}
	install := func(on bool) time.Duration {
		b := p.Orig
		if on {
			b = patch
		}
		st := time.Now()
		if _, err := c.Do(proto.OpPatch, p.Site, 0, lo, hi, b); err != nil {
			log.Fatalf("patch (on=%v): %v", on, err)
		}
		return time.Since(st)
	}
	alive := func() bool { return syscallKill0(*pid) }

	d := install(true)
	log.Printf("installed in %v (setup total %v)", d, time.Since(t0))
	end := time.Now().Add(*duration)
	toggles := 0
	var maxToggle time.Duration
	on := true
	nextToggle := time.Now().Add(*interval)
	for time.Now().Before(end) {
		if c.Poll(1<<16, ck.event) == 0 {
			time.Sleep(200 * time.Microsecond)
		}
		if *mode == "toggle" && time.Now().After(nextToggle) {
			on = !on
			if d := install(on); d > maxToggle {
				maxToggle = d
			}
			toggles++
			nextToggle = time.Now().Add(*interval)
		}
		if !alive() {
			log.Printf("target exited")
			break
		}
	}
	if alive() {
		if on {
			install(false)
		}
		pr.Enabled = 0
	}
	time.Sleep(50 * time.Millisecond)
	for c.Poll(1<<16, ck.event) > 0 {
	}

	fmt.Printf("mode %s: events %d, workers seen %d, duplicates %d, gaps %d (%d seqs), "+
		"bad strings %d, bad goids %d, bad floats %d\n", *mode, ck.events,
		len(ck.last), ck.dups, ck.gaps, ck.gapSeqs, ck.badStr, ck.badGoid,
		ck.badFloat)
	fmt.Printf("runtime: handler calls %d, dropped %d, read errors %d, stw rounds %d, "+
		"retries %d (pc inside %d, nested %d, timeout %d), max threads %d, "+
		"stw last %v max %v\n", s.StatHandlerCalls, s.StatDropped, s.StatReadErrors,
		s.StatSTWRounds, s.StatSTWRetries, s.StatRetryPCInside, s.StatRetryNested,
		s.StatRetryTimeout, s.StatSTWThreadsMax, time.Duration(s.StatSTWLastNs),
		time.Duration(s.StatSTWMaxNs))
	fmt.Printf("memory: text writes via /proc/self/mem %d, via mprotect %d; "+
		"trampoline pages dual-mapped %d, RWX %d; stop handler reinstalls %d\n",
		s.StatTextWritesProcMem, s.StatTextWritesMprotect, s.StatTrampDualMapped,
		s.StatTrampRWX, s.StatSigReinstalls)
	if *mode == "toggle" {
		fmt.Printf("toggles %d, slowest %v\n", toggles, maxToggle)
	}
	for _, e := range ck.examples {
		fmt.Println("  ", e)
	}
	failed := ck.dups+ck.badStr+ck.badGoid+ck.badFloat > 0 || (ck.steady && s.StatDropped == 0 && ck.gaps > 0)
	if failed {
		fmt.Println("agent FAIL")
		os.Exit(1)
	}
	fmt.Println("agent OK")
}
