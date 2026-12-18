#ifndef _APPROVERS_TEST_H
#define _APPROVERS_TEST_H

#include "helpers/approvers.h"
#include "baloum.h"

SEC("test/flag_approver")
int test_flag_approver() {
    struct u64_flags_filter_t filter = {
        .flags = ((u64)1 << 3) | ((u64)1 << 31) | ((u64)1 << 62),
        .is_set = 1,
    };

    // volatile keeps the shift count a runtime value, as it is for a syscall argument
    volatile u64 value = 3;
    assert_equals(flag_approver(&filter, EVENT_PRCTL, value), APPROVED, "value 3 should be approved");

    value = 31;
    assert_equals(flag_approver(&filter, EVENT_PRCTL, value), APPROVED, "value 31 should be approved");

    value = 62;
    assert_equals(flag_approver(&filter, EVENT_PRCTL, value), APPROVED, "value 62 should be approved");

    // userspace sets bit (value % 64)
    value = 126;
    assert_equals(flag_approver(&filter, EVENT_PRCTL, value), APPROVED, "value 126 should be approved");

    // values sharing the low 5 bits of an approved value must not match
    value = 30;
    assert_equals(flag_approver(&filter, EVENT_PRCTL, value), DISCARDED, "value 30 should be discarded");

    value = 35;
    assert_equals(flag_approver(&filter, EVENT_PRCTL, value), DISCARDED, "value 35 should be discarded");

    value = 63;
    assert_equals(flag_approver(&filter, EVENT_PRCTL, value), DISCARDED, "value 63 should be discarded");

    filter.is_set = 0;
    value = 62;
    assert_equals(flag_approver(&filter, EVENT_PRCTL, value), DISCARDED, "unset filter should discard");

    return 1;
}

SEC("test/connect_bind_approvers")
int test_connect_bind_approvers() {
    u8 approved = 1;
    u16 connect_port = 443;
    u16 bind_port = 8080;
    u16 zero_port = 0;
    bpf_map_update_elem(&connect_port_approvers, &connect_port, &approved, BPF_ANY);
    bpf_map_update_elem(&connect_port_approvers, &zero_port, &approved, BPF_ANY);
    bpf_map_update_elem(&bind_port_approvers, &bind_port, &approved, BPF_ANY);

    u32 family_key = 0;
    struct u64_flags_filter_t unix_filter = {
        .flags = (u64)1 << AF_UNIX,
        .is_set = 1,
    };
    bpf_map_update_elem(&connect_addr_family_approvers, &family_key, &unix_filter, BPF_ANY);

    struct syscall_cache_t syscall = {};

    syscall = (struct syscall_cache_t){
        .type = EVENT_CONNECT,
        .retval = 0,
        .connect = {
            .family = AF_INET,
            .port = htons(443),
            .protocol = IPPROTO_TCP,
        },
    };
    assert_equals(connect_approvers(&syscall), APPROVED, "connect AF_INET port 443 should be approved");

    syscall.connect.family = AF_INET6;
    assert_equals(connect_approvers(&syscall), APPROVED, "connect AF_INET6 port 443 should be approved");

    syscall = (struct syscall_cache_t){
        .type = EVENT_BIND,
        .retval = 0,
        .bind = {
            .family = AF_INET,
            .port = htons(8080),
            .protocol = IPPROTO_TCP,
        },
    };
    assert_equals(bind_approvers(&syscall), APPROVED, "bind AF_INET port 8080 should be approved");

    syscall = (struct syscall_cache_t){
        .type = EVENT_CONNECT,
        .retval = -EACCES,
        .connect = {
            .family = AF_INET,
            .port = 0,
            .protocol = IPPROTO_TCP,
        },
    };
    assert_equals(connect_approvers(&syscall), DISCARDED, "connect port 0 with -EACCES should be discarded");

    syscall = (struct syscall_cache_t){
        .type = EVENT_CONNECT,
        .retval = 0,
        .connect = {
            .family = AF_UNIX,
            .port = htons(8080),
        },
    };
    assert_equals(connect_approvers(&syscall), APPROVED, "connect AF_UNIX should be approved by family filter");

    syscall = (struct syscall_cache_t){
        .type = EVENT_BIND,
        .retval = 0,
        .bind = {
            .family = AF_UNIX,
            .port = htons(8080),
        },
    };
    assert_equals(bind_approvers(&syscall), DISCARDED, "bind AF_UNIX should not match inet port approver or sampling");

    syscall = (struct syscall_cache_t){
        .type = EVENT_CONNECT,
        .retval = -EACCES,
        .connect = {
            .family = AF_INET,
            .port = htons(9001),
            .protocol = IPPROTO_TCP,
            .addr = { 0x0100007f, 0 },
        },
    };
    assert_equals(connect_approvers(&syscall), DISCARDED, "failed connect (-EACCES) must not be sampled");

    syscall.retval = -EINPROGRESS;
    assert_equals(connect_approvers(&syscall), SAMPLED, "first -EINPROGRESS connect should be sampled");
    assert_equals(connect_approvers(&syscall), DISCARDED, "duplicate connect to same endpoint should be deduped");

    syscall.connect.port = htons(9002);
    syscall.retval = -EAGAIN;
    assert_equals(connect_approvers(&syscall), SAMPLED, "first -EAGAIN connect should be sampled");

    syscall = (struct syscall_cache_t){
        .type = EVENT_BIND,
        .retval = -EINPROGRESS,
        .bind = {
            .family = AF_INET,
            .port = htons(9003),
            .protocol = IPPROTO_TCP,
            .addr = { 0x0100007f, 0 },
        },
    };
    assert_equals(bind_approvers(&syscall), DISCARDED, "non-zero retval bind must not be sampled");

    syscall.retval = 0;
    assert_equals(bind_approvers(&syscall), SAMPLED, "subsequent successful bind to same endpoint should be sampled");
    assert_equals(bind_approvers(&syscall), DISCARDED, "duplicate successful bind should be deduped");

    u32 current_tgid = bpf_get_current_pid_tgid() >> 32;
    u32 is_kthread = 1;
    bpf_map_update_elem(&kernel_thread_pids, &current_tgid, &is_kthread, BPF_ANY);

    syscall = (struct syscall_cache_t){
        .type = EVENT_CONNECT,
        .retval = 0,
        .connect = {
            .family = AF_INET,
            .port = htons(9004),
            .protocol = IPPROTO_TCP,
            .addr = { 0x0100007f, 0 },
        },
    };
    assert_equals(connect_approvers(&syscall), DISCARDED, "kworker connect without io_uring pid_tgid should be discarded");

    syscall.connect.pid_tgid = ((u64)(current_tgid + 100) << 32) | (current_tgid + 100);
    assert_equals(connect_approvers(&syscall), SAMPLED, "io_uring connect on kworker should sample for submitter tgid");

    return 1;
}

