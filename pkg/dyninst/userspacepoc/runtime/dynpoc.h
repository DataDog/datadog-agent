// Shared-memory protocol between the in-process runtime (libdynpoc.so) and
// the out-of-process agent. The Go mirror lives in internal/proto; the two
// must be kept in sync, and the agent checks the layout constants that the
// runtime publishes in the header.

#ifndef DYNPOC_H
#define DYNPOC_H

#include <stdint.h>

#define DYNPOC_MAGIC 0x31434f504e5944ULL /* "DYNPOC1" little-endian. */
#define DYNPOC_VERSION 24

#define DYNPOC_ARCH_AMD64 1
#define DYNPOC_ARCH_ARM64 2

#define DYNPOC_MAX_PROBES 64
#define DYNPOC_CMD_DATA 4096
#define DYNPOC_DN_NAME_MAX 64
#define DYNPOC_MAX_SITES 64
#define DYNPOC_SITE_MAX_LEN 16
#define DYNPOC_MAX_RETIRED 1024
// dynpoc_patch_rec flag: the record holds the expected live bytes.
#define DYNPOC_PATCH_EXPECT 1u
// A stub passes its probe's slot index in the low DYNPOC_PROBE_ID_BITS bits
// of the probe id and the slot's generation (dynpoc_probe.gen) above them.
#define DYNPOC_PROBE_ID_BITS 6
#define DYNPOC_PROBE_GEN_MASK 0x3ffu
// Capacities of the byte rings that stand in for the dyninst program's
// BPF_MAP_TYPE_RINGBUF maps (out_ringbuf and drop_notify_ringbuf). They
// match the capacities those maps declare.
#define DYNPOC_OUT_RING_CAP (1u << 23)
#define DYNPOC_DROP_RING_CAP (1u << 14)

enum dynpoc_op {
  DYNPOC_OP_NONE = 0,
  // Copies the runtime.g/runtime.m offsets from the header into the
  // trampoline globals.
  DYNPOC_OP_CONFIG = 1,
  // Maps executable memory within branch range of cmd.addr; arg is the
  // size. result_addr receives the address. The memory is never writable
  // through that address (a memfd mapped twice, RX near the target and RW
  // elsewhere), unless memfd mappings cannot be executable, in which case
  // it falls back to an anonymous RWX mapping.
  DYNPOC_OP_ALLOC_NEAR = 2,
  // Copies cmd.data[0:len] to cmd.addr, which must be in memory returned by
  // DYNPOC_OP_ALLOC_NEAR, through its writable alias. No synchronization
  // with other threads.
  DYNPOC_OP_WRITE = 3,
  // Sets the dyninst program's load-time constant named by cmd.data (a
  // NUL-terminated string) to cmd.arg.
  DYNPOC_OP_DN_VAR = 5,
  // (Re)creates the storage of the dyninst program's array map named by
  // cmd.data, with cmd.arg-byte values and cmd.lo entries, zero-filled.
  DYNPOC_OP_DN_MAP = 6,
  // Writes cmd.data[DYNPOC_DN_NAME_MAX:len] at byte offset cmd.addr of the
  // array map named by cmd.data[0:DYNPOC_DN_NAME_MAX].
  DYNPOC_OP_DN_MAP_WRITE = 7,
  // Disables every probe and restores every patched site to its original
  // bytes (see dynpoc_shm.sites). result_addr receives the number of sites
  // restored. An agent sends it when it attaches, to take over from one
  // that died, and the runtime does the same when the agent's lease
  // expires.
  DYNPOC_OP_RESET = 8,
  // Frees the stub at cmd.addr, which DYNPOC_OP_ALLOC_NEAR returned, once
  // no thread can still run it; fails if a patched site branches to it.
  DYNPOC_OP_FREE = 9,
  // Patches the cmd.arg sites of cmd.data, an array of struct
  // dynpoc_patch_rec (program text), while every other thread is stopped,
  // and only once no stopped thread has a PC strictly inside a site's
  // (lo, hi) and none is in a nested signal handler. It changes all the
  // sites in one stop of the world, or none of them: a failed command
  // changes no site, unless putting back a site it wrote failed too
  // (-ENOTRECOVERABLE).
  DYNPOC_OP_PATCH_SET = 10,
};

