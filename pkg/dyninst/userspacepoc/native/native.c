// Map and helper runtime for the natively compiled dyninst program.
//
// Each run of the program executes on the private stack of a run context
// (struct dn_ctx), found from the stack pointer, which stands in for the
// CPU: the runtime uses no thread-local storage.
//
// BPF semantics are approximated as follows:
//   - ARRAY maps are plain shared arrays.
//   - PERCPU_ARRAY maps have one copy per run context. A context runs one
//     program at a time, which is the property the program relies on from
//     per-CPU storage; a thread usually gets the same context.
//   - HASH and LRU_HASH maps are open-addressing tables under a spinlock.
//     Values never move, but a deleted slot can be reused, so a pointer
//     returned by lookup can see another key's value if that key is deleted
//     and a new one inserted concurrently (BPF defers reuse through RCU).
//     LRU maps evict an arbitrary entry when full.
//   - RINGBUF maps are byte rings in the shared memory, in the format of
//     BPF_MAP_TYPE_RINGBUF records. Their locks and producer positions are
//     private: the agent can write the shared memory, so a producer never
//     waits on, or writes at, anything it finds there.
//   - bpf_probe_read_user is a copy whose faults the runtime's fault
//     handler turns into an error return (dynpoc_copy_user), so a bad
//     address returns -EFAULT, as in BPF.
//
// What the verifier guarantees for BPF (no faults, bounded run time) is
// enforced at run time instead: every run is a guarded run (dn_guarded),
// which a fault or the watchdog aborts. A run holds at most one lock and
// one ring reservation at a time, and the context records both, so an
// aborted run releases them.

#define _GNU_SOURCE
#include <errno.h>
#include <stdarg.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/syscall.h>
#include <sys/uio.h>

#include "bpf_helpers.h"
#include "native.h"
#include "../runtime/dynpoc.h"
#include "../runtime/sys.h"

#define DN_MAX_PERCPU 32

// Run contexts: DN_CTX_SIZE-aligned regions holding the context at the
// bottom, a guard page above it, and the stack the program runs on above
// that. The size is 64KiB, or 4 pages where pages are larger (arm64 kernels
// with 64KiB pages); dn_init sets it, before any probe runs.
static uintptr_t dn_ctx_size = 64u << 10;
#define DN_CTX_SIZE dn_ctx_size
#define DN_NCTX 512
#define DN_CTX_MAGIC 0x78746364u

struct dn_ctx {
  uint32_t magic;
  int busy;
  uint32_t tid;
  uint64_t cookie;
  uint8_t* percpu[DN_MAX_PERCPU];

  // Guarded runs. id (index + 1) is the value the context's runs store in
  // the locks they hold.
  int id;
  uint32_t inject;
  // Stack pointer dynpoc_guarded_abort resumes at; 0 outside a run.
  uint64_t recover_sp;
  // The lock the run holds or is acquiring, and the ring record it has
  // reserved and not committed: its header, data size, ring and position.
  int* lock;
  uint32_t* ring_hdr;
  uint32_t ring_size;
  struct dynpoc_bring* ring;
  uint64_t ring_pos;
  // run_seq counts runs; the watchdog sets abort_seq to the run it wants
  // stopped, so a late signal cannot stop the next run.
  uint64_t run_seq;
  uint64_t abort_seq;
  uint64_t abort_sent;
  // The run the watchdog is timing (see dn_watchdog), when the watchdog
  // first saw it, and the thread's CPU time when it started to count it
  // (WD_NO_CPU before).
  uint64_t wd_seq;
  uint64_t wd_seen;
  uint64_t wd_cpu0;
  int abort_sig;
  uint64_t abort_pc;
  uint64_t abort_addr;
};

struct dn_map {
  int type;
  uint32_t key_size;
  uint32_t value_size;
  uint32_t max_entries;
  // ARRAY: max_entries values, in data_len bytes. HASH: cap keys, cap
  // values, cap states.
  uint8_t* data;
  size_t data_len;
  // PERCPU_ARRAY: index into the contexts' percpu tables.
  int percpu_idx;
  // HASH.
  uint32_t cap; // Power of two.
  uint32_t count;
  uint8_t* keys;
  uint8_t* states; // 0 empty, 1 full, 2 deleted.
  int lock;
  // RINGBUF: the shared ring, and its private state.
  struct dynpoc_bring* ring;
  struct dn_ring* rpriv;
  uint8_t* ring_data;
  // ring_cap is the capacity of ring_data. The copy in the shared memory is
  // for the reader and is not trusted here.
  uint64_t ring_cap;
};

// The private state of a byte ring: the producers' lock and position.
struct dn_ring {
  int lock;
  uint64_t prod;
};
static struct dn_ring dn_out_ring, dn_drop_ring;

static struct dynpoc_shm* dn_shm;
static int dn_pid;
static int dn_next_percpu;
static struct dn_ctx* dn_ctxs[DN_NCTX];

// Returns the context whose stack the caller runs on. Helpers are only
// called by the program, which only runs on a context's stack.
static inline struct dn_ctx* dn_cur(void) {
  uintptr_t sp = (uintptr_t)__builtin_frame_address(0);
  struct dn_ctx* c = (struct dn_ctx*)(sp & ~(uintptr_t)(DN_CTX_SIZE - 1));
  return c->magic == DN_CTX_MAGIC ? c : NULL;
}

