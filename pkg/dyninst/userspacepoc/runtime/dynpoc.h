// Protocol between the in-process runtime (libdynpoc.so) and the
// out-of-process agent: the requests the agent sends over the handoff
// socket (served by goload's control goroutine), and the shared memory the
// runtime writes and the agent reads. The Go mirror lives in internal/proto;
// the two must be kept in sync, and the agent checks the layout constants
// that the runtime publishes in the header.
//
// The shared memory goes one way: the runtime writes everything in it but
// the rings' cons, and the agent only reads the rest. The runtime's counters
// there (hits, inflight and the stat_ fields) are atomic adds whose results
// the runtime ignores, except that test builds (DYNPOC_TEST) pick which hits
// get an injected fault from the hit count. What the runtime acts on
// (probes, fault-handling tables, ring locks and positions, settings) is in
// its private memory, changed only by requests.

#ifndef DYNPOC_H
#define DYNPOC_H

#include <stdint.h>

#define DYNPOC_MAGIC 0x31434f504e5944ULL /* "DYNPOC1" little-endian. */
#define DYNPOC_VERSION 26

#define DYNPOC_ARCH_AMD64 1
#define DYNPOC_ARCH_ARM64 2

#define DYNPOC_MAX_PROBES 64
// The most data a request carries.
#define DYNPOC_REQ_DATA 65536
#define DYNPOC_DN_NAME_MAX 64
#define DYNPOC_MAX_SITES 64
#define DYNPOC_SITE_MAX_LEN 16
// The most bytes of a stub that a fault-handling entry covers.
#define DYNPOC_REMAP_MAX_LEN 256
#define DYNPOC_MAX_RETIRED 1024
// dynpoc_patch_rec flag: the record holds the expected live bytes.
#define DYNPOC_PATCH_EXPECT 1u
// A stub passes its probe's slot index in the low DYNPOC_PROBE_ID_BITS bits
// of the probe id and the slot's generation above them.
#define DYNPOC_PROBE_ID_BITS 6
#define DYNPOC_PROBE_GEN_MASK 0x3ffu
// Capacities of the byte rings that stand in for the dyninst program's
// BPF_MAP_TYPE_RINGBUF maps (out_ringbuf and drop_notify_ringbuf). They
// match the capacities those maps declare.
#define DYNPOC_OUT_RING_CAP (1u << 23)
#define DYNPOC_DROP_RING_CAP (1u << 14)

// Requests. Each is a struct dynpoc_req_hdr followed by len bytes of data;
// the runtime answers each with a struct dynpoc_resp, in order.
enum dynpoc_op {
  DYNPOC_OP_NONE = 0,
  // Sets the runtime's settings: data is a struct dynpoc_config. It starts
  // the installation of a program, sent while no probe runs, and also
  // empties the program's hash maps.
  DYNPOC_OP_CONFIG = 1,
  // Maps executable memory within branch range of addr; arg is the size.
  // result_addr receives the address. The memory is never writable through
  // that address (a memfd mapped twice, RX near the target and RW
  // elsewhere), unless memfd mappings cannot be executable, in which case
  // it falls back to an anonymous RWX mapping.
  DYNPOC_OP_ALLOC_NEAR = 2,
  // Copies data to addr, which must be in memory returned by
  // DYNPOC_OP_ALLOC_NEAR, through its writable alias. No synchronization
  // with other threads.
  DYNPOC_OP_WRITE = 3,
  // Sets the dyninst program's load-time constant named by data (a
  // NUL-terminated string) to arg.
  DYNPOC_OP_DN_VAR = 5,
  // (Re)creates the storage of the dyninst program's array map named by
  // data, with arg-byte values and lo entries, zero-filled.
  DYNPOC_OP_DN_MAP = 6,
  // Writes data[DYNPOC_DN_NAME_MAX:len] at byte offset addr of the array map
  // named by data[0:DYNPOC_DN_NAME_MAX].
  DYNPOC_OP_DN_MAP_WRITE = 7,
  // Disables every probe and restores every patched site to its original
  // bytes, in one stop of Go's world (see dynpoc_shm.sites). result_addr
  // receives the number of sites restored. An agent sends it when it
  // attaches, to take over from one that died, and the control goroutine
  // does the same when the agent's connection ends (arg
  // DYNPOC_RESET_CLOSED) or its lease expires (DYNPOC_RESET_LEASE).
  DYNPOC_OP_RESET = 8,
  // Frees the stub at addr, which DYNPOC_OP_ALLOC_NEAR returned, once no
  // thread can still run it; fails if a patched site branches to it.
  DYNPOC_OP_FREE = 9,
  // Patches the arg sites of data, an array of struct dynpoc_patch_rec
  // (program text), in one stop of Go's world: all of them, or none of
  // them. A failed request changes no site, unless putting back a site it
  // wrote failed too (-ENOTRECOVERABLE).
  DYNPOC_OP_PATCH_SET = 10,
  // Gives probe slot addr to a new probe, configured by data (a struct
  // dynpoc_probe_cfg), disabled and with no link and no fault-handling
  // entries. Its earlier entries move to a free retired entry: a thread
  // can still be in the earlier probe's stub. With none free, even after a
  // reclaim, it fails with -ENOSPC. result_addr receives the slot's new
  // generation.
  DYNPOC_OP_PROBE_SET = 11,
  // Sets the fault-handling entries of probe slot addr: data is a struct
  // dynpoc_remap. The displaced instructions and the trap stub must be in
  // stubs that are handed out.
  DYNPOC_OP_PROBE_REMAP = 12,
  // Sets the link of probe slot addr to arg (see struct probe's next).
  DYNPOC_OP_PROBE_LINK = 13,
  // Enables (arg 1) or disables (arg 0) probe slot addr.
  DYNPOC_OP_PROBE_ENABLE = 14,
  // Served by the control goroutine itself. LEASE: if the agent then sends
  // nothing for arg nanoseconds (0: no lease), the goroutine resets the
  // runtime and closes the connection. PING: does nothing; it keeps the
  // lease.
  DYNPOC_OP_LEASE = 15,
  DYNPOC_OP_PING = 16,
};