// One site of DYNPOC_OP_PATCH_SET: the len bytes of data go at addr, where
// no stopped thread may be strictly inside (lo, hi). With
// DYNPOC_PATCH_EXPECT in flags, the live bytes must equal expect.
struct dynpoc_patch_rec {
  uint64_t addr;
  uint64_t lo;
  uint64_t hi;
  uint32_t len;
  uint32_t flags;
  uint8_t data[DYNPOC_SITE_MAX_LEN];
  uint8_t expect[DYNPOC_SITE_MAX_LEN];
};

// What a probe run does on purpose, every test_every-th hit, to test fault
// isolation.
enum dynpoc_test_inject {
  DYNPOC_INJECT_NONE = 0,
  DYNPOC_INJECT_SEGV = 1,  // A load from a bad address.
  DYNPOC_INJECT_HANG = 2,  // An endless loop.
  DYNPOC_INJECT_LOCK = 3,  // A bad load while holding a map or ring lock.
  DYNPOC_INJECT_RING = 4,  // A bad load with a ring record reserved.
  DYNPOC_INJECT_TRAP = 5,  // __builtin_trap (SIGILL on amd64, SIGTRAP on
                           // arm64).
  DYNPOC_INJECT_STACK = 6, // Unbounded recursion into the guard page.
  DYNPOC_INJECT_SPIN = 7,  // About 100µs of busy work, then a normal run.
  DYNPOC_INJECT_RING_COMMITTED = 8, // A bad load right after a ring record
                                    // is committed.
};

struct dynpoc_probe {
  uint64_t enabled;
  uint64_t hits;

  // The handler runs the natively compiled dyninst program
  // (pkg/dyninst/ebpf/event.c) with cookie as its attach cookie. The program
  // sees the registers and stack as they are at inject_pc, where the probe
  // runs: an entry probe's stub runs the prologue up to it first.
  uint64_t cookie;
  uint64_t inject_pc;

  // The instructions the stub displaced: reloc_len bytes at reloc_pc in
  // the stub, copied with their lengths unchanged from orig_pc. A fault at
  // reloc_pc + n (n < reloc_len) is reported to the Go runtime at orig_pc +
  // n. reloc_pc is 0 if unused.
  uint64_t reloc_pc;
  uint64_t orig_pc;
  uint64_t reloc_len;

  // amd64 line probes patched with an int3 at trap_pc: the runtime's
  // SIGTRAP handler sends a thread that executed it to the stub at
  // trap_stub. trap_pc is 0 if unused.
  uint64_t trap_pc;
  uint64_t trap_stub;

  // Fault isolation. A run that faults or exceeds the run budget is
  // aborted: the target continues as if the probe had not fired. faults
  // counts aborted runs; once it reaches shm.fault_limit, the runtime clears
  // enabled and sets disabled, and the agent should unpatch the site.
  uint64_t faults;
  uint32_t disabled;
  uint32_t last_sig; // Signal that aborted the last run; 0 for the budget.
  uint64_t last_pc;  // PC of the last aborted run when it was stopped.
  uint64_t last_addr; // Faulting address (si_addr), if any.
  uint32_t test_inject; // enum dynpoc_test_inject.
  uint32_t test_every;

  // Incremented (modulo DYNPOC_PROBE_GEN_MASK + 1) each time the agent
  // gives the slot to a new probe. A run whose probe id carries another
  // generation comes from the stub of an earlier probe, entered before its
  // site was restored: the handler skips it.
  uint32_t gen;
  // Handler calls between their check of enabled and the end of their run
  // (counted before the check): after it clears enabled, the agent waits
  // for zero before it reads the output ring for the last time, so that no
  // record of the probe is written after.
  uint32_t inflight;
  // Probes at the same place share the first one's site and stub, which
  // runs each in turn: next is 1 + the id of the next probe of the site, 0
  // for the last. It is followed only while gen still matches.
  uint32_t next;
  uint32_t pad_next;
};