static struct dn_ctx* dn_ctx_new(int id) {
  // Over-allocate to align, then trim.
  size_t len = 2 * DN_CTX_SIZE;
  uint8_t* p = dp_mmap(NULL, len, PROT_READ | PROT_WRITE,
                       MAP_PRIVATE | MAP_ANONYMOUS | MAP_NORESERVE, -1, 0);
  if (dp_mmap_failed(p)) {
    return NULL;
  }
  uintptr_t a = ((uintptr_t)p + DN_CTX_SIZE - 1) & ~(uintptr_t)(DN_CTX_SIZE - 1);
  if (a > (uintptr_t)p) {
    dp_munmap(p, a - (uintptr_t)p);
  }
  uintptr_t end = (uintptr_t)p + len;
  if (end > a + DN_CTX_SIZE) {
    dp_munmap((void*)(a + DN_CTX_SIZE), end - (a + DN_CTX_SIZE));
  }
  if (dp_mprotect((void*)(a + (uintptr_t)dp_page_size), (size_t)dp_page_size,
                  PROT_NONE) != 0) {
    // Without the guard page, a deep run would overwrite the context.
    dp_munmap((void*)a, DN_CTX_SIZE);
    return NULL;
  }
  struct dn_ctx* c = (struct dn_ctx*)a;
  c->magic = DN_CTX_MAGIC;
  c->id = id;
  return c;
}

// The watchdog thread sleeps while no run is in progress (see watchdog_main
// in runtime.c): it sets dn_wd_sleeping, checks that no context is busy
// (dn_any_busy), and waits on the flag. A run claims its context, then
// reads the flag (dn_guarded), both sequentially consistent, like the
// watchdog's store and loads: either the watchdog sees the context busy, or
// the run sees the flag and wakes the watchdog.
uint32_t dn_wd_sleeping;

// FUTEX_WAKE | FUTEX_PRIVATE_FLAG: linux/futex.h conflicts with the BPF
// shim's types.
#define DN_FUTEX_WAKE_PRIVATE 129

int dn_any_busy(void) {
  for (uint32_t i = 0; i < DN_NCTX; i++) {
    struct dn_ctx* c = __atomic_load_n(&dn_ctxs[i], __ATOMIC_SEQ_CST);
    if (c && __atomic_load_n(&c->busy, __ATOMIC_SEQ_CST)) {
      return 1;
    }
  }
  return 0;
}

// Claims a context for a run on thread tid, preferring the one the thread
// used last. Returns NULL if all are busy. The claim is sequentially
// consistent (see dn_wd_sleeping). An idle context is taken before a new one
// is allocated, so that the contexts number at most the runs that were ever
// in progress at once, rather than grow with the threads that run probes.
static struct dn_ctx* dn_ctx_get(uint32_t tid) {
  for (uint32_t n = 0; n < DN_NCTX; n++) {
    uint32_t i = (tid + n) % DN_NCTX;
    struct dn_ctx* c = __atomic_load_n(&dn_ctxs[i], __ATOMIC_ACQUIRE);
    int idle = 0;
    if (c && __atomic_compare_exchange_n(&c->busy, &idle, 1, 0,
                                         __ATOMIC_SEQ_CST, __ATOMIC_RELAXED)) {
      return c;
    }
  }
  for (uint32_t n = 0; n < DN_NCTX; n++) {
    uint32_t i = (tid + n) % DN_NCTX;
    struct dn_ctx* c = __atomic_load_n(&dn_ctxs[i], __ATOMIC_ACQUIRE);
    if (!c) {
      c = dn_ctx_new((int)i + 1);
      if (!c) {
        return NULL;
      }
      c->busy = 1;
      struct dn_ctx* expected = NULL;
      if (__atomic_compare_exchange_n(&dn_ctxs[i], &expected, c, 0,
                                      __ATOMIC_SEQ_CST, __ATOMIC_ACQUIRE)) {
        return c;
      }
      dp_munmap(c, DN_CTX_SIZE);
      c = expected;
    }
    int idle = 0;
    if (__atomic_compare_exchange_n(&c->busy, &idle, 1, 0, __ATOMIC_SEQ_CST,
                                    __ATOMIC_RELAXED)) {
      return c;
    }
  }
  return NULL;
}

#ifdef DYNPOC_TEST
static void dn_test_fault(void);
#endif

// Locks hold the id of the context whose run holds them, so an aborted run
// releases a lock only if it actually got it. An abort can land between any
// two instructions of the run: the signal fences keep the compiler from
// moving the context's record of the lock past the lock's own change.
static void dn_lock(int* l) {
  struct dn_ctx* c = dn_cur();
  int id = c ? c->id : -1;
  if (c) {
    c->lock = l;
  }
  __atomic_signal_fence(__ATOMIC_SEQ_CST);
  for (;;) {
    int free = 0;
    if (__atomic_compare_exchange_n(l, &free, id, 0, __ATOMIC_ACQUIRE,
                                    __ATOMIC_RELAXED)) {
      break;
    }
    // Spin briefly, then yield the CPU: the holder may be descheduled, and
    // a waiter that burns its CPU would look like a hung run to the
    // watchdog.
    for (int spins = 0; __atomic_load_n(l, __ATOMIC_RELAXED); spins++) {
      if (spins < 128) {
#if defined(__x86_64__)
        __asm__ volatile("pause");
#else
        __asm__ volatile("yield");
#endif
      } else {
        dp_syscall(SYS_sched_yield, 0);
      }
    }
  }
#ifdef DYNPOC_TEST
  if (c && c->inject == DYNPOC_INJECT_LOCK) {
    dn_test_fault();
  }
#endif
}

