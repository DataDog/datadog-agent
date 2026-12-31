#ifndef _HOOKS_CGROUP_H_
#define _HOOKS_CGROUP_H_

#include "constants/custom.h"
#include "constants/offsets/filesystem.h"
#include "helpers/process.h"
#include "helpers/span_fill.h"
#include "helpers/syscalls.h"
#include "helpers/utils.h"
#include "hooks/dentry_resolver.h"
#include "structs/dentry_resolver.h"
#include "maps.h"

#define ROOT_CGROUP_PROCS_FILE_INO 2

// cgroup_mount_id map special values:
#define CGROUP_MOUNT_ID_UNSET 0 // initial value at startup, until it got set by cgroup manager
#define CGROUP_MOUNT_ID_NO_FILTER 0xFFFFFFFF // UINT32_MAX, used for cgroup v2 where we don't have to filter
// otherwise for cgroupv1 we specify the pids cgroup mount id

static __attribute__((always_inline)) u32 get_cgroup_mount_id_filter(void) {
    // Retrieve the cgroup mount id to filter on
    u32 key = 0;
    u32 *cgroup_mount_id_filter = (u32 *)bpf_map_lookup_elem(&cgroup_mount_id, &key);
    if (cgroup_mount_id_filter == NULL) {
        return CGROUP_MOUNT_ID_UNSET;
    }
    return *cgroup_mount_id_filter;
}

static __attribute__((always_inline)) bool is_cgroup_mount_id_filter_valid(u32 cgroup_filter, struct path_key_t *key) {
    if (cgroup_filter == CGROUP_MOUNT_ID_UNSET) {
        return false;
    }

    // handle special case for CENTOS7 where we can't retrieve the mount_id of traced cgroup
    if (key->mount_id == 0) {
        if (key->ino == 0) {
            // can happen on CentOS7 with systemd pid 1 being not part of any cgroup
            return false;
        }

        u32 cgroup_write_type = get_cgroup_write_type();
        if (cgroup_write_type == CGROUP_CENTOS_7) {
            return true;
        }
        return false;
    }

    if (cgroup_filter != CGROUP_MOUNT_ID_NO_FILTER && cgroup_filter != key->mount_id) {
        return false;
    }
    return true;
}

// tail call invoked from cache_syscall_update_cgroup; see update_proc_cache_cgroup in
// helpers/syscalls.h for the inline counterpart used by hooks that chain to another tail
// call.
TAIL_CALL_FNC(update_proc_cache_cgroup, void *ctx) {
    update_proc_cache_cgroup();
    return 0;
}

