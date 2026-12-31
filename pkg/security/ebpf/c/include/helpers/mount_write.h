#ifndef _HELPERS_MOUNT_WRITE_H_
#define _HELPERS_MOUNT_WRITE_H_

#include "constants/custom.h"
#include "constants/enums.h"
#include "constants/offsets/filesystem.h"
#include "events_definition.h"
#include "helpers/cgroup.h"
#include "helpers/process.h"
#include "maps.h"
#include "perf_ring.h"

static __always_inline int is_mount_write_sampling_enabled(void) {
    u64 enabled = 0;
    LOAD_CONSTANT("event_sampling_mount_written_enabled", enabled);
    return enabled && is_security_profile_v2_enabled();
}

static __always_inline u32 get_mount_release_revision(u32 mount_id) {
    u32 key = mount_id % REVISION_ARRAY_SIZE;
    u32 *rev = bpf_map_lookup_elem(&mount_release_revisions, &key);
    return rev ? *rev : 0;
}

static __always_inline void bump_mount_release_revision(u32 mount_id) {
    if (!is_mount_write_sampling_enabled()) {
        return;
    }

    u32 key = mount_id % REVISION_ARRAY_SIZE;
    u32 *rev = bpf_map_lookup_elem(&mount_release_revisions, &key);
    if (rev) {
        __sync_fetch_and_add(rev, 1);
    }
}

static __always_inline void clear_pending_mount_write_if_present(u64 pid_tgid) {
    if (bpf_map_lookup_elem(&pending_mount_writes, &pid_tgid) != NULL) {
        bpf_map_delete_elem(&pending_mount_writes, &pid_tgid);
    }
}

static __always_inline void clear_pending_open_mount_write_if_present(u64 pid_tgid) {
    if (bpf_map_lookup_elem(&pending_open_mount_writes, &pid_tgid) != NULL) {
        bpf_map_delete_elem(&pending_open_mount_writes, &pid_tgid);
    }
}

static __always_inline void drop_pending_mount_write(struct vfsmount *mnt) {
    if (!is_mount_write_sampling_enabled() || mnt == NULL || is_internal_mount(mnt)) {
        return;
    }

    clear_pending_mount_write_if_present(bpf_get_current_pid_tgid());
}

static __always_inline int is_mount_write_task_eligible(u64 pid_tgid, u64 *out_cgroup_id) {
    u32 tgid = pid_tgid >> 32;
    if (IS_KERNEL_THREAD(tgid)) {
        return 0;
    }

    u64 cgroup_id = get_current_cgroup_id();
    if (cgroup_id == 0) {
        cgroup_id = get_cgroup_id(tgid);
    }
    if (cgroup_id != 0) {
        u8 *excluded = bpf_map_lookup_elem(&excluded_cgroups, &cgroup_id);
        if (excluded != NULL && (*excluded & (EXCLUDED_CGROUP_HOST | EXCLUDED_CGROUP_PROFILE)) != 0) {
            return 0;
        }
    }

    *out_cgroup_id = cgroup_id;
    return 1;
}

static __always_inline int build_mount_write_sample_key(struct vfsmount *mnt, u64 pid_tgid, struct mount_write_sample_key_t *out_key) {
    u64 cgroup_id = 0;
    if (!is_mount_write_task_eligible(pid_tgid, &cgroup_id)) {
        return 0;
    }

    void *mount_ptr = get_vfsmount_mount(mnt);
    int raw_mount_id = get_mount_mount_id(mount_ptr);
    if (raw_mount_id <= 0) {
        return 0;
    }

    u32 mount_id = (u32)raw_mount_id;
    u64 mount_id_unique = get_mount_mount_id_unique(mount_ptr);
    u32 mount_release_gen = mount_id_unique == 0 ? get_mount_release_revision(mount_id) : 0;

    struct mount_write_sample_key_t sample_key = {
        .cgroup_id = cgroup_id,
        .mount_id_unique = mount_id_unique,
        .mount_id = mount_id,
        .mount_release_gen = mount_release_gen,
    };

    u64 *last_sent_ns = bpf_map_lookup_elem(&mount_written_samples, &sample_key);
    if (last_sent_ns != NULL) {
        u64 sample_refresh_period_ns = 0;
        LOAD_CONSTANT("sample_refresh_period_ns", sample_refresh_period_ns);
        if (sample_refresh_period_ns == 0 || (bpf_ktime_get_ns() - *last_sent_ns) < sample_refresh_period_ns) {
            return 0;
        }
    }

    *out_key = sample_key;
    return 1;
}

