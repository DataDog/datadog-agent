// libdynpoc.so: the in-process half of the userspace probe PoC.
//
// Loaded into a cgo (glibc) Go program with LD_PRELOAD, or with dlopen by
// code already running in the program (a tracer). dynpoc_start, which the
// constructor calls unless DYNPOC_NO_AUTOSTART=1, maps a shared-memory file
// (/dev/shm/dynpoc.<pid>) and starts a control thread that
// executes commands from the agent: allocate trampoline memory near program
// text, write trampolines, and patch program text while every other thread is
// stopped. The probe handler (dynpoc_handler_*) runs on the g0 stack of the
// thread that hit the probe, reached through the per-arch trampolines in
// tramp_*.S, and writes events to a ring in the shared memory.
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
// Probe hits the trampoline skipped, by reason: no g or m, not on the M's
// current goroutine or g0, too little g0 stack. Copied to the shm's stats.
HIDDEN uint64_t dynpoc_skips[3];
static uint64_t off_g_goid;
static uint64_t off_m_procid;
#if defined(__x86_64__)
// XSAVE components saved by the amd64 trampoline, and the area size.
HIDDEN uint64_t dynpoc_xsave_mask;
HIDDEN uint64_t dynpoc_xsave_size;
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

static int clobber_regs;

// The work of one DYNPOC_MODE_ARGS hit, run guarded. pending is the claimed
// ring slot while the event is being filled in, so that an aborted run can
// still publish it.
struct args_run {
  uint32_t id;
  struct dynpoc_probe *p;
  const uint64_t *abi, *fabi;
  uint64_t g;
  struct dynpoc_event *pending;
  uint64_t pending_pos;
};

// The sizes of the register arrays the handlers pass to args_hit.
#if defined(__x86_64__)
#define ABI_INT_REGS 9
#define ABI_FLOAT_REGS 15
#else
#define ABI_INT_REGS 16
#define ABI_FLOAT_REGS 16
#endif

static void emit_event(void *arg) {
  struct args_run *run = arg;
  uint32_t id = run->id;
  struct dynpoc_probe *p = run->p;
  const uint64_t *abi = run->abi, *fabi = run->fabi;
  uint64_t g = run->g;
  dn_test_misbehave();

  // Bounded MPSC queue (Vyukov): a slot is free for position pos when its
  // seq equals pos, and holds an event for the consumer when seq == pos+1.
  const uint64_t mask = DYNPOC_RING_SLOTS - 1;
  uint64_t pos = __atomic_load_n(&shm->ring_head, __ATOMIC_RELAXED);
  struct dynpoc_event *ev;
  for (;;) {
    ev = &shm->ring[pos & mask];
    uint64_t seq = __atomic_load_n(&ev->seq, __ATOMIC_ACQUIRE);
    int64_t dif = (int64_t)seq - (int64_t)pos;
    if (dif == 0) {
      if (__atomic_compare_exchange_n(&shm->ring_head, &pos, pos + 1, 1,
                                      __ATOMIC_RELAXED, __ATOMIC_RELAXED)) {
        break;
      }
    } else if (dif < 0) {
      __atomic_fetch_add(&shm->stat_dropped, 1, __ATOMIC_RELAXED);
      return;
    } else {
      pos = __atomic_load_n(&shm->ring_head, __ATOMIC_RELAXED);
    }
  }
  run->pending_pos = pos;
  run->pending = ev;
  dn_test_ring_fault();

  ev->probe_id = id;
  ev->tid = my_tid(g);
  ev->ts_ns = now_ns();
  ev->goid = g ? *(volatile uint64_t *)(g + off_g_goid) : 0;
  ev->flags = 0;
  ev->str_len = 0;
  uint32_t nargs = p->nargs;
  if (nargs > DYNPOC_MAX_ARGS) {
    nargs = DYNPOC_MAX_ARGS;
  }
  uint32_t nvals = 0;
  for (uint32_t i = 0; i < nargs; i++) {
    const struct dynpoc_arg *a = &p->args[i];
    // The agent writes the indexes: one out of range captures nothing
    // rather than reading past the arrays.
    uint32_t lim = a->kind == DYNPOC_ARG_FLOAT ? ABI_FLOAT_REGS : ABI_INT_REGS;
    if (a->reg0 >= lim ||
        (a->kind == DYNPOC_ARG_STRING && a->reg1 >= ABI_INT_REGS)) {
      continue;
    }
    switch (a->kind) {
    case DYNPOC_ARG_INT:
      ev->vals[nvals++] = abi[a->reg0];
      break;
    case DYNPOC_ARG_FLOAT:
      ev->vals[nvals++] = fabi[a->reg0];
      break;
    case DYNPOC_ARG_STRING: {
      uint64_t ptr = abi[a->reg0];
      uint64_t len = abi[a->reg1];
      ev->vals[nvals++] = len;
      uint64_t n = len;
      if (n > DYNPOC_STR_MAX) {
        n = DYNPOC_STR_MAX;
        ev->flags |= DYNPOC_EV_STR_TRUNC;
      }
      if (n > 0) {
        // The bpf_probe_read_user analogue: a faulting address yields an
        // error instead of a SIGSEGV.
        if (dynpoc_copy_user(ev->str, (const void *)ptr, n) != 0) {
          ev->flags |= DYNPOC_EV_STR_FAULT;
          __atomic_fetch_add(&shm->stat_read_errors, 1, __ATOMIC_RELAXED);
          n = 0;
        }
      }
      ev->str_len = (uint32_t)n;
      break;
    }
    default:
      break;
    }
  }
  ev->nvals = nvals;
  run->pending = NULL;
  __atomic_store_n(&ev->seq, pos + 1, __ATOMIC_RELEASE);
}

