// Platform layer of libdynpoc.so. The library links no libc, so that the
// pure-Go loader can map it into any Go program, including a static binary
// (where there is no libc and the thread pointer belongs to the Go
// runtime).
//
// System headers are used for constants and types only. Everything here
// returns a negative errno on failure, like the kernel, and nothing touches
// errno or thread-local storage.
#ifndef DYNPOC_SYS_H
#define DYNPOC_SYS_H

#include <stdarg.h>
#include <stddef.h>
#include <stdint.h>

#define DP_HIDDEN __attribute__((visibility("hidden")))

DP_HIDDEN long dp_syscall6(long nr, long a, long b, long c, long d, long e,
                           long f);
#define dp_syscall(nr, ...) dp_syscall_n(nr, __VA_ARGS__, 0, 0, 0, 0, 0, 0)
#define dp_syscall_n(nr, a, b, c, d, e, f, ...)                               \
  dp_syscall6((nr), (long)(a), (long)(b), (long)(c), (long)(d), (long)(e),   \
              (long)(f))

// Process facts read from auxv at start: page size, the vDSO and the
// executable's load bias (0 unless it is position-independent).
DP_HIDDEN void dp_init(void);
DP_HIDDEN extern long dp_page_size;
DP_HIDDEN extern uint64_t dp_exe_bias;

DP_HIDDEN long dp_open(const char *path, int flags, int mode);
DP_HIDDEN long dp_close(int fd);
DP_HIDDEN long dp_read(int fd, void *buf, size_t n);
DP_HIDDEN long dp_write(int fd, const void *buf, size_t n);
// Returns the mapping, or a negative errno cast to a pointer: check with
// dp_mmap_failed.
DP_HIDDEN void *dp_mmap(void *addr, size_t len, int prot, int flags, int fd,
                        long off);
#define dp_mmap_failed(p) ((uintptr_t)(p) > (uintptr_t)-4096)
DP_HIDDEN long dp_munmap(void *addr, size_t len);
DP_HIDDEN long dp_mprotect(void *addr, size_t len, int prot);
DP_HIDDEN int dp_getpid(void);
DP_HIDDEN int dp_gettid(void);
DP_HIDDEN void dp_sleep_ns(uint64_t ns);
// CLOCK_MONOTONIC in nanoseconds, through the vDSO when there is one.
DP_HIDDEN uint64_t dp_now_ns(void);
// Zeroed memory, never freed (each allocation is its own mapping).
DP_HIDDEN void *dp_calloc(size_t n, size_t size);
// Returns the value of an environment variable of the process, or NULL.
DP_HIDDEN const char *dp_getenv(const char *name);
// Writes to stderr; supports %d %i %u %x %p %s %c with l, ll and z.
DP_HIDDEN void dp_log(const char *fmt, ...)
    __attribute__((format(printf, 1, 2)));
DP_HIDDEN void dp_vlog(const char *fmt, va_list ap);
DP_HIDDEN int dp_vsnprintf(char *buf, size_t n, const char *fmt, va_list ap);
DP_HIDDEN int dp_snprintf(char *buf, size_t n, const char *fmt, ...)
    __attribute__((format(printf, 3, 4)));
// Makes newly written instructions in [lo, hi) visible to instruction
// fetch on this core.
DP_HIDDEN void dp_clear_cache(void *lo, void *hi);
DP_HIDDEN __attribute__((noreturn)) void dp_abort(void);

// Starts a thread sharing the address space, files and signal handlers,
// with every signal blocked, running fn(arg) on a new stack with a guard
// page below it, and with its own thread pointer, at a zeroed page. Returns
// its tid or a negative errno. The thread is invisible to libc and to the Go
// runtime, so fn must use neither: code that reads the thread pointer
// finds zeros, not another thread's state.
DP_HIDDEN long dp_spawn_thread(void (*fn)(void *), void *arg,
                               size_t stack_size);

// Iterates over the process's maps. Each call to dp_maps_next fills lo, hi and
// prot (PROT_* bits) and returns 1, or returns 0 at the end or on error.
// Not reentrant: one iteration at a time, from the control goroutine.
struct dp_maps {
  int fd;
  int len;
  int pos;
  // skip is set while the rest of a line longer than buf is read and
  // dropped: only its start, which holds the range and protections, counts.
  int skip;
  char buf[4096];
};
DP_HIDDEN long dp_maps_open(struct dp_maps *m);
DP_HIDDEN int dp_maps_next(struct dp_maps *m, uint64_t *lo, uint64_t *hi,
                           int *prot);
DP_HIDDEN void dp_maps_close(struct dp_maps *m);

// The kernel's struct sigaction (the layout rt_sigaction takes, which is
// not libc's).
struct dp_sigaction {
  void *handler;
  unsigned long flags;
  void *restorer;
  uint64_t mask;
};
DP_HIDDEN long dp_rt_sigaction(int sig, const struct dp_sigaction *act,
                               struct dp_sigaction *old);
// Returns from a signal handler installed with SA_RESTORER (tramp_*.S).
DP_HIDDEN void dynpoc_sigreturn(void);

#endif
