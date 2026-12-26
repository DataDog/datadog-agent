// Native (userspace) stand-ins for the BPF headers that pkg/dyninst/ebpf
// includes. The dyninst program is compiled as ordinary C and linked into the
// in-process runtime; maps and helpers are implemented in native.c.
#ifndef __DN_BPF_HELPERS_H__
#define __DN_BPF_HELPERS_H__

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <string.h>

#if defined(__x86_64__)
#define bpf_target_x86
#define bpf_target_defined
#elif defined(__aarch64__)
#define bpf_target_arm64
#define bpf_target_defined
#else
#error "unsupported architecture"
#endif

typedef uint8_t u8;
typedef uint16_t u16;
typedef uint32_t u32;
typedef uint64_t u64;
typedef int8_t s8;
typedef int16_t s16;
typedef int32_t s32;
typedef int64_t s64;
typedef uint8_t __u8;
typedef uint16_t __u16;
typedef uint32_t __u32;
typedef uint64_t __u64;
typedef int8_t __s8;
typedef int16_t __s16;
typedef int32_t __s32;
typedef int64_t __s64;

#if defined(bpf_target_x86)
struct pt_regs {
  unsigned long r15, r14, r13, r12, bp, bx, r11, r10, r9, r8, ax, cx, dx, si,
      di, orig_ax, ip, cs, flags, sp, ss;
};
typedef struct pt_regs bpf_user_pt_regs_t;
#else
struct user_pt_regs {
  uint64_t regs[31];
  uint64_t sp;
  uint64_t pc;
  uint64_t pstate;
};
struct pt_regs {
  union {
    struct user_pt_regs user_regs;
    struct {
      uint64_t regs[31];
      uint64_t sp;
      uint64_t pc;
      uint64_t pstate;
    };
  };
};
typedef struct user_pt_regs bpf_user_pt_regs_t;
#endif

enum {
  BPF_MAP_TYPE_HASH = 1,
  BPF_MAP_TYPE_ARRAY = 2,
  BPF_MAP_TYPE_PERCPU_HASH = 5,
  BPF_MAP_TYPE_PERCPU_ARRAY = 6,
  BPF_MAP_TYPE_LRU_HASH = 9,
  BPF_MAP_TYPE_LRU_PERCPU_HASH = 10,
  BPF_MAP_TYPE_RINGBUF = 27,
};
enum { BPF_ANY = 0, BPF_NOEXIST = 1, BPF_EXIST = 2 };

// Map definitions keep their BPF shape, but every attribute becomes a pointer
// member whose type encodes the value, so the helpers below can recover map
// type, sizes and capacity at compile time. __uint(type, ...) also adds the
// pointer to the map's runtime state.
struct dn_map;
#define __uint(name, val) int(*name)[val]; DN_EXTRA_##name
#define __type(name, val) __typeof__(val)* name
#define DN_EXTRA_type struct dn_map* dn_state
#define DN_EXTRA_max_entries char dn_x_max_entries
#define DN_EXTRA_map_flags char dn_x_map_flags
#define DN_EXTRA_pinning char dn_x_pinning
#define SEC(name)
#define __weak __attribute__((weak))
#ifndef __always_inline
#define __always_inline inline __attribute__((always_inline))
#endif

#define DN_MAP_TYPE(m) ((int)(sizeof(*(m)->type) / sizeof(int)))
#define DN_MAP_MAX(m) ((uint32_t)(sizeof(*(m)->max_entries) / sizeof(int)))
// The map behind m's slot, created on first use. The slot is read once, with
// acquire order: dn_map_init publishes the map with a compare-and-swap.
#define DN_MAP(m)                                                              \
  dn_map_get(&(m)->dn_state, DN_MAP_TYPE(m), sizeof(*(m)->key),                \
             sizeof(*(m)->value), DN_MAP_MAX(m))
#define DN_RINGBUF(m)                                                          \
  dn_map_get(&(m)->dn_state, DN_MAP_TYPE(m), 0, 0, DN_MAP_MAX(m))

struct dn_map* dn_map_init(struct dn_map** slot, int type, uint32_t key_size,
                           uint32_t value_size, uint32_t max_entries);
static __always_inline struct dn_map* dn_map_get(struct dn_map** slot,
                                                 int type, uint32_t key_size,
                                                 uint32_t value_size,
                                                 uint32_t max_entries) {
  struct dn_map* m = __atomic_load_n(slot, __ATOMIC_ACQUIRE);
  return m ? m : dn_map_init(slot, type, key_size, value_size, max_entries);
}
void* dn_map_lookup(struct dn_map* m, const void* key);
long dn_map_update(struct dn_map* m, const void* key, const void* value,
                   uint64_t flags);
long dn_map_delete(struct dn_map* m, const void* key);
long dn_ringbuf_output(struct dn_map* m, const void* data, uint64_t size,
                       uint64_t flags);
long dn_probe_read_user(void* dst, uint32_t size, const void* src);
long dn_loop(uint32_t n, long (*cb)(uint64_t, void*), void* ctx);
uint64_t dn_ktime_get_ns(void);
uint64_t dn_get_current_pid_tgid(void);
uint64_t dn_get_attach_cookie(void* ctx);
void dn_printk(const char* fmt, ...);

#define bpf_map_lookup_elem(m, k) dn_map_lookup(DN_MAP(m), (k))
#define bpf_map_update_elem(m, k, v, f) dn_map_update(DN_MAP(m), (k), (v), (f))
#define bpf_map_delete_elem(m, k) dn_map_delete(DN_MAP(m), (k))
#define bpf_ringbuf_output(m, d, s, f) dn_ringbuf_output(DN_RINGBUF(m), (d), (s), (f))
#define bpf_probe_read_user(d, s, p) dn_probe_read_user((d), (s), (const void*)(p))
#define bpf_loop(n, cb, ctx, f) dn_loop((n), (long (*)(uint64_t, void*))(cb), (ctx))
#define bpf_ktime_get_ns() dn_ktime_get_ns()
#define bpf_get_current_pid_tgid() dn_get_current_pid_tgid()
#define bpf_get_attach_cookie(ctx) dn_get_attach_cookie(ctx)
#define bpf_printk(fmt, ...) dn_printk(fmt "\n", ##__VA_ARGS__)

#endif
