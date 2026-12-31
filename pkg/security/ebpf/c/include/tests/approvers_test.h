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

static void __attribute__((always_inline)) set_test_pid_cgroup(u32 tgid, u64 cookie, u64 cgroup_ino) {
    struct pid_cache_t pid_entry = { .cookie = cookie };
    u32 scratch_key = 0;
    struct proc_cache_t *proc_entry = bpf_map_lookup_elem(&process_event_gen, &scratch_key);
    if (!proc_entry) {
        return;
    }
    __builtin_memset(proc_entry, 0, sizeof(*proc_entry));
    proc_entry->cgroup.path_key.ino = cgroup_ino;
    bpf_map_update_elem(&pid_cache, &tgid, &pid_entry, BPF_ANY);
    bpf_map_update_elem(&proc_cache, &cookie, proc_entry, BPF_ANY);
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

    u64 host_cgroup = 7001;
    u64 allowed_cgroup = 7002;
    u64 excluded_cgroup = 7003;
    u8 host_flag = EXCLUDED_CGROUP_HOST;
    u8 profile_flag = EXCLUDED_CGROUP_PROFILE;
    bpf_map_update_elem(&excluded_cgroups, &host_cgroup, &host_flag, BPF_ANY);
    bpf_map_update_elem(&excluded_cgroups, &excluded_cgroup, &profile_flag, BPF_ANY);

    set_test_pid_cgroup(current_tgid, 1, host_cgroup);
    set_test_pid_cgroup(current_tgid + 100, 2, allowed_cgroup);
    set_test_pid_cgroup(current_tgid + 101, 3, excluded_cgroup);

    syscall.connect.port = htons(9005);
    assert_equals(connect_approvers(&syscall), SAMPLED, "io_uring connect on excluded kworker cgroup should still sample allowed submitter");

    syscall.connect.pid_tgid = ((u64)(current_tgid + 101) << 32) | (current_tgid + 101);
    syscall.connect.port = htons(9006);
    assert_equals(connect_approvers(&syscall), DISCARDED, "io_uring connect for submitter in excluded cgroup should be discarded");

    bpf_map_delete_elem(&kernel_thread_pids, &current_tgid);
    set_test_pid_cgroup(current_tgid, 4, excluded_cgroup);

    u32 selector_key = EVENT_SAMPLE_MONITOR_KEY;
    u32 zero = 0;
    bpf_map_update_elem(&buffer_selector, &selector_key, &zero, BPF_ANY);

    u32 connect_key = EVENT_CONNECT;
    struct event_sample_stats_t *connect_stats = bpf_map_lookup_elem(&fb_event_sample_stats, &connect_key);
    assert_not_zero(connect_stats != NULL, "fb_event_sample_stats connect entry missing");
    u64 prev_connect_total = connect_stats->events_total;

    syscall = (struct syscall_cache_t){
        .type = EVENT_CONNECT,
        .retval = 0,
        .connect = {
            .family = AF_INET,
            .port = htons(9007),
            .protocol = IPPROTO_TCP,
            .addr = { 0x0100007f, 0 },
        },
    };
    assert_equals(connect_approvers(&syscall), DISCARDED, "connect from excluded cgroup must not be sampled");
    assert_equals(connect_stats->events_total, prev_connect_total, "excluded cgroup connect must not increment sample total");

    syscall.connect.port = htons(443);
    assert_equals(connect_approvers(&syscall), APPROVED, "rule-approved connect on excluded cgroup must remain approved");

    syscall = (struct syscall_cache_t){
        .type = EVENT_BIND,
        .retval = 0,
        .bind = {
            .family = AF_INET,
            .port = htons(9008),
            .protocol = IPPROTO_TCP,
            .addr = { 0x0100007f, 0 },
        },
    };
    assert_equals(bind_approvers(&syscall), DISCARDED, "bind from excluded cgroup must not be sampled");

    syscall.bind.port = htons(8080);
    assert_equals(bind_approvers(&syscall), APPROVED, "rule-approved bind on excluded cgroup must remain approved");

    return 1;
}

