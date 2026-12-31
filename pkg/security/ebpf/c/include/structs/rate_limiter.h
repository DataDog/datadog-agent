#ifndef _STRUCTS_RATE_LIMITER_H_
#define _STRUCTS_RATE_LIMITER_H_

#define RATE_LIMITER_COUNTER_MASK 0xfffffllu

struct rate_limiter_ctx {
    /*
        data packs current_period start in the upper 44 bits (current_period & ~0xfffff,
        ~1.05ms resolution) and the 20-bit counter in the low 20 bits so concurrent
        increments near the u16 rate cap (65534) cannot wrap the counter to zero.
    */
    u64 data;
};

static __always_inline struct rate_limiter_ctx new_rate_limiter(u64 now, u32 counter) {
    return (struct rate_limiter_ctx) {
        .data = (now & ~RATE_LIMITER_COUNTER_MASK) | (counter & RATE_LIMITER_COUNTER_MASK),
    };
}

static __always_inline u64 get_current_period(struct rate_limiter_ctx *r) {
    return r->data & ~RATE_LIMITER_COUNTER_MASK;
}

static __always_inline u32 get_counter(struct rate_limiter_ctx *r) {
    return r->data & RATE_LIMITER_COUNTER_MASK;
}

static __always_inline void inc_counter(struct rate_limiter_ctx *r, u16 delta) {
    __sync_fetch_and_add(&r->data, delta);
}

#endif /* _STRUCTS_RATE_LIMITER_H_ */
