#ifndef _HOOKS_OPEN_H_
#define _HOOKS_OPEN_H_

#include "constants/syscall_macro.h"
#include "constants/fentry_macro.h"
#include "helpers/approvers.h"
#include "helpers/discarders.h"
#include "helpers/filesystem.h"
#include "helpers/exec.h"
#include "helpers/iouring.h"
#include "helpers/span_fill.h"
#include "helpers/syscalls.h"

// pid_tgid == 0 selects SYNC_SYSCALL with the current task; a non-zero pid_tgid
// switches the syscall to ASYNC_SYSCALL and identifies the owner thread.
static __always_inline int trace__sys_openat2(void *ctx, const char *path, int flags, umode_t mode, u64 pid_tgid) {
    if (is_discarded_by_pid() || is_auid_discarder(EVENT_OPEN)) {
        return 0;
    }

    struct policy_t policy = fetch_policy(EVENT_OPEN);
    struct syscall_cache_t syscall = {
        .type = EVENT_OPEN,
        .policy = policy,
        .async = pid_tgid ? ASYNC_SYSCALL : SYNC_SYSCALL,
        .open = {
            .flags = flags,
            .mode = mode & S_IALLUGO,
            .pid_tgid = pid_tgid,
        }
    };

    collect_syscall_ctx(&syscall, SYSCALL_CTX_ARG_STR(0) | SYSCALL_CTX_ARG_INT(1) | SYSCALL_CTX_ARG_INT(2), (void *)path, (void *)&flags, (void *)&mode);
    cache_syscall_update_cgroup(ctx, &syscall);
    return 0;
}

static __always_inline int trace__sys_openat(void *ctx, const char *path, int flags, umode_t mode) {
    return trace__sys_openat2(ctx, path, flags, mode, 0);
}

HOOK_SYSCALL_ENTRY2(creat, const char *, filename, umode_t, mode) {
    int flags = O_CREAT | O_WRONLY | O_TRUNC;
    return trace__sys_openat(ctx, filename, flags, mode);
}

HOOK_SYSCALL_COMPAT_ENTRY3(open_by_handle_at, int, mount_fd, struct file_handle *, handle, int, flags) {
    umode_t mode = 0;
    return trace__sys_openat(ctx, NULL, flags, mode);
}

HOOK_SYSCALL_COMPAT_ENTRY1(truncate, const char *, filename) {
    int flags = O_CREAT | O_WRONLY | O_TRUNC;
    umode_t mode = 0;
    return trace__sys_openat(ctx, filename, flags, mode);
}

HOOK_SYSCALL_COMPAT_ENTRY0(ftruncate) {
    int flags = O_CREAT | O_WRONLY | O_TRUNC;
    umode_t mode = 0;
    char filename[1] = "";
    return trace__sys_openat(ctx, filename, flags, mode);
}

HOOK_SYSCALL_COMPAT_ENTRY3(open, const char *, filename, int, flags, umode_t, mode) {
    return trace__sys_openat(ctx, filename, flags, mode);
}

HOOK_SYSCALL_COMPAT_ENTRY4(openat, int, dirfd, const char *, filename, int, flags, umode_t, mode) {
    return trace__sys_openat(ctx, filename, flags, mode);
}

HOOK_SYSCALL_ENTRY4(openat2, int, dirfd, const char *, filename, struct openat2_open_how *, phow, size_t, size) {
    struct openat2_open_how how;
    bpf_probe_read(&how, sizeof(struct openat2_open_how), phow);
    return trace__sys_openat(ctx, filename, how.flags, how.mode);
}

static __always_inline int resolve_open_dentry(ctx_t *ctx, struct syscall_cache_t *syscall) {
    syscall->open.resolution_deferred = 0;

    // tail call
    resolve_dentry(ctx, KPROBE_OR_FENTRY_TYPE);

    // if the tail call fails, we need to pop the syscall cache entry
    pop_syscall(EVENT_OPEN);

    return 0;
}

// resolve_deferred_open_dentry starts the resolution postponed by vfs_open. A rename since vfs_open changes the path
// id: compute it again, for the resolver to cache the name it reads under the path id of this name.
static __always_inline int resolve_deferred_open_dentry(ctx_t *ctx, struct syscall_cache_t *syscall) {
    set_file_inode(syscall->open.dentry, &syscall->open.file, PATH_ID_INVALIDATE_TYPE_NONE);
    syscall->resolver.key = syscall->open.file.path_key;

    return resolve_open_dentry(ctx, syscall);
}

