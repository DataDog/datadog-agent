// libdynpoc.so: the in-process half of the userspace probe PoC.
//
// Loaded into a running Go program (cgo or static) by goload, which a tracer
// calls; nothing else runs it. dynpoc_start creates the shared memory (a
// sealed memfd, which the tracer passes to the agent) and starts a control
// thread that executes commands from the agent: allocate trampoline memory near program text, write
// trampolines, and patch program text while every other thread is stopped.
// The probe handler (dynpoc_handler_*) runs on the g0 stack of the thread
// that hit the probe, reached through the per-arch trampolines in tramp_*.S,
// and runs the natively compiled dyninst program, which writes its events to
// byte rings in the shared memory.
//
// Nothing here calls into Go; the runtime only reads Go's structures at
// offsets the agent provides. Nothing here calls into libc either (see
// sys.h), so the library also runs in static Go binaries.

#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdint.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/syscall.h>
#include <sys/uio.h>
#include <time.h>
#include <linux/futex.h>
#include <ucontext.h>

#include "dynpoc.h"

#ifndef SI_TKILL
#define SI_TKILL (-6)
#endif
#include "sys.h"
#include "../native/native.h"

#ifndef SA_RESTORER
#define SA_RESTORER 0x04000000
#endif

#ifndef MAP_FIXED_NOREPLACE
#define MAP_FIXED_NOREPLACE 0x100000
#endif

#define HIDDEN __attribute__((visibility("hidden")))

// Offsets read by the trampoline bodies in tramp_*.S.
HIDDEN uint64_t dynpoc_off_g_m;
HIDDEN uint64_t dynpoc_off_m_g0;
HIDDEN uint64_t dynpoc_off_g_sched_sp;
HIDDEN uint64_t dynpoc_off_g_stack_hi;
HIDDEN uint64_t dynpoc_off_g_stack_lo;
HIDDEN uint64_t dynpoc_off_m_curg;
// Read by dp_now_ns (sys.c) on arm64.
HIDDEN uint64_t dynpoc_off_m_gsignal;
// Probe hits the trampoline skipped, by reason: no g or m, not on the M's
// current goroutine or g0, too little g0 stack. Copied to the shm's stats.
HIDDEN uint64_t dynpoc_skips[3];
static uint64_t off_g_goid;
static uint64_t off_m_procid;
// runtime.debug.asyncpreemptoff (GODEBUG=asyncpreemptoff), or NULL if the
// agent did not find it.
static const volatile int32_t *go_async_preempt_off;
#if defined(__x86_64__)
#endif

static struct dynpoc_shm *shm;
static pid_t self_pid;
static pid_t control_tid;
static long page_size;

// Returns the thread id of the M running goroutine g, from m.procid (Go
// records it there for every M); without the offset, asks the kernel.
static inline uint32_t my_tid(uint64_t g) {
  if (off_m_procid && g) {
    uint64_t m = *(volatile uint64_t *)(g + dynpoc_off_g_m);
    if (m) {
      return (uint32_t) * (volatile uint64_t *)(m + off_m_procid);
    }
  }
  return (uint32_t)dp_gettid();
}

static inline uint64_t now_ns(void) { return dp_now_ns(); }

static inline void cpu_relax(void) {
#if defined(__x86_64__)
  __asm__ volatile("pause");
#elif defined(__aarch64__)
  __asm__ volatile("yield");
#endif
}

// ---------------------------------------------------------------------------
// Probe handler.

// Test hooks, built only into libdynpoc-test.so (-DDYNPOC_TEST): with
// DYNPOC_CLOBBER=1 the handler overwrites the argument registers and the
// flags after the run, so that the stress target detects any state the trampoline
// fails to restore, and the probes' test_inject misbehaves on purpose.
#ifdef DYNPOC_TEST
static int clobber_regs;
#else
#define clobber_regs 0
#endif

// Returns the probe if it is enabled, counting the hit and choosing the test
// injection for it; the caller ends the run with probe_done. Sets *next to
// the probe's next (see dynpoc_probe.next) if id is current, else to 0.
static struct dynpoc_probe *probe_hit(uint32_t id, uint32_t *inject,
                                      uint32_t *next) {
  *next = 0;
  uint32_t slot = id & ((1u << DYNPOC_PROBE_ID_BITS) - 1);
  uint32_t gen = id >> DYNPOC_PROBE_ID_BITS;
  if (slot >= DYNPOC_MAX_PROBES || gen > DYNPOC_PROBE_GEN_MASK) {
    return NULL;
  }
  struct dynpoc_probe *p = &shm->probes[slot];
  // Sequentially consistent with the agent's clearing of enabled and its
  // reads of inflight: either it sees this run, or the run sees the probe
  // disabled.
  __atomic_add_fetch(&p->inflight, 1, __ATOMIC_SEQ_CST);
  int current =
      (__atomic_load_n(&p->gen, __ATOMIC_ACQUIRE) & DYNPOC_PROBE_GEN_MASK) ==
      gen;
  if (current) {
    *next = __atomic_load_n(&p->next, __ATOMIC_ACQUIRE);
  }
  if (!current || !__atomic_load_n(&p->enabled, __ATOMIC_SEQ_CST)) {
    __atomic_sub_fetch(&p->inflight, 1, __ATOMIC_RELEASE);
    return NULL;
  }
  __atomic_fetch_add(&shm->stat_handler_calls, 1, __ATOMIC_RELAXED);
  uint64_t hit = __atomic_add_fetch(&p->hits, 1, __ATOMIC_RELAXED);
  *inject = 0;
#ifdef DYNPOC_TEST
  if (p->test_inject && p->test_every && hit % p->test_every == 0) {
    *inject = p->test_inject;
  }
#else
  (void)hit;
#endif
  return p;
}

static void probe_done(struct dynpoc_probe *p) {
  __atomic_sub_fetch(&p->inflight, 1, __ATOMIC_RELEASE);
}

#define DEFAULT_RUN_BUDGET_NS (20ull * 1000 * 1000)

// Runs fn(arg) guarded (see dn_guarded) and accounts for an abort: the
// probe is disabled once it has had shm->fault_limit aborted runs.
static int run_guarded(struct dynpoc_probe *p, uint32_t tid, uint32_t inject,
                       void (*fn)(void *), void *arg) {
  struct dn_abort ab;
  int r = dn_guarded(tid, inject, fn, arg, &ab);
  if (r == DN_RUN_NOCTX) {
    __atomic_fetch_add(&shm->stat_dropped, 1, __ATOMIC_RELAXED);
    return r;
  }
  if (r != DN_RUN_ABORTED) {
    return r;
  }
  __atomic_fetch_add(ab.sig ? &shm->stat_aborts_fault
                            : &shm->stat_aborts_budget,
                     1, __ATOMIC_RELAXED);
  p->last_sig = (uint32_t)ab.sig;
  p->last_pc = ab.pc;
  p->last_addr = ab.addr;
  uint64_t faults = __atomic_add_fetch(&p->faults, 1, __ATOMIC_RELAXED);
  uint64_t limit = shm->fault_limit ? shm->fault_limit : 1;
  if (faults >= limit) {
    __atomic_store_n(&p->enabled, 0, __ATOMIC_RELEASE);
    uint32_t was = __atomic_exchange_n(&p->disabled, 1, __ATOMIC_ACQ_REL);
    if (!was) {
      __atomic_fetch_add(&shm->stat_probes_disabled, 1, __ATOMIC_RELAXED);
    }
  }
  return r;
}

// The work of one probe hit, run guarded.
struct dyninst_run {
  struct dynpoc_probe *p;
  const uint64_t *in;
};

static void dyninst_body(void *arg) {
  struct dyninst_run *d = arg;
#ifdef DYNPOC_TEST
  // Read in the guarded run: the address comes from the agent.
  uint64_t gc = __atomic_load_n(&shm->test_gc_flag, __ATOMIC_RELAXED);
  if (gc && __atomic_load_n((const uint8_t *)gc, __ATOMIC_RELAXED)) {
    __atomic_fetch_add(&shm->stat_run_in_gc, 1, __ATOMIC_RELAXED);
  }
  dn_test_misbehave();
#endif
  dn_run(d->p->cookie, d->in);
}

// Runs the probes of the site whose stub passed id, with the registers at
// the site in regs (n words, the last the injection PC, which run_site
// fills in). Each probe runs on a copy, in case a program writes to its
// input. Returns whether a probe ran.
static int run_site(uint32_t id, const uint64_t *regs, int n, uint32_t tid) {
  int ran = 0;
  for (int k = 0; k < DYNPOC_MAX_PROBES; k++) {
    uint32_t inject, next;
    struct dynpoc_probe *dp = probe_hit(id, &inject, &next);
    if (dp) {
      uint64_t in[33];
      for (int i = 0; i < n - 1; i++) {
        in[i] = regs[i];
      }
      in[n - 1] = dp->inject_pc;
      struct dyninst_run d = {.p = dp, .in = in};
      run_guarded(dp, tid, inject, dyninst_body, &d);
      probe_done(dp);
      ran = 1;
    }
    if (!next) {
      break;
    }
    id = next - 1;
  }
  return ran;
}

#if defined(__x86_64__)
// Layout of the frame that dynpoc_common_amd64 builds on the g0 stack.
struct dynpoc_regs_amd64 {
  uint64_t r15, r14, r13, r12, r11, r10, r9, r8;
  uint64_t rdi, rsi, rbp, rdx, rcx, rbx, rax;
  uint64_t rflags; // After the body's own arithmetic; see [gsp+32].
  // Goroutine stack pointer after the per-probe stub's pushes:
  // [gsp]=resume address, [gsp+8]=probe id, [gsp+16]=r13, [gsp+24]=r12,
  // [gsp+32]=rflags.
  uint64_t gsp;
};

HIDDEN void dynpoc_handler_amd64(struct dynpoc_regs_amd64 *r) {
  const uint64_t *frame = (const uint64_t *)r->gsp;
  // The stub's pushes sit below the SP at the probe's PC; r12 and r13 were
  // used as scratch after the stub saved them.
  uint64_t sp = r->gsp + 40;
  const uint64_t regs[17] = {r->rax, r->rdx, r->rcx, r->rbx, r->rsi,
                             r->rdi, r->rbp, sp,     r->r8,  r->r9,
                             r->r10, r->r11, frame[3], frame[2], r->r14,
                             r->r15, 0};
  if (!run_site((uint32_t)frame[1], regs, 17, my_tid(r->r14))) {
    return;
  }
  if (clobber_regs) {
    // Test mode: destroy the argument registers and the flags, so that
    // anything the trampoline fails to restore shows up as a wrong result
    // in the program.
    __asm__ volatile("mov $0xdead, %%eax\n"
                     "mov %%rax, %%rcx\n"
                     "mov %%rax, %%rdx\n"
                     "mov %%rax, %%rsi\n"
                     "mov %%rax, %%rdi\n"
                     "mov %%rax, %%r8\n"
                     "mov %%rax, %%r9\n"
                     "mov %%rax, %%r10\n"
                     "mov %%rax, %%r11\n"
                     "cmp %%rax, %%rax\n" ::
                         : "rax", "rcx", "rdx", "rsi", "rdi", "r8", "r9",
                           "r10", "r11", "cc", "memory");
  }
}
#elif defined(__aarch64__)
struct dynpoc_regs_arm64 {
  uint64_t x[31];
  // Goroutine stack pointer after the per-probe stub's pushes:
  // [gsp]=x16, [gsp+8]=x17, [gsp+16]=x15, [gsp+32]=probe id,
  // [gsp+40]=resume address.
  uint64_t gsp;
  uint64_t nzcv, pad;
};

HIDDEN void dynpoc_handler_arm64(struct dynpoc_regs_arm64 *r) {
  const uint64_t *frame = (const uint64_t *)r->gsp;
  // The stub's 64 bytes sit below the SP at the probe's PC; x15, x16 and
  // x17 were used as scratch after the stub saved them.
  uint64_t sp = r->gsp + 64;
  uint64_t regs[33];
  for (int i = 0; i < 31; i++) {
    regs[i] = r->x[i];
  }
  regs[15] = frame[2];
  regs[16] = frame[0];
  regs[17] = frame[1];
  regs[31] = sp;
  regs[32] = 0;
  if (!run_site((uint32_t)frame[4], regs, 33, my_tid(r->x[28]))) {
    return;
  }
  if (clobber_regs) {
    // Test mode: destroy the argument registers and the flags, so that
    // anything the trampoline fails to restore shows up as a wrong result
    // in the program.
    __asm__ volatile(
        "mov x0, #0xdead\n"
        "mov x1, x0\n mov x2, x0\n mov x3, x0\n mov x4, x0\n"
        "mov x5, x0\n mov x6, x0\n mov x7, x0\n mov x8, x0\n"
        "mov x9, x0\n mov x10, x0\n mov x11, x0\n mov x12, x0\n"
        "mov x13, x0\n mov x14, x0\n mov x15, x0\n"
        "msr nzcv, xzr\n" ::
            : "x0", "x1", "x2", "x3", "x4", "x5", "x6", "x7", "x8", "x9",
              "x10", "x11", "x12", "x13", "x14", "x15", "cc", "memory");
  }
}
#endif


// Returns an error if the process runs with a hardware shadow stack (x86
// CET, arm64 GCS): trampolines return to addresses no call pushed, which
// such a stack rejects with a fault.
static int check_shadow_stack(void) {
  uint64_t features = 0;
#if defined(__x86_64__)
  // ARCH_SHSTK_STATUS; ARCH_SHSTK_SHSTK is bit 0.
  if (dp_syscall(SYS_arch_prctl, 0x5005, &features) == 0 && (features & 1)) {
    dp_log("dynpoc: the process uses a CET shadow stack\n");
    return -ENOTSUP;
  }
#elif defined(__aarch64__)
  // PR_GET_SHADOW_STACK_STATUS; PR_SHADOW_STACK_ENABLE is bit 0.
  if (dp_syscall(SYS_prctl, 74, &features, 0, 0, 0) == 0 && (features & 1)) {
    dp_log("dynpoc: the process uses a guarded control stack\n");
    return -ENOTSUP;
  }
#endif
  (void)features;
  return 0;
}

extern void dynpoc_common_amd64(void);
extern void dynpoc_common_arm64(void);

// ---------------------------------------------------------------------------
// Trampoline memory.

#ifndef MFD_NOEXEC_SEAL
#define MFD_NOEXEC_SEAL 0x8u
#endif
#ifndef MFD_EXEC
#define MFD_EXEC 0x10u
#endif

#define MAX_TRAMP_PAGES 256