SEC("test/open_sample_excluded")
int test_open_sample_excluded() {
    u32 selector_key = EVENT_SAMPLE_MONITOR_KEY;
    u32 zero = 0;
    bpf_map_update_elem(&buffer_selector, &selector_key, &zero, BPF_ANY);

    u32 pid = bpf_get_current_pid_tgid() >> 32;
    struct path_key_t proc_path = { .ino = 111, .mount_id = 1 };
    bpf_map_update_elem(&pid_path_keys, &pid, &proc_path, BPF_ANY);

    u64 allowed_cgroup = 8001;
    u64 host_cgroup = 8002;
    u64 profile_cgroup = 8003;
    u8 host_flag = EXCLUDED_CGROUP_HOST;
    u8 profile_flag = EXCLUDED_CGROUP_PROFILE;
    bpf_map_update_elem(&excluded_cgroups, &host_cgroup, &host_flag, BPF_ANY);
    bpf_map_update_elem(&excluded_cgroups, &profile_cgroup, &profile_flag, BPF_ANY);

    u64 dummy_sb = 0;
    void *dummy_dentry = &dummy_sb;
    struct file_t file = { .path_key = { .ino = 2001, .mount_id = 1 } };
    u32 syscall_scratch_key = 1;
    struct syscall_cache_t *syscall = bpf_map_lookup_elem(&process_event_gen, &syscall_scratch_key);
    assert_not_zero(syscall != NULL, "process_event_gen scratch slot missing");
    __builtin_memset(syscall, 0, sizeof(*syscall));
    syscall->type = EVENT_OPEN;

    set_test_pid_cgroup(pid, 10, allowed_cgroup);
    assert_equals(approve_open_sample((struct dentry *)&dummy_dentry, &file, syscall), SAMPLED, "allowed cgroup open should be sampled");

    u32 open_key = EVENT_OPEN;
    struct event_sample_stats_t *open_stats = bpf_map_lookup_elem(&fb_event_sample_stats, &open_key);
    assert_not_zero(open_stats != NULL, "fb_event_sample_stats open entry missing");
    assert_equals(open_stats->events_total, 1, "allowed open sample should increment total to 1");

    u64 sbom_mask = 0;
    LOAD_CONSTANT("sbom_open_usage_mask", sbom_mask);

    file.path_key.ino = 2002;
    set_test_pid_cgroup(pid, 11, host_cgroup);
    enum SYSCALL_STATE want_host = (sbom_mask & EXCLUDED_CGROUP_HOST) ? SAMPLED : DISCARDED;
    assert_equals(approve_open_sample((struct dentry *)&dummy_dentry, &file, syscall), want_host, "unexpected open sample state for host cgroup");
    if (want_host == DISCARDED) {
        assert_equals(open_stats->events_total, 1, "skipped host open sample must not increment total");
    }

    file.path_key.ino = 2003;
    set_test_pid_cgroup(pid, 12, profile_cgroup);
    enum SYSCALL_STATE want_profile = (sbom_mask & EXCLUDED_CGROUP_PROFILE) ? SAMPLED : DISCARDED;
    assert_equals(approve_open_sample((struct dentry *)&dummy_dentry, &file, syscall), want_profile, "unexpected open sample state for profile-excluded cgroup");

    u32 submitter_pid = pid + 100;
    u32 one = 1;
    bpf_map_update_elem(&pid_path_keys, &submitter_pid, &proc_path, BPF_ANY);
    bpf_map_update_elem(&kernel_thread_pids, &pid, &one, BPF_ANY);
    set_test_pid_cgroup(pid, 13, allowed_cgroup);
    set_test_pid_cgroup(submitter_pid, 14, profile_cgroup);
    file.path_key.ino = 2005;
    syscall->open.pid_tgid = ((u64)submitter_pid << 32) | submitter_pid;
    assert_equals(approve_open_sample((struct dentry *)&dummy_dentry, &file, syscall), want_profile, "async open must check submitter cgroup rather than worker cgroup");
    set_test_pid_cgroup(submitter_pid, 15, allowed_cgroup);
    file.path_key.ino = 2006;
    assert_equals(approve_open_sample((struct dentry *)&dummy_dentry, &file, syscall), SAMPLED, "async open from allowed submitter on kworker must be sampled");
    assert_equals(approve_open_sample((struct dentry *)&dummy_dentry, &file, syscall), DISCARDED, "repeated async open from same submitter must be deduplicated");
    u32 submitter_pid2 = pid + 101;
    bpf_map_update_elem(&pid_path_keys, &submitter_pid2, &proc_path, BPF_ANY);
    set_test_pid_cgroup(submitter_pid2, 17, allowed_cgroup);
    syscall->open.pid_tgid = ((u64)submitter_pid2 << 32) | submitter_pid2;
    assert_equals(approve_open_sample((struct dentry *)&dummy_dentry, &file, syscall), SAMPLED, "async open from distinct submitter on same kworker must not collide");
    bpf_map_delete_elem(&kernel_thread_pids, &pid);
    syscall->open.pid_tgid = 0;
    set_test_pid_cgroup(pid, 16, profile_cgroup);

    u8 rdonly_approver = 1;
    bpf_map_update_elem(&open_flags_rdonly_approver, &zero, &rdonly_approver, BPF_ANY);
    __builtin_memset(syscall, 0, sizeof(*syscall));
    syscall->type = EVENT_OPEN;
    syscall->policy.mode = DENY;
    syscall->open.dentry = (struct dentry *)&dummy_dentry;
    syscall->open.file.path_key.ino = 2004;
    syscall->open.file.path_key.mount_id = 1;
    syscall->open.flags = O_RDONLY;
    assert_equals(approve_open_syscall(syscall), APPROVED, "rule-approved open on excluded cgroup must remain approved");

    set_test_pid_cgroup(pid, 18, allowed_cgroup);
    __builtin_memset(syscall, 0, sizeof(*syscall));
    syscall->type = EVENT_OPEN;
    syscall->policy.mode = ACCEPT;
    syscall->open.dentry = (struct dentry *)&dummy_dentry;
    syscall->open.file.path_key.ino = 2007;
    syscall->open.file.path_key.mount_id = 1;
    assert_equals(approve_open_syscall(syscall), APPROVED, "accept-mode sampled open must stay approved");
    assert_equals((syscall->resolver.flags & RESOLVER_FLAG_SAMPLED), RESOLVER_FLAG_SAMPLED, "accept-mode sampled open must set RESOLVER_FLAG_SAMPLED");

    return 1;
}