static __always_inline void record_pending_mount_write(struct vfsmount *mnt) {
    if (!is_mount_write_sampling_enabled() || mnt == NULL || is_internal_mount(mnt)) {
        return;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct mount_write_sample_key_t sample_key = {};
    if (!build_mount_write_sample_key(mnt, pid_tgid, &sample_key)) {
        clear_pending_mount_write_if_present(pid_tgid);
        return;
    }

    bpf_map_update_elem(&pending_mount_writes, &pid_tgid, &sample_key, BPF_ANY);
}

static __always_inline void record_pending_mount_write_from_file(struct file *file) {
    if (!is_mount_write_sampling_enabled() || file == NULL) {
        return;
    }

    record_pending_mount_write(get_path_vfsmount(get_file_f_path_addr(file)));
}

static __always_inline void record_open_mount_write(struct vfsmount *mnt, u64 pid_tgid) {
    if (mnt == NULL || is_internal_mount(mnt)) {
        clear_pending_open_mount_write_if_present(pid_tgid);
        return;
    }

    struct mount_write_sample_key_t sample_key = {};
    if (!build_mount_write_sample_key(mnt, pid_tgid, &sample_key)) {
        clear_pending_open_mount_write_if_present(pid_tgid);
        return;
    }

    struct pending_open_mount_write_t pending = {
        .sample_key = sample_key,
        .in_do_dentry_open = 1,
        .armed = 1,
    };
    bpf_map_update_elem(&pending_open_mount_writes, &pid_tgid, &pending, BPF_ANY);
}

// Write-mode opens (O_WRONLY/O_RDWR) acquire mount write access in do_dentry_open
// (mnt_get_write_access / __mnt_want_write) and fail with EROFS on read-only mounts,
// so any successful write-mode open of a regular file marks the mount as written even
// if the descriptor is later written via mmap or not written before close.
static __always_inline void on_do_dentry_open_entry(struct file *file, int has_open_syscall, int open_flags) {
    if (!is_mount_write_sampling_enabled() || file == NULL) {
        return;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    if (has_open_syscall) {
        int is_write_open = !(open_flags & O_PATH) && ((open_flags & O_ACCMODE) != O_RDONLY);
        if (!is_write_open) {
            if (!(open_flags & O_CREAT)) {
                clear_pending_open_mount_write_if_present(pid_tgid);
            }
            return;
        }

        u16 mode = get_dentry_mode(get_file_dentry(file));
        if ((mode & S_IFMT) != S_IFREG) {
            if (!(open_flags & O_CREAT)) {
                clear_pending_open_mount_write_if_present(pid_tgid);
            }
            return;
        }

        record_open_mount_write(get_path_vfsmount(get_file_f_path_addr(file)), pid_tgid);
        return;
    }

    struct vfsmount *mnt = get_path_vfsmount(get_file_f_path_addr(file));
    if (mnt == NULL || is_internal_mount(mnt)) {
        return;
    }

    struct pending_open_mount_write_t *existing = bpf_map_lookup_elem(&pending_open_mount_writes, &pid_tgid);
    if (existing != NULL) {
        existing->in_do_dentry_open = 1;
        return;
    }

    u64 cgroup_id = 0;
    if (!is_mount_write_task_eligible(pid_tgid, &cgroup_id)) {
        return;
    }

    struct pending_open_mount_write_t guard = {
        .in_do_dentry_open = 1,
        .armed = 0,
    };
    bpf_map_update_elem(&pending_open_mount_writes, &pid_tgid, &guard, BPF_ANY);
}

static __always_inline void on_open_mnt_write_access_entry(struct vfsmount *mnt) {
    if (!is_mount_write_sampling_enabled() || mnt == NULL) {
        return;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct pending_open_mount_write_t *existing = bpf_map_lookup_elem(&pending_open_mount_writes, &pid_tgid);
    if (existing == NULL || !existing->in_do_dentry_open) {
        return;
    }

    record_open_mount_write(mnt, pid_tgid);
}

static __always_inline void on_open_mnt_write_access_exit(int ret) {
    if (!is_mount_write_sampling_enabled() || ret == 0) {
        return;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct pending_open_mount_write_t *existing = bpf_map_lookup_elem(&pending_open_mount_writes, &pid_tgid);
    if (existing != NULL && existing->in_do_dentry_open) {
        bpf_map_delete_elem(&pending_open_mount_writes, &pid_tgid);
    }
}

static __always_inline void arm_open_create_mount_write(void) {
    if (!is_mount_write_sampling_enabled()) {
        return;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct mount_write_sample_key_t *pending = bpf_map_lookup_elem(&pending_mount_writes, &pid_tgid);
    if (pending == NULL) {
        return;
    }

    struct pending_open_mount_write_t open_pending = {
        .sample_key = *pending,
        .in_do_dentry_open = 0,
        .armed = 1,
    };
    bpf_map_update_elem(&pending_open_mount_writes, &pid_tgid, &open_pending, BPF_ANY);
}

static __always_inline void emit_mount_written_sample(ctx_t *ctx, struct mount_write_sample_key_t *sample_key) {
    u64 now = bpf_ktime_get_ns();
    u64 *last_sent_ns = bpf_map_lookup_elem(&mount_written_samples, sample_key);
    if (last_sent_ns != NULL) {
        u64 sample_refresh_period_ns = 0;
        LOAD_CONSTANT("sample_refresh_period_ns", sample_refresh_period_ns);
        if (sample_refresh_period_ns == 0 || (now - *last_sent_ns) < sample_refresh_period_ns) {
            return;
        }
    }

    struct mount_written_event_t event = {};
    event.event.flags = EVENT_FLAGS_ACTIVITY_DUMP_SAMPLE | EVENT_FLAGS_SAVED_BY_AD;
    event.mount_id = sample_key->mount_id;

    struct proc_cache_t *entry = fill_process_context(&event.process);
    fill_cgroup_context(entry, &event.cgroup);
    if (event.cgroup.path_key.ino == 0) {
        event.cgroup.path_key.ino = sample_key->cgroup_id;
    }

    if (send_event(ctx, EVENT_MOUNT_WRITTEN, event) == 0) {
        bpf_map_update_elem(&mount_written_samples, sample_key, &now, BPF_ANY);
    }
}

static __always_inline void commit_pending_mount_write(ctx_t *ctx) {
    if (!is_mount_write_sampling_enabled()) {
        return;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct mount_write_sample_key_t *pending = bpf_map_lookup_elem(&pending_mount_writes, &pid_tgid);
    if (pending == NULL) {
        return;
    }

    struct mount_write_sample_key_t captured = *pending;
    bpf_map_delete_elem(&pending_mount_writes, &pid_tgid);
    emit_mount_written_sample(ctx, &captured);
}

static __always_inline void commit_or_clear_pending_open_mount_write(ctx_t *ctx, int ret) {
    if (!is_mount_write_sampling_enabled()) {
        return;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct pending_open_mount_write_t *pending = bpf_map_lookup_elem(&pending_open_mount_writes, &pid_tgid);
    if (pending == NULL) {
        return;
    }

    struct pending_open_mount_write_t captured = *pending;
    bpf_map_delete_elem(&pending_open_mount_writes, &pid_tgid);

    if (ret == 0 && captured.armed) {
        emit_mount_written_sample(ctx, &captured.sample_key);
    }
}

#endif