static void dn_unlock(int* l) {
  __atomic_store_n(l, 0, __ATOMIC_RELEASE);
  __atomic_signal_fence(__ATOMIC_SEQ_CST);
  struct dn_ctx* c = dn_cur();
  if (c) {
    c->lock = NULL;
  }
}

static const struct dn_map_desc* dn_desc_by_state(struct dn_map** slot) {
  for (const struct dn_map_desc* d = dn_map_descs; d->name; d++) {
    if (d->state == slot) {
      return d;
    }
  }
  return NULL;
}

static const struct dn_map_desc* dn_desc_by_name(const char* name) {
  for (const struct dn_map_desc* d = dn_map_descs; d->name; d++) {
    if (strcmp(d->name, name) == 0) {
      return d;
    }
  }
  return NULL;
}

// The largest hash map: its table of 2 * max_entries slots, rounded up to a
// power of two, cannot overflow.
#define DN_MAX_HASH_ENTRIES (1u << 24)

// The length of a dp_calloc(n, size), for dp_munmap.
static size_t dn_alloc_len(size_t n, size_t size) {
  size_t len = n * size;
  return len ? len : 1;
}

static void dn_free(void* p, size_t n, size_t size) {
  if (p) {
    dp_munmap(p, dn_alloc_len(n, size));
  }
}

// Frees a map that no run can see.
static void dn_map_free(struct dn_map* m) {
  switch (m->type) {
  case BPF_MAP_TYPE_ARRAY:
    dn_free(m->data, m->data_len, 1);
    break;
  case BPF_MAP_TYPE_HASH:
  case BPF_MAP_TYPE_LRU_HASH:
    dn_free(m->keys, m->cap, m->key_size);
    dn_free(m->data, m->cap, m->value_size);
    dn_free(m->states, m->cap, 1);
    break;
  default:
    break;
  }
  dp_munmap(m, sizeof(*m));
}

// The index of map d in the contexts' percpu tables: d's position among the
// program's PERCPU_ARRAY maps, so that the copies two threads create at once,
// of which one is dropped, take the same index. A map without a descriptor
// takes one past them.
static int dn_percpu_index(const struct dn_map_desc* d) {
  int i = 0;
  for (const struct dn_map_desc* e = dn_map_descs; e->name; e++) {
    if (e == d) {
      return i;
    }
    if (e->type == BPF_MAP_TYPE_PERCPU_ARRAY) {
      i++;
    }
  }
  return i + __atomic_fetch_add(&dn_next_percpu, 1, __ATOMIC_RELAXED);
}

// Creates a map. An ARRAY map takes over reuse's buffer if it is large
// enough, zeroed; otherwise its buffer's size is a power of two, so that the
// buffers that programs of growing sizes leave behind (see dn_map_create)
// add up to less than the last one.
static struct dn_map* dn_map_new(const struct dn_map_desc* d, int type,
                                 uint32_t key_size, uint32_t value_size,
                                 uint32_t max_entries, struct dn_map* reuse) {
  struct dn_map* m = dp_calloc(1, sizeof(*m));
  if (!m) {
    return NULL;
  }
  m->type = type;
  m->key_size = key_size;
  m->value_size = value_size;
  m->max_entries = max_entries;
  switch (type) {
  case BPF_MAP_TYPE_ARRAY: {
    uint64_t len = (uint64_t)(max_entries ? max_entries : 1) * value_size;
    if (len > (1ull << 40)) {
      goto fail;
    }
    if (reuse && reuse->type == BPF_MAP_TYPE_ARRAY && reuse->data &&
        reuse->data_len >= len) {
      // Only [0, len) is read or written, and each reuse zeroes its own
      // length: zeroing the whole buffer would make its unused tail
      // resident.
      memset(reuse->data, 0, len);
      m->data = reuse->data;
      m->data_len = reuse->data_len;
    } else {
      size_t cap = 1;
      while (cap < len) {
        cap <<= 1;
      }
      m->data = dp_calloc(cap, 1);
      m->data_len = cap;
    }
    if (!m->data) {
      goto fail;
    }
    break;
  }
  case BPF_MAP_TYPE_PERCPU_ARRAY:
    m->percpu_idx = dn_percpu_index(d);
    if (m->percpu_idx >= DN_MAX_PERCPU) {
      goto fail;
    }
    break;
  case BPF_MAP_TYPE_HASH:
  case BPF_MAP_TYPE_LRU_HASH: {
    if (max_entries > DN_MAX_HASH_ENTRIES) {
      goto fail;
    }
    uint32_t cap = 16;
    while (cap < 2 * max_entries) {
      cap <<= 1;
    }
    m->cap = cap;
    m->keys = dp_calloc(cap, key_size);
    m->data = dp_calloc(cap, value_size);
    m->states = dp_calloc(cap, 1);
    if (!m->keys || !m->data || !m->states) {
      goto fail;
    }
    break;
  }
  case BPF_MAP_TYPE_RINGBUF:
    if (d && strcmp(d->name, "out_ringbuf") == 0) {
      m->ring = &dn_shm->out_ring;
      m->rpriv = &dn_out_ring;
      m->ring_data = dn_shm->out_ring_data;
      m->ring_cap = DYNPOC_OUT_RING_CAP;
    } else if (d && strcmp(d->name, "drop_notify_ringbuf") == 0) {
      m->ring = &dn_shm->drop_ring;
      m->rpriv = &dn_drop_ring;
      m->ring_data = dn_shm->drop_ring_data;
      m->ring_cap = DYNPOC_DROP_RING_CAP;
    }
    break;
  default:
    break;
  }
  return m;
fail:
  dn_map_free(m);
  return NULL;
}