// DYNPOC_OP_RESET's arg.
#define DYNPOC_RESET_AGENT 0
#define DYNPOC_RESET_LEASE 1
#define DYNPOC_RESET_CLOSED 2

struct dynpoc_req_hdr {
  uint32_t op;
  uint32_t len;
  uint64_t addr;
  uint64_t arg;
  uint64_t lo;
  uint64_t hi;
};

struct dynpoc_resp {
  int64_t result; // 0 or a negative errno.
  uint64_t result_addr;
};

// DYNPOC_OP_CONFIG's data.
struct dynpoc_config {
  // Offsets inside runtime.g / runtime.m.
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
  // Fault isolation: aborted runs after which a probe is disabled (0 means
  // 1), and the CPU time a run may use, counted from when it has lasted
  // run_budget_ns, before the watchdog aborts it (0 means 20ms).
  uint64_t fault_limit;
  uint64_t run_budget_ns;
  // Test builds: the address of runtime.writeBarrier, whose first byte Go
  // sets while a GC cycle runs; 0 if unknown.
  uint64_t test_gc_flag;
};

// One site of DYNPOC_OP_PATCH_SET: the len bytes of data go at addr. lo and
// hi bound the patch region; [lo, hi) must be program text. With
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

// DYNPOC_OP_PROBE_SET's data. The handler runs the natively compiled
// dyninst program (pkg/dyninst/ebpf/event.c) with cookie as its attach
// cookie. The program sees the registers and stack as they are at
// inject_pc, where the probe runs: an entry probe's stub runs the prologue
// up to it first.
struct dynpoc_probe_cfg {
  uint64_t cookie;
  uint64_t inject_pc;
  uint32_t test_inject; // enum dynpoc_test_inject.
  uint32_t test_every;
};

// The fault-handling entries of a probe (DYNPOC_OP_PROBE_REMAP). The
// instructions the stub copied from the function (a line probe's displaced
// instructions, or the prologue an entry probe's stub runs first):
// reloc_len bytes at reloc_pc in the stub, copied with their lengths
// unchanged from orig_pc. A fault at reloc_pc + n
// (n < reloc_len) is reported to the Go runtime at orig_pc + n. reloc_pc is
// 0 if unused. amd64 line probes patched with an int3 at trap_pc: the
// runtime's SIGTRAP handler sends a thread that executed it to the stub at
// trap_stub. trap_pc is 0 if unused.
struct dynpoc_remap {
  uint64_t reloc_pc;
  uint64_t orig_pc;
  uint64_t reloc_len;
  uint64_t trap_pc;
  uint64_t trap_stub;
};

// What the runtime publishes about a probe slot.
struct dynpoc_probe_stat {
  uint64_t hits;
  // Fault isolation. A run that faults or exceeds the run budget is
  // aborted: the target continues as if the probe had not fired. faults
  // counts aborted runs; once it reaches the fault limit, the runtime
  // disables the probe and sets disabled, and the agent should unpatch the
  // site.
  uint64_t faults;
  uint32_t disabled;
  uint32_t last_sig;  // Signal that aborted the last run; 0 for the budget.
  uint64_t last_pc;   // PC of the last aborted run when it was stopped.
  uint64_t last_addr; // Faulting address (si_addr), if any.
  // The slot's generation, which DYNPOC_OP_PROBE_SET returned.
  uint32_t gen;
  // Handler calls between their check of enabled and the end of their run
  // (counted before the check): after it disables a probe, the agent waits
  // for zero before it reads the output ring for the last time, so that no
  // record of the probe is written after.
  uint32_t inflight;
  uint32_t enabled;
  uint32_t pad;
};