// The fault-handling metadata of a probe slot the agent reassigned
// (dynpoc_probe.reloc_* and trap_*). Stubs are never unmapped, so a thread
// can still be in an earlier probe's stub after its site was restored; the
// runtime's signal handlers consult these entries too. Written by the agent:
// it clears reloc_pc and trap_pc before changing an entry and sets them
// last.
struct dynpoc_remap {
  uint64_t reloc_pc;
  uint64_t orig_pc;
  uint64_t reloc_len;
  uint64_t trap_pc;
  uint64_t trap_stub;
};

// A site of program text the runtime patched, with the bytes it replaced.
struct dynpoc_site {
  uint64_t addr;
  uint64_t lo, hi; // The patch command's bounds, reused to restore it.
  uint32_t len;
  uint32_t active; // 1 while the text differs from orig.
  uint8_t orig[DYNPOC_SITE_MAX_LEN];
};

// A byte ring with the record format of BPF_MAP_TYPE_RINGBUF: each record
// is an 8-byte header (length, with bit 31 set while the producer is still
// writing) followed by the data, padded to 8 bytes. Producers serialize on
// lock; the agent is the single consumer.
#define DYNPOC_BRING_BUSY (1u << 31)
// Set on a record the producer abandoned (BPF_RINGBUF_DISCARD_BIT); the
// consumer skips it.
#define DYNPOC_BRING_DISCARD (1u << 30)
struct dynpoc_bring {
  uint64_t cons; // Written by the agent.
  uint64_t pad0[7];
  uint64_t prod;
  uint64_t pad1[7];
  uint32_t lock;
  uint32_t pad2;
  uint64_t cap;
  uint64_t dropped;
  uint64_t data_offset; // Of the data area from the start of the shm.
  uint64_t pad3[4];
};

struct dynpoc_cmd {
  uint32_t op;
  uint32_t len;
  uint64_t addr;
  uint64_t arg;
  uint64_t lo;
  uint64_t hi;
  uint8_t data[DYNPOC_CMD_DATA];
};

struct dynpoc_shm {
  uint64_t magic;
  uint32_t version;
  uint32_t arch;
  uint64_t pid;
  uint64_t ready;       // Set to 1 once the control thread is running.
  uint64_t common_addr; // Address of the shared trampoline body.
  uint64_t shm_size;    // sizeof(struct dynpoc_shm), for layout checks.
  uint64_t exe_bias;    // The executable's load bias: 0 unless it is PIE.

  // Offsets inside runtime.g / runtime.m, written by the agent before
  // DYNPOC_OP_CONFIG.
  uint64_t off_g_m;
  uint64_t off_m_g0;
  uint64_t off_g_sched_sp;
  uint64_t off_g_stack_hi;
  uint64_t off_g_goid;
  uint64_t off_m_procid; // Thread id of the M; 0 if unknown.
  uint64_t off_g_stack_lo;
  uint64_t off_m_curg; // 0 if unknown.
  uint64_t off_m_gsignal;
  // Address of the int32 runtime.debug.asyncpreemptoff; 0 if unknown.
  uint64_t async_preempt_off_addr;

  // Command mailbox. The agent fills cmd, then increments cmd_seq; the
  // runtime executes it and stores ack_seq = cmd_seq.
  uint64_t cmd_seq;
  uint64_t ack_seq;
  int64_t result; // 0 or a negative errno.
  uint64_t result_addr;

