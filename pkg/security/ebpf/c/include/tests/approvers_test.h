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

SEC("test/approve_bind_connect_sample")
int test_approve_bind_connect_sample(struct baloum_ctx *ctx) {
    u32 pid = (u32)ctx->arg4;
    u64 syscall_pid_tgid = pid ? (((u64)pid << 32) | pid) : 0;
    u64 cookie = 42;
    u64 cgroup_id = ctx->arg1;
    u64 excluded_cgroup_id = ctx->arg2;
    u16 port = (u16)ctx->arg3;

    if (cgroup_id != 0) {
        u32 target_pid = pid ? pid : (bpf_get_current_pid_tgid() >> 32);
        struct pid_cache_t pid_entry = {
            .cookie = cookie,
        };
        bpf_map_update_elem(&pid_cache, &target_pid, &pid_entry, BPF_ANY);

        struct proc_cache_t *proc_entry = (struct proc_cache_t *)ctx->arg0;
        proc_entry->cgroup.path_key.ino = cgroup_id;
        bpf_map_update_elem(&proc_cache, &cookie, proc_entry, BPF_ANY);
    }

    if (excluded_cgroup_id != 0) {
        u8 excluded = 1;
        bpf_map_update_elem(&excluded_cgroups, &excluded_cgroup_id, &excluded, BPF_ANY);
    }

    u64 addr[2] = { 0x0100007f, 0 };
    return approve_bind_connect_sample(
        &connect_samples, EVENT_CONNECT, CONNECT_SAMPLE_LIMITER,
        1, 0, 40, syscall_pid_tgid, AF_INET, port, IPPROTO_TCP, addr, NULL);
}

SEC("test/open_approvers_sample")
int test_open_approvers_sample(struct baloum_ctx *ctx) {
    u32 pid = bpf_get_current_pid_tgid() >> 32;
    u64 cookie = 42;
    u8 from_terminate_walk = (u8)ctx->arg1;
    u64 cgroup_id = ctx->arg3;
    u64 excluded_cgroup_id = ctx->arg4;

    struct pid_cache_t pid_entry = {
        .cookie = cookie,
    };
    bpf_map_update_elem(&pid_cache, &pid, &pid_entry, BPF_ANY);

    struct proc_cache_t *proc_entry = (struct proc_cache_t *)ctx->arg2;
    proc_entry->cgroup.path_key.ino = cgroup_id;
    bpf_map_update_elem(&proc_cache, &cookie, proc_entry, BPF_ANY);

    if (excluded_cgroup_id != 0) {
        u8 excluded = 1;
        bpf_map_update_elem(&excluded_cgroups, &excluded_cgroup_id, &excluded, BPF_ANY);
    }

    struct path_key_t proc_path = {
        .ino = 111,
        .mount_id = 1,
    };
    bpf_map_update_elem(&pid_path_keys, &pid, &proc_path, BPF_ANY);

    struct syscall_cache_t *syscall = (struct syscall_cache_t *)ctx->arg0;
    syscall->type = EVENT_OPEN;
    syscall->open.file.path_key.ino = 222;
    syscall->open.file.path_key.mount_id = 1;
    syscall->open.from_terminate_walk = from_terminate_walk;

    return open_approvers(syscall);
}

// Synthetic kernel layout matching the constants rewritten in TestOpenHooksOverwriteAndAtomicOpen:
// sb_magic_offset=0, sb_flags_offset=8,
// inode_ino_offset=0, inode_mode_offset=8, inode_nlink_offset=12,
// dentry_d_parent_offset=0, dentry_d_inode_offset=8, dentry_sb_offset=16, dentry_d_name_offset=24, qstr_name_offset=0,
// mount_ns_offset=0, mount_id_offset=8, path_mnt_offset=0, path_dentry_offset=8, file_f_path_offset=0.
struct test_open_sb_t {
    u64 magic;
    u64 flags;
};

