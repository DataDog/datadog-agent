// Command linestat reports how many line-start PCs of a Go binary a line
// probe could patch. It reads every is_stmt row of the DWARF line tables
// inside .text. On arm64 it decodes the instruction there and classifies it
// the way plan.ARM64At does. On amd64 it runs plan.AMD64At on each one, and
// also reports the first is_stmt row of each line of each function, which
// is the PC dyninst picks for a line probe (before moving it past an
// unconditional jump). The rows of the line of a function's entry are left
// out: they are the prologue and the morestack path.
package main

import (
	"debug/dwarf"
	"debug/elf"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/arch/arm64/arm64asm"
	"golang.org/x/arch/x86/x86asm"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/plan"
)

var showRE *regexp.Regexp

// row is an is_stmt row of a line table.
type row struct {
	pc   uint64
	file string
	line int
}

func lineRows(f *elf.File, text *elf.Section) []row {
	d, err := f.DWARF()
	if err != nil {
		log.Fatal(err)
	}
	seen := map[uint64]bool{}
	var rows []row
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
				if errors.Is(err, io.EOF) {
					break
				}
				log.Fatal(err)
			}
			if le.IsStmt && !le.EndSequence && !seen[le.Address] &&
				le.Address >= text.Addr && le.Address+4 <= text.Addr+text.Size {
				seen[le.Address] = true
				name := ""
				if le.File != nil {
					name = le.File.Name
				}
				rows = append(rows, row{le.Address, name, le.Line})
			}
		}
	}
	return rows
}

func main() {
	show := flag.String("show", "", "amd64: print the plan for every "+
		"line-start PC of the functions whose name matches this regexp")
	entry := flag.Bool("entry", false, "amd64: classify each function's "+
		"entry injection PC (dyninst's prologue end) instead of line starts")
	inlined := flag.String("inlined", "", "amd64: plan an entry probe at "+
		"every inlined copy of the functions whose name starts with this "+
		"prefix (\".\" for all), from the enclosing function's stack-bound "+
		"check and at the copy")
	flag.Parse()
	if flag.NArg() != 1 {
		log.Fatal("usage: linestat [-show regexp] <arm64 or amd64 Go binary>")
	}
	if *show != "" {
		showRE = regexp.MustCompile(*show)
	}
	path := flag.Arg(0)
	f, err := elf.Open(path)
	if err != nil {
		log.Fatal(err)
	}
	text := f.Section(".text")
	switch f.Machine {
	case elf.EM_AARCH64:
		arm64Stats(f, text)
	case elf.EM_X86_64:
		if *entry {
			amd64EntryStats(path, f, text)
			return
		}
		if *inlined != "" {
			amd64InlinedStats(path, f, strings.TrimPrefix(*inlined, "."))
			return
		}
		amd64Stats(path, text, lineRows(f, text))
	default:
		log.Fatal("not an arm64 or amd64 binary")
	}
}

func arm64Stats(f *elf.File, text *elf.Section) {
	code, err := text.Data()
	if err != nil {
		log.Fatal(err)
	}
	pcs := map[uint64]bool{}
	for _, r := range lineRows(f, text) {
		pcs[r.pc] = true
	}
	counts := map[string]int{}
	ops := map[string]int{}
	for pc := range pcs {
		in, err := arm64asm.Decode(code[pc-text.Addr : pc-text.Addr+4])
		class := "relocatable"
		switch {
		case err != nil:
			class = "undecodable"
		default:
			for _, a := range in.Args {
				if _, ok := a.(arm64asm.PCRel); ok {
					class = "pc-relative"
				}
			}
			switch in.Op {
			case arm64asm.B, arm64asm.BL, arm64asm.BR, arm64asm.BLR, arm64asm.RET,
				arm64asm.CBZ, arm64asm.CBNZ, arm64asm.TBZ, arm64asm.TBNZ:
				class = "branch"
			case arm64asm.ADR, arm64asm.ADRP:
				class = "pc-relative"
			}
			if class != "relocatable" {
				ops[class+" "+in.Op.String()]++
			}
		}
		counts[class]++
	}
	fmt.Printf("%d line-start PCs\n", len(pcs))
	for _, c := range []string{"relocatable", "pc-relative", "branch", "undecodable"} {
		fmt.Printf("  %-12s %7d (%.1f%%)\n", c, counts[c], 100*float64(counts[c])/float64(len(pcs)))
	}
	type kv struct {
		k string
		v int
	}
	var top []kv
	for k, v := range ops {
		top = append(top, kv{k, v})
	}
	sort.Slice(top, func(i, j int) bool { return top[i].v > top[j].v })
	for i := 0; i < len(top) && i < 8; i++ {
		fmt.Printf("  %-24s %7d\n", top[i].k, top[i].v)
	}
}