enum open_resolution_t {
    RESOLVE_NOW,
    // the path hook runs before security_file_open: the resolution waits for it
    RESOLVE_AT_SECURITY_FILE_OPEN,
};

static __always_inline int handle_open(ctx_t *ctx, struct path *path, enum open_resolution_t resolution) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall || syscall->open.dentry) {
        return 0;
    }

    struct dentry *dentry = get_path_dentry(path);
    if (!dentry || is_non_mountable_dentry(dentry)) {
        return 0;
    }

    // Skip opens the filesystem performs on its own private mounts
    if (is_internal_mount(get_path_vfsmount(path))) {
        return 0;
    }

    struct path_key_t path_key = get_dentry_key_path(dentry, path);
    if (path_key.ino == 0) {
        return 0;
    }

    syscall->open.dentry = dentry;
    syscall->open.file.path_key = path_key;

    set_file_inode(dentry, &syscall->open.file, PATH_ID_INVALIDATE_TYPE_NONE);

    approve_syscall(syscall, open_approvers);
    if (syscall->policy.mode == ACCEPT && approve_open_sample(syscall->open.dentry, &syscall->open.file, syscall) == SAMPLED) {
        syscall->resolver.flags |= RESOLVER_FLAG_SAMPLED;
    }

    // the runtime itself opens cgroupfs paths during cgroup resolution; those reads
    // must not be promoted to INTERNAL events or they would feed the resolver in a loop.
    u8 is_cgroupfs = is_cgroup2fs(syscall->open.dentry) && !is_runtime_request();

    if (syscall->state != ACCEPTED && syscall->state != APPROVED && is_cgroupfs) {
        syscall->state = INTERNAL;
    }

    if (syscall->state == DISCARDED) {
        return 0;
    }

    syscall->resolver.key = syscall->open.file.path_key;
    syscall->resolver.dentry = syscall->open.dentry;
    syscall->resolver.event_type = syscall->type;
    // disable the dentry-resolver discarder for cgroupfs events: userspace needs them
    // to track cgroup lifecycle, and a discarder match here would drop them.
    syscall->resolver.flags = get_resolver_flags(syscall, !is_cgroupfs);
    syscall->resolver.iteration = 0;
    syscall->resolver.ret = 0;

#ifdef USE_FENTRY
    // O_PATH opens return before security_file_open, so do opens failing before it: the exit of vfs_open resolves those
    if (resolution == RESOLVE_AT_SECURITY_FILE_OPEN && !(syscall->open.flags & O_PATH)) {
        syscall->open.resolution_deferred = 1;
        return 0;
    }
#endif

    return resolve_open_dentry(ctx, syscall);
}

static __always_inline int handle_truncate_path(ctx_t *ctx, struct path *path) {
    if (path == NULL) {
        return 0;
    }
    return handle_open(ctx, path, RESOLVE_NOW);
}

HOOK_ENTRY("do_truncate")
int hook_do_truncate(ctx_t *ctx) {
    // filp is the 4th argument on older kernels; the idmapped-mounts series (kernel 5.12) prepended
    // an idmap/user_namespace argument to do_truncate, shifting filp to the 5th position. This is
    // detected specifically for do_truncate, as its argument gained the idmap argument independently
    // of the security_* hooks.
    u64 do_truncate_has_idmap_arg;
    LOAD_CONSTANT("do_truncate_has_idmap_arg", do_truncate_has_idmap_arg);

    struct file *f = (struct file *)CTX_PARM4(ctx);
    if (do_truncate_has_idmap_arg) {
        // prevent the verifier from whining
        bpf_probe_read(&f, sizeof(f), &f);
        f = (struct file *)CTX_PARM5(ctx);
    }
    if (f == NULL) {
        return 0;
    }
    return handle_open(ctx, get_file_f_path_addr(f), RESOLVE_NOW);
}

HOOK_ENTRY("vfs_truncate")
int hook_vfs_truncate(ctx_t *ctx) {
    struct path *path = (struct path *)CTX_PARM1(ctx);
    return handle_open(ctx, path, RESOLVE_NOW);
}

HOOK_ENTRY("security_file_truncate")
int hook_security_file_truncate(ctx_t *ctx) {
    struct file *f = (struct file *)CTX_PARM1(ctx);
    if (f == NULL) {
        return 0;
    }
    return handle_open(ctx, get_file_f_path_addr(f), RESOLVE_NOW);
}