struct dn_map* dn_map_init(struct dn_map** slot, int type, uint32_t key_size,
                           uint32_t value_size, uint32_t max_entries) {
  // Maps the agent does not size keep the capacity they declare.
  struct dn_map* m =
      dn_map_new(dn_desc_by_state(slot), type, key_size, value_size,
                 max_entries ? max_entries : 1, NULL /* reuse */);
  if (!m) {
    return NULL;
  }
  struct dn_map* expected = NULL;
  if (!__atomic_compare_exchange_n(slot, &expected, m, 0, __ATOMIC_ACQ_REL,
                                   __ATOMIC_ACQUIRE)) {
    // Another thread created the map first; no one saw this copy.
    dn_map_free(m);
    return expected;
  }
  return m;
}

static uint64_t dn_hash(const uint8_t* k, uint32_t n) {
  uint64_t h = 1469598103934665603ull;
  for (uint32_t i = 0; i < n; i++) {
    h = (h ^ k[i]) * 1099511628211ull;
  }
  return h;
}

// Returns the slot holding key, or -1. Caller holds the lock.
static int64_t dn_hash_find(struct dn_map* m, const void* key) {
  uint32_t mask = m->cap - 1;
  uint32_t i = (uint32_t)dn_hash(key, m->key_size) & mask;
  for (uint32_t n = 0; n < m->cap; n++, i = (i + 1) & mask) {
    if (m->states[i] == 0) {
      return -1;
    }
    if (m->states[i] == 1 &&
        memcmp(m->keys + (uint64_t)i * m->key_size, key, m->key_size) == 0) {
      return i;
    }
  }
  return -1;
}

// Removes the entry in slot i. Caller holds the lock. A lookup stops at an
// empty slot, so a removed entry leaves a tombstone, unless the next slot is
// empty: then no lookup needs to pass it, nor the tombstones just before it,
// which become empty too. (An entry inserted at slot p took the first slot
// from its home that held no entry, so every slot from its home to p held
// one then: none of them can become empty while it stays.) Without this,
// inserts and deletes of ever new keys (in_progress_calls is keyed by goid)
// turn every empty slot into a tombstone, and every miss scans the table.
static void dn_hash_remove(struct dn_map* m, uint32_t i) {
  uint32_t mask = m->cap - 1;
  m->count--;
  if (m->states[(i + 1) & mask] != 0) {
    m->states[i] = 2;
    return;
  }
  m->states[i] = 0;
  for (uint32_t j = (i - 1) & mask; m->states[j] == 2; j = (j - 1) & mask) {
    m->states[j] = 0;
  }
}

// Recounts the entries of the hash map whose lock is lock, if it is one, for
// a run aborted while holding it. The abort may have landed between an
// entry's change and the change of count: count would then drift from the
// entries, down to a wrap that refuses every insert. Other changes leave the
// table consistent: an insert sets the slot's state last, and a removal
// aborted while it clears tombstones leaves some of them in place.
static void dn_hash_repair(int* lock) {
  for (const struct dn_map_desc* d = dn_map_descs; d->name; d++) {
    struct dn_map* m = __atomic_load_n(d->state, __ATOMIC_ACQUIRE);
    if (!m || &m->lock != lock ||
        (m->type != BPF_MAP_TYPE_HASH && m->type != BPF_MAP_TYPE_LRU_HASH)) {
      continue;
    }
    uint32_t n = 0;
    for (uint32_t i = 0; i < m->cap; i++) {
      n += m->states[i] == 1;
    }
    m->count = n;
    return;
  }
}

void* dn_map_lookup(struct dn_map* m, const void* key) {
  if (!m) {
    return NULL;
  }
  switch (m->type) {
  case BPF_MAP_TYPE_ARRAY: {
    uint32_t k = *(const uint32_t*)key;
    if (k >= m->max_entries) {
      return NULL;
    }
    return m->data + (uint64_t)k * m->value_size;
  }
  case BPF_MAP_TYPE_PERCPU_ARRAY: {
    uint32_t k = *(const uint32_t*)key;
    if (k >= m->max_entries) {
      return NULL;
    }
    struct dn_ctx* c = dn_cur();
    if (!c) {
      return NULL;
    }
    uint8_t* base = c->percpu[m->percpu_idx];
    if (!base) {
      base = dp_calloc(m->max_entries, m->value_size);
      if (!base) {
        return NULL;
      }
      c->percpu[m->percpu_idx] = base;
    }
    return base + (uint64_t)k * m->value_size;
  }
  case BPF_MAP_TYPE_HASH:
  case BPF_MAP_TYPE_LRU_HASH: {
    dn_lock(&m->lock);
    int64_t i = dn_hash_find(m, key);
    dn_unlock(&m->lock);
    return i < 0 ? NULL : m->data + (uint64_t)i * m->value_size;
  }
  default:
    return NULL;
  }
}

