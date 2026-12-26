// Command entrystat counts, for every function of a Go binary, whether the
// agent would plan an entry probe there, and why not. It picks the injection
// PC as dyninst does (pickCallInjectionPoint), applies the driver's
// package and flag refusals, and then runs plan.AMD64 or plan.ARM64.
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

var runtimePackages = []string{
	"runtime.", "runtime/internal/", "internal/runtime/", "internal/abi.",
	"internal/bytealg.", "internal/cpu.", "internal/chacha8rand.",
	"internal/goarch.", "internal/goos.",
}

// lines are the PCs of a function's line rows, sorted, and its prologue end.
type lines struct {
	pcs         []uint64
	prologueEnd uint64
}

func lineTable(f *elf.File) map[uint64]*lines {
	d, err := f.DWARF()
	if err != nil {
		log.Fatal(err)
	}
	var all []dwarf.LineEntry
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
		for {
			var le dwarf.LineEntry
			if err := lr.Next(&le); err != nil {
				if err != io.EOF {
					log.Print(err)
				}
				break
			}
			if !le.EndSequence {
				all = append(all, le)
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Address < all[j].Address })
	out := map[uint64]*lines{}
	_ = out
	return groupRows(all)
}

var rows []dwarf.LineEntry

func groupRows(all []dwarf.LineEntry) map[uint64]*lines {
	rows = all
	return nil
}

// funcLines returns the line rows within [lo, hi).
func funcLines(lo, hi uint64) lines {
	i := sort.Search(len(rows), func(i int) bool { return rows[i].Address >= lo })
	var l lines
	for ; i < len(rows) && rows[i].Address < hi; i++ {
		if n := len(l.pcs); n == 0 || l.pcs[n-1] != rows[i].Address {
			l.pcs = append(l.pcs, rows[i].Address)
		}
		if rows[i].PrologueEnd && l.prologueEnd == 0 {
			l.prologueEnd = rows[i].Address
		}
	}
	return l
}

var hexRE = regexp.MustCompile(`[+]?0x[0-9a-f]+|-?\d+\(|\$-?0x[0-9a-f]+|#-?0x[0-9a-f]+|#-?\d+`)

func reason(err error) string {
	s := err.Error()
	switch {
	case strings.HasPrefix(s, "no stack-bound check"):
		return "no stack-bound check"
	case strings.Contains(s, "PC-relative"):
		f := strings.Fields(s[strings.Index(s, "before the injection pc"):])
		if len(f) >= 4 {
			return "pc-relative before injection pc: " + strings.TrimSuffix(f[3], ",")
		}
		return "pc-relative before injection pc"
	}
	s = hexRE.ReplaceAllString(s, "N")
	if len(s) > 90 {
		s = s[:90]
	}
	return s
}

// noCheckKind says what kind of function has no stack-bound check.
func noCheckKind(arch elf.Machine, fn *binfo.Func, frameless bool) string {
	if frameless {
		return "frameless (no prologue end)"
	}
	if arch == elf.EM_X86_64 {
		in, err := x86asm.Decode(fn.Code, 64)
		if err == nil && in.Op == x86asm.LEA && in.Args[0] == x86asm.R12 {
			return "huge frame"
		}
		if err == nil && in.Op == x86asm.MOV && in.Args[0] == x86asm.R12 {
			return "huge frame"
		}
		return "framed, no check (nosplit?)"
	}
	if len(fn.Code) >= 4 {
		in, err := arm64asm.Decode(fn.Code[:4])
		if err == nil && strings.Contains(in.String(), "X28") {
			return "other check"
		}
	}
	return "framed, no check (nosplit?)"
}

func main() {
	verbose := flag.String("v", "", "print the functions with this reason")
	flag.Parse()
	path := flag.Arg(0)
	f, err := elf.Open(path)
	if err != nil {
		log.Fatal(err)
	}
	lineTable(f)
	bin, err := binfo.OpenFile(path)
	if err != nil {
		log.Fatal(err)
	}
	amd64 := f.Machine == elf.EM_X86_64
	counts := map[string]int{}
	user := 0
	ok := 0
	total := 0
	small := map[string]int{}
	for _, sym := range bin.Funcs() {
		fn, err := bin.FuncCode(&sym)
		if err != nil {
			counts["(no func info)"]++
			total++
			continue
		}
		total++
		rt := false
		for _, p := range runtimePackages {
			if strings.HasPrefix(fn.Name, p) {
				rt = true
			}
		}
		switch {
		case rt:
			counts["refused: Go runtime package"]++
			continue
		case strings.Contains(fn.Name, "goload."):
			counts["refused: goload"]++
			continue
		case fn.Flag&(binfo.FuncFlagAsm|binfo.FuncFlagSPWrite|binfo.FuncFlagTopFrame) != 0:
			counts["refused: assembly / SP-writing"]++
			continue
		}
		user++
		l := funcLines(fn.Addr, fn.Addr+uint64(len(fn.Code)))
		if len(l.pcs) == 0 {
			counts["no line info"]++
			continue
		}
		frameless := l.prologueEnd == 0
		pc := l.prologueEnd
		if pc == 0 {
			pc = fn.Addr
		}
		if !frameless {
			if amd64 {
				if in, err := x86asm.Decode(fn.Code[pc-fn.Addr:], 64); err == nil &&
					in.Op == x86asm.MOV && in.Args[0] == x86asm.RBP && in.Args[1] == x86asm.RSP {
					pc += uint64(in.Len)
				}
			} else {
				for i, p := range l.pcs {
					if p == l.prologueEnd && i+1 < len(l.pcs) {
						pc = l.pcs[i+1]
						break
					}
				}
			}
		}
		if amd64 {
			_, err = plan.AMD64(fn.Addr, fn.Code, fn.UnsafePoints, pc)
		} else {
			_, err = plan.ARM64(fn.Addr, fn.Code, pc)
		}
		if err == nil {
			ok++
			counts["ok"]++
			continue
		}
		r := reason(err)
		if r == "no stack-bound check" && frameless && pc == fn.Addr {
			var lp *plan.Plan
			if amd64 {
				lp, err = plan.AMD64At(fn, pc, plan.PatchAuto)
			} else {
				lp, err = plan.ARM64At(fn.Addr, fn.Code, pc)
			}
			switch {
			case err != nil:
				r = "frameless, line plan fails: " + reason(err)
			case lp.Trap():
				r = "frameless, line plan: int3"
			default:
				r = "frameless, line plan: jmp"
			}
		} else if r == "no stack-bound check" {
			r += ": " + noCheckKind(f.Machine, fn, frameless)
		}
		counts[r]++
		if len(fn.Code) <= 64 {
			small[r]++
		}
		if *verbose != "" && strings.Contains(r, *verbose) {
			fmt.Printf("  %s (%d bytes)\n", fn.Name, len(fn.Code))
		}
		_ = errors.New
	}
	fmt.Printf("%s: %d functions, %d outside the runtime/asm/goload refusals\n",
		path, total, user)
	type kv struct {
		k string
		v int
	}
	var kvs []kv
	for k, v := range counts {
		kvs = append(kvs, kv{k, v})
	}
	sort.Slice(kvs, func(i, j int) bool { return kvs[i].v > kvs[j].v })
	for _, e := range kvs {
		fmt.Printf("  %7d  %5.1f%% of all  %5.1f%% of user   (<=64B: %d)  %s\n",
			e.v, 100*float64(e.v)/float64(total), 100*float64(e.v)/float64(user),
			small[e.k], e.k)
	}
}
