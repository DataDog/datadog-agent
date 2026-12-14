#ifndef _RATE_LIMITER_H_
#define _RATE_LIMITER_H_

#include "maps.h"
#include "constants/macros.h"
#include "structs/rate_limiter.h"

static __always_inline u8 rate_limiter_reset_period(u64 now, struct rate_limiter_ctx *rate_ctx_p) {
    u64 data = (now & ~RATE_LIMITER_COUNTER_MASK);
    rate_ctx_p->data = data;
    return 1;
}

static __always_inline u8 rate_limiter_allow_basic(u16 rate, u64 now, struct rate_limiter_ctx *rate_ctx_p, u64 delta) {
    if (delta > SEC_TO_NS(1)) { // if more than 1 sec ellapsed we reset the period
        return rate_limiter_reset_period(now, rate_ctx_p);
    }

    if (get_counter(rate_ctx_p) >= rate) { // if we already allowed more than rate
        return 0;
    } else {
        return 1;
    }
}

static __always_inline u8 rate_limiter_allow_apply(struct rate_limiter_ctx *rate_ctx_p, u16 rate, u64 now, u8 should_count) {
    u64 period = get_current_period(rate_ctx_p);
    u64 delta = now > period ? now - period : 0;
    u8 allow = rate_limiter_allow_basic(rate, now, rate_ctx_p, delta);
    if (allow && should_count) {
        inc_counter(rate_ctx_p, 1);
    }
    return (allow);
}

static __always_inline u8 array_limiter_allow(void *limiters, u32 key, u16 rate, u16 should_count) {
    u64 now = bpf_ktime_get_ns();

    struct rate_limiter_ctx *rate_ctx_p = bpf_map_lookup_elem(limiters, &key);
    if (!rate_ctx_p) { // should never happen since limiters is an array map
        return 0;
    }

    if (get_current_period(rate_ctx_p) == 0) {
        // If the rate limiter is not initialized, we initialize it now
        *rate_ctx_p = new_rate_limiter(now, should_count);
        return 1;
    }

    return rate_limiter_allow_apply(rate_ctx_p, rate, now, should_count);
}

static __always_inline u8 global_limiter_allow(u32 key, u16 rate, u16 should_count) {
    return array_limiter_allow(&global_rate_limiters, key, rate, should_count);
}

static __always_inline u8 pid_rate_limiter_allow(u16 rate, u16 should_count) {
    u64 now = bpf_ktime_get_ns();
    u32 pid = bpf_get_current_pid_tgid() >> 32;

    struct rate_limiter_ctx *rate_ctx_p = bpf_map_lookup_elem(&pid_rate_limiters, &pid);
    if (rate_ctx_p == NULL) {
        struct rate_limiter_ctx rate_ctx = new_rate_limiter(now, should_count);
        bpf_map_update_elem(&pid_rate_limiters, &pid, &rate_ctx, BPF_ANY);
        return 1;
    }

    return rate_limiter_allow_apply(rate_ctx_p, rate, now, should_count);
}

static __always_inline u8 activity_dump_rate_limiter_allow(u16 rate, u64 cookie, u64 now, u16 should_count) {
    if (now == 0) {
        now = bpf_ktime_get_ns();
    }

    struct rate_limiter_ctx *rate_ctx_p = bpf_map_lookup_elem(&activity_dump_rate_limiters, &cookie);
    if (rate_ctx_p == NULL) {
        struct rate_limiter_ctx rate_ctx = new_rate_limiter(now, should_count);
        bpf_map_update_elem(&activity_dump_rate_limiters, &cookie, &rate_ctx, BPF_ANY);
        return 1;
    }

    return rate_limiter_allow_apply(rate_ctx_p, rate, now, should_count);
}

#endif /* _RATE_LIMITER_H_ */