// trace__cgroup_write only records the requested cgroup migration: the process cache and the
// user space resolvers are updated by trace__cgroup_write_ret, once the kernel reported that the
// migration succeeded. Updating them before would let a failed write (to a cgroup the caller is
// not allowed to migrate to, for instance) poison the cgroup/container context of the process.
static __attribute__((always_inline)) int trace__cgroup_write(ctx_t *ctx) {
    u32 cgroup_write_type = get_cgroup_write_type();
    u32 pid;

    switch (cgroup_write_type) {
    case CGROUP_DEFAULT: {
        char *pid_buff = (char *)CTX_PARM2(ctx);
        pid = atoi(pid_buff);
        break;
    }
    case CGROUP_CENTOS_7: {
        pid = (u32)CTX_PARM3(ctx);
        break;
    }
    default:
        // ignore
        return 0;
    }

    // from cgroups(7):
    // Writing the value 0 to a cgroup.procs file causes the writing process to be moved to the corresponding cgroup.
    // in this case we want to grab the tgid of the process that wrote to the file
    if (pid == 0) {
        pid = bpf_get_current_pid_tgid() >> 32;
    }

#ifdef DEBUG_CGROUP
    bpf_printk("trace__cgroup_write %d\n", pid);
#endif

    // Retrieve the cgroup mount id to filter on
    u32 cgroup_mount_id_filter = get_cgroup_mount_id_filter();
    if (cgroup_mount_id_filter == CGROUP_MOUNT_ID_UNSET) {
        // ignore cgroups write event until the filter has been set
        return 0;
    }

    struct syscall_cache_t syscall = {
        .type = EVENT_CGROUP_WRITE,
        .cgroup_write = {
            .pid = pid,
        },
    };
    struct dentry_resolver_input_t *resolver = &syscall.resolver;

    struct dentry *container_d;
#ifdef DEBUG_CGROUP
    char *container_id;
#endif

    switch (cgroup_write_type) {
    case CGROUP_DEFAULT: {
        // Retrieve the container ID from the cgroup path.
        struct kernfs_open_file *kern_f = (struct kernfs_open_file *)CTX_PARM1(ctx);
        u64 kernfs_open_file_file_offset;
        LOAD_CONSTANT("kernfs_open_file_file_offset", kernfs_open_file_file_offset);
        struct file *f;
        bpf_probe_read(&f, sizeof(f), (void *)kern_f + kernfs_open_file_file_offset);
        struct dentry *dentry = get_file_dentry(f);

        // The last dentry in the cgroup path should be `cgroup.procs`, thus the container ID should be its parent.
        container_d = get_dentry_parent(dentry);
#ifdef DEBUG_CGROUP
        container_id = (void *)get_dentry_name_ptr(container_d);
#endif

        resolver->key.ino = get_dentry_ino(container_d);
        resolver->key.mount_id = get_file_mount_id(f);
        resolver->dentry = container_d;
        break;
    }
    case CGROUP_CENTOS_7: {
        void *cgroup = (void *)CTX_PARM1(ctx);
        bpf_probe_read(&container_d, sizeof(container_d), cgroup + 72); // offsetof(struct cgroup, dentry)

#ifdef DEBUG_CGROUP
        container_id = (void *)get_dentry_name_ptr(container_d);
#endif

        u64 inode = get_dentry_ino(container_d);
        resolver->key.ino = inode;
        resolver->dentry = container_d;
        break;
    }
    default:
        // ignore
        return 0;
    }

    // if the process is being moved to the root cgroup then we don't want to track it
    if (resolver->key.ino == ROOT_CGROUP_PROCS_FILE_INO) {
        return 0;
    }

    if (!is_cgroup_mount_id_filter_valid(cgroup_mount_id_filter, &resolver->key)) {
        return 0;
    }

#ifdef DEBUG_CGROUP
    bpf_printk("container id: %s\n", container_id);
#endif

    cache_syscall(ctx, &syscall);

    return 0;
}

static __attribute__((always_inline)) int trace__cgroup_write_ret(ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_CGROUP_WRITE);
    if (!syscall) {
        return 0;
    }

    int retval = CTX_PARMRET(ctx);
    if (retval < 0) {
        // the migration failed, the process remains in its previous cgroup
        pop_syscall(EVENT_CGROUP_WRITE);
        return 0;
    }

    u32 pid = syscall->cgroup_write.pid;

    struct dentry_resolver_input_t cgroup_dentry_resolver = {0};
    struct dentry_resolver_input_t *resolver = &cgroup_dentry_resolver;
    resolver->key = syscall->resolver.key;
    resolver->dentry = syscall->resolver.dentry;

    pop_syscall(EVENT_CGROUP_WRITE);

    struct proc_cache_t new_entry = {};
    struct proc_cache_t *old_entry;
    u8 new_cookie = 0;
    u64 cookie = 0;

    // Retrieve the cookie of the process
    struct pid_cache_t *pid_entry = (struct pid_cache_t *)bpf_map_lookup_elem(&pid_cache, &pid);
    if (pid_entry) {
        cookie = pid_entry->cookie;
        // Select the old cache entry
        old_entry = get_proc_from_cookie(cookie);
        if (old_entry) {
            new_entry.cgroup = old_entry->cgroup;
            copy_proc_entry(&old_entry->entry, &new_entry.entry);
        }
    } else {
        new_cookie = 1;
        cookie = rand64();
    }

    new_entry.cgroup.path_key = resolver->key;

    bpf_map_update_elem(&proc_cache, &cookie, &new_entry, BPF_ANY);
    refresh_syscall_usage_cgroup(pid, resolver->key.ino);

    if (new_cookie) {
        struct pid_cache_t new_pid_entry = {
            .cookie = cookie,
        };
        bpf_map_update_elem(&pid_cache, &pid, &new_pid_entry, BPF_ANY);
    }

    resolver->event_type = EVENT_CGROUP_WRITE;
    resolver->callback = DR_CGROUP_WRITE_CALLBACK_KPROBE_KEY;
    resolver->iteration = 0;
    resolver->ret = 0;
    resolver->flags = 0;
    resolver->cgroup_write_ctx.cgroup_write_pid = pid;
    resolver->cgroup_write_ctx.cgroup_write_retval = retval;
    resolver->original_key = resolver->key;

    cache_dentry_resolver_input(resolver);

    resolve_dentry_no_syscall(ctx, KPROBE_OR_FENTRY_TYPE);

    return 0;
}