struct mock_dentry_t {
    void *d_sb;
    u32 hash;
    u32 len;
    const char *name;
};

SEC("test/open_sample_sbom_filter")
int test_open_sample_sbom_filter() {
    u32 selector_key = EVENT_SAMPLE_MONITOR_KEY;
    u32 zero = 0;
    bpf_map_update_elem(&buffer_selector, &selector_key, &zero, BPF_ANY);

    u32 pid = bpf_get_current_pid_tgid() >> 32;
    struct path_key_t proc_path = { .ino = 111, .mount_id = 1 };
    bpf_map_update_elem(&pid_path_keys, &pid, &proc_path, BPF_ANY);

    u64 allowed_cgroup = 9001;
    u64 host_cgroup = 9002;
    u8 host_flag = EXCLUDED_CGROUP_HOST;
    bpf_map_update_elem(&excluded_cgroups, &host_cgroup, &host_flag, BPF_ANY);

    u32 syscall_scratch_key = 1;
    struct syscall_cache_t *syscall = bpf_map_lookup_elem(&process_event_gen, &syscall_scratch_key);
    assert_not_zero(syscall != NULL, "process_event_gen scratch slot missing");
    __builtin_memset(syscall, 0, sizeof(*syscall));
    syscall->type = EVENT_OPEN;
    syscall->open.flags = O_RDONLY;

    u64 dummy_sb = 0;
    char name_yaml[] = "conf.yaml";
    char name_default[] = "conf.yaml.default";
    char name_short[] = "ab";
    char name_py[] = "sbom_import.py";
    char name_pyc[] = "__init__.cpython-313.pyc";
    char name_jar[] = "jmxfetch.jar";
    char name_so[] = "libssl.so.1.0.2k";
    char name_bin[] = "true";

    struct mock_dentry_t d = { .d_sb = &dummy_sb };
    struct file_t file = { .path_key = { .ino = 3001, .mount_id = 1 } };

    // On a host-excluded cgroup (SBOM-only mode), directories, write-only/O_PATH opens,
    // and non-code regular files must be skipped before consuming sampling tokens.
    set_test_pid_cgroup(pid, 20, host_cgroup);

    d.name = name_py;
    d.len = sizeof(name_py) - 1;
    file.metadata.mode = S_IFDIR | 0755;
    file.path_key.ino = 3001;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), DISCARDED, "directory must be discarded in sbom-only mode");

    file.metadata.mode = S_IFREG | 0644;
    syscall->open.flags = O_WRONLY;
    file.path_key.ino = 3002;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), DISCARDED, "O_WRONLY open must be discarded in sbom-only mode");

    syscall->open.flags = O_PATH;
    file.path_key.ino = 3003;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), DISCARDED, "O_PATH open must be discarded in sbom-only mode");

    syscall->open.flags = O_RDONLY;
    d.name = name_yaml;
    d.len = sizeof(name_yaml) - 1;
    file.path_key.ino = 3004;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), DISCARDED, "conf.yaml must be discarded in sbom-only mode");

    d.name = name_default;
    d.len = sizeof(name_default) - 1;
    file.path_key.ino = 3005;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), DISCARDED, "conf.yaml.default must be discarded in sbom-only mode");

    d.name = name_short;
    d.len = sizeof(name_short) - 1;
    file.path_key.ino = 3006;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), DISCARDED, "short non-exec name must be discarded in sbom-only mode");

    u32 open_key = EVENT_OPEN;
    struct event_sample_stats_t *open_stats = bpf_map_lookup_elem(&fb_event_sample_stats, &open_key);
    assert_not_zero(open_stats != NULL, "fb_event_sample_stats open entry missing");
    assert_equals(open_stats->events_total, 0, "sbom-filtered opens must not increment total");

    d.name = name_py;
    d.len = sizeof(name_py) - 1;
    file.path_key.ino = 3007;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), SAMPLED, ".py file must be sampled in sbom-only mode");

    d.name = name_pyc;
    d.len = sizeof(name_pyc) - 1;
    file.path_key.ino = 3008;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), SAMPLED, ".pyc file must be sampled in sbom-only mode");

    d.name = name_jar;
    d.len = sizeof(name_jar) - 1;
    file.path_key.ino = 3009;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), SAMPLED, ".jar file must be sampled in sbom-only mode");

    d.name = name_so;
    d.len = sizeof(name_so) - 1;
    file.path_key.ino = 3010;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), SAMPLED, "versioned .so file must be sampled in sbom-only mode");

    d.name = name_bin;
    d.len = sizeof(name_bin) - 1;
    file.metadata.mode = S_IFREG | 0755;
    file.path_key.ino = 3011;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), SAMPLED, "executable file must be sampled in sbom-only mode");

    // On an allowed security profile cgroup, non-code files are still sampled when security profile is enabled.
    set_test_pid_cgroup(pid, 21, allowed_cgroup);
    d.name = name_yaml;
    d.len = sizeof(name_yaml) - 1;
    file.metadata.mode = S_IFREG | 0644;
    file.path_key.ino = 3012;
    enum SYSCALL_STATE want_allowed_yaml = is_security_profile_enabled() ? SAMPLED : DISCARDED;
    assert_equals(approve_open_sample((struct dentry *)&d, &file, syscall), want_allowed_yaml, "allowed cgroup non-code open should follow security profile state");

    return 1;
}