long dn_map_update(struct dn_map* m, const void* key, const void* value,
                   uint64_t flags) {
  if (!m) {
    return -EINVAL;
  }
  switch (m->type) {
  case BPF_MAP_TYPE_ARRAY:
  case BPF_MAP_TYPE_PERCPU_ARRAY: {
    if (flags == BPF_NOEXIST) {
      return -EEXIST;
    }
    void* v = dn_map_lookup(m, key);
    if (!v) {
      return -E2BIG;
    }
    memcpy(v, value, m->value_size);
    return 0;
  }
  case BPF_MAP_TYPE_HASH:
  case BPF_MAP_TYPE_LRU_HASH: {
    dn_lock(&m->lock);
    int64_t i = dn_hash_find(m, key);
    if (i >= 0) {
      if (flags == BPF_NOEXIST) {
        dn_unlock(&m->lock);
        return -EEXIST;
      }
      memcpy(m->data + (uint64_t)i * m->value_size, value, m->value_size);
      dn_unlock(&m->lock);
      return 0;
    }
    if (flags == BPF_EXIST) {
      dn_unlock(&m->lock);
      return -ENOENT;
    }
    uint32_t mask = m->cap - 1;
    uint32_t h = (uint32_t)dn_hash(key, m->key_size) & mask;
    if (m->count >= m->max_entries) {
      if (m->type != BPF_MAP_TYPE_LRU_HASH) {
        dn_unlock(&m->lock);
        return -E2BIG;
      }
      // Evict the first live entry at or after the key's home slot.
      for (uint32_t n = 0, j = h; n < m->cap; n++, j = (j + 1) & mask) {
        if (m->states[j] == 1) {
          dn_hash_remove(m, j);
          break;
        }
      }
    }
    for (uint32_t n = 0, j = h; n < m->cap; n++, j = (j + 1) & mask) {
      if (m->states[j] != 1) {
        memcpy(m->keys + (uint64_t)j * m->key_size, key, m->key_size);
        memcpy(m->data + (uint64_t)j * m->value_size, value, m->value_size);
        __atomic_store_n(&m->states[j], 1, __ATOMIC_RELEASE);
        m->count++;
        dn_unlock(&m->lock);
        return 0;
      }
    }
    dn_unlock(&m->lock);
    return -E2BIG;
  }
  default:
    return -EINVAL;
  }
}

long dn_map_delete(struct dn_map* m, const void* key) {
  if (!m || (m->type != BPF_MAP_TYPE_HASH && m->type != BPF_MAP_TYPE_LRU_HASH)) {
    return -EINVAL;
  }
  dn_lock(&m->lock);
  int64_t i = dn_hash_find(m, key);
  if (i >= 0) {
    dn_hash_remove(m, (uint32_t)i);
  }
  dn_unlock(&m->lock);
  return i >= 0 ? 0 : -ENOENT;
}

static void dn_ring_copy(uint8_t* data, uint64_t cap, uint64_t pos,
                         const void* src, uint64_t n) {
  uint64_t off = pos & (cap - 1);
  uint64_t first = cap - off < n ? cap - off : n;
  memcpy(data + off, src, first);
  memcpy(data, (const uint8_t*)src + first, n - first);
}

long dn_ringbuf_output(struct dn_map* m, const void* data, uint64_t size,
                       uint64_t flags) {
  (void)flags;
  if (!m || !m->ring) {
    return -EINVAL;
  }
  struct dynpoc_bring* r = m->ring;
  uint64_t cap = m->ring_cap;
  if (size > cap / 2) {
    __atomic_fetch_add(&r->dropped, 1, __ATOMIC_RELAXED);
    return -E2BIG;
  }
  uint64_t total = 8 + ((size + 7) & ~7ull);
  struct dn_ring* rp = m->rpriv;
  dn_lock(&rp->lock);
  uint64_t prod = rp->prod;
  // The reader writes cons. A value past prod, or more than cap behind it,
  // makes the ring look full rather than letting a record overwrite unread
  // ones.
  uint64_t cons = __atomic_load_n(&r->cons, __ATOMIC_ACQUIRE);
  if (cons > prod || prod - cons > cap || prod - cons + total > cap) {
    dn_unlock(&rp->lock);
    __atomic_fetch_add(&r->dropped, 1, __ATOMIC_RELAXED);
    return -ENOSPC;
  }
  uint32_t* hdr = (uint32_t*)(m->ring_data + (prod & (cap - 1)));
  // Recorded before the record exists: an abort before prod moves marks a
  // header past prod, which the next producer overwrites.
  struct dn_ctx* c = dn_cur();
  if (c) {
    c->ring_size = (uint32_t)size;
    c->ring = r;
    c->ring_pos = prod;
    // Released after the fields an abort reads once it sees ring_hdr.
    __atomic_store_n(&c->ring_hdr, hdr, __ATOMIC_RELEASE);
  }
  __atomic_store_n(hdr, (uint32_t)size | DYNPOC_BRING_BUSY, __ATOMIC_RELAXED);
  rp->prod = prod + total;
  __atomic_store_n(&r->prod, prod + total, __ATOMIC_RELEASE);
  dn_unlock(&rp->lock);
#ifdef DYNPOC_TEST
  if (c && c->inject == DYNPOC_INJECT_RING) {
    dn_test_fault();
  }
#endif
  dn_ring_copy(m->ring_data, cap, prod + 8, data, size);
  __atomic_store_n(hdr, (uint32_t)size, __ATOMIC_RELEASE);
#ifdef DYNPOC_TEST
  if (c && c->inject == DYNPOC_INJECT_RING_COMMITTED) {
    dn_test_fault();
  }
#endif
  // Released so that the compiler cannot move it above the commit: an
  // abort in between would leave the header busy for good.
  if (c) {
    __atomic_store_n(&c->ring_hdr, NULL, __ATOMIC_RELEASE);
  }
  return 0;
}

