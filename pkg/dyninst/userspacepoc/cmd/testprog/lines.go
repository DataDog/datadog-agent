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

// lineLoop calls lineTarget as worker 3000 and, every 1024 calls, checks
// that calling it with a nil request still panics with a nil dereference.
func lineLoop(stop <-chan struct{}, total *atomic.Int64) {
	const w = 3000
	r := &request{Tags: []string{"a", "b"}}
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