// amd64Stats classifies each row's PC by what plan.AMD64At does with it.
func amd64Stats(path string, text *elf.Section, rows []row) {
	bin, err := binfo.OpenFile(path)
	if err != nil {
		log.Fatal(err)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].pc < rows[j].pc })
	funcs := bin.Funcs()
	type result struct{ class, detail string }
	classify := func(fn *binfo.Func, pc uint64) result {
		if p, err := plan.AMD64At(fn, pc, plan.PatchJmp); err == nil {
			if p.Len == len(firstInsn(fn, pc)) {
				return result{"jmp, one instruction", ""}
			}
			return result{"jmp, several instructions", ""}
		} else if _, terr := plan.AMD64At(fn, pc, plan.PatchTrap); terr == nil {
			return result{"int3 only", reason(err)}
		} else {
			return result{"neither", reason(terr)}
		}
	}
	all := map[string]int{}
	lines := map[string]int{}
	details := map[string]int{}
	var nall, nlines int
	fi := 0
	for i := 0; i < len(rows); {
		for fi < len(funcs) && funcs[fi].Value+funcs[fi].Size <= rows[i].pc {
			fi++
		}
		if fi == len(funcs) {
			break
		}
		sym := &funcs[fi]
		j := i
		for j < len(rows) && rows[j].pc < sym.Value+sym.Size {
			j++
		}
		if rows[i].pc < sym.Value {
			i++
			continue
		}
		fn, err := bin.FuncCode(sym)
		firstOfLine := map[string]bool{}
		// The rows of the line of the function's entry (its declaration)
		// cover the prologue and the morestack path, not statements of
		// the body, so they are left out.
		var declLine row
		if rows[i].pc == sym.Value {
			declLine = rows[i]
		}
		for _, r := range rows[i:j] {
			if r.file == declLine.file && r.line == declLine.line {
				continue
			}
			res := result{"no function data", err2s(err)}
			if err == nil {
				res = classify(fn, r.pc)
			}
			if showRE != nil && showRE.MatchString(sym.Name) {
				fmt.Printf("%s %s:%d %#x: %s", sym.Name, r.file, r.line, r.pc, res.class)
				if p, err := plan.AMD64At(fn, r.pc, plan.PatchAuto); err == nil {
					fmt.Printf(", %d bytes", p.Len)
				}
				if res.detail != "" {
					fmt.Printf(" (%s)", res.detail)
				}
				fmt.Println()
			}
			all[res.class]++
			nall++
			key := fmt.Sprintf("%s:%d", r.file, r.line)
			if !firstOfLine[key] {
				firstOfLine[key] = true
				lines[res.class]++
				nlines++
				if res.detail != "" {
					details[res.class+": "+res.detail]++
				}
			}
		}
		i = j
	}
	classes := []string{"jmp, one instruction", "jmp, several instructions",
		"int3 only", "neither", "no function data"}
	fmt.Printf("%d line-start PCs, %d lines (first row of a line in a function)\n",
		nall, nlines)
	fmt.Printf("  %-28s %16s %16s\n", "", "PCs", "lines")
	pct := func(a, b int) float64 { return 100 * float64(a) / float64(max(b, 1)) }
	for _, c := range classes {
		fmt.Printf("  %-28s %8d (%4.1f%%) %8d (%4.1f%%)\n", c,
			all[c], pct(all[c], nall), lines[c], pct(lines[c], nlines))
	}
	type kv struct {
		k string
		v int
	}
	var top []kv
	for k, v := range details {
		top = append(top, kv{k, v})
	}
	sort.Slice(top, func(i, j int) bool { return top[i].v > top[j].v })
	fmt.Println("  reasons, for lines:")
	for i := 0; i < len(top) && i < 16; i++ {
		fmt.Printf("    %-64s %7d (%4.1f%%)\n", top[i].k, top[i].v, 100*float64(top[i].v)/float64(nlines))
	}
}

func firstInsn(fn *binfo.Func, pc uint64) []byte {
	in, err := x86asmLen(fn.Code[pc-fn.Addr:])
	if err != nil {
		return nil
	}
	return fn.Code[pc-fn.Addr : pc-fn.Addr+uint64(in)]
}

func err2s(err error) string {
	if err == nil {
		return ""
	}
	return reason(err)
}