// Executable trampoline mappings and their writable aliases (rw == rx for
// the RWX fallback).
static struct {
  uint64_t rx, rw, size;
  uint64_t used; // Bytes handed out by alloc_near.
} tramps[MAX_TRAMP_PAGES];
static int ntramps;

static int memfd_exec(void) {
  // vm.memfd_noexec may require MFD_EXEC for an executable memfd; kernels
  // older than 6.3 reject the flag.
  int fd = (int)dp_syscall(SYS_memfd_create, "dynpoc-tramp",
                           MFD_CLOEXEC | MFD_EXEC);
  if (fd == -EINVAL) {
    fd = (int)dp_syscall(SYS_memfd_create, "dynpoc-tramp", MFD_CLOEXEC);
  }
  return fd;
}

static int map_tramp(uint64_t at, uint64_t size) {
  if (ntramps == MAX_TRAMP_PAGES) {
    return -ENOSPC;
  }
  uint64_t rw = 0;
  int fd = memfd_exec();
  if (fd >= 0 && dp_syscall(SYS_ftruncate, fd, size) == 0) {
    void *x = dp_mmap((void *)at, size, PROT_READ | PROT_EXEC,
                      MAP_SHARED | MAP_FIXED_NOREPLACE, fd, 0);
    if (!dp_mmap_failed(x) && (uint64_t)x != at) {
      dp_munmap(x, size);
      x = (void *)-1;
    }
    if (!dp_mmap_failed(x)) {
      void *w = dp_mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
      if (!dp_mmap_failed(w)) {
        rw = (uint64_t)w;
      } else {
        dp_munmap(x, size);
      }
    }
  }
  if (fd >= 0) {
    dp_close(fd);
  }
  if (rw) {
    __atomic_fetch_add(&shm->stat_tramp_dual_mapped, 1, __ATOMIC_RELAXED);
  } else {
    void *p = dp_mmap((void *)at, size, PROT_READ | PROT_WRITE | PROT_EXEC,
                      MAP_PRIVATE | MAP_ANONYMOUS | MAP_FIXED_NOREPLACE, -1,
                      0);
    if (dp_mmap_failed(p)) {
      return (int)(long)p;
    }
    if ((uint64_t)p != at) {
      dp_munmap(p, size);
      return -EEXIST;
    }
    rw = at;
    __atomic_fetch_add(&shm->stat_tramp_rwx, 1, __ATOMIC_RELAXED);
  }
  tramps[ntramps].rx = at;
  tramps[ntramps].rw = rw;
  tramps[ntramps].size = size;
  ntramps++;
  return 0;
}

// The stubs alloc_near handed out. A stub the agent frees (or every stub,
// once a reset restored every site) is quarantined: a thread can still run
// it, or a handler it called. tramp_reclaim frees the quarantined stubs once
// a stop of every thread shows none can return to one.
#define MAX_TRAMP_BLOCKS 16384
enum { TB_USED = 1, TB_QUARANTINED, TB_FREE };
static struct tblock {
  uint64_t addr;
  uint32_t size;
  uint32_t state;
} tblocks[MAX_TRAMP_BLOCKS];
static uint32_t ntblocks, nquarantined;

// Reports whether [a, a + alen) lies inside [b, b + blen). Addresses come
// from the agent, so neither sum may wrap.
static int range_in(uint64_t a, uint64_t alen, uint64_t b, uint64_t blen) {
  return a >= b && alen <= blen && a - b <= blen - alen;
}

// Returns the block that contains [addr, addr + len), or NULL if none does
// (the block table was full when it was handed out).
static struct tblock *tblock_find(uint64_t addr, uint64_t len) {
  for (uint32_t i = 0; i < ntblocks; i++) {
    struct tblock *b = &tblocks[i];
    if (range_in(addr, len, b->addr, b->size)) {
      return b;
    }
  }
  return NULL;
}

// Reports whether [addr, addr + len) may be written or branched to: it is
// trampoline memory that is handed out and not freed.
static int tramp_usable(uint64_t addr, uint64_t len) {
  struct tblock *b = tblock_find(addr, len);
  if (b) {
    return b->state == TB_USED;
  }
  for (int i = 0; i < ntramps; i++) {
    if (range_in(addr, len, tramps[i].rx, tramps[i].used)) {
      return ntblocks == MAX_TRAMP_BLOCKS;
    }
  }
  return 0;
}

static int write_tramp(uint64_t addr, const uint8_t *data, uint32_t len) {
  if (!tramp_usable(addr, len)) {
    return -EFAULT;
  }
  for (int i = 0; i < ntramps; i++) {
    if (range_in(addr, len, tramps[i].rx, tramps[i].size)) {
      memcpy((void *)(tramps[i].rw + (addr - tramps[i].rx)), data, len);
      dp_clear_cache((void *)addr, (void *)(addr + len));
      return 0;
    }
  }
  return -EFAULT;
}

static int tramp_reclaim(void);
static int alloc_fresh(uint64_t target, uint64_t want, uint64_t range,
                       uint64_t *out);

static int within_range(uint64_t a, uint64_t len, uint64_t target,
                        uint64_t range) {
  uint64_t lo = a < target ? a : target;
  uint64_t hi = a + len > target ? a + len : target;
  return hi - lo <= range;
}

// Hands out a freed block of at least want bytes within range of target.
static int tblock_reuse(uint64_t target, uint64_t want, uint64_t range,
                        uint64_t *out) {
  for (uint32_t i = 0; i < ntblocks; i++) {
    struct tblock *b = &tblocks[i];
    if (b->state == TB_FREE && b->size >= want &&
        within_range(b->addr, b->size, target, range)) {
      b->state = TB_USED;
      __atomic_fetch_add(&shm->stat_tramp_reused, 1, __ATOMIC_RELAXED);
      *out = b->addr;
      return 0;
    }
  }
  return -ENOSPC;
}

static void tblock_add(uint64_t addr, uint64_t size) {
  if (ntblocks < MAX_TRAMP_BLOCKS) {
    tblocks[ntblocks++] = (struct tblock){addr, (uint32_t)size, TB_USED};
  }
}

// Quarantined stubs from which a reclaim is worth a stop of every thread
// before mapping more trampoline memory.
#define RECLAIM_MIN 32

// Returns trampoline space for size bytes within branch range of target.
// Stubs are carved out of the trampoline pages one after another, sharing
// pages, so that a stub costs 64 bytes or so rather than a page; freed
// stubs are reused once tramp_reclaim shows that no thread can still be in
// one.
static int alloc_near(uint64_t target, uint64_t size, uint64_t *out) {
#if defined(__x86_64__)
  const uint64_t range = (1ull << 31) - (16ull << 20);
#else
  const uint64_t range = (128ull << 20) - (1ull << 20);
#endif
  if (size == 0 || size > (1u << 20)) {
    return -EINVAL;
  }
  uint64_t want = (size + 63) & ~63ull;
  if (tblock_reuse(target, want, range, out) == 0) {
    return 0;
  }
  if (nquarantined >= RECLAIM_MIN && tramp_reclaim() == 0 &&
      tblock_reuse(target, want, range, out) == 0) {
    return 0;
  }
  int r = alloc_fresh(target, want, range, out);
  if (r == -ENOSPC && nquarantined > 0 && tramp_reclaim() == 0) {
    r = tblock_reuse(target, want, range, out);
  }
  return r;
}

// Carves want bytes within range of target out of the trampoline pages,
// mapping a page if none has room.
static int alloc_fresh(uint64_t target, uint64_t want, uint64_t range,
                       uint64_t *out) {
  uint64_t size;
  for (int i = 0; i < ntramps; i++) {
    uint64_t a = tramps[i].rx + tramps[i].used;
    if (tramps[i].used + want > tramps[i].size) {
      continue;
    }
    if (within_range(a, want, target, range)) {
      tramps[i].used += want;
      tblock_add(a, want);
      *out = a;
      return 0;
    }
  }
  size = (want + page_size - 1) & ~(uint64_t)(page_size - 1);
  static struct dp_maps maps;
  long mr = dp_maps_open(&maps);
  if (mr < 0) {
    return (int)mr;
  }
  uint64_t prev_end = 0x10000;
  uint64_t best = 0, best_dist = UINT64_MAX;
  for (;;) {
    uint64_t start, end;
    int prot;
    int last = !dp_maps_next(&maps, &start, &end, &prot);
    if (last) {
      start = 1ull << 47;
      end = start;
    }
    if (start > prev_end && start - prev_end >= size) {
      // Candidate closest to target inside the gap [prev_end, start).
      uint64_t c = target;
      if (c < prev_end) {
        c = prev_end;
      }
      if (c > start - size) {
        c = start - size;
      }
      c &= ~(uint64_t)(page_size - 1);
      if (c >= prev_end) {
        uint64_t dist = c > target ? c - target : target - c;
        if (dist < best_dist) {
          best = c;
          best_dist = dist;
        }
      }
    }
    if (end > prev_end) {
      prev_end = end;
    }
    if (last) {
      break;
    }
  }
  dp_maps_close(&maps);
  if (best == 0 || best_dist + size > range) {
    return -ENOSPC;
  }
  int r = map_tramp(best, size);
  if (r == 0) {
    tramps[ntramps - 1].used = want;
    tblock_add(best, want);
    *out = best;
  }
  return r;
}

// ---------------------------------------------------------------------------
// Stop-the-world text patching.
//
// The control thread signals every other thread with STW_SIG. Each handler
// records the interrupted PC and SP and whether it interrupted another signal
// handler (its SP was on the alternate signal stack), acknowledges, and
// sleeps until released. Between ack and release the control thread must
// not call anything that can take a lock another thread might hold (no
// malloc, no stdio), so thread enumeration uses getdents64 on a static
// buffer.
//
// A round patches only if every thread acknowledged it or is known to have
// exited (tgkill failed with ESRCH, or its /proc entry is gone or a zombie):
// any other doubt fails the round. A thread that cannot take the signal yet
// (it blocks it, or it is stopped) ends the round as soon as it is seen, so
// that the other threads are not held for the ack timeout, and the round is
// retried: Go blocks SIGURG only for moments (while a signal handler runs,
// and around thread creation and exit). One that stays that way until the
// patch deadline fails the patch with -EBUSY.
//
// A thread keeps its slot across rounds, so that a handler that is late for
// one round (it found its slot, then was descheduled past the round's
// timeout) can only write to its own slot. A slot is reused only for a
// thread id whose thread exited.

#define STW_MAX_THREADS 4096
#define STW_ACK_TIMEOUT_NS (100ull * 1000 * 1000)
// How often a round checks whether a thread that has not acknowledged yet
// can take the signal.
#define STW_STATE_CHECK_NS (1000ull * 1000)
// A patch gives up after this long, well before the agent's command
// timeout (proto.Client.Do).
#define STW_PATCH_DEADLINE_NS (3000ull * 1000 * 1000)
// How far above each stopped thread's SP the round looks for saved PCs
// inside the patch region (see stw_saved_pc_inside).
#define STW_SCAN_BYTES (32u << 10)

struct stw_slot {
  int32_t tid;
  int32_t gone; // Coordinator only: no ack is expected this round.
  int32_t dead; // The thread exited: the slot can take another thread.
  uint32_t nested;
  uint64_t acked; // Generation acknowledged.
  // Nonzero from when the coordinator sends the thread the alternate stop
  // signal (see stw_send_alt) until the thread's handler takes it.
  uint64_t alt_gen;
  uint64_t pc;
  uint64_t sp;
  uint64_t g; // Go's g register (r14, x28) where the thread stopped.
  // Set by the coordinator before it sends the thread the stop signal,
  // cleared by the thread's handler (see stw_handler).
  uint32_t urg_sent;
};

static struct stw_slot stw_slots[STW_MAX_THREADS];
static uint32_t stw_nslots;
static uint64_t stw_gen;
static uint64_t stw_release;
// Low 32 bits of stw_release, the futex word stopped threads sleep on.
static uint32_t stw_release_word;
// Set from DYNPOC_NO_STW=1 in libdynpoc-test.so: patch without stopping
// other threads. Only for demonstrating that the stop-the-world protocol is
// needed.
#ifdef DYNPOC_TEST
static int stw_disabled;
#else
#define stw_disabled 0
#endif
static char stw_dirbuf[65536];

typedef void (*sigaction_fn)(int, siginfo_t *, void *);
typedef void (*sighandler_fn)(int);

// A signal handler of ours chained in front of the handler that was
// installed before it (normally the Go runtime's).
//
// Code the probes patched in depends on some of these handlers for as long
// as it is live, so the control thread puts ours back in front whenever
// someone replaces it (housekeeping). The replacing handler may itself
// chain to ours, the handler it replaced: forwarding to it then comes back
// to ours, which on that second entry forwards to the next handler (see
// chain_target), ending the loop.
#define CHAIN_FWD_SLOTS 256
struct chain {
  int sig;
  void *handler;
  int installed;
  // The previous handler. Handlers may be reading it while chain_install
  // replaces it, so it is published as a pointer to one of two copies.
  struct dp_sigaction buf[2];
  struct dp_sigaction *prev;
  // The handler ours replaced when first installed.
  struct dp_sigaction orig;
  // Threads that are forwarding the signal right now, the frame address of
  // chain_forward when they started, and how many handlers the signal came
  // back to ours from (see chain_target).
  int32_t fwd[CHAIN_FWD_SLOTS];
  uint64_t fwd_sp[CHAIN_FWD_SLOTS];
  uint32_t fwd_depth[CHAIN_FWD_SLOTS];
};

static struct chain stw_chain;

static int chain_has_prev_handler(const struct dp_sigaction *p) {
  return (p->flags & SA_SIGINFO)
             ? p->handler != NULL
             : p->handler != (void *)SIG_DFL && p->handler != (void *)SIG_IGN;
}

static void chain_call(const struct dp_sigaction *p, int sig, siginfo_t *si,
                       void *ucv) {
  if (!chain_has_prev_handler(p)) {
    return;
  }
  if (p->flags & SA_SIGINFO) {
    ((sigaction_fn)p->handler)(sig, si, ucv);
  } else {
    ((sighandler_fn)p->handler)(sig);
  }
}