struct test_open_inode_t {
    unsigned long ino;
    u16 mode;
    u16 __pad;
    u32 nlink;
};

struct test_open_dentry_t {
    struct test_open_dentry_t *d_parent;
    struct test_open_inode_t *d_inode;
    struct test_open_sb_t *d_sb;
    const char *d_name_ptr;
};

struct test_open_mount_t {
    void *mnt_ns;
    int mnt_id;
    char __pad[20];
    char vfsmount_stub[8];
};

struct test_open_path_t {
    void *mnt;
    struct test_open_dentry_t *dentry;
};

struct test_open_file_t {
    struct test_open_path_t f_path;
};

static __always_inline struct test_open_file_t *alloc_fake_open_file(
    struct test_open_sb_t *sb,
    struct test_open_mount_t *mnt,
    unsigned long ino,
    u16 mode,
    const char *name,
    u32 name_len
) {
    struct test_open_inode_t *inode = baloum_malloc(sizeof(*inode));
    struct test_open_dentry_t *dentry = baloum_malloc(sizeof(*dentry));
    struct test_open_file_t *file = baloum_malloc(sizeof(*file));
    char *name_buf = baloum_malloc(name_len);
    if (!inode || !dentry || !file || !name_buf) {
        return NULL;
    }
    inode->ino = ino;
    inode->mode = mode;
    inode->nlink = 1;
    bpf_probe_read(name_buf, name_len, name);
    dentry->d_parent = dentry;
    dentry->d_inode = inode;
    dentry->d_sb = sb;
    dentry->d_name_ptr = name_buf;
    file->f_path.mnt = &mnt->vfsmount_stub[0];
    file->f_path.dentry = dentry;
    return file;
}

SEC("test/open_noop_tail_call")
int test_open_noop_tail_call(ctx_t *ctx) {
    return 0;
}

SEC("test/call_handle_open")
int test_call_handle_open(ctx_t *ctx) {
    u32 zero = 0;
    u64 *args = bpf_map_lookup_elem(&dr_erpc_buffer, &zero);
    if (!args) {
        return -1;
    }
    return handle_open(ctx, (struct path *)args[0], (u8)args[1]);
}

SEC("test/call_handle_do_dentry_open")
int test_call_handle_do_dentry_open(ctx_t *ctx) {
    u32 zero = 0;
    u64 *args = bpf_map_lookup_elem(&dr_erpc_buffer, &zero);
    if (!args) {
        return -1;
    }
    return handle_do_dentry_open(ctx, (struct file *)args[0], NULL);
}