// A site of program text the runtime patched, with the bytes it replaced.
struct dynpoc_site {
  uint64_t addr;
  uint64_t lo, hi; // The patch request's bounds.
  uint32_t len;
  uint32_t active; // 1 while the text differs from orig.
  uint8_t orig[DYNPOC_SITE_MAX_LEN];
};

// A byte ring with the record format of BPF_MAP_TYPE_RINGBUF: each record
// is an 8-byte header (length, with bit 31 set while the producer is still
// writing) followed by the data, padded to 8 bytes. Producers serialize on a
// lock of the runtime's; the agent is the single consumer, and writes only
// cons.
#define DYNPOC_BRING_BUSY (1u << 31)
// Set on a record the producer abandoned (BPF_RINGBUF_DISCARD_BIT); the
// consumer skips it.
#define DYNPOC_BRING_DISCARD (1u << 30)
struct dynpoc_bring {
  uint64_t cons; // Written by the agent.
  uint64_t pad0[7];
  uint64_t prod; // A copy of the runtime's.
  uint64_t pad1[7];
  uint64_t cap;
  uint64_t dropped;
  uint64_t data_offset; // Of the data area from the start of the shm.
  uint64_t pad3[5];
};

struct dynpoc_shm {
  uint64_t magic;
  uint32_t version;
  uint32_t arch;
  uint64_t pid;
  uint64_t common_addr; // Address of the shared trampoline body.
  uint64_t shm_size;    // sizeof(struct dynpoc_shm), for layout checks.
  uint64_t exe_bias;    // The executable's load bias: 0 unless it is PIE.

  // Counters maintained by the runtime.
  // Stops of Go's world: the last and the longest (from just before the
  // stop to just after the start), the longest wait for the world to stop,
  // the totals, and the stops longer than 10ms.
  uint64_t stat_stw_rounds;
  uint64_t stat_stw_last_ns;
  uint64_t stat_stw_max_ns;
  uint64_t stat_stw_wait_max_ns;
  uint64_t stat_stw_total_ns;
  uint64_t stat_stw_wait_total_ns;
  uint64_t stat_stw_over_10ms;
  uint64_t stat_dropped;
  uint64_t stat_handler_calls;
  uint64_t stat_tramp_dual_mapped;    // Trampoline pages with W^X aliases.
  uint64_t stat_tramp_rwx;            // Fallback: anonymous RWX pages.
  uint64_t stat_sig_reinstalls;       // A chained handler found replaced.
  uint64_t stat_fault_remaps;         // Faults in displaced instructions.
  uint64_t stat_aborts_fault;         // Runs aborted by a fault.
  uint64_t stat_aborts_budget;        // Runs aborted by the watchdog.
  uint64_t stat_watchdog_signals;     // Signals the watchdog sent.
  uint64_t stat_probes_disabled;      // Probes disabled after faults.
  // Times the agent's lease ran out, and resets when a connection ended:
  // each counted once the reset restored every site.
  uint64_t stat_lease_expiries;
  uint64_t stat_closed_resets;
  uint64_t stat_sites_restored;       // Sites restored by DYNPOC_OP_RESET.
  uint64_t stat_copy_faults;          // Guarded reads of a bad address.
  uint64_t stat_trap_hits;            // int3 sites sent to their stubs.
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
  // Watchdog signals (SIGURG) that interrupted the runtime's code or a stub.
  uint64_t stat_sig_in_probe;
  // Probe runs during a GC cycle: with Go's write barrier on
  // (libdynpoc-test.so only, see test_gc_flag).
  uint64_t stat_run_in_gc;
  // Signals forwarded on a thread whose earlier forwarding never returned
  // (the handler left with siglongjmp).
  uint64_t stat_sig_fwd_stale;
  // Faults that came back to ours from every handler they were forwarded to,
  // and got the default action.
  uint64_t stat_sig_chain_loops;
  // SIGURGs of the runtime's own that were not forwarded to Go, because the
  // program runs with async preemption off (see urg_handler).
  uint64_t stat_stw_urg_kept;
  // Times the watchdog thread went to sleep, and was woken by a run.
  uint64_t stat_watchdog_sleeps;
  uint64_t stat_watchdog_wakes;
  uint64_t stat_dn_runs;

  uint32_t nsites; // Entries of sites in use, active or not.
  uint32_t pad_sites;
  struct dynpoc_site sites[DYNPOC_MAX_SITES];

  struct dynpoc_probe_stat probes[DYNPOC_MAX_PROBES];

  struct dynpoc_bring out_ring;
  struct dynpoc_bring drop_ring;

  uint8_t out_ring_data[DYNPOC_OUT_RING_CAP];
  uint8_t drop_ring_data[DYNPOC_DROP_RING_CAP];
};

#endif