#if USE_RING_BUFFER == 1
SEC("test/static_sampling_admission")
int test_static_sampling_admission() {
    u16 rate = 10;
    u8 threshold = 50;

    baloum_sleep(SEC_TO_NS(2));
    for (int i = 0; i < 10; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, rate, threshold), 1, "static limiter under rate should allow");
    }
    for (int i = 0; i < 5; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, rate, threshold), 0, "static limiter above rate should drop");
    }

    baloum_sleep(SEC_TO_NS(2));
    for (int i = 0; i < 15; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 1001, 0, threshold), 1, "static limiter with rate == 0 should allow");
    }

    baloum_sleep(SEC_TO_NS(2));
    u16 fair_rate = 16;
    for (int i = 0; i < 12; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 1001, fair_rate, threshold), 1, "single pid on idle host should burst up to 3/4 budget");
    }
    for (int i = 0; i < 5; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 1001, fair_rate, threshold), 0, "noisy pid above reserve share should drop without starving others");
    }
    for (u32 pid = 1002; pid <= 1003; pid++) {
        for (int i = 0; i < 2; i++) {
            assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, pid, fair_rate, threshold), 1, "other pids should still get their 1/8 reserve share");
        }
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, pid, fair_rate, threshold), 0, "other pids should also stop at reserve share");
    }
    assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 1004, fair_rate, threshold), 0, "fourth pid should hit global ceiling");

    baloum_sleep(SEC_TO_NS(2));
    for (int i = 0; i < 12; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 1004, fair_rate, threshold), 1, "global rejection must not consume per-pid reserve");
    }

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

