# Go runtime deadlock: a signal on a cgo callback thread in `isExtraInC`

Found while stress-testing the userspace probes PoC (our issue #29, the
"fail-29" hang). This is a bug in the Go runtime, not in the PoC: the
chaos target hangs the same way with no PoC library loaded and no agent.

## Summary

A thread that C created and that calls into Go (a cgo callback) runs on
an *extra M*. The runtime marks an extra M with `m.isExtraInC` while the
thread is in C. When a signal arrives on a thread whose M has
`isExtraInC` set, Go's signal handler assumes it is on a foreign thread
with no Go state. It then borrows a second extra M for the handler
(`badsignal` → `needm`). If no extra M is free, `needm` waits in
`lockextra` for one, with every signal blocked.

But `cgocallbackg` leaves `isExtraInC` set while the thread is still in
Go at both ends of a callback:

- **On entry**, it clears the flag only after `exitsyscall` returns.
  For a thread that keeps its M between callbacks, `exitsyscall` can wait
  for a P in `stoplockedm` for a long time.
- **On exit**, it sets the flag before `reentersyscall`, while the
  thread still holds its P.

A signal in either window makes the thread sleep in `lockextra` while it
holds a P, or while a P is being handed to it. A new extra M can only be
made by a thread that runs on a P. The next stop of the world waits
forever for that held P. Nothing can make progress, and the process
hangs for good.

Any signal that Go's handler doesn't return early from can trigger it:
`SIGUSR1` and other signals the program asked to be notified of, or a
`SIGURG` with async preemption off. `SIGPROF` and, with async preemption
on, `SIGURG` return before `needm`. Three things together make the hang
likely:

- many C threads calling into Go, so the extra-M list runs empty;
- signals sent to the process;
- frequent stops of the world (GC, `runtime.ReadMemStats`, `GOMAXPROCS`).

Go's own authors guard against this same deadlock in `needm` for a
callback's first entry (see the comment quoted below), but not for a
thread that reenters Go with an M it kept from an earlier callback.

