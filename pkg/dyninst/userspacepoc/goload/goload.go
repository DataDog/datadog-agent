//go:build linux && (amd64 || arm64)

// Package goload starts the probe runtime (libdynpoc.so) inside the
// calling Go program without libc or the dynamic loader, so it works in
// static (CGO_ENABLED=0) binaries. It is what a tracer would do when Remote
// Config asks for probes: map the runtime from bytes it embeds and start
// it. The tracer then hands the runtime's shared memory to the agent, and
// serves the agent's requests on the connection it handed it over on
// (Runtime.Serve).
//
// The library is a self-contained ELF shared object: no dependencies,
// nothing undefined, only relative relocations (runtime/Makefile checks
// this), so loading it is mapping its segments, adding the load address to
// the relocated words and setting page protections.
package goload

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

// callC calls fn() with the stack pointer at stack and returns its int64
// result. fn follows the platform C ABI. It is NOSPLIT and makes no Go
// call, so it is safe with Go's world stopped.
func callC(fn, stack uintptr) int64

// cStackSize is the stack the runtime's entry points run on, below a guard
// page.
const cStackSize = 256 << 10

var (
	mu  sync.Mutex
	the *Runtime
	// failed is why Start failed once it mapped the image, which stays
	// mapped: the runtime may have installed signal handlers in it. Start
	// returns it again rather than map another copy.
	failed error
)

// Runtime is the probe runtime, started in this process.
type Runtime struct {
	fd int
	// The entry points of the image.
	exec, resume, stwBegin, stwAct, stwEnd uintptr
	// stack is the top of the C stack.
	stack uintptr
	// req is the image's dynpoc_req.
	req *cReq
	// stats is the image's dynpoc_stw_stats.
	stats *stwStats
	// serving serializes Serve: there is one request buffer.
	serving sync.Mutex
}

// Start maps the runtime image and starts it, and returns the runtime. If
// the runtime is already running, it returns the same one. The runtime
// patches only with Go's world stopped, so Start fails where it cannot stop
// it: before Go 1.21, or on a kernel without membarrier's SYNC_CORE
// (Linux 4.16).
func Start(image []byte) (*Runtime, error) {
	mu.Lock()
	defer mu.Unlock()
	if the != nil {
		return the, nil
	}
	if failed != nil {
		return nil, failed
	}
	if err := findSTW(); err != nil {
		return nil, fmt.Errorf("goload: Go's stop of the world: %w", err)
	}
	syms, err := load(image)
	if err != nil {
		return nil, err
	}
	rt, err := start(syms)
	if err != nil {
		failed = err
		return nil, err
	}
	the = rt
	return rt, nil
}

// start starts the runtime mapped at syms.
func start(syms map[string]uintptr) (*Runtime, error) {
	rt := &Runtime{}
	for _, e := range []struct {
		name string
		p    *uintptr
	}{
		{"dynpoc_start", nil}, {"dynpoc_exec", &rt.exec},
		{"dynpoc_resume", &rt.resume}, {"dynpoc_stw_begin", &rt.stwBegin},
		{"dynpoc_stw_act", &rt.stwAct}, {"dynpoc_stw_end", &rt.stwEnd},
		{"dynpoc_req", nil}, {"dynpoc_stw_stats", nil},
	} {
		a, ok := syms[e.name]
		if !ok {
			return nil, fmt.Errorf("goload: no %s in the image", e.name)
		}
		if e.p != nil {
			*e.p = a
		}
	}
	// The structs are in the image's mapping, which Go's heap does not own
	// and which is never unmapped (go vet cannot know).
	rt.req = (*cReq)(unsafe.Pointer(syms["dynpoc_req"]))
	rt.stats = (*stwStats)(unsafe.Pointer(syms["dynpoc_stw_stats"]))
	page := syscall.Getpagesize()
	stk, err := syscall.Mmap(-1, 0, page+cStackSize,
		syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		return nil, fmt.Errorf("goload: stack: %w", err)
	}
	if err := syscall.Mprotect(stk[:page], syscall.PROT_NONE); err != nil {
		_ = syscall.Munmap(stk)
		return nil, fmt.Errorf("goload: stack guard: %w", err)
	}
	// Once the runtime runs, the stack is never unmapped. A failed
	// dynpoc_start returned from it, and left nothing that runs on it.
	rt.stack = (uintptr(unsafe.Pointer(&stk[0])) + uintptr(page+cStackSize)) &^ 15
	r := callC(syms["dynpoc_start"], rt.stack)
	if r < 0 {
		_ = syscall.Munmap(stk)
		return nil, fmt.Errorf("goload: dynpoc_start: %w", syscall.Errno(-r))
	}
	rt.fd = int(r)
	return rt, nil
}

// Fd returns the file descriptor of the runtime's shared memory, for the
// agent. It stays open for the life of the process.
func (rt *Runtime) Fd() int { return rt.fd }

// load maps the image and returns the addresses of its exported functions
// and variables.
// The mapping is never unmapped.
// maxSpan bounds the address range of the image's segments.
const maxSpan = 64 << 20

