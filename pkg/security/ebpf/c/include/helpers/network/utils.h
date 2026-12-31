#ifndef _HELPERS_NETWORK_UTILS_H_
#define _HELPERS_NETWORK_UTILS_H_

static __always_inline void flip(struct flow_t *flow) {
    u64 tmp = 0;
    tmp = flow->tcp_udp.sport;
    flow->tcp_udp.sport = flow->tcp_udp.dport;
    flow->tcp_udp.dport = tmp;

    tmp = flow->saddr[0];
    flow->saddr[0] = flow->daddr[0];
    flow->daddr[0] = tmp;

    tmp = flow->saddr[1];
    flow->saddr[1] = flow->daddr[1];
    flow->daddr[1] = tmp;
}

// addr holds an in6_addr read as two host-order u64: ::ffff:0:0/96 puts the 0xffff marker in the
// low half of the second one
static __always_inline u8 is_ipv4_mapped_ipv6_addr(u64 *addr) {
    return addr[0] == 0 && (addr[1] & 0xffffffff) == 0xffff0000;
}

// SKB_LOAD_BYTES_SIZE sets size to len, the number of bytes to copy into the data array with bpf_skb_load_bytes. len
// must already be in [1, max], max being a constant not above the size of data.
//
// bpf_skb_load_bytes requires a length that the verifier can prove to be in [1, room left in the buffer]. Checking
// len in C isn't enough: the compiler is free to test a copy of len (for instance a zero extended one) and to pass
// the original register to the helper. The check is then valid C, but the verifier can't relate the two registers
// and rejects the program with "invalid zero-sized read". Whether this happens depends on the code generation, which
// changes with unrelated edits of the surrounding code.
//
// The length is therefore computed in assembly, on the register handed to the helper, with instructions that the
// verifier bounds on their own whatever the bounds checks done before:
//   - ((len - 1) & mask) + 1 is in [1, sizeof(data)] for the verifier, and equals len since len is in [1, max]. This
//     requires the size of data to be a power of two, which the static assertion below enforces.
//   - the final clamp brings the upper bound down to max, for the copies that don't start at the beginning of data.
//
// It uses __asm__ __volatile__ because asm_goto_workaround.h redefines volatile(...) so that asm volatile(...)
// compiles to an empty statement.
#define SKB_LOAD_BYTES_SIZE(size, len, data, max)                                                   \
    do {                                                                                            \
        _Static_assert((sizeof(data) & (sizeof(data) - 1)) == 0,                                    \
            "SKB_LOAD_BYTES_SIZE requires the size of data to be a power of two");                  \
        size = len;                                                                                 \
        __asm__ __volatile__(                                                                       \
            "%[size] += -1\n\t"                                                                     \
            "%[size] &= %[mask]\n\t" /* [0, sizeof(data) - 1] */                                    \
            "%[size] += 1\n\t" /* [1, sizeof(data)] */                                              \
            "if %[size] > %[max_size] goto +1\n\t"                                                  \
            "goto +1\n\t"                                                                           \
            "%[size] = %[max_size]\n\t" /* [1, max] */                                              \
            : [size] "+r"(size)                                                                     \
            : [mask] "i"(sizeof(data) - 1),                                                         \
              [max_size] "i"(max));                                                                 \
    } while (0)

#endif
