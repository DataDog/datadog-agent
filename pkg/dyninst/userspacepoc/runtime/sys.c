// Platform layer: see sys.h. Compiled with -ffreestanding so that the
// compiler does not turn the loops of memcpy and friends into calls to
// themselves.

#define _GNU_SOURCE
#include "sys.h"

#include <elf.h>
#include <stdbool.h>
#include <errno.h>
#include <fcntl.h>
#include <linux/sched.h>
#include <signal.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/syscall.h>
#include <time.h>

#ifndef AT_SYSINFO_EHDR
#define AT_SYSINFO_EHDR 33
#endif
#ifndef AT_PAGESZ
#define AT_PAGESZ 6
#endif

long dp_syscall6(long nr, long a, long b, long c, long d, long e, long f) {
#if defined(__x86_64__)
  long ret;
  register long r10 __asm__("r10") = d;
  register long r8 __asm__("r8") = e;
  register long r9 __asm__("r9") = f;
  __asm__ volatile("syscall"
                   : "=a"(ret)
                   : "a"(nr), "D"(a), "S"(b), "d"(c), "r"(r10), "r"(r8),
                     "r"(r9)
                   : "rcx", "r11", "memory");
  return ret;
#elif defined(__aarch64__)
  register long x8 __asm__("x8") = nr;
  register long x0 __asm__("x0") = a;
  register long x1 __asm__("x1") = b;
  register long x2 __asm__("x2") = c;
  register long x3 __asm__("x3") = d;
  register long x4 __asm__("x4") = e;
  register long x5 __asm__("x5") = f;
  __asm__ volatile("svc #0"
                   : "+r"(x0)
                   : "r"(x8), "r"(x1), "r"(x2), "r"(x3), "r"(x4), "r"(x5)
                   : "memory");
  return x0;
#endif
}

// ---------------------------------------------------------------------------
// The functions the compiler may call for block moves and comparisons.

void *memcpy(void *dst, const void *src, size_t n) {
  uint8_t *d = dst;
  const uint8_t *s = src;
  while (n >= 8) {
    uint64_t v;
    __builtin_memcpy(&v, s, 8);
    __builtin_memcpy(d, &v, 8);
    d += 8;
    s += 8;
    n -= 8;
  }
  while (n--) {
    *d++ = *s++;
  }
  return dst;
}

void *memmove(void *dst, const void *src, size_t n) {
  uint8_t *d = dst;
  const uint8_t *s = src;
  if (d <= s || d >= s + n) {
    return memcpy(dst, src, n);
  }
  while (n--) {
    d[n] = s[n];
  }
  return dst;
}

void *memset(void *dst, int c, size_t n) {
  uint8_t *d = dst;
  uint64_t v = (uint8_t)c * 0x0101010101010101ull;
  while (n >= 8) {
    __builtin_memcpy(d, &v, 8);
    d += 8;
    n -= 8;
  }
  while (n--) {
    *d++ = (uint8_t)c;
  }
  return dst;
}

int memcmp(const void *a, const void *b, size_t n) {
  const uint8_t *x = a, *y = b;
  for (size_t i = 0; i < n; i++) {
    if (x[i] != y[i]) {
      return x[i] < y[i] ? -1 : 1;
    }
  }
  return 0;
}

size_t strlen(const char *s) {
  size_t n = 0;
  while (s[n]) {
    n++;
  }
  return n;
}

int strcmp(const char *a, const char *b) {
  while (*a && *a == *b) {
    a++;
    b++;
  }
  return (unsigned char)*a - (unsigned char)*b;
}

int strncmp(const char *a, const char *b, size_t n) {
  for (; n; n--, a++, b++) {
    if (*a != *b || !*a) {
      return (unsigned char)*a - (unsigned char)*b;
    }
  }
  return 0;
}

// ---------------------------------------------------------------------------
// System calls.

long dp_open(const char *path, int flags, int mode) {
  return dp_syscall(SYS_openat, AT_FDCWD, path, flags, mode);
}

