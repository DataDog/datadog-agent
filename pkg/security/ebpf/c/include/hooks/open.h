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

static __always_inline int handle_open_resolve(ctx_t *ctx, struct syscall_cache_t *syscall) {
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

    // tail call
    resolve_dentry(ctx, KPROBE_OR_FENTRY_TYPE);

    // if the tail call fails, we need to pop the syscall cache entry
    pop_syscall(EVENT_OPEN);

    return 0;
}

// handle_open_approved completes the approval of an open once all its approvers were tested:
// a rejected open can still be sampled or saved by an activity dump, which an approved one
// mustn't be marked as
static __always_inline int handle_open_approved(ctx_t *ctx, struct syscall_cache_t *syscall) {
    if (syscall->policy.mode == DENY) {
        if (syscall->state == DISCARDED && approve_open_sample(syscall->open.dentry, &syscall->open.file, syscall) == SAMPLED) {
            syscall->state = SAMPLED;
        }
        u32 tgid = bpf_get_current_pid_tgid() >> 32;
        approved_syscall_with_tgid(tgid, syscall);
    } else if (syscall->policy.mode == ACCEPT && approve_open_sample(syscall->open.dentry, &syscall->open.file, syscall) == SAMPLED) {
        syscall->resolver.flags |= RESOLVER_FLAG_SAMPLED;
    }

    return handle_open_resolve(ctx, syscall);
}

static __always_inline int handle_open(ctx_t *ctx, struct path *path) {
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
    syscall->open.path = path;
    syscall->open.file.path_key = path_key;

    set_file_inode(dentry, &syscall->open.file, PATH_ID_INVALIDATE_TYPE_NONE);

    if (syscall->policy.mode != DENY) {
        monitor_event_approved(EVENT_OPEN, POLICY_APPROVER_TYPE);
        syscall->state = APPROVED;
    } else {
        syscall->state = open_approvers(syscall);
        if (syscall->state == DISCARDED && has_ancestor_approvers()) {
            // the walk of the ancestor approvers doesn't fit in the instruction budget of this program
            bpf_tail_call_compat(ctx, &open_ancestor_progs, 0);
            // the tail call failed: the open could be one of an ancestor
            monitor_event_approved(EVENT_OPEN, ANCESTOR_FALLBACK_APPROVER_TYPE);
            syscall->state = APPROVED;
        }
    }

    return handle_open_approved(ctx, syscall);
}

// open_ancestor_approver counts the depth of the file of an open the other approvers rejected,
// for the ancestor approvers to look up its folders
TAIL_CALL_FNC(open_ancestor_approver, ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall) {
        return 0;
    }

    int depth = ancestor_depth(syscall->open.path);
    if (depth >= 0) {
        syscall->open.ancestor_depth = depth;
        bpf_tail_call_compat(ctx, &open_ancestor_progs, 1);
    }
    // the ancestry can't be walked, or the tail call failed: the open could be one of an ancestor
    syscall->state = approve_open_by_ancestor_fallback();
    return handle_open_approved(ctx, syscall);
}

// open_ancestor_lookup tests the ancestor approvers on the folders of the file of an open
TAIL_CALL_FNC(open_ancestor_lookup, ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_OPEN);
    if (!syscall) {
        return 0;
    }

    syscall->state = approve_open_by_ancestor(syscall->open.path, syscall->open.flags, syscall->open.ancestor_depth);
    return handle_open_approved(ctx, syscall);
}

static __always_inline int handle_truncate_path(ctx_t *ctx, struct path *path) {
    if (path == NULL) {
        return 0;
    }
    return handle_open(ctx, path);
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
    return handle_open(ctx, get_file_f_path_addr(f));
}

HOOK_ENTRY("vfs_truncate")
int hook_vfs_truncate(ctx_t *ctx) {
    struct path *path = (struct path *)CTX_PARM1(ctx);
    return handle_open(ctx, path);
}

HOOK_ENTRY("security_file_truncate")
int hook_security_file_truncate(ctx_t *ctx) {
    struct file *f = (struct file *)CTX_PARM1(ctx);
    if (f == NULL) {
        return 0;
    }
    return handle_open(ctx, get_file_f_path_addr(f));
}

HOOK_ENTRY("security_path_truncate")
int hook_security_path_truncate(ctx_t *ctx) {
    struct path *path = (struct path *)CTX_PARM1(ctx);
    return handle_open(ctx, path);
}

HOOK_ENTRY("vfs_open")
int hook_vfs_open(ctx_t *ctx) {
    struct path *path = (struct path *)CTX_PARM1(ctx);
    return handle_open(ctx, path);
}

HOOK_ENTRY("terminate_walk")
int hook_terminate_walk(ctx_t *ctx) {
    struct path *path = (struct path *)CTX_PARM1(ctx);
    return handle_open(ctx, path);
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

    if (syscall->resolver.ret <= 0) {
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

    pop_syscall(EVENT_OPEN);

    span_fill_tail_call(ctx, prog_type);

pop_and_exit:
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