  // Counters maintained by the runtime.
  uint64_t stat_stw_rounds;
  uint64_t stat_stw_retries;
  uint64_t stat_stw_threads_max;
  uint64_t stat_stw_last_ns;
  uint64_t stat_stw_max_ns;
  uint64_t stat_dropped;
  uint64_t stat_handler_calls;
  uint64_t stat_retry_pc_inside;
  uint64_t stat_retry_nested;
  uint64_t stat_retry_timeout;
  uint64_t stat_tramp_dual_mapped;    // Trampoline pages with W^X aliases.
  uint64_t stat_tramp_rwx;            // Fallback: anonymous RWX pages.
  uint64_t stat_sig_reinstalls;       // A chained handler found replaced.
  uint64_t stat_fault_remaps;         // Faults in displaced instructions.
  uint64_t stat_aborts_fault;         // Runs aborted by a fault.
  uint64_t stat_aborts_budget;        // Runs aborted by the watchdog.
  uint64_t stat_watchdog_signals;     // Signals the watchdog sent.
  uint64_t stat_probes_disabled;      // Probes disabled after faults.
  uint64_t stat_lease_expiries;       // Times the agent's lease ran out.
  uint64_t stat_sites_restored;       // Sites restored by OP_RESET or lease.
  uint64_t stat_copy_faults;          // Guarded reads of a bad address.
  uint64_t stat_trap_hits;            // int3 sites sent to their stubs.
  uint64_t stat_retry_stack;   // A saved PC inside the region on a stack.
  uint64_t stat_stw_busy; // Rounds a thread blocking the stop signal ended.
  uint64_t stat_text_torn;     // A failed write that could not be undone.
  uint64_t stat_text_stale;    // A patch whose expected bytes were not live.
  // Probe hits the trampoline skipped: no g or m, on the signal stack or
  // another system goroutine, or on g0 without enough stack left.
  uint64_t stat_skip_no_g;
  uint64_t stat_skip_not_curg;
  uint64_t stat_skip_g0_low;
  uint64_t stat_tramp_freed;      // Stubs freed for reuse.
  uint64_t stat_tramp_reused;     // Stubs handed out again.
  uint64_t stat_reclaims;         // Stops that freed quarantined stubs.
  uint64_t stat_reclaim_deferred; // Threads that could still run a stub.
  // Stop signals (SIGURG) that interrupted the runtime's code or a stub.
  uint64_t stat_sig_in_probe;
  // Signal frames with a PC in a patch region or a trampoline found above
  // a stopped thread's stack, which the scan ignored (libdynpoc-test.so
  // only).
  uint64_t stat_scan_stale;
  // Probe runs during a GC cycle: with Go's write barrier on
  // (libdynpoc-test.so only, see test_gc_flag).
  uint64_t stat_run_in_gc;
  // 1 from a lease expiry until every site is restored, or until an agent
  // patches again and so takes over the sites left: an agent that saw the
  // expiry (stat_lease_expiries) waits for 0 before it reads the text.
  uint64_t restoring;
  // Stop requests sent with a fault signal (SIGSEGV or SIGBUS) to a thread
  // that blocks SIGURG.
  uint64_t stat_stw_alt;
  // Signals forwarded on a thread whose earlier forwarding never returned
  // (the handler left with siglongjmp).
  uint64_t stat_sig_fwd_stale;
  // Faults that came back to ours from every handler they were forwarded to,
  // and got the default action.
  uint64_t stat_sig_chain_loops;
  // Stop signals (SIGURG) of the runtime's own that were not forwarded to
  // Go, because the program runs with async preemption off (see
  // stw_handler).
  uint64_t stat_stw_urg_kept;

  // Fault isolation settings, written by the agent. fault_limit: aborted
  // runs after which a probe is disabled (0 means 1). run_budget_ns: the
  // CPU time a run may use, counted from when it has lasted run_budget_ns,
  // before the watchdog aborts it (0 means 20ms).
  uint64_t fault_limit;
  uint64_t run_budget_ns;
  // Test builds: the address of runtime.writeBarrier, whose first byte Go
  // sets while a GC cycle runs; 0 if unknown.
  uint64_t test_gc_flag;

  // Agent liveness. While lease_ns is nonzero, the agent must increment
  // heartbeat more often than every lease_ns; if it does not, the runtime
  // performs DYNPOC_OP_RESET and clears lease_ns. The runtime measures the
  // gaps with its own clock.
  uint64_t heartbeat;
  uint64_t lease_ns;

  uint32_t nsites; // Entries of sites in use, active or not.
  uint32_t pad_sites;
  struct dynpoc_site sites[DYNPOC_MAX_SITES];

  struct dynpoc_cmd cmd;
  struct dynpoc_probe probes[DYNPOC_MAX_PROBES];
  // Ring of reassigned slots' metadata; the agent writes entry
  // nretired % DYNPOC_MAX_RETIRED, then increments nretired.
  uint64_t nretired;
  struct dynpoc_remap retired[DYNPOC_MAX_RETIRED];

  struct dynpoc_bring out_ring;
  struct dynpoc_bring drop_ring;
  uint64_t stat_dn_runs;

  uint8_t out_ring_data[DYNPOC_OUT_RING_CAP];
  uint8_t drop_ring_data[DYNPOC_DROP_RING_CAP];
};

#endif
