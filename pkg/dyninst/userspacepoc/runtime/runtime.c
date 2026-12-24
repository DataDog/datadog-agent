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
// offsets the agent provides.

#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/uio.h>
#include <time.h>
#include <linux/futex.h>
#include <ucontext.h>
#include <unistd.h>

#include "dynpoc.h"
#include "../native/native.h"

#ifndef MAP_FIXED_NOREPLACE
#define MAP_FIXED_NOREPLACE 0x100000
#endif

#define HIDDEN __attribute__((visibility("hidden")))

// Offsets read by the trampoline bodies in tramp_*.S.
HIDDEN uint64_t dynpoc_off_g_m;
HIDDEN uint64_t dynpoc_off_m_g0;
HIDDEN uint64_t dynpoc_off_g_sched_sp;
HIDDEN uint64_t dynpoc_off_g_stack_hi;
static uint64_t off_g_goid;
#if defined(__x86_64__)
// XSAVE components saved by the amd64 trampoline, and the area size.
HIDDEN uint64_t dynpoc_xsave_mask;
HIDDEN uint64_t dynpoc_xsave_size;
#endif

static struct dynpoc_shm *shm;
static pid_t self_pid;
static pid_t control_tid;
static long page_size;

static __thread int cached_tid __attribute__((tls_model("initial-exec")));

static inline int my_tid(void) {
  if (cached_tid == 0) {
    cached_tid = (int)syscall(SYS_gettid);
  }
  return cached_tid;
}

static inline uint64_t now_ns(void) {
  struct timespec ts;
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return (uint64_t)ts.tv_sec * 1000000000ull + (uint64_t)ts.tv_nsec;
}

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

