// libdynpoc.so: the in-process half of the userspace probe PoC.
//
// Loaded into a running Go program (cgo or static) by goload, which a tracer
// calls; nothing else runs it. dynpoc_start creates the shared memory (a
// sealed memfd, which the tracer passes to the agent) and starts the
// watchdog thread. goload's control goroutine serves the agent's requests
// from the handoff socket, calling dynpoc_exec for each: allocate
// trampoline memory near program text, write trampolines, configure probes,
// and patch program text while Go's world is stopped (see stw_request).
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
#define EXPORT __attribute__((visibility("default")))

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

static struct dynpoc_shm *shm;
static pid_t self_pid;
static long page_size;

// The runtime's settings (DYNPOC_OP_CONFIG).
static struct dynpoc_config cfg;

// A probe slot. Only the control goroutine changes one, through requests;
// the handlers and the fault handler read it.
struct probe {
  uint64_t enabled;
  uint64_t cookie;
  uint64_t inject_pc;
  // The fault handler's entries. The control goroutine clears their keys
  // (reloc_pc, trap_pc) before it changes the other fields, and sets them
  // last (remap_set).
  struct dynpoc_remap remap;
  uint64_t faults;
  uint32_t disabled;
  uint32_t test_inject;
  uint32_t test_every;
  // Incremented (modulo DYNPOC_PROBE_GEN_MASK + 1) each time the slot goes
  // to a new probe. A run whose probe id carries another generation comes
  // from the stub of an earlier probe, entered before its site was
  // restored: the handler skips it.
  uint32_t gen;
  // Probes at the same place share the first one's site and stub, which
  // runs each in turn: next is 1 + the id of the next probe of the site, 0
  // for the last. It is followed only while gen still matches.
  uint32_t next;
};
static struct probe probes[DYNPOC_MAX_PROBES];

// The fault-handling entries of probes whose slots went to other probes:
// stubs are not unmapped, and a thread can still be in an earlier probe's
// stub after its site was restored. An entry is free (reloc_pc and trap_pc
// both 0) once a reclaim has freed the stubs it points into.
static struct dynpoc_remap retired[DYNPOC_MAX_RETIRED];

// A request that stops Go's world (see stw_request): what runs with the
// world stopped, its result (-ECANCELED if it did not run), and the step
// that finishes the request after.
static int (*stw_act)(void *);
static void *stw_arg;
// stw_act's result, or -ECANCELED if it did not run.
static int stw_result;
static int64_t (*cmd_cont)(uint64_t *result_addr);
static uint64_t stw_t0, stw_wait;