SEC("test/open_hooks_overwrite_and_atomic_open")
int test_open_hooks_overwrite_and_atomic_open() {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    u32 pid = pid_tgid >> 32;

    struct path_key_t proc_path = {
        .ino = 111,
        .mount_id = 1,
    };
    bpf_map_update_elem(&pid_path_keys, &pid, &proc_path, BPF_ANY);

    // Approve basename "linkdir" so terminate_walk populates resolver/file fields that must be cleared on overwrite.
    char s_linkdir[] = "linkdir";
    struct basename_t *approved_dir = baloum_malloc(sizeof(*approved_dir));
    assert_not_null(approved_dir, "alloc approved_dir failed");
    approved_dir->type = LEAF_BASENAME;
    bpf_probe_read(approved_dir->value, sizeof(s_linkdir), s_linkdir);
    struct event_mask_filter_t open_mask = {
        .event_mask = 1ULL << (EVENT_OPEN - 1),
    };
    bpf_map_update_elem(&basename_approvers, approved_dir, &open_mask, BPF_ANY);

    struct test_open_sb_t *sb = baloum_malloc(sizeof(*sb));
    struct test_open_mount_t *mnt = baloum_malloc(sizeof(*mnt));
    struct syscall_cache_t *init_sc = baloum_malloc(sizeof(*init_sc));
    assert_not_null(sb, "alloc sb failed");
    assert_not_null(mnt, "alloc mnt failed");
    assert_not_null(init_sc, "alloc init_sc failed");
    sb->magic = 0xef53;
    sb->flags = 0;
    mnt->mnt_ns = (void *)0x1000;
    mnt->mnt_id = 42;

    char s_unapproved_dir[] = "plaindir";
    char s_target1[] = "target1.txt";
    char s_target2[] = "target2.txt";
    char s_target3[] = "target3.txt";
    char s_atomic1[] = "atomic1.txt";
    char s_atomic2[] = "atomic2.txt";

    struct test_open_file_t *f_linkdir = alloc_fake_open_file(sb, mnt, 1000, S_IFDIR | 0755, s_linkdir, sizeof(s_linkdir));
    struct test_open_file_t *f_plaindir = alloc_fake_open_file(sb, mnt, 1001, S_IFDIR | 0755, s_unapproved_dir, sizeof(s_unapproved_dir));
    struct test_open_file_t *f_target1 = alloc_fake_open_file(sb, mnt, 2001, S_IFREG | 0644, s_target1, sizeof(s_target1));
    struct test_open_file_t *f_target2 = alloc_fake_open_file(sb, mnt, 2002, S_IFREG | 0644, s_target2, sizeof(s_target2));
    struct test_open_file_t *f_target3 = alloc_fake_open_file(sb, mnt, 2003, S_IFREG | 0644, s_target3, sizeof(s_target3));
    struct test_open_file_t *f_atomic1 = alloc_fake_open_file(sb, mnt, 3001, S_IFREG | 0644, s_atomic1, sizeof(s_atomic1));
    struct test_open_file_t *f_atomic2 = alloc_fake_open_file(sb, mnt, 3002, S_IFREG | 0644, s_atomic2, sizeof(s_atomic2));
    assert_not_null(f_linkdir, "alloc f_linkdir failed");
    assert_not_null(f_plaindir, "alloc f_plaindir failed");
    assert_not_null(f_target1, "alloc f_target1 failed");
    assert_not_null(f_target2, "alloc f_target2 failed");
    assert_not_null(f_target3, "alloc f_target3 failed");
    assert_not_null(f_atomic1, "alloc f_atomic1 failed");
    assert_not_null(f_atomic2, "alloc f_atomic2 failed");

    u32 zero = 0;
    u64 *call_args = bpf_map_lookup_elem(&dr_erpc_buffer, &zero);
    assert_not_null(call_args, "dr_erpc_buffer lookup failed");

    // 1. DENY policy: rule-approved terminate_walk followed by unapproved vfs_open resets state and samples target1.
    __builtin_memset(init_sc, 0, sizeof(*init_sc));
    init_sc->type = EVENT_OPEN;
    init_sc->policy.mode = DENY;
    init_sc->open.flags = O_RDONLY;
    bpf_map_update_elem(&syscalls, &pid_tgid, init_sc, BPF_ANY);

    struct baloum_ctx bctx = {};
    call_args[0] = (u64)&f_linkdir->f_path;
    call_args[1] = 1;
    baloum_call(&bctx, "test/call_handle_open");

    struct syscall_cache_t *sc = peek_syscall(EVENT_OPEN);
    assert_not_null(sc, "syscall missing after terminate_walk");
    assert_equals((u64)sc->open.dentry, (u64)f_linkdir->f_path.dentry, "terminate_walk should record linkdir dentry");
    assert_equals(sc->open.from_terminate_walk, 1, "from_terminate_walk should be 1");
    assert_equals(sc->sample_cookie, 0, "terminate_walk must not mint a sample cookie");
    sc->resolver.ret = 7;
    sc->sample_cookie = 999;

    call_args[0] = (u64)&f_target1->f_path;
    call_args[1] = 0;
    baloum_call(&bctx, "test/call_handle_open");

    sc = peek_syscall(EVENT_OPEN);
    assert_not_null(sc, "syscall missing after vfs_open overwrite");
    assert_equals((u64)sc->open.dentry, (u64)f_target1->f_path.dentry, "vfs_open must overwrite terminate_walk dentry");
    assert_equals(sc->open.file.path_key.ino, 2001, "vfs_open must record target1 inode");
    assert_equals(sc->open.from_terminate_walk, 0, "vfs_open must clear from_terminate_walk");
    assert_equals(sc->resolver.ret, 0, "vfs_open overwrite must reset resolver.ret");
    assert_not_equals(sc->sample_cookie, 0, "vfs_open must sample unapproved read-only open");
    assert_not_equals(sc->sample_cookie, 999, "vfs_open must replace stale sample_cookie");
    assert_not_zero((sc->resolver.flags & RESOLVER_FLAG_SAVED_BY_ACTIVITY_DUMP), "DENY sample must set SAVED_BY_ACTIVITY_DUMP");
    assert_equals(S_ISREG(sc->open.file.metadata.mode), 1, "open.file.metadata.mode must reflect target1 regular file");

    // 2. vfs_open followed by terminate_walk must NOT overwrite the vfs_open dentry.
    u64 saved_cookie = sc->sample_cookie;
    call_args[0] = (u64)&f_plaindir->f_path;
    call_args[1] = 1;
    baloum_call(&bctx, "test/call_handle_open");

    sc = peek_syscall(EVENT_OPEN);
    assert_not_null(sc, "syscall missing after trailing terminate_walk");
    assert_equals((u64)sc->open.dentry, (u64)f_target1->f_path.dentry, "trailing terminate_walk must not overwrite vfs_open");
    assert_equals(sc->open.file.path_key.ino, 2001, "inode must stay target1");
    assert_equals(sc->open.from_terminate_walk, 0, "from_terminate_walk must stay 0");
    assert_equals(sc->sample_cookie, saved_cookie, "sample_cookie must stay unchanged");

    // 3. ACCEPT policy: terminate_walk does not sample; subsequent vfs_open samples and sets RESOLVER_FLAG_SAMPLED.
    __builtin_memset(init_sc, 0, sizeof(*init_sc));
    init_sc->type = EVENT_OPEN;
    init_sc->policy.mode = ACCEPT;
    init_sc->open.flags = O_RDONLY;
    bpf_map_update_elem(&syscalls, &pid_tgid, init_sc, BPF_ANY);

    call_args[0] = (u64)&f_plaindir->f_path;
    call_args[1] = 1;
    baloum_call(&bctx, "test/call_handle_open");

    sc = peek_syscall(EVENT_OPEN);
    assert_not_null(sc, "syscall missing after ACCEPT terminate_walk");
    assert_equals(sc->sample_cookie, 0, "ACCEPT terminate_walk must not mint sample_cookie");
    assert_zero((sc->resolver.flags & RESOLVER_FLAG_SAMPLED), "ACCEPT terminate_walk must not set RESOLVER_FLAG_SAMPLED");

    call_args[0] = (u64)&f_target2->f_path;
    call_args[1] = 0;
    baloum_call(&bctx, "test/call_handle_open");

    sc = peek_syscall(EVENT_OPEN);
    assert_not_null(sc, "syscall missing after ACCEPT vfs_open");
    assert_equals(sc->open.file.path_key.ino, 2002, "ACCEPT vfs_open must record target2 inode");
    assert_not_equals(sc->sample_cookie, 0, "ACCEPT vfs_open must mint sample_cookie");
    assert_not_zero((sc->resolver.flags & RESOLVER_FLAG_SAMPLED), "ACCEPT vfs_open must set RESOLVER_FLAG_SAMPLED");

    // 4. atomic_open via do_dentry_open (no vfs_open): records target when unset or after terminate_walk, never overwrites vfs_open.
    __builtin_memset(init_sc, 0, sizeof(*init_sc));
    init_sc->type = EVENT_OPEN;
    init_sc->policy.mode = DENY;
    init_sc->open.flags = O_RDONLY;
    bpf_map_update_elem(&syscalls, &pid_tgid, init_sc, BPF_ANY);

    call_args[0] = 0;
    baloum_call(&bctx, "test/call_handle_do_dentry_open");
    sc = peek_syscall(EVENT_OPEN);
    assert_not_null(sc, "syscall missing after NULL file do_dentry_open");
    assert_null(sc->open.dentry, "NULL file do_dentry_open must be a no-op");

    call_args[0] = (u64)f_atomic1;
    baloum_call(&bctx, "test/call_handle_do_dentry_open");
    sc = peek_syscall(EVENT_OPEN);
    assert_not_null(sc, "syscall missing after atomic_open do_dentry_open");
    assert_equals(sc->open.file.path_key.ino, 3001, "do_dentry_open must record atomic1 inode");
    assert_equals(sc->open.from_terminate_walk, 0, "do_dentry_open must set from_terminate_walk=0");
    assert_not_equals(sc->sample_cookie, 0, "do_dentry_open must sample atomic1");

    // Subsequent do_dentry_open on already-recorded non-terminate_walk open must not overwrite it.
    call_args[0] = (u64)f_target3;
    baloum_call(&bctx, "test/call_handle_do_dentry_open");
    sc = peek_syscall(EVENT_OPEN);
    assert_equals(sc->open.file.path_key.ino, 3001, "do_dentry_open must not overwrite non-terminate_walk dentry");

    // terminate_walk followed by atomic_open -> do_dentry_open must overwrite terminate_walk dentry.
    bpf_map_update_elem(&syscalls, &pid_tgid, init_sc, BPF_ANY);
    call_args[0] = (u64)&f_plaindir->f_path;
    call_args[1] = 1;
    baloum_call(&bctx, "test/call_handle_open");

    call_args[0] = (u64)f_atomic2;
    baloum_call(&bctx, "test/call_handle_do_dentry_open");
    sc = peek_syscall(EVENT_OPEN);
    assert_not_null(sc, "syscall missing after terminate_walk -> do_dentry_open");
    assert_equals(sc->open.file.path_key.ino, 3002, "do_dentry_open must overwrite terminate_walk with atomic2");
    assert_equals(sc->open.from_terminate_walk, 0, "do_dentry_open must clear from_terminate_walk");
    assert_not_equals(sc->sample_cookie, 0, "do_dentry_open after terminate_walk must sample atomic2");

    // 5. Non-mountable dentry (MS_NOUSER: pipefs/sockfs/anon_inodefs) on vfs_open pops stale terminate_walk entry.
    struct test_open_sb_t *pipe_sb = baloum_malloc(sizeof(*pipe_sb));
    assert_not_null(pipe_sb, "alloc pipe_sb failed");
    pipe_sb->magic = 0;
    pipe_sb->flags = MS_NOUSER;
    struct test_open_file_t *f_pipe = alloc_fake_open_file(pipe_sb, mnt, 4001, S_IFIFO | 0600, s_target3, sizeof(s_target3));
    assert_not_null(f_pipe, "alloc f_pipe failed");

    init_sc->policy.mode = ACCEPT;
    bpf_map_update_elem(&syscalls, &pid_tgid, init_sc, BPF_ANY);
    call_args[0] = (u64)&f_plaindir->f_path;
    call_args[1] = 1;
    baloum_call(&bctx, "test/call_handle_open");
    assert_not_null(peek_syscall(EVENT_OPEN), "terminate_walk entry expected before MS_NOUSER vfs_open");

    call_args[0] = (u64)&f_pipe->f_path;
    call_args[1] = 0;
    baloum_call(&bctx, "test/call_handle_open");
    assert_null(peek_syscall(EVENT_OPEN), "MS_NOUSER vfs_open must pop stale terminate_walk entry");

    return 1;
}

#endif