// The handler that a signal forwarded on one thread goes to after it came
// back to ours from depth handlers: prev, then the handler ours replaced
// first, then the Go runtime's, skipping a handler already tried. Two
// handlers can each chain to the other: a C library's that ours replaced
// first, then installed again in front of ours, so that it now chains to
// ours. The Go runtime's handler is the one ours replaced on SIGURG, which Go
// always handles; it never chains back to ours, since it forwards only to
// the handler that was there before Go's. Returns NULL past the last.
static const struct dp_sigaction *chain_target(struct chain *c,
                                               const struct dp_sigaction *p,
                                               uint32_t depth) {
  const struct dp_sigaction *cands[3] = {
      p, &c->orig, stw_chain.installed ? &stw_chain.orig : NULL};
  uint32_t n = 0;
  for (int i = 0; i < 3; i++) {
    const struct dp_sigaction *h = cands[i];
    if (!h || !chain_has_prev_handler(h)) {
      continue;
    }
    int dup = 0;
    for (int j = 0; j < i; j++) {
      dup |= cands[j] && chain_has_prev_handler(cands[j]) &&
             cands[j]->handler == h->handler;
    }
    if (!dup && n++ == depth) {
      return h;
    }
  }
  return NULL;
}

// Whether the frame at outer, below which a handler runs at sp, is on the
// stack that handler runs on: the signal stack this thread uses now, or
// without one, the thread's stack, a little above sp. A slot left by a thread
// that exited, whose id a new thread got, fails this unless the new thread
// runs on the old one's signal stack.
static int chain_frame_on_stack(uint64_t outer, uint64_t sp) {
  if (outer <= sp) {
    return 0;
  }
  stack_t ss;
  if (dp_syscall(SYS_sigaltstack, NULL, &ss) == 0 &&
      (ss.ss_flags & SS_ONSTACK)) {
    uint64_t lo = (uint64_t)ss.ss_sp;
    return outer >= lo && outer < lo + ss.ss_size;
  }
  return outer - sp < 256 * 1024;
}

// Frees the slots of threads that exited: a thread whose handler left with
// siglongjmp keeps its slot until it forwards again (see chain_forward).
static void chain_reclaim(struct chain *c) {
  for (int i = 0; i < CHAIN_FWD_SLOTS; i++) {
    int32_t tid = __atomic_load_n(&c->fwd[i], __ATOMIC_ACQUIRE);
    if (tid != 0 && dp_syscall(SYS_tgkill, self_pid, tid, 0) == -ESRCH) {
      __atomic_compare_exchange_n(&c->fwd[i], &tid, 0, 0, __ATOMIC_ACQ_REL,
                                  __ATOMIC_RELAXED);
    }
  }
}

// Forwards the signal to the handler c's replaced, prev, unless it reached
// ours from there, on this thread, while that call is in progress: then to
// the next of chain_target. With no handler left, the signal gets its
// default action: SIGURG is ignored, a fault kills the process.
static void chain_forward(struct chain *c, int sig, siginfo_t *si,
                          void *ucv) {
  struct dp_sigaction *p = __atomic_load_n(&c->prev, __ATOMIC_ACQUIRE);
  if (!chain_has_prev_handler(p)) {
    return;
  }
  int32_t tid = (int32_t)dp_gettid();
  uint64_t sp = (uint64_t)__builtin_frame_address(0);
  int slot = -1;
  for (int i = 0; i < CHAIN_FWD_SLOTS; i++) {
    if (__atomic_load_n(&c->fwd[i], __ATOMIC_ACQUIRE) != tid) {
      continue;
    }
    // A handler this thread forwarded to chained back to ours: its call is
    // deeper on the same stack.
    if (chain_frame_on_stack(c->fwd_sp[i], sp)) {
      uint32_t depth = ++c->fwd_depth[i];
      const struct dp_sigaction *t = chain_target(c, p, depth);
      if (t) {
        chain_call(t, sig, si, ucv);
      } else if (sig != SIGURG) {
        __atomic_fetch_add(&shm->stat_sig_chain_loops, 1, __ATOMIC_RELAXED);
        struct dp_sigaction dfl = {.handler = (void *)SIG_DFL};
        dp_rt_sigaction(sig, &dfl, NULL);
      }
      c->fwd_depth[i] = depth - 1;
      return;
    }
    // A new delivery, at the same depth or above: the handler this thread
    // forwarded to before never returned (it left with siglongjmp), and
    // left the slot taken.
    __atomic_fetch_add(&shm->stat_sig_fwd_stale, 1, __ATOMIC_RELAXED);
    slot = i;
    break;
  }
  // With the table full, the slots of threads that exited are freed, and the
  // table is searched again even if this thread freed none: another thread
  // that found it full at the same time may have freed them first.
  for (int pass = 0; pass < 2 && slot < 0; pass++) {
    if (pass == 1) {
      chain_reclaim(c);
    }
    for (int i = 0; i < CHAIN_FWD_SLOTS && slot < 0; i++) {
      int32_t zero = 0;
      if (__atomic_compare_exchange_n(&c->fwd[i], &zero, tid, 0,
                                      __ATOMIC_ACQ_REL, __ATOMIC_RELAXED)) {
        slot = i;
      }
    }
  }
  if (slot < 0) {
    // Too many threads at once to tell a loop: go to the last handler,
    // which does not chain back.
    const struct dp_sigaction *t = NULL;
    for (uint32_t d = 0; chain_target(c, p, d); d++) {
      t = chain_target(c, p, d);
    }
    chain_call(t ? t : p, sig, si, ucv);
    return;
  }
  // Only this thread reads them, from a handler that p calls.
  c->fwd_sp[slot] = sp;
  c->fwd_depth[slot] = 0;
  __atomic_signal_fence(__ATOMIC_SEQ_CST);
  chain_call(p, sig, si, ucv);
  __atomic_store_n(&c->fwd[slot], 0, __ATOMIC_RELEASE);
}

// Installs c's handler unless it is still installed. If someone
// (signal.Reset, a C library) replaced it since, it chains to whatever is
// there now.
static int chain_install(struct chain *c) {
  struct dp_sigaction cur;
  long r = dp_rt_sigaction(c->sig, NULL, &cur);
  if (r != 0) {
    return (int)r;
  }
  if ((cur.flags & SA_SIGINFO) && cur.handler == c->handler) {
    return 0;
  }
  if (c->installed) {
    __atomic_fetch_add(&shm->stat_sig_reinstalls, 1, __ATOMIC_RELAXED);
    struct dp_sigaction *prev = __atomic_load_n(&c->prev, __ATOMIC_RELAXED);
    struct dp_sigaction *next = prev == &c->buf[0] ? &c->buf[1] : &c->buf[0];
    *next = cur;
    __atomic_store_n(&c->prev, next, __ATOMIC_RELEASE);
  } else {
    c->orig = cur;
    __atomic_store_n(&c->prev, &c->orig, __ATOMIC_RELEASE);
  }
  struct dp_sigaction sa = {
      .handler = c->handler,
      .flags = SA_SIGINFO | SA_ONSTACK | SA_RESTART | SA_RESTORER,
      .restorer = (void *)dynpoc_sigreturn,
      .mask = ~0ull,
  };
  __atomic_thread_fence(__ATOMIC_SEQ_CST);
  struct dp_sigaction old;
  r = dp_rt_sigaction(c->sig, &sa, &old);
  if (r != 0) {
    return (int)r;
  }
  if (old.handler != cur.handler || old.flags != cur.flags) {
    // Someone (a C library) installed a handler between the read and the
    // install: the install replaced that one, which rt_sigaction returns
    // atomically, so it is the one to chain to.
    struct dp_sigaction *prev = __atomic_load_n(&c->prev, __ATOMIC_RELAXED);
    struct dp_sigaction *next = prev == &c->buf[0] ? &c->buf[1] : &c->buf[0];
    *next = old;
    __atomic_store_n(&c->prev, next, __ATOMIC_RELEASE);
  }
  c->installed = 1;
  return 0;
}

static void stw_stop(void *ucv);
static struct stw_slot *stw_self_slot(void);
static void stw_handler(int sig, siginfo_t *si, void *ucv);
static int in_runtime_code(uint64_t pc);

// Aborts the guarded run the signal interrupted, if it should (see
// dn_on_signal), by making the thread resume at dynpoc_guarded_abort.
static int abort_run(int sig, siginfo_t *si, void *ucv, int watchdog) {
  ucontext_t *uc = ucv;
#if defined(__x86_64__)
  greg_t *sp = &uc->uc_mcontext.gregs[REG_RSP];
  greg_t *pc = &uc->uc_mcontext.gregs[REG_RIP];
#elif defined(__aarch64__)
  __typeof__(uc->uc_mcontext.sp) *sp = &uc->uc_mcontext.sp;
  __typeof__(uc->uc_mcontext.pc) *pc = &uc->uc_mcontext.pc;
#endif
  uint64_t rsp = dn_on_signal(sig, (uint64_t)*sp, (uint64_t)*pc,
                              watchdog ? 0 : (uint64_t)si->si_addr, watchdog);
  if (!rsp) {
    return 0;
  }
  *sp = rsp;
  *pc = (uint64_t)(uintptr_t)dynpoc_guarded_abort;
  return 1;
}

// The stop signal is SIGURG, chained to the Go runtime's handler. Go
// uses SIGURG for async preemption and never blocks it (blockableSig), not
// even in the thread os/signal keeps with every other signal blocked, and its
// handler tolerates spurious SIGURGs. Every delivery runs the stop logic
// (which ignores signals outside a round) and is then passed to the handler
// that was installed before ours, except one of our own stop signals while
// Go's async preemption is off (see stw_handler).
static struct chain stw_chain = {
    .sig = SIGURG,
    .handler = (void *)stw_handler,
    .prev = &stw_chain.buf[0],
};

// SIGURG is also the watchdog's signal (dn_watchdog): one that interrupted
// a run the watchdog asked to stop aborts it instead of reaching Go.
//
// With async preemption off, Go sends no SIGURG of its own, and its
// handler has nothing to do with one of ours, so ours is not forwarded.
// Forwarding it there can deadlock the program, through a bug in Go's
// handler (seen with Go 1.27): Go takes a thread whose M is an extra M (a
// C thread that called into Go) with isExtraInC set for one that runs no
// Go code, and calls needm for it. But cgocallbackg sets isExtraInC before
// it reenters the system call at the end of a callback, and clears it only
// after exitsyscall at the start of one, where the thread can wait for a P
// for a long time (stoplockedm). In those windows the M belongs to the
// thread. needm takes a free extra M and, when there is none, waits in
// lockextra, with every signal blocked, for one to be freed or made. A new
// one is made only by a thread that runs Go code on a P, and a stop of the
// world (GC) waits for the P that the waiting thread holds or was handed,
// so neither ever comes. With async preemption on, Go's handler returns
// before needm for a SIGURG on such a thread.
//
// A delivery is taken for ours if the coordinator flagged the thread's slot
// when it sent the round's signal (stw_signal). Signals that the kernel
// merged with ours are dropped with it, which only matters for a SIGURG
// another process sent. With async preemption on, ours is forwarded: a Go
// preemption request merged with it would otherwise be lost, and with it
// every later one to that M, since Go sends one only while the last was
// handled (m.signalPending).
static void stw_handler(int sig, siginfo_t *si, void *ucv) {
  ucontext_t *uc = ucv;
#if defined(__x86_64__)
  uint64_t ipc = (uint64_t)uc->uc_mcontext.gregs[REG_RIP];
#else
  uint64_t ipc = (uint64_t)uc->uc_mcontext.pc;
#endif
  if (in_runtime_code(ipc)) {
    __atomic_fetch_add(&shm->stat_sig_in_probe, 1, __ATOMIC_RELAXED);
  }
  // Before stw_stop: once it returns, the coordinator may have flagged the
  // slot for the next round's signal.
  int keep = 0;
  if (go_async_preempt_off && *go_async_preempt_off != 0) {
    struct stw_slot *s = stw_self_slot();
    keep = s && __atomic_exchange_n(&s->urg_sent, 0, __ATOMIC_ACQ_REL);
  }
  stw_stop(ucv);
  if (abort_run(sig, si, ucv, 1 /* watchdog */)) {
    return;
  }
  if (keep) {
    __atomic_fetch_add(&shm->stat_stw_urg_kept, 1, __ATOMIC_RELAXED);
    return;
  }
  chain_forward(&stw_chain, sig, si, ucv);
}

// Synchronous faults. A fault in a probe run aborts the run (dn_on_signal);
// those signals never reach Go, which would crash the program for a fault
// outside Go code.
//
// A stub runs the instruction it displaced from the patch site at another
// address. If that instruction faults (Go's nil checks are loads that
// fault), the Go runtime's handler must see the fault at the site, inside
// the function, where it finds the metadata to turn the fault into a panic;
// at the stub's address it would abort the program. The displaced
// instruction runs with the registers and stack exactly as at the site, so
// changing the PC is enough.
static void fault_handler(int sig, siginfo_t *si, void *ucv);
#define NFAULT_CHAINS 5
static struct chain fault_chains[NFAULT_CHAINS] = {
    {.sig = SIGSEGV, .handler = (void *)fault_handler,
     .prev = &fault_chains[0].buf[0]},
    {.sig = SIGBUS, .handler = (void *)fault_handler,
     .prev = &fault_chains[1].buf[0]},
    {.sig = SIGFPE, .handler = (void *)fault_handler,
     .prev = &fault_chains[2].buf[0]},
    {.sig = SIGILL, .handler = (void *)fault_handler,
     .prev = &fault_chains[3].buf[0]},
    {.sig = SIGTRAP, .handler = (void *)fault_handler,
     .prev = &fault_chains[4].buf[0]},
};