HOOK_ENTRY("security_path_truncate")
int hook_security_path_truncate(ctx_t *ctx) {
    struct path *path = (struct path *)CTX_PARM1(ctx);
    return handle_open(ctx, path, RESOLVE_NOW);
}

HOOK_ENTRY("vfs_open")
int hook_vfs_open(ctx_t *ctx) {
    struct path *path = (struct path *)CTX_PARM1(ctx);
    return handle_open(ctx, path, RESOLVE_AT_SECURITY_FILE_OPEN);
}

#ifdef USE_FENTRY
// is_current_chrooted reports whether the root of the current task isn't the root of its mount namespace, or can't be
// read
static __always_inline int is_current_chrooted() {
    u64 task_struct_fs_offset, fs_struct_root_offset, task_struct_nsproxy_offset, nsproxy_mnt_ns_offset;
    u64 mnt_namespace_root_offset, mount_mnt_offset, path_mnt_offset, path_dentry_offset, vfsmount_mnt_root_offset;
    LOAD_CONSTANT("task_struct_fs_offset", task_struct_fs_offset);
    LOAD_CONSTANT("fs_struct_root_offset", fs_struct_root_offset);
    LOAD_CONSTANT("task_struct_nsproxy_offset", task_struct_nsproxy_offset);
    LOAD_CONSTANT("nsproxy_mnt_ns_offset", nsproxy_mnt_ns_offset);
    LOAD_CONSTANT("mnt_namespace_root_offset", mnt_namespace_root_offset);
    LOAD_CONSTANT("mount_mnt_offset", mount_mnt_offset);
    LOAD_CONSTANT("path_mnt_offset", path_mnt_offset);
    LOAD_CONSTANT("path_dentry_offset", path_dentry_offset);
    LOAD_CONSTANT("vfsmount_mnt_root_offset", vfsmount_mnt_root_offset);

    void *task = (void *)bpf_get_current_task();

    // root of the task
    void *fs = NULL;
    bpf_probe_read(&fs, sizeof(fs), task + task_struct_fs_offset);
    if (!fs) {
        return 1;
    }
    void *root_mnt = NULL;
    void *root_dentry = NULL;
    bpf_probe_read(&root_mnt, sizeof(root_mnt), fs + fs_struct_root_offset + path_mnt_offset);
    bpf_probe_read(&root_dentry, sizeof(root_dentry), fs + fs_struct_root_offset + path_dentry_offset);

    // root of its mount namespace
    void *nsproxy = NULL;
    bpf_probe_read(&nsproxy, sizeof(nsproxy), task + task_struct_nsproxy_offset);
    if (!nsproxy) {
        return 1;
    }
    void *mnt_ns = NULL;
    bpf_probe_read(&mnt_ns, sizeof(mnt_ns), nsproxy + nsproxy_mnt_ns_offset);
    if (!mnt_ns) {
        return 1;
    }
    void *ns_root = NULL;
    bpf_probe_read(&ns_root, sizeof(ns_root), mnt_ns + mnt_namespace_root_offset);
    if (!ns_root) {
        return 1;
    }
    void *ns_root_mnt = ns_root + mount_mnt_offset;
    void *ns_root_dentry = NULL;
    bpf_probe_read(&ns_root_dentry, sizeof(ns_root_dentry), ns_root_mnt + vfsmount_mnt_root_offset);

    return root_mnt != ns_root_mnt || root_dentry != ns_root_dentry;
}

// open_discarded_by_inode applies the inode discarders the dentry resolver applies while it walks: on the file and on
// its first 3 parents.
static __always_inline int open_discarded_by_inode(struct syscall_cache_t *syscall) {
    u32 zero = 0;
    struct is_discarded_by_inode_t *params = bpf_map_lookup_elem(&is_discarded_by_inode_gen, &zero);
    if (!params) {
        return 0;
    }
    *params = (struct is_discarded_by_inode_t){
        .event_type = syscall->type,
        .now = bpf_ktime_get_ns(),
    };

    struct dentry *dentry = syscall->open.dentry;
    struct dentry *d_parent = NULL;
    params->discarder.path_key.mount_id = syscall->open.file.path_key.mount_id;
    params->discarder.path_key.ino = syscall->open.file.path_key.ino;

#pragma unroll
    for (int i = 0; i <= 3; i++) {
        params->discarder.is_leaf = i == 0;
        if (is_discarded_by_inode(params)) {
            return 1;
        }

        read_dentry_parent(dentry, &d_parent);
        if (!d_parent || d_parent == dentry) {
            break;
        }
        dentry = d_parent;
        params->discarder.path_key.ino = get_dentry_ino(dentry);
    }
    return 0;
}

