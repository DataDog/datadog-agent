// Map and helper runtime for the natively compiled dyninst program.
//
// BPF semantics are approximated as follows:
//   - ARRAY maps are plain shared arrays.
//   - PERCPU_ARRAY maps are per-thread: a program run is never preempted by
//     another run on the same thread, which is the property the program
//     relies on from per-CPU storage.
//   - HASH and LRU_HASH maps are open-addressing tables under a spinlock.
//     Values never move, but a deleted slot can be reused, so a pointer
//     returned by lookup can see another key's value if that key is deleted
//     and a new one inserted concurrently (BPF defers reuse through RCU).
//     LRU maps evict an arbitrary entry when full.
//   - RINGBUF maps are byte rings in the shared memory, in the format of
//     BPF_MAP_TYPE_RINGBUF records.
//   - bpf_probe_read_user is process_vm_readv on the own process, so a bad
//     address returns -EFAULT instead of faulting.

#define _GNU_SOURCE
#include <errno.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/syscall.h>
#include <sys/uio.h>
#include <time.h>
#include <unistd.h>

#include "bpf_helpers.h"
#include "native.h"
#include "../runtime/dynpoc.h"

#define DN_MAX_PERTHREAD 32

struct dn_map {
  int type;
  uint32_t key_size;
  uint32_t value_size;
  uint32_t max_entries;
  // ARRAY: max_entries values. HASH: cap keys, cap values, cap states.
  uint8_t* data;
  // PERCPU_ARRAY: index into the per-thread table.
  int tls_idx;
  // HASH.
  uint32_t cap; // Power of two.
  uint32_t count;
  uint8_t* keys;
  uint8_t* states; // 0 empty, 1 full, 2 deleted.
  int lock;
  // RINGBUF.
  struct dynpoc_bring* ring;
  uint8_t* ring_data;
};

static struct dynpoc_shm* dn_shm;
static int dn_pid;
static int dn_next_tls;
static __thread uint8_t* dn_tls[DN_MAX_PERTHREAD];
static __thread uint64_t dn_cookie;
static __thread const struct dn_store* dn_stores;
static __thread uint32_t dn_nstores;

static void dn_lock(int* l) {
  while (__atomic_exchange_n(l, 1, __ATOMIC_ACQUIRE)) {
    while (__atomic_load_n(l, __ATOMIC_RELAXED)) {
#if defined(__x86_64__)
      __asm__ volatile("pause");
#else
      __asm__ volatile("yield");
#endif
    }
  }
}

static void dn_unlock(int* l) { __atomic_store_n(l, 0, __ATOMIC_RELEASE); }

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

static struct dn_map* dn_map_new(const struct dn_map_desc* d, int type,
                                 uint32_t key_size, uint32_t value_size,
                                 uint32_t max_entries) {
  struct dn_map* m = calloc(1, sizeof(*m));
  if (!m) {
    return NULL;
  }
  m->type = type;
  m->key_size = key_size;
  m->value_size = value_size;
  m->max_entries = max_entries;
  switch (type) {
  case BPF_MAP_TYPE_ARRAY:
    m->data = calloc(max_entries ? max_entries : 1, value_size);
    break;
  case BPF_MAP_TYPE_PERCPU_ARRAY:
    m->tls_idx = __atomic_fetch_add(&dn_next_tls, 1, __ATOMIC_RELAXED);
    if (m->tls_idx >= DN_MAX_PERTHREAD) {
      free(m);
      return NULL;
    }
    break;
  case BPF_MAP_TYPE_HASH:
  case BPF_MAP_TYPE_LRU_HASH: {
    uint32_t cap = 16;
    while (cap < 2 * max_entries) {
      cap <<= 1;
    }
    m->cap = cap;
    m->keys = calloc(cap, key_size);
    m->data = calloc(cap, value_size);
    m->states = calloc(cap, 1);
    break;
  }
  case BPF_MAP_TYPE_RINGBUF:
    if (d && strcmp(d->name, "out_ringbuf") == 0) {
      m->ring = &dn_shm->out_ring;
      m->ring_data = dn_shm->out_ring_data;
    } else if (d && strcmp(d->name, "drop_notify_ringbuf") == 0) {
      m->ring = &dn_shm->drop_ring;
      m->ring_data = dn_shm->drop_ring_data;
    }
    break;
  default:
    break;
  }
  return m;
}

