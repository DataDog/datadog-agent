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
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"
)

// Go's stop of the world for the runtime's patches: the control goroutine
// (Serve) stops Go's world with runtime.stopTheWorld around each change of
// program text.
//
// The runtime does not let other packages link to stopTheWorld, so goload
// finds it in Go's function table and calls it through a func value that
// holds its address.

// stwStats mirrors struct dynpoc_stw_stats in runtime.c.
type stwStats struct {
	stops                uint64
	maxNs, maxWaitNs     uint64
	totalNs, totalWaitNs uint64
	over10ms             uint64
}

// GoSTWStat holds the stops of the world, in nanoseconds: the wait is from
// just before the stop to the world stopped, the stop from just before the
// stop to just after the start.
type GoSTWStat struct {
	Stops, Over10ms      uint64
	MaxWait, MaxStop     uint64
	TotalWait, TotalStop uint64
}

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
	// The func values' code pointers: a func value points at a word that
	// holds the function's address.
	stopPC, startPC uintptr
	stopFn          func(reason uint8) worldStop
	startFn         func(w worldStop)
)

// GoSTWStats returns the stops of the world the runtime's patches made;
// zero if the runtime did not start.
func GoSTWStats() GoSTWStat {
	mu.Lock()
	rt := the
	mu.Unlock()
	if rt == nil {
		return GoSTWStat{}
	}
	b := rt.stats
	return GoSTWStat{
		Stops: atomic.LoadUint64(&b.stops), Over10ms: atomic.LoadUint64(&b.over10ms),
		MaxWait: atomic.LoadUint64(&b.maxWaitNs), MaxStop: atomic.LoadUint64(&b.maxNs),
		TotalWait: atomic.LoadUint64(&b.totalWaitNs),
		TotalStop: atomic.LoadUint64(&b.totalNs),
	}
}

// The argument sizes (in bytes, as Go's function table records them for
// tracebacks) of stopTheWorld and startTheWorld for each Go minor release
// whose signature Runtime.stopped handles, read from each release's
// toolchain. The size does not count results, but startTheWorld takes back
// the worldStop that stopTheWorld returns, so its size tells the worldStop.
// A release that is not listed is refused, even with a known size: its
// worldStop could hold the same number of bytes in another layout.
var knownSTWArgs = map[int]struct{ stop, start int32 }{
	21: {8, 0},
	22: {8, 16},
	23: {8, 32}, 24: {8, 32}, 25: {8, 32}, 26: {8, 32}, 27: {8, 32},
}

// goMinor returns N for a Go release named go1.N or go1.N.P (and their
// pre-releases, such as go1.N rc1), or -1, as for development builds.
func goMinor(version string) int {
	v, ok := strings.CutPrefix(version, "go1.")
	if !ok {
		return -1
	}
	end := 0
	for end < len(v) && v[end] >= '0' && v[end] <= '9' {
		end++
	}
	n, err := strconv.Atoi(v[:end])
	if err != nil {
		return -1
	}
	return n
}

// findSTW sets stopFn and startFn.
func findSTW() error {
	if stopFn != nil {
		return nil
	}
	t0 := time.Now()
	stop, start, err := GoSTWFuncs()
	if err != nil {
		return err
	}
	took := time.Since(t0)
	k, ok := knownSTWArgs[goMinor(runtime.Version())]
	if !ok {
		return fmt.Errorf("%s: not a Go release whose stopTheWorld is known",
			runtime.Version())
	}
	if k.stop != stop.Args || k.start != start.Args {
		return fmt.Errorf("%s: stopTheWorld and startTheWorld take %d and %d "+
			"bytes of arguments, not %d and %d", runtime.Version(),
			stop.Args, start.Args, k.stop, k.start)
	}
	stopPC, startPC = stop.Entry, start.Entry
	*(*unsafe.Pointer)(unsafe.Pointer(&stopFn)) = unsafe.Pointer(&stopPC)
	*(*unsafe.Pointer)(unsafe.Pointer(&startFn)) = unsafe.Pointer(&startPC)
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
	// Every offset is checked against the section's size, so that a table
	// in an unknown layout gives an error rather than a fault.
	size := uintptr(sec.Size)
	if hdr.pclnOffset >= size ||
		size-hdr.pclnOffset < unsafe.Sizeof(funcHead{}) ||
		uintptr(hdr.nfunc) > (size-hdr.pclnOffset)/unsafe.Sizeof(functab{}) ||
		hdr.funcnameOffset >= size {
		return nil, errors.New(".gopclntab: offsets past its end")
	}
	base := unsafe.Pointer(hdr)
	tab := unsafe.Add(base, hdr.pclnOffset)
	ftab := unsafe.Slice((*functab)(tab), hdr.nfunc)
	nameAt := func(off int32) (string, bool) {
		at := hdr.funcnameOffset + uintptr(off)
		if off < 0 || at >= size {
			return "", false
		}
		p := (*byte)(unsafe.Add(base, at))
		n := 0
		for at+uintptr(n) < size && *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
			n++
		}
		return unsafe.String(p, n), at+uintptr(n) < size
	}
	// Entry offsets are from the start of the text; this package's own
	// function gives where that is.
	self := reflect.ValueOf(findGoFuncs).Pointer()
	selfName := runtime.FuncForPC(self).Name()
	want := append([]string{selfName}, names...)
	found := make([]*funcHead, len(want))
	for i := range ftab {
		off := uintptr(ftab[i].funcOff)
		if off > size-hdr.pclnOffset-unsafe.Sizeof(funcHead{}) {
			return nil, errors.New(".gopclntab: a function past its end")
		}
		fh := (*funcHead)(unsafe.Add(tab, off))
		name, ok := nameAt(fh.nameOff)
		if !ok {
			return nil, errors.New(".gopclntab: a name past its end")
		}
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
