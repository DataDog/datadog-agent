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

SEC("test/open_sample")
int test_open_sample() {
    u32 tgid = bpf_get_current_pid_tgid() >> 32;
    struct path_key_t exe = { .ino = 1, .mount_id = 1 };
    bpf_map_update_elem(&pid_path_keys, &tgid, &exe, BPF_ANY);

    // The kernel offsets are zero here: a dentry starts with its superblock,
    // which starts with the magic of its filesystem.
    u64 *sb = baloum_malloc(sizeof(u64));
    *sb = 0xef53; // ext4
    u64 *dentry = baloum_malloc(sizeof(u64));
    *dentry = (u64)sb;

    struct syscall_cache_t *syscall = baloum_malloc(sizeof(*syscall));
    syscall->type = EVENT_OPEN;
    syscall->open.file.path_key.ino = 2;
    syscall->open.file.path_key.mount_id = 1;

    syscall->open.flags = O_RDONLY | O_CLOEXEC | O_NONBLOCK;
    assert_equals(approve_open_sample((struct dentry *)dentry, &syscall->open.file, syscall), SAMPLED, "first open with O_NONBLOCK should be sampled");
    assert_equals(approve_open_sample((struct dentry *)dentry, &syscall->open.file, syscall), DISCARDED, "duplicate open with O_NONBLOCK should be deduped");

    syscall->open.file.path_key.ino = 3;
    assert_equals(approve_open_sample((struct dentry *)dentry, &syscall->open.file, syscall), SAMPLED, "open of another file with O_NONBLOCK should be sampled");
    syscall->open.file.path_key.ino = 4;
    assert_equals(approve_open_sample((struct dentry *)dentry, &syscall->open.file, syscall), DISCARDED, "open with O_NONBLOCK past the rate should be discarded");
    syscall->open.file.path_key.ino = 2;

    syscall->open.flags = O_RDONLY | O_CLOEXEC;
    assert_equals(approve_open_sample((struct dentry *)dentry, &syscall->open.file, syscall), SAMPLED, "first open without O_NONBLOCK should be sampled");
    syscall->open.flags = O_RDWR;
    assert_equals(approve_open_sample((struct dentry *)dentry, &syscall->open.file, syscall), DISCARDED, "duplicate open without O_NONBLOCK should be deduped");

    baloum_sleep(SEC_TO_NS(2)); // past the TTL, in a new period of each rate
    syscall->open.flags = O_RDONLY | O_CLOEXEC | O_NONBLOCK;
    assert_equals(approve_open_sample((struct dentry *)dentry, &syscall->open.file, syscall), SAMPLED, "stale open with O_NONBLOCK should be sampled");
    syscall->open.file.path_key.ino = 3;
    assert_equals(approve_open_sample((struct dentry *)dentry, &syscall->open.file, syscall), SAMPLED, "stale open of another file with O_NONBLOCK should be sampled");
    syscall->open.file.path_key.ino = 4;
    assert_equals(approve_open_sample((struct dentry *)dentry, &syscall->open.file, syscall), DISCARDED, "open with O_NONBLOCK past the rate of the stale ones should be discarded");
    syscall->open.file.path_key.ino = 2;
    syscall->open.flags = O_RDONLY | O_CLOEXEC;
    assert_equals(approve_open_sample((struct dentry *)dentry, &syscall->open.file, syscall), SAMPLED, "stale open without O_NONBLOCK should be sampled");

    return 1;
}

#endif
