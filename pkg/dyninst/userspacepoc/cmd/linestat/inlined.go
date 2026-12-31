package main

import (
	"debug/dwarf"
	"debug/elf"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/plan"
)

// inlinedCopy is a DW_TAG_inlined_subroutine: a copy of a function that the
// compiler inlined into another.
type inlinedCopy struct {
	origin dwarf.Offset
	pc     uint64 // dyninst's injection PC: the start of the first range.
}

// amd64InlinedStats plans an entry probe at every inlined copy of a
// function, at the PC dyninst picks for it, in two ways: as an out-of-line
// entry probe is planned (plan.AMD64, which patches the enclosing function's
// stack-bound check and runs the instructions up to the copy from a stub),
// and as the driver plans it (plan.AMD64At, a patch at the copy itself). It reports the
// copies and the functions, by whether all their copies can be patched.
func amd64InlinedStats(path string, f *elf.File, prefix string) {
	bin, err := binfo.OpenFile(path)
	if err != nil {
		log.Fatal(err)
	}
	d, err := f.DWARF()
	if err != nil {
		log.Fatal(err)
	}
	names := map[dwarf.Offset]string{}
	outOfLine := map[dwarf.Offset]bool{}
	var copies []inlinedCopy
	r := d.Reader()
	for {
		e, err := r.Next()
		if err != nil {
			log.Fatal(err)
		}
		if e == nil {
			break
		}
		switch e.Tag {
		case dwarf.TagSubprogram:
			if n, ok := e.Val(dwarf.AttrName).(string); ok {
				names[e.Offset] = n
			}
			if o, ok := e.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset); ok &&
				e.Val(dwarf.AttrLowpc) != nil {
				outOfLine[o] = true
			}
		case dwarf.TagInlinedSubroutine:
			o, ok := e.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset)
			if !ok {
				continue
			}
			rs, err := d.Ranges(e)
			if err != nil || len(rs) == 0 {
				continue
			}
			copies = append(copies, inlinedCopy{o, rs[0][0]})
		}
	}

	type fnStat struct {
		copies, check, at int
	}
	fns := map[dwarf.Offset]*fnStat{}
	checkWhy := map[string]int{}
	atWhy := map[string]int{}
	n, check, jmp, trap := 0, 0, 0, 0
	code := map[string]*binfo.Func{}
	for _, c := range copies {
		name := names[c.origin]
		if !strings.HasPrefix(name, prefix) || isRuntime(name) {
			continue
		}
		encl, err := bin.FuncAt(c.pc)
		if err != nil {
			continue
		}
		fn := code[encl]
		if fn == nil {
			if fn, err = bin.LookupFuncCode(encl); err != nil {
				continue
			}
			code[encl] = fn
		}
		if isRuntime(encl) || fn.Flag&(binfo.FuncFlagAsm|binfo.FuncFlagSPWrite|
			binfo.FuncFlagTopFrame) != 0 {
			continue
		}
		n++
		st := fns[c.origin]
		if st == nil {
			st = &fnStat{}
			fns[c.origin] = st
		}
		st.copies++
		_, errCheck := plan.AMD64(fn.Addr, fn.Code, fn.UnsafePoints, c.pc)
		if errCheck == nil {
			check++
			st.check++
		} else {
			checkWhy[entryReason(errCheck)]++
		}
		at := "jmp"
		_, errAt := plan.AMD64At(fn, c.pc, plan.PatchJmp)
		if errAt == nil {
			jmp++
			st.at++
		} else if _, errAt = plan.AMD64At(fn, c.pc, plan.PatchTrap); errAt == nil {
			at = "int3"
			trap++
			st.at++
		} else {
			at = errAt.Error()
			atWhy[reason(errAt)]++
		}
		if showRE != nil && showRE.MatchString(name) {
			fmt.Printf("%s in %s at +%#x: from the check %v; at the copy %s\n", name, encl,
				c.pc-fn.Addr, errCheck, at)
		}
	}
	pct := func(a, b int) string { return fmt.Sprintf("%5.1f%%", 100*float64(a)/float64(max(b, 1))) }
	fmt.Printf("inlined copies of functions named %q*, outside the runtime: %d\n", prefix, n)
	fmt.Printf("  from the enclosing function's stack-bound check: %7d %s\n", check, pct(check, n))
	printWhy(checkWhy, n)
	fmt.Printf("  at the copy (as a line probe): %7d %s\n", jmp+trap, pct(jmp+trap, n))
	fmt.Printf("    jmp  %7d %s\n", jmp, pct(jmp, n))
	fmt.Printf("    int3 %7d %s\n", trap, pct(trap, n))
	printWhy(atWhy, n)

	var all, ool, allCheck, allAt, oolCheck, oolAt int
	for o, st := range fns {
		all++
		okCheck, okAt := st.check == st.copies, st.at == st.copies
		if okCheck {
			allCheck++
		}
		if okAt {
			allAt++
		}
		if outOfLine[o] {
			ool++
			if okCheck {
				oolCheck++
			}
			if okAt {
				oolAt++
			}
		}
	}
	fmt.Printf("functions with inlined copies: %d (%d of them also out of line)\n", all, ool)
	fmt.Printf("  every copy patchable from the check: %7d %s (out of line too: %d %s)\n",
		allCheck, pct(allCheck, all), oolCheck, pct(oolCheck, ool))
	fmt.Printf("  every copy patchable at the copy:     %7d %s (out of line too: %d %s)\n",
		allAt, pct(allAt, all), oolAt, pct(oolAt, ool))
}

func isRuntime(name string) bool {
	for _, p := range []string{"runtime.", "internal/", "sync/atomic.", "unsafe."} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// entryReason reduces an error from plan.AMD64 to its kind.
func entryReason(err error) string {
	s := err.Error()
	for _, k := range []string{"transfers control", "no stack-bound check",
		"is not after the stack-bound check", "branch at", "not an instruction boundary",
		"cannot relocate", "unsafe"} {
		if strings.Contains(s, k) {
			return k
		}
	}
	return s
}

func printWhy(why map[string]int, n int) {
	type kv struct {
		k string
		v int
	}
	var l []kv
	for k, v := range why {
		l = append(l, kv{k, v})
	}
	sort.Slice(l, func(i, j int) bool { return l[i].v > l[j].v })
	for i, e := range l {
		if i == 6 {
			break
		}
		fmt.Printf("      refused: %-40s %7d %5.1f%%\n", e.k, e.v, 100*float64(e.v)/float64(max(n, 1)))
	}
}