// resolve_open_dpath resolves the path of the file with bpf_d_path, in place of the dentry resolver. It returns 0 when
// the dentry resolver has to resolve it: path too long, unlinked file, or an activity dump or a sample that must see
// the events the discarders would drop.
static __always_inline int resolve_open_dpath(ctx_t *ctx, struct syscall_cache_t *syscall, struct file *file) {
    u64 open_dpath_enabled;
    LOAD_CONSTANT("open_dpath_enabled", open_dpath_enabled);
    if (!open_dpath_enabled || syscall->open.file.metadata.nlink == 0 || (syscall->resolver.flags & RESOLVER_FLAG_SAMPLED)) {
        return 0;
    }

    // the cgroup resolver looks up the dentries of the cgroupfs directories in the pathnames map
    if (syscall->state == INTERNAL || is_cgroup2fs(syscall->open.dentry)) {
        return 0;
    }

    // bpf_d_path resolves the path from the root of the task, which a chroot changes
    if (is_current_chrooted()) {
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    if (is_activity_dump_running(ctx, pid_tgid >> 32, bpf_ktime_get_ns(), syscall->type)) {
        // for the dentry resolver not to take another token of the rate limiter
        syscall->resolver.flags |= RESOLVER_FLAG_ACTIVITY_DUMP_RUNNING;
        return 0;
    }

    if ((syscall->resolver.flags & RESOLVER_FLAG_APPLY_DISCARDERS) && open_discarded_by_inode(syscall)) {
        syscall->open.resolution_deferred = 0;
        if (syscall->state != ACCEPTED) {
            syscall->state = DISCARDED;
            monitor_discarded(EVENT_OPEN);
        }
        return 1;
    }

    u32 zero = 0;
    struct open_dpath_t *dpath = bpf_map_lookup_elem(&open_dpath_gen, &zero);
    if (!dpath) {
        return 0;
    }

    // -ENAMETOOLONG when the path doesn't fit
    long len = bpf_d_path(get_file_f_path_addr(file), dpath->path, sizeof(dpath->path));
    if (len <= 0) {
        return 0;
    }
    dpath->len = len;

    if (bpf_map_update_elem(&open_dpaths, &pid_tgid, dpath, BPF_ANY) < 0) {
        return 0;
    }

    syscall->open.resolution_deferred = 0;
    syscall->open.dpath_resolved = 1;
    return 1;
}

HOOK_ENTRY("security_file_open")
int hook_security_file_open(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall || !syscall->open.resolution_deferred) {
        return 0;
    }

    // skip the files opened on behalf of the one of the syscall, like the backing files of overlayfs
    struct file *file = (struct file *)CTX_PARM1(ctx);
    if (get_file_dentry(file) != syscall->open.dentry) {
        return 0;
    }

    if (resolve_open_dpath(ctx, syscall, file)) {
        return 0;
    }

    return resolve_deferred_open_dentry(ctx, syscall);
}

HOOK_EXIT("vfs_open")
int rethook_vfs_open(ctx_t *ctx) {
    // the open failed before security_file_open
    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall || !syscall->open.resolution_deferred) {
        return 0;
    }

    return resolve_deferred_open_dentry(ctx, syscall);
}
#endif

HOOK_ENTRY("terminate_walk")
int hook_terminate_walk(ctx_t *ctx) {
    struct path *path = (struct path *)CTX_PARM1(ctx);
    return handle_open(ctx, path, RESOLVE_NOW);
}

HOOK_ENTRY("do_dentry_open")
int hook_do_dentry_open(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_EXEC);
    if (!syscall) {
        return 0;
    }

    struct file *file = (struct file *)CTX_PARM1(ctx);

    u64 do_dentry_open_without_inode;
    LOAD_CONSTANT("do_dentry_open_without_inode", do_dentry_open_without_inode);

    struct inode *inode = NULL;
    if (!do_dentry_open_without_inode) {
        inode = (struct inode *)CTX_PARM2(ctx);
    }

    return handle_exec_event(ctx, syscall, file, inode);
}

