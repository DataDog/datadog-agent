package plan

import (
	"encoding/binary"
	"strings"
	"testing"

	"golang.org/x/arch/x86/x86asm"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
)

const (
	testFn    = 0x401000
	testTramp = 0x500000
)

func testFunc(code []byte, unsafe ...uint64) *binfo.Func {
	ups := []binfo.PCRange{{Start: testFn, End: ^uint64(0), Value: binfo.UnsafePointSafe}}
	for _, pc := range unsafe {
		ups = append([]binfo.PCRange{{Start: pc, End: pc + 1, Value: binfo.UnsafePointUnsafe}}, ups...)
	}
	return &binfo.Func{Addr: testFn, Code: code, UnsafePoints: ups}
}

// stubTail decodes the displaced part of a line stub.
func stubTail(t *testing.T, p *Plan) ([]x86asm.Inst, []byte) {
	t.Helper()
	stub, err := p.StubAMD64(testTramp, 0x600000, 1 /* probeID */)
	if err != nil {
		t.Fatal(err)
	}
	var out []x86asm.Inst
	for off := stubDisplacedAMD64; off < len(stub) && stub[off] != 0xcc; {
		in, err := x86asm.Decode(stub[off:], 64)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, in)
		off += in.Len
	}
	return out, stub
}

func TestAMD64AtRegionNeedsUnsafeInterior(t *testing.T) {
	code := []byte{
		0x48, 0x8b, 0x08, // MOV RCX, [RAX]
		0x48, 0x8b, 0x50, 0x10, // MOV RDX, [RAX+16]
		0xc3, // RET
	}
	// The second instruction is an async-preemption point: only an int3.
	p, err := AMD64At(testFunc(code), testFn, PatchAuto)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Trap() || p.Len != 1 || p.relocLen != 3 {
		t.Fatalf("got trap %v len %d reloc %d", p.Trap(), p.Len, p.relocLen)
	}
	if _, err := AMD64At(testFunc(code), testFn, PatchJmp); err == nil ||
		!strings.Contains(err.Error(), "async preemption point") {
		t.Fatalf("PatchJmp: got %v", err)
	}
	ins, _ := stubTail(t, p)
	if len(ins) != 2 || ins[0].Op != x86asm.MOV || ins[1].Op != x86asm.JMP ||
		uint64(testTramp+stubDisplacedAMD64+3+5)+uint64(ins[1].Args[0].(x86asm.Rel)) != testFn+3 {
		t.Fatalf("stub: %v", ins)
	}

	// With the interior unsafe, a 7-byte jmp region.
	p, err = AMD64At(testFunc(code, testFn+3), testFn, PatchAuto)
	if err != nil {
		t.Fatal(err)
	}
	if p.Trap() || p.Len != 7 || p.relocLen != 7 {
		t.Fatalf("got trap %v len %d reloc %d", p.Trap(), p.Len, p.relocLen)
	}

	// A branch into the interior rules the region out.
	br := append([]byte{0xeb, 0x03 /* JMP +3 */}, code...)
	p, err = AMD64At(testFunc(br, testFn+5), testFn+2, PatchAuto)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Trap() {
		t.Fatal("region with a branch into it")
	}
}

func TestAMD64AtRelocation(t *testing.T) {
	// LEA RAX, [RIP+0x100]: the displacement is adjusted.
	lea := []byte{0x48, 0x8d, 0x05, 0x00, 0x01, 0x00, 0x00, 0xc3}
	p, err := AMD64At(testFunc(lea), testFn, PatchAuto)
	if err != nil {
		t.Fatal(err)
	}
	if p.Trap() || p.Len != 7 {
		t.Fatalf("got trap %v len %d", p.Trap(), p.Len)
	}
	ins, _ := stubTail(t, p)
	m := ins[0].Args[1].(x86asm.Mem)
	if got := uint64(testTramp+stubDisplacedAMD64+7) + uint64(m.Disp); got != testFn+7+0x100 {
		t.Fatalf("LEA referent %#x", got)
	}

	// CALL rel32: push the original return address, then jump.
	call := []byte{0xe8, 0x10, 0x00, 0x00, 0x00, 0xc3}
	p, err = AMD64At(testFunc(call), testFn, PatchAuto)
	if err != nil {
		t.Fatal(err)
	}
	if p.relocLen != 0 {
		t.Fatalf("reloc %d", p.relocLen)
	}
	ins, stub := stubTail(t, p)
	if len(ins) != 2 || ins[0].Op != x86asm.PUSH || ins[1].Op != x86asm.JMP {
		t.Fatalf("stub: %v", ins)
	}
	lit := stubDisplacedAMD64 + 6 + int(ins[0].Args[0].(x86asm.Mem).Disp)
	if got := binary.LittleEndian.Uint64(stub[lit:]); got != testFn+5 {
		t.Fatalf("return address %#x", got)
	}
	if got := uint64(testTramp+stubDisplacedAMD64+11) + uint64(ins[1].Args[0].(x86asm.Rel)); got != testFn+5+0x10 {
		t.Fatalf("call target %#x", got)
	}

	// CALL RCX becomes JMP RCX after the push.
	p, err = AMD64At(testFunc([]byte{0xff, 0xd1, 0x90, 0x90, 0x90, 0xc3}, testFn+2, testFn+3, testFn+4), testFn, PatchJmp)
	if err == nil {
		t.Fatal("CALL before the end of the region")
	}
	p, err = AMD64At(testFunc([]byte{0x90, 0x90, 0x90, 0xff, 0xd1, 0xc3}, testFn+1, testFn+2, testFn+3), testFn, PatchJmp)
	if err != nil {
		t.Fatal(err)
	}
	if ins, _ = stubTail(t, p); len(ins) != 5 || ins[4].Op != x86asm.JMP || ins[4].Args[0] != x86asm.RCX {
		t.Fatalf("stub: %v", ins)
	}
}