long dn_probe_read_user(void* dst, uint32_t size, const void* src) {
  if (size == 0) {
    return 0;
  }
  if (dynpoc_copy_user(dst, src, size) != 0) {
    memset(dst, 0, size);
    return -EFAULT;
  }
  return 0;
}

long dn_loop(uint32_t n, long (*cb)(uint64_t, void*), void* ctx) {
  uint32_t i = 0;
  while (i < n) {
    long r = cb(i, ctx);
    i++;
    if (r) {
      break;
    }
  }
  return i;
}

uint64_t dn_ktime_get_ns(void) { return dp_now_ns(); }

uint64_t dn_get_current_pid_tgid(void) {
  struct dn_ctx* c = dn_cur();
  uint32_t tid = c ? c->tid : (uint32_t)dp_gettid();
  return ((uint64_t)dn_pid << 32) | tid;
}

uint64_t dn_get_attach_cookie(void* ctx) {
  (void)ctx;
  struct dn_ctx* c = dn_cur();
  return c ? c->cookie : 0;
}

void dn_printk(const char* fmt, ...) {
  va_list ap;
  va_start(ap, fmt);
  dp_vlog(fmt, ap);
  va_end(ap);
}

int dn_prog_entry(struct pt_regs* regs);

void dn_run(uint64_t cookie, const uint64_t* in) {
  struct dn_ctx* c = dn_cur();
  if (!c) {
    return;
  }
  struct pt_regs regs;
  memset(&regs, 0, sizeof(regs));
#if defined(__x86_64__)
  regs.ax = in[0];
  regs.dx = in[1];
  regs.cx = in[2];
  regs.bx = in[3];
  regs.si = in[4];
  regs.di = in[5];
  regs.bp = in[6];
  regs.sp = in[7];
  regs.r8 = in[8];
  regs.r9 = in[9];
  regs.r10 = in[10];
  regs.r11 = in[11];
  regs.r12 = in[12];
  regs.r13 = in[13];
  regs.r14 = in[14];
  regs.r15 = in[15];
  regs.ip = in[16];
#else
  for (int i = 0; i < 31; i++) {
    regs.regs[i] = in[i];
  }
  regs.sp = in[31];
  regs.pc = in[32];
#endif
  c->cookie = cookie;
  __atomic_fetch_add(&dn_shm->stat_dn_runs, 1, __ATOMIC_RELAXED);
  dn_prog_entry(&regs);
}

// Calls fn(arg) with the stack pointer at sp, after storing in *recover_sp
// the stack pointer at which dynpoc_guarded_abort makes it return 1
// instead of 0 (tramp_*.S).
int dynpoc_guarded_call(void (*fn)(void*), void* arg, void* sp,
                        uint64_t* recover_sp);

int dn_guarded(uint32_t tid, uint32_t inject, void (*fn)(void*), void* arg,
               struct dn_abort* ab) {
  struct dn_ctx* c = dn_ctx_get(tid);
  if (!c) {
    return DN_RUN_NOCTX;
  }
  if (__atomic_load_n(&dn_wd_sleeping, __ATOMIC_SEQ_CST) &&
      __atomic_exchange_n(&dn_wd_sleeping, 0, __ATOMIC_SEQ_CST)) {
    __atomic_fetch_add(&dn_shm->stat_watchdog_wakes, 1, __ATOMIC_RELAXED);
    dp_syscall(SYS_futex, &dn_wd_sleeping, DN_FUTEX_WAKE_PRIVATE, 1, NULL, NULL,
               0);
  }
  c->tid = tid;
  c->inject = inject;
  c->lock = NULL;
  c->ring_hdr = NULL;
  __atomic_fetch_add(&c->run_seq, 1, __ATOMIC_RELEASE);
  int aborted = dynpoc_guarded_call(fn, arg, (uint8_t*)c + DN_CTX_SIZE,
                                    &c->recover_sp);
  __atomic_store_n(&c->recover_sp, 0, __ATOMIC_RELEASE);
  if (aborted) {
    // The ring record first, while the run may still hold the ring's lock.
    // Until the record is committed, its header stays busy, which keeps the
    // reader, and so every other producer, out of its space: only the
    // abort changes it. An abort that lands after the commit, before
    // ring_hdr is cleared, finds the header committed and leaves it. The
    // header could only be busy again, with the same size, if the reader
    // had consumed the record and another producer reserved the same
    // space; the check of cons keeps that to the window between the load
    // and the exchange, in which the ring would have to wrap around.
    uint32_t* hdr = __atomic_load_n(&c->ring_hdr, __ATOMIC_ACQUIRE);
    if (hdr && __atomic_load_n(&c->ring->cons, __ATOMIC_ACQUIRE) <=
                   c->ring_pos) {
      uint32_t busy = c->ring_size | DYNPOC_BRING_BUSY;
      __atomic_compare_exchange_n(hdr, &busy,
                                  c->ring_size | DYNPOC_BRING_DISCARD, 0,
                                  __ATOMIC_RELEASE, __ATOMIC_RELAXED);
    }
    if (c->lock) {
      if (__atomic_load_n(c->lock, __ATOMIC_ACQUIRE) == c->id) {
        dn_hash_repair(c->lock);
      }
      int id = c->id;
      __atomic_compare_exchange_n(c->lock, &id, 0, 0, __ATOMIC_RELEASE,
                                  __ATOMIC_RELAXED);
    }
    ab->sig = c->abort_sig;
    ab->pc = c->abort_pc;
    ab->addr = c->abort_addr;
  }
  c->lock = NULL;
  c->ring_hdr = NULL;
  c->inject = 0;
  __atomic_store_n(&c->busy, 0, __ATOMIC_RELEASE);
  return aborted ? DN_RUN_ABORTED : DN_RUN_OK;
}