static __always_inline int trace_io_openat(ctx_t *ctx) {
    void *raw_req = (void *)CTX_PARM1(ctx);

    struct io_open req;
    if (bpf_probe_read(&req, sizeof(req), raw_req)) {
        return 0;
    }

    u64 pid_tgid = get_pid_tgid_from_iouring(raw_req);

    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall) {
        unsigned int flags = req.how.flags & VALID_OPEN_FLAGS;
        umode_t mode = req.how.mode & S_IALLUGO;
        return trace__sys_openat2(ctx, NULL, flags, mode, pid_tgid);
    } else {
        syscall->open.pid_tgid = get_pid_tgid_from_iouring(raw_req);
    }
    return 0;
}

HOOK_ENTRY("io_openat")
int hook_io_openat(ctx_t *ctx) {
    return trace_io_openat(ctx);
}

HOOK_ENTRY("io_openat2")
int hook_io_openat2(ctx_t *ctx) {
    return trace_io_openat(ctx);
}

// io_ftruncate (IORING_OP_FTRUNCATE, kernel 6.9+) calls do_ftruncate -> do_truncate, which
// is already hooked (hook_do_truncate). As with the ftruncate syscall, we model it as an
// open with O_TRUNC and let the do_truncate hook resolve the path from the file.
HOOK_ENTRY("io_ftruncate")
int hook_io_ftruncate(ctx_t *ctx) {
    void *raw_req = (void *)CTX_PARM1(ctx);
    u64 pid_tgid = get_pid_tgid_from_iouring(raw_req);
    int flags = O_CREAT | O_WRONLY | O_TRUNC;
    return trace__sys_openat2(ctx, NULL, flags, 0, pid_tgid);
}

// used by both tail call callback and directly for tracepoints
// fill_open_dpath copies the path resolved with bpf_d_path at the end of the event, and sends the event up to it
static __always_inline void fill_open_dpath(struct syscall_cache_t *syscall, struct open_event_t *event) {
    u32 size = offsetof(struct open_event_t, dpath);
#ifdef USE_FENTRY
    if (syscall->open.dpath_resolved) {
        u64 pid_tgid = bpf_get_current_pid_tgid();
        struct open_dpath_t *dpath = bpf_map_lookup_elem(&open_dpaths, &pid_tgid);
        if (dpath) {
            u32 len = dpath->len;
            if (len > sizeof(event->dpath)) {
                len = sizeof(event->dpath);
            }
            bpf_probe_read_kernel(event->dpath, sizeof(event->dpath), dpath->path);
            event->dpath_len = len;
            size += len;
        }
    }
#endif
    span_fill_set_size(size);
}

static __always_inline void delete_open_dpath(struct syscall_cache_t *syscall) {
#ifdef USE_FENTRY
    if (syscall->open.dpath_resolved) {
        u64 pid_tgid = bpf_get_current_pid_tgid();
        bpf_map_delete_elem(&open_dpaths, &pid_tgid);
    }
#endif
}

