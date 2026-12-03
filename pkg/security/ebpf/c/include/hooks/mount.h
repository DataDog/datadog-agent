#ifndef _HOOKS_MOUNT_H_
#define _HOOKS_MOUNT_H_

#include "constants/syscall_macro.h"
#include "helpers/approvers.h"
#include "helpers/events_predicates.h"
#include "helpers/filesystem.h"
#include "helpers/span_fill.h"
#include "helpers/syscalls.h"

HOOK_ENTRY("mnt_want_write")
int hook_mnt_want_write(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall_with(mnt_want_write_predicate);
    if (!syscall) {
        return 0;
    }

    struct vfsmount *mnt = (struct vfsmount *)CTX_PARM1(ctx);

    switch (syscall->type) {
    case EVENT_UTIME:
        if (syscall->setattr.file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->setattr.file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        break;
    case EVENT_CHMOD:
        if (syscall->setattr.file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->setattr.file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        break;
    case EVENT_CHOWN:
        if (syscall->setattr.file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->setattr.file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        break;
    case EVENT_RENAME:
        if (syscall->rename.src_file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->rename.src_file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        syscall->rename.target_file.path_key.mount_id = syscall->rename.src_file.path_key.mount_id;
        break;
    case EVENT_RMDIR:
        if (syscall->rmdir.file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->rmdir.file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        break;
    case EVENT_UNLINK:
        if (syscall->unlink.file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->unlink.file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        break;
    case EVENT_SETXATTR:
        if (syscall->xattr.file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->xattr.file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        break;
    case EVENT_REMOVEXATTR:
        if (syscall->xattr.file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->xattr.file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        break;
    }
    return 0;
}

static __always_inline int trace__mnt_want_write_file(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall_with(mnt_want_write_file_predicate);
    if (!syscall) {
        return 0;
    }

    struct file *file = (struct file *)CTX_PARM1(ctx);
    struct vfsmount *mnt;
    bpf_probe_read(&mnt, sizeof(mnt), &get_file_f_path_addr(file)->mnt);

    switch (syscall->type) {
    case EVENT_CHOWN:
        if (syscall->setattr.file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->setattr.file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        break;
    case EVENT_SETXATTR:
        if (syscall->xattr.file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->xattr.file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        break;
    case EVENT_REMOVEXATTR:
        if (syscall->xattr.file.path_key.mount_id > 0) {
            return 0;
        }
        syscall->xattr.file.path_key.mount_id = get_vfsmount_mount_id(mnt);
        break;
    }
    return 0;
}

HOOK_ENTRY("mnt_want_write_file")
int hook_mnt_want_write_file(ctx_t *ctx) {
    return trace__mnt_want_write_file(ctx);
}

// mnt_want_write_file_path was used on old kernels (RHEL 7)
HOOK_ENTRY("mnt_want_write_file_path")
int hook_mnt_want_write_file_path(ctx_t *ctx) {
    return trace__mnt_want_write_file(ctx);
}

HOOK_SYSCALL_COMPAT_ENTRY3(mount, const char *, source, const char *, target, const char *, fstype) {
    struct syscall_cache_t syscall = {
        .type = EVENT_MOUNT,
    };

    collect_syscall_ctx(&syscall, SYSCALL_CTX_ARG_STR(0) | SYSCALL_CTX_ARG_STR(1) | SYSCALL_CTX_ARG_STR(2), (void *)source, (void *)target, (void *)fstype);
    cache_syscall_update_cgroup(ctx, &syscall);

    return 0;
}

HOOK_SYSCALL_ENTRY1(unshare, unsigned long, flags) {
    // unshare(0) is a no-op, there is nothing to report
    if (!flags) {
        return 0;
    }

    // CLONE_NEWNS is cached rules or no rules, the mount resolver relies on this entry
    if (!((flags & CLONE_NEWNS) || is_event_enabled(EVENT_UNSHARE))) {
        return 0;
    }

    struct syscall_cache_t syscall = {
        .type = EVENT_UNSHARE,
        .policy = fetch_policy(EVENT_UNSHARE),
        .mount = {
            .unshare_flags = flags,
        },
    };

    cache_syscall_update_cgroup(ctx, &syscall);

    return 0;
}

static int __attribute__((always_inline)) sys_unshare_ret(void *ctx, int retval) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_UNSHARE);
    if (!syscall) {
        return 0;
    }

    // the CLONE_NEWNS entry above is cached even with no rule loaded
    if (!is_event_enabled(EVENT_UNSHARE)) {
        pop_syscall(EVENT_UNSHARE);
        return 0;
    }

    if (approve_syscall(syscall, unshare_approvers) == DISCARDED) {
        pop_syscall(EVENT_UNSHARE);
        return 0;
    }

    struct unshare_event_t event = {
        .syscall.retval = retval,
        .flags = syscall->mount.unshare_flags,
    };

    pop_syscall(EVENT_UNSHARE);

    struct proc_cache_t *entry = fill_process_context(&event.process);
    fill_cgroup_context(entry, &event.cgroup);
    fill_span_context(&event.span, &event.go_labels);

    send_event(ctx, EVENT_UNSHARE, event);
    return 0;
}

HOOK_SYSCALL_EXIT(unshare) {
    return sys_unshare_ret(ctx, (int)SYSCALL_PARMRET(ctx));
}

TAIL_CALL_TRACEPOINT_FNC(handle_sys_unshare_exit, struct tracepoint_raw_syscalls_sys_exit_t *args) {
    return sys_unshare_ret(args, args->ret);
}

static __always_inline u32 resolve_mount_ns_inum(struct mount *newmnt, struct mount *parent) {
    u32 ns_inum = get_mount_mount_ns_inum(newmnt);
    if (ns_inum != 0 && ns_inum != MNT_NS_ANON_INO) {
        return ns_inum;
    }
    if (parent && parent != newmnt) {
        u32 parent_ns_inum = get_mount_mount_ns_inum(parent);
        if (parent_ns_inum != 0 && parent_ns_inum != MNT_NS_ANON_INO) {
            return parent_ns_inum;
        }
    }
    return 0;
}

static __always_inline void record_clone_mount(struct syscall_cache_t *syscall, u32 mount_id) {
    #pragma unroll
    for (int i = 0; i < MAX_PENDING_CLONE_MNTS; i++) {
        if (syscall->mount.clone_mounts[i].mount_id == 0 || syscall->mount.clone_mounts[i].mount_id == mount_id) {
            syscall->mount.clone_mounts[i].mount_id = mount_id;
            syscall->mount.clone_mounts[i].bind_src_mount_id = syscall->mount.pending_bind_src_mount_id;
            syscall->mount.clone_mounts[i].bind_src_mount_id_unique = syscall->mount.pending_bind_src_mount_id_unique;
            break;
        }
    }
    syscall->mount.pending_bind_src_mount_id = 0;
    syscall->mount.pending_bind_src_mount_id_unique = 0;
}

static __always_inline void consume_clone_mount(struct syscall_cache_t *syscall, u32 mount_id) {
    syscall->mount.bind_src_mount_id = 0;
    syscall->mount.bind_src_mount_id_unique = 0;
    #pragma unroll
    for (int i = 0; i < MAX_PENDING_CLONE_MNTS; i++) {
        if (syscall->mount.clone_mounts[i].mount_id == mount_id) {
            syscall->mount.bind_src_mount_id = syscall->mount.clone_mounts[i].bind_src_mount_id;
            syscall->mount.bind_src_mount_id_unique = syscall->mount.clone_mounts[i].bind_src_mount_id_unique;
            syscall->mount.clone_mounts[i].mount_id = 0;
            return;
        }
    }
    if (syscall->mount.pending_bind_src_mount_id != 0) {
        syscall->mount.bind_src_mount_id = syscall->mount.pending_bind_src_mount_id;
        syscall->mount.bind_src_mount_id_unique = syscall->mount.pending_bind_src_mount_id_unique;
        syscall->mount.pending_bind_src_mount_id = 0;
        syscall->mount.pending_bind_src_mount_id_unique = 0;
    }
}

static __always_inline void fill_mount_fields(struct syscall_cache_t *syscall, struct mount_fields_t *mfields) {
    mfields->root_key = syscall->mount.root_key;
    mfields->mountpoint_key = syscall->mount.mountpoint_key;
    mfields->device = syscall->mount.device;
    mfields->bind_src_mount_id = syscall->mount.bind_src_mount_id;
    mfields->ns_inum = syscall->mount.ns_inum;
    mfields->mount_id_unique = syscall->mount.mount_id_unique;
    mfields->parent_mount_id_unique = syscall->mount.parent_mount_id_unique;
    mfields->bind_src_mount_id_unique = syscall->mount.bind_src_mount_id_unique;
    mfields->mnt_flags = syscall->mount.mnt_flags;
    mfields->bind_mount_overflow = syscall->mount.overflow;
    bpf_probe_read_str(&mfields->fstype, sizeof(mfields->fstype), (void *)syscall->mount.fstype);
}

static __always_inline int send_detached_event(void *ctx, struct syscall_cache_t *syscall, enum TAIL_CALL_PROG_TYPE prog_type) {
    if (syscall->type == EVENT_UNSHARE && (syscall->mount.unshare_flags & CLONE_NEWNS)) {
        struct unshare_mntns_event_t event = { 0 };
        fill_mount_fields(syscall, &event.mountfields);
        event.mountfields.visible = true;
        event.mountfields.detached = true;
        send_event(ctx, EVENT_UNSHARE_MNTNS, event);
        return 0;
    }

    struct mount_event_t *event = SPAN_FILL_EVENT(struct mount_event_t, EVENT_MOUNT);
    if (!event) {
        return 0;
    }
    event->syscall_ctx.id = syscall->ctx_id;
    event->source = SOURCE_OPEN_TREE;
    event->mountfields.visible = false;
    event->mountfields.detached = true;

    if (syscall->type == EVENT_FSMOUNT) {
        event->source = SOURCE_FSMOUNT;
    }

    fill_mount_fields(syscall, &event->mountfields);

    // only pop EVENT_FSMOUNT, the other mount types are released by another exit hook
    pop_syscall(EVENT_FSMOUNT);

    struct proc_cache_t *entry = fill_process_context(&event->process);
    fill_cgroup_context(entry, &event->cgroup);

    span_fill_tail_call(ctx, prog_type);

    return 0;
}

static __always_inline void handle_new_mount_impl(void *ctx, struct syscall_cache_t *syscall, enum TAIL_CALL_PROG_TYPE prog_type, bool detached) {
    // populate the root dentry key
    struct dentry *root_dentry = get_vfsmount_dentry(get_mount_vfsmount(syscall->mount.newmnt));
    syscall->mount.root_key.mount_id = get_mount_mount_id(syscall->mount.newmnt);
    syscall->mount.mount_id_unique = get_mount_mount_id_unique(syscall->mount.newmnt);
    syscall->mount.root_key.ino = get_dentry_ino(root_dentry);
    update_path_id(&syscall->mount.root_key, 0, PATH_ID_INVALIDATE_TYPE_NONE);
    if (S_ISDIR(get_dentry_mode(root_dentry))) {
        syscall->mount.root_key.path_id &= ~PATH_ID_LOW_MASK;
    }

    consume_clone_mount(syscall, syscall->mount.root_key.mount_id);

    if(!detached) {
        // populate the mountpoint dentry key
        syscall->mount.mountpoint_key.mount_id = get_mount_mount_id(syscall->mount.parent);
        syscall->mount.parent_mount_id_unique = get_mount_mount_id_unique(syscall->mount.parent);
        syscall->mount.mountpoint_key.ino = get_dentry_ino(syscall->mount.mountpoint_dentry);
        update_path_id(&syscall->mount.mountpoint_key, 0, PATH_ID_INVALIDATE_TYPE_NONE);
        if (S_ISDIR(get_dentry_mode(syscall->mount.mountpoint_dentry))) {
            syscall->mount.mountpoint_key.path_id &= ~PATH_ID_LOW_MASK;
        }
    } else {
        syscall->mount.mountpoint_key = (struct path_key_t){ 0 };
        syscall->mount.parent_mount_id_unique = 0;
    }

    // populate the device of the new mount
    syscall->mount.device = get_mount_dev(syscall->mount.newmnt);

    // populate the vfsmount flags of the new mount
    syscall->mount.mnt_flags = get_vfsmount_mount_flags(get_mount_vfsmount(syscall->mount.newmnt));

    // populate the fs type of the new mount
    struct super_block *sb = get_dentry_sb(root_dentry);
    struct file_system_type *s_type = get_super_block_fs(sb);
    bpf_probe_read(&syscall->mount.fstype, sizeof(syscall->mount.fstype), &s_type->name);

    if (syscall->mount.root_key.mount_id == 0 || (!detached && syscall->mount.mountpoint_key.mount_id == 0) || syscall->mount.device == 0) {
        if (syscall->mount.pop_on_completion) {
            pop_syscall(syscall->type);
        }
        return;
    }

    if(!detached) {
        syscall->resolver.key = syscall->mount.root_key;
        syscall->resolver.dentry = root_dentry;
        syscall->resolver.event_type = 0;
        syscall->resolver.flags = 0;
        syscall->resolver.callback = select_dr_key(prog_type, DR_MOUNT_STAGE_ONE_CALLBACK_KPROBE_KEY, DR_MOUNT_STAGE_ONE_CALLBACK_TRACEPOINT_KEY);
        syscall->resolver.iteration = 0;
        syscall->resolver.ret = 0;

        resolve_dentry(ctx, prog_type);

        if (syscall->mount.pop_on_completion) {
            pop_syscall(syscall->type);
        }
    } else {
        send_detached_event(ctx, syscall, prog_type);
    }
}

static __always_inline void handle_new_mount(void *ctx, struct syscall_cache_t *syscall, bool detached) {
    handle_new_mount_impl(ctx, syscall, KPROBE_OR_FENTRY_TYPE, detached);
}

static __always_inline int dr_mount_stage_one_callback(void *ctx, enum TAIL_CALL_PROG_TYPE prog_type) {
    struct syscall_cache_t *syscall = peek_syscall_with(mountpoint_predicate);
    if (!syscall) {
        return 0;
    }

    syscall->resolver.key = syscall->mount.mountpoint_key;
    syscall->resolver.dentry = syscall->mount.mountpoint_dentry;
    syscall->resolver.event_type = 0;
    syscall->resolver.flags = 0;
    syscall->resolver.callback = select_dr_key(prog_type, DR_MOUNT_STAGE_TWO_CALLBACK_KPROBE_KEY, DR_MOUNT_STAGE_TWO_CALLBACK_TRACEPOINT_KEY);
    syscall->resolver.iteration = 0;
    syscall->resolver.ret = 0;

    resolve_dentry(ctx, prog_type);
    if (syscall->mount.pop_on_completion) {
        pop_syscall(syscall->type);
    }

    return 0;
}

TAIL_CALL_FNC(dr_mount_stage_one_callback, ctx_t *ctx) {
    return dr_mount_stage_one_callback(ctx, KPROBE_OR_FENTRY_TYPE);
}

TAIL_CALL_TRACEPOINT_FNC(dr_mount_stage_one_callback, struct tracepoint_syscalls_sys_exit_t *args) {
    return dr_mount_stage_one_callback(args, TRACEPOINT_TYPE);
}

static __always_inline int dr_mount_stage_two_callback(void *ctx, enum TAIL_CALL_PROG_TYPE prog_type) {
    struct syscall_cache_t *syscall = peek_syscall_with(mountpoint_predicate);
    if (!syscall) {
        return 0;
    }

    if (syscall->type == EVENT_MOUNT || syscall->type == EVENT_OPEN_TREE || syscall->type == EVENT_MOVE_MOUNT || syscall->type == EVENT_PIVOT_ROOT) {
        // the mount_event_t is emitted under one of three event types depending
        // on the syscall; pick it up front so the staging slot header is correct.
        u64 event_type = EVENT_MOUNT;
        if (syscall->type == EVENT_PIVOT_ROOT) {
            event_type = EVENT_PIVOT_ROOT;
        } else if (syscall->type == EVENT_MOVE_MOUNT) {
            event_type = EVENT_MOVE_MOUNT;
        }

        struct mount_event_t *event = SPAN_FILL_EVENT(struct mount_event_t, event_type);
        if (!event) {
            if (syscall->mount.pop_on_completion) {
                pop_syscall(syscall->type);
            }
            return 0;
        }
        event->syscall_ctx.id = syscall->ctx_id;
        event->source = SOURCE_OPEN_TREE;

        fill_mount_fields(syscall, &event->mountfields);
        struct proc_cache_t *entry = fill_process_context(&event->process);
        fill_cgroup_context(entry, &event->cgroup);
        if (syscall->type != EVENT_OPEN_TREE) {
            // Only the first mount of a detached copy is detached from the VFS
            // All the other mounts are ultimately attached to the detached mount
            // That's why they aren't detached but are visible
            event->mountfields.visible = true;
            if(syscall->type == EVENT_MOUNT) {
                event->source = SOURCE_MOUNT;
            } else {
                event->source = SOURCE_MOVE_MOUNT;
            }
        }
        if (syscall->type == EVENT_PIVOT_ROOT) {
            event->source = SOURCE_PIVOT_ROOT;
        }
        if (syscall->mount.pop_on_completion) {
            pop_syscall(syscall->type);
        }
        span_fill_tail_call(ctx, prog_type);
    } else if (syscall->type == EVENT_UNSHARE && (syscall->mount.unshare_flags & CLONE_NEWNS)) {
        struct unshare_mntns_event_t event = { 0 };

        fill_mount_fields(syscall, &event.mountfields);

        // unshare carries no span/go-labels; send_event directly
        send_event(ctx, EVENT_UNSHARE_MNTNS, event);
    }

    return 0;
}

TAIL_CALL_FNC(dr_mount_stage_two_callback, ctx_t *ctx) {
    return dr_mount_stage_two_callback(ctx, KPROBE_OR_FENTRY_TYPE);
}

TAIL_CALL_TRACEPOINT_FNC(dr_mount_stage_two_callback, struct tracepoint_syscalls_sys_exit_t *args) {
    return dr_mount_stage_two_callback(args, TRACEPOINT_TYPE);
}

static __always_inline int handle_attached_mount(ctx_t *ctx, struct syscall_cache_t *syscall, struct mount *newmnt, struct mount *parent, struct dentry *mountpoint_dentry, bool allow_reparent) {
    if (!newmnt || !parent || !mountpoint_dentry || newmnt == parent) {
        return 0;
    }

    u32 mount_id = get_mount_mount_id(newmnt);
    if (mount_id == 0) {
        return 0;
    }

    bool already_seen = false;
    #pragma unroll
    for (int i = 0; i < MAX_MOUNTS_PER_SYSCALL; i++) {
        if (syscall->mount.seen_mount_ids[i] == mount_id) {
            already_seen = true;
            break;
        }
    }

    if (already_seen && !allow_reparent) {
        return 0;
    }

    if (!already_seen) {
        u8 idx = syscall->mount.seen_idx & (MAX_MOUNTS_PER_SYSCALL - 1);
        syscall->mount.seen_mount_ids[idx] = mount_id;
        syscall->mount.seen_idx++;
    }

    syscall->mount.overflow = 0;
    if (syscall->type == EVENT_MOUNT || syscall->type == EVENT_MOVE_MOUNT) {
        if (syscall->mount.mount_ctr >= MAX_MOUNTS_PER_SYSCALL) {
            if (syscall->mount.mount_ctr > MAX_MOUNTS_PER_SYSCALL) {
                return 0;
            }
            syscall->mount.overflow = 1;
        }
    }
    syscall->mount.mount_ctr++;

    syscall->mount.ns_inum = resolve_mount_ns_inum(newmnt, parent);
    syscall->mount.newmnt = newmnt;
    syscall->mount.parent = parent;
    syscall->mount.mountpoint_dentry = mountpoint_dentry;
    syscall->mount.pop_on_completion = 0;

    handle_new_mount(ctx, syscall, false);

    return 0;
}

HOOK_ENTRY("mnt_change_mountpoint")
int hook_mnt_change_mountpoint(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall_with(mountpoint_predicate);
    if (!syscall) {
        return 0;
    }

    struct mount *parent = (struct mount *)CTX_PARM1(ctx);
    struct mountpoint *mp = (struct mountpoint *)CTX_PARM2(ctx);
    struct mount *newmnt = (struct mount *)CTX_PARM3(ctx);

    return handle_attached_mount(ctx, syscall, newmnt, parent, get_mountpoint_dentry(mp), true);
}

HOOK_ENTRY("make_visible")
int hook_make_visible(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall_with(mountpoint_predicate);
    if (!syscall) {
        return 0;
    }

    struct mount *newmnt = (struct mount *)CTX_PARM1(ctx);
    struct mount *parent = get_mount_parent(newmnt);
    struct mountpoint *mp = get_mount_mountpoint(newmnt);

    return handle_attached_mount(ctx, syscall, newmnt, parent, get_mountpoint_dentry(mp), false);
}

HOOK_ENTRY("attach_mnt")
int hook_attach_mnt(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall_with(mountpoint_predicate);
    if (!syscall) {
        return 0;
    }

    struct mount *newmnt = (struct mount *)CTX_PARM1(ctx);
    struct mount *parent = (struct mount *)CTX_PARM2(ctx);
    struct mountpoint *mp = (struct mountpoint *)CTX_PARM3(ctx);

    return handle_attached_mount(ctx, syscall, newmnt, parent, get_mountpoint_dentry(mp), false);
}

HOOK_ENTRY("__attach_mnt")
int hook___attach_mnt(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall_with(mountpoint_predicate);
    if (!syscall) {
        return 0;
    }

    struct mount *newmnt = (struct mount *)CTX_PARM1(ctx);
    struct mount *parent = (struct mount *)CTX_PARM2(ctx);

    return handle_attached_mount(ctx, syscall, newmnt, parent, get_mount_mountpoint_dentry(newmnt), false);
}

HOOK_ENTRY("mnt_set_mountpoint")
int hook_mnt_set_mountpoint(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall_with(mountpoint_predicate);
    if (!syscall) {
        return 0;
    }

    struct mount *parent = (struct mount *)CTX_PARM1(ctx);
    struct mountpoint *mp = (struct mountpoint *)CTX_PARM2(ctx);
    struct mount *newmnt = (struct mount *)CTX_PARM3(ctx);

    return handle_attached_mount(ctx, syscall, newmnt, parent, get_mountpoint_dentry(mp), false);
}

HOOK_ENTRY("clone_mnt")
int hook_clone_mnt(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall_with(mountpoint_predicate);
    if (!syscall) {
        return 0;
    }

    struct mount *bind_src_mnt = (struct mount *)CTX_PARM1(ctx);
    syscall->mount.pending_bind_src_mount_id = get_mount_mount_id(bind_src_mnt);
    syscall->mount.pending_bind_src_mount_id_unique = get_mount_mount_id_unique(bind_src_mnt);

    return 0;
}

HOOK_EXIT("clone_mnt")
int rethook_clone_mnt(ctx_t *ctx) {
    struct syscall_cache_t *fork_syscall = peek_syscall(EVENT_FORK);
    if (fork_syscall) {
        if (!fork_syscall->fork.newmnt) {
            fork_syscall->fork.newmnt = (struct mount *)CTX_PARMRET(ctx);
        }
        return 0;
    }

    struct syscall_cache_t *syscall = peek_syscall_with(mountpoint_predicate);
    if (!syscall) {
        return 0;
    }

    struct mount *ret = (struct mount *)CTX_PARMRET(ctx);
    if (!ret || (unsigned long)ret >= (unsigned long)-4095) {
        syscall->mount.pending_bind_src_mount_id = 0;
        syscall->mount.pending_bind_src_mount_id_unique = 0;
        return 0;
    }

    u32 mount_id = get_mount_mount_id(ret);
    if (mount_id != 0 && syscall->mount.pending_bind_src_mount_id != 0) {
        record_clone_mount(syscall, mount_id);
    }

    syscall->mount.clone_mnt_ctr++;
    if (syscall->mount.clone_mnt_ctr != 1) {
        return 0;
    }

    if (syscall->type == EVENT_OPEN_TREE || (syscall->type == EVENT_UNSHARE && (syscall->mount.unshare_flags & CLONE_NEWNS))) {
        syscall->mount.ns_inum = get_mount_mount_ns_inum(ret);
        syscall->mount.newmnt = ret;
        syscall->mount.pop_on_completion = 0;
        handle_new_mount(ctx, syscall, true);
    }
    return 0;
}

HOOK_ENTRY("attach_recursive_mnt")
int hook_attach_recursive_mnt(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall_with(mount_or_move_mount);
    if (!syscall) {
        return 0;
    }

    if (syscall->mount.mount_ctr != 0 || syscall->mount.newmnt != NULL) {
        return 0;
    }

    struct mount *newmnt = (struct mount *)CTX_PARM1(ctx);
    struct mount *parent = (struct mount *)CTX_PARM2(ctx);
    struct mountpoint *mp = (struct mountpoint *)CTX_PARM3(ctx);
    struct dentry *mountpoint_dentry = get_mountpoint_dentry(mp);
    if (!newmnt || !parent || !mountpoint_dentry || newmnt == parent) {
        return 0;
    }

    syscall->mount.newmnt = newmnt;
    syscall->mount.parent = parent;
    syscall->mount.mountpoint_dentry = mountpoint_dentry;
    syscall->mount.ns_inum = resolve_mount_ns_inum(newmnt, parent);
    return 0;
}

HOOK_ENTRY("propagate_mnt")
int hook_propagate_mnt(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall_with(mount_or_move_mount);
    if (!syscall) {
        return 0;
    }

    if (syscall->mount.mount_ctr != 0 || syscall->mount.newmnt != NULL) {
        return 0;
    }

    struct mount *parent = (struct mount *)CTX_PARM1(ctx);
    struct mountpoint *mp = (struct mountpoint *)CTX_PARM2(ctx);
    struct mount *newmnt = (struct mount *)CTX_PARM3(ctx);
    struct dentry *mountpoint_dentry = get_mountpoint_dentry(mp);
    if (!newmnt || !parent || !mountpoint_dentry || newmnt == parent) {
        return 0;
    }

    syscall->mount.newmnt = newmnt;
    syscall->mount.parent = parent;
    syscall->mount.mountpoint_dentry = mountpoint_dentry;
    syscall->mount.ns_inum = resolve_mount_ns_inum(newmnt, parent);
    return 0;
}

static __always_inline int sys_mount_ret(void *ctx, int retval, enum TAIL_CALL_PROG_TYPE prog_type) {
    if (retval) {
        pop_syscall(EVENT_MOUNT);
        return 0;
    }

    struct syscall_cache_t *syscall = peek_syscall(EVENT_MOUNT);
    if (!syscall) {
        return 0;
    }

    if (syscall->mount.mount_ctr == 0 && syscall->mount.newmnt != NULL) {
        syscall->mount.pop_on_completion = 1;
        handle_new_mount_impl(ctx, syscall, prog_type, false);
        return 0;
    }

    pop_syscall(EVENT_MOUNT);
    return 0;
}

HOOK_SYSCALL_COMPAT_EXIT(mount) {
    int retval = SYSCALL_PARMRET(ctx);
    return sys_mount_ret(ctx, retval, KPROBE_OR_FENTRY_TYPE);
}

TAIL_CALL_TRACEPOINT_FNC(handle_sys_mount_exit, struct tracepoint_raw_syscalls_sys_exit_t *args) {
    return sys_mount_ret(args, args->ret, TRACEPOINT_TYPE);
}

HOOK_EXIT("alloc_vfsmnt")
int rethook_alloc_vfsmnt(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_FSMOUNT);
    if (!syscall) {
        return 0;
    }

    struct mount *newmnt = (struct mount *)CTX_PARMRET(ctx);
    syscall->mount.newmnt = newmnt;

    return 0;
}

HOOK_SYSCALL_ENTRY3(open_tree, int, dfd, const char *, filename, unsigned int, flags)
{
    if (!(flags & OPEN_TREE_CLONE)) {
        return 0;
    }

    struct syscall_cache_t syscall = {
        .type = EVENT_OPEN_TREE,
    };
    cache_syscall_update_cgroup(ctx, &syscall);
    return 0;
}

HOOK_SYSCALL_EXIT(open_tree) {
    pop_syscall(EVENT_OPEN_TREE);
    return 0;
}

HOOK_SYSCALL_ENTRY3(fsmount, int, fs_fd, unsigned int, flags, unsigned int, attr_flags)
{
    struct syscall_cache_t syscall = {
        .type = EVENT_FSMOUNT,
    };

    cache_syscall_update_cgroup(ctx, &syscall);

    return 0;
}

HOOK_SYSCALL_EXIT(fsmount) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_FSMOUNT);
    if (!syscall) {
        // should never happen
        return 0;
    }

    if ((int)SYSCALL_PARMRET(ctx) >= 0) {
        handle_new_mount(ctx, syscall, true);
    }

    pop_syscall(EVENT_FSMOUNT);

    return 0;
}

HOOK_SYSCALL_ENTRY4(move_mount, int, from_dfd, const char *, from_pathname, int, to_dfd, const char *, to_pathname)
{
    struct syscall_cache_t syscall = {
        .type = EVENT_MOVE_MOUNT,
    };

    cache_syscall_update_cgroup(ctx, &syscall);

    return 0;
}


HOOK_SYSCALL_EXIT(move_mount) {
    int retval = (int)SYSCALL_PARMRET(ctx);
    if (retval) {
        pop_syscall(EVENT_MOVE_MOUNT);
        return 0;
    }

    struct syscall_cache_t *syscall = peek_syscall(EVENT_MOVE_MOUNT);
    if (!syscall) {
        // should never happen
        return 0;
    }

    if (syscall->mount.mount_ctr == 0 && syscall->mount.newmnt != NULL) {
        syscall->mount.pop_on_completion = 1;
        handle_new_mount(ctx, syscall, false);
        return 0;
    }

    pop_syscall(EVENT_MOVE_MOUNT);

    return 0;
}

#endif