func load(image []byte) (_ map[string]uintptr, retErr error) {
	f, err := elf.NewFile(bytes.NewReader(image))
	if err != nil {
		return nil, fmt.Errorf("goload: %w", err)
	}
	if f.Type != elf.ET_DYN || f.Class != elf.ELFCLASS64 {
		return nil, errors.New("goload: not a 64-bit shared object")
	}
	want := elf.EM_X86_64
	if runtime.GOARCH == "arm64" {
		want = elf.EM_AARCH64
	}
	if f.Machine != want {
		return nil, fmt.Errorf("goload: the image is for %v, not %s",
			f.Machine, runtime.GOARCH)
	}
	page := uint64(syscall.Getpagesize())
	var span uint64
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD {
			continue
		}
		if p.Filesz > p.Memsz || p.Memsz > maxSpan || p.Vaddr > maxSpan {
			return nil, errors.New("goload: malformed segment")
		}
		if p.Vaddr+p.Memsz > span {
			span = p.Vaddr + p.Memsz
		}
	}
	span = (span + page - 1) &^ (page - 1)
	if span == 0 || span > maxSpan {
		return nil, errors.New("goload: malformed segments")
	}
	mem, err := syscall.Mmap(-1, 0, int(span),
		syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		return nil, fmt.Errorf("goload: map: %w", err)
	}
	defer func() {
		if retErr != nil {
			_ = syscall.Munmap(mem)
		}
	}()
	base := uint64(uintptr(unsafe.Pointer(&mem[0])))
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD {
			continue
		}
		if _, err := p.ReadAt(mem[p.Vaddr:p.Vaddr+p.Filesz], 0); err != nil {
			return nil, fmt.Errorf("goload: segment: %w", err)
		}
	}
	if err := relocate(f, mem, base); err != nil {
		return nil, err
	}
	// Each page gets the union of the protections of the segments on it.
	prot := make([]int, span/page)
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD {
			continue
		}
		pr := 0
		if p.Flags&elf.PF_R != 0 {
			pr |= syscall.PROT_READ
		}
		if p.Flags&elf.PF_W != 0 {
			pr |= syscall.PROT_WRITE
		}
		if p.Flags&elf.PF_X != 0 {
			pr |= syscall.PROT_EXEC
		}
		for i := p.Vaddr / page; i < (p.Vaddr+p.Memsz+page-1)/page; i++ {
			prot[i] |= pr
		}
	}
	for i, pr := range prot {
		if pr&(syscall.PROT_WRITE|syscall.PROT_EXEC) ==
			syscall.PROT_WRITE|syscall.PROT_EXEC {
			return nil, fmt.Errorf("goload: page %#x would be writable and "+
				"executable: the library's segments share pages of %d bytes",
				uint64(i)*page, page)
		}
	}
	for i := 0; i < len(prot); {
		j := i
		for j < len(prot) && prot[j] == prot[i] {
			j++
		}
		lo, hi := uint64(i)*page, uint64(j)*page
		if err := syscall.Mprotect(mem[lo:hi], prot[i]); err != nil {
			return nil, fmt.Errorf("goload: mprotect: %w", err)
		}
		i = j
	}
	syms, err := f.DynamicSymbols()
	if err != nil {
		return nil, fmt.Errorf("goload: symbols: %w", err)
	}
	out := make(map[string]uintptr)
	for _, s := range syms {
		t := elf.ST_TYPE(s.Info)
		if s.Section != elf.SHN_UNDEF &&
			(t == elf.STT_FUNC || t == elf.STT_OBJECT) && s.Value < span {
			out[s.Name] = uintptr(base + s.Value)
		}
	}
	return out, nil
}

func relocate(f *elf.File, mem []byte, base uint64) error {
	var relative uint32
	switch f.Machine {
	case elf.EM_X86_64:
		relative = uint32(elf.R_X86_64_RELATIVE)
	case elf.EM_AARCH64:
		relative = uint32(elf.R_AARCH64_RELATIVE)
	default:
		return fmt.Errorf("goload: unsupported machine %v", f.Machine)
	}
	for _, s := range f.Sections {
		if s.Type == elf.SHT_REL {
			return fmt.Errorf("goload: unsupported REL section %s", s.Name)
		}
		if s.Type != elf.SHT_RELA {
			continue
		}
		d, err := s.Data()
		if err != nil {
			return fmt.Errorf("goload: %s: %w", s.Name, err)
		}
		for i := 0; i+24 <= len(d); i += 24 {
			off := binary.LittleEndian.Uint64(d[i:])
			info := binary.LittleEndian.Uint64(d[i+8:])
			addend := binary.LittleEndian.Uint64(d[i+16:])
			if uint32(info) != relative {
				return fmt.Errorf("goload: unsupported relocation type %d",
					uint32(info))
			}
			if off+8 > uint64(len(mem)) {
				return errors.New("goload: relocation out of range")
			}
			binary.LittleEndian.PutUint64(mem[off:], base+addend)
		}
	}
	return nil
}