uint32_t dn_inject(void) {
  struct dn_ctx* c = dn_cur();
  return c ? c->inject : 0;
}

uint64_t dn_on_signal(int sig, uint64_t sp, uint64_t pc, uint64_t addr,
                      int watchdog) {
  // Only the runtime's code runs on a context's stack, so a signal taken
  // there interrupted a run. The address is checked against the contexts
  // rather than dereferenced: sp may point anywhere.
  uintptr_t base = sp & ~(uintptr_t)(DN_CTX_SIZE - 1);
  struct dn_ctx* c = NULL;
  for (uint32_t i = 0; i < DN_NCTX; i++) {
    struct dn_ctx* x = __atomic_load_n(&dn_ctxs[i], __ATOMIC_ACQUIRE);
    if ((uintptr_t)x == base) {
      c = x;
      break;
    }
  }
  if (!c || !__atomic_load_n(&c->busy, __ATOMIC_ACQUIRE)) {
    return 0;
  }
  uint64_t rsp = __atomic_load_n(&c->recover_sp, __ATOMIC_ACQUIRE);
  if (!rsp || c->tid != (uint32_t)dp_gettid()) {
    return 0;
  }
  if (watchdog && __atomic_load_n(&c->abort_seq, __ATOMIC_ACQUIRE) !=
                      __atomic_load_n(&c->run_seq, __ATOMIC_ACQUIRE)) {
    return 0;
  }
  c->abort_sig = watchdog ? 0 : sig;
  c->abort_pc = pc;
  c->abort_addr = watchdog ? 0 : addr;
  return rsp;
}

// No CPU time: the watchdog has not read the run's thread's yet, or cannot.
#define WD_NO_CPU UINT64_MAX

// CPU time of thread tid of this process, or WD_NO_CPU if it cannot be read.
static uint64_t dn_thread_cpu_ns(uint32_t tid) {
  // MAKE_THREAD_CPUCLOCK(tid, CPUCLOCK_SCHED) from the kernel's
  // posix-timers.h.
  long clk = (long)((~(unsigned long)tid) << 3) | 6;
  struct {
    long sec, nsec;
  } ts;
  if (dp_syscall(SYS_clock_gettime, clk, &ts) != 0) {
    return WD_NO_CPU;
  }
  return (uint64_t)ts.sec * 1000000000ull + (uint64_t)ts.nsec;
}

// The budget is CPU time, so that a run whose thread is not scheduled is
// not aborted. Reading a thread's CPU time is a system call, too slow for
// every run, so the watchdog only starts timing a run once it has lasted
// budget of wall time; it aborts the run once the thread has used budget
// of CPU time since then, or, if the thread's CPU time cannot be read, once
// another budget of wall time has passed.

// Runs do not read the clock: the watchdog times a run from when it first
// sees it, so it stops a run up to one of its periods late.
int dn_watchdog(uint64_t now, uint64_t budget, int sig) {
  int sent = 0;
  for (uint32_t i = 0; i < DN_NCTX; i++) {
    struct dn_ctx* c = __atomic_load_n(&dn_ctxs[i], __ATOMIC_ACQUIRE);
    if (!c || !__atomic_load_n(&c->busy, __ATOMIC_ACQUIRE) ||
        !__atomic_load_n(&c->recover_sp, __ATOMIC_ACQUIRE)) {
      continue;
    }
    uint64_t seq = __atomic_load_n(&c->run_seq, __ATOMIC_ACQUIRE);
    if (c->wd_seq != seq) {
      c->wd_seq = seq;
      c->wd_seen = now;
      c->wd_cpu0 = WD_NO_CPU;
      continue;
    }
    if (now - c->wd_seen < budget) {
      continue;
    }
    if (__atomic_load_n(&c->abort_seq, __ATOMIC_RELAXED) != seq) {
      uint64_t cpu = dn_thread_cpu_ns(c->tid);
      if (cpu == WD_NO_CPU) {
        if (now - c->wd_seen < 2 * budget) {
          continue;
        }
      } else if (c->wd_cpu0 == WD_NO_CPU) {
        c->wd_cpu0 = cpu;
        continue;
      } else if (cpu - c->wd_cpu0 < budget) {
        continue;
      }
    } else if (now - c->abort_sent < budget) {
      // Signal again every budget_ns: a signal can land before the run's
      // stack switch, where it does not stop the run.
      continue;
    }
    __atomic_store_n(&c->abort_seq, seq, __ATOMIC_RELEASE);
    c->abort_sent = now;
    if (dp_syscall(SYS_tgkill, dn_pid, c->tid, sig) == 0) {
      sent++;
    }
  }
  return sent;
}