static void fault_handler(int sig, siginfo_t *si, void *ucv) {
  // The alternate stop signal (see stw_send_alt). A real fault has a
  // positive si_code.
  if ((sig == SIGSEGV || sig == SIGBUS) && si->si_code == SI_TKILL &&
      si->si_pid == self_pid) {
    struct stw_slot *s = stw_self_slot();
    if (s && __atomic_exchange_n(&s->alt_gen, 0, __ATOMIC_ACQ_REL)) {
      stw_stop(ucv);
      return;
    }
  }
  struct chain *c = &fault_chains[0];
  for (int i = 0; i < NFAULT_CHAINS; i++) {
    if (fault_chains[i].sig == sig) {
      c = &fault_chains[i];
    }
  }
  ucontext_t *uc = ucv;
#if defined(__x86_64__)
  uint64_t *pc = (uint64_t *)&uc->uc_mcontext.gregs[REG_RIP];
#elif defined(__aarch64__)
  uint64_t *pc = (uint64_t *)&uc->uc_mcontext.pc;
#endif
  // A guarded read of a bad address returns an error, like
  // bpf_probe_read_user, without aborting the run.
  if ((sig == SIGSEGV || sig == SIGBUS) &&
      *pc >= (uint64_t)&dynpoc_copy_user &&
      *pc < (uint64_t)&dynpoc_copy_user_fixup) {
    *pc = (uint64_t)&dynpoc_copy_user_fixup;
    __atomic_fetch_add(&shm->stat_copy_faults, 1, __ATOMIC_RELAXED);
    return;
  }
  if (abort_run(sig, si, ucv, 0 /* watchdog */)) {
    return;
  }
  // The agent changes the entries below while threads fault: an entry is
  // used only if its key (trap_pc, reloc_pc) reads the same before and after
  // its other fields (see the driver's setRemap).
#if defined(__x86_64__)
  // An int3 line-probe site: the thread continues at the probe's stub, as
  // if a jmp had been there. The stub runs the displaced instruction and
  // jumps back after it.
  if (sig == SIGTRAP) {
    for (int i = 0; i < DYNPOC_MAX_PROBES + DYNPOC_MAX_RETIRED; i++) {
      uint64_t *tp, *sp;
      if (i < DYNPOC_MAX_PROBES) {
        struct dynpoc_probe *p = &shm->probes[i];
        tp = &p->trap_pc;
        sp = &p->trap_stub;
      } else {
        struct dynpoc_remap *m = &shm->retired[i - DYNPOC_MAX_PROBES];
        tp = &m->trap_pc;
        sp = &m->trap_stub;
      }
      uint64_t trap = __atomic_load_n(tp, __ATOMIC_ACQUIRE);
      if (trap == 0 || trap + 1 != *pc) {
        continue;
      }
      uint64_t stub = __atomic_load_n(sp, __ATOMIC_ACQUIRE);
      if (__atomic_load_n(tp, __ATOMIC_ACQUIRE) == trap) {
        *pc = stub;
        __atomic_fetch_add(&shm->stat_trap_hits, 1, __ATOMIC_RELAXED);
        return;
      }
    }
  }
#endif
  if (sig == SIGSEGV || sig == SIGBUS || sig == SIGFPE) {
    for (int i = 0; i < DYNPOC_MAX_PROBES + DYNPOC_MAX_RETIRED; i++) {
      uint64_t *rp, *op, *np;
      if (i < DYNPOC_MAX_PROBES) {
        struct dynpoc_probe *p = &shm->probes[i];
        rp = &p->reloc_pc;
        op = &p->orig_pc;
        np = &p->reloc_len;
      } else {
        struct dynpoc_remap *m = &shm->retired[i - DYNPOC_MAX_PROBES];
        rp = &m->reloc_pc;
        op = &m->orig_pc;
        np = &m->reloc_len;
      }
      uint64_t reloc = __atomic_load_n(rp, __ATOMIC_ACQUIRE);
      if (reloc == 0) {
        continue;
      }
      uint64_t orig = __atomic_load_n(op, __ATOMIC_ACQUIRE);
      uint64_t n = __atomic_load_n(np, __ATOMIC_ACQUIRE);
      if (__atomic_load_n(rp, __ATOMIC_ACQUIRE) == reloc &&
          *pc - reloc < n) {
        *pc = orig + (*pc - reloc);
        __atomic_fetch_add(&shm->stat_fault_remaps, 1, __ATOMIC_RELAXED);
        break;
      }
    }
  }
  struct dp_sigaction *prev = __atomic_load_n(&c->prev, __ATOMIC_ACQUIRE);
  if (!chain_has_prev_handler(prev)) {
    // Nothing to chain to: put the previous disposition back, so the
    // fault, which happens again on return, gets the default action.
    dp_rt_sigaction(sig, prev, NULL);
    c->installed = 0;
    return;
  }
  chain_forward(c, sig, si, ucv);
}

static void stw_stop(void *ucv) {
  uint64_t gen = __atomic_load_n(&stw_gen, __ATOMIC_ACQUIRE);
  if (__atomic_load_n(&stw_release, __ATOMIC_ACQUIRE) >= gen) {
    return;
  }
  struct stw_slot *s = stw_self_slot();
  if (!s) {
    return;
  }
  ucontext_t *uc = ucv;
#if defined(__x86_64__)
  uint64_t pc = (uint64_t)uc->uc_mcontext.gregs[REG_RIP];
  uint64_t sp = (uint64_t)uc->uc_mcontext.gregs[REG_RSP];
  uint64_t g = (uint64_t)uc->uc_mcontext.gregs[REG_R14];
#elif defined(__aarch64__)
  uint64_t pc = uc->uc_mcontext.pc;
  uint64_t sp = uc->uc_mcontext.sp;
  uint64_t g = uc->uc_mcontext.regs[28];
#endif
  stack_t ss;
  uint32_t nested = 0;
  if (dp_syscall(SYS_sigaltstack, NULL, &ss) == 0 &&
      !(ss.ss_flags & SS_DISABLE)) {
    uint64_t lo = (uint64_t)ss.ss_sp;
    nested = sp >= lo && sp < lo + ss.ss_size;
  }
  s->pc = pc;
  s->sp = sp;
  s->g = g;
  s->nested = nested;
  __atomic_store_n(&s->acked, gen, __ATOMIC_RELEASE);
  // Sleep rather than spin, so the threads still to be stopped get CPU.
  for (int spins = 0;
       __atomic_load_n(&stw_release, __ATOMIC_ACQUIRE) < gen; spins++) {
    if (spins < 100) {
      cpu_relax();
      continue;
    }
    dp_syscall(SYS_futex, &stw_release_word, FUTEX_WAIT_PRIVATE,
               (uint32_t)(gen - 1), NULL, NULL, 0);
  }
  // Cross-modifying code: execute a context-synchronizing instruction
  // before running possibly modified instructions.
#if defined(__x86_64__)
  {
    uint32_t a = 0, b, c = 0, d;
    __asm__ volatile("cpuid" : "+a"(a), "=b"(b), "+c"(c), "=d"(d)::"memory");
  }
#elif defined(__aarch64__)
  __asm__ volatile("isb" ::: "memory");
#endif
}

// The calling thread's slot, or NULL.
static struct stw_slot *stw_self_slot(void) {
  int tid = dp_gettid();
  uint32_t n = __atomic_load_n(&stw_nslots, __ATOMIC_ACQUIRE);
  for (uint32_t i = 0; i < n; i++) {
    if (__atomic_load_n(&stw_slots[i].tid, __ATOMIC_ACQUIRE) == tid &&
        !__atomic_load_n(&stw_slots[i].dead, __ATOMIC_ACQUIRE)) {
      return &stw_slots[i];
    }
  }
  return NULL;
}

static int parse_int(const char *s) {
  int v = 0;
  if (*s < '0' || *s > '9') {
    return -1;
  }
  for (; *s >= '0' && *s <= '9'; s++) {
    v = v * 10 + (*s - '0');
  }
  return *s ? -1 : v;
}

struct linux_dirent64 {
  uint64_t d_ino;
  int64_t d_off;
  unsigned short d_reclen;
  unsigned char d_type;
  char d_name[];
};

// What /proc/self/task/<tid>/status says about a thread.
enum task_state {
  TASK_RUNNABLE, // It may still acknowledge.
  TASK_EXITED,   // It exited (its entry is gone, or it is a zombie).
  TASK_BLOCKED,  // It cannot take a stop signal: it is stopped.
  TASK_MASKED,   // It blocks the stop signal (SIGURG): blk has its mask.
};

static enum task_state task_state(int tid, uint64_t *blk);

// Signals the thread of slot s for the current round. Returns 0, or a
// negative errno that fails the round: only ESRCH shows that the thread
// exited.
static int stw_signal(struct stw_slot *s) {
  __atomic_store_n(&s->urg_sent, 1, __ATOMIC_RELEASE);
  long r = dp_syscall(SYS_tgkill, self_pid, s->tid, stw_chain.sig);
  if (r == 0) {
    return 0;
  }
  __atomic_store_n(&s->urg_sent, 0, __ATOMIC_RELEASE);
  if (r == -ESRCH) {
    s->gone = 1;
    __atomic_store_n(&s->dead, 1, __ATOMIC_RELEASE);
    return 0;
  }
  return (int)r;
}

// Signals the threads of the slots known from earlier rounds, then adds and
// signals the threads not yet in stw_slots. Returns the number of new
// threads, or a negative errno.
static int stw_add_new_threads(int first) {
  if (first) {
    for (uint32_t i = 0; i < stw_nslots; i++) {
      struct stw_slot *s = &stw_slots[i];
      s->gone = s->dead;
      if (s->dead) {
        continue;
      }
      int r = stw_signal(s);
      if (r) {
        return r;
      }
    }
  }
  int fd = (int)dp_open("/proc/self/task", O_RDONLY | O_DIRECTORY | O_CLOEXEC,
                        0);
  if (fd < 0) {
    return fd;
  }
  int added = 0;
  for (;;) {
    long n = dp_syscall(SYS_getdents64, fd, stw_dirbuf, sizeof(stw_dirbuf));
    if (n < 0) {
      dp_close(fd);
      return (int)n;
    }
    if (n == 0) {
      break;
    }
    for (long off = 0; off < n;) {
      struct linux_dirent64 *d = (void *)(stw_dirbuf + off);
      off += d->d_reclen;
      int tid = parse_int(d->d_name);
      if (tid <= 0 || tid == control_tid) {
        continue;
      }
      uint32_t ns = stw_nslots;
      struct stw_slot *s = NULL, *free_slot = NULL;
      for (uint32_t i = 0; i < ns; i++) {
        struct stw_slot *t = &stw_slots[i];
        if (!t->dead) {
          if (t->tid == tid) {
            s = t;
            break;
          }
        } else if (!free_slot || t->tid == tid) {
          free_slot = t;
        }
      }
      if (s) {
        continue;
      }
      // A thread that exited but is not reaped yet (an exited leader, or a
      // traced thread) stays in the directory as a zombie: taking it for a
      // new thread would make every read find one, and the round would
      // never end. A thread that reused the tid is not a zombie.
      uint64_t blk;
      if (free_slot && free_slot->tid == tid &&
          task_state(tid, &blk) == TASK_EXITED) {
        continue;
      }
      if (free_slot) {
        // The slot's thread exited, so no handler of it can still write
        // to the slot.
        s = free_slot;
        __atomic_store_n(&s->tid, 0, __ATOMIC_RELEASE);
        s->acked = 0;
        s->alt_gen = 0;
        s->urg_sent = 0;
        s->pc = s->sp = 0;
        s->nested = 0;
        s->gone = 0;
        __atomic_store_n(&s->tid, tid, __ATOMIC_RELEASE);
        __atomic_store_n(&s->dead, 0, __ATOMIC_RELEASE);
      } else {
        if (ns == STW_MAX_THREADS) {
          dp_close(fd);
          return -E2BIG;
        }
        s = &stw_slots[ns];
        memset(s, 0, sizeof(*s));
        s->tid = tid;
        __atomic_store_n(&stw_nslots, ns + 1, __ATOMIC_RELEASE);
      }
      int r = stw_signal(s);
      if (r) {
        dp_close(fd);
        return r;
      }
      added++;
    }
  }
  dp_close(fd);
  return added;
}

static char task_status_buf[4096];

static enum task_state task_state(int tid, uint64_t *blk) {
  char path[64] = "/proc/self/task/";
  char digits[16];
  int nd = 0;
  do {
    digits[nd++] = (char)('0' + tid % 10);
    tid /= 10;
  } while (tid);
  size_t l = strlen(path);
  while (nd) {
    path[l++] = digits[--nd];
  }
  memcpy(path + l, "/status", 8);
  long fd = dp_open(path, O_RDONLY | O_CLOEXEC, 0);
  if (fd == -ENOENT || fd == -ESRCH) {
    return TASK_EXITED;
  }
  if (fd < 0) {
    return TASK_RUNNABLE;
  }
  long n = dp_read((int)fd, task_status_buf, sizeof(task_status_buf) - 1);
  dp_close((int)fd);
  if (n <= 0) {
    return n == -ESRCH ? TASK_EXITED : TASK_RUNNABLE;
  }
  task_status_buf[n] = 0;
  for (char *line = task_status_buf; *line;) {
    char *next = line;
    while (*next && *next != '\n') {
      next++;
    }
    if (strncmp(line, "State:", 6) == 0) {
      char *v = line + 6;
      while (*v == ' ' || *v == '\t') {
        v++;
      }
      if (*v == 'Z' || *v == 'X') {
        return TASK_EXITED;
      }
      if (*v == 'T' || *v == 't') {
        return TASK_BLOCKED;
      }
    } else if (strncmp(line, "SigBlk:", 7) == 0) {
      char *v = line + 7;
      while (*v == ' ' || *v == '\t') {
        v++;
      }
      uint64_t mask = 0;
      for (; *v && *v != '\n'; v++) {
        int d = *v >= '0' && *v <= '9'   ? *v - '0'
                : *v >= 'a' && *v <= 'f' ? *v - 'a' + 10
                                         : -1;
        if (d < 0) {
          break;
        }
        mask = mask << 4 | (uint64_t)d;
      }
      if (mask & (1ull << (stw_chain.sig - 1))) {
        *blk = mask;
        return TASK_MASKED;
      }
    }
    line = *next ? next + 1 : next;
  }
  return TASK_RUNNABLE;
}

// Sends the thread of slot s, which blocks the stop signal (blk is its
// mask), a stop request with the first of SIGSEGV and SIGBUS it does not
// block, with c's handler put back in front for it. fault_handler, which
// takes the request (s->alt_gen) and stops the thread, tells it from a
// fault by its si_code. Go never blocks either signal (they are
// _SigUnblock), not even in the thread os/signal keeps with the other
// signals blocked, which blocks SIGURG when async preemption is off
// (GODEBUG=asyncpreemptoff=1); and the Go runtime ignores either signal
// sent by kill on its own threads, should it ever reach it there. Returns
// 0, -ESRCH if the thread exited, or -EBUSY if no signal can reach it.
static int stw_send_alt(struct stw_slot *s, uint64_t blk, uint64_t gen) {
  for (int i = 0; i < 2; i++) {
    struct chain *c = &fault_chains[i];
    if (blk & (1ull << (c->sig - 1))) {
      continue;
    }
    // A C library may have installed its handler in front of ours since
    // housekeeping last put ours back, and housekeeping does not run while
    // this thread stops the world: put ours back now, or every retry of the
    // round finds the thread unreachable.
    struct dp_sigaction cur;
    if (chain_install(c) != 0 || dp_rt_sigaction(c->sig, NULL, &cur) != 0 ||
        !(cur.flags & SA_SIGINFO) || cur.handler != c->handler) {
      continue;
    }
    __atomic_store_n(&s->alt_gen, gen, __ATOMIC_RELEASE);
    long r = dp_syscall(SYS_tgkill, self_pid, s->tid, c->sig);
    if (r == 0) {
      __atomic_fetch_add(&shm->stat_stw_alt, 1, __ATOMIC_RELAXED);
      return 0;
    }
    __atomic_store_n(&s->alt_gen, 0, __ATOMIC_RELEASE);
    return r == -ESRCH ? -ESRCH : -EBUSY;
  }
  return -EBUSY;
}

