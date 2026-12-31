package main

import (
	"fmt"
	"math"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
)

// The hot workload: small functions that run all the time and in which
// every line runs on every call, so that any probe on them fires. The chaos
// agent probes them alone with -pkgs main.hot. Each computes a value that
// the chaos case checks, so that a probe that corrupts a register, the
// floating-point state or the stack shows up.

//go:noinline
func hotLeaf(x uint64) uint64 {
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	return x
}

//go:noinline
func hotMiddle(x uint64, n int) uint64 {
	s := x
	for i := 0; i < n; i++ {
		s += hotLeaf(s + uint64(i))
	}
	return s
}

//go:noinline
func hotOuter(x uint64) uint64 {
	a := hotMiddle(x, 3)
	b := hotMiddle(a, 2)
	return a ^ b
}

//go:noinline
func hotFloat(x uint64) float64 {
	f := float64(x%1000) / 7
	g := math.Sqrt(f*f + 1)
	h := math.Sin(g) * math.Cos(f)
	return f + g + h
}

//go:noinline
func hotString(x uint64) string {
	s := strconv.FormatUint(x, 36)
	t := s + "/" + strconv.Itoa(len(s))
	return t
}

// hotRecover panics and recovers on three calls in four: return probes on
// hotPanic see their frames unwound. hotPanic returns on the fourth, so that
// every line runs.
//
//go:noinline
func hotRecover(x uint64) (r uint64) {
	defer func() {
		if v, ok := recover().(uint64); ok {
			r = v + 1
		}
	}()
	r = hotPanic(x)
	return r
}

//go:noinline
func hotPanic(x uint64) uint64 {
	y := hotLeaf(x)
	if x%4 != 0 {
		panic(y)
	}
	return y
}

//go:noinline
func hotArgs(a, b, c, d, e, f, g, h, i uint64, s string, fl float64) uint64 {
	t := a + b*3 + c*5 + d*7 + e*11
	u := f*13 + g*17 + h*19 + i*23
	return t ^ u ^ uint64(len(s)) ^ math.Float64bits(fl)
}

type hotNode struct {
	next *hotNode
	v    uint64
	b    []byte
}

// hotAlloc builds and walks a small list of pointers: it keeps the GC busy,
// and the probes on it run while the GC scans and marks.
//
//go:noinline
func hotAlloc(x uint64) uint64 {
	var head *hotNode
	for k := 0; k < 16; k++ {
		head = &hotNode{head, x + uint64(k), make([]byte, 64)}
	}
	var s uint64
	for n := head; n != nil; n = n.next {
		s += n.v + uint64(len(n.b))
	}
	return s
}

var (
	hotReq   = make(chan uint64)
	hotReply = make(chan uint64)
	hotMu    sync.Mutex
)

// The server starts here rather than in hotChan, where its start would be
// a line that runs once. Its name keeps it out of main.hot*: it runs for
// good, so its entry and first lines run once.
func init() { go serveHot() }

// serveHot answers hotChan's requests.
func serveHot() {
	for v := range hotReq {
		hotReply <- hotLeaf(v)
	}
}

// hotChan makes a round trip through a server goroutine: its goroutine
// parks, and resumes after a line probe, possibly on another thread. The
// lock keeps concurrent callers' requests and replies paired.
//
//go:noinline
func hotChan(x uint64) uint64 {
	hotMu.Lock()
	hotReq <- x
	r := <-hotReply
	hotMu.Unlock()
	return r
}

// hotDeep recurses with 512-byte frames: on a new goroutine, whose stack
// starts at a few kilobytes, the runtime grows the stack, copying the frames
// of the probed calls in progress.
//
//go:noinline
func hotDeep(n int, x uint64) uint64 {
	var pad [64]uint64
	pad[n%64] = x
	if n == 0 {
		return x
	}
	return hotDeep(n-1, x*3+pad[n%64]) + uint64(n)
}

// hotSpawn runs hotDeep on a new goroutine, which then exits.
//
//go:noinline
func hotSpawn(x uint64) uint64 {
	ch := make(chan uint64)
	go func() {
		ch <- hotDeep(40, x)
	}()
	return <-ch
}

// hotRunsDone counts the hotRun calls that returned. The chaos agent reads
// it from the target's memory: a probe on hotRun can stay silent for a
// round in which no call ran to its end, which with the target frozen and
// starved of CPU can take longer than a round.
var hotRunsDone atomic.Uint64

// hotRunsStarted counts the hotRun calls that started: the chaos agent
// checks a probe on hotRun only in a round in which a call started and
// ended while the probes were on.
var hotRunsStarted atomic.Uint64

// hotGCRunsDone counts the hotGC calls that ran a GC: a probe on hotGC's
// collecting line fires only on those, which many hotRun calls in a row can
// skip (the target always runs input 3 on its exiting threads).
var hotGCRunsDone atomic.Uint64

// hotGCRunsStarted counts the hotGC calls that started to collect, as
// hotRunsStarted does hotRun's.
var hotGCRunsStarted atomic.Uint64

// hotGC runs a full GC for every eighth input, whose stop of the world meets
// the probes' and the agent's. Its own function keeps every line of hotRun
// running on every call.
//
//go:noinline
func hotGC(i int) {
	if i%8 != 0 {
		return
	}
	hotGCRunsStarted.Add(1)
	runtime.GC()
	hotGCRunsDone.Add(1)
}

// hotRun runs the hot functions for input i and digests their results.
func hotRun(i int) string {
	hotRunsStarted.Add(1)
	var acc uint64
	var fsum float64
	var slen int
	hotGC(i)
	for j := 0; j < 400; j++ {
		x := uint64(i*1000 + j)
		acc += hotOuter(x)
		fsum += hotFloat(x)
		slen += len(hotString(x))
		acc ^= hotRecover(x)
		acc += hotArgs(x, x+1, x+2, x+3, x+4, x+5, x+6, x+7, x+8, "hot",
			float64(x)/3)
		acc += hotAlloc(x)
		acc ^= hotChan(x)
		if j%16 == 0 {
			acc += hotSpawn(x)
		}
	}
	r := fmt.Sprintf("%x %x %d", acc, math.Float64bits(fsum), slen)
	hotRunsDone.Add(1)
	return r
}