#ifdef DYNPOC_TEST
// Test injections (enum dynpoc_test_inject).

static void dn_test_fault(void) {
  volatile uintptr_t bad = 16;
  (void)*(volatile uint64_t*)bad;
}

// Far more frames than fit on a context's stack.
static volatile int dn_test_depth = 1 << 20;

static int __attribute__((noinline)) dn_test_recurse(int n) {
  volatile char buf[1024];
  buf[0] = (char)n;
  int r = n < dn_test_depth ? dn_test_recurse(n + 1) : 0;
  // Using buf after the call keeps every frame alive.
  __asm__ volatile("" ::"r"(buf) : "memory");
  return r + buf[0];
}

void dn_test_misbehave(void) {
  switch (dn_inject()) {
  case DYNPOC_INJECT_SEGV:
    dn_test_fault();
    break;
  case DYNPOC_INJECT_HANG:
    for (;;) {
      __asm__ volatile("" ::: "memory");
    }
  case DYNPOC_INJECT_TRAP:
    __builtin_trap();
  case DYNPOC_INJECT_STACK:
    dn_test_recurse(0);
    break;
  case DYNPOC_INJECT_SPIN:
    // Long enough for signals and stops to land in the middle of runs.
    for (volatile int i = 0; i < 200000; i++) {
    }
    break;
  default:
    break;
  }
}
#endif

void dn_init(struct dynpoc_shm* shm, int pid) {
  dn_shm = shm;
  dn_pid = pid;
  if ((uintptr_t)dp_page_size * 4 > dn_ctx_size) {
    dn_ctx_size = (uintptr_t)dp_page_size * 4;
  }
  shm->out_ring.cap = DYNPOC_OUT_RING_CAP;
  shm->out_ring.data_offset = offsetof(struct dynpoc_shm, out_ring_data);
  shm->drop_ring.cap = DYNPOC_DROP_RING_CAP;
  shm->drop_ring.data_offset = offsetof(struct dynpoc_shm, drop_ring_data);
}

int dn_set_var(const char* name, uint64_t value) {
  for (const struct dn_var_desc* d = dn_var_descs; d->name; d++) {
    if (strcmp(d->name, name) != 0) {
      continue;
    }
    // The constants are `volatile const`, so they live in read-only data,
    // possibly on a page shared with code: they are written the way text
    // is, without making the page writable.
    if (d->size != 4 && d->size != 8) {
      return -EINVAL;
    }
    uint32_t v32 = (uint32_t)value;
    int r = dynpoc_write_ro(d->addr, d->size == 4 ? (const void*)&v32
                                                  : (const void*)&value,
                            d->size);
    if (r) {
      return r;
    }
    dn_reset_caches();
    return 0;
  }
  return -ENOENT;
}

void dn_maps_clear(void) {
  for (const struct dn_map_desc* d = dn_map_descs; d->name; d++) {
    struct dn_map* m = __atomic_load_n(d->state, __ATOMIC_ACQUIRE);
    if (!m ||
        (m->type != BPF_MAP_TYPE_HASH && m->type != BPF_MAP_TYPE_LRU_HASH)) {
      continue;
    }
    // No run is in progress (see DYNPOC_OP_CONFIG), but the lock orders the
    // clearing before later runs. dn_lock is for runs only: it finds the
    // caller's context from its stack.
    int free = 0;
    while (!__atomic_compare_exchange_n(&m->lock, &free, -1, 0,
                                        __ATOMIC_ACQUIRE, __ATOMIC_RELAXED)) {
      free = 0;
      dp_syscall(SYS_sched_yield, 0);
    }
    memset(m->states, 0, m->cap);
    m->count = 0;
    __atomic_store_n(&m->lock, 0, __ATOMIC_RELEASE);
  }
}

int dn_map_create(const char* name, uint32_t value_size,
                  uint32_t max_entries) {
  const struct dn_map_desc* d = dn_desc_by_name(name);
  if (!d) {
    return -ENOENT;
  }
  // The agent sizes and fills array maps only. Each of its programs creates
  // them again.
  if (d->type != BPF_MAP_TYPE_ARRAY) {
    return -EINVAL;
  }
  if (value_size == 0) {
    value_size = d->value_size;
  }
  // Probes using the program are not enabled yet, and the agent waited for
  // the runs of the previous one, so nothing should read the old map: the
  // new one takes over its buffer when it is large enough. Otherwise the old
  // map is leaked, buffer included, rather than freed: a stray run of the
  // old program would write to memory that something else now uses.
  struct dn_map* old = __atomic_load_n(d->state, __ATOMIC_ACQUIRE);
  struct dn_map* m =
      dn_map_new(d, d->type, d->key_size, value_size, max_entries, old);
  if (!m) {
    return -ENOMEM;
  }
  __atomic_store_n(d->state, m, __ATOMIC_RELEASE);
  return 0;
}

int dn_map_write(const char* name, uint64_t off, const void* data,
                 uint32_t len) {
  const struct dn_map_desc* d = dn_desc_by_name(name);
  if (!d) {
    return -ENOENT;
  }
  struct dn_map* m = *d->state;
  if (!m || m->type != BPF_MAP_TYPE_ARRAY) {
    return -EINVAL;
  }
  uint64_t size = (uint64_t)m->max_entries * m->value_size;
  if (off > size || len > size - off) {
    return -E2BIG;
  }
  memcpy(m->data + off, data, len);
  return 0;
}