// Waits for every live slot to acknowledge gen. Returns 0, -ETIMEDOUT if a
// live thread did not respond in time, or -EBUSY if one cannot respond now.
static int stw_wait_acks(uint64_t gen) {
  uint64_t now = now_ns();
  uint64_t deadline = now + STW_ACK_TIMEOUT_NS;
  uint64_t check = now + STW_STATE_CHECK_NS;
  for (uint32_t i = 0; i < stw_nslots; i++) {
    struct stw_slot *s = &stw_slots[i];
    while (!s->gone && __atomic_load_n(&s->acked, __ATOMIC_ACQUIRE) != gen) {
      now = now_ns();
      if (now > check || now > deadline) {
        check = now + STW_STATE_CHECK_NS;
        uint64_t blk = 0;
        switch (task_state(s->tid, &blk)) {
        case TASK_EXITED:
          s->gone = 1;
          __atomic_store_n(&s->dead, 1, __ATOMIC_RELEASE);
          continue;
        case TASK_MASKED: {
          if (__atomic_load_n(&s->alt_gen, __ATOMIC_ACQUIRE) == gen) {
            // Sent this round: the thread has yet to run the handler.
            if (now > deadline) {
              return -ETIMEDOUT;
            }
            break;
          }
          int r = stw_send_alt(s, blk, gen);
          if (r == -ESRCH) {
            s->gone = 1;
            __atomic_store_n(&s->dead, 1, __ATOMIC_RELEASE);
            continue;
          }
          if (r == 0) {
            break;
          }
          __atomic_fetch_add(&shm->stat_stw_busy, 1, __ATOMIC_RELAXED);
          return -EBUSY;
        }
        case TASK_BLOCKED:
          __atomic_fetch_add(&shm->stat_stw_busy, 1, __ATOMIC_RELAXED);
          return -EBUSY;
        case TASK_RUNNABLE:
          if (now > deadline) {
            return -ETIMEDOUT;
          }
          break;
        }
      }
      dp_syscall(SYS_sched_yield, 0);
    }
  }
  return 0;
}

static uint64_t stw_scan_buf[512];

static int fault_chains_installed(void);

// Copies n bytes on the control thread, which reads addresses that may not
// be mapped (the end of a stack, text the agent named). It reads them with
// process_vm_readv from this process, which fails on an unmapped page
// instead of faulting. A guarded copy (dynpoc_copy_user) faults there, and
// depends on the runtime's fault handler taking the fault; a handler that a
// C library installed in front of ours since housekeeping last put ours back
// runs first instead, on a thread without the state that libc or Go set up
// for their threads, and crashes. Where process_vm_readv is refused (a
// seccomp filter), it falls back to a guarded copy, putting our handlers
// back in front first. Returns 0, or -EFAULT if a byte cannot be read.
static int ctl_copy(void *dst, const void *src, uint64_t n) {
  static int no_vm_readv;
  if (!__atomic_load_n(&no_vm_readv, __ATOMIC_RELAXED)) {
    struct iovec local = {.iov_base = dst, .iov_len = n};
    struct iovec remote = {.iov_base = (void *)src, .iov_len = n};
    // The calling thread's tid, not the pid, which names the thread group
    // leader: once the leader has exited, its pid has no memory to read.
    long got = dp_syscall(SYS_process_vm_readv, dp_gettid(), &local,
                          1 /* liovcnt */, &remote, 1 /* riovcnt */,
                          0 /* flags */);
    if (got == (long)n) {
      return 0;
    }
    if (got >= 0 || (got != -ENOSYS && got != -EPERM && got != -EACCES)) {
      return -EFAULT;
    }
    __atomic_store_n(&no_vm_readv, 1, __ATOMIC_RELAXED);
  }
  if (fault_chains_installed() != 0 || dynpoc_copy_user(dst, src, n) != 0) {
    return -EFAULT;
  }
  return 0;
}

// The bounds of this library's image, from the linker.
extern const char __ehdr_start[] HIDDEN;
extern const char _end[] HIDDEN;

// Reports whether pc is in this library or a trampoline: the thread is
// running a probe, and returns to the program through a stub, never through
// the patch region. Its stacks hold the probe's own copies of program PCs
// (the injection PC it passes the program, for one), which are not frames.
static int in_runtime_code(uint64_t pc) {
  if (pc >= (uint64_t)__ehdr_start && pc < (uint64_t)_end) {
    return 1;
  }
  for (int i = 0; i < ntramps; i++) {
    if (pc >= tramps[i].rx && pc < tramps[i].rx + tramps[i].size) {
      return 1;
    }
  }
  return 0;
}

// Reports whether the word at addr, a PC, is the saved PC of a kernel
// signal frame: the next words are those that follow the PC in struct
// sigcontext, with user-mode values (amd64: RFLAGS with its fixed bit 1 and
// IF set, then CS = __USER_CS in the low 16 bits; arm64: PSTATE with EL0t
// and AArch64 state).
static int sigframe_pc_at(uint64_t addr) {
  uint64_t w[2];
  if (ctl_copy(w, (const void *)(addr + 8), sizeof(w)) != 0) {
    return 0;
  }
#if defined(__x86_64__)
  return (w[0] & 0x202) == 0x202 && (w[1] & 0xffff) == 0x33;
#else
  return (w[0] & 0x1f) == 0 && w[0] >> 32 == 0;
#endif
}

// The low bits that are zero in any PC a signal frame saves: arm64
// instructions are 4-byte aligned. Stacks keep unaligned words that pass
// sigframe_pc_at's arm64 check: Go's tracebacks record an interrupted
// frame's PC + 1, followed by a word that is often zero. A 4-byte patch
// region has no aligned PC strictly inside it, so only such words can match
// it, and one on the stack of a thread that sleeps for seconds would refuse
// every retry of a patch until the patch fails.
#if defined(__aarch64__)
#define SAVED_PC_ALIGN_MASK 3ull
#else
#define SAVED_PC_ALIGN_MASK 0ull
#endif

// Reports whether [a, end) holds a signal frame whose saved PC is strictly
// inside (lo, hi).
static int scan_frames(uint64_t a, uint64_t end, uint64_t lo, uint64_t hi) {
  while (a < end) {
    uint64_t chunk = sizeof(stw_scan_buf);
    uint64_t to_page = page_size - (a & (page_size - 1));
    if (chunk > to_page) {
      chunk = to_page;
    }
    if (chunk > end - a) {
      chunk = end - a;
    }
    if (ctl_copy(stw_scan_buf, (const void *)a, chunk) != 0) {
      return 0; // The end of the stack's mapping.
    }
    for (uint64_t i = 0; i < chunk / 8; i++) {
      if (stw_scan_buf[i] > lo && stw_scan_buf[i] < hi &&
          (stw_scan_buf[i] & SAVED_PC_ALIGN_MASK) == 0 &&
          sigframe_pc_at(a + 8 * i)) {
        return 1;
      }
    }
    a += chunk;
  }
  return 0;
}

// Returns the top of the Go stack that holds sp: that of g, the goroutine
// the stopped thread's g register pointed to, or of its M's g0 or gsignal
// (both of which run with g pointing to them, but a C handler may have
// changed the register). Returns 0 if sp is in none of them, or the agent
// has not configured the offsets yet. Go places goroutine and signal
// stacks next to one another: above a stack's top lie other threads'
// frames, stale signal frames included.
static uint64_t stw_stack_top(uint64_t g, uint64_t sp) {
  if (!g || !dynpoc_off_g_stack_hi || !dynpoc_off_g_m) {
    return 0;
  }
  uint64_t cand[3] = {g, 0, 0};
  uint64_t m = 0;
  if (ctl_copy(&m, (const void *)(g + dynpoc_off_g_m), 8) == 0 &&
      m) {
    if (ctl_copy(&cand[1], (const void *)(m + dynpoc_off_m_g0),
                         8) != 0) {
      cand[1] = 0;
    }
    if (!dynpoc_off_m_gsignal ||
        ctl_copy(&cand[2], (const void *)(m + dynpoc_off_m_gsignal),
                         8) != 0) {
      cand[2] = 0;
    }
  }
  for (int i = 0; i < 3; i++) {
    uint64_t lo, hi;
    if (!cand[i] ||
        ctl_copy(&lo, (const void *)(cand[i] + dynpoc_off_g_stack_lo),
                         8) != 0 ||
        ctl_copy(&hi, (const void *)(cand[i] + dynpoc_off_g_stack_hi),
                         8) != 0) {
      continue;
    }
    if (lo <= sp && sp < hi && hi - lo <= (1ull << 30)) {
      return hi;
    }
  }
  return 0;
}

// Reports whether the stack above a stopped thread's SP holds a
// signal frame whose saved PC is strictly inside (lo, hi): a handler that
// runs on the thread's own stack (no SA_ONSTACK) or on an alternate stack
// that SS_AUTODISARM hides interrupted the region, and sigreturn would
// resume inside the new bytes. A bare word in range is not enough: stacks
// keep stale program PCs (Go's profiler and tracebacks record an
// interrupted frame's PC + 1, which is inside a region when the frame was
// at its first instruction), and one that lingers would block every retry.
// The scan ends at the top of the Go stack that holds SP, or covers
// STW_SCAN_BYTES if SP is on no Go stack (see stw_stack_top).
static int stw_saved_pc_inside(const struct stw_slot *s, uint64_t lo,
                               uint64_t hi) {
  uint64_t a = s->sp & ~(uint64_t)7;
  uint64_t end = a + STW_SCAN_BYTES;
  uint64_t top = stw_stack_top(s->g, s->sp);
  if (!top || top >= end) {
    return scan_frames(a, end, lo, hi);
  }
  if (scan_frames(a, top, lo, hi)) {
    return 1;
  }
#ifdef DYNPOC_TEST
  // The frames beyond the stack's top that an unbounded scan would have
  // taken for this thread's.
  if (scan_frames(top, end, lo, hi)) {
    __atomic_fetch_add(&shm->stat_scan_stale, 1, __ATOMIC_RELAXED);
  }
#endif
  return 0;
}

static int proc_mem_fd = -1;

// Writes program text once, through /proc/thread-self/mem (opened by
// dynpoc_start; see dp_init for why not /proc/self): the kernel writes
// through the read-only private mapping (breaking copy-on-write), so the
// text never becomes writable. Returns 0 if every byte was written; the
// caller checks the live bytes either way.
static int write_text_once(uint64_t addr, const uint8_t *data, uint32_t len) {
  uint32_t done = 0;
  while (done < len) {
    long n = dp_syscall(SYS_pwrite64, proc_mem_fd, data + done, len - done,
                        addr + done);
    if (n <= 0) {
      return n < 0 ? (int)n : -EIO;
    }
    done += (uint32_t)n;
  }
  dp_clear_cache((void *)addr, (void *)(addr + len));
  return 0;
}

int dynpoc_write_ro(void *addr, const void *data, uint32_t len) {
  if (proc_mem_fd < 0) {
    return -EBADF;
  }
  return write_text_once((uint64_t)addr, data, len);
}

// Writes program text, with every other thread stopped. It returns 0 if the
// live text is data, and otherwise a negative errno with the original bytes
// back in place: a write that failed part way never leaves a torn
// instruction behind, unless restoring the bytes fails too (counted in
// stat_text_torn).
// Reports whether the len bytes at addr equal want. The address comes
// from the agent, so it is read with a guarded copy; an unreadable one
// compares unequal.
static int text_equals(uint64_t addr, const uint8_t *want, uint32_t len) {
  uint8_t live[DYNPOC_SITE_MAX_LEN];
  return len <= sizeof(live) &&
         ctl_copy(live, (const void *)addr, len) == 0 &&
         memcmp(live, want, len) == 0;
}

static int write_text(uint64_t addr, const uint8_t *data, uint32_t len) {
  uint8_t before[DYNPOC_SITE_MAX_LEN];
  if (len > sizeof(before) ||
      ctl_copy(before, (const void *)addr, len) != 0) {
    return -EFAULT;
  }
  int r = write_text_once(addr, data, len);
  if (text_equals(addr, data, len)) {
    return 0;
  }
  for (int i = 0; i < 3 && !text_equals(addr, before, len); i++) {
    write_text_once(addr, before, len);
  }
  if (!text_equals(addr, before, len)) {
    __atomic_fetch_add(&shm->stat_text_torn, 1, __ATOMIC_RELAXED);
    dp_log("dynpoc: could not restore the text at %#llx after a failed "
           "write\n",
           (unsigned long long)addr);
  }
  return r ? r : -EIO;
}

// Installs (or re-chains) the fault handlers, which guarded copies and
// patched code depend on.
static int fault_chains_installed(void) {
  for (int i = 0; i < NFAULT_CHAINS; i++) {
    int r = chain_install(&fault_chains[i]);
    if (r) {
      return r;
    }
  }
  return 0;
}

// Go's stop of the world, as an alternative to signals. goload starts a
// goroutine that serves this struct (unless DYNPOC_GOSTW=0): it waits for a
// request, stops Go's world with runtime.stopTheWorld, reports it, waits
// for the control thread to finish, and starts the world again. The control
// thread then writes with every goroutine at a safe point and every P
// stopped, and no thread can run Go code that needs a P, which is any
// patched code: a thread in a system call, in C or calling into Go through
// cgo waits for a P before it runs Go code. Threads that block every signal
// do not matter. Code that runs without a P (signal handlers, sysmon) is not
// stopped; probes are only for code that runs on a goroutine.
enum {
  GOSTW_IDLE = 0,
  GOSTW_REQ = 1,      // The control thread asks for a stop.
  GOSTW_STOPPING = 2, // The goroutine took the request.
  GOSTW_STOPPED = 3,  // Go's world is stopped.
  GOSTW_DONE = 4,     // The control thread is done: start the world.
};

// The goroutine's side reads the layout from goload's mirror of this
// struct.
struct dynpoc_gostw {
  uint32_t state;
  // Set by the goroutine once it serves requests.
  uint32_t ready;
  uint64_t stops;       // Stops served.
  uint64_t timeouts;    // Requests withdrawn before the goroutine took them.
  uint64_t max_wait_ns; // Longest wait for the world to stop.
  uint64_t max_ns;      // Longest stop, from the request to the restart.
  uint64_t max_take_ns; // Longest wait for the goroutine to take a request.
  uint64_t total_take_ns, total_wait_ns, total_ns;
  uint64_t over_10ms; // Stops longer than 10ms.
};
__attribute__((visibility("default"))) struct dynpoc_gostw dynpoc_gostw;