long dp_close(int fd) { return dp_syscall(SYS_close, fd); }

long dp_read(int fd, void *buf, size_t n) {
  return dp_syscall(SYS_read, fd, buf, n);
}

long dp_write(int fd, const void *buf, size_t n) {
  return dp_syscall(SYS_write, fd, buf, n);
}

void *dp_mmap(void *addr, size_t len, int prot, int flags, int fd, long off) {
  return (void *)dp_syscall(SYS_mmap, addr, len, prot, flags, fd, off);
}

long dp_munmap(void *addr, size_t len) {
  return dp_syscall(SYS_munmap, addr, len);
}

long dp_mprotect(void *addr, size_t len, int prot) {
  return dp_syscall(SYS_mprotect, addr, len, prot);
}

int dp_getpid(void) { return (int)dp_syscall(SYS_getpid, 0); }

int dp_gettid(void) { return (int)dp_syscall(SYS_gettid, 0); }

void dp_sleep_ns(uint64_t ns) {
  struct timespec ts = {(time_t)(ns / 1000000000ull),
                        (long)(ns % 1000000000ull)};
  while (dp_syscall(SYS_nanosleep, &ts, &ts) == -EINTR) {
  }
}

long dp_rt_sigaction(int sig, const struct dp_sigaction *act,
                     struct dp_sigaction *old) {
  return dp_syscall(SYS_rt_sigaction, sig, act, old, 8);
}

__attribute__((noreturn)) void dp_abort(void) {
  dp_syscall(SYS_kill, dp_getpid(), SIGABRT);
  __builtin_trap();
}

void dp_clear_cache(void *lo, void *hi) {
#if defined(__aarch64__)
  // Clean the data cache to the point of unification, invalidate the
  // instruction cache, using the line sizes from CTR_EL0.
  uint64_t ctr;
  __asm__ volatile("mrs %0, ctr_el0" : "=r"(ctr));
  uint64_t dline = 4ull << ((ctr >> 16) & 15);
  uint64_t iline = 4ull << (ctr & 15);
  uint64_t a = (uint64_t)lo, b = (uint64_t)hi;
  for (uint64_t p = a & ~(dline - 1); p < b; p += dline) {
    __asm__ volatile("dc cvau, %0" ::"r"(p) : "memory");
  }
  __asm__ volatile("dsb ish" ::: "memory");
  for (uint64_t p = a & ~(iline - 1); p < b; p += iline) {
    __asm__ volatile("ic ivau, %0" ::"r"(p) : "memory");
  }
  __asm__ volatile("dsb ish\nisb" ::: "memory");
#else
  // x86 keeps instruction fetch coherent with stores.
  (void)lo;
  (void)hi;
#endif
}