**Reproducing it:** `xmdet` (see [Reproducers](#reproducers)) is a 150-line
cgo program that uses only public APIs and needs no debugger. With
`GOMAXPROCS=1`, it hung within its first second in 10 of 20 runs. A thread
stuck in `lockextra` holds the only P, so no stop of the world is needed.
With no signals sent, it never hung (0 of 5).

**Version:** go1.27.5, linux/arm64 and linux/amd64.
[golang/go#70529](https://github.com/golang/go/issues/70529) describes
the same `isExtraInC` window for `SIGPROF`, where it mislabels profile
samples. We have not checked whether upstream has a fix or an open issue
for the deadlock itself.

## The mechanism in detail

All excerpts are from go1.27.5 `src/runtime`.

### 1. `cgocallbackg` leaves `isExtraInC` set at both ends of a callback

`cgocall.go`, in `cgocallbackg`:

```go
	lockOSThread()                        // line 330
	...
	exitsyscall() // coming out of cgo call  // line 350
	gp.m.incgo = false
	if gp.m.isextra {
		gp.m.isExtraInC = false               // line 353
	}
	...
	cgocallbackg1(fn, frame, ctxt)
	...
	gp.m.incgo = true
	unlockOSThread()

	if gp.m.isextra && gp.m.ncgo == 0 {
		gp.m.isExtraInC = true                // line 373
	}
	...
	reentersyscall(savedpc, uintptr(savedsp), uintptr(savedbp))  // line 383
```

- **Entry window (lines 330 to 353):** the goroutine is locked to its
  thread, and `exitsyscall` has to get a P. With none free,
  `exitsyscallNoP` parks the locked M in `stoplockedm` until another M
  hands it a P (`startlockedm` sets `mp.nextp` and wakes it). All that
  time `isExtraInC` is still `true` from the previous callback's exit.
- **Exit window (lines 373 to 383):** the thread holds its P and runs
  Go, but `isExtraInC` is already `true`.

On the first callback of a C thread, `needm` sets the flag correctly
(`proc.go`), with a comment naming this exact deadlock:

```go
	// We must mark that we are already in Go now.
	// Otherwise, we may call needm again when we get a signal, before cgocallbackg1,
	// which means the extram list may be empty, that will cause a deadlock.
	mp.isExtraInC = false                     // proc.go:2457
```

Since Go 1.21, a C thread with a pthread key keeps its extra M between
callbacks (`needAndBindM` → `cgoBindM`). Its later callbacks skip `needm`
and go straight into the `cgocallbackg` windows above.

### 2. Go's signal handler borrows an M for a thread in `isExtraInC`

`signal_unix.go`, `sigtrampgo`:

```go
	if gp == nil || (gp.m != nil && gp.m.isExtraInC) {   // line 439
		if sig == _SIGPROF {
			... return
		}
		if sig == sigPreempt && preemptMSupported && debug.asyncpreemptoff == 0 {
			... return
		}
		...
		badsignal(uintptr(sig), c)                   // line 469
```

`badsignal` calls `needm(true)`, which blocks every signal (`sigblock`)
and then takes an M from the extra list (`getExtraM` → `lockextra`):

```go
		if old == 0 && !nilokay {
			if !incr {
				extraMWaiters.Add(1)
				incr = true
			}
			usleep_no_g(1)
			continue                                 // proc.go:2779, forever
		}
```

The early returns explain why async preemption matters. With it on, a
`SIGURG` returns before `badsignal`. With
`GODEBUG=asyncpreemptoff=1`, every `SIGURG` that lands in the window
goes to `needm`.

### 3. Nothing can create the missing extra M

A new extra M is made by `newextram`, which `cgocallbackg` calls when
`needextram` or `extraMWaiters` is set (`cgocall.go:397`), after
`exitsyscall` has given it a P. While the world is stopping, no callback
thread can get a P.

### 4. The stop of the world never ends

`stopTheWorldWithSema` (`proc.go`) counts down `sched.stopwait`. It stops
the running Ps through preemption, the Ps in system calls through
`setBlockOnExitSyscall`, and the idle Ps through `pidleget`. Then it
waits in a `notetsleep(&sched.stopnote, 100µs)` / `preemptall` loop.

- **Entry window:** the stuck thread's M was handed a P through
  `startlockedm` (`mp.nextp = pp`). That P is on no idle list and runs
  nothing, so none of the three paths stops it.
- **Exit window:** the stuck thread holds a running P, and the thread
  can't take the preemption request because it sits in a signal handler
  with all signals blocked.

Either way `stopwait` never reaches 0.

With `GOMAXPROCS=1` no stop of the world is needed: the stuck thread
holds, or was handed, the only P, so no other thread can run Go at all.

The cycle:

1. The stop of the world (or, with one P, every other thread) waits for a
   P held by the thread stuck in `lockextra`.
2. That thread waits for an extra M.
3. An extra M can only be made by a callback thread that gets a P.
4. No thread gets a P until the world restarts.

## Evidence

| # | What | Signal | Async preemption | Where |
|---|---|---|---|---|
| 1 | Chaos target, **no PoC, no agent** (`testprog -chaos 8 -storm -stw-storm 2ms`), loop on ec2-arm2: hung in run 19 of about 40 | `SIGUSR1` (the target's own process-directed storm) | on | `ec2-arm2:~/base/la-19.gdb`, `~/base/result`, `~/base/loop.sh` |
| 2 | Soak run with the PoC (ec2-arm soak10 #14, chaos `storm=1 stw=2ms load=cgo`) | `SIGUSR1` | on | `ec2-arm:~/soak10/fail-14.log`, `fail-14.sched.txt` |
| 3 | Soak and repro runs with the PoC, before mitigation 5525860df0e (the original fail-29) | `SIGURG` the PoC runtime forwarded to Go | off | README, "Go runtime bugs the stress test hits" |
| 4 | Plain cgo program (`xm2`), the window forced with gdb | `SIGURG` | off: **hangs**; on: no hang; extra-M list not empty: no hang | `ec2-2:~/f29/win-off-empty.txt` (hung), `win-on-empty.txt`, `win-off-full.txt`; driver `~/f29/window2.sh` |
| 5 | `xmdet`, a plain cgo program with one P, no debugger: hung in 10 of 20 runs, each within its first second; 0 of 5 with no signals | `SIGUSR1`, from a C thread | on | `ec2-2:~/xmdet/result`, `sig-2.gdb`, `sig-9.gdb`, `sig-10.gdb` (stacks taken after the hang) |

### 1. No-PoC hang (`la-19.gdb`)

- **Thread 7** (LWP 1461117): `sigtramp` → `sigtrampgo(sig=10)` →
  `badsignal` → `needm(signal=true)` → `getExtraM` → `lockextra` →
  `usleep`.
- **Thread 11:** `stopTheWorld.func1` →
  `stopTheWorldWithSema(reason=7)`, in its `notetsleep` loop. Reason 7
  is `stwReadMemStats`, so the world was being stopped by the public
  `runtime.ReadMemStats`.
- **Eight threads:** `exitsyscallNoP` → `stoplockedm` → `mPark`, which
  are the bound extra Ms waiting for a P.
- **C threads:** in `pthread_join`, waiting for their callback threads.

### 2. Scheduler state of the PoC-run hang (`fail-14.sched.txt`)

Captured with `gostate.py`, our gdb script:

```
gcwaiting 1 stopwait 1 npidle 0 nmidle 8 nmidlelocked 6 nmspinning 0
'runtime.extraMLength' 0
'runtime.extraMWaiters' 1
'runtime.extraMInUse' 4
P2 status=0 m=0x0 ...
m17 procid=2257643 p=0x0 nextp=0x137290a2b008 ... isextra=true inC=true lockedg=0x137291080d20 ...
SCHED STUCK needm: m17 (thread 2257643, runtime.lockextra)
SCHED STUCK p: P2 handed to m17 (in runtime.lockextra)
```

This is the entry window exactly:
- `m17` is a bound extra M (`isextra`, `lockedg`) with `isExtraInC`
  set;
- `P2` sits in its `nextp`, handed off by `startlockedm`;
- the extra-M list is empty, with one waiter;
- the stop of the world is short by one P (`stopwait 1`).

### 4. The forced window (`window2.sh`)

`window2.sh` runs `xm2`, a cgo program whose C threads call into Go in a
loop.
1. It sets a breakpoint right after `cgocall.go:373`
   (`isExtraInC = true`).
2. It optionally empties the extra-M list
   (`set var 'runtime.extraM'.value = 0`).
3. It queues a `SIGURG` to the stopped thread and detaches.

Results:

| Run | Async preemption | Extra-M list | Result |
|---|---|---|---|
| `win-off-empty` | off | emptied | hung: `badsignal(sig=23)` → `needm` → `lockextra`, plus a thread in `stopTheWorldWithSema(reason=2)` (GC sweep termination) |
| `win-on-empty` | on | emptied | no hang (`sigPreempt` returns early) |
| `win-off-full` | off | left as is | no hang (`needm` finds an M) |

### 5. `xmdet` hangs

In the hangs we read (`sig-2`, `sig-9`, `sig-10`, `nohog-4`), one bound
callback thread is in `sigtramp` →
`sigtrampgo(sig=10)` → `badsignal` → `needm(signal=true)` → `getExtraM`
→ `lockextra`, and the other threads wait for an extra M (`needm` from a
fresh thread's first callback) or for the P (`exitsyscallNoP` →
`stoplockedm`, `startlockedm`). The signal interrupted the stuck thread
in both halves of the window:

- `sig-2`, `sig-9`, `nohog-4`: in `exitsyscall` (proc.go:4952), called from
  `cgocallbackg` at cgocall.go:350, at the start of a callback;
- `sig-10`: in `reentersyscall` (proc.go:4709), called at cgocall.go:383,
  at the end of a callback.

## Reproducers

### A. `xmdet`: fast, no debugger, public APIs only

`xmdet` runs with `GOMAXPROCS=1`, and:

- 8 C threads call into Go in a loop. Each one's first callback binds an
  extra M to it, which it then keeps (bound threads).
- A C thread that never calls into Go sends `SIGUSR1` (which the program
  handles with `signal.Notify`) to every bound thread every 20µs.
- Optionally, a goroutine spins to keep the one P busy (`-hogs`), and C
  threads start fresh C threads that each make one callback
  (`-spawners`). I added these to hold the extra-M list empty and keep
  bound threads waiting for the P, but the runs below show neither is
  needed.

A C watchdog thread, which reads only C state, prints `HUNG` once no
callback has returned for 5s.

**Status:** on ec2-2 (amd64, 16 vCPUs, pinned to 4 of them), 30s runs:

| Flags | Hung |
|---|---|
| defaults (signals, 1 hog, 4 spawners) | 3 of 10 |
| `-spawners 0` | 3 of 5 |
| `-hogs 0` | 4 of 5 |
| `-sig-every 0` (no signals) | 0 of 5 |

Every hang came within the first second, after 1,500 to 65,000
callbacks; a run that gets past that makes 350 to 500 million callbacks
in its 30s with no hang. We think that is because the 8 bound threads
take their extra Ms (`needAndBindM`) at once in the first second and empty
the list; in the stacks of `sig-2`, two bound threads are still in
`needAndBindM`. Once they all hold one, the list keeps a spare, and a
signal only borrows an M for a moment.
So a quick way to hit it is many short runs. The stacks of the hangs show
the deadlock (see [Evidence](#5-xmdet-hangs)).

An earlier version that never joined its fresh threads hung within a
second every time, but piled up thousands of threads stuck in `needm`.
Unpinned, it starved the whole host.

**Locations:**
- `ec2-2:~/xmdet/` (source, binary, `run.sh`, `result`, `*.log`, `*.gdb`)
- `/private/tmp/claude-502/s/930831805262/scratchpad/xmdet/`, a scratch
  copy that may not last

```sh
mkdir xmdet && cd xmdet && go mod init xmdet   # add main.go below
CGO_ENABLED=1 go build -o xmdet .
./xmdet -duration 30s                          # prints HUNG, or "ok"
./run.sh sig 10                                # 10 runs; see result, sig-*.gdb
./run.sh nosig 5 -sig-every 0                  # the control: no signals
```

`run.sh` takes a debugger's stacks only after a run has hung, to show
where it hung. Flags: `-threads` (bound threads, 8), `-spawners` (4),
`-sig-every` (20µs; 0 sends none), `-hogs` (spinning goroutines, 1),
`-limit` (seconds with no callback that count as a hang, 5).

`main.go`:

```go
// Command xmdet tries to hit Go's extra-M signal deadlock quickly, with no
// debugger and only public APIs. It runs with one P, kept busy by a spinning
// goroutine, so that:
//   - C threads that keep their M between callbacks wait for the P at the
//     start of each callback (in stoplockedm, with isExtraInC still set);
//   - fresh C threads take the last free extra M and then wait for the P
//     before they can make a new one, which keeps the extra-M list empty;
//   - a pure C thread sends SIGUSR1 to the bound threads all the time.
//
// A signal that lands on a bound thread while the list is empty makes its
// handler wait in lockextra. If the scheduler then hands the only P to that
// thread, nothing can run Go again. A C watchdog thread reports it: Go stops
// making callbacks.
package main

/*
#cgo LDFLAGS: -lpthread
#include <pthread.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/syscall.h>
#include <time.h>
#include <unistd.h>

extern void goBack(void);
extern uint64_t goCalls(void);

static int nbound;
static pthread_t bound[256];
static volatile uint64_t progress;
static volatile int started;

static void nap(long ns) {
  struct timespec ts = {0, ns};
  nanosleep(&ts, 0);
}

// A bound thread calls into Go forever. Its first callback binds an extra M
// to it, which it keeps.
static void *bound_main(void *p) {
  for (;;) {
    goBack();
    __atomic_add_fetch(&progress, 1, __ATOMIC_RELAXED);
  }
  return 0;
}

// A fresh thread makes one callback and exits, returning its M.
static void *fresh_main(void *p) {
  goBack();
  return 0;
}

static void *spawner_main(void *p) {
  for (;;) {
    // Joining keeps at most one fresh thread per spawner, even when the
    // fresh thread is stuck.
    pthread_t t;
    if (pthread_create(&t, 0, fresh_main, 0) == 0) {
      pthread_join(t, 0);
    }
  }
  return 0;
}

static void *signaller_main(void *p) {
  long every = (long)(intptr_t)p;
  for (;;) {
    for (int i = 0; i < nbound; i++) {
      pthread_kill(bound[i], SIGUSR1);
    }
    nap(every);
  }
  return 0;
}

// The watchdog reads only C state, so it keeps running when Go is wedged.
static void *watchdog_main(void *p) {
  int limit = (int)(intptr_t)p;
  uint64_t last = 0;
  int still = 0;
  time_t t0 = time(0);
  for (;;) {
    sleep(1);
    uint64_t now = __atomic_load_n(&progress, __ATOMIC_RELAXED);
    if (now == last) {
      still++;
    } else {
      still = 0;
    }
    last = now;
    if (still >= limit) {
      fprintf(stderr, "HUNG after %lds: no callback for %ds, %llu callbacks\n",
              (long)(time(0) - t0), still, (unsigned long long)now);
      fflush(stderr);
      return 0;
    }
  }
  return 0;
}

static void start(int threads, int spawners, long sigEvery, int limit) {
  pthread_t t;
  nbound = threads;
  for (int i = 0; i < threads; i++) {
    pthread_create(&bound[i], 0, bound_main, 0);
  }
  for (int i = 0; i < spawners; i++) {
    pthread_create(&t, 0, spawner_main, 0);
  }
  if (sigEvery > 0) {
    pthread_create(&t, 0, signaller_main, (void *)(intptr_t)sigEvery);
  }
  pthread_create(&t, 0, watchdog_main, (void *)(intptr_t)limit);
}

static uint64_t c_progress(void) {
  return __atomic_load_n(&progress, __ATOMIC_RELAXED);
}
*/
import "C"

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
)

var calls atomic.Uint64

//export goBack
func goBack() {
	calls.Add(1)
}

//export goCalls
func goCalls() C.uint64_t { return C.uint64_t(calls.Load()) }

var sink atomic.Uint64

func main() {
	duration := flag.Duration("duration", 60*time.Second, "how long to run")
	threads := flag.Int("threads", 8, "bound C threads")
	spawners := flag.Int("spawners", 4, "C threads spawning fresh threads")
	sigEvery := flag.Duration("sig-every", 20*time.Microsecond,
		"interval between signal rounds; 0 sends none")
	hogs := flag.Int("hogs", 1, "spinning goroutines")
	limit := flag.Int("limit", 5, "seconds with no callback that count as a hang")
	flag.Parse()
	runtime.GOMAXPROCS(1)
	ch := make(chan os.Signal, 1024)
	signal.Notify(ch, syscall.SIGUSR1)
	go func() {
		for range ch {
		}
	}()
	for i := 0; i < *hogs; i++ {
		go func() {
			for {
				sink.Add(1)
			}
		}()
	}
	fmt.Println("pid", os.Getpid())
	C.start(C.int(*threads), C.int(*spawners), C.long(sigEvery.Nanoseconds()),
		C.int(*limit))
	time.Sleep(*duration)
	fmt.Println("ok, callbacks", uint64(C.c_progress()), calls.Load())
	os.Exit(0)
}
```

`run.sh`:

```bash
#!/bin/bash
# run.sh <label> <runs> [args]: runs xmdet; on a hang, saves every thread's
# stack and kills it.
label=$1 runs=$2; shift 2
cd ~/xmdet
for n in $(seq 1 $runs); do
  taskset -c 12-15 ./xmdet -duration 30s "$@" > $label-$n.log 2>&1 &
  p=$!
  for s in $(seq 1 50); do
    kill -0 $p 2>/dev/null || break
    grep -q HUNG $label-$n.log && break
    sleep 1
  done
  if grep -q HUNG $label-$n.log; then
    sleep 2
    sudo gdb -p $p -batch -ex "thread apply all bt" > $label-$n.gdb 2>&1
    echo "$(date +%T) $label run $n: $(grep HUNG $label-$n.log) lockextra=$(grep -c lockextra $label-$n.gdb)" >> result
    kill -9 $p; wait $p 2>/dev/null
  elif kill -0 $p 2>/dev/null; then
    echo "$(date +%T) $label run $n: STILL ALIVE, no HUNG line" >> result
    kill -9 $p; wait $p 2>/dev/null
  else
    wait $p; echo "$(date +%T) $label run $n: exit $? $(tail -1 $label-$n.log)" >> result
  fi
done
echo "$label done" >> result
```

### B. Chaos target with no PoC (reproduced once in about 40 runs)

From the PoC branch (`pkg/dyninst/userspacepoc`), built with cgo and
`-ldflags=-checklinkname=0`. `-stw-storm` uses linkname to call
`runtime.stopTheWorld`, but the hang above was in a stop by
`ReadMemStats`.

```sh
GOTRACEBACK=crash taskset -c 0-7 ./testprog -duration 120s -chaos 8 -storm -stw-storm 2ms
```

The loop that found the hang is `ec2-arm2:~/base/loop.sh`: two loops
pinned to 8 CPUs each, plus a gdb backtrace of any run still alive after
300s. The testprog binary it ran is `ec2-arm2:~/base/testprog`.

### C. Public-API-only repro (`repro29`): no linkname, no PoC

It combines C threads calling into Go, process-directed signals the
program handles, CPU profiling, and back-to-back stops of the world from
`runtime.GC`, `runtime.ReadMemStats` and `runtime.GOMAXPROCS`.

**Status:** one hang in about 90 runs on ec2-arm2 (16 vCPUs, 2 loops of
8 CPUs). That hang is unconfirmed: gdb couldn't attach because of Yama's
`ptrace_scope=1`, so it left no stacks. The loop then switched to `sudo
gdb` and ran 80 more times with no hang. Its runs used much of the host,
alongside other soak runs. `xmdet` hits the deadlock far more often.

**Locations:**
- `ec2-arm2:~/repro29/` (source, binary, `loop.sh`, `result`)
- `/private/tmp/claude-502/s/930831805262/scratchpad/repro29/`, a
  scratch copy that may not last

Both files are copied in full below.

```sh
mkdir repro29 && cd repro29 && go mod init repro29   # add main.go below
CGO_ENABLED=1 go build -o repro29 .
./loop.sh a 0-7 40 & ./loop.sh b 8-15 40 &          # see result, l*-*.gdb
```

`main.go`:

```go
// Command repro29 tries to wedge the Go runtime with only public APIs: C
// threads that call into Go (extra Ms), process-directed signals that the
// program handles, CPU profiling, and frequent world stops from
// runtime.ReadMemStats, runtime.GC and runtime.GOMAXPROCS. It exits after
// -duration; a run still alive well after that has hung.
package main

/*
#include <pthread.h>
#include <stdint.h>

extern uint64_t goBack(uint64_t);

static void *thread_main(void *p) {
  uint64_t *x = p;
  for (int i = 0; i < 4; i++) {
    *x = goBack(*x + i);
  }
  return 0;
}

// Calls back into Go from a thread that C creates, so each callback runs on
// an extra M.
static uint64_t c_thread(uint64_t x) {
  pthread_t t;
  if (pthread_create(&t, 0, thread_main, &x) != 0) {
    return x;
  }
  pthread_join(t, 0);
  return x;
}
*/
import "C"

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"sync/atomic"
	"syscall"
	"time"
)

var calls atomic.Uint64

//export goBack
func goBack(x C.uint64_t) C.uint64_t {
	calls.Add(1)
	return x*31 + 7
}

func main() {
	duration := flag.Duration("duration", 2*time.Minute, "how long to run")
	workers := flag.Int("workers", 16, "goroutines making C threads")
	noSignals := flag.Bool("no-signals", false, "send no signals")
	noProfile := flag.Bool("no-profile", false, "no CPU profiling")
	flag.Parse()
	fmt.Println("pid", os.Getpid())

	if !*noProfile {
		runtime.SetCPUProfileRate(1000)
		_ = pprof.StartCPUProfile(io.Discard)
	}
	for i := 0; i < *workers; i++ {
		go func(i int) {
			x := C.uint64_t(i)
			for {
				x = C.c_thread(x)
			}
		}(i)
	}
	if !*noSignals {
		pid := syscall.Getpid()
		ch := make(chan os.Signal, 64)
		signal.Notify(ch, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGCHLD,
			syscall.SIGWINCH)
		go func() {
			for range ch {
			}
		}()
		go func() {
			sigs := []syscall.Signal{syscall.SIGUSR1, syscall.SIGUSR2,
				syscall.SIGCHLD, syscall.SIGWINCH}
			for n := 0; ; n++ {
				for i := 0; i < 8; i++ {
					_ = syscall.Kill(pid, sigs[(n+i)%len(sigs)])
				}
				time.Sleep(200 * time.Microsecond)
			}
		}()
	}
	go func() {
		for {
			runtime.GC()
		}
	}()
	go func() {
		var ms runtime.MemStats
		for {
			runtime.ReadMemStats(&ms)
		}
	}()
	go func() {
		max := runtime.GOMAXPROCS(0)
		debug.SetGCPercent(1)
		for n := 1; ; n++ {
			runtime.GOMAXPROCS(1 + n%max)
			time.Sleep(time.Millisecond)
		}
	}()
	time.Sleep(*duration)
	fmt.Println("callbacks", calls.Load())
	os.Exit(0)
}
```

`loop.sh`:

```bash
#!/bin/bash
# loop.sh <id> <cpus> <runs> [args]: runs repro29 and records a run still
# alive well past its duration, with every thread's stack.
id=$1 cpus=$2 runs=$3; shift 3
cd ~/repro29
for n in $(seq 1 $runs); do
  GOTRACEBACK=crash taskset -c $cpus ./repro29 -duration 120s "$@" > l$id-$n.log 2>&1 &
  p=$!
  for s in $(seq 1 60); do kill -0 $p 2>/dev/null || break; sleep 5; done
  if kill -0 $p 2>/dev/null; then
    echo "$(date +%T) loop $id run $n HUNG pid $p" >> result
    for t in /proc/$p/task/*; do
      echo "$(basename $t) $(cat $t/comm) $(cut -d" " -f3 $t/stat) $(cat $t/wchan)"
    done > l$id-$n.tasks 2>&1
    grep -E "^Sig|^Threads" /proc/$p/status >> l$id-$n.tasks 2>&1
    sudo gdb -p $p -batch -ex "thread apply all bt" > l$id-$n.gdb 2>&1
    grep -q lockextra l$id-$n.gdb && echo "  lockextra in run $n" >> result
    kill -9 $p
  else
    wait $p; echo "$(date +%T) loop $id run $n exit $?" >> result
  fi
done
echo "loop $id done" >> result
```

### D. Forced window with gdb (deterministic, amd64)

- `ec2-2:~/f29/xm/main.go`, built as `xm2`: C threads (`-threads`)
  calling into Go (`-calls` times each), plus a goroutine sending a
  signal to every thread.
- `ec2-2:~/f29/window2.sh <label> <godebug> <empty 0|1>`: the gdb
  driver described above. For example,
  `window2.sh off-empty asyncpreemptoff=1 1` hangs, and
  `window2.sh on-empty "" 1` doesn't.
- `ec2-2:~/f29/gostate2.py`: the gdb script that prints the scheduler
  state (`sched`, Ps, Ms, the extra-M counters).

Free-running `xm` loops (`~/f29/xplain2`, `xoff`, `xfront`, `xfront2`;
28 runs in all) never hung by themselves. Its `-front` mode imitates the
PoC's forwarding `SIGURG` handler. The forced window is the
deterministic route.

The EC2 boxes are throwaway machines. Anything quoted only by box path
above will go when they are torn down, so copy what you want to keep
first.

## How it differs from golang/go#81759

[golang/go#81759](https://github.com/golang/go/issues/81759) also hangs a
stop of the world forever, and the chaos test hits it too, but it is a
different bug:

| | golang/go#81759 | This bug |
|---|---|---|
| What the stop misses | A P whose goroutine is entering a system call: since Go 1.26 such a P stays `_Prunning`, and the stop takes such Ps only once, before it waits | A P held by, or handed to, a thread stuck in a signal handler |
| What the stuck thread does | Nothing wrong: it sits in its system call | Waits forever in `lockextra` for an extra M, with every signal blocked |
| Needs cgo and signals | No: a pure-Go program with goroutines in `read(2)` and a `runtime.GC` loop | Yes: a C thread calling into Go, and a signal in the `isExtraInC` window |
| Needs a stop of the world | Yes | No, with one P |
| Versions | Go 1.26 and 1.27; Go 1.25 is not affected. Closed, fixed for Go 1.28 | Go 1.27.5; the window predates Go 1.26 (golang/go#70529) |

The fix for #81759 ([CL 873403](https://go.dev/cl/873403)) has the stop
retry the Ps whose goroutines are in system calls while it waits. That doesn't help here: the P this bug strands is not in a system
call, and the thread on it can't make progress until an extra M appears.

## What this means for the PoC

- The PoC's runtime made the hang much more likely with async preemption
  off. It forwarded its own stop signal, `SIGURG`, to Go's handler on
  every thread, C threads included. Mitigation 5525860df0e stops
  forwarding our own stop signals when async preemption is off: in 60
  runs each, the old runtime hung twice on its own `SIGURG`, the new one
  never.
- What's left is this Go bug. Any other signal that reaches a thread in
  the window can still trigger it, with or without the PoC. The PoC's
  stops of the world, which hand Ps around, may make the window easier
  to hit.

## Possible upstream fixes (untested ideas)

- In `cgocallbackg`, clear `isExtraInC` before `exitsyscall`, and set it
  after `reentersyscall`, so it only covers time in C. `exitsyscall` and
  the `nGsyscallNoP` accounting read the flag (`proc.go:5164-5187`), so
  that accounting would need a look.
- Or, in `sigtrampgo`, recognize an extra M that has a `curg` and is
  locked to it, and handle the signal on that M instead of borrowing a
  new one through `needm`.