// How long a request waits for the goroutine to take it.
#define GOSTW_TAKE_NS (2ull * 1000 * 1000 * 1000)

#define MEMBARRIER_CMD_PRIVATE_EXPEDITED_SYNC_CORE 32
#define MEMBARRIER_CMD_REGISTER_PRIVATE_EXPEDITED_SYNC_CORE 64

// Reports whether stops go through the goroutine: once it is ready, and if
// the kernel can make every thread execute a core-serializing instruction
// after a write (membarrier's SYNC_CORE), which the stopped threads, parked
// by Go, do not otherwise do.
static int gostw_active(void) {
  static int checked, ok;
  if (!__atomic_load_n(&dynpoc_gostw.ready, __ATOMIC_ACQUIRE)) {
    return 0;
  }
  if (!checked) {
    checked = 1;
    long r = dp_syscall(SYS_membarrier,
                        MEMBARRIER_CMD_REGISTER_PRIVATE_EXPEDITED_SYNC_CORE, 0,
                        0, 0, 0, 0);
    ok = r == 0;
    dp_log("dynpoc: Go's stop of the world %s (membarrier %ld)\n",
           ok ? "in use" : "not usable", r);
  }
  return ok;
}

static void gostw_set(uint32_t s) {
  __atomic_store_n(&dynpoc_gostw.state, s, __ATOMIC_RELEASE);
  dp_syscall(SYS_futex, &dynpoc_gostw.state, FUTEX_WAKE_PRIVATE, INT32_MAX,
             NULL, NULL, 0);
}

// Waits up to 1ms for the state to leave s.
static void gostw_wait(uint32_t s) {
  struct timespec ts = {0, 1000 * 1000};
  dp_syscall(SYS_futex, &dynpoc_gostw.state, FUTEX_WAIT_PRIVATE, s, &ts, NULL,
             0);
}

// Signals the threads whose probe run is over budget, at most once a
// millisecond, if the stop handler (the watchdog's) is installed.
static void run_watchdog(void) {
  static uint64_t last;
  uint64_t now = now_ns();
  if (!stw_chain.installed || now - last < 1000 * 1000) {
    return;
  }
  last = now;
  // Housekeeping reinstalls the handler too, but not while a stop of the
  // world waits here for a run to end: a handler someone installed since
  // would take the signal, and the run, and so the stop, would not end.
  chain_install(&stw_chain);
  uint64_t budget = shm->run_budget_ns ? shm->run_budget_ns
                                       : DEFAULT_RUN_BUDGET_NS;
  int n = dn_watchdog(now, budget, stw_chain.sig);
  if (n) {
    __atomic_fetch_add(&shm->stat_watchdog_signals, (uint64_t)n,
                       __ATOMIC_RELAXED);
  }
}

// stw_attempt through the goroutine. There are no stopped threads to check:
// Go stops goroutines only at safe points, and the agent patches only
// regions with no safe point inside. Its waits run the watchdog: Go's stop
// waits for every thread to reach a safe point, which a thread stuck in a
// probe run reaches only once the watchdog aborts the run.
static int gostw_attempt(int (*act)(void *), void *arg, int *act_result) {
  uint64_t t0 = now_ns();
  __atomic_fetch_add(&shm->stat_stw_rounds, 1, __ATOMIC_RELAXED);
  gostw_set(GOSTW_REQ);
  int warned = 0;
  uint64_t take = 0;
  for (;;) {
    uint32_t s = __atomic_load_n(&dynpoc_gostw.state, __ATOMIC_ACQUIRE);
    uint64_t dt = now_ns() - t0;
    if (s != GOSTW_REQ && take == 0) {
      take = dt;
    }
    if (s == GOSTW_STOPPED) {
      break;
    }
    if (s == GOSTW_REQ && dt > GOSTW_TAKE_NS) {
      uint32_t want = GOSTW_REQ;
      if (__atomic_compare_exchange_n(&dynpoc_gostw.state, &want, GOSTW_IDLE,
                                      0, __ATOMIC_ACQ_REL,
                                      __ATOMIC_ACQUIRE)) {
        __atomic_fetch_add(&dynpoc_gostw.timeouts, 1, __ATOMIC_RELAXED);
        __atomic_fetch_add(&shm->stat_retry_timeout, 1, __ATOMIC_RELAXED);
        return -ETIME;
      }
      continue;
    }
    // Once the goroutine took the request, a stop cannot be withdrawn.
    if (!warned && dt > 5 * GOSTW_TAKE_NS) {
      warned = 1;
      dp_log("dynpoc: Go's world has not stopped after %llums (state %u)\n",
             (unsigned long long)(dt / 1000000), s);
    }
    gostw_wait(s);
    run_watchdog();
  }
  uint64_t wait = now_ns() - t0;
  *act_result = act(arg);
  dp_syscall(SYS_membarrier, MEMBARRIER_CMD_PRIVATE_EXPEDITED_SYNC_CORE, 0, 0,
             0, 0, 0);
  gostw_set(GOSTW_DONE);
  for (uint32_t s;
       (s = __atomic_load_n(&dynpoc_gostw.state, __ATOMIC_ACQUIRE)) !=
       GOSTW_IDLE;) {
    gostw_wait(s);
    run_watchdog();
  }
  uint64_t dt = now_ns() - t0;
  __atomic_fetch_add(&dynpoc_gostw.stops, 1, __ATOMIC_RELAXED);
  dynpoc_gostw.total_take_ns += take;
  dynpoc_gostw.total_wait_ns += wait;
  dynpoc_gostw.total_ns += dt;
  if (dt > 10 * 1000 * 1000) {
    dynpoc_gostw.over_10ms++;
  }
  if (take > dynpoc_gostw.max_take_ns) {
    dynpoc_gostw.max_take_ns = take;
  }
  if (wait > dynpoc_gostw.max_wait_ns) {
    dynpoc_gostw.max_wait_ns = wait;
  }
  if (dt > dynpoc_gostw.max_ns) {
    dynpoc_gostw.max_ns = dt;
  }
  shm->stat_stw_last_ns = dt;
  if (dt > shm->stat_stw_max_ns) {
    shm->stat_stw_max_ns = dt;
  }
  return 1;
}

// One stop-the-world attempt: stops every other thread and, if check
// accepts every stopped thread, calls act while they are stopped. Returns 1
// once act ran (with its result in *act_result), 0 if check refused a
// thread, -ETIMEDOUT or -EBUSY if a thread did not stop (see stw_wait_acks),
// -ETIME if Go's goroutine did not take the request (see gostw_attempt), or
// another error.
static int stw_attempt(int (*check)(const struct stw_slot *, void *),
                       int (*act)(void *), void *arg, int *act_result) {
  // The checks read the stopped threads' stacks with guarded copies, which
  // need the fault handlers.
  int r = fault_chains_installed();
  if (r) {
    return r;
  }
  // The stop handler is also the run watchdog's, which goes on with Go's
  // stops.
  r = chain_install(&stw_chain);
  if (r) {
    return r;
  }
  if (gostw_active()) {
    return gostw_attempt(act, arg, act_result);
  }
  uint64_t t0 = now_ns();
  uint64_t gen = __atomic_add_fetch(&stw_gen, 1, __ATOMIC_ACQ_REL);
  __atomic_fetch_add(&shm->stat_stw_rounds, 1, __ATOMIC_RELAXED);
  int err = 0;
  // Threads created by threads that were still running when the task
  // directory was read show up in a later read. Stopped threads cannot
  // create threads, so the set is complete once a read finds none.
  for (int first = 1;; first = 0) {
    int added = stw_add_new_threads(first);
    if (added < 0) {
      err = added;
      break;
    }
    int w = stw_wait_acks(gen);
    if (w < 0) {
      err = w;
      break;
    }
    if (added == 0) {
      break;
    }
  }
  int ok = err == 0;
  uint32_t live = 0;
  if (ok) {
    for (uint32_t i = 0; i < stw_nslots; i++) {
      struct stw_slot *s = &stw_slots[i];
      if (s->gone) {
        continue;
      }
      live++;
      if (!check(s, arg)) {
        ok = 0;
        break;
      }
    }
  } else if (err == -ETIMEDOUT) {
    __atomic_fetch_add(&shm->stat_retry_timeout, 1, __ATOMIC_RELAXED);
  }
  if (ok) {
    *act_result = act(arg);
  }
  __atomic_store_n(&stw_release, gen, __ATOMIC_RELEASE);
  __atomic_store_n(&stw_release_word, (uint32_t)gen, __ATOMIC_RELEASE);
  dp_syscall(SYS_futex, &stw_release_word, FUTEX_WAKE_PRIVATE, INT32_MAX,
             NULL, NULL, 0);
  uint64_t dt = now_ns() - t0;
  shm->stat_stw_last_ns = dt;
  if (dt > shm->stat_stw_max_ns) {
    shm->stat_stw_max_ns = dt;
  }
  if (live > shm->stat_stw_threads_max) {
    shm->stat_stw_threads_max = live;
  }
  return err ? err : ok;
}

// Runs stw_attempt until it succeeds, a thread fails to stop for a reason
// other than a timeout or a blocked stop signal, or deadline_ns passes.
// Returns act's result, or -EBUSY, -EAGAIN or -ETIME if no attempt
// succeeded.
//
// A Go stop request that the goroutine did not take within GOSTW_TAKE_NS
// ends the retries at once with -ETIME: the process is too short of CPU
// for its goroutines to run, and more requests would only add to the load.
// The command fails, and the agent can try it again.
static int stw_retry(int (*check)(const struct stw_slot *, void *),
                     int (*act)(void *), void *arg, uint64_t deadline_ns) {
  uint64_t start = now_ns();
  int last = -EAGAIN;
  for (int attempt = 0; attempt < 1000; attempt++) {
    int result = 0;
    int r = stw_attempt(check, act, arg, &result);
    if (r == 1) {
      return result;
    }
    if (r < 0 && r != -ETIMEDOUT && r != -EBUSY) {
      return r;
    }
    last = r == -EBUSY ? -EBUSY : -EAGAIN;
    __atomic_fetch_add(&shm->stat_stw_retries, 1, __ATOMIC_RELAXED);
    if (now_ns() - start > deadline_ns) {
      break;
    }
    // A thread that blocks the signal is most likely in a signal handler:
    // give it time to return.
    dp_sleep_ns(r == -EBUSY ? 1000 * 1000 : 200 * 1000);
  }
  return last;
}

struct patch_args {
  uint64_t addr, lo, hi;
  const uint8_t *data, *expect;
  uint32_t len;
};

// Accepts a stopped thread that may resume in the patched region.
static int patch_check(const struct stw_slot *s, void *arg) {
  const struct patch_args *a = arg;
  if (s->nested) {
    __atomic_fetch_add(&shm->stat_retry_nested, 1, __ATOMIC_RELAXED);
    return 0;
  }
  if (s->pc > a->lo && s->pc < a->hi) {
    __atomic_fetch_add(&shm->stat_retry_pc_inside, 1, __ATOMIC_RELAXED);
    return 0;
  }
  if (a->hi - a->lo > 1 && !in_runtime_code(s->pc) &&
      stw_saved_pc_inside(s, a->lo, a->hi)) {
    __atomic_fetch_add(&shm->stat_retry_stack, 1, __ATOMIC_RELAXED);
    return 0;
  }
  return 1;
}

static int patch_act(void *arg) {
  const struct patch_args *a = arg;
  if (a->expect && !text_equals(a->addr, a->expect, a->len)) {
    __atomic_fetch_add(&shm->stat_text_stale, 1, __ATOMIC_RELAXED);
    return -ESTALE;
  }
  return write_text(a->addr, a->data, a->len);
}

// Writes len bytes of data at addr with every other thread stopped where
// none of them is inside (lo, hi). If expect is not null, the live bytes
// must equal it (checked while the threads are stopped), or the patch fails
// with -ESTALE.
static int stw_patch(uint64_t addr, const uint8_t *data, uint32_t len,
                     uint64_t lo, uint64_t hi, const uint8_t *expect) {
  int fr = fault_chains_installed();
  if (fr) {
    return fr;
  }
  if (stw_disabled) {
    return write_text(addr, data, len);
  }
  struct patch_args a = {addr, lo, hi, data, expect, len};
  return stw_retry(patch_check, patch_act, &a, STW_PATCH_DEADLINE_NS);
}

// A thread that cannot return into a quarantined stub: it is not nested in
// a signal handler, not in the runtime's code or a trampoline (a probe
// handler returns into the stub that called it), and no signal frame above
// its SP saved a PC in either.
static int reclaim_check(const struct stw_slot *s, void *arg) {
  (void)arg;
  int ok = !s->nested && !in_runtime_code(s->pc) &&
           !stw_saved_pc_inside(s, (uint64_t)__ehdr_start - 1,
                                (uint64_t)_end);
  for (int i = 0; ok && i < ntramps; i++) {
    ok = !stw_saved_pc_inside(s, tramps[i].rx - 1,
                              tramps[i].rx + tramps[i].size);
  }
  if (!ok) {
    __atomic_fetch_add(&shm->stat_reclaim_deferred, 1, __ATOMIC_RELAXED);
  }
  return ok;
}

static int in_block(uint64_t a, const struct tblock *b) {
  return a >= b->addr && a - b->addr < b->size;
}

// Fills [addr, addr + len) of a trampoline page with trapping instructions,
// so that a branch to a freed stub faults instead of running another
// probe's code.
static void tramp_fill_traps(uint64_t addr, uint64_t len) {
  for (int i = 0; i < ntramps; i++) {
    if (range_in(addr, len, tramps[i].rx, tramps[i].size)) {
      uint8_t *w = (uint8_t *)(tramps[i].rw + (addr - tramps[i].rx));
#if defined(__x86_64__)
      memset(w, 0xcc, len);
#else
      for (uint64_t o = 0; o + 4 <= len; o += 4) {
        uint32_t brk = 0xd4200000; // brk #0
        memcpy(w + o, &brk, 4);
      }
#endif
      dp_clear_cache((void *)addr, (void *)(addr + len));
      return;
    }
  }
}