static void emit_event(uint32_t id, const uint64_t *abi, const uint64_t *fabi,
                       uint64_t g) {
  if (id >= DYNPOC_MAX_PROBES) {
    return;
  }
  struct dynpoc_probe *p = &shm->probes[id];
  if (!__atomic_load_n(&p->enabled, __ATOMIC_ACQUIRE)) {
    return;
  }
  __atomic_fetch_add(&shm->stat_handler_calls, 1, __ATOMIC_RELAXED);
  __atomic_fetch_add(&p->hits, 1, __ATOMIC_RELAXED);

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

  ev->probe_id = id;
  ev->tid = (uint32_t)my_tid();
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
        struct iovec local = {.iov_base = ev->str, .iov_len = n};
        struct iovec remote = {.iov_base = (void *)ptr, .iov_len = n};
        long r = syscall(SYS_process_vm_readv, self_pid, &local, 1, &remote, 1,
                         0);
        if (r != (long)n) {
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
  __atomic_store_n(&ev->seq, pos + 1, __ATOMIC_RELEASE);
}

// Returns the probe if it is enabled in dyninst mode, counting the hit.
static struct dynpoc_probe *dyninst_probe(uint32_t id) {
  if (id >= DYNPOC_MAX_PROBES) {
    return NULL;
  }
  struct dynpoc_probe *p = &shm->probes[id];
  if (p->mode != DYNPOC_MODE_DYNINST ||
      !__atomic_load_n(&p->enabled, __ATOMIC_ACQUIRE)) {
    return NULL;
  }
  __atomic_fetch_add(&shm->stat_handler_calls, 1, __ATOMIC_RELAXED);
  __atomic_fetch_add(&p->hits, 1, __ATOMIC_RELAXED);
  return p;
}

// Builds the overlay of the prologue's stores. fp and lr are the register
// values at the handler point.
static uint32_t prologue_stores(const struct dynpoc_probe *p, uint64_t esp,
                                uint64_t fp, uint64_t lr,
                                struct dn_store *out) {
  uint32_t n = p->nstores;
  if (n > DYNPOC_MAX_FX_STORES) {
    n = DYNPOC_MAX_FX_STORES;
  }
  for (uint32_t i = 0; i < n; i++) {
    out[i].addr = esp + (int64_t)p->stores[i].sp_off;
    out[i].value = p->stores[i].reg == DYNPOC_FX_LR ? lr : fp;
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
  int saved_errno = errno;
  const uint64_t *frame = (const uint64_t *)r->gsp;
  uint64_t abi[9] = {r->rax, r->rbx, r->rcx, r->rdi, r->rsi,
                     r->r8,  r->r9,  r->r10, r->r11};
  uint64_t fabi[15];
  struct dynpoc_probe *dp = dyninst_probe((uint32_t)frame[1]);
  if (dp) {
    // The stub's pushes sit below the entry SP; r12 and r13 were used as
    // scratch after the stub saved them.
    uint64_t esp = r->gsp + 40;
    struct dn_store st[DYNPOC_MAX_FX_STORES];
    uint32_t nst = prologue_stores(dp, esp, r->rbp, 0, st);
    uint64_t in[17] = {r->rax, r->rdx, r->rcx, r->rbx, r->rsi, r->rdi,
                       dp->fp_set ? esp + (int64_t)dp->fp_off : r->rbp,
                       esp + (int64_t)dp->sp_delta,
                       r->r8, r->r9, r->r10, r->r11, frame[3], frame[2],
                       r->r14, r->r15, dp->inject_pc};
    dn_run(dp->cookie, in, st, nst);
    errno = saved_errno;
    return;
  }
  for (int i = 0; i < 15; i++) {
    memcpy(&fabi[i], xsave + 160 + 16 * i, 8);
  }
  emit_event((uint32_t)frame[1], abi, fabi, r->r14);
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
  errno = saved_errno;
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
  int saved_errno = errno;
  const uint64_t *frame = (const uint64_t *)r->gsp;
  struct dynpoc_probe *dp = dyninst_probe((uint32_t)frame[4]);
  if (dp) {
    // The stub's 48 bytes sit below the entry SP; x15, x16 and x17 were
    // used as scratch after the stub saved them.
    uint64_t esp = r->gsp + 48;
    struct dn_store st[DYNPOC_MAX_FX_STORES];
    uint32_t nst = prologue_stores(dp, esp, r->x[29], r->x[30], st);
    uint64_t in[33];
    for (int i = 0; i < 31; i++) {
      in[i] = r->x[i];
    }
    in[15] = frame[2];
    in[16] = frame[0];
    in[17] = frame[1];
    if (dp->fp_set) {
      in[29] = esp + (int64_t)dp->fp_off;
    }
    in[31] = esp + (int64_t)dp->sp_delta;
    in[32] = dp->inject_pc;
    dn_run(dp->cookie, in, st, nst);
    errno = saved_errno;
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
  emit_event((uint32_t)frame[4], abi, fabi, r->x[28]);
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
  errno = saved_errno;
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
static void xsave_init(void) {
  uint32_t r[4];
  cpuid2(1, 0, r);
  if (!(r[2] & (1u << 27))) { // OSXSAVE
    fprintf(stderr, "dynpoc: XSAVE not enabled\n");
    abort();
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
}
#endif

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
} tramps[MAX_TRAMP_PAGES];
static int ntramps;

static int memfd_exec(void) {
  // vm.memfd_noexec may require MFD_EXEC for an executable memfd; kernels
  // older than 6.3 reject the flag.
  int fd = (int)syscall(SYS_memfd_create, "dynpoc-tramp",
                        MFD_CLOEXEC | MFD_EXEC);
  if (fd < 0 && errno == EINVAL) {
    fd = (int)syscall(SYS_memfd_create, "dynpoc-tramp", MFD_CLOEXEC);
  }
  return fd;
}

static int map_tramp(uint64_t at, uint64_t size) {
  if (ntramps == MAX_TRAMP_PAGES) {
    return -ENOSPC;
  }
  uint64_t rw = 0;
  int fd = memfd_exec();
  if (fd >= 0 && ftruncate(fd, (off_t)size) == 0) {
    void *x = mmap((void *)at, size, PROT_READ | PROT_EXEC,
                   MAP_SHARED | MAP_FIXED_NOREPLACE, fd, 0);
    if (x != MAP_FAILED && (uint64_t)x != at) {
      munmap(x, size);
      x = MAP_FAILED;
    }
    if (x != MAP_FAILED) {
      void *w = mmap(NULL, size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
      if (w != MAP_FAILED) {
        rw = (uint64_t)w;
      } else {
        munmap(x, size);
      }
    }
  }
  if (fd >= 0) {
    close(fd);
  }
  if (rw) {
    __atomic_fetch_add(&shm->stat_tramp_dual_mapped, 1, __ATOMIC_RELAXED);
  } else {
    void *p = mmap((void *)at, size, PROT_READ | PROT_WRITE | PROT_EXEC,
                   MAP_PRIVATE | MAP_ANONYMOUS | MAP_FIXED_NOREPLACE, -1, 0);
    if (p == MAP_FAILED) {
      return -errno;
    }
    if ((uint64_t)p != at) {
      munmap(p, size);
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
      __builtin___clear_cache((char *)addr, (char *)addr + len);
      return 0;
    }
  }
  return -EFAULT;
}

static int alloc_near(uint64_t target, uint64_t size, uint64_t *out) {
#if defined(__x86_64__)
  const uint64_t range = (1ull << 31) - (16ull << 20);
#else
  const uint64_t range = (128ull << 20) - (1ull << 20);
#endif
  size = (size + page_size - 1) & ~(uint64_t)(page_size - 1);
  FILE *f = fopen("/proc/self/maps", "r");
  if (!f) {
    return -errno;
  }
  uint64_t prev_end = 0x10000;
  uint64_t best = 0, best_dist = UINT64_MAX;
  char line[512];
  for (;;) {
    uint64_t start, end;
    int last = fgets(line, sizeof(line), f) == NULL;
    if (last) {
      start = 1ull << 47;
      end = start;
    } else if (sscanf(line, "%lx-%lx", &start, &end) != 2) {
      continue;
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
  fclose(f);
  if (best == 0 || best_dist + size > range) {
    return -ENOSPC;
  }
  int r = map_tramp(best, size);
  if (r == 0) {
    *out = best;
  }
  return r;
}

// ---------------------------------------------------------------------------
// Stop-the-world text patching.
//
// The control thread signals every other thread with STW_SIG. Each handler
// records the interrupted PC and whether it interrupted another signal
// handler (its SP was on the alternate signal stack), acknowledges, and spins
// until released. Between ack and release the control thread must not call
// anything that can take a lock another thread might hold (no malloc, no
// stdio), so thread enumeration uses getdents64 on a static buffer.

#define STW_MAX_THREADS 4096
#define STW_ACK_TIMEOUT_NS (200ull * 1000 * 1000)

struct stw_slot {
  int32_t tid;
  int32_t gone;
  uint64_t acked; // Generation acknowledged.
  uint64_t pc;
  uint64_t sp;
  uint32_t nested;
  uint32_t pad;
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
static const int stw_sig = SIGURG;
static int stw_installed;
static char stw_dirbuf[65536];

static struct sigaction stw_prev_buf[2];
static struct sigaction *stw_prev = &stw_prev_buf[0];

static void stw_forward(int sig, siginfo_t *si, void *ucv) {
  struct sigaction *p = __atomic_load_n(&stw_prev, __ATOMIC_ACQUIRE);
  if (p->sa_flags & SA_SIGINFO) {
    if (p->sa_sigaction) {
      p->sa_sigaction(sig, si, ucv);
    }
  } else if (p->sa_handler != SIG_DFL && p->sa_handler != SIG_IGN) {
    p->sa_handler(sig);
  }
}

static void stw_stop(void *ucv);

static void stw_handler(int sig, siginfo_t *si, void *ucv) {
  int saved_errno = errno;
  stw_stop(ucv);
  errno = saved_errno;
  stw_forward(sig, si, ucv);
}

static void stw_stop(void *ucv) {
  uint64_t gen = __atomic_load_n(&stw_gen, __ATOMIC_ACQUIRE);
  if (__atomic_load_n(&stw_release, __ATOMIC_ACQUIRE) >= gen) {
    return;
  }
  int tid = (int)syscall(SYS_gettid);
  uint32_t n = __atomic_load_n(&stw_nslots, __ATOMIC_ACQUIRE);
  struct stw_slot *s = NULL;
  for (uint32_t i = 0; i < n; i++) {
    if (stw_slots[i].tid == tid) {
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
  if (sigaltstack(NULL, &ss) == 0 && !(ss.ss_flags & SS_DISABLE)) {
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
    syscall(SYS_futex, &stw_release_word, FUTEX_WAIT_PRIVATE,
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

// The stop signal is SIGURG, chained to the Go runtime's handler. Go
// uses SIGURG for async preemption and never blocks it (blockableSig), not
// even in the thread os/signal keeps with every other signal blocked, and its
// handler tolerates spurious SIGURGs. Every delivery runs the stop logic
// (which ignores signals outside a round) and is then passed to the handler
// that was installed before ours.

static int stw_install(void) {
  struct sigaction cur;
  if (sigaction(stw_sig, NULL, &cur) != 0) {
    return -errno;
  }
  if ((cur.sa_flags & SA_SIGINFO) && cur.sa_sigaction == stw_handler) {
    return 0;
  }
  // Not installed yet, or someone (signal.Reset, a C library) replaced
  // ours since; chain to whatever is there now.
  if (stw_installed) {
    __atomic_fetch_add(&shm->stat_sig_reinstalls, 1, __ATOMIC_RELAXED);
  }
  // Handlers may be reading the previous value: publish a copy.
  struct sigaction *next =
      stw_prev == &stw_prev_buf[0] ? &stw_prev_buf[1] : &stw_prev_buf[0];
  *next = cur;
  __atomic_store_n(&stw_prev, next, __ATOMIC_RELEASE);
  struct sigaction sa;
  memset(&sa, 0, sizeof(sa));
  sa.sa_sigaction = stw_handler;
  sa.sa_flags = SA_SIGINFO | SA_ONSTACK | SA_RESTART;
  sigfillset(&sa.sa_mask);
  __atomic_thread_fence(__ATOMIC_SEQ_CST);
  if (sigaction(stw_sig, &sa, NULL) != 0) {
    return -errno;
  }
  stw_installed = 1;
  return 0;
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

// Adds threads not yet in stw_slots and signals them. Returns the number of
// new threads, or a negative errno.
static int stw_add_new_threads(void) {
  int fd = (int)syscall(SYS_openat, AT_FDCWD, "/proc/self/task",
                        O_RDONLY | O_DIRECTORY | O_CLOEXEC);
  if (fd < 0) {
    return -errno;
  }
  int added = 0;
  for (;;) {
    long n = syscall(SYS_getdents64, fd, stw_dirbuf, sizeof(stw_dirbuf));
    if (n < 0) {
      int e = errno;
      syscall(SYS_close, fd);
      return -e;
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
      int known = 0;
      for (uint32_t i = 0; i < ns; i++) {
        if (stw_slots[i].tid == tid) {
          known = 1;
          break;
        }
      }
      if (known) {
        continue;
      }
      if (ns == STW_MAX_THREADS) {
        syscall(SYS_close, fd);
        return -E2BIG;
      }
      struct stw_slot *s = &stw_slots[ns];
      memset(s, 0, sizeof(*s));
      s->tid = tid;
      __atomic_store_n(&stw_nslots, ns + 1, __ATOMIC_RELEASE);
      if (syscall(SYS_tgkill, self_pid, tid, stw_sig) != 0) {
        s->gone = 1;
      }
      added++;
    }
  }
  syscall(SYS_close, fd);
  return added;
}

static int task_exists(int tid) {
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
  path[l] = 0;
  return syscall(SYS_faccessat, AT_FDCWD, path, F_OK, 0) == 0;
}

// Waits for every live slot to acknowledge gen. Returns 0, or -ETIMEDOUT if
// a live thread did not respond in time.
static int stw_wait_acks(uint64_t gen) {
  uint64_t deadline = now_ns() + STW_ACK_TIMEOUT_NS;
  for (uint32_t i = 0; i < stw_nslots; i++) {
    struct stw_slot *s = &stw_slots[i];
    while (!s->gone && __atomic_load_n(&s->acked, __ATOMIC_ACQUIRE) != gen) {
      if (now_ns() > deadline) {
        if (!task_exists(s->tid)) {
          s->gone = 1;
          break;
        }
        return -ETIMEDOUT;
      }
      syscall(SYS_sched_yield);
    }
  }
  return 0;
}

static int proc_mem_fd = -1;

// Writes program text. The preferred path is /proc/self/mem: the kernel
// writes through a read-only private mapping (breaking copy-on-write), so
// the text never becomes writable. Kernels configured to refuse forced
// writes (proc_mem.force_override=never) fall back to mprotect.
static int write_text(uint64_t addr, const uint8_t *data, uint32_t len) {
  if (proc_mem_fd >= 0 &&
      syscall(SYS_pwrite64, proc_mem_fd, data, (size_t)len, (off_t)addr) ==
          (long)len) {
    __builtin___clear_cache((char *)addr, (char *)addr + len);
    __atomic_fetch_add(&shm->stat_text_writes_procmem, 1, __ATOMIC_RELAXED);
    return 0;
  }
  __atomic_fetch_add(&shm->stat_text_writes_mprotect, 1, __ATOMIC_RELAXED);
  uint64_t lo = addr & ~(uint64_t)(page_size - 1);
  uint64_t hi = (addr + len + page_size - 1) & ~(uint64_t)(page_size - 1);
  if (mprotect((void *)lo, hi - lo, PROT_READ | PROT_WRITE | PROT_EXEC) != 0) {
    return -errno;
  }
  volatile uint8_t *dst = (volatile uint8_t *)addr;
  for (uint32_t i = 0; i < len; i++) {
    dst[i] = data[i];
  }
  int ret = 0;
  if (mprotect((void *)lo, hi - lo, PROT_READ | PROT_EXEC) != 0) {
    ret = -errno;
  }
  __builtin___clear_cache((char *)addr, (char *)addr + len);
  return ret;
}

static int stw_patch(uint64_t addr, const uint8_t *data, uint32_t len,
                     uint64_t lo, uint64_t hi) {
  if (stw_disabled) {
    return write_text(addr, data, len);
  }
  for (int attempt = 0; attempt < 1000; attempt++) {
    int r = stw_install();
    if (r) {
      return r;
    }
    uint64_t t0 = now_ns();
    stw_nslots = 0;
    uint64_t gen = __atomic_add_fetch(&stw_gen, 1, __ATOMIC_ACQ_REL);
    __atomic_fetch_add(&shm->stat_stw_rounds, 1, __ATOMIC_RELAXED);
    int err = 0;
    // Threads created by threads that were still running when the task
    // directory was read show up in a later read. Stopped threads cannot
    // create threads, so the set is complete once a read finds none.
    for (;;) {
      int added = stw_add_new_threads();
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
      }
    } else if (err == -ETIMEDOUT) {
      __atomic_fetch_add(&shm->stat_retry_timeout, 1, __ATOMIC_RELAXED);
    }
    int wr = 0;
    if (ok) {
      wr = write_text(addr, data, len);
    }
    __atomic_store_n(&stw_release, gen, __ATOMIC_RELEASE);
    __atomic_store_n(&stw_release_word, (uint32_t)gen, __ATOMIC_RELEASE);
    syscall(SYS_futex, &stw_release_word, FUTEX_WAKE_PRIVATE, INT32_MAX, NULL,
            NULL, 0);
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
    struct timespec ts = {0, 200 * 1000};
    nanosleep(&ts, NULL);
  }
  return -EAGAIN;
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
    off_g_goid = shm->off_g_goid;
    __atomic_thread_fence(__ATOMIC_SEQ_CST);
    return 0;
  case DYNPOC_OP_ALLOC_NEAR:
    return alloc_near(c->addr, c->arg, result_addr);
  case DYNPOC_OP_WRITE:
    if (c->len > DYNPOC_CMD_DATA) {
      return -EINVAL;
    }
    return write_tramp(c->addr, c->data, c->len);
  case DYNPOC_OP_PATCH:
    if (c->len > DYNPOC_CMD_DATA) {
      return -EINVAL;
    }
    return stw_patch(c->addr, c->data, c->len, c->lo, c->hi);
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
  default:
    return -ENOSYS;
  }
}

static void *control_main(void *arg) {
  (void)arg;
  control_tid = (pid_t)syscall(SYS_gettid);
  // Process-directed signals (and Go's handlers for them) go to other
  // threads; this thread must not be interrupted while others are stopped.
  sigset_t all;
  sigfillset(&all);
  pthread_sigmask(SIG_BLOCK, &all, NULL);
  __atomic_store_n(&shm->ready, 1, __ATOMIC_RELEASE);
  uint64_t done = 0;
  for (;;) {
    uint64_t seq = __atomic_load_n(&shm->cmd_seq, __ATOMIC_ACQUIRE);
    if (seq == done) {
      struct timespec ts = {0, 50 * 1000};
      nanosleep(&ts, NULL);
      continue;
    }
    uint64_t addr = 0;
    int64_t r = do_cmd(&shm->cmd, &addr);
    shm->result = r;
    shm->result_addr = addr;
    __atomic_store_n(&shm->ack_seq, seq, __ATOMIC_RELEASE);
    done = seq;
    if (r < 0) {
      fprintf(stderr, "dynpoc: op %u failed: %s\n", shm->cmd.op,
              strerror((int)-r));
    }
  }
  return NULL;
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
  static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;
  static int started;
  pthread_mutex_lock(&mu);
  int r = 0;
  if (!started) {
    r = start_locked();
    started = r == 0;
  }
  pthread_mutex_unlock(&mu);
  return r;
}

__attribute__((constructor)) static void dynpoc_init(void) {
  const char *no = getenv("DYNPOC_NO_AUTOSTART");
  if (no && no[0] == '1') {
    return;
  }
  dynpoc_start();
}

static int start_locked(void) {
  self_pid = getpid();
  const char *nostw = getenv("DYNPOC_NO_STW");
  stw_disabled = nostw && nostw[0] == '1';
  proc_mem_fd = open("/proc/self/mem", O_RDWR | O_CLOEXEC);
  const char *clob = getenv("DYNPOC_CLOBBER");
  clobber_regs = clob && clob[0] == '1';
  page_size = sysconf(_SC_PAGESIZE);
  snprintf(shm_path, sizeof(shm_path), "/dev/shm/dynpoc.%d", (int)self_pid);
  int fd = open(shm_path, O_RDWR | O_CREAT | O_TRUNC | O_CLOEXEC, 0600);
  if (fd < 0) {
    int e = errno;
    perror("dynpoc: open shm");
    return -e;
  }
  size_t sz = sizeof(struct dynpoc_shm);
  if (ftruncate(fd, (off_t)sz) != 0) {
    int e = errno;
    perror("dynpoc: ftruncate");
    close(fd);
    unlink(shm_path);
    return -e;
  }
  void *p = mmap(NULL, sz, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
  close(fd);
  if (p == MAP_FAILED) {
    int e = errno;
    perror("dynpoc: mmap");
    unlink(shm_path);
    return -e;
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
  xsave_init();
  shm->arch = DYNPOC_ARCH_AMD64;
  shm->common_addr = (uint64_t)&dynpoc_common_amd64;
#elif defined(__aarch64__)
  shm->arch = DYNPOC_ARCH_ARM64;
  shm->common_addr = (uint64_t)&dynpoc_common_arm64;
#endif
  shm->version = DYNPOC_VERSION;
  __atomic_store_n(&shm->magic, DYNPOC_MAGIC, __ATOMIC_RELEASE);

  pthread_t t;
  int e = pthread_create(&t, NULL, control_main, NULL);
  if (e != 0) {
    fprintf(stderr, "dynpoc: pthread_create: %s\n", strerror(e));
    munmap(p, sz);
    shm = NULL;
    unlink(shm_path);
    return -e;
  }
  pthread_detach(t);
  return 0;
}
