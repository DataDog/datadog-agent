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

SEC("test/basename_filter_approver")
int test_basename_filter_approver() {
    assert_zero(basename_filter_approves(NULL, EVENT_OPEN, O_RDONLY), "no basename should approve nothing");

    // approved on the basename alone, whatever the flags
    struct basename_filter_t filter = {
        .event_mask = 1 << (EVENT_OPEN - 1),
    };
    assert_equals(basename_filter_approves(&filter, EVENT_OPEN, O_RDWR), BASENAME_APPROVER_TYPE, "open should be approved on the basename");
    assert_equals(basename_filter_approves(&filter, EVENT_OPEN, O_RDONLY), BASENAME_APPROVER_TYPE, "read-only open should be approved on the basename");
    assert_zero(basename_filter_approves(&filter, EVENT_CHMOD, 0), "chmod shouldn't be approved");

    // approved on the basename and the flags only
    filter.event_mask = 1 << (EVENT_CHMOD - 1);
    filter.open_flags = O_WRONLY;
    assert_equals(basename_filter_approves(&filter, EVENT_OPEN, O_WRONLY | O_CLOEXEC), BASENAME_FLAGS_APPROVER_TYPE, "write open should be approved on the flags");
    assert_zero(basename_filter_approves(&filter, EVENT_OPEN, O_RDWR), "read-write open shouldn't be approved");
    assert_zero(basename_filter_approves(&filter, EVENT_OPEN, O_RDONLY), "read-only open shouldn't be approved");
    assert_equals(basename_filter_approves(&filter, EVENT_CHMOD, 0), BASENAME_APPROVER_TYPE, "chmod should be approved on the basename");
    assert_zero(basename_filter_approves(&filter, EVENT_MKDIR, O_WRONLY), "the flags shouldn't approve another event type");

    // approved on the basename when read-only
    filter.open_flags = 0;
    filter.open_rdonly = 1;
    assert_equals(basename_filter_approves(&filter, EVENT_OPEN, O_RDONLY | O_CLOEXEC), BASENAME_FLAGS_APPROVER_TYPE, "read-only open should be approved");
    assert_zero(basename_filter_approves(&filter, EVENT_OPEN, O_RDWR), "read-write open shouldn't be approved");

    return 1;
}

#endif
