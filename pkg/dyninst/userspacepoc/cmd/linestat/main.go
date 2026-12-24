// Command linestat reports how many line-start PCs of an arm64 Go binary a
// line probe could patch: for every is_stmt row of the DWARF line tables
// inside .text, it decodes the instruction there and classifies it the way
// plan.ARM64At does.
package main

import (
	"debug/dwarf"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sort"

	"golang.org/x/arch/arm64/arm64asm"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: linestat <arm64 Go binary>")
	}
	f, err := elf.Open(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	if f.Machine != elf.EM_AARCH64 {
		log.Fatal("not an arm64 binary")
	}
	text := f.Section(".text")
	code, err := text.Data()
	if err != nil {
		log.Fatal(err)
	}
	d, err := f.DWARF()
	if err != nil {
		log.Fatal(err)
	}
	pcs := map[uint64]bool{}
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
			if le.IsStmt && !le.EndSequence &&
				le.Address >= text.Addr && le.Address+4 <= text.Addr+text.Size {
				pcs[le.Address] = true
			}
		}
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