void *dp_calloc(size_t n, size_t size) {
  if (size && n > SIZE_MAX / size) {
    return NULL;
  }
  size_t len = n * size;
  if (len == 0) {
    len = 1;
  }
  void *p = dp_mmap(NULL, len, PROT_READ | PROT_WRITE,
                    MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
  return dp_mmap_failed(p) ? NULL : p;
}

// ---------------------------------------------------------------------------
// Start-up facts: auxv, the vDSO and the environment.

long dp_page_size = 4096;

typedef int (*clock_gettime_fn)(int, struct timespec *);
static clock_gettime_fn vdso_clock_gettime;

// Finds a dynamic symbol of the vDSO mapped at base, using its section
// headers (the kernel maps the whole image).
static void *vdso_sym(uintptr_t base, const char *name) {
  const Elf64_Ehdr *eh = (const Elf64_Ehdr *)base;
  if (memcmp(eh->e_ident, ELFMAG, SELFMAG) != 0 || eh->e_shoff == 0) {
    return NULL;
  }
  // Load bias: the vDSO's first PT_LOAD maps file offset 0.
  const Elf64_Phdr *ph = (const Elf64_Phdr *)(base + eh->e_phoff);
  intptr_t bias = (intptr_t)base;
  for (int i = 0; i < eh->e_phnum; i++) {
    if (ph[i].p_type == PT_LOAD) {
      bias = (intptr_t)base + (intptr_t)ph[i].p_offset -
             (intptr_t)ph[i].p_vaddr;
      break;
    }
  }
  const Elf64_Shdr *sh = (const Elf64_Shdr *)(base + eh->e_shoff);
  for (int i = 0; i < eh->e_shnum; i++) {
    if (sh[i].sh_type != SHT_DYNSYM) {
      continue;
    }
    const Elf64_Sym *syms = (const Elf64_Sym *)(base + sh[i].sh_offset);
    const char *strs = (const char *)(base + sh[sh[i].sh_link].sh_offset);
    uint64_t n = sh[i].sh_size / sizeof(Elf64_Sym);
    for (uint64_t j = 0; j < n; j++) {
      if (syms[j].st_shndx != SHN_UNDEF && syms[j].st_value &&
          strcmp(strs + syms[j].st_name, name) == 0) {
        return (void *)(bias + (intptr_t)syms[j].st_value);
      }
    }
  }
  return NULL;
}

static char env_buf[32768];
static long env_len;

uint64_t dp_exe_bias;

// exe_bias returns the executable's load bias, from its program headers as
// the kernel mapped them: the address of the headers less the address
// PT_PHDR gives them. Without a PT_PHDR, the headers are taken to follow
// the ELF header at the start of the first segment, as linkers place them.
static uint64_t exe_bias(const Elf64_Phdr *ph, uint64_t n) {
  if (ph == NULL) {
    return 0;
  }
  for (uint64_t i = 0; i < n; i++) {
    if (ph[i].p_type == PT_PHDR) {
      return (uint64_t)(uintptr_t)ph - ph[i].p_vaddr;
    }
  }
  for (uint64_t i = 0; i < n; i++) {
    if (ph[i].p_type == PT_LOAD && ph[i].p_offset == 0) {
      return (uint64_t)(uintptr_t)ph - sizeof(Elf64_Ehdr) - ph[i].p_vaddr;
    }
  }
  return 0;
}

void dp_init(void) {
  static int done;
  if (__atomic_exchange_n(&done, 1, __ATOMIC_ACQ_REL)) {
    return;
  }
  uint64_t auxv[128];
  uint64_t phdr = 0, phnum = 0;
  // The process's files are read through /proc/thread-self, the calling
  // thread's directory: /proc/self names the thread group leader, and its
  // auxv, environ, maps, mem and exe fail once the leader has exited, which
  // a program can do while its other threads go on.
  long fd = dp_open("/proc/thread-self/auxv", O_RDONLY | O_CLOEXEC, 0);
  if (fd >= 0) {
    long n = dp_read((int)fd, auxv, sizeof(auxv));
    dp_close((int)fd);
    for (long i = 0; i + 1 < n / 8; i += 2) {
      if (auxv[i] == AT_PHDR) {
        phdr = auxv[i + 1];
      } else if (auxv[i] == AT_PHNUM) {
        phnum = auxv[i + 1];
      } else if (auxv[i] == AT_PAGESZ) {
        dp_page_size = (long)auxv[i + 1];
      } else if (auxv[i] == AT_SYSINFO_EHDR && auxv[i + 1]) {
#if defined(__x86_64__)
        vdso_clock_gettime = (clock_gettime_fn)vdso_sym(
            (uintptr_t)auxv[i + 1], "__vdso_clock_gettime");
#elif defined(__aarch64__)
        vdso_clock_gettime = (clock_gettime_fn)vdso_sym(
            (uintptr_t)auxv[i + 1], "__kernel_clock_gettime");
#endif
      }
    }
  }
  dp_exe_bias = exe_bias((const Elf64_Phdr *)(uintptr_t)phdr, phnum);
  fd = dp_open("/proc/thread-self/environ", O_RDONLY | O_CLOEXEC, 0);
  if (fd >= 0) {
    long n;
    while (env_len < (long)sizeof(env_buf) - 1 &&
           (n = dp_read((int)fd, env_buf + env_len,
                        sizeof(env_buf) - 1 - env_len)) > 0) {
      env_len += n;
    }
    dp_close((int)fd);
  }
}

#if defined(__aarch64__)
// Set by the agent's configuration (runtime.c); 0 before it.
DP_HIDDEN extern uint64_t dynpoc_off_g_m, dynpoc_off_m_gsignal,
    dynpoc_off_g_stack_lo;

// gsignal_slot finds the word where Go looks for the g of a thread that a
// signal interrupts in the vDSO. On arm64 without cgo, Go's signal handler
// cannot take g from x28 there (the vDSO may use it), and reads it from the
// bottom of the M's signal stack, which Go fills around its own vDSO calls
// (sys_linux_arm64.s); a signal landing in a vDSO call that did not fill it
// kills the process ("bad g in signal handler"). Like Go, it leaves *slot
// NULL on a thread without a signal stack (it gets no signals) or already
// on it (signals are blocked there), and on threads with no g, which are the
// runtime's own and block every signal. It returns false when the vDSO must
// not be called: a Go thread whose slot cannot be found, because the
// offsets are unknown.
static bool gsignal_slot(uint64_t **slot, uint64_t *g) {
  uint64_t g_ = 0;
  __asm__ volatile("mov %0, x28" : "=r"(g_));
  *g = g_;
  *slot = NULL;
  if (g_ == 0) {
    return true;
  }
  if (dynpoc_off_m_gsignal == 0 || dynpoc_off_g_m == 0) {
    return false;
  }
  uint64_t m = *(const uint64_t *)(g_ + dynpoc_off_g_m);
  if (m == 0) {
    return false;
  }
  uint64_t gs = *(const uint64_t *)(m + dynpoc_off_m_gsignal);
  if (gs == 0 || gs == g_) {
    return true;
  }
  *slot = (uint64_t *)*(const uint64_t *)(gs + dynpoc_off_g_stack_lo);
  return *slot != NULL;
}
#endif

uint64_t dp_now_ns(void) {
  struct timespec ts;
  int r = -1;
  if (vdso_clock_gettime) {
#if defined(__aarch64__)
    uint64_t g, *slot;
    if (gsignal_slot(&slot, &g)) {
      if (slot) {
        __atomic_store_n(slot, g, __ATOMIC_RELAXED);
        __atomic_signal_fence(__ATOMIC_SEQ_CST);
      }
      r = vdso_clock_gettime(CLOCK_MONOTONIC, &ts);
    }
    if (slot) {
      __atomic_signal_fence(__ATOMIC_SEQ_CST);
      __atomic_store_n(slot, 0, __ATOMIC_RELAXED);
    }
#else
    r = vdso_clock_gettime(CLOCK_MONOTONIC, &ts);
#endif
  }
  if (r != 0) {
    dp_syscall(SYS_clock_gettime, CLOCK_MONOTONIC, &ts);
  }
  return (uint64_t)ts.tv_sec * 1000000000ull + (uint64_t)ts.tv_nsec;
}

const char *dp_getenv(const char *name) {
  size_t nl = strlen(name);
  for (long i = 0; i < env_len;) {
    const char *e = env_buf + i;
    size_t el = strlen(e);
    if (el > nl && strncmp(e, name, nl) == 0 && e[nl] == '=') {
      return e + nl + 1;
    }
    i += (long)el + 1;
  }
  return NULL;
}

// ---------------------------------------------------------------------------
// Formatting and logging.

struct out {
  char *buf;
  size_t cap;
  size_t len;
};

static void out_c(struct out *o, char c) {
  if (o->len + 1 < o->cap) {
    o->buf[o->len] = c;
  }
  o->len++;
}

static void out_s(struct out *o, const char *s) {
  while (*s) {
    out_c(o, *s++);
  }
}

static void out_u(struct out *o, uint64_t v, unsigned base) {
  char tmp[24];
  int n = 0;
  do {
    tmp[n++] = "0123456789abcdef"[v % base];
    v /= base;
  } while (v);
  while (n) {
    out_c(o, tmp[--n]);
  }
}

int dp_vsnprintf(char *buf, size_t n, const char *fmt, va_list ap) {
  struct out o = {buf, n, 0};
  for (; *fmt; fmt++) {
    if (*fmt != '%') {
      out_c(&o, *fmt);
      continue;
    }
    fmt++;
    // The alternate form: 0x before a hexadecimal number.
    int alt = 0;
    if (*fmt == '#') {
      alt = 1;
      fmt++;
    }
    int lng = 0;
    while (*fmt == 'l' || *fmt == 'z') {
      lng = 1;
      fmt++;
    }
    switch (*fmt) {
    case 'd':
    case 'i': {
      int64_t v = lng ? va_arg(ap, long) : va_arg(ap, int);
      if (v < 0) {
        out_c(&o, '-');
        out_u(&o, (uint64_t)-v, 10);
      } else {
        out_u(&o, (uint64_t)v, 10);
      }
      break;
    }
    case 'u':
      out_u(&o, lng ? va_arg(ap, unsigned long) : va_arg(ap, unsigned), 10);
      break;
    case 'x':
      if (alt) {
        out_s(&o, "0x");
      }
      out_u(&o, lng ? va_arg(ap, unsigned long) : va_arg(ap, unsigned), 16);
      break;
    case 'p':
      out_s(&o, "0x");
      out_u(&o, (uint64_t)va_arg(ap, void *), 16);
      break;
    case 's': {
      const char *s = va_arg(ap, const char *);
      out_s(&o, s ? s : "(null)");
      break;
    }
    case 'c':
      out_c(&o, (char)va_arg(ap, int));
      break;
    case '%':
      out_c(&o, '%');
      break;
    case 0:
      fmt--;
      break;
    default:
      out_c(&o, '%');
      out_c(&o, *fmt);
      break;
    }
  }
  if (n) {
    buf[o.len < n ? o.len : n - 1] = 0;
  }
  return (int)o.len;
}

int dp_snprintf(char *buf, size_t n, const char *fmt, ...) {
  va_list ap;
  va_start(ap, fmt);
  int r = dp_vsnprintf(buf, n, fmt, ap);
  va_end(ap);
  return r;
}

void dp_vlog(const char *fmt, va_list ap) {
  char buf[512];
  int n = dp_vsnprintf(buf, sizeof(buf), fmt, ap);
  if (n > (int)sizeof(buf) - 1) {
    n = sizeof(buf) - 1;
  }
  dp_write(2, buf, (size_t)n);
}

void dp_log(const char *fmt, ...) {
  va_list ap;
  va_start(ap, fmt);
  dp_vlog(fmt, ap);
  va_end(ap);
}

// ---------------------------------------------------------------------------
// /proc/thread-self/maps (see dp_init for why not /proc/self).

long dp_maps_open(struct dp_maps *m) {
  m->len = m->pos = m->skip = 0;
  long fd = dp_open("/proc/thread-self/maps", O_RDONLY | O_CLOEXEC, 0);
  m->fd = (int)fd;
  return fd < 0 ? fd : 0;
}

void dp_maps_close(struct dp_maps *m) {
  if (m->fd >= 0) {
    dp_close(m->fd);
  }
  m->fd = -1;
}

// Returns the next line (without its newline) or NULL.
static char *maps_line(struct dp_maps *m) {
  for (;;) {
    for (int i = m->pos; i < m->len; i++) {
      if (m->buf[i] == '\n') {
        char *l = m->buf + m->pos;
        m->buf[i] = 0;
        m->pos = i + 1;
        if (m->skip) {
          // The end of a long line, already returned: go on from there.
          m->skip = 0;
          continue;
        }
        return l;
      }
    }
    if (m->skip) {
      m->pos = m->len;
    }
    // Move the partial line to the front and read more.
    int rest = m->len - m->pos;
    memmove(m->buf, m->buf + m->pos, (size_t)rest);
    m->len = rest;
    m->pos = 0;
    if (m->len == (int)sizeof(m->buf)) {
      // A line longer than the buffer (a long path): its start is enough.
      m->buf[m->len - 1] = 0;
      m->pos = m->len;
      m->skip = 1;
      return m->buf;
    }
    long n = dp_read(m->fd, m->buf + m->len, sizeof(m->buf) - m->len);
    if (n <= 0) {
      return NULL;
    }
    m->len += (int)n;
  }
}

static uint64_t parse_hex(const char **s) {
  uint64_t v = 0;
  for (;; (*s)++) {
    char c = **s;
    if (c >= '0' && c <= '9') {
      v = v * 16 + (uint64_t)(c - '0');
    } else if (c >= 'a' && c <= 'f') {
      v = v * 16 + (uint64_t)(c - 'a' + 10);
    } else {
      return v;
    }
  }
}

int dp_maps_next(struct dp_maps *m, uint64_t *lo, uint64_t *hi, int *prot) {
  for (;;) {
    const char *l = maps_line(m);
    if (!l) {
      return 0;
    }
    *lo = parse_hex(&l);
    if (*l++ != '-') {
      continue;
    }
    *hi = parse_hex(&l);
    if (*l++ != ' ' || !l[0] || !l[1] || !l[2]) {
      continue;
    }
    *prot = (l[0] == 'r' ? PROT_READ : 0) | (l[1] == 'w' ? PROT_WRITE : 0) |
            (l[2] == 'x' ? PROT_EXEC : 0);
    return 1;
  }
}

// ---------------------------------------------------------------------------
// Threads.

// In tramp_*.S: clone(flags, stack, tls) where the child pops fn and arg
// from its new stack, calls fn(arg) and exits the thread.
long dynpoc_clone(unsigned long flags, void *stack, void *tls);

long dp_spawn_thread(void (*fn)(void *), void *arg, size_t stack_size) {
  // The lowest page is the guard; the two above it hold the thread
  // pointer, in the middle, so that reads on either side of it (amd64's
  // TLS is below the pointer, arm64's above) find zeros.
  size_t page = (size_t)dp_page_size;
  size_t len = 3 * page + stack_size;
  uint8_t *map = dp_mmap(NULL, len, PROT_READ | PROT_WRITE,
                         MAP_PRIVATE | MAP_ANONYMOUS | MAP_STACK, -1, 0);
  if (dp_mmap_failed(map)) {
    return (long)map;
  }
  if (dp_mprotect(map, page, PROT_NONE) != 0) {
    dp_munmap(map, len);
    return -ENOMEM;
  }
  void *tls = map + 2 * page;
  uint8_t *stk = map + 3 * page;
  uint64_t *top = (uint64_t *)((uintptr_t)(stk + stack_size) & ~15ul);
  top -= 2;
  top[0] = (uint64_t)fn;
  top[1] = (uint64_t)arg;
  // The new thread inherits the signal mask: block everything around the
  // clone, so that it never runs a handler (they may assume libc or Go).
  uint64_t all = ~0ull, old;
  dp_syscall(SYS_rt_sigprocmask, SIG_SETMASK, &all, &old, 8);
  long tid = dynpoc_clone(CLONE_VM | CLONE_FS | CLONE_FILES | CLONE_SIGHAND |
                              CLONE_THREAD | CLONE_SYSVSEM | CLONE_SETTLS,
                          top, tls);
  dp_syscall(SYS_rt_sigprocmask, SIG_SETMASK, &old, NULL, 8);
  if (tid < 0) {
    dp_munmap(map, len);
  }
  return tid;
}
