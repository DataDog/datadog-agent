//go:build cgo

package main

/*
#include <pthread.h>
#include <sched.h>
#include <setjmp.h>
#include <signal.h>
#include <stdint.h>
#include <string.h>

static struct sigaction sigjmp_old;
// Volatile: the handler reads it, and the compiler would otherwise drop the
// store before the faulting write as a dead store.
static __thread sigjmp_buf *volatile sigjmp_env;

// A SIGSEGV handler like those of C libraries that probe memory: it leaves
// a fault of its own with siglongjmp, so it never returns to whoever called
// it, and forwards the other faults to the handler it replaced (Go's, or the
// dynpoc runtime's).
static void sigjmp_handler(int sig, siginfo_t *si, void *uc) {
  sigjmp_buf *env = sigjmp_env;
  if (env) {
    sigjmp_env = 0;
    siglongjmp(*env, 1);
  }
  if (sigjmp_old.sa_flags & SA_SIGINFO) {
    if (sigjmp_old.sa_sigaction) {
      sigjmp_old.sa_sigaction(sig, si, uc);
    }
  } else if (sigjmp_old.sa_handler != SIG_DFL &&
             sigjmp_old.sa_handler != SIG_IGN) {
    sigjmp_old.sa_handler(sig);
  } else {
    // The fault happens again on return, with the default action.
    sigaction(SIGSEGV, &sigjmp_old, 0);
  }
}

// Installs sigjmp_handler in front of the SIGSEGV handler there now. Called
// again from time to time, as a library that sets its handler up around its
// own work would: in front of the dynpoc runtime's handler too, which then
// puts its own back in front of this one.
static void sigjmp_install(void) {
  struct sigaction sa;
  if (sigaction(SIGSEGV, 0, &sa) == 0 && (sa.sa_flags & SA_SIGINFO) &&
      sa.sa_sigaction == sigjmp_handler) {
    return;
  }
  memset(&sa, 0, sizeof(sa));
  sa.sa_sigaction = sigjmp_handler;
  sa.sa_flags = SA_SIGINFO | SA_ONSTACK | SA_RESTART;
  sigemptyset(&sa.sa_mask);
  sigaction(SIGSEGV, &sa, &sigjmp_old);
}

// Faults n times, each caught by sigjmp_handler. Returns the faults caught.
static int hot_c_sigjmp(int n) {
  // Volatile, as locals that change between sigsetjmp and siglongjmp must
  // be: the compiler can move the increment of i before the fault.
  volatile int caught = 0;
  for (volatile int i = 0; i < n; i++) {
    sigjmp_buf env;
    if (sigsetjmp(env, 1) == 0) {
      sigjmp_env = &env;
      *(volatile int *)(uintptr_t)(16 + 8 * (i % 4)) = i;
      sigjmp_env = 0;
    } else {
      caught++;
    }
  }
  return caught;
}

static void *sigjmp_thread_main(void *arg) {
  *(int *)arg = hot_c_sigjmp(4);
  return 0;
}

// Runs hot_c_sigjmp(4) on a thread of its own, which exits after: a thread
// whose faults went through the handlers in front of sigjmp_handler leaves
// with siglongjmp, and the state they keep about it must not outlive it.
static int hot_c_sigjmp_thread(void) {
  pthread_t t;
  int caught = -1;
  if (pthread_create(&t, 0, sigjmp_thread_main, &caught) != 0) {
    return 4;
  }
  pthread_join(t, 0);
  return caught;
}

#define SIGJMP_BURST 64

struct sigjmp_burst {
  int go;
  int caught;
};

static void *sigjmp_burst_main(void *arg) {
  struct sigjmp_burst *b = arg;
  while (!__atomic_load_n(&b->go, __ATOMIC_ACQUIRE)) {
    sched_yield();
  }
  __atomic_fetch_add(&b->caught, hot_c_sigjmp(1), __ATOMIC_RELAXED);
  return 0;
}

// Runs hot_c_sigjmp(1) on SIGJMP_BURST threads of their own, all at once,
// which exit after. The handlers in front of sigjmp_handler keep the threads
// that forward a fault in a table, which the threads of a few bursts fill:
// many threads then find it full at the same time. Returns the faults
// caught, of SIGJMP_BURST: a thread that could not be created counts as one
// that caught its fault.
static int hot_c_sigjmp_burst(void) {
  struct sigjmp_burst b = {0, 0};
  pthread_t t[SIGJMP_BURST];
  int n = 0;
  while (n < SIGJMP_BURST &&
         pthread_create(&t[n], 0, sigjmp_burst_main, &b) == 0) {
    n++;
  }
  __atomic_store_n(&b.go, 1, __ATOMIC_RELEASE);
  for (int i = 0; i < n; i++) {
    pthread_join(t[i], 0);
  }
  return b.caught + SIGJMP_BURST - n;
}
*/
import "C"

import (
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

var (
	sigjmpMu   sync.Mutex
	sigjmpNext atomic.Int64 // When to install sigjmp_handler again.
	// One burst at a time, which the other workers skip rather than wait
	// for: the threads of more could fill the table of the handlers in front
	// of sigjmp_handler with threads that are all alive.
	sigjmpBurstMu sync.Mutex
)

// sigjmpInstall installs sigjmp_handler on the first call and every 5s.
func sigjmpInstall() {
	now := time.Now().UnixNano()
	if now < sigjmpNext.Load() {
		return
	}
	sigjmpMu.Lock()
	defer sigjmpMu.Unlock()
	if now < sigjmpNext.Load() {
		return
	}
	C.sigjmp_install()
	sigjmpNext.Store(now + int64(5*time.Second))
}

// sigjmpCheck kills the program unless the C function fn caught all n of its
// faults. It is outside main.hot*: the line of its failure never runs, and
// every line of a hot function must.
//
//go:noinline
func sigjmpCheck(fn string, caught, n int) {
	if caught != n {
		log.Fatalf("%s caught %d of %d faults", fn, caught, n)
	}
}

// hotSigjmpRun is the chaos case of a C library that catches faults of its
// own with siglongjmp, interleaved with Go code that faults and recovers
// (hotRecover): a fault that the signal handlers in front of the library's
// give to the wrong handler kills the program.
func hotSigjmpRun(i int) string {
	var acc uint64
	for j := 0; j < 100; j++ {
		sigjmpInstall()
		sigjmpCheck("hot_c_sigjmp", int(C.hot_c_sigjmp(4 /* n */)), 4 /* n */)
		// Short-lived threads come and go in their hundreds.
		if j%20 == 0 {
			sigjmpCheck("hot_c_sigjmp_thread", int(C.hot_c_sigjmp_thread()),
				4 /* n */)
		}
		if j == 50 && sigjmpBurstMu.TryLock() {
			caught := int(C.hot_c_sigjmp_burst())
			sigjmpBurstMu.Unlock()
			sigjmpCheck("hot_c_sigjmp_burst", caught, C.SIGJMP_BURST)
		}
		acc += hotLeaf(uint64(i*1000 + j))
		if j%10 == 0 {
			acc ^= hotRecover(uint64(j))
		}
	}
	return fmt.Sprintf("%x", acc)
}

func init() {
	chaosCases = append(chaosCases, chaosCase{"sigjmp", hotSigjmpRun})
}
