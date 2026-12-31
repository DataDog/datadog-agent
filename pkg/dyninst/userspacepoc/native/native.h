// Interface between the natively compiled dyninst program (prog.c), its
// map and helper runtime (native.c) and the probe runtime (runtime.c).
#ifndef DN_NATIVE_H
#define DN_NATIVE_H

#include <stdint.h>

struct dn_map;
struct pt_regs;

struct dn_map_desc {
  const char* name;
  struct dn_map** state;
  int type;
  uint32_t key_size;
  uint32_t value_size;
  uint32_t max_entries;
};

struct dn_var_desc {
  const char* name;
  void* addr;
  uint32_t size;
};

extern const struct dn_map_desc dn_map_descs[];
extern const struct dn_var_desc dn_var_descs[];

// Forgets what the program cached from its load-time constants (see
// prog.c). Called when a constant changes, while no probe runs.
void dn_reset_caches(void);

// Runs the program once for a probe hit. regs holds the registers in DWARF
// numbering: on amd64 0..16 (rax, rdx, rcx, rbx, rsi, rdi, rbp, rsp,
// r8..r15, rip), on arm64 0..30 (x0..x30), then sp, then pc.
// Runs the program once, inside a guarded run (dn_guarded).
void dn_run(uint64_t cookie, const uint64_t* regs);

// Guarded runs. dn_guarded claims a run context for thread tid (preferring
// the one the thread used last) and calls fn(arg) on the context's private
// stack. If fn faults, or runs longer than the budget dn_watchdog enforces,
// the run is aborted: dn_guarded returns as if fn had returned, after
// releasing the lock the run held and discarding the ring record it had
// reserved. inject is the enum dynpoc_test_inject value for this run.
//
// Returns DN_RUN_OK, DN_RUN_NOCTX if every context was busy (fn did not
// run), or DN_RUN_ABORTED, with *ab describing why.
#define DN_RUN_OK 0
#define DN_RUN_NOCTX 1
#define DN_RUN_ABORTED 2
struct dn_abort {
  int sig;          // 0 if the watchdog stopped the run.
  uint64_t pc;      // Where the run was stopped.
  uint64_t addr;    // si_addr for faults.
};
int dn_guarded(uint32_t tid, uint32_t inject, void (*fn)(void*), void* arg,
               struct dn_abort* ab);
// The inject value of the calling guarded run.
uint32_t dn_inject(void);

// Called by the runtime's signal handlers, on the thread that took the
// signal, before anything else handles it: synchronous faults with
// watchdog = 0, and the watchdog's signal with watchdog = 1. sp, pc and
// addr are the interrupted stack pointer and PC and the fault address. If
// the signal interrupted a guarded run that it should abort, returns the
// stack pointer at which the thread must resume, at dynpoc_guarded_abort;
// otherwise 0.
uint64_t dn_on_signal(int sig, uint64_t sp, uint64_t pc, uint64_t addr,
                      int watchdog);
void dynpoc_guarded_abort(void);

// Copies n bytes from src to dst and returns 0, or returns nonzero if
// reading src faulted, in which case dst holds an unspecified prefix. A
// SIGSEGV or SIGBUS at a PC in [dynpoc_copy_user, dynpoc_copy_user_fixup)
// is resumed at dynpoc_copy_user_fixup by the runtime's fault handler,
// which must be installed. Only reads of src may fault: dst is the
// runtime's own memory.
uint64_t dynpoc_copy_user(void* dst, const void* src, uint64_t n);
void dynpoc_copy_user_fixup(void);

// Test injections for the calling guarded run (libdynpoc-test.so only):
// dn_test_misbehave performs the faults and hangs that do not depend on
// where the run is.
void dn_test_misbehave(void);

// The watchdog thread's sleep (see dn_wd_sleeping in native.c).
extern uint32_t dn_wd_sleeping;
int dn_any_busy(void);

// Called periodically by the watchdog thread: signals (with sig) the
// threads of runs that have used more than budget_ns of CPU time (measured
// from when they had lasted budget_ns). Returns the number of signals
// sent.
int dn_watchdog(uint64_t now_ns, uint64_t budget_ns, int sig);

// Configuration, called from the control goroutine before any probe that
// uses the program is enabled. They return 0 or a negative errno.
struct dynpoc_shm;
void dn_init(struct dynpoc_shm* shm, int pid);
int dn_set_var(const char* name, uint64_t value);
// Writes len bytes at addr, read-only memory included, without changing its
// protection (runtime.c).
int dynpoc_write_ro(void* addr, const void* data, uint32_t len);
// Empties the hash maps. The array maps start out zeroed when created
// (dn_map_create); the hash maps last across programs, and would otherwise
// hold the entries an earlier program left: calls in progress that will
// never return, and stack hashes that tell the program the agent has already
// decoded a stack that its new decoder has never seen.
void dn_maps_clear(void);
int dn_map_create(const char* name, uint32_t value_size, uint32_t max_entries);
int dn_map_write(const char* name, uint64_t off, const void* data, uint32_t len);

#endif
