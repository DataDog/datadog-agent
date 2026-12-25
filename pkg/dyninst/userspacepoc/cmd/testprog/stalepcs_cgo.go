//go:build cgo

package main

/*
#include <pthread.h>
#include <stdint.h>
#include <time.h>

#define STALE_PC_WORDS 4096

static uintptr_t stale_lo, stale_hi;

// Sleeps for good on a stack that holds, for each 4-byte instruction in
// [stale_lo, stale_hi), the instruction's address + 1 followed by a zero.
static void *stale_pcs_thread(void *arg) {
  (void)arg;
  volatile uintptr_t words[STALE_PC_WORDS];
  int n = 0;
  for (uintptr_t pc = stale_lo; pc < stale_hi && n + 1 < STALE_PC_WORDS;
       pc += 4) {
    words[n++] = pc + 1;
    words[n++] = 0;
  }
  for (;;) {
    struct timespec ts = {3600, 0};
    nanosleep(&ts, 0);
  }
  return 0;
}

static int start_stale_pcs_thread(uintptr_t lo, uintptr_t hi) {
  stale_lo = lo;
  stale_hi = hi;
  pthread_t t;
  int r = pthread_create(&t, 0, stale_pcs_thread, 0);
  if (r == 0) {
    pthread_detach(t);
  }
  return r;
}
*/
import "C"

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
)

// With DYNPOC_STALE_PCS set, the program starts a C thread that sleeps for
// good with an array on its stack that holds, for each 4-byte instruction
// of the hot functions, the instruction's address + 1 followed by a zero.
// Go's tracebacks leave such words on the stacks of Ms that then sleep for
// seconds (they record an interrupted frame's PC + 1), and on arm64 a zero
// after one looks like a signal frame's PSTATE: the runtime's stack scan
// must not take them for saved PCs inside a patch region, or no site in the
// hot functions can be patched while the thread sleeps. A C thread stands
// in for such an M, as it keeps the same stack while it sleeps.
func init() {
	if os.Getenv("DYNPOC_STALE_PCS") == "" {
		return
	}
	lo, hi := staleText()
	if r := C.start_stale_pcs_thread(C.uintptr_t(lo), C.uintptr_t(hi)); r != 0 {
		fmt.Fprintf(os.Stderr, "stale PCs thread: pthread_create: %d\n", r)
		os.Exit(1)
	}
	fmt.Printf("dynpoc: a thread sleeps on stale PCs in [%#x, %#x)\n", lo, hi)
}

// staleText returns the bounds of the hot functions' code.
func staleText() (lo, hi uintptr) {
	fns := []any{hotLeaf, hotMiddle, hotOuter, hotFloat, hotString,
		hotRecover, hotPanic, hotArgs, hotAlloc, hotChan, hotDeep, hotSpawn,
		hotGC, hotRun}
	var last uintptr
	for _, f := range fns {
		pc := reflect.ValueOf(f).Pointer()
		if lo == 0 || pc < lo {
			lo = pc
		}
		last = max(last, pc)
	}
	entry := runtime.FuncForPC(last).Entry()
	hi = last
	for hi < last+(64<<10) {
		f := runtime.FuncForPC(hi)
		if f == nil || f.Entry() != entry {
			break
		}
		hi += 4
	}
	return lo, hi
}