// Returns the probe if it is enabled in the given mode, counting the hit
// and choosing the test injection for it.
static struct dynpoc_probe *probe_hit(uint32_t id, uint32_t mode,
                                      uint32_t *inject) {
  uint32_t slot = id & ((1u << DYNPOC_PROBE_ID_BITS) - 1);
  uint32_t gen = id >> DYNPOC_PROBE_ID_BITS;
  if (slot >= DYNPOC_MAX_PROBES || gen > DYNPOC_PROBE_GEN_MASK) {
    return NULL;
  }
  struct dynpoc_probe *p = &shm->probes[slot];
  if (!__atomic_load_n(&p->enabled, __ATOMIC_ACQUIRE) || p->mode != mode ||
      (__atomic_load_n(&p->gen, __ATOMIC_ACQUIRE) & DYNPOC_PROBE_GEN_MASK) !=
          gen) {
    return NULL;
  }
  __atomic_fetch_add(&shm->stat_handler_calls, 1, __ATOMIC_RELAXED);
  uint64_t hit = __atomic_add_fetch(&p->hits, 1, __ATOMIC_RELAXED);
  *inject = 0;
  if (p->test_inject && p->test_every && hit % p->test_every == 0) {
    *inject = p->test_inject;
  }
  return p;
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

// The work of one DYNPOC_MODE_DYNINST hit, run guarded.
struct dyninst_run {
  struct dynpoc_probe *p;
  const uint64_t *in;
  const struct dn_store *st;
  uint32_t nst;
};

static void dyninst_body(void *arg) {
  struct dyninst_run *d = arg;
  dn_test_misbehave();
  dn_run(d->p->cookie, d->in, d->st, d->nst);
}

static void args_hit(uint32_t id, const uint64_t *abi, const uint64_t *fabi,
                     uint64_t g) {
  uint32_t inject;
  struct dynpoc_probe *p = probe_hit(id, DYNPOC_MODE_ARGS, &inject);
  if (!p) {
    return;
  }
  struct args_run a = {
      .id = id, .p = p, .abi = abi, .fabi = fabi, .g = g};
  if (run_guarded(p, my_tid(g), inject, emit_event, &a) == DN_RUN_ABORTED &&
      a.pending) {
    // The consumer waits for every slot in order, so the claimed one is
    // published, marked.
    a.pending->probe_id = id;
    a.pending->flags = DYNPOC_EV_ABORTED;
    a.pending->nvals = 0;
    a.pending->str_len = 0;
    __atomic_store_n(&a.pending->seq, a.pending_pos + 1, __ATOMIC_RELEASE);
  }
}

// Builds the overlay of the prologue's stores. fp and lr are the register
// values at the handler point, and gpr, if not null, the 29 general
// registers below them.
static uint32_t prologue_stores(const struct dynpoc_probe *p, uint64_t esp,
                                uint64_t fp, uint64_t lr, const uint64_t *gpr,
                                struct dn_store *out) {
  uint32_t n = p->nstores;
  if (n > DYNPOC_MAX_FX_STORES) {
    n = DYNPOC_MAX_FX_STORES;
  }
  for (uint32_t i = 0; i < n; i++) {
    uint32_t reg = p->stores[i].reg;
    out[i].addr = esp + (int64_t)p->stores[i].sp_off;
    if (reg == DYNPOC_FX_LR) {
      out[i].value = lr;
    } else if (reg >= DYNPOC_FX_GPR && reg < DYNPOC_FX_GPR + 29 && gpr) {
      out[i].value = gpr[reg - DYNPOC_FX_GPR];
    } else {
      out[i].value = fp;
    }
  }
  return n;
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

// xsave is the XSAVE area; the legacy region holds XMM i at 160 + 16*i.
HIDDEN void dynpoc_handler_amd64(struct dynpoc_regs_amd64 *r,
                                 const uint8_t *xsave) {
  const uint64_t *frame = (const uint64_t *)r->gsp;
  uint64_t abi[9] = {r->rax, r->rbx, r->rcx, r->rdi, r->rsi,
                     r->r8,  r->r9,  r->r10, r->r11};
  uint64_t fabi[15];
  uint32_t inject;
  struct dynpoc_probe *dp =
      probe_hit((uint32_t)frame[1], DYNPOC_MODE_DYNINST, &inject);
  if (dp) {
    // The stub's pushes sit below the entry SP; r12 and r13 were used as
    // scratch after the stub saved them.
    uint64_t esp = r->gsp + 40;
    struct dn_store st[DYNPOC_MAX_FX_STORES];
    uint32_t nst = prologue_stores(dp, esp, r->rbp, 0, 0 /* gpr */, st);
    uint64_t in[17] = {r->rax, r->rdx, r->rcx, r->rbx, r->rsi, r->rdi,
                       dp->fp_set ? esp + (int64_t)dp->fp_off : r->rbp,
                       esp + (int64_t)dp->sp_delta,
                       r->r8, r->r9, r->r10, r->r11, frame[3], frame[2],
                       r->r14, r->r15, dp->inject_pc};
    struct dyninst_run d = {.p = dp, .in = in, .st = st, .nst = nst};
    run_guarded(dp, my_tid(r->r14), inject, dyninst_body, &d);
    return;
  }
  for (int i = 0; i < 15; i++) {
    memcpy(&fabi[i], xsave + 160 + 16 * i, 8);
  }
  args_hit((uint32_t)frame[1], abi, fabi, r->r14);
  if (clobber_regs) {
    // Test mode: destroy the argument and vector registers, so that
    // anything the trampoline fails to restore shows up as a wrong result
    // in the program.
    __asm__ volatile("vzeroall\n"
                     "mov $0xdead, %%eax\n"
                     "mov %%rax, %%rcx\n"
                     "mov %%rax, %%rdx\n"
                     "mov %%rax, %%rsi\n"
                     "mov %%rax, %%rdi\n"
                     "mov %%rax, %%r8\n"
                     "mov %%rax, %%r9\n"
                     "mov %%rax, %%r10\n"
                     "mov %%rax, %%r11\n" ::
                         : "rax", "rcx", "rdx", "rsi", "rdi", "r8", "r9",
                           "r10", "r11", "xmm0", "xmm1", "xmm2", "xmm3",
                           "xmm4", "xmm5", "xmm6", "xmm7", "xmm8", "xmm9",
                           "xmm10", "xmm11", "xmm12", "xmm13", "xmm14",
                           "xmm15", "cc", "memory");
  }
}
#elif defined(__aarch64__)
struct dynpoc_regs_arm64 {
  uint64_t x[31];
  // Goroutine stack pointer after the per-probe stub's pushes:
  // [gsp]=x16, [gsp+8]=x17, [gsp+16]=x15, [gsp+32]=probe id,
  // [gsp+40]=resume address.
  uint64_t gsp;
  uint64_t nzcv, fpsr, fpcr, pad;
  __uint128_t q[32];
};

HIDDEN void dynpoc_handler_arm64(struct dynpoc_regs_arm64 *r) {
  const uint64_t *frame = (const uint64_t *)r->gsp;
  uint32_t inject;
  struct dynpoc_probe *dp =
      probe_hit((uint32_t)frame[4], DYNPOC_MODE_DYNINST, &inject);
  if (dp) {
    // The stub's 64 bytes sit below the entry SP; x15, x16 and x17 were
    // used as scratch after the stub saved them.
    uint64_t esp = r->gsp + 64;
    uint64_t in[33];
    for (int i = 0; i < 31; i++) {
      in[i] = r->x[i];
    }
    in[15] = frame[2];
    in[16] = frame[0];
    in[17] = frame[1];
    struct dn_store st[DYNPOC_MAX_FX_STORES];
    uint32_t nst = prologue_stores(dp, esp, r->x[29], r->x[30], in, st);
    if (dp->fp_set) {
      in[29] = esp + (int64_t)dp->fp_off;
    }
    in[31] = esp + (int64_t)dp->sp_delta;
    in[32] = dp->inject_pc;
    struct dyninst_run d = {.p = dp, .in = in, .st = st, .nst = nst};
    run_guarded(dp, my_tid(r->x[28]), inject, dyninst_body, &d);
    return;
  }
  uint64_t abi[16];
  for (int i = 0; i < 15; i++) {
    abi[i] = r->x[i];
  }
  abi[15] = frame[2]; // x15 was used as scratch before it was saved.
  uint64_t fabi[16];
  for (int i = 0; i < 16; i++) {
    fabi[i] = (uint64_t)r->q[i];
  }
  args_hit((uint32_t)frame[4], abi, fabi, r->x[28]);
  if (clobber_regs) {
    // Test mode: destroy the argument and vector registers, so that
    // anything the trampoline fails to restore shows up as a wrong result
    // in the program.
    __asm__ volatile(
        "mov x0, #0xdead\n"
        "mov x1, x0\n mov x2, x0\n mov x3, x0\n mov x4, x0\n"
        "mov x5, x0\n mov x6, x0\n mov x7, x0\n mov x8, x0\n"
        "mov x9, x0\n mov x10, x0\n mov x11, x0\n mov x12, x0\n"
        "mov x13, x0\n mov x14, x0\n mov x15, x0\n"
        "movi v0.16b, #0\n movi v1.16b, #0\n movi v2.16b, #0\n"
        "movi v3.16b, #0\n movi v4.16b, #0\n movi v5.16b, #0\n"
        "movi v6.16b, #0\n movi v7.16b, #0\n movi v8.16b, #0\n"
        "movi v9.16b, #0\n movi v10.16b, #0\n movi v11.16b, #0\n"
        "movi v12.16b, #0\n movi v13.16b, #0\n movi v14.16b, #0\n"
        "movi v15.16b, #0\n"
        "msr nzcv, xzr\n" ::
            : "x0", "x1", "x2", "x3", "x4", "x5", "x6", "x7", "x8", "x9",
              "x10", "x11", "x12", "x13", "x14", "x15", "v0", "v1", "v2",
              "v3", "v4", "v5", "v6", "v7", "v8", "v9", "v10", "v11", "v12",
              "v13", "v14", "v15", "cc", "memory");
  }
}
#endif

#if defined(__x86_64__)
static void cpuid2(uint32_t leaf, uint32_t sub, uint32_t r[4]) {
  __asm__ volatile("cpuid"
                   : "=a"(r[0]), "=b"(r[1]), "=c"(r[2]), "=d"(r[3])
                   : "a"(leaf), "c"(sub));
}

// Saves every component enabled in XCR0 except AMX tile state (bits 17
// and 18): the kernel arms XFD for tiles until a thread asks for them, and
// XRSTOR of an XFD-armed component faults.
static int xsave_init(void) {
  uint32_t r[4];
  cpuid2(1, 0, r);
  if (!(r[2] & (1u << 27))) { // OSXSAVE
    dp_log("dynpoc: XSAVE not enabled\n");
    return -ENOTSUP;
  }
  uint32_t lo, hi;
  __asm__ volatile("xgetbv" : "=a"(lo), "=d"(hi) : "c"(0));
  uint64_t mask = ((uint64_t)hi << 32 | lo) & ~((1ull << 17) | (1ull << 18));
  uint64_t size = 576; // Legacy area plus header.
  for (int i = 2; i < 63; i++) {
    if (!(mask & (1ull << i))) {
      continue;
    }
    cpuid2(0xd, (uint32_t)i, r);
    if (r[1] + r[0] > size) {
      size = r[1] + r[0];
    }
  }
  dynpoc_xsave_mask = mask;
  dynpoc_xsave_size = (size + 63) & ~63ull;
  return 0;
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

static int write_tramp(uint64_t addr, const uint8_t *data, uint32_t len) {
  for (int i = 0; i < ntramps; i++) {
    if (addr >= tramps[i].rx && addr + len <= tramps[i].rx + tramps[i].size) {
      memcpy((void *)(tramps[i].rw + (addr - tramps[i].rx)), data, len);
      dp_clear_cache((void *)addr, (void *)(addr + len));
      return 0;
    }
  }
  return -EFAULT;
}

// Returns trampoline space for size bytes within branch range of target.
// Stubs are carved out of the trampoline pages one after another and never
// reused, since a thread can still run an old probe's stub after its site
// was restored; sharing pages makes that cost 64 bytes or so per stub
// rather than a page.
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
  for (int i = 0; i < ntramps; i++) {
    uint64_t a = tramps[i].rx + tramps[i].used;
    if (tramps[i].used + want > tramps[i].size) {
      continue;
    }
    uint64_t lo = a < target ? a : target;
    uint64_t hi = a + want > target ? a + want : target;
    if (hi - lo <= range) {
      tramps[i].used += want;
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
// any other doubt fails the round. A thread that cannot take the signal at
// all (it blocks it, or it is stopped) fails the patch at once, rather than
// stopping the other threads for an ack timeout on every retry.
//
// A thread keeps its slot across rounds, so that a handler that is late for
// one round (it found its slot, then was descheduled past the round's
// timeout) can only write to its own slot. A slot is reused only for a
// thread id whose thread exited.

#define STW_MAX_THREADS 4096
#define STW_ACK_TIMEOUT_NS (100ull * 1000 * 1000)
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
  uint64_t pc;
  uint64_t sp;
};

static struct stw_slot stw_slots[STW_MAX_THREADS];
static uint32_t stw_nslots;
static uint64_t stw_gen;
static uint64_t stw_release;
// Low 32 bits of stw_release, the futex word stopped threads sleep on.
static uint32_t stw_release_word;
// Set from DYNPOC_NO_STW=1: patch without stopping other threads. Only for
// demonstrating that the stop-the-world protocol is needed.
static int stw_disabled;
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
// to ours, which on that second entry forwards to the handler ours replaced
// first, ending the loop.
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
  // Threads that are forwarding the signal to prev right now.
  int32_t fwd[CHAIN_FWD_SLOTS];
};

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

static void chain_forward(struct chain *c, int sig, siginfo_t *si,
                          void *ucv) {
  struct dp_sigaction *p = __atomic_load_n(&c->prev, __ATOMIC_ACQUIRE);
  if (p == &c->orig || !chain_has_prev_handler(p)) {
    chain_call(p, sig, si, ucv);
    return;
  }
  int32_t tid = (int32_t)dp_gettid();
  for (int i = 0; i < CHAIN_FWD_SLOTS; i++) {
    if (__atomic_load_n(&c->fwd[i], __ATOMIC_ACQUIRE) == tid) {
      chain_call(&c->orig, sig, si, ucv);
      return;
    }
  }
  int slot = -1;
  for (int i = 0; i < CHAIN_FWD_SLOTS && slot < 0; i++) {
    int32_t zero = 0;
    if (__atomic_compare_exchange_n(&c->fwd[i], &zero, tid, 0,
                                    __ATOMIC_ACQ_REL, __ATOMIC_RELAXED)) {
      slot = i;
    }
  }
  if (slot < 0) {
    // Too many threads at once to tell a loop: skip the newer handler.
    chain_call(&c->orig, sig, si, ucv);
    return;
  }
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
  r = dp_rt_sigaction(c->sig, &sa, NULL);
  if (r != 0) {
    return (int)r;
  }
  c->installed = 1;
  return 0;
}

static void stw_stop(void *ucv);
static void stw_handler(int sig, siginfo_t *si, void *ucv);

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
// that was installed before ours.
static struct chain stw_chain = {
    .sig = SIGURG,
    .handler = (void *)stw_handler,
    .prev = &stw_chain.buf[0],
};

// SIGURG is also the watchdog's signal (dn_watchdog): one that interrupted
// a run the watchdog asked to stop aborts it instead of reaching Go.
static void stw_handler(int sig, siginfo_t *si, void *ucv) {
  stw_stop(ucv);
  if (abort_run(sig, si, ucv, 1 /* watchdog */)) {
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
#if defined(__x86_64__)
  // An int3 line-probe site: the thread continues at the probe's stub, as
  // if a jmp had been there. The stub runs the displaced instruction and
  // jumps back after it.
  if (sig == SIGTRAP) {
    for (int i = 0; i < DYNPOC_MAX_PROBES + DYNPOC_MAX_RETIRED; i++) {
      uint64_t trap, stub;
      if (i < DYNPOC_MAX_PROBES) {
        struct dynpoc_probe *p = &shm->probes[i];
        trap = __atomic_load_n(&p->trap_pc, __ATOMIC_ACQUIRE);
        stub = p->trap_stub;
      } else {
        struct dynpoc_remap *m = &shm->retired[i - DYNPOC_MAX_PROBES];
        trap = __atomic_load_n(&m->trap_pc, __ATOMIC_ACQUIRE);
        stub = m->trap_stub;
      }
      if (trap != 0 && trap + 1 == *pc) {
        *pc = stub;
        __atomic_fetch_add(&shm->stat_trap_hits, 1, __ATOMIC_RELAXED);
        return;
      }
    }
  }
#endif
  if (sig == SIGSEGV || sig == SIGBUS || sig == SIGFPE) {
    for (int i = 0; i < DYNPOC_MAX_PROBES + DYNPOC_MAX_RETIRED; i++) {
      uint64_t reloc, orig, n;
      if (i < DYNPOC_MAX_PROBES) {
        struct dynpoc_probe *p = &shm->probes[i];
        reloc = __atomic_load_n(&p->reloc_pc, __ATOMIC_ACQUIRE);
        orig = p->orig_pc;
        n = p->reloc_len;
      } else {
        struct dynpoc_remap *m = &shm->retired[i - DYNPOC_MAX_PROBES];
        reloc = __atomic_load_n(&m->reloc_pc, __ATOMIC_ACQUIRE);
        orig = m->orig_pc;
        n = m->reloc_len;
      }
      if (reloc != 0 && *pc - reloc < n) {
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
  int tid = dp_gettid();
  uint32_t n = __atomic_load_n(&stw_nslots, __ATOMIC_ACQUIRE);
  struct stw_slot *s = NULL;
  for (uint32_t i = 0; i < n; i++) {
    if (__atomic_load_n(&stw_slots[i].tid, __ATOMIC_ACQUIRE) == tid &&
        !__atomic_load_n(&stw_slots[i].dead, __ATOMIC_ACQUIRE)) {
      s = &stw_slots[i];
      break;
    }
  }
  if (!s) {
    return;
  }
  ucontext_t *uc = ucv;
#if defined(__x86_64__)
  uint64_t pc = (uint64_t)uc->uc_mcontext.gregs[REG_RIP];
  uint64_t sp = (uint64_t)uc->uc_mcontext.gregs[REG_RSP];
#elif defined(__aarch64__)
  uint64_t pc = uc->uc_mcontext.pc;
  uint64_t sp = uc->uc_mcontext.sp;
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

// Signals the thread of slot s for the current round. Returns 0, or a
// negative errno that fails the round: only ESRCH shows that the thread
// exited.
static int stw_signal(struct stw_slot *s) {
  long r = dp_syscall(SYS_tgkill, self_pid, s->tid, stw_chain.sig);
  if (r == 0) {
    return 0;
  }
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
      if (free_slot) {
        // The slot's thread exited, so no handler of it can still write
        // to the slot.
        s = free_slot;
        __atomic_store_n(&s->tid, 0, __ATOMIC_RELEASE);
        s->acked = 0;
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

// What /proc/self/task/<tid>/status says about a thread that did not
// acknowledge a round.
enum task_state {
  TASK_RUNNABLE, // It may still acknowledge.
  TASK_EXITED,   // It exited (its entry is gone, or it is a zombie).
  TASK_BLOCKED,  // It cannot take the stop signal: it is stopped or blocks it.
};

static char task_status_buf[4096];

static enum task_state task_state(int tid) {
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
        return TASK_BLOCKED;
      }
    }
    line = *next ? next + 1 : next;
  }
  return TASK_RUNNABLE;
}

// Waits for every live slot to acknowledge gen. Returns 0, -ETIMEDOUT if a
// live thread did not respond in time, or -EBUSY if one cannot respond.
static int stw_wait_acks(uint64_t gen) {
  uint64_t deadline = now_ns() + STW_ACK_TIMEOUT_NS;
  for (uint32_t i = 0; i < stw_nslots; i++) {
    struct stw_slot *s = &stw_slots[i];
    while (!s->gone && __atomic_load_n(&s->acked, __ATOMIC_ACQUIRE) != gen) {
      if (now_ns() > deadline) {
        switch (task_state(s->tid)) {
        case TASK_EXITED:
          s->gone = 1;
          __atomic_store_n(&s->dead, 1, __ATOMIC_RELEASE);
          continue;
        case TASK_BLOCKED:
          __atomic_fetch_add(&shm->stat_stw_busy, 1, __ATOMIC_RELAXED);
          return -EBUSY;
        case TASK_RUNNABLE:
          return -ETIMEDOUT;
        }
      }
      dp_syscall(SYS_sched_yield, 0);
    }
  }
  return 0;
}

static uint64_t stw_scan_buf[512];

// Reports whether a word in the STW_SCAN_BYTES above a stopped thread's SP
// equals a PC strictly inside (lo, hi). No return address points into a
// patch region (it contains no call), so such a word is most likely the
// saved PC of a signal frame: a handler that runs on the thread's own stack
// (no SA_ONSTACK) or on an alternate stack that SS_AUTODISARM hides
// interrupted the region, and sigreturn would resume inside the new bytes.
// A word that only happens to match costs a retry.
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

static int stw_saved_pc_inside(uint64_t sp, uint64_t lo, uint64_t hi) {
  uint64_t a = sp & ~(uint64_t)7;
  uint64_t end = a + STW_SCAN_BYTES;
  while (a < end) {
    uint64_t chunk = sizeof(stw_scan_buf);
    uint64_t to_page = page_size - (a & (page_size - 1));
    if (chunk > to_page) {
      chunk = to_page;
    }
    if (dynpoc_copy_user(stw_scan_buf, (const void *)a, chunk) != 0) {
      return 0; // The end of the stack's mapping.
    }
    for (uint64_t i = 0; i < chunk / 8; i++) {
      if (stw_scan_buf[i] > lo && stw_scan_buf[i] < hi) {
        return 1;
      }
    }
    a += chunk;
  }
  return 0;
}

static int proc_mem_fd = -1;

// Writes program text once. The preferred path is /proc/self/mem: the kernel
// writes through a read-only private mapping (breaking copy-on-write), so
// the text never becomes writable. Kernels configured to refuse forced
// writes (proc_mem.force_override=never) fall back to mprotect. Returns 0 if
// every byte was written; the caller checks the live bytes either way.
static int write_text_once(uint64_t addr, const uint8_t *data, uint32_t len) {
  uint32_t done = 0;
  while (proc_mem_fd >= 0 && done < len) {
    long n = dp_syscall(SYS_pwrite64, proc_mem_fd, data + done, len - done,
                        addr + done);
    if (n <= 0) {
      break;
    }
    done += (uint32_t)n;
  }
  if (done == len) {
    dp_clear_cache((void *)addr, (void *)(addr + len));
    __atomic_fetch_add(&shm->stat_text_writes_procmem, 1, __ATOMIC_RELAXED);
    return 0;
  }
  __atomic_fetch_add(&shm->stat_text_writes_mprotect, 1, __ATOMIC_RELAXED);
  uint64_t lo = addr & ~(uint64_t)(page_size - 1);
  uint64_t hi = (addr + len + page_size - 1) & ~(uint64_t)(page_size - 1);
  long pr = dp_mprotect((void *)lo, hi - lo, PROT_READ | PROT_WRITE | PROT_EXEC);
  if (pr != 0) {
    return (int)pr;
  }
  volatile uint8_t *dst = (volatile uint8_t *)addr;
  for (uint32_t i = 0; i < len; i++) {
    dst[i] = data[i];
  }
  if (dp_mprotect((void *)lo, hi - lo, PROT_READ | PROT_EXEC) != 0) {
    // The bytes are live; the pages stay writable.
    __atomic_fetch_add(&shm->stat_text_rx_failures, 1, __ATOMIC_RELAXED);
  }
  dp_clear_cache((void *)addr, (void *)(addr + len));
  return 0;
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
         dynpoc_copy_user(live, (const void *)addr, len) == 0 &&
         memcmp(live, want, len) == 0;
}

static int write_text(uint64_t addr, const uint8_t *data, uint32_t len) {
  uint8_t before[DYNPOC_SITE_MAX_LEN];
  if (len > sizeof(before) ||
      dynpoc_copy_user(before, (const void *)addr, len) != 0) {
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

// Writes len bytes of data at addr with every other thread stopped where
// none of them is inside (lo, hi). If expect is not null, the live bytes
// must equal it (checked while the threads are stopped), or the patch fails
// with -ESTALE.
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

static int stw_patch(uint64_t addr, const uint8_t *data, uint32_t len,
                     uint64_t lo, uint64_t hi, const uint8_t *expect) {
  int fr = fault_chains_installed();
  if (fr) {
    return fr;
  }
  if (stw_disabled) {
    return write_text(addr, data, len);
  }
  uint64_t start = now_ns();
  for (int attempt = 0; attempt < 1000; attempt++) {
    int r = chain_install(&stw_chain);
    if (r) {
      return r;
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
        if (s->nested) {
          ok = 0;
          __atomic_fetch_add(&shm->stat_retry_nested, 1, __ATOMIC_RELAXED);
          break;
        }
        if (s->pc > lo && s->pc < hi) {
          ok = 0;
          __atomic_fetch_add(&shm->stat_retry_pc_inside, 1, __ATOMIC_RELAXED);
          break;
        }
        if (hi - lo > 1 && !in_runtime_code(s->pc) &&
            stw_saved_pc_inside(s->sp, lo, hi)) {
          ok = 0;
          __atomic_fetch_add(&shm->stat_retry_stack, 1, __ATOMIC_RELAXED);
          break;
        }
      }
    } else if (err == -ETIMEDOUT) {
      __atomic_fetch_add(&shm->stat_retry_timeout, 1, __ATOMIC_RELAXED);
    }
    int wr = 0;
    if (ok) {
      if (expect && !text_equals(addr, expect, len)) {
        __atomic_fetch_add(&shm->stat_text_stale, 1, __ATOMIC_RELAXED);
        wr = -ESTALE;
      } else {
        wr = write_text(addr, data, len);
      }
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
    if (ok) {
      return wr;
    }
    if (err && err != -ETIMEDOUT) {
      return err;
    }
    __atomic_fetch_add(&shm->stat_stw_retries, 1, __ATOMIC_RELAXED);
    if (now_ns() - start > STW_PATCH_DEADLINE_NS) {
      break;
    }
    dp_sleep_ns(200 * 1000);
  }
  return -EAGAIN;
}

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

// Patches program text and records the site with the bytes it replaced,
// so that the runtime can restore it without the agent. A patch that
// writes a site's original bytes back makes it inactive. lo and hi bound
// the region no thread may be inside while the bytes change.
static int patch_site(uint64_t addr, const uint8_t *data, uint32_t len,
                      uint64_t lo, uint64_t hi, const uint8_t *expect) {
  if (len == 0 || len > DYNPOC_SITE_MAX_LEN || lo > addr ||
      addr + len > hi || hi - lo > (1u << 20)) {
    return -EINVAL;
  }
  if (!in_program_text(lo, hi)) {
    return -EFAULT;
  }
  struct dynpoc_site *s = NULL;
  for (uint32_t i = 0; i < nsites; i++) {
    struct dynpoc_site *t = &sites[i];
    if (t->addr == addr && t->active) {
      s = t;
    } else if (t->active && addr < t->addr + t->len && t->addr < addr + len) {
      return -EBUSY; // Overlaps another live patch.
    }
  }
  // The address comes from the agent: read it with a guarded copy, so that
  // a bad one fails the command instead of faulting. Only this thread
  // writes program text, so what it reads stays live. The bytes may already
  // be the new ones: say, a site the lease expiry restored before the agent
  // restores it.
  uint8_t live[DYNPOC_SITE_MAX_LEN];
  if (fault_chains_installed() != 0 ||
      dynpoc_copy_user(live, (const void *)addr, len) != 0) {
    return -EFAULT;
  }
  if (memcmp(live, data, len) == 0) {
    if (s && len == s->len && memcmp(data, s->orig, len) == 0) {
      s->active = 0;
      publish_site((uint32_t)(s - sites));
    }
    return 0;
  }
  if (s && len != s->len) {
    return -EINVAL;
  }
  if (!s) {
    // Take the entry of a restored site, or a new one.
    for (uint32_t i = 0; i < nsites && !s; i++) {
      if (!sites[i].active) {
        s = &sites[i];
      }
    }
    if (!s) {
      if (nsites == DYNPOC_MAX_SITES) {
        return -ENOSPC;
      }
      s = &sites[nsites++];
    }
    s->active = 0;
    s->addr = addr;
    s->len = len;
    s->lo = lo;
    s->hi = hi;
    memcpy(s->orig, live, len);
  }
  int r = stw_patch(addr, data, len, lo, hi, expect);
  if (r) {
    return r;
  }
  s->active = memcmp(data, s->orig, len) != 0;
  publish_site((uint32_t)(s - sites));
  return 0;
}

// reset_all gives up on the sites left after this long; the control thread
// retries them (housekeeping).
#define RESET_DEADLINE_NS (5000ull * 1000 * 1000)
static int reset_pending;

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
  if (stw_chain.installed) {
    uint64_t budget = shm->run_budget_ns ? shm->run_budget_ns
                                         : DEFAULT_RUN_BUDGET_NS;
    int n = dn_watchdog(now, budget, stw_chain.sig);
    if (n) {
      __atomic_fetch_add(&shm->stat_watchdog_signals, (uint64_t)n,
                         __ATOMIC_RELAXED);
    }
  }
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
  dp_log("dynpoc: no agent heartbeat for %llums: removing probes\n",
         (unsigned long long)((now - hb_time) / 1000000));
  __atomic_fetch_add(&shm->stat_lease_expiries, 1, __ATOMIC_RELAXED);
  __atomic_store_n(&shm->lease_ns, 0, __ATOMIC_RELEASE);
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
    off_g_goid = shm->off_g_goid;
    off_m_procid = shm->off_m_procid;
    __atomic_thread_fence(__ATOMIC_SEQ_CST);
    return 0;
  case DYNPOC_OP_ALLOC_NEAR:
    return alloc_near(c->addr, c->arg, result_addr);
  case DYNPOC_OP_WRITE:
    if (c->len > DYNPOC_CMD_DATA) {
      return -EINVAL;
    }
    return write_tramp(c->addr, c->data, c->len);
  case DYNPOC_OP_PATCH: {
    // With DYNPOC_PATCH_EXPECT in arg, data holds the new bytes followed by
    // as many bytes that must be live.
    int expect = (c->arg & DYNPOC_PATCH_EXPECT) != 0;
    uint32_t len = expect ? c->len / 2 : c->len;
    if ((expect && c->len % 2 != 0) || len > DYNPOC_SITE_MAX_LEN) {
      return -EINVAL;
    }
    return patch_site(c->addr, c->data, len, c->lo, c->hi,
                      expect ? c->data + len : NULL);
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
    return reset_all(result_addr);
  default:
    return -ENOSYS;
  }
}

// The control thread starts with every signal blocked (dp_spawn_thread):
// process-directed signals (and Go's handlers for them) go to other
// threads, and this thread must not be interrupted while others are
// stopped.
static void control_main(void *arg) {
  (void)arg;
  control_tid = dp_gettid();
  // Guarded copies (dynpoc_copy_user) on this thread rely on the fault
  // handler, and the kernel kills the process for a synchronous fault in a
  // thread that blocks the signal.
  uint64_t faults = (1ull << (SIGSEGV - 1)) | (1ull << (SIGBUS - 1));
  dp_syscall(SYS_rt_sigprocmask, SIG_UNBLOCK, &faults, NULL, 8);
  __atomic_store_n(&shm->ready, 1, __ATOMIC_RELEASE);
  uint64_t done = 0;
  for (;;) {
    housekeeping();
    uint64_t seq = __atomic_load_n(&shm->cmd_seq, __ATOMIC_ACQUIRE);
    if (seq == done) {
      dp_sleep_ns(50 * 1000);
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
    if (cmd.op == DYNPOC_OP_PATCH && r == 0) {
      reset_pending = 0;
    }
    shm->result = r;
    shm->result_addr = addr;
    __atomic_store_n(&shm->ack_seq, seq, __ATOMIC_RELEASE);
    done = seq;
    if (r < 0) {
      dp_log("dynpoc: op %u failed: errno %d\n", cmd.op, (int)-r);
    }
  }
}

static char shm_path[64];

// dynpoc_shm_path returns the path of the shared-memory file, or NULL before
// dynpoc_start succeeds. A tracer reports it to the agent.
__attribute__((visibility("default"))) const char *dynpoc_shm_path(void) {
  return shm ? shm_path : NULL;
}

static int start_locked(void);

// dynpoc_start starts the runtime: it creates the shared memory and the
// control thread. It returns 0, or a negative errno. Calling it again after
// it succeeded does nothing; calling it again after a failure retries.
__attribute__((visibility("default"))) int dynpoc_start(void) {
  static int lock, started;
  while (__atomic_exchange_n(&lock, 1, __ATOMIC_ACQUIRE)) {
    dp_sleep_ns(100 * 1000);
  }
  int r = 0;
  if (!started) {
    r = start_locked();
    started = r == 0;
  }
  __atomic_store_n(&lock, 0, __ATOMIC_RELEASE);
  return r;
}

__attribute__((constructor)) static void dynpoc_init(void) {
  dp_init();
  const char *no = dp_getenv("DYNPOC_NO_AUTOSTART");
  if (no && no[0] == '1') {
    return;
  }
  dynpoc_start();
}

static void unlink_shm(void) {
  dp_syscall(SYS_unlinkat, AT_FDCWD, shm_path, 0);
}

static int start_locked(void) {
  dp_init();
  self_pid = dp_getpid();
  const char *nostw = dp_getenv("DYNPOC_NO_STW");
  stw_disabled = nostw && nostw[0] == '1';
  if (proc_mem_fd < 0) {
    proc_mem_fd = (int)dp_open("/proc/self/mem", O_RDWR | O_CLOEXEC, 0);
  }
  const char *clob = dp_getenv("DYNPOC_CLOBBER");
  clobber_regs = clob && clob[0] == '1';
  page_size = dp_page_size;
  int cr = check_shadow_stack();
#if defined(__x86_64__)
  if (cr == 0) {
    cr = xsave_init();
  }
#endif
  if (cr != 0) {
    return cr;
  }
  dp_snprintf(shm_path, sizeof(shm_path), "/dev/shm/dynpoc.%d", (int)self_pid);
  // A file left by an earlier process with this pid is replaced. One that
  // cannot be removed (another user's, in the sticky /dev/shm) makes the
  // exclusive create fail, as does a symlink planted at the path: neither is
  // opened.
  unlink_shm();
  int fd = (int)dp_open(shm_path,
                        O_RDWR | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC,
                        0600);
  if (fd < 0) {
    dp_log("dynpoc: open %s: errno %d\n", shm_path, -fd);
    return fd;
  }
  size_t sz = sizeof(struct dynpoc_shm);
  long r = dp_syscall(SYS_ftruncate, fd, sz);
  if (r != 0) {
    dp_log("dynpoc: ftruncate: errno %d\n", (int)-r);
    dp_close(fd);
    unlink_shm();
    return (int)r;
  }
  void *p = dp_mmap(NULL, sz, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
  dp_close(fd);
  if (dp_mmap_failed(p)) {
    dp_log("dynpoc: mmap: errno %d\n", (int)-(long)p);
    unlink_shm();
    return (int)(long)p;
  }
  struct dynpoc_shm *s = p;
  for (uint64_t i = 0; i < DYNPOC_RING_SLOTS; i++) {
    s->ring[i].seq = i;
  }
  // Published before the control thread starts, which reads it.
  shm = s;
  shm->pid = (uint64_t)self_pid;
  shm->shm_size = sz;
  shm->ring_offset = __builtin_offsetof(struct dynpoc_shm, ring);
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
    unlink_shm();
    return (int)tid;
  }
  return 0;
}