SEC("test/dynamic_sampling_admission")
int test_dynamic_sampling_admission() {
    u32 selector_key = EVENT_SAMPLE_MONITOR_KEY;
    u32 zero = 0;
    bpf_map_update_elem(&buffer_selector, &selector_key, &zero, BPF_ANY);

    u16 rate = 10;
    u8 threshold = 50;

    baloum_sleep(SEC_TO_NS(2));
    for (int i = 0; i < 20; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, rate, threshold), 1, "Zone 1 below threshold should always allow");
    }

    baloum_sleep(SEC_TO_NS(2));
    for (int i = 0; i < 10; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, rate, threshold), 1, "Zone 2 under rate should allow");
    }
    for (int i = 0; i < 4; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, rate, threshold), 0, "Zone 2 above rate should drop");
    }

    baloum_sleep(SEC_TO_NS(2));
    for (int i = 0; i < 3; i++) {
        assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, rate, threshold), 0, "Zone 3 critical pressure must drop");
    }
    {
        u32 k = EVENT_OPEN;
        struct event_sample_stats_t *s = bpf_map_lookup_elem(&fb_event_sample_stats, &k);
        assert_not_zero(s != NULL, "fb_event_sample_stats entry missing");
        assert_equals(s->max_pressure, 100, "max_pressure should round 99.6% usage to 100");
        s->max_pressure = 0;
    }
    assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, rate, threshold), 0, "Zone 3 >100% pressure must drop");

    // Verify rate == 0 remains unlimited in Zone 1 and Zone 2, while Zone 3 still drops.
    baloum_sleep(SEC_TO_NS(2));
    assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, 0, threshold), 1, "rate == 0 in Zone 1 should allow");
    assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, 0, threshold), 1, "rate == 0 in Zone 2 should allow");
    assert_equals(sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, 0, 0, threshold), 0, "rate == 0 in Zone 3 should still drop");

    u32 open_key = EVENT_OPEN;
    struct event_sample_stats_t *stats = bpf_map_lookup_elem(&fb_event_sample_stats, &open_key);
    assert_not_zero(stats != NULL, "fb_event_sample_stats entry missing");
    assert_equals(stats->sent_below_threshold, 21, "unexpected sent_below_threshold count");
    assert_equals(stats->allowed_between, 11, "unexpected allowed_between count");
    assert_equals(stats->dropped_between, 4, "unexpected dropped_between count");
    assert_equals(stats->dropped_above_critical, 5, "unexpected dropped_above_critical count");
    assert_equals(stats->max_pressure, 100, "max_pressure should clamp >100% usage to 100");

    return 1;
}
#endif

#endif