static __always_inline int dr_cgroup_write_callback(void *ctx) {
    struct dentry_resolver_input_t *inputs = peek_resolver_inputs(EVENT_ANY);
    if (!inputs)
        return 0;

    struct cgroup_write_event_t *event = SPAN_FILL_EVENT(struct cgroup_write_event_t, EVENT_CGROUP_WRITE);
    if (!event) {
        return 0;
    }
    event->path_key = inputs->original_key;
    event->pid = inputs->cgroup_write_ctx.cgroup_write_pid;
    event->retval = inputs->cgroup_write_ctx.cgroup_write_retval;

    struct proc_cache_t *entry = fill_process_context(&event->process);
    fill_cgroup_context(entry, &event->cgroup);

    bpf_tail_call_compat(ctx, &span_fill_progs, 0);

    return 0;
}

TAIL_CALL_FNC(dr_cgroup_write_callback, ctx_t *ctx) {
    return dr_cgroup_write_callback(ctx);
}

HOOK_ENTRY("cgroup_procs_write")
int hook_cgroup_procs_write(ctx_t *ctx) {
    return trace__cgroup_write(ctx);
}

HOOK_EXIT("cgroup_procs_write")
int rethook_cgroup_procs_write(ctx_t *ctx) {
    return trace__cgroup_write_ret(ctx);
}

HOOK_ENTRY("cgroup1_procs_write")
int hook_cgroup1_procs_write(ctx_t *ctx) {
    return trace__cgroup_write(ctx);
}

HOOK_EXIT("cgroup1_procs_write")
int rethook_cgroup1_procs_write(ctx_t *ctx) {
    return trace__cgroup_write_ret(ctx);
}

HOOK_ENTRY("cgroup_tasks_write")
int hook_cgroup_tasks_write(ctx_t *ctx) {
    return trace__cgroup_write(ctx);
}

HOOK_EXIT("cgroup_tasks_write")
int rethook_cgroup_tasks_write(ctx_t *ctx) {
    return trace__cgroup_write_ret(ctx);
}

HOOK_ENTRY("cgroup1_tasks_write")
int hook_cgroup1_tasks_write(ctx_t *ctx) {
    return trace__cgroup_write(ctx);
}

HOOK_EXIT("cgroup1_tasks_write")
int rethook_cgroup1_tasks_write(ctx_t *ctx) {
    return trace__cgroup_write_ret(ctx);
}

static __attribute__((always_inline)) void cache_file(struct dentry *dentry, u32 mount_id);

static __attribute__((always_inline)) int trace__cgroup_open(ctx_t *ctx) {
    u32 cgroup_write_type = get_cgroup_write_type();
    struct file *file;

    switch (cgroup_write_type) {
    case CGROUP_CENTOS_7: {
        file = (struct file *)CTX_PARM2(ctx);
        break;
    }
    default:
        // ignore
        return 0;
    }

    struct dentry *dentry = get_file_dentry(file);
    u32 mount_id = get_file_mount_id(file);

    cache_file(dentry, mount_id);

    struct dentry *d_parent = get_dentry_parent(dentry);
    cache_file(d_parent, mount_id);

    return 0;
}

HOOK_ENTRY("cgroup_procs_open")
int hook_cgroup_procs_open(ctx_t *ctx) {
    return trace__cgroup_open(ctx);
}

HOOK_ENTRY("cgroup_tasks_open")
int hook_cgroup_tasks_open(ctx_t *ctx) {
    return trace__cgroup_open(ctx);
}

#endif