// Frees the quarantined stubs, with every other thread stopped. The fault
// handlers' entries that point into them go: the probes' and the retired
// ones.
static int reclaim_act(void *arg) {
  (void)arg;
  for (uint32_t i = 0; i < ntblocks; i++) {
    struct tblock *b = &tblocks[i];
    if (b->state != TB_QUARANTINED) {
      continue;
    }
    for (int j = 0; j < DYNPOC_MAX_PROBES + DYNPOC_MAX_RETIRED; j++) {
      uint64_t *reloc, *trap, stub;
      if (j < DYNPOC_MAX_PROBES) {
        struct dynpoc_probe *p = &shm->probes[j];
        reloc = &p->reloc_pc;
        trap = &p->trap_pc;
        stub = p->trap_stub;
      } else {
        struct dynpoc_remap *m = &shm->retired[j - DYNPOC_MAX_PROBES];
        reloc = &m->reloc_pc;
        trap = &m->trap_pc;
        stub = m->trap_stub;
      }
      if (in_block(__atomic_load_n(reloc, __ATOMIC_ACQUIRE), b)) {
        __atomic_store_n(reloc, 0, __ATOMIC_RELEASE);
      }
      if (in_block(stub, b)) {
        __atomic_store_n(trap, 0, __ATOMIC_RELEASE);
      }
    }
    tramp_fill_traps(b->addr, b->size);
    b->state = TB_FREE;
    __atomic_fetch_add(&shm->stat_tramp_freed, 1, __ATOMIC_RELAXED);
  }
  nquarantined = 0;
  return 0;
}

// How long tramp_reclaim keeps trying to find every thread outside the
// trampolines.
#define RECLAIM_DEADLINE_NS (200ull * 1000 * 1000)

static int tramp_reclaim(void) {
  if (nquarantined == 0) {
    return 0;
  }
  if (stw_disabled) {
    return -EAGAIN;
  }
  int r = stw_retry(reclaim_check, reclaim_act, NULL, RECLAIM_DEADLINE_NS);
  if (r == 0) {
    __atomic_fetch_add(&shm->stat_reclaims, 1, __ATOMIC_RELAXED);
  }
  return r;
}

// Returns the trampoline address that the patch bytes data, for addr,
// branch to: the jmp's or B's target, or, for an int3, the stub the fault
// handler sends its hits to (see fault_handler). Returns 0 if they do not
// branch.
static uint64_t patch_branch_target(uint64_t addr, const uint8_t *data,
                                    uint32_t len) {
#if defined(__x86_64__)
  if (len >= 5 && data[0] == 0xe9) {
    int32_t rel;
    memcpy(&rel, data + 1, 4);
    return addr + 5 + (uint64_t)(int64_t)rel;
  }
  if (len == 1 && data[0] == 0xcc) {
    // The entry the fault handler would use, a probe's or, for a site whose
    // probe slot was reused since, a retired one.
    for (int i = 0; i < DYNPOC_MAX_PROBES + DYNPOC_MAX_RETIRED; i++) {
      uint64_t *tp, *sp;
      if (i < DYNPOC_MAX_PROBES) {
        tp = &shm->probes[i].trap_pc;
        sp = &shm->probes[i].trap_stub;
      } else {
        tp = &shm->retired[i - DYNPOC_MAX_PROBES].trap_pc;
        sp = &shm->retired[i - DYNPOC_MAX_PROBES].trap_stub;
      }
      if (__atomic_load_n(tp, __ATOMIC_ACQUIRE) != addr) {
        continue;
      }
      uint64_t stub = __atomic_load_n(sp, __ATOMIC_ACQUIRE);
      if (__atomic_load_n(tp, __ATOMIC_ACQUIRE) == addr) {
        return stub;
      }
    }
    return 1; // No stub: not a trampoline address.
  }
#else
  uint32_t w;
  if (len == 4 && (memcpy(&w, data, 4), (w & 0xfc000000u) == 0x14000000u)) {
    int64_t imm = (int64_t)((uint64_t)(w & 0x03ffffffu) << 38) >> 36;
    return addr + (uint64_t)imm;
  }
#endif
  return 0;
}

// DYNPOC_OP_FREE: quarantines the stub at addr, which alloc_near returned,
// unless a patched site still branches to it.
static int tramp_free(uint64_t addr);

// The runtime's record of the sites it patched. shm->sites is a copy for
// the agent to read: the agent can write the shared memory, so the
// runtime never trusts it for what it restores.
static struct dynpoc_site sites[DYNPOC_MAX_SITES];
static uint32_t nsites;

static void publish_site(uint32_t i) {
  struct dynpoc_site *p = &shm->sites[i];
  p->addr = sites[i].addr;
  p->lo = sites[i].lo;
  p->hi = sites[i].hi;
  p->len = sites[i].len;
  memcpy(p->orig, sites[i].orig, sizeof(p->orig));
  __atomic_store_n(&p->active, sites[i].active, __ATOMIC_RELEASE);
  if (i >= shm->nsites) {
    __atomic_store_n(&shm->nsites, i + 1, __ATOMIC_RELEASE);
  }
}

// Reports whether [lo, hi) lies inside one executable mapping that is not
// one of the runtime's trampoline pages.
static int in_program_text(uint64_t lo, uint64_t hi) {
  for (int i = 0; i < ntramps; i++) {
    if (lo < tramps[i].rx + tramps[i].size && tramps[i].rx < hi) {
      return 0;
    }
  }
  static struct dp_maps maps;
  if (dp_maps_open(&maps) < 0) {
    return 0;
  }
  int ok = 0;
  uint64_t start, end;
  int prot;
  while (dp_maps_next(&maps, &start, &end, &prot)) {
    if (lo >= start && hi <= end) {
      ok = (prot & PROT_EXEC) != 0;
      break;
    }
  }
  dp_maps_close(&maps);
  return ok;
}

static int tramp_free(uint64_t addr) {
  struct tblock *b = tblock_find(addr, 1);
  if (!b || b->addr != addr || b->state != TB_USED) {
    return -ENOENT;
  }
  int fr = fault_chains_installed();
  if (fr) {
    return fr;
  }
  for (uint32_t i = 0; i < nsites; i++) {
    struct dynpoc_site *s = &sites[i];
    uint8_t live[DYNPOC_SITE_MAX_LEN];
    if (!s->active) {
      continue;
    }
    if (ctl_copy(live, (const void *)s->addr, s->len) != 0 ||
        in_block(patch_branch_target(s->addr, live, s->len), b)) {
      return -EBUSY;
    }
  }
  b->state = TB_QUARANTINED;
  nquarantined++;
  return 0;
}

// Set when the agent's lease expired, until the agent starts a new lease
// or resets: the probes it then installs would have no lease to remove
// them if it died, so patch_prepare refuses them.
static int lease_lost;
// See reset_all.
static int reset_pending;

// One site of a patch set: the agent's request, then what patch_prepare
// found.
struct patch_one {
  uint64_t addr, lo, hi;
  uint32_t len;
  const uint8_t *data, *expect;
  struct dynpoc_site *s; // The site's entry, once prepared.
  int install;           // data differs from the original bytes.
  int skip;              // The live bytes are data already.
  int written;           // patch_set_act wrote data and did not undo it.
  uint8_t before[DYNPOC_SITE_MAX_LEN]; // The live bytes.
};

// Checks one site of a patch set and finds or takes its entry in sites,
// marking it in taken so that no other site of the set takes it. It writes
// nothing and publishes nothing: the set fails as a whole if one of its
// sites does.
static int patch_prepare(struct patch_one *p, uint8_t *taken) {
  if (p->len == 0 || p->len > DYNPOC_SITE_MAX_LEN || p->lo > p->addr ||
      p->addr > p->hi || p->hi - p->addr < p->len ||
      p->hi - p->lo > (1u << 20)) {
    return -EINVAL;
  }
  if (!in_program_text(p->lo, p->hi)) {
    return -EFAULT;
  }
  p->s = NULL;
  for (uint32_t i = 0; i < nsites; i++) {
    struct dynpoc_site *t = &sites[i];
    if (t->addr == p->addr && t->active) {
      p->s = t;
    } else if (t->active && p->addr < t->addr + t->len &&
               t->addr < p->addr + p->len) {
      return -EBUSY; // Overlaps another live patch.
    }
  }
  // The address comes from the agent: read it with a guarded copy, so that
  // a bad one fails the command instead of faulting. Only this thread
  // writes program text, so what it reads stays live. The bytes may already
  // be the new ones: say, a site the lease expiry restored before the agent
  // restores it.
  if (fault_chains_installed() != 0 ||
      ctl_copy(p->before, (const void *)p->addr, p->len) != 0) {
    return -EFAULT;
  }
  p->skip = memcmp(p->before, p->data, p->len) == 0;
  p->install = 0;
  p->written = 0;
  if (p->skip) {
    if (p->s) {
      taken[p->s - sites] = 1;
    }
    return 0;
  }
  if (p->s && p->len != p->s->len) {
    return -EINVAL;
  }
  if (!p->s) {
    // Take the entry of a restored site, or a new one.
    for (uint32_t i = 0; i < nsites && !p->s; i++) {
      if (!sites[i].active && !taken[i]) {
        p->s = &sites[i];
      }
    }
    if (!p->s) {
      if (nsites == DYNPOC_MAX_SITES) {
        return -ENOSPC;
      }
      p->s = &sites[nsites++];
    }
    p->s->active = 0;
    p->s->addr = p->addr;
    p->s->len = p->len;
    p->s->lo = p->lo;
    p->s->hi = p->hi;
    memcpy(p->s->orig, p->before, p->len);
  }
  taken[p->s - sites] = 1;
  // A patch branches to a stub that is handed out: not one that a reset
  // quarantined while an agent that missed its lease was still patching.
  p->install = memcmp(p->data, p->s->orig, p->len) != 0;
  if (p->install && lease_lost) {
    if (!__atomic_load_n(&shm->lease_ns, __ATOMIC_ACQUIRE)) {
      return -ESTALE;
    }
    lease_lost = 0;
  }
  if (p->install) {
    uint64_t t = patch_branch_target(p->addr, p->data, p->len);
    if (t == 0 || !tramp_usable(t, 1)) {
      return -ESTALE;
    }
  }
  return 0;
}

struct patch_set {
  struct patch_one *p;
  uint32_t n;
};

_Static_assert(DYNPOC_MAX_SITES * sizeof(struct dynpoc_patch_rec) <=
                   DYNPOC_CMD_DATA,
               "a patch set of every site fits in a command");

// Accepts a stopped thread that may resume in none of the set's regions.
static int patch_set_check(const struct stw_slot *s, void *arg) {
  const struct patch_set *ps = arg;
  if (s->nested) {
    __atomic_fetch_add(&shm->stat_retry_nested, 1, __ATOMIC_RELAXED);
    return 0;
  }
  for (uint32_t i = 0; i < ps->n; i++) {
    const struct patch_one *p = &ps->p[i];
    if (p->skip) {
      continue;
    }
    if (s->pc > p->lo && s->pc < p->hi) {
      __atomic_fetch_add(&shm->stat_retry_pc_inside, 1, __ATOMIC_RELAXED);
      return 0;
    }
    if (p->hi - p->lo > 1 && !in_runtime_code(s->pc) &&
        stw_saved_pc_inside(s, p->lo, p->hi)) {
      __atomic_fetch_add(&shm->stat_retry_stack, 1, __ATOMIC_RELAXED);
      return 0;
    }
  }
  return 1;
}

// Writes every site of the set, or none: it checks every expected bytes
// first, and puts back the sites it wrote if a write fails. It returns
// -ENOTRECOVERABLE if putting one back failed too, with written set on the
// sites that keep the new bytes.
static int patch_set_act(void *arg) {
  struct patch_set *ps = arg;
  for (uint32_t i = 0; i < ps->n; i++) {
    const struct patch_one *p = &ps->p[i];
    if (!p->skip && p->expect && !text_equals(p->addr, p->expect, p->len)) {
      __atomic_fetch_add(&shm->stat_text_stale, 1, __ATOMIC_RELAXED);
      return -ESTALE;
    }
  }
  for (uint32_t i = 0; i < ps->n; i++) {
    struct patch_one *p = &ps->p[i];
    if (p->skip) {
      continue;
    }
    int r = write_text(p->addr, p->data, p->len);
    if (r == 0) {
      p->written = 1;
      continue;
    }
    for (uint32_t j = 0; j < i; j++) {
      struct patch_one *q = &ps->p[j];
      if (!q->written) {
        continue;
      }
      if (write_text(q->addr, q->before, q->len) == 0) {
        q->written = 0;
      } else {
        r = -ENOTRECOVERABLE;
      }
    }
    return r;
  }
  return 0;
}

// Patches every site of p[0:n] in one stop of the world, or none: a failed
// set leaves the text and the published sites as they were (see
// patch_set_act for the exception). For each site, the live bytes must
// equal expect if it is not null. Each site is recorded with the bytes it
// replaced, so that the runtime can restore it without the agent; a patch
// that writes a site's original bytes back makes it inactive. lo and hi
// bound the region no thread may be inside while the bytes change.
static int patch_sites(struct patch_one *p, uint32_t n) {
  uint8_t taken[DYNPOC_MAX_SITES] = {0};
  int writes = 0;
  for (uint32_t i = 0; i < n; i++) {
    int r = patch_prepare(&p[i], taken);
    if (r) {
      return r;
    }
    for (uint32_t j = 0; j < i; j++) {
      if (p[i].addr < p[j].addr + p[j].len && p[j].addr < p[i].addr + p[i].len) {
        return -EINVAL; // Two sites of the set overlap.
      }
    }
    writes += !p[i].skip;
  }
  if (writes > 0) {
    int r = fault_chains_installed();
    if (r) {
      return r;
    }
    struct patch_set ps = {p, n};
    r = stw_disabled ? patch_set_act(&ps)
                     : stw_retry(patch_set_check, patch_set_act, &ps,
                                 STW_PATCH_DEADLINE_NS);
    if (r == -ENOTRECOVERABLE) {
      // The sites that keep the new bytes are published as such, so that
      // the reset the agent then sends restores them.
      for (uint32_t i = 0; i < n; i++) {
        if (p[i].written) {
          p[i].s->active = p[i].install;
          publish_site((uint32_t)(p[i].s - sites));
        }
      }
    }
    if (r) {
      return r;
    }
  }
  int installed = 0;
  for (uint32_t i = 0; i < n; i++) {
    struct dynpoc_site *s = p[i].s;
    if (p[i].skip) {
      // A restore that is already done.
      if (s && p[i].len == s->len && memcmp(p[i].data, s->orig, s->len) == 0) {
        s->active = 0;
        publish_site((uint32_t)(s - sites));
      }
      continue;
    }
    s->active = p[i].install;
    publish_site((uint32_t)(s - sites));
    installed |= p[i].install;
  }
  if (installed) {
    // An agent that installs probes took over: the sites a reset failed to
    // restore are its to restore.
    reset_pending = 0;
    __atomic_store_n(&shm->restoring, 0, __ATOMIC_RELEASE);
  }
  return 0;
}

