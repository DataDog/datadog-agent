//go:build cgo

package main

/*
#include <pthread.h>
#include <sched.h>
#include <stdint.h>
#include <sys/syscall.h>
#include <unistd.h>

extern uint64_t hotCgoBack(uint64_t);

static uint64_t hot_c_mix(uint64_t x) {
  x ^= x >> 31;
  x *= 0x9e3779b97f4a7c15ULL;
  return x ^ (x >> 29);
}

// Calls back into Go n times from the calling thread.
static uint64_t hot_c_loop(uint64_t x, int n) {
  uint64_t acc = 0;
  for (int i = 0; i < n; i++) {
    acc += hotCgoBack(hot_c_mix(x + (uint64_t)i));
  }
  return acc;
}

// Mixes in C for a while, then makes a system call: one in 16 yields the
// CPU. A yield can wait out a whole time slice when the target shares its
// CPU with busy loops (CONTEND=1 in run-chaos.sh): with one in every call,
// the target took minutes to compute its reference results there.
static uint64_t hot_c_spin(uint64_t x) {
  for (int i = 0; i < 200; i++) {
    x = hot_c_mix(x);
  }
  if ((x & 15) == 0) {
    sched_yield();
  } else {
    syscall(SYS_getppid);
  }
  return x;
}

struct hot_c_arg {
  uint64_t x, out;
};

static void *hot_c_thread_main(void *p) {
  struct hot_c_arg *a = p;
  a->out = hot_c_loop(a->x, 4);
  return 0;
}

// Runs hot_c_loop on a thread that C creates: its callbacks enter Go on an
// extra M. Runs it on the calling thread if no thread can be created.
static uint64_t hot_c_thread(uint64_t x) {
  struct hot_c_arg a = {x, 0};
  pthread_t t;
  if (pthread_create(&t, 0, hot_c_thread_main, &a) != 0) {
    return hot_c_loop(x, 4);
  }
  pthread_join(t, 0);
  return a.out;
}
*/
import "C"

import (
	"fmt"
	"sync/atomic"
)

// The cgo part of the hot workload (cgo builds only): Go calls C, which
// calls back into Go, on Go's threads and on threads that C creates, and
// spends time in C code and in system calls made from C. Every line runs on
// every call, as in hot.go; -pkgs main.hot probes these too.

//export hotCgoBack
func hotCgoBack(x C.uint64_t) C.uint64_t {
	v := hotLeaf(uint64(x))
	s := hotString(v)
	return C.uint64_t(v + uint64(len(s)))
}

//go:noinline
func hotCgo(x uint64) uint64 {
	a := uint64(C.hot_c_loop(C.uint64_t(x), 3 /* n */))
	b := uint64(C.hot_c_spin(C.uint64_t(a)))
	return a ^ b
}

//go:noinline
func hotCgoThread(x uint64) uint64 {
	return uint64(C.hot_c_thread(C.uint64_t(x)))
}

// hotCgoRunsDone counts the hotCgoRun calls that returned. The chaos agent
// reads it from the target's memory, as it does hotRunsDone.
var hotCgoRunsDone atomic.Uint64

// hotCgoRunsStarted counts the hotCgoRun calls that started, as
// hotRunsStarted does hotRun's.
var hotCgoRunsStarted atomic.Uint64

// hotCgoRun is the chaos case of the cgo workload.
func hotCgoRun(i int) string {
	hotCgoRunsStarted.Add(1)
	var acc uint64
	for j := 0; j < 100; j++ {
		x := uint64(i*1000 + j)
		acc += hotCgo(x)
		if j%25 == 0 {
			acc ^= hotCgoThread(x)
		}
	}
	r := fmt.Sprintf("%x", acc)
	hotCgoRunsDone.Add(1)
	return r
}

func init() { chaosCases = append(chaosCases, chaosCase{"cgo", hotCgoRun}) }
