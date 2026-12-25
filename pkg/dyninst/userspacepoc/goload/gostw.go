//go:build linux && (amd64 || arm64)

package goload

import (
	"debug/elf"
	"debug/gosym"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// Go's stop of the world for the runtime's patches (DYNPOC_GOSTW=1): a
// goroutine that the runtime's control thread asks to stop Go's world with
// runtime.stopTheWorld, instead of stopping every thread with signals (see
// gostw_attempt in runtime.c).
//
// The runtime does not let other packages link to stopTheWorld, so the
// goroutine finds it in the executable's symbol table and calls it through
// a func value that holds its address.

// gostwBox mirrors struct dynpoc_gostw in runtime.c.
type gostwBox struct {
	state       uint32
	ready       uint32
	stops       uint64
	timeouts    uint64
	maxWaitNs   uint64
	maxNs       uint64
	maxTakeNs   uint64
	totalTakeNs uint64
	totalWaitNs uint64
	totalNs     uint64
	over10ms    uint64
}

// GoSTWStat holds what the goroutine and the control thread measured, in
// nanoseconds: the take is from the request to the goroutine taking it, the
// wait from the request to the world stopped, the stop from the request to
// the world started again.
type GoSTWStat struct {
	Stops, Timeouts, Over10ms       uint64
	MaxTake, MaxWait, MaxStop       uint64
	TotalTake, TotalWait, TotalStop uint64
}

// The states of gostwBox.state (GOSTW_* in runtime.c).
const (
	gostwIdle     = 0
	gostwReq      = 1
	gostwStopping = 2
	gostwStopped  = 3
	gostwDone     = 4
)

// worldStop stands for runtime.worldStop, which stopTheWorld returns and
// startTheWorld takes back since Go 1.22: a stwReason (uint8) and one int64
// (1.22) or three (1.23 to 1.27), which Go passes in integer registers. This
// struct takes the first register and every other integer register of
// amd64's 9 (arm64 has 16), so whatever runtime.worldStop holds comes back
// from stopTheWorld and goes to startTheWorld unchanged, and the registers
// it does not use carry values the callee ignores. In Go 1.21, which has
// stwReason, stopTheWorld returns nothing and startTheWorld takes nothing,
// so the same calls work. Its fields must stay separate: Go passes an array
// of more than one element on the stack.
type worldStop struct {
	reason                         uint8
	r1, r2, r3, r4, r5, r6, r7, r8 int64
}

var (
	gostw *gostwBox
	// The func values' code pointers: a func value points at a word that
	// holds the function's address.
	stopPC, startPC uintptr
	stopFn          func(reason uint8) worldStop
	startFn         func(w worldStop)
)

// GoSTWStats returns the stops the goroutine served; zero if it did not
// start.
func GoSTWStats() GoSTWStat {
	b := gostw
	if b == nil {
		return GoSTWStat{}
	}
	return GoSTWStat{
		Stops: atomic.LoadUint64(&b.stops), Timeouts: atomic.LoadUint64(&b.timeouts),
		Over10ms: atomic.LoadUint64(&b.over10ms),
		MaxTake:  atomic.LoadUint64(&b.maxTakeNs), MaxWait: atomic.LoadUint64(&b.maxWaitNs),
		MaxStop:   atomic.LoadUint64(&b.maxNs),
		TotalTake: atomic.LoadUint64(&b.totalTakeNs),
		TotalWait: atomic.LoadUint64(&b.totalWaitNs), TotalStop: atomic.LoadUint64(&b.totalNs),
	}
}

func startGoSTW(syms map[string]uintptr) error {
	box, ok := syms["dynpoc_gostw"]
	if !ok {
		return errors.New("no dynpoc_gostw in the image")
	}
	minor, err := goMinor(runtime.Version())
	if err != nil {
		return err
	}
	// stopTheWorld took a string before Go 1.21.
	if minor < 21 {
		return fmt.Errorf("%s: stopTheWorld's signature is not known",
			runtime.Version())
	}
	addrs, err := funcAddrs("runtime.stopTheWorld", "runtime.startTheWorld")
	if err != nil {
		return err
	}
	stopPC, startPC = addrs[0], addrs[1]
	*(*unsafe.Pointer)(unsafe.Pointer(&stopFn)) = unsafe.Pointer(&stopPC)
	*(*unsafe.Pointer)(unsafe.Pointer(&startFn)) = unsafe.Pointer(&startPC)
	// The struct is in the image's mapping, which Go's heap does not own and
	// which is never unmapped (go vet cannot know).
	gostw = (*gostwBox)(unsafe.Pointer(box))
	go serveGoSTW(gostw)
	return nil
}

// goMinor returns the minor version of a Go release name such as go1.27.5
// or go1.27rc1.
func goMinor(v string) (int, error) {
	rest, ok := strings.CutPrefix(v, "go1.")
	if !ok {
		return 0, fmt.Errorf("unknown Go version %q", v)
	}
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, fmt.Errorf("unknown Go version %q", v)
	}
	return n, nil
}