#if USE_RING_BUFFER == 1
SEC("test/dynamic_sampling_admission")
int test_dynamic_sampling_admission() {
    u32 selector_key = EVENT_SAMPLE_MONITOR_KEY;
    u32 zero = 0;
    bpf_map_update_elem(&buffer_selector, &selector_key, &zero, BPF_ANY);

    u16 rate = 10;
    u8 threshold = 50;

    baloum_sleep(SEC_TO_NS(2));
    for (int i = 0; i < 50; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, rate, threshold), 1, "Zone 1 under boost cap should allow");
    }
    for (int i = 0; i < 5; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, rate, threshold), 0, "Zone 1 above boost cap should drop");
    }

    // New 1s window: admit 15 events in Zone 1 (10% pressure), then jump to Zone 2 (50% pressure)
    // within the same second. Since 15 >= rate (10) on the shared limiter_key, Zone 2 must drop immediately.
    baloum_sleep(SEC_TO_NS(2));
    for (int i = 0; i < 15; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, rate, threshold), 1, "Zone 1 should allow up to boost cap");
    }
    // Next 3 calls mocked at 50% pressure by the Go test driver:
    for (int i = 0; i < 3; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, rate, threshold), 0, "Zone 2 after Zone 1 consumed >= rate tokens in same second must drop");
    }

    // New 1s window in Zone 2 (50% pressure): allows exactly rate (10), drops excess.
    baloum_sleep(SEC_TO_NS(2));
    for (int i = 0; i < 10; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, rate, threshold), 1, "Zone 2 under rate should allow");
    }
    for (int i = 0; i < 4; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, rate, threshold), 0, "Zone 2 above rate should drop");
    }

    baloum_sleep(SEC_TO_NS(2));
    for (int i = 0; i < 3; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, rate, threshold), 0, "Zone 3 critical pressure must drop");
    }
    {
        u32 k = EVENT_OPEN;
        struct event_sample_stats_t *s = bpf_map_lookup_elem(&fb_event_sample_stats, &k);
        assert_not_zero(s != NULL, "fb_event_sample_stats entry missing");
        assert_equals(s->max_pressure, 100, "max_pressure should round 99.6% usage to 100");
        s->max_pressure = 0;
    }
    assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, rate, threshold), 0, "Zone 3 >100% pressure must drop");

    // Verify rate == 0 remains unlimited in Zone 1 and Zone 2, while Zone 3 still drops.
    baloum_sleep(SEC_TO_NS(2));
    assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, threshold), 1, "rate == 0 in Zone 1 should allow");
    assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, threshold), 1, "rate == 0 in Zone 2 should allow");
    assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, threshold), 0, "rate == 0 in Zone 3 should still drop");

    u32 open_key = EVENT_OPEN;
    struct event_sample_stats_t *stats = bpf_map_lookup_elem(&fb_event_sample_stats, &open_key);
    assert_not_zero(stats != NULL, "fb_event_sample_stats entry missing");
    assert_equals(stats->sent_below_threshold, 66, "unexpected sent_below_threshold count");
    assert_equals(stats->dropped_below_threshold, 5, "unexpected dropped_below_threshold count");
    assert_equals(stats->allowed_between, 11, "unexpected allowed_between count");
    assert_equals(stats->dropped_between, 7, "unexpected dropped_between count");
    assert_equals(stats->dropped_above_critical, 5, "unexpected dropped_above_critical count");
    assert_equals(stats->max_pressure, 100, "max_pressure should clamp >100% usage to 100");

    {
        u32 rl_key = OPEN_SAMPLE_LIMITER;
        struct rate_limiter_ctx *rl = bpf_map_lookup_elem(&global_rate_limiters, &rl_key);
        assert_not_zero(rl != NULL, "global_rate_limiters entry missing");
        u64 now_ns = bpf_ktime_get_ns();
        rl->data = (now_ns & ~RATE_LIMITER_COUNTER_MASK) | 65536;
        assert_equals(global_limiter_allow(OPEN_SAMPLE_LIMITER, 65534, 1), 0, "counter at 65536 must not wrap to 0");
    }

    return 1;
}
#endif

#endif