static __always_inline int _sys_open_ret_impl(void *ctx, struct syscall_cache_t *syscall, enum TAIL_CALL_PROG_TYPE prog_type) {
    if (IS_UNHANDLED_ERROR(syscall->retval)) {
        goto pop_and_exit;
    }

    apply_dentry_resolution_outcome(syscall, EVENT_OPEN);
    if (syscall->state == DISCARDED) {
        // emit a sample refresh if the dedup map flagged one
        if (syscall->resolver.flags & SAMPLE_REFRESH_NEEDED) {
            struct sample_refresh_event_t ev = {};
            ev.cookie = syscall->sample_cookie;
            send_event(ctx, EVENT_SAMPLE_REFRESH, ev);
        }
        goto pop_and_exit;
    }

    if (!syscall->open.dpath_resolved && syscall->resolver.ret <= 0) {
        goto pop_and_exit;
    }

    struct open_event_t *event = SPAN_FILL_EVENT(struct open_event_t, EVENT_OPEN);
    if (!event) {
        goto pop_and_exit;
    }
    event->syscall.retval = syscall->retval;
    event->syscall_ctx.id = syscall->ctx_id;
    event->event.flags = (syscall->async ? EVENT_FLAGS_ASYNC : 0) |
                         (syscall->resolver.flags & RESOLVER_FLAG_SAVED_BY_ACTIVITY_DUMP ? EVENT_FLAGS_SAVED_BY_AD : 0) |
                         (syscall->resolver.flags & RESOLVER_FLAG_ACTIVITY_DUMP_RUNNING ? EVENT_FLAGS_ACTIVITY_DUMP_SAMPLE : 0) |
                         (syscall->state == INTERNAL ? EVENT_FLAGS_INTERNAL : 0);
    event->file = syscall->open.file;
    event->flags = syscall->open.flags;
    event->mode = syscall->open.mode;
    event->sample_cookie = syscall->sample_cookie;
    fill_open_dpath(syscall, event);

    fill_file(syscall->open.dentry, &event->file);

    // INTERNAL cgroupfs events are forwarded only to feed the userspace cgroup resolver,
    // which only cares about directory entries; drop the rest.
    if (syscall->state == INTERNAL && !S_ISDIR(event->file.metadata.mode)) {
        goto pop_and_exit;
    }

    struct proc_cache_t *entry;
    if (syscall->open.pid_tgid != 0) {
        entry = fill_process_context_with_pid_tgid(&event->process, syscall->open.pid_tgid);
    } else {
        entry = fill_process_context(&event->process);
    }
    fill_cgroup_context(entry, &event->cgroup);

    delete_open_dpath(syscall);
    pop_syscall(EVENT_OPEN);

    span_fill_tail_call(ctx, prog_type);

pop_and_exit:
    delete_open_dpath(syscall);
    pop_syscall(EVENT_OPEN);
    return 0;
}

static __always_inline int _sys_open_ret(void *ctx, struct syscall_cache_t *syscall) {
    return _sys_open_ret_impl(ctx, syscall, KPROBE_OR_FENTRY_TYPE);
}

TAIL_CALL_FNC(sys_open_ret_cb, void *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall || !syscall->open.dentry) {
        pop_syscall(EVENT_OPEN);
        return 0;
    }
    // the entry is released inside _sys_open_ret_impl, after its last read
    return _sys_open_ret(ctx, syscall);
}

// get and set the retval then tail call so that only one program is used for all the syscall ret
static __always_inline int sys_open_ret(void *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall) {
        return 0;
    }
    syscall->retval = SYSCALL_PARMRET(ctx);

    bpf_tail_call_compat(ctx, &open_ret_progs, 0);

    return 0;
}

HOOK_SYSCALL_EXIT(creat) {
    return sys_open_ret(ctx);
}

HOOK_SYSCALL_COMPAT_EXIT(open_by_handle_at) {
    return sys_open_ret(ctx);
}

HOOK_SYSCALL_COMPAT_EXIT(truncate) {
    return sys_open_ret(ctx);
}

HOOK_SYSCALL_COMPAT_EXIT(ftruncate) {
    return sys_open_ret(ctx);
}

HOOK_EXIT("io_ftruncate")
int rethook_io_ftruncate(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall || !syscall->open.dentry) {
        pop_syscall(EVENT_OPEN);
        return 0;
    }
    syscall->retval = CTX_PARMRET(ctx);
    // the entry is released inside _sys_open_ret_impl, after its last read
    return _sys_open_ret(ctx, syscall);
}

HOOK_SYSCALL_COMPAT_EXIT(open) {
    return sys_open_ret(ctx);
}

HOOK_SYSCALL_COMPAT_EXIT(openat) {
    return sys_open_ret(ctx);
}

HOOK_SYSCALL_EXIT(openat2) {
    return sys_open_ret(ctx);
}

TAIL_CALL_TRACEPOINT_FNC(handle_sys_open_exit, struct tracepoint_raw_syscalls_sys_exit_t *args) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall || !syscall->open.dentry) {
        pop_syscall(EVENT_OPEN);
        return 0;
    }
    syscall->retval = args->ret;
    // the entry is released inside _sys_open_ret_impl, after its last read
    return _sys_open_ret_impl(args, syscall, TRACEPOINT_TYPE);
}

HOOK_EXIT("io_openat2")
int rethook_io_openat2(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall || !syscall->open.dentry) {
        pop_syscall(EVENT_OPEN);
        return 0;
    }
    syscall->retval = CTX_PARMRET(ctx);
    // the entry is released inside _sys_open_ret_impl, after its last read
    return _sys_open_ret(ctx, syscall);
}

#endif