// funcAddrs returns the addresses of the named functions in this process,
// from the executable's symbol table, or, in a binary built without one
// (-ldflags=-s), from Go's function table (.gopclntab). Each address is
// checked against Go's own function table at run time: it must be the entry
// of a function of that name.
func funcAddrs(names ...string) ([]uintptr, error) {
	f, err := elf.Open("/proc/self/exe")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := symtabEntries(f)
	if err != nil {
		if entries, err = pclntabEntries(f); err != nil {
			return nil, err
		}
	}
	// The load bias, from a function of this package (PIE binaries load
	// anywhere).
	self := reflect.ValueOf(goMinor).Pointer()
	selfName := runtime.FuncForPC(self).Name()
	v, err := entries(selfName)
	if err != nil {
		return nil, err
	}
	bias := self - uintptr(v)
	out := make([]uintptr, len(names))
	for i, name := range names {
		v, err := entries(name)
		if err != nil {
			return nil, err
		}
		addr := uintptr(v) + bias
		fn := runtime.FuncForPC(addr)
		if fn == nil || fn.Name() != name || fn.Entry() != addr {
			return nil, fmt.Errorf("%s: %#x is not its entry", name, addr)
		}
		out[i] = addr
	}
	return out, nil
}

// symtabEntries looks functions up in the ELF symbol table.
func symtabEntries(f *elf.File) (func(string) (uint64, error), error) {
	syms, err := f.Symbols()
	if err != nil {
		return nil, fmt.Errorf("symbols: %w", err)
	}
	values := make(map[string]uint64, len(syms))
	for _, s := range syms {
		if elf.ST_TYPE(s.Info) == elf.STT_FUNC {
			values[s.Name] = s.Value
		}
	}
	return func(name string) (uint64, error) {
		v, ok := values[name]
		if !ok {
			return 0, fmt.Errorf("no symbol %s", name)
		}
		return v, nil
	}, nil
}

// pclntabEntries looks functions up in Go's function table, which stripped
// binaries keep.
func pclntabEntries(f *elf.File) (func(string) (uint64, error), error) {
	pcln, text := f.Section(".gopclntab"), f.Section(".text")
	if pcln == nil || text == nil {
		return nil, errors.New("no symbol table and no .gopclntab")
	}
	data, err := pcln.Data()
	if err != nil {
		return nil, fmt.Errorf(".gopclntab: %w", err)
	}
	t, err := gosym.NewTable(nil, gosym.NewLineTable(data, text.Addr))
	if err != nil {
		return nil, fmt.Errorf(".gopclntab: %w", err)
	}
	return func(name string) (uint64, error) {
		fn := t.LookupFunc(name)
		if fn == nil {
			return 0, fmt.Errorf("no function %s in .gopclntab", name)
		}
		return fn.Entry, nil
	}, nil
}

const (
	futexWait = 128 | 0 // FUTEX_WAIT_PRIVATE
	futexWake = 128 | 1 // FUTEX_WAKE_PRIVATE
)

// serveGoSTW serves the control thread's requests for good. While Go's
// world is stopped it makes only raw system calls: a syscall.Syscall would
// give up its P.
func serveGoSTW(b *gostwBox) {
	runtime.LockOSThread()
	atomic.StoreUint32(&b.ready, 1)
	for {
		s := atomic.LoadUint32(&b.state)
		if s != gostwReq {
			_, _, _ = syscall.Syscall6(syscall.SYS_FUTEX,
				uintptr(unsafe.Pointer(&b.state)), futexWait, uintptr(s), 0, 0, 0)
			continue
		}
		if !atomic.CompareAndSwapUint32(&b.state, gostwReq, gostwStopping) {
			continue
		}
		_, _, _ = syscall.RawSyscall6(syscall.SYS_FUTEX,
			uintptr(unsafe.Pointer(&b.state)), futexWake, 1<<31-1, 0, 0, 0)
		w := stopFn(0 /* reason: unknown */)
		atomic.StoreUint32(&b.state, gostwStopped)
		_, _, _ = syscall.RawSyscall6(syscall.SYS_FUTEX,
			uintptr(unsafe.Pointer(&b.state)), futexWake, 1<<31-1, 0, 0, 0)
		for atomic.LoadUint32(&b.state) == gostwStopped {
			_, _, _ = syscall.RawSyscall6(syscall.SYS_FUTEX,
				uintptr(unsafe.Pointer(&b.state)), futexWait, gostwStopped, 0, 0, 0)
		}
		startFn(w)
		atomic.StoreUint32(&b.state, gostwIdle)
		_, _, _ = syscall.RawSyscall6(syscall.SYS_FUTEX,
			uintptr(unsafe.Pointer(&b.state)), futexWake, 1<<31-1, 0, 0, 0)
	}
}