// Entry i of the fault handler's tables: the probes', then the retired.
#define NREMAP (DYNPOC_MAX_PROBES + DYNPOC_MAX_RETIRED)
static struct dynpoc_remap *remap_entry(int i) {
  return i < DYNPOC_MAX_PROBES ? &probes[i].remap
                               : &retired[i - DYNPOC_MAX_PROBES];
}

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
// the probe's next if id is current, else to 0.
static struct probe *probe_hit(uint32_t id, uint32_t *inject,
                               uint32_t *next) {
  *next = 0;
  uint32_t slot = id & ((1u << DYNPOC_PROBE_ID_BITS) - 1);
  uint32_t gen = id >> DYNPOC_PROBE_ID_BITS;
  if (slot >= DYNPOC_MAX_PROBES || gen > DYNPOC_PROBE_GEN_MASK) {
    return NULL;
  }
  struct probe *p = &probes[slot];
  struct dynpoc_probe_stat *st = &shm->probes[slot];
  // Sequentially consistent with the control goroutine's clearing of
  // enabled, after which the agent reads inflight: either it sees this run,
  // or the run sees the probe disabled.
  __atomic_add_fetch(&st->inflight, 1, __ATOMIC_SEQ_CST);
  int current =
      (__atomic_load_n(&p->gen, __ATOMIC_ACQUIRE) & DYNPOC_PROBE_GEN_MASK) ==
      gen;
  if (current) {
    *next = __atomic_load_n(&p->next, __ATOMIC_ACQUIRE);
  }
  if (!current || !__atomic_load_n(&p->enabled, __ATOMIC_SEQ_CST)) {
    __atomic_sub_fetch(&st->inflight, 1, __ATOMIC_RELEASE);
    return NULL;
  }
  __atomic_fetch_add(&shm->stat_handler_calls, 1, __ATOMIC_RELAXED);
  uint64_t hit = __atomic_add_fetch(&st->hits, 1, __ATOMIC_RELAXED);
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

static void probe_done(struct probe *p) {
  __atomic_sub_fetch(&shm->probes[p - probes].inflight, 1, __ATOMIC_RELEASE);
}

#define DEFAULT_RUN_BUDGET_NS (20ull * 1000 * 1000)

// Runs fn(arg) guarded (see dn_guarded) and accounts for an abort: the
// probe is disabled once it has had cfg.fault_limit aborted runs.
static int run_guarded(struct probe *p, uint32_t tid, uint32_t inject,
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
  struct dynpoc_probe_stat *st = &shm->probes[p - probes];
  st->last_sig = (uint32_t)ab.sig;
  st->last_pc = ab.pc;
  st->last_addr = ab.addr;
  uint64_t faults = __atomic_add_fetch(&p->faults, 1, __ATOMIC_RELAXED);
  __atomic_store_n(&st->faults, faults, __ATOMIC_RELAXED);
  uint64_t limit = cfg.fault_limit ? cfg.fault_limit : 1;
  if (faults >= limit) {
    __atomic_store_n(&p->enabled, 0, __ATOMIC_SEQ_CST);
    __atomic_store_n(&st->enabled, 0, __ATOMIC_RELAXED);
    uint32_t was = __atomic_exchange_n(&p->disabled, 1, __ATOMIC_ACQ_REL);
    if (!was) {
      __atomic_store_n(&st->disabled, 1, __ATOMIC_RELEASE);
      __atomic_fetch_add(&shm->stat_probes_disabled, 1, __ATOMIC_RELAXED);
    }
  }
  return r;
}

// The work of one probe hit, run guarded.
struct dyninst_run {
  struct probe *p;
  const uint64_t *in;
};

static void dyninst_body(void *arg) {
  struct dyninst_run *d = arg;
#ifdef DYNPOC_TEST
  // Read in the guarded run: the address comes from the agent.
  uint64_t gc = __atomic_load_n(&cfg.test_gc_flag, __ATOMIC_RELAXED);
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
    struct probe *dp = probe_hit(id, &inject, &next);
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
// The mappings in tramps. Signal handlers on any thread read them
// (in_runtime_code): map_tramp fills an entry, then publishes it with a
// release store, and each reader loads the count with tramps_n.
static int ntramps;

static inline int tramps_n(void) {
  return __atomic_load_n(&ntramps, __ATOMIC_ACQUIRE);
}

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
  __atomic_store_n(&ntramps, ntramps + 1, __ATOMIC_RELEASE);
  return 0;
}

// The stubs alloc_near handed out. A stub the agent frees (or every stub,
// once a reset restored every site) is quarantined: a thread can still run
// it, or a handler it called. tramp_reclaim frees the quarantined stubs once
// a stop of Go's world shows none can return to one.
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
  for (int i = 0, n = tramps_n(); i < n; i++) {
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
  for (int i = 0, n = tramps_n(); i < n; i++) {
    if (range_in(addr, len, tramps[i].rx, tramps[i].size)) {
      memcpy((void *)(tramps[i].rw + (addr - tramps[i].rx)), data, len);
      dp_clear_cache((void *)addr, (void *)(addr + len));
      return 0;
    }
  }
  return -EFAULT;
}

static int64_t reclaim_request(int64_t (*cont)(uint64_t *));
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

// Quarantined stubs from which a reclaim is worth a stop of Go's world
// before mapping more trampoline memory.
#define RECLAIM_MIN 32

// The alloc_near request in progress, across the reclaims it asks for.
static struct {
  uint64_t target, want, range;
} an;

static int64_t alloc_fresh_step(uint64_t *out);

// After a reclaim that alloc_near asked for while it had room.
static int64_t alloc_after_reclaim(uint64_t *out) {
  if (stw_result == 0 && tblock_reuse(an.target, an.want, an.range, out) == 0) {
    return 0;
  }
  return alloc_fresh_step(out);
}

// After a reclaim that alloc_near asked for once it had no room left.
static int64_t alloc_after_last_reclaim(uint64_t *out) {
  if (stw_result) {
    return stw_result;
  }
  return tblock_reuse(an.target, an.want, an.range, out);
}

static int64_t alloc_fresh_step(uint64_t *out) {
  int r = alloc_fresh(an.target, an.want, an.range, out);
  if (r == -ENOSPC && nquarantined > 0) {
    return reclaim_request(alloc_after_last_reclaim);
  }
  return r;
}

// Returns trampoline space for size bytes within branch range of target.
// Stubs are carved out of the trampoline pages one after another, sharing
// pages, so that a stub costs 64 bytes or so rather than a page; freed
// stubs are reused once a reclaim shows that no thread can still be in one.
static int64_t alloc_near(uint64_t target, uint64_t size, uint64_t *out) {
#if defined(__x86_64__)
  const uint64_t range = (1ull << 31) - (16ull << 20);
#else
  const uint64_t range = (128ull << 20) - (1ull << 20);
#endif
  if (size == 0 || size > (1u << 20)) {
    return -EINVAL;
  }
  an.target = target;
  an.want = (size + 63) & ~63ull;
  an.range = range;
  if (tblock_reuse(an.target, an.want, an.range, out) == 0) {
    return 0;
  }
  if (nquarantined >= RECLAIM_MIN) {
    return reclaim_request(alloc_after_reclaim);
  }
  return alloc_fresh_step(out);
}

// Carves want bytes within range of target out of the trampoline pages,
// mapping a page if none has room.
static int alloc_fresh(uint64_t target, uint64_t want, uint64_t range,
                       uint64_t *out) {
  uint64_t size;
  for (int i = 0, n = tramps_n(); i < n; i++) {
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
// Signal handlers.

typedef void (*sigaction_fn)(int, siginfo_t *, void *);
typedef void (*sighandler_fn)(int);

// A signal handler of ours chained in front of the handler that was
// installed before it (normally the Go runtime's).
//
// Code the probes patched in depends on some of these handlers for as long
// as it is live, so the watchdog thread puts ours back in front whenever
// someone replaces it (watchdog_main). The replacing handler may itself
// chain to ours, the handler it replaced: forwarding to it then comes back
// to ours, which on that second entry forwards to the next handler (see
// chain_target), ending the loop.
#define CHAIN_FWD_SLOTS 256
struct chain {
  int sig;
  void *handler;
  int installed;
  // The previous handler. Handlers may be reading it while chain_install
  // replaces it, so it is published as a pointer to one of two copies, and
  // handlers read it, and orig, with chain_snapshot: seq is odd while
  // chain_install writes them.
  struct dp_sigaction buf[2];
  struct dp_sigaction *prev;
  // The handler ours replaced when first installed.
  struct dp_sigaction orig;
  uint32_t seq;
  // Threads that are forwarding the signal right now, the frame address of
  // chain_forward when they started, and how many handlers the signal came
  // back to ours from (see chain_target).
  int32_t fwd[CHAIN_FWD_SLOTS];
  uint64_t fwd_sp[CHAIN_FWD_SLOTS];
  uint32_t fwd_depth[CHAIN_FWD_SLOTS];
};

static struct chain urg_chain;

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
// Copies c's prev and orig, as chain_install last wrote them whole.
static void chain_snapshot(struct chain *c, struct dp_sigaction *prev,
                           struct dp_sigaction *orig) {
  for (;;) {
    uint32_t s = __atomic_load_n(&c->seq, __ATOMIC_ACQUIRE);
    if (s & 1) {
      // chain_install runs with every signal blocked, on another thread,
      // so it finishes.
      continue;
    }
    *prev = *__atomic_load_n(&c->prev, __ATOMIC_ACQUIRE);
    *orig = c->orig;
    __atomic_thread_fence(__ATOMIC_ACQUIRE);
    if (__atomic_load_n(&c->seq, __ATOMIC_RELAXED) == s) {
      return;
    }
  }
}

// A chain's handlers, as chain_snapshot copied them.
struct chain_view {
  struct dp_sigaction prev, orig, urg_orig;
  int urg;
};

static void chain_view(struct chain *c, struct chain_view *v) {
  chain_snapshot(c, &v->prev, &v->orig);
  v->urg = __atomic_load_n(&urg_chain.installed, __ATOMIC_ACQUIRE);
  if (v->urg) {
    struct dp_sigaction unused;
    chain_snapshot(&urg_chain, &unused, &v->urg_orig);
  }
}

static const struct dp_sigaction *chain_target(const struct chain_view *v,
                                               uint32_t depth) {
  const struct dp_sigaction *cands[3] = {&v->prev, &v->orig,
                                         v->urg ? &v->urg_orig : NULL};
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
  struct chain_view v;
  chain_view(c, &v);
  const struct dp_sigaction *p = &v.prev;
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
      const struct dp_sigaction *t = chain_target(&v, depth);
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
    for (uint32_t d = 0; chain_target(&v, d); d++) {
      t = chain_target(&v, d);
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

// Serializes chain_install between the control goroutine and the watchdog
// thread.
static int chain_lock;

static int chain_install_locked(struct chain *c);

// Installs c's handler unless it is still installed. If someone
// (signal.Reset, a C library) replaced it since, it chains to whatever is
// there now.
static int chain_install(struct chain *c) {
  // A handler on this thread would wait for good on the odd seq (see
  // chain_snapshot).
  uint64_t all = ~0ull, old;
  dp_syscall(SYS_rt_sigprocmask, SIG_SETMASK, &all, &old, 8);
  while (__atomic_exchange_n(&chain_lock, 1, __ATOMIC_ACQUIRE)) {
    dp_syscall(SYS_sched_yield, 0);
  }
  int r = chain_install_locked(c);
  __atomic_store_n(&chain_lock, 0, __ATOMIC_RELEASE);
  dp_syscall(SYS_rt_sigprocmask, SIG_SETMASK, &old, NULL, 8);
  return r;
}

// Brackets chain_install's writes of prev, buf and orig (see
// chain_snapshot).
static void chain_write_begin(struct chain *c) {
  __atomic_store_n(&c->seq, c->seq + 1, __ATOMIC_RELAXED);
  __atomic_thread_fence(__ATOMIC_RELEASE);
}

static void chain_write_end(struct chain *c) {
  __atomic_store_n(&c->seq, c->seq + 1, __ATOMIC_RELEASE);
}

static int chain_install_locked(struct chain *c) {
  struct dp_sigaction cur;
  long r = dp_rt_sigaction(c->sig, NULL, &cur);
  if (r != 0) {
    return (int)r;
  }
  if ((cur.flags & SA_SIGINFO) && cur.handler == c->handler) {
    return 0;
  }
  chain_write_begin(c);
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
  chain_write_end(c);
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
    // atomically, so it is the one to chain to, and on the first install
    // the one ours replaced.
    chain_write_begin(c);
    if (!c->installed) {
      c->orig = old;
    } else {
      struct dp_sigaction *prev = __atomic_load_n(&c->prev, __ATOMIC_RELAXED);
      struct dp_sigaction *next =
          prev == &c->buf[0] ? &c->buf[1] : &c->buf[0];
      *next = old;
      __atomic_store_n(&c->prev, next, __ATOMIC_RELEASE);
    }
    chain_write_end(c);
  }
  __atomic_store_n(&c->installed, 1, __ATOMIC_RELEASE);
  return 0;
}

static void urg_handler(int sig, siginfo_t *si, void *ucv);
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

// The watchdog's signal (dn_watchdog) is SIGURG, chained to the Go
// runtime's handler. Go uses SIGURG for async preemption and never blocks it
// (blockableSig), not even in the thread os/signal keeps with every other
// signal blocked, and its handler tolerates spurious SIGURGs. A delivery
// that interrupted a run the watchdog asked to stop aborts the run; any
// other is passed to the handler that was installed before ours, except a
// SIGURG this process sent while Go's async preemption is off (see
// urg_handler).
static struct chain urg_chain = {
    .sig = SIGURG,
    .handler = (void *)urg_handler,
    .prev = &urg_chain.buf[0],
};

// With async preemption off, Go sends no SIGURG of its own, so one that this
// process sent is the watchdog's, late for a run that ended, and Go's
// handler has nothing to do with it. Forwarding it there can deadlock the
// program, through a bug in Go's handler (seen with Go 1.27): Go takes a
// thread whose M is an extra M (a C thread that called into Go) with
// isExtraInC set for one that runs no Go code, and calls needm for it. But
// cgocallbackg sets isExtraInC before it reenters the system call at the
// end of a callback, and clears it only after exitsyscall at the start of
// one, where the thread can wait for a P for a long time (stoplockedm). In
// those windows the M belongs to the thread. needm takes a free extra M
// and, when there is none, waits in lockextra, with every signal blocked,
// for one to be freed or made. A new one is made only by a thread that runs
// Go code on a P, and a stop of the world (GC) waits for the P that the
// waiting thread holds or was handed, so neither ever comes. With async
// preemption on, Go's handler returns before needm for a SIGURG on such a
// thread, and every SIGURG is forwarded: one of Go's that the kernel merged
// with the watchdog's would otherwise be lost, and with it every later one
// to that M, since Go sends one only while the last was handled
// (m.signalPending).
static void urg_handler(int sig, siginfo_t *si, void *ucv) {
  ucontext_t *uc = ucv;
#if defined(__x86_64__)
  uint64_t ipc = (uint64_t)uc->uc_mcontext.gregs[REG_RIP];
#else
  uint64_t ipc = (uint64_t)uc->uc_mcontext.pc;
#endif
  if (in_runtime_code(ipc)) {
    __atomic_fetch_add(&shm->stat_sig_in_probe, 1, __ATOMIC_RELAXED);
  }
  if (abort_run(sig, si, ucv, 1 /* watchdog */)) {
    return;
  }
  if (go_async_preempt_off && *go_async_preempt_off != 0 &&
      si->si_code == SI_TKILL && si->si_pid == self_pid) {
    __atomic_fetch_add(&shm->stat_stw_urg_kept, 1, __ATOMIC_RELAXED);
    return;
  }
  chain_forward(&urg_chain, sig, si, ucv);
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
  // The control goroutine changes the entries below while threads fault: an
  // entry is used only if its key (trap_pc, reloc_pc) reads the same before
  // and after its other fields (see remap_set).
#if defined(__x86_64__)
  // An int3 line-probe site: the thread continues at the probe's stub, as
  // if a jmp had been there. The stub runs the displaced instruction and
  // jumps back after it.
  if (sig == SIGTRAP) {
    for (int i = 0; i < NREMAP; i++) {
      struct dynpoc_remap *m = remap_entry(i);
      uint64_t *tp = &m->trap_pc, *sp = &m->trap_stub;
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
    for (int i = 0; i < NREMAP; i++) {
      struct dynpoc_remap *m = remap_entry(i);
      uint64_t *rp = &m->reloc_pc, *op = &m->orig_pc, *np = &m->reloc_len;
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
  struct dp_sigaction prev, orig;
  chain_snapshot(c, &prev, &orig);
  if (!chain_has_prev_handler(&prev)) {
    // Nothing to chain to: put the previous disposition back, so the
    // fault, which happens again on return, gets the default action.
    dp_rt_sigaction(sig, &prev, NULL);
    c->installed = 0;
    return;
  }
  chain_forward(c, sig, si, ucv);
}

static int fault_chains_installed(void);

// Copies n bytes for the control goroutine, which reads addresses that may
// not be mapped (text the agent named). It reads them with
// process_vm_readv from this process, which fails on an unmapped page
// instead of faulting. A guarded copy (dynpoc_copy_user) faults there, and
// depends on the runtime's fault handler taking the fault; a handler that a
// C library installed in front of ours since the watchdog last put ours
// back runs first instead, on a thread running C code on a stack of
// goload's, and can crash. Where process_vm_readv is refused (a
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
  for (int i = 0, n = tramps_n(); i < n; i++) {
    if (pc >= tramps[i].rx && pc < tramps[i].rx + tramps[i].size) {
      return 1;
    }
  }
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

// What went wrong with Go's world stopped, logged by dynpoc_stw_end once it
// runs again: a write to stderr could block, and stop the process with it,
// if stderr is a pipe that one of the process's goroutines reads.
static uint64_t stw_torn_addr;
static uint32_t stw_torn;
static long stw_membarrier_err;

// Writes the len bytes of data at addr, with Go's world stopped.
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
    stw_torn++;
    stw_torn_addr = addr;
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

// Program text changes while Go's world is stopped. A request that changes
// text or frees stubs prepares everything it can first, then returns
// CMD_STW to the control goroutine (see dynpoc_exec), with stw_act set. The
// goroutine stops Go's world with runtime.stopTheWorld, calls
// dynpoc_stw_act, which runs stw_act, starts the world again, and calls
// dynpoc_resume, which finishes the request with cmd_cont. Between the stop
// and the start every goroutine but the control goroutine is at a safe
// point and every other P is stopped, so no thread can run Go code that
// needs a P, which is any patched code: a thread in a system call, in C or
// calling into Go through cgo waits for a P before it runs Go code. Code
// that runs without a P (signal handlers, sysmon) is not stopped; probes are
// only for code that runs on a goroutine. A thread in a probe run or a stub
// keeps its P, so the stop waits for it: the watchdog thread aborts a run
// that takes too long.
#define CMD_STW 1


// The stops, for goload's GoSTWStats (its mirror of this struct).
struct dynpoc_stw_stats {
  uint64_t stops;
  uint64_t max_ns, max_wait_ns;
  uint64_t total_ns, total_wait_ns;
  uint64_t over_10ms;
};
EXPORT struct dynpoc_stw_stats dynpoc_stw_stats;

#define MEMBARRIER_CMD_PRIVATE_EXPEDITED_SYNC_CORE 32
#define MEMBARRIER_CMD_REGISTER_PRIVATE_EXPEDITED_SYNC_CORE 64

// Registers the process for membarrier's SYNC_CORE, which makes every
// thread execute a core-serializing instruction after a patch: the threads
// Go parked do not otherwise do so before they run the new bytes.
static int membarrier_register(void) {
  long r = dp_syscall(SYS_membarrier,
                      MEMBARRIER_CMD_REGISTER_PRIVATE_EXPEDITED_SYNC_CORE, 0,
                      0, 0, 0, 0);
  if (r != 0) {
    dp_log("dynpoc: membarrier SYNC_CORE: errno %d\n", (int)-r);
  }
  return (int)r;
}

// Asks for act(arg) to run with Go's world stopped, and for cont to finish
// the request after. Patched code and guarded copies need the fault
// handlers, and the watchdog its signal's: a run the stop waits for may
// need the watchdog to end.
static int64_t stw_request(int (*act)(void *), void *arg,
                           int64_t (*cont)(uint64_t *)) {
  int r = fault_chains_installed();
  if (r == 0) {
    r = chain_install(&urg_chain);
  }
  if (r) {
    return r;
  }
  stw_act = act;
  stw_arg = arg;
  stw_result = -ECANCELED;
  cmd_cont = cont;
  return CMD_STW;
}

// Called by the control goroutine just before it stops the world.
EXPORT int64_t dynpoc_stw_begin(void) {
  stw_t0 = now_ns();
  return 0;
}

// Called by the control goroutine with the world stopped.
EXPORT int64_t dynpoc_stw_act(void) {
  stw_wait = now_ns() - stw_t0;
  if (stw_act) {
    stw_result = stw_act(stw_arg);
    stw_act = NULL;
  }
  // The registration at start makes this one succeed: a failure is logged
  // (dynpoc_stw_end), as a thread might then run stale instructions.
  long r = dp_syscall(SYS_membarrier, MEMBARRIER_CMD_PRIVATE_EXPEDITED_SYNC_CORE,
                      0, 0, 0, 0, 0);
  if (r < 0) {
    stw_membarrier_err = r;
  }
  return 0;
}

// Called by the control goroutine once the world runs again.
EXPORT int64_t dynpoc_stw_end(void) {
  uint64_t dt = now_ns() - stw_t0;
  struct dynpoc_stw_stats *st = &dynpoc_stw_stats;
  __atomic_fetch_add(&st->stops, 1, __ATOMIC_RELAXED);
  __atomic_fetch_add(&st->total_ns, dt, __ATOMIC_RELAXED);
  __atomic_fetch_add(&st->total_wait_ns, stw_wait, __ATOMIC_RELAXED);
  if (dt > 10 * 1000 * 1000) {
    __atomic_fetch_add(&st->over_10ms, 1, __ATOMIC_RELAXED);
  }
  if (dt > st->max_ns) {
    __atomic_store_n(&st->max_ns, dt, __ATOMIC_RELAXED);
  }
  if (stw_wait > st->max_wait_ns) {
    __atomic_store_n(&st->max_wait_ns, stw_wait, __ATOMIC_RELAXED);
  }
  shm->stat_stw_rounds = st->stops;
  shm->stat_stw_last_ns = dt;
  shm->stat_stw_max_ns = st->max_ns;
  shm->stat_stw_wait_max_ns = st->max_wait_ns;
  shm->stat_stw_total_ns = st->total_ns;
  shm->stat_stw_wait_total_ns = st->total_wait_ns;
  shm->stat_stw_over_10ms = st->over_10ms;
  if (stw_torn) {
    dp_log("dynpoc: could not restore the text at %#llx after a failed "
           "write (%u sites)\n",
           (unsigned long long)stw_torn_addr, stw_torn);
    stw_torn = 0;
  }
  if (stw_membarrier_err) {
    dp_log("dynpoc: membarrier SYNC_CORE after a patch: errno %d\n",
           (int)-stw_membarrier_err);
    stw_membarrier_err = 0;
  }
  return 0;
}

static int in_block(uint64_t a, const struct tblock *b) {
  return a >= b->addr && a - b->addr < b->size;
}

// Fills [addr, addr + len) of a trampoline page with trapping instructions,
// so that a branch to a freed stub faults instead of running another
// probe's code.
static void tramp_fill_traps(uint64_t addr, uint64_t len) {
  for (int i = 0, n = tramps_n(); i < n; i++) {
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
    for (int j = 0; j < NREMAP; j++) {
      struct dynpoc_remap *m = remap_entry(j);
      uint64_t *reloc = &m->reloc_pc, *trap = &m->trap_pc;
      uint64_t stub = m->trap_stub;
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
  __atomic_fetch_add(&shm->stat_reclaims, 1, __ATOMIC_RELAXED);
  return 0;
}

// Frees the quarantined stubs in a stop of Go's world, in which no thread is
// in a stub or a probe handler: a goroutine stops only at a safe point of
// Go code, and while a thread runs a stub or a handler (or a signal
// handler that interrupted one), its goroutine keeps its P, which the stop
// waits for. cont finishes the request.
static int64_t reclaim_request(int64_t (*cont)(uint64_t *)) {
  return stw_request(reclaim_act, NULL, cont);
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
    for (int i = 0; i < NREMAP; i++) {
      uint64_t *tp = &remap_entry(i)->trap_pc;
      uint64_t *sp = &remap_entry(i)->trap_stub;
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
// the agent to read.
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
// one of the runtime's trampoline pages. An empty or wrapped range does not.
static int in_program_text(uint64_t lo, uint64_t hi) {
  if (lo >= hi) {
    return 0;
  }
  for (int i = 0, n = tramps_n(); i < n; i++) {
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
  // a bad one fails the request instead of faulting. Only the control
  // goroutine writes program text, so what it reads stays live. The bytes
  // may already be the new ones: say, a site a reset restored before the
  // agent restores it.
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
  // quarantined.
  p->install = memcmp(p->data, p->s->orig, p->len) != 0;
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
                   DYNPOC_REQ_DATA,
               "a patch set of every site fits in a request");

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

static struct patch_set patch_ps;

// Finishes patch_sites once patch_set_act ran (or with nothing to write).
static int64_t patch_sites_finish(uint64_t *result_addr) {
  (void)result_addr;
  struct patch_one *p = patch_ps.p;
  uint32_t n = patch_ps.n;
  int r = stw_result;
  if (r == -ENOTRECOVERABLE) {
    // The sites that keep the new bytes are published as such, so that the
    // reset the agent then sends restores them.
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
  }
  return 0;
}

// Patches every site of p[0:n] in one stop of the world, or none: a failed
// set leaves the text and the published sites as they were (see
// patch_set_act for the exception). For each site, the live bytes must
// equal expect if it is not null. Each site is recorded with the bytes it
// replaced, so that the runtime can restore it without the agent; a patch
// that writes a site's original bytes back makes it inactive.
static int64_t patch_sites(struct patch_one *p, uint32_t n) {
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
  patch_ps = (struct patch_set){p, n};
  if (writes > 0) {
    return stw_request(patch_set_act, &patch_ps, patch_sites_finish);
  }
  stw_result = 0;
  return patch_sites_finish(NULL);
}

// The sites reset_act restored.
static uint8_t reset_done[DYNPOC_MAX_SITES];
// The reset_all in progress's reason (DYNPOC_RESET_*).
static uint64_t reset_why;

// Restores every active site, with the world stopped.
static int reset_act(void *arg) {
  (void)arg;
  int err = 0;
  for (uint32_t i = 0; i < nsites; i++) {
    struct dynpoc_site *s = &sites[i];
    if (!s->active) {
      continue;
    }
    int r = write_text(s->addr, s->orig, s->len);
    if (r) {
      err = r;
      continue;
    }
    reset_done[i] = 1;
  }
  return err;
}

// Finishes DYNPOC_OP_RESET once reset_act ran (or with nothing to restore).
static int64_t reset_finish(uint64_t *restored) {
  uint64_t n = 0;
  int left = 0;
  for (uint32_t i = 0; i < nsites; i++) {
    struct dynpoc_site *s = &sites[i];
    if (reset_done[i]) {
      reset_done[i] = 0;
      s->active = 0;
      publish_site(i);
      __atomic_fetch_add(&shm->stat_sites_restored, 1, __ATOMIC_RELAXED);
      n++;
    }
    left |= s->active;
  }
  *restored = n;
  if (!left) {
    // No site branches to a stub any more.
    for (uint32_t i = 0; i < ntblocks; i++) {
      if (tblocks[i].state == TB_USED) {
        tblocks[i].state = TB_QUARANTINED;
        nquarantined++;
      }
    }
    // The agent takes a counted reset to mean that every site is restored
    // (see driver.Session.LeaseLost): it is counted only once they are, and
    // after their publication.
    if (reset_why == DYNPOC_RESET_LEASE) {
      __atomic_fetch_add(&shm->stat_lease_expiries, 1, __ATOMIC_RELEASE);
    } else if (reset_why == DYNPOC_RESET_CLOSED) {
      __atomic_fetch_add(&shm->stat_closed_resets, 1, __ATOMIC_RELEASE);
    }
  }
  reset_why = 0;
  return stw_result;
}

static void probe_enable(uint32_t slot, uint64_t on) {
  __atomic_store_n(&probes[slot].enabled, on, __ATOMIC_SEQ_CST);
  __atomic_store_n(&shm->probes[slot].enabled, (uint32_t)on,
                   __ATOMIC_RELAXED);
}

// DYNPOC_OP_RESET: disables every probe, then restores every active site in
// one stop of the world, and counts the reset by its reason. It fails if a
// site could not be restored, which stays active, and then counts nothing:
// the next reset tries the site again.
static int64_t reset_all(uint64_t why, uint64_t *restored) {
  for (uint32_t i = 0; i < DYNPOC_MAX_PROBES; i++) {
    probe_enable(i, 0);
  }
  reset_why = why;
  for (uint32_t i = 0; i < nsites; i++) {
    if (sites[i].active) {
      return stw_request(reset_act, NULL, reset_finish);
    }
  }
  stw_result = 0;
  return reset_finish(restored);
}

// Sets the fault-handling entry e to v: its keys (reloc_pc, trap_pc) are
// cleared before the other fields change, and set last (see
// fault_handler). Every store is atomic, so that none becomes visible out
// of this order.
static void remap_set(struct dynpoc_remap *e, const struct dynpoc_remap *v) {
  __atomic_store_n(&e->reloc_pc, 0, __ATOMIC_RELEASE);
  __atomic_store_n(&e->trap_pc, 0, __ATOMIC_RELEASE);
  __atomic_store_n(&e->orig_pc, v->orig_pc, __ATOMIC_RELEASE);
  __atomic_store_n(&e->reloc_len, v->reloc_len, __ATOMIC_RELEASE);
  __atomic_store_n(&e->trap_stub, v->trap_stub, __ATOMIC_RELEASE);
  if (v->reloc_pc) {
    __atomic_store_n(&e->reloc_pc, v->reloc_pc, __ATOMIC_RELEASE);
  }
  if (v->trap_pc) {
    __atomic_store_n(&e->trap_pc, v->trap_pc, __ATOMIC_RELEASE);
  }
}

// A free entry of retired, or NULL.
static struct dynpoc_remap *retired_free(void) {
  for (int i = 0; i < DYNPOC_MAX_RETIRED; i++) {
    struct dynpoc_remap *e = &retired[i];
    if (!__atomic_load_n(&e->reloc_pc, __ATOMIC_ACQUIRE) &&
        !__atomic_load_n(&e->trap_pc, __ATOMIC_ACQUIRE)) {
      return e;
    }
  }
  return NULL;
}

// The PROBE_SET request in progress (see probe_set).
static struct {
  uint64_t slot;
  struct dynpoc_probe_cfg pc;
} ps;

static int64_t probe_set_apply(uint64_t *gen_out);

static int64_t probe_set_after_reclaim(uint64_t *gen_out) {
  if (stw_result) {
    return stw_result;
  }
  return probe_set_apply(gen_out);
}

// DYNPOC_OP_PROBE_SET. The slot's fault-handling entries, if it has any,
// move to a free entry of retired. With none free, a reclaim may free some
// (it clears the entries pointing into the stubs it frees); with none free
// after it, the request fails with -ENOSPC and changes nothing.
static int64_t probe_set(uint64_t slot, const uint8_t *data, uint32_t len,
                         uint64_t *gen_out) {
  if (slot >= DYNPOC_MAX_PROBES || len != sizeof(ps.pc)) {
    return -EINVAL;
  }
  ps.slot = slot;
  memcpy(&ps.pc, data, sizeof(ps.pc));
  struct probe *p = &probes[slot];
  if ((p->remap.reloc_pc || p->remap.trap_pc) && !retired_free() &&
      nquarantined > 0) {
    return reclaim_request(probe_set_after_reclaim);
  }
  return probe_set_apply(gen_out);
}

static int64_t probe_set_apply(uint64_t *gen_out) {
  uint64_t slot = ps.slot;
  const struct dynpoc_probe_cfg pc = ps.pc;
  struct probe *p = &probes[slot];
  struct dynpoc_probe_stat *st = &shm->probes[slot];
  struct dynpoc_remap *r = NULL;
  if (p->remap.reloc_pc || p->remap.trap_pc) {
    if (!(r = retired_free())) {
      return -ENOSPC;
    }
  }
  probe_enable((uint32_t)slot, 0);
  __atomic_store_n(&p->next, 0, __ATOMIC_RELEASE);
  if (r) {
    remap_set(r, &p->remap);
  }
  static const struct dynpoc_remap none;
  remap_set(&p->remap, &none);
  // Every field but inflight: a thread that entered an earlier probe's stub
  // can still be between its increment and decrement of the count
  // (probe_hit), and finds the generation changed.
  uint32_t gen = (p->gen + 1) & DYNPOC_PROBE_GEN_MASK;
  p->cookie = pc.cookie;
  p->inject_pc = pc.inject_pc;
  p->test_inject = pc.test_inject;
  p->test_every = pc.test_every;
  __atomic_store_n(&p->faults, 0, __ATOMIC_RELAXED);
  __atomic_store_n(&p->disabled, 0, __ATOMIC_RELAXED);
  __atomic_store_n(&st->hits, 0, __ATOMIC_RELAXED);
  __atomic_store_n(&st->faults, 0, __ATOMIC_RELAXED);
  __atomic_store_n(&st->disabled, 0, __ATOMIC_RELAXED);
  st->last_sig = 0;
  st->last_pc = 0;
  st->last_addr = 0;
  __atomic_store_n(&p->gen, gen, __ATOMIC_RELEASE);
  __atomic_store_n(&st->gen, gen, __ATOMIC_RELEASE);
  *gen_out = gen;
  return 0;
}

// DYNPOC_OP_PROBE_REMAP: the displaced instructions and the trap stub must
// be in stubs that are handed out, and the PCs they stand for in program
// text.
static int64_t probe_remap(uint64_t slot, const uint8_t *data, uint32_t len) {
  struct dynpoc_remap v;
  if (slot >= DYNPOC_MAX_PROBES || len != sizeof(v)) {
    return -EINVAL;
  }
  memcpy(&v, data, sizeof(v));
  if (v.reloc_pc &&
      (v.reloc_len == 0 || v.reloc_len > DYNPOC_REMAP_MAX_LEN ||
       !tramp_usable(v.reloc_pc, v.reloc_len) ||
       !in_program_text(v.orig_pc, v.orig_pc + v.reloc_len))) {
    return -EINVAL;
  }
  if (v.trap_pc && (!tramp_usable(v.trap_stub, 1) ||
                    !in_program_text(v.trap_pc, v.trap_pc + 1))) {
    return -EINVAL;
  }
  remap_set(&probes[slot].remap, &v);
  return 0;
}

// ---------------------------------------------------------------------------
// Requests.

static int64_t do_cmd(const struct dynpoc_req_hdr *c, uint8_t *data,
                      uint64_t *result_addr) {
  if (c->len > DYNPOC_REQ_DATA) {
    return -EINVAL;
  }
  switch (c->op) {
  case DYNPOC_OP_CONFIG:
    if (c->len != sizeof(cfg)) {
      return -EINVAL;
    }
    memcpy(&cfg, data, sizeof(cfg));
    dynpoc_off_g_m = cfg.off_g_m;
    dynpoc_off_m_g0 = cfg.off_m_g0;
    dynpoc_off_g_sched_sp = cfg.off_g_sched_sp;
    dynpoc_off_g_stack_hi = cfg.off_g_stack_hi;
    dynpoc_off_g_stack_lo = cfg.off_g_stack_lo;
    dynpoc_off_m_curg = cfg.off_m_curg;
    dynpoc_off_m_gsignal = cfg.off_m_gsignal;
    off_g_goid = cfg.off_g_goid;
    off_m_procid = cfg.off_m_procid;
    go_async_preempt_off =
        (const volatile int32_t *)(uintptr_t)cfg.async_preempt_off_addr;
    dn_maps_clear();
    __atomic_thread_fence(__ATOMIC_SEQ_CST);
    return 0;
  case DYNPOC_OP_ALLOC_NEAR:
    return alloc_near(c->addr, c->arg, result_addr);
  case DYNPOC_OP_WRITE:
    return write_tramp(c->addr, data, c->len);
  case DYNPOC_OP_PATCH_SET: {
    if (c->arg == 0 || c->arg > DYNPOC_MAX_SITES) {
      return -EINVAL;
    }
    uint32_t n = (uint32_t)c->arg;
    if (c->len != n * sizeof(struct dynpoc_patch_rec)) {
      return -EINVAL;
    }
    // Only the control goroutine runs requests, one at a time.
    static struct patch_one p[DYNPOC_MAX_SITES];
    static struct dynpoc_patch_rec recs[DYNPOC_MAX_SITES];
    memcpy(recs, data, c->len);
    for (uint32_t i = 0; i < n; i++) {
      const struct dynpoc_patch_rec *rec = &recs[i];
      p[i] = (struct patch_one){
          .addr = rec->addr, .lo = rec->lo, .hi = rec->hi, .len = rec->len,
          .data = rec->data,
          .expect = rec->flags & DYNPOC_PATCH_EXPECT ? rec->expect : NULL};
    }
    return patch_sites(p, n);
  }
  case DYNPOC_OP_DN_VAR:
    if (c->len < DYNPOC_DN_NAME_MAX) {
      return -EINVAL;
    }
    data[DYNPOC_DN_NAME_MAX - 1] = 0;
    return dn_set_var((const char *)data, c->arg);
  case DYNPOC_OP_DN_MAP:
    if (c->len < DYNPOC_DN_NAME_MAX) {
      return -EINVAL;
    }
    data[DYNPOC_DN_NAME_MAX - 1] = 0;
    return dn_map_create((const char *)data, (uint32_t)c->arg,
                         (uint32_t)c->lo);
  case DYNPOC_OP_DN_MAP_WRITE:
    if (c->len < DYNPOC_DN_NAME_MAX) {
      return -EINVAL;
    }
    data[DYNPOC_DN_NAME_MAX - 1] = 0;
    return dn_map_write((const char *)data, c->addr,
                        data + DYNPOC_DN_NAME_MAX,
                        c->len - DYNPOC_DN_NAME_MAX);
  case DYNPOC_OP_RESET:
    return reset_all(c->arg, result_addr);
  case DYNPOC_OP_FREE:
    return tramp_free(c->addr);
  case DYNPOC_OP_PROBE_SET:
    return probe_set(c->addr, data, c->len, result_addr);
  case DYNPOC_OP_PROBE_REMAP:
    return probe_remap(c->addr, data, c->len);
  case DYNPOC_OP_PROBE_LINK:
    if (c->addr >= DYNPOC_MAX_PROBES || c->arg > UINT32_MAX) {
      return -EINVAL;
    }
    __atomic_store_n(&probes[c->addr].next, (uint32_t)c->arg,
                     __ATOMIC_RELEASE);
    return 0;
  case DYNPOC_OP_PROBE_ENABLE:
    if (c->addr >= DYNPOC_MAX_PROBES || c->arg > 1) {
      return -EINVAL;
    }
    probe_enable((uint32_t)c->addr, c->arg);
    return 0;
  default:
    return -ENOSYS;
  }
}

// The request the control goroutine serves: it reads the header and the
// data from the agent's socket into this buffer, calls dynpoc_exec, and
// sends resp back.
struct dynpoc_req {
  struct dynpoc_req_hdr hdr;
  uint8_t data[DYNPOC_REQ_DATA];
  struct dynpoc_resp resp;
};
EXPORT struct dynpoc_req dynpoc_req;

static int64_t cmd_done(int64_t r, uint64_t addr) {
  if (r == CMD_STW) {
    return CMD_STW;
  }
  dynpoc_req.resp.result = r;
  dynpoc_req.resp.result_addr = addr;
  if (r < 0) {
    dp_log("dynpoc: op %u failed: errno %d\n", dynpoc_req.hdr.op, (int)-r);
  }
  return 0;
}

// Executes dynpoc_req. Returns 0 once resp is set, or CMD_STW if the
// control goroutine must stop Go's world, call dynpoc_stw_act, start the
// world, and call dynpoc_resume.
EXPORT int64_t dynpoc_exec(void) {
  uint64_t addr = 0;
  cmd_cont = NULL;
  int64_t r = do_cmd(&dynpoc_req.hdr, dynpoc_req.data, &addr);
  return cmd_done(r, addr);
}

// Continues the request after a stop of the world, like dynpoc_exec.
EXPORT int64_t dynpoc_resume(void) {
  uint64_t addr = 0;
  int64_t (*cont)(uint64_t *) = cmd_cont;
  cmd_cont = NULL;
  int64_t r = cont ? cont(&addr) : -EINVAL;
  return cmd_done(r, addr);
}

// ---------------------------------------------------------------------------
// The watchdog thread.

// The watchdog's period while a run is in progress, how long it stays awake
// after the last run, and how often it puts the signal handlers back while
// sites are patched.
#define WD_PERIOD_NS (1000ull * 1000)
#define WD_IDLE_NS (50ull * 1000 * 1000)
#define WD_CHAINS_NS (100ull * 1000 * 1000)

static int sites_active(void) {
  uint32_t n = __atomic_load_n(&nsites, __ATOMIC_RELAXED);
  for (uint32_t i = 0; i < n; i++) {
    if (__atomic_load_n(&sites[i].active, __ATOMIC_RELAXED)) {
      return 1;
    }
  }
  return 0;
}

// Aborts the probe runs that are over budget, every millisecond while runs
// are in progress, and puts the runtime's signal handlers back in front if
// someone replaced them: patched code relies on the fault handlers (int3
// sites, fault remaps) and on the watchdog's signal. It sleeps while no run
// is in progress (see dn_wd_sleeping), waking every 100ms while sites are
// patched, for the handlers. It starts with every signal blocked
// (dp_spawn_thread): process-directed signals (and Go's handlers for them)
// go to other threads.
static void watchdog_main(void *arg) {
  (void)arg;
  uint64_t idle_since = now_ns(), chains_at = 0;
  for (;;) {
    uint64_t now = now_ns();
    shm->stat_skip_no_g = __atomic_load_n(&dynpoc_skips[0], __ATOMIC_RELAXED);
    shm->stat_skip_not_curg =
        __atomic_load_n(&dynpoc_skips[1], __ATOMIC_RELAXED);
    shm->stat_skip_g0_low =
        __atomic_load_n(&dynpoc_skips[2], __ATOMIC_RELAXED);
    if (now - chains_at >= WD_CHAINS_NS) {
      chains_at = now;
      for (int i = 0; i < NFAULT_CHAINS; i++) {
        if (__atomic_load_n(&fault_chains[i].installed, __ATOMIC_RELAXED)) {
          chain_install(&fault_chains[i]);
        }
      }
      if (__atomic_load_n(&urg_chain.installed, __ATOMIC_RELAXED)) {
        chain_install(&urg_chain);
      }
    }
    if (__atomic_load_n(&urg_chain.installed, __ATOMIC_RELAXED)) {
      uint64_t budget = __atomic_load_n(&cfg.run_budget_ns, __ATOMIC_RELAXED);
      int n = dn_watchdog(now, budget ? budget : DEFAULT_RUN_BUDGET_NS,
                          urg_chain.sig);
      if (n) {
        __atomic_fetch_add(&shm->stat_watchdog_signals, (uint64_t)n,
                           __ATOMIC_RELAXED);
      }
    }
    if (dn_any_busy()) {
      idle_since = now;
    } else if (now - idle_since >= WD_IDLE_NS) {
      __atomic_store_n(&dn_wd_sleeping, 1, __ATOMIC_SEQ_CST);
      if (dn_any_busy()) {
        __atomic_store_n(&dn_wd_sleeping, 0, __ATOMIC_SEQ_CST);
        idle_since = now;
        continue;
      }
      __atomic_fetch_add(&shm->stat_watchdog_sleeps, 1, __ATOMIC_RELAXED);
      uint64_t ns = sites_active() ? WD_CHAINS_NS : 1000ull * 1000 * 1000;
      struct timespec ts = {(time_t)(ns / 1000000000ull),
                            (long)(ns % 1000000000ull)};
      dp_syscall(SYS_futex, &dn_wd_sleeping, FUTEX_WAIT_PRIVATE, 1, &ts,
                 NULL, 0);
      __atomic_store_n(&dn_wd_sleeping, 0, __ATOMIC_SEQ_CST);
      // Woken by a run, the watchdog times it; woken by the timeout, it
      // puts the handlers back and sleeps again.
      idle_since = dn_any_busy() ? now_ns() : 0;
      chains_at = 0;
      continue;
    }
    dp_sleep_ns(WD_PERIOD_NS);
  }
}

static int start_locked(void);

// dynpoc_start starts the runtime: it creates the shared memory and the
// watchdog thread. It returns the shared memory's file descriptor, for the
// tracer to pass to the agent, or a negative errno. Calling it again after it
// succeeded returns the same descriptor; calling it again after a failure
// retries.
EXPORT int64_t dynpoc_start(void) {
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
  // Without SYNC_CORE, a thread could run stale instructions after a
  // patch: Linux 4.16 and later have it.
  cr = membarrier_register();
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
  // Published before the watchdog thread starts, which reads it.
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

  long tid = dp_spawn_thread(watchdog_main, NULL, 64 << 10);
  if (tid < 0) {
    dp_log("dynpoc: clone: errno %d\n", (int)-tid);
    dp_munmap(p, sz);
    shm = NULL;
    dp_close(fd);
    return (int)tid;
  }
  return fd;
}