// reset_all gives up on the sites left after this long; the control thread
// retries them (housekeeping).
#define RESET_DEADLINE_NS (5000ull * 1000 * 1000)
// DYNPOC_OP_RESET: disables every probe, then restores every active site.
// It returns 0 if every site is restored, and otherwise the last error,
// with reset_pending set.
static int reset_all(uint64_t *restored) {
  for (int i = 0; i < DYNPOC_MAX_PROBES; i++) {
    __atomic_store_n(&shm->probes[i].enabled, 0, __ATOMIC_RELEASE);
  }
  uint64_t start = now_ns();
  uint64_t n = 0;
  int err = 0;
  for (uint32_t i = 0; i < nsites; i++) {
    struct dynpoc_site *s = &sites[i];
    if (!s->active) {
      continue;
    }
    if (now_ns() - start > RESET_DEADLINE_NS) {
      err = -EAGAIN;
      break;
    }
    int r = stw_patch(s->addr, s->orig, s->len, s->lo, s->hi, NULL);
    if (r) {
      err = r;
      continue;
    }
    s->active = 0;
    publish_site(i);
    __atomic_fetch_add(&shm->stat_sites_restored, 1, __ATOMIC_RELAXED);
    n++;
  }
  reset_pending = err != 0;
  *restored = n;
  if (!err) {
    __atomic_store_n(&shm->restoring, 0, __ATOMIC_RELEASE);
    // No site branches to a stub any more.
    for (uint32_t i = 0; i < ntblocks; i++) {
      if (tblocks[i].state == TB_USED) {
        tblocks[i].state = TB_QUARANTINED;
        nquarantined++;
      }
    }
  }
  return err;
}

// Periodic work of the control thread, at most once a millisecond: the
// run watchdog and the agent's lease.
// Set after each command: a command is a sign of the agent's life, and the
// heartbeats of an agent in this process stop while a command stops the
// other threads.
static int lease_touched;

static void housekeeping(void) {
  static uint64_t last, hb_seen, hb_time, reset_retry;
  static int armed;
  uint64_t now = now_ns();
  if (now - last < 1000 * 1000) {
    return;
  }
  last = now;
  shm->stat_skip_no_g = __atomic_load_n(&dynpoc_skips[0], __ATOMIC_RELAXED);
  shm->stat_skip_not_curg =
      __atomic_load_n(&dynpoc_skips[1], __ATOMIC_RELAXED);
  shm->stat_skip_g0_low = __atomic_load_n(&dynpoc_skips[2], __ATOMIC_RELAXED);
  // Patched code relies on the fault handlers (int3 sites, fault remaps)
  // and the stop handler (the watchdog): put ours back in front if someone
  // replaced them.
  for (int i = 0; i < NFAULT_CHAINS; i++) {
    if (fault_chains[i].installed) {
      chain_install(&fault_chains[i]);
    }
  }
  if (stw_chain.installed) {
    chain_install(&stw_chain);
  }
  run_watchdog();
  if (reset_pending && now - reset_retry > 100 * 1000 * 1000) {
    // A restore that failed (say, a thread that did not stop) is retried
    // until every site is restored or the agent patches again.
    reset_retry = now;
    uint64_t n = 0;
    reset_all(&n);
  }
  uint64_t lease = __atomic_load_n(&shm->lease_ns, __ATOMIC_ACQUIRE);
  uint64_t hb = __atomic_load_n(&shm->heartbeat, __ATOMIC_ACQUIRE);
  if (!lease) {
    armed = 0;
    return;
  }
  if (!armed || hb != hb_seen || lease_touched) {
    lease_touched = 0;
    armed = 1;
    hb_seen = hb;
    hb_time = now;
    return;
  }
  if (now - hb_time <= lease) {
    return;
  }
  // An agent that started a new lease since the load keeps it.
  if (!__atomic_compare_exchange_n(&shm->lease_ns, &lease, 0, 0,
                                   __ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE)) {
    return;
  }
  dp_log("dynpoc: no agent heartbeat for %llums: removing probes\n",
         (unsigned long long)((now - hb_time) / 1000000));
  __atomic_store_n(&shm->restoring, 1, __ATOMIC_RELAXED);
  __atomic_fetch_add(&shm->stat_lease_expiries, 1, __ATOMIC_RELEASE);
  lease_lost = 1;
  armed = 0;
  uint64_t n = 0;
  int r = reset_all(&n);
  dp_log("dynpoc: restored %llu sites (errno %d)\n", (unsigned long long)n,
         -r);
}

// ---------------------------------------------------------------------------
// Control thread.

static int64_t do_cmd(struct dynpoc_cmd *c, uint64_t *result_addr) {
  switch (c->op) {
  case DYNPOC_OP_CONFIG:
    dynpoc_off_g_m = shm->off_g_m;
    dynpoc_off_m_g0 = shm->off_m_g0;
    dynpoc_off_g_sched_sp = shm->off_g_sched_sp;
    dynpoc_off_g_stack_hi = shm->off_g_stack_hi;
    dynpoc_off_g_stack_lo = shm->off_g_stack_lo;
    dynpoc_off_m_curg = shm->off_m_curg;
    dynpoc_off_m_gsignal = shm->off_m_gsignal;
    off_g_goid = shm->off_g_goid;
    off_m_procid = shm->off_m_procid;
    go_async_preempt_off =
        (const volatile int32_t *)(uintptr_t)shm->async_preempt_off_addr;
    __atomic_thread_fence(__ATOMIC_SEQ_CST);
    return 0;
  case DYNPOC_OP_ALLOC_NEAR:
    return alloc_near(c->addr, c->arg, result_addr);
  case DYNPOC_OP_WRITE:
    if (c->len > DYNPOC_CMD_DATA) {
      return -EINVAL;
    }
    return write_tramp(c->addr, c->data, c->len);
  case DYNPOC_OP_PATCH_SET: {
    uint32_t n = (uint32_t)c->arg;
    if (n == 0 || n > DYNPOC_MAX_SITES ||
        c->len != n * sizeof(struct dynpoc_patch_rec)) {
      return -EINVAL;
    }
    // Only the control thread runs commands.
    static struct patch_one p[DYNPOC_MAX_SITES];
    for (uint32_t i = 0; i < n; i++) {
      const struct dynpoc_patch_rec *rec =
          (const struct dynpoc_patch_rec *)c->data + i;
      p[i] = (struct patch_one){
          .addr = rec->addr, .lo = rec->lo, .hi = rec->hi, .len = rec->len,
          .data = rec->data,
          .expect = rec->flags & DYNPOC_PATCH_EXPECT ? rec->expect : NULL};
    }
    return patch_sites(p, n);
  }
  case DYNPOC_OP_DN_VAR:
    c->data[DYNPOC_DN_NAME_MAX - 1] = 0;
    return dn_set_var((const char *)c->data, c->arg);
  case DYNPOC_OP_DN_MAP:
    c->data[DYNPOC_DN_NAME_MAX - 1] = 0;
    return dn_map_create((const char *)c->data, (uint32_t)c->arg,
                         (uint32_t)c->lo);
  case DYNPOC_OP_DN_MAP_WRITE:
    if (c->len < DYNPOC_DN_NAME_MAX || c->len > DYNPOC_CMD_DATA) {
      return -EINVAL;
    }
    c->data[DYNPOC_DN_NAME_MAX - 1] = 0;
    return dn_map_write((const char *)c->data, c->addr,
                        c->data + DYNPOC_DN_NAME_MAX,
                        c->len - DYNPOC_DN_NAME_MAX);
  case DYNPOC_OP_RESET:
    lease_lost = 0;
    return reset_all(result_addr);
  case DYNPOC_OP_FREE:
    return tramp_free(c->addr);
  default:
    return -ENOSYS;
  }
}

// Sleeps until the agent posts a command after done, or until housekeeping
// is due: every millisecond while a site is patched (the watchdog), and
// every 100ms otherwise (the lease and the retried restores). The agent
// wakes the futex on the low 32 bits of cmd_seq (both architectures are
// little-endian); the word is shared with the agent, so the futex is not
// private.
static void wait_for_command(uint64_t done) {
  uint64_t ns = 100 * 1000 * 1000;
  for (uint32_t i = 0; i < nsites; i++) {
    if (sites[i].active) {
      ns = 1000 * 1000;
      break;
    }
  }
  struct timespec ts = {0, (long)ns};
  dp_syscall(SYS_futex, (uint32_t *)&shm->cmd_seq, FUTEX_WAIT, (uint32_t)done,
             &ts, NULL, 0);
}

// The control thread starts with every signal blocked (dp_spawn_thread):
// process-directed signals (and Go's handlers for them) go to other
// threads, and this thread must not be interrupted while others are
// stopped.
static void control_main(void *arg) {
  (void)arg;
  control_tid = dp_gettid();
  // Guarded copies (dynpoc_copy_user), which ctl_copy falls back to, rely
  // on the fault handler, and the kernel kills the process for a
  // synchronous fault in a thread that blocks the signal.
  uint64_t faults = (1ull << (SIGSEGV - 1)) | (1ull << (SIGBUS - 1));
  dp_syscall(SYS_rt_sigprocmask, SIG_UNBLOCK, &faults, NULL, 8);
  __atomic_store_n(&shm->ready, 1, __ATOMIC_RELEASE);
  uint64_t done = 0;
  for (;;) {
    housekeeping();
    uint64_t seq = __atomic_load_n(&shm->cmd_seq, __ATOMIC_ACQUIRE);
    if (seq == done) {
      wait_for_command(done);
      continue;
    }
    // The agent may write the mailbox at any time (say, the next command
    // after it gave up waiting for this one), so the command is executed
    // from a copy.
    static struct dynpoc_cmd cmd;
    memcpy(&cmd, &shm->cmd, sizeof(cmd));
    uint64_t addr = 0;
    int64_t r = do_cmd(&cmd, &addr);
    lease_touched = 1;
    shm->result = r;
    shm->result_addr = addr;
    __atomic_store_n(&shm->ack_seq, seq, __ATOMIC_RELEASE);
    done = seq;
    if (r < 0) {
      dp_log("dynpoc: op %u failed: errno %d\n", cmd.op, (int)-r);
    }
  }
}

static int start_locked(void);

// dynpoc_start starts the runtime: it creates the shared memory and the
// control thread. It returns the shared memory's file descriptor, for the
// tracer to pass to the agent, or a negative errno. Calling it again after it
// succeeded returns the same descriptor; calling it again after a failure
// retries.
__attribute__((visibility("default"))) int dynpoc_start(void) {
  static int lock, fd = -1;
  while (__atomic_exchange_n(&lock, 1, __ATOMIC_ACQUIRE)) {
    dp_sleep_ns(100 * 1000);
  }
  int r = fd;
  if (r < 0) {
    r = start_locked();
    if (r >= 0) {
      fd = r;
    }
  }
  __atomic_store_n(&lock, 0, __ATOMIC_RELEASE);
  return r;
}

// shm_create returns a memfd of size bytes whose size is sealed: the agent
// maps it too, and could otherwise shrink it under the runtime, which would
// then fault on every access past the new end.
static int shm_create(size_t size) {
  // vm.memfd_noexec may require MFD_NOEXEC_SEAL; kernels older than 6.3
  // reject the flag.
  int fd = (int)dp_syscall(SYS_memfd_create, "dynpoc-shm",
                           MFD_CLOEXEC | MFD_ALLOW_SEALING | MFD_NOEXEC_SEAL);
  if (fd == -EINVAL) {
    fd = (int)dp_syscall(SYS_memfd_create, "dynpoc-shm",
                         MFD_CLOEXEC | MFD_ALLOW_SEALING);
  }
  if (fd < 0) {
    return fd;
  }
  long r = dp_syscall(SYS_ftruncate, fd, size);
  if (r == 0) {
    r = dp_syscall(SYS_fcntl, fd, F_ADD_SEALS,
                   F_SEAL_SHRINK | F_SEAL_GROW | F_SEAL_SEAL);
  }
  if (r != 0) {
    dp_close(fd);
    return (int)r;
  }
  return fd;
}

static int start_locked(void) {
  dp_init();
  self_pid = dp_getpid();
#ifdef DYNPOC_TEST
  const char *nostw = dp_getenv("DYNPOC_NO_STW");
  stw_disabled = nostw && nostw[0] == '1';
  const char *clob = dp_getenv("DYNPOC_CLOBBER");
  clobber_regs = clob && clob[0] == '1';
#endif
  // Program text is written only through /proc/thread-self/mem. Kernels that
  // refuse forced writes (proc_mem.force_override=never) refuse the open
  // here, or the first write; the mprotect alternative is refused on the
  // same hardened hosts (MemoryDenyWriteExecute, SELinux execmod).
  if (proc_mem_fd < 0) {
    proc_mem_fd = (int)dp_open("/proc/thread-self/mem", O_RDWR | O_CLOEXEC, 0);
    if (proc_mem_fd < 0) {
      dp_log("dynpoc: /proc/thread-self/mem: errno %d\n", -proc_mem_fd);
      int r = proc_mem_fd;
      proc_mem_fd = -1;
      return r;
    }
  }
  page_size = dp_page_size;
  int cr = check_shadow_stack();
  if (cr != 0) {
    return cr;
  }
  size_t sz = sizeof(struct dynpoc_shm);
  int fd = shm_create(sz);
  if (fd < 0) {
    dp_log("dynpoc: shared memory: errno %d\n", -fd);
    return fd;
  }
  void *p = dp_mmap(NULL, sz, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
  if (dp_mmap_failed(p)) {
    dp_log("dynpoc: mmap: errno %d\n", (int)-(long)p);
    dp_close(fd);
    return (int)(long)p;
  }
  // Published before the control thread starts, which reads it.
  shm = p;
  shm->pid = (uint64_t)self_pid;
  shm->shm_size = sz;
  shm->exe_bias = dp_exe_bias;
  dn_init(shm, self_pid);
#if defined(__x86_64__)
  shm->arch = DYNPOC_ARCH_AMD64;
  shm->common_addr = (uint64_t)&dynpoc_common_amd64;
#elif defined(__aarch64__)
  shm->arch = DYNPOC_ARCH_ARM64;
  shm->common_addr = (uint64_t)&dynpoc_common_arm64;
#endif
  shm->version = DYNPOC_VERSION;
  __atomic_store_n(&shm->magic, DYNPOC_MAGIC, __ATOMIC_RELEASE);

  long tid = dp_spawn_thread(control_main, NULL, 256 << 10);
  if (tid < 0) {
    dp_log("dynpoc: clone: errno %d\n", (int)-tid);
    dp_munmap(p, sz);
    shm = NULL;
    dp_close(fd);
    return (int)tid;
  }
  return fd;
}
