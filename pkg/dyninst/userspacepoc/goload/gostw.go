//go:build linux && (amd64 || arm64)

package goload

import (
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Go's stop of the world for the runtime's patches (the default;
// DYNPOC_GOSTW=0 keeps the signal stop): a
// goroutine that the runtime's control thread asks to stop Go's world with
// runtime.stopTheWorld, instead of stopping every thread with signals (see
// gostw_attempt in runtime.c).
//
// The runtime does not let other packages link to stopTheWorld, so the
// goroutine finds it in Go's function table and calls it through a func
// value that holds its address.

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

// The argument sizes (in bytes, as Go's function table records them for
// tracebacks) of stopTheWorld and startTheWorld for each signature that the
// calls in serveGoSTW handle, read from each release's toolchain. The size
// does not count results, but startTheWorld takes back the worldStop that
// stopTheWorld returns, so its size tells the worldStop.
var knownSTWArgs = []struct {
	stop, start int32
	releases    string
}{
	{8, 0, "Go 1.21"},
	{8, 16, "Go 1.22"},
	{8, 32, "Go 1.23 to 1.27"},
}

func startGoSTW(syms map[string]uintptr) error {
	box, ok := syms["dynpoc_gostw"]
	if !ok {
		return errors.New("no dynpoc_gostw in the image")
	}
	t0 := time.Now()
	stop, start, err := GoSTWFuncs()
	if err != nil {
		return err
	}
	took := time.Since(t0)
	known := false
	for _, k := range knownSTWArgs {
		known = known || (k.stop == stop.Args && k.start == start.Args)
	}
	if !known {
		return fmt.Errorf("%s: stopTheWorld and startTheWorld take %d and %d "+
			"bytes of arguments, not a known signature", runtime.Version(),
			stop.Args, start.Args)
	}
	stopPC, startPC = stop.Entry, start.Entry
	*(*unsafe.Pointer)(unsafe.Pointer(&stopFn)) = unsafe.Pointer(&stopPC)
	*(*unsafe.Pointer)(unsafe.Pointer(&startFn)) = unsafe.Pointer(&startPC)
	// The struct is in the image's mapping, which Go's heap does not own and
	// which is never unmapped (go vet cannot know).
	gostw = (*gostwBox)(unsafe.Pointer(box))
	go serveGoSTW(gostw)
	fmt.Fprintf(os.Stderr, "goload: Go's stop of the world: found "+
		"stopTheWorld and startTheWorld in %v\n", took.Round(time.Microsecond))
	return nil
}

// GoFunc is a function of this process, as Go's function table describes it.
type GoFunc struct {
	Name  string
	Entry uintptr
	// The size of its arguments and results, in bytes.
	Args int32
}

// GoSTWFuncs returns runtime.stopTheWorld and runtime.startTheWorld.
func GoSTWFuncs() (stop, start GoFunc, err error) {
	fs, err := findGoFuncs("runtime.stopTheWorld", "runtime.startTheWorld")
	if err != nil {
		return GoFunc{}, GoFunc{}, err
	}
	return fs[0], fs[1], nil
}

// The layout of Go's function table, the same from Go 1.18 to 1.27:
// runtime.pcHeader, the functab entries that follow it at pclnOffset, and
// the leading fields of runtime._func.
type pcHeader struct {
	magic          uint32
	pad1, pad2     uint8
	minLC          uint8
	ptrSize        uint8
	nfunc          int
	nfiles         uint
	textStart      uintptr
	funcnameOffset uintptr
	cuOffset       uintptr
	filetabOffset  uintptr
	pctabOffset    uintptr
	pclnOffset     uintptr
}

type functab struct {
	entryOff, funcOff uint32
}

type funcHead struct {
	entryOff uint32
	nameOff  int32
	args     int32
}

// findGoFuncs looks the named functions up in this process's copy of Go's
// function table (.gopclntab, which every Go binary has, stripped or not),
// in place: nothing is copied. Each address it returns is checked against
// the runtime's own lookup (runtime.FuncForPC).
func findGoFuncs(names ...string) ([]GoFunc, error) {
	// /proc/self names the thread group leader, whose exe and auxv fail once
	// it has exited; the calling thread's are the process's too.
	f, err := elf.Open("/proc/thread-self/exe")
	if err != nil {
		return nil, err
	}
	// Linkers before Go 1.26 name it so in PIE binaries.
	sec, entry := f.Section(".gopclntab"), f.Entry
	if sec == nil {
		sec = f.Section(".data.rel.ro.gopclntab")
	}
	f.Close()
	if sec == nil {
		return nil, errors.New("no .gopclntab")
	}
	atEntry, err := auxvEntry()
	if err != nil {
		return nil, err
	}
	// The load bias (PIE binaries load anywhere).
	hdr := (*pcHeader)(unsafe.Pointer(uintptr(sec.Addr) + atEntry - uintptr(entry)))
	if (hdr.magic != 0xfffffff0 && hdr.magic != 0xfffffff1) || hdr.ptrSize != 8 ||
		hdr.nfunc <= 0 {
		return nil, fmt.Errorf(".gopclntab: unknown header (magic %#x)", hdr.magic)
	}
	base := unsafe.Pointer(hdr)
	tab := unsafe.Add(base, hdr.pclnOffset)
	ftab := unsafe.Slice((*functab)(tab), hdr.nfunc)
	nameAt := func(off int32) string {
		p := (*byte)(unsafe.Add(base, hdr.funcnameOffset+uintptr(off)))
		n := 0
		for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
			n++
		}
		return unsafe.String(p, n)
	}
	// Entry offsets are from the start of the text; this package's own
	// function gives where that is.
	self := reflect.ValueOf(findGoFuncs).Pointer()
	selfName := runtime.FuncForPC(self).Name()
	want := append([]string{selfName}, names...)
	found := make([]*funcHead, len(want))
	for i := range ftab {
		fh := (*funcHead)(unsafe.Add(tab, ftab[i].funcOff))
		name := nameAt(fh.nameOff)
		for j, w := range want {
			if found[j] == nil && name == w {
				found[j] = fh
			}
		}
	}
	for j, fh := range found {
		if fh == nil {
			return nil, fmt.Errorf("no function %s in .gopclntab", want[j])
		}
	}
	text := self - uintptr(found[0].entryOff)
	out := make([]GoFunc, len(names))
	for i, name := range names {
		fh := found[i+1]
		addr := text + uintptr(fh.entryOff)
		fn := runtime.FuncForPC(addr)
		if fn == nil || fn.Name() != name || fn.Entry() != addr {
			return nil, fmt.Errorf("%s: %#x is not its entry", name, addr)
		}
		out[i] = GoFunc{Name: name, Entry: addr, Args: fh.args}
	}
	return out, nil
}

// auxvEntry returns the program's entry point where it was loaded
// (AT_ENTRY).
func auxvEntry() (uintptr, error) {
	b, err := os.ReadFile("/proc/thread-self/auxv")
	if err != nil {
		return 0, err
	}
	for i := 0; i+16 <= len(b); i += 16 {
		if binary.LittleEndian.Uint64(b[i:]) == 9 { // AT_ENTRY
			return uintptr(binary.LittleEndian.Uint64(b[i+8:])), nil
		}
	}
	return 0, errors.New("no AT_ENTRY in /proc/thread-self/auxv")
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
