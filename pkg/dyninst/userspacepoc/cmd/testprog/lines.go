package main

import (
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
)

// lineTarget is the target of line probes (see run-dn.sh). The first
// instruction of the line that reads r.ID loads through r, so with a nil r
// it faults; a line probe there displaces that load into its trampoline.
// The line that computes sum has locals to capture. The call to mix gives
// the function a frame.
//
//go:noinline
func lineTarget(r *request, w int) int {
	id := r.ID
	tags := len(r.Tags)
	sum := mix(id*3+tags, 0) + w
	return sum
}

// lineLoop calls lineTarget, lineStore and lineMulti as worker 3000 and
// checks their results. Every 1024 calls, it checks that calling
// lineTarget with a nil request still panics with a nil dereference.
func lineLoop(stop <-chan struct{}, total *atomic.Int64) {
	const w = 3000
	r := &request{Tags: []string{"a", "b"}}
	m := &request{}
	for seq := 1; ; seq++ {
		if seq%1024 == 0 {
			select {
			case <-stop:
				return
			default:
			}
			checkNilPanic()
		}
		r.ID = seq
		if got, want := lineTarget(r, w), 3*seq+2+w; got != want {
			panic(fmt.Sprintf("line %d seq %d: got %d want %d", w, seq, got, want))
		}
		if got, want := lineStore(r, w), seq+w; got != want || lineLast != r {
			panic(fmt.Sprintf("store %d seq %d: got %d want %d", w, seq, got, want))
		}
		if got := lineMulti(m, "m"); got != 2 || m.Next.Next != m || m.Name != "m" ||
			lineLast != m.Next || lineName != "m" {
			panic(fmt.Sprintf("multi %d seq %d: got %d", w, seq, got))
		}
		total.Add(1)
	}
}

func checkNilPanic() {
	defer func() {
		e := recover()
		err, ok := e.(runtime.Error)
		if !ok || !strings.Contains(err.Error(), "nil pointer dereference") {
			panic(fmt.Sprintf("lineTarget(nil): recovered %v", e))
		}
	}()
	lineTarget(nil, 0)
	panic("lineTarget(nil) did not panic")
}

// lineLast is a global for lineStore's line probes.
var lineLast *request

// lineStore is the target of amd64 line probes that patch a jmp region
// rather than an int3 (see run-dn.sh). Its first line stores into a
// global: the write-barrier check that starts it is RIP-relative and an
// async-preemption unsafe point. Its second line starts with a call, which
// the stub emulates; lineCaller checks that the callee still sees
// lineStore as its caller.
//
//go:noinline
func lineStore(r *request, w int) int {
	lineLast = r
	return lineCaller(r, w)
}

//go:noinline
func lineCaller(r *request, w int) int {
	pc, _, _, ok := runtime.Caller(1)
	if f := runtime.FuncForPC(pc); !ok || f == nil || f.Name() != "main.lineStore" {
		panic(fmt.Sprintf("lineCaller called from %v", f))
	}
	return r.ID + w
}

var lineName string

// lineMulti is the target of an amd64 line probe whose jmp region spans
// several instructions: the pointer stores of its second line come after
// the write-barrier check of the first one, in a run of instructions that
// are async-preemption unsafe points.
//
//go:noinline
func lineMulti(r *request, s string) int {
	r.Next = &request{Name: s, Next: r}
	r.Name = s
	lineLast = r.Next
	lineName = s
	r.Tags = append(r.Tags[:0], s)
	return 1 + len(r.Tags)
}
