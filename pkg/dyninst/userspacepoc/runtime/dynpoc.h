// Shared-memory protocol between the in-process runtime (libdynpoc.so) and
// the out-of-process agent. The Go mirror lives in internal/proto; the two
// must be kept in sync, and the agent checks the layout constants that the
// runtime publishes in the header.

#ifndef DYNPOC_H
#define DYNPOC_H

#include <stdint.h>

#define DYNPOC_MAGIC 0x31434f504e5944ULL /* "DYNPOC1" little-endian. */
#define DYNPOC_VERSION 4

#define DYNPOC_ARCH_AMD64 1
#define DYNPOC_ARCH_ARM64 2

#define DYNPOC_MAX_PROBES 64
#define DYNPOC_MAX_ARGS 8
#define DYNPOC_STR_MAX 64
#define DYNPOC_CMD_DATA 4096
#define DYNPOC_RING_SLOTS 65536 /* Must be a power of two. */
#define DYNPOC_DN_NAME_MAX 64
#define DYNPOC_MAX_FX_STORES 4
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
  // Copies cmd.data[0:len] to cmd.addr (program text) while every other
  // thread is stopped, and only once no stopped thread has a PC strictly
  // inside (cmd.lo, cmd.hi) and none is in a nested signal handler.
  DYNPOC_OP_PATCH = 4,
  // Sets the dyninst program's load-time constant named by cmd.data (a
  // NUL-terminated string) to cmd.arg.
  DYNPOC_OP_DN_VAR = 5,
  // (Re)creates the storage of the dyninst program's array map named by
  // cmd.data, with cmd.arg-byte values and cmd.lo entries, zero-filled.
  DYNPOC_OP_DN_MAP = 6,
  // Writes cmd.data[DYNPOC_DN_NAME_MAX:len] at byte offset cmd.addr of the
  // array map named by cmd.data[0:DYNPOC_DN_NAME_MAX].
  DYNPOC_OP_DN_MAP_WRITE = 7,
};

// How a probe's handler reports a hit.
enum dynpoc_mode {
  // Copies the configured argument registers into a ring event.
  DYNPOC_MODE_ARGS = 0,
  // Runs the natively compiled dyninst program (pkg/dyninst/ebpf/event.c)
  // with probe.cookie as its attach cookie.
  DYNPOC_MODE_DYNINST = 1,
};

// Registers that the prologue emulation can store.
enum dynpoc_fx_reg {
  DYNPOC_FX_FP = 1, // rbp / x29 as of the handler point.
  DYNPOC_FX_LR = 2, // x30 (arm64 only).
};

// One store the prologue performs between the handler point and the
// injection PC: [entry SP + sp_off] = reg.
struct dynpoc_fx_store {
  int32_t sp_off;
  uint32_t reg;
};

enum dynpoc_arg_kind {
  DYNPOC_ARG_INT = 1,    // One register, captured as a 64-bit value.
  DYNPOC_ARG_STRING = 2, // reg0 holds the pointer, reg1 the length.
  DYNPOC_ARG_FLOAT = 3,  // reg0 is a float register; low 64 bits captured.
};

// Register indices are ABIInternal argument indices: integer registers on
// amd64 RAX RBX RCX RDI RSI R8 R9 R10 R11, on arm64 R0..R15; float
// registers X0..X14 on amd64, F0..F15 on arm64.
struct dynpoc_arg {
  uint32_t kind;
  uint32_t reg0;
  uint32_t reg1;
  uint32_t pad;
};

struct dynpoc_probe {
  uint64_t enabled;
  uint32_t nargs;
  uint32_t mode; // enum dynpoc_mode.
  struct dynpoc_arg args[DYNPOC_MAX_ARGS];
  uint64_t hits;

  // DYNPOC_MODE_DYNINST: the program sees the registers as they will be at
  // inject_pc, which lies after the frame setup of the prologue. The
  // handler runs at the function entry (after the stack-bound check), so it
  // emulates the prologue: it performs the prologue's stores (which the
  // prologue repeats with the same values), then reports SP as entry SP +
  // sp_delta and, if fp_set, FP as entry SP + fp_off.
  uint64_t cookie;
  uint64_t inject_pc;
  int32_t sp_delta;
  int32_t fp_off;
  uint32_t fp_set;
  uint32_t nstores;
  struct dynpoc_fx_store stores[DYNPOC_MAX_FX_STORES];

  // Address of the instruction the stub displaced, and its original
  // address. A fault at reloc_pc is reported to the Go runtime at orig_pc.
  // 0 if unused.
  uint64_t reloc_pc;
  uint64_t orig_pc;
};

// A byte ring with the record format of BPF_MAP_TYPE_RINGBUF: each record
// is an 8-byte header (length, with bit 31 set while the producer is still
// writing) followed by the data, padded to 8 bytes. Producers serialize on
// lock; the agent is the single consumer.
#define DYNPOC_BRING_BUSY (1u << 31)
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

#define DYNPOC_EV_STR_FAULT 1u
#define DYNPOC_EV_STR_TRUNC 2u

struct dynpoc_event {
  uint64_t seq; // Ring sequence number; owned by the ring protocol.
  uint32_t probe_id;
  uint32_t tid;
  uint64_t goid;
  uint64_t ts_ns;
  uint32_t nvals;
  uint32_t flags;
  uint64_t vals[DYNPOC_MAX_ARGS];
  uint32_t str_len;
  uint32_t pad0;
  char str[DYNPOC_STR_MAX];
  uint8_t pad1[80];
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
  uint64_t ring_offset; // offsetof(struct dynpoc_shm, ring).

  // Offsets inside runtime.g / runtime.m, written by the agent before
  // DYNPOC_OP_CONFIG.
  uint64_t off_g_m;
  uint64_t off_m_g0;
  uint64_t off_g_sched_sp;
  uint64_t off_g_stack_hi;
  uint64_t off_g_goid;
  uint64_t off_m_procid; // Thread id of the M; 0 if unknown.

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
  uint64_t stat_read_errors;
  uint64_t stat_retry_pc_inside;
  uint64_t stat_retry_nested;
  uint64_t stat_retry_timeout;
  uint64_t stat_text_writes_procmem;  // Text writes through /proc/self/mem.
  uint64_t stat_text_writes_mprotect; // Fallback: mprotect RWX + store.
  uint64_t stat_tramp_dual_mapped;    // Trampoline pages with W^X aliases.
  uint64_t stat_tramp_rwx;            // Fallback: anonymous RWX pages.
  uint64_t stat_sig_reinstalls;       // A chained handler found replaced.
  uint64_t stat_fault_remaps;         // Faults in displaced instructions.

  struct dynpoc_cmd cmd;
  struct dynpoc_probe probes[DYNPOC_MAX_PROBES];

  struct dynpoc_bring out_ring;
  struct dynpoc_bring drop_ring;
  uint64_t stat_dn_runs;

  uint64_t ring_head;
  uint64_t pad_head[7];
  struct dynpoc_event ring[DYNPOC_RING_SLOTS];
  uint8_t out_ring_data[DYNPOC_OUT_RING_CAP];
  uint8_t drop_ring_data[DYNPOC_DROP_RING_CAP];
};

#endif