// reason reduces an error from plan.AMD64At to its kind.
func reason(err error) string {
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i >= 0 && !strings.HasPrefix(s[i+2:], "0x") {
		s = s[i+2:]
	}
	for _, k := range []string{"async preemption point", "transfers control",
		"indirect jump", "branch at", "deferreturn", "fewer than 5 bytes",
		"decode at"} {
		if strings.Contains(s, k) {
			return k
		}
	}
	if strings.HasPrefix(s, "cannot relocate") {
		f := strings.Fields(s)
		if len(f) >= 3 {
			return strings.Join(f[:3], " ")
		}
	}
	return s
}

func x86asmLen(code []byte) (int, error) {
	in, err := x86asm.Decode(code, 64)
	return in.Len, err
}

// prologueEnds returns the PCs the line tables mark as a prologue's end.
func prologueEnds(f *elf.File, text *elf.Section) map[uint64]bool {
	d, err := f.DWARF()
	if err != nil {
		log.Fatal(err)
	}
	ends := map[uint64]bool{}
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
				break
			}
			if le.PrologueEnd && le.Address >= text.Addr &&
				le.Address < text.Addr+text.Size {
				ends[le.Address] = true
			}
		}
	}
	return ends
}

// amd64EntryStats classifies, for every function with a prologue end, the
// PC where dyninst injects an entry probe (the prologue end, past a MOV
// RSP, RBP), by what plan.AMD64At does with it, and compares it with the
// entry planner that patches the stack-bound check (plan.AMD64).
func amd64EntryStats(path string, f *elf.File, text *elf.Section) {
	bin, err := binfo.OpenFile(path)
	if err != nil {
		log.Fatal(err)
	}
	ends := prologueEnds(f, text)
	counts := map[string]int{}
	lens := map[int]int{}
	ops := map[string]int{}
	stackCheck := 0
	n := 0
	for _, sym := range bin.Funcs() {
		fn, err := bin.FuncCode(&sym)
		if err != nil {
			continue
		}
		pc := uint64(0)
		for a := fn.Addr; a < fn.Addr+uint64(len(fn.Code)); a++ {
			if ends[a] {
				pc = a
				break
			}
		}
		if pc == 0 {
			continue
		}
		if in, err := x86asm.Decode(fn.Code[pc-fn.Addr:], 64); err == nil &&
			in.Op == x86asm.MOV && in.Args[0] == x86asm.RBP &&
			in.Args[1] == x86asm.RSP {
			pc += uint64(in.Len)
		}
		n++
		if _, err := plan.AMD64(fn.Addr, fn.Code, fn.UnsafePoints, pc); err == nil {
			stackCheck++
		}
		class := "neither"
		if p, err := plan.AMD64At(fn, pc, plan.PatchJmp); err == nil {
			class = "jmp, several instructions"
			if p.Len == len(firstInsn(fn, pc)) {
				class = "jmp, one instruction"
			}
		} else if _, err := plan.AMD64At(fn, pc, plan.PatchTrap); err == nil {
			class = "int3 only"
		}
		counts[class]++
		if in, err := x86asm.Decode(fn.Code[pc-fn.Addr:], 64); err == nil {
			lens[in.Len]++
			if class == "int3 only" {
				ops[in.Op.String()]++
			}
		}
	}
	pct := func(a int) float64 { return 100 * float64(a) / float64(max(n, 1)) }
	fmt.Printf("%d functions with a prologue end\n", n)
	fmt.Printf("  stack-check patch (today)    %7d (%4.1f%%)\n", stackCheck, pct(stackCheck))
	fmt.Println("  at the injection PC:")
	for _, c := range []string{"jmp, one instruction", "jmp, several instructions",
		"int3 only", "neither"} {
		fmt.Printf("    %-26s %7d (%4.1f%%)\n", c, counts[c], pct(counts[c]))
	}
	fmt.Println("  length of the instruction at the injection PC:")
	for l := 1; l <= 15; l++ {
		if lens[l] > 0 {
			fmt.Printf("    %2d bytes %7d (%4.1f%%)\n", l, lens[l], pct(lens[l]))
		}
	}
	type kv struct {
		k string
		v int
	}
	var top []kv
	for k, v := range ops {
		top = append(top, kv{k, v})
	}
	sort.Slice(top, func(i, j int) bool { return top[i].v > top[j].v })
	fmt.Println("  int3-only instructions:")
	for i := 0; i < len(top) && i < 8; i++ {
		fmt.Printf("    %-10s %7d\n", top[i].k, top[i].v)
	}
}