struct dn_map* dn_map_init(struct dn_map** slot, int type, uint32_t key_size,
                           uint32_t value_size, uint32_t max_entries) {
  // Maps the agent does not size keep the capacity they declare.
  struct dn_map* m =
      dn_map_new(dn_desc_by_state(slot), type, key_size, value_size,
                 max_entries ? max_entries : 1);
  if (!m) {
    return NULL;
  }
  struct dn_map* expected = NULL;
  if (!__atomic_compare_exchange_n(slot, &expected, m, 0, __ATOMIC_ACQ_REL,
                                   __ATOMIC_ACQUIRE)) {
    // Lost a race with another thread; the PoC leaks m.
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
    uint8_t* base = dn_tls[m->tls_idx];
    if (!base) {
      base = calloc(m->max_entries, m->value_size);
      if (!base) {
        return NULL;
      }
      dn_tls[m->tls_idx] = base;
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
          m->states[j] = 2;
          m->count--;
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
    m->states[i] = 2;
    m->count--;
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
  uint64_t total = 8 + ((size + 7) & ~7ull);
  dn_lock((int*)&r->lock);
  uint64_t prod = r->prod;
  uint64_t cons = __atomic_load_n(&r->cons, __ATOMIC_ACQUIRE);
  if (prod - cons + total > r->cap) {
    dn_unlock((int*)&r->lock);
    __atomic_fetch_add(&r->dropped, 1, __ATOMIC_RELAXED);
    return -ENOSPC;
  }
  uint32_t* hdr = (uint32_t*)(m->ring_data + (prod & (r->cap - 1)));
  __atomic_store_n(hdr, (uint32_t)size | DYNPOC_BRING_BUSY, __ATOMIC_RELAXED);
  __atomic_store_n(&r->prod, prod + total, __ATOMIC_RELEASE);
  dn_unlock((int*)&r->lock);
  dn_ring_copy(m->ring_data, r->cap, prod + 8, data, size);
  __atomic_store_n(hdr, (uint32_t)size, __ATOMIC_RELEASE);
  return 0;
}

long dn_probe_read_user(void* dst, uint32_t size, const void* src) {
  if (size == 0) {
    return 0;
  }
  struct iovec local = {.iov_base = dst, .iov_len = size};
  struct iovec remote = {.iov_base = (void*)src, .iov_len = size};
  long r = syscall(SYS_process_vm_readv, dn_pid, &local, 1, &remote, 1, 0);
  if (r != (long)size) {
    memset(dst, 0, size);
    return -EFAULT;
  }
  uint64_t lo = (uint64_t)src, hi = lo + size;
  for (uint32_t i = 0; i < dn_nstores; i++) {
    uint64_t slo = dn_stores[i].addr, shi = slo + 8;
    uint64_t a = slo > lo ? slo : lo, b = shi < hi ? shi : hi;
    if (a < b) {
      memcpy((uint8_t*)dst + (a - lo),
             (const uint8_t*)&dn_stores[i].value + (a - slo), b - a);
    }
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

uint64_t dn_ktime_get_ns(void) {
  struct timespec ts;
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return (uint64_t)ts.tv_sec * 1000000000ull + (uint64_t)ts.tv_nsec;
}

uint64_t dn_get_current_pid_tgid(void) {
  return ((uint64_t)dn_pid << 32) | (uint32_t)syscall(SYS_gettid);
}

uint64_t dn_get_attach_cookie(void* ctx) {
  (void)ctx;
  return dn_cookie;
}

void dn_printk(const char* fmt, ...) {
  va_list ap;
  va_start(ap, fmt);
  vfprintf(stderr, fmt, ap);
  va_end(ap);
}

int dn_prog_entry(struct pt_regs* regs);

void dn_run(uint64_t cookie, const uint64_t* in, const struct dn_store* stores,
            uint32_t nstores) {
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
  dn_cookie = cookie;
  dn_stores = stores;
  dn_nstores = nstores;
  __atomic_fetch_add(&dn_shm->stat_dn_runs, 1, __ATOMIC_RELAXED);
  dn_prog_entry(&regs);
  dn_nstores = 0;
}

void dn_init(struct dynpoc_shm* shm, int pid) {
  dn_shm = shm;
  dn_pid = pid;
  shm->out_ring.cap = DYNPOC_OUT_RING_CAP;
  shm->out_ring.data_offset = offsetof(struct dynpoc_shm, out_ring_data);
  shm->drop_ring.cap = DYNPOC_DROP_RING_CAP;
  shm->drop_ring.data_offset = offsetof(struct dynpoc_shm, drop_ring_data);
}

// Returns the protection of the mapping containing addr, from
// /proc/self/maps.
static int dn_page_prot(uintptr_t addr) {
  FILE* f = fopen("/proc/self/maps", "re");
  if (!f) {
    return -errno;
  }
  char line[512];
  int prot = -ENOENT;
  while (fgets(line, sizeof(line), f)) {
    unsigned long lo, hi;
    char perms[5];
    if (sscanf(line, "%lx-%lx %4s", &lo, &hi, perms) != 3) {
      continue;
    }
    if (addr >= lo && addr < hi) {
      prot = (perms[0] == 'r' ? PROT_READ : 0) |
             (perms[1] == 'w' ? PROT_WRITE : 0) |
             (perms[2] == 'x' ? PROT_EXEC : 0);
      break;
    }
  }
  fclose(f);
  return prot;
}

int dn_set_var(const char* name, uint64_t value) {
  for (const struct dn_var_desc* d = dn_var_descs; d->name; d++) {
    if (strcmp(d->name, name) != 0) {
      continue;
    }
    // The constants are `volatile const`, so they live in read-only data,
    // possibly on a page shared with code: restore the page's protection
    // exactly.
    long ps = sysconf(_SC_PAGESIZE);
    uintptr_t page = (uintptr_t)d->addr & ~(uintptr_t)(ps - 1);
    if (((uintptr_t)d->addr + d->size - 1) / ps != page / ps) {
      return -EINVAL;
    }
    int prot = dn_page_prot(page);
    if (prot < 0) {
      return prot;
    }
    if (mprotect((void*)page, ps, prot | PROT_READ | PROT_WRITE)) {
      return -errno;
    }
    if (d->size == 4) {
      *(volatile uint32_t*)d->addr = (uint32_t)value;
    } else {
      *(volatile uint64_t*)d->addr = value;
    }
    if (mprotect((void*)page, ps, prot)) {
      return -errno;
    }
    return 0;
  }
  return -ENOENT;
}

int dn_map_create(const char* name, uint32_t value_size,
                  uint32_t max_entries) {
  const struct dn_map_desc* d = dn_desc_by_name(name);
  if (!d) {
    return -ENOENT;
  }
  if (value_size == 0) {
    value_size = d->value_size;
  }
  struct dn_map* m =
      dn_map_new(d, d->type, d->key_size, value_size, max_entries);
  if (!m) {
    return -ENOMEM;
  }
  // Probes using the program are not enabled yet, so nothing reads the old
  // state; the PoC leaks it.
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
  if (off + len > (uint64_t)m->max_entries * m->value_size) {
    return -E2BIG;
  }
  memcpy(m->data + off, data, len);
  return 0;
}
