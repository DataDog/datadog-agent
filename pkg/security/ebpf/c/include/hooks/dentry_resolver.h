#ifndef _HOOKS_DENTRY_RESOLVER_H_
#define _HOOKS_DENTRY_RESOLVER_H_

#include "constants/offsets/filesystem.h"
#include "helpers/dentry_resolver.h"
#include "helpers/discarders.h"
#include "helpers/syscalls.h"

// set by approve_syscall, kept when the resolver flags are rebuilt
#define RESOLVER_CARRY_OVER_FLAGS (RESOLVER_FLAG_SAVED_BY_ACTIVITY_DUMP | SAMPLE_REFRESH_NEEDED | RESOLVER_FLAG_SAMPLED)

// INTERNAL events are forwarded unconditionally (e.g. cgroup tracking) and ACCEPTED events are already approved,
// so neither should be filtered by discarders.
static __always_inline int get_resolver_flags(struct syscall_cache_t *syscall, u8 apply_discarders) {
    u32 carry_over = syscall->resolver.flags & RESOLVER_CARRY_OVER_FLAGS;
    if (!apply_discarders) {
        return carry_over;
    }

    u32 flags = syscall->state != INTERNAL && syscall->state != ACCEPTED ? RESOLVER_FLAG_APPLY_DISCARDERS : 0;
    return flags | carry_over;
}

static __always_inline void apply_dentry_resolution_outcome(struct syscall_cache_t *syscall, u64 event_type) {
    if (syscall->resolver.ret == DENTRY_DISCARDED) {
        if (syscall->state != ACCEPTED) {
            syscall->state = DISCARDED;
            monitor_discarded(event_type);
        }
    }
}

static __always_inline int resolve_dentry_tail_call(void *ctx, struct dentry_resolver_input_t *input) {
    struct path_leaf_t map_value = {};
    struct path_key_t key = input->key;
    struct path_key_t next_key = input->key;
    struct dentry *dentry = input->dentry;
    struct dentry *d_parent = NULL;
    unsigned long ino_parent = 0;

    u32 zero = 0;
    struct is_discarded_by_inode_t *params = bpf_map_lookup_elem(&is_discarded_by_inode_gen, &zero);
    if (!params) {
        return DENTRY_ERROR;
    }
    *params = (struct is_discarded_by_inode_t){
        .event_type = input->event_type,
        .now = bpf_ktime_get_ns(),
    };

    if (key.ino == 0) {
        return DENTRY_INVALID;
    }

    u64 dentry_name_offset = get_dentry_name_offset();
    u64 dentry_d_inode_offset;
    LOAD_CONSTANT("dentry_d_inode_offset", dentry_d_inode_offset);
    u64 inode_ino_offset;
    LOAD_CONSTANT("inode_ino_offset", inode_ino_offset);

#ifndef USE_FENTRY
#pragma unroll
#endif
    for (int i = 0; i < DR_MAX_ITERATION_DEPTH; i++) {
        read_dentry_parent(dentry, &d_parent);

        key = next_key;
        ino_parent = get_dentry_ino_at(d_parent, dentry_d_inode_offset, inode_ino_offset);
        if (dentry != d_parent) {
            next_key.ino = ino_parent;
            if (i == 0) {
                next_key.path_id &= ~PATH_ID_LOW_MASK;
            }
        } else {
            next_key.ino = 0;
            next_key.mount_id = 0;
        }

        if ((input->flags & RESOLVER_FLAG_APPLY_DISCARDERS) && input->iteration == 1 && i <= 3) {
            params->discarder.path_key.ino = key.ino;
            params->discarder.path_key.mount_id = key.mount_id;
            params->discarder.is_leaf = i == 0;

            if (is_discarded_by_inode(params)) {
                if (input->flags & (RESOLVER_FLAG_ACTIVITY_DUMP_RUNNING | RESOLVER_FLAG_SAMPLED)) {
                    input->flags |= RESOLVER_FLAG_SAVED_BY_ACTIVITY_DUMP;
                } else {
                    return DENTRY_DISCARDED;
                }
            }
        }

        const char *name = get_dentry_name_ptr_at(dentry, dentry_name_offset);

        long len = bpf_probe_read_str(&map_value.name, sizeof(map_value.name), (void *)name);
        if (len < 0) {
            len = 0;
        }
        map_value.len = len;

        if (map_value.name[0] == '/' || map_value.name[0] == 0) {
            next_key.ino = 0;
            next_key.mount_id = 0;
        }

        map_value.key = key;
        map_value.key_tag = path_key_tag(key);
        map_value.parent = next_key;

        int update = 1;
        if (key.ino == ino_parent && dentry != d_parent) {
            // It's not expected to have 2 different dentries with the same inode in the same mount
            // In case of btrfs, it might be the root of the subvolume
            struct dentry *d_parent_parent = NULL;
            read_dentry_parent(d_parent, &d_parent_parent);
            if (d_parent == d_parent_parent) {
                update = 0;
            }
        }
        if (update) {
            bpf_map_update_elem(&pathnames, &key, &map_value, BPF_ANY);
        }

        dentry = d_parent;
        if (next_key.ino == 0) {
            // mark the path resolution as complete which will stop the tail calls
            input->key.ino = 0;
            return i + 1;
        }
    }

    if (input->iteration == DR_MAX_TAIL_CALL) {
        map_value.key = next_key;
        map_value.key_tag = path_key_tag(next_key);
        map_value.name[0] = 0;
        map_value.len = 1;
        map_value.parent.mount_id = 0;
        map_value.parent.ino = 0;
        bpf_map_update_elem(&pathnames, &next_key, &map_value, BPF_ANY);
    }

    // prepare for the next iteration
    input->dentry = d_parent;
    input->key = next_key;
    return DR_MAX_ITERATION_DEPTH;
}

static void __attribute__((always_inline)) dentry_resolver_kern_recursive(void *ctx, enum TAIL_CALL_PROG_TYPE prog_type, struct dentry_resolver_input_t* resolver) {
    resolver->iteration++;
    resolver->ret = resolve_dentry_tail_call(ctx, resolver);

    if (resolver->ret > 0) {
        if (resolver->iteration < DR_MAX_TAIL_CALL && resolver->key.ino != 0) {
            tail_call_dr_progs(ctx, prog_type, DR_DENTRY_RESOLVER_KERN_KEY);
        }

        resolver->ret += DR_MAX_ITERATION_DEPTH * (resolver->iteration - 1);
    }

    if (resolver->callback >= 0) {
        switch (prog_type) {
        case KPROBE_OR_FENTRY_TYPE:
            bpf_tail_call_compat(ctx, &dentry_resolver_kprobe_or_fentry_callbacks, resolver->callback);
            break;
        case TRACEPOINT_TYPE:
            bpf_tail_call_compat(ctx, &dentry_resolver_tracepoint_callbacks, resolver->callback);
            break;
        }
    }
}

static void __attribute__((always_inline)) dentry_resolver_kern(void *ctx, enum TAIL_CALL_PROG_TYPE prog_type) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_ANY);
    if (!syscall)
        return;

   dentry_resolver_kern_recursive(ctx, prog_type, &syscall->resolver);
}

static __always_inline struct dentry_resolver_input_t *peek_resolver_inputs(u64 event_type) {
    struct dentry_resolver_input_t *inputs = get_dentry_resolver_input();
    if (!inputs) {
        return NULL;
    }
    if (!event_type || inputs->event_type == event_type) {
        return inputs;
    }
    return NULL;
}

static __always_inline void dentry_resolver_kern_no_syscall(void *ctx, enum TAIL_CALL_PROG_TYPE prog_type) {
    struct dentry_resolver_input_t *inputs = peek_resolver_inputs(EVENT_ANY);
    if (!inputs)
        return;

    dentry_resolver_kern_recursive(ctx, prog_type, inputs);
}

TAIL_CALL_TRACEPOINT_FNC(dentry_resolver_kern, void *ctx) {
    dentry_resolver_kern(ctx, TRACEPOINT_TYPE);
    return 0;
}

TAIL_CALL_FNC(dentry_resolver_kern, ctx_t *ctx) {
    dentry_resolver_kern(ctx, KPROBE_OR_FENTRY_TYPE);
    return 0;
}

TAIL_CALL_TRACEPOINT_FNC(dentry_resolver_kern_no_syscall, void *ctx) {
    dentry_resolver_kern_no_syscall(ctx, TRACEPOINT_TYPE);
    return 0;
}

TAIL_CALL_FNC(dentry_resolver_kern_no_syscall, ctx_t *ctx) {
    dentry_resolver_kern_no_syscall(ctx, KPROBE_OR_FENTRY_TYPE);
    return 0;
}

static __always_inline int path_leaf_matches_key(const struct path_leaf_t *leaf, const struct path_key_t *key, u32 expected_tag) {
    u64 diff = (*(volatile u64 *)&leaf->key.ino ^ key->ino) |
               (u64)(*(volatile u32 *)&leaf->key.mount_id ^ key->mount_id) |
               (u64)(*(volatile u32 *)&leaf->key.path_id ^ key->path_id) |
               (u64)(*(volatile u32 *)&leaf->key_tag ^ expected_tag);
    return diff == 0;
}

static __always_inline int dentry_resolver_erpc_write_user(void *ctx, enum TAIL_CALL_PROG_TYPE prog_type) {
    u32 key = 0;
    u32 resolution_err = 0;
    struct path_leaf_t *map_value = 0;
    struct path_key_t iteration_key = {};

    struct dr_erpc_state_t *state = bpf_map_lookup_elem(&dr_erpc_state, &key);
    if (state == NULL) {
        return 0;
    }

    state->iteration++;

#ifndef USE_FENTRY
#pragma unroll
#endif
    for (int i = 0; i < DR_MAX_ITERATION_DEPTH; i++) {
        iteration_key = state->key;
        map_value = bpf_map_lookup_elem(&pathnames, &iteration_key);
        if (map_value == NULL) {
            resolution_err = DR_ERPC_CACHE_MISS;
            goto exit;
        }

        // BPF_MAP_TYPE_LRU_HASH reuses evicted slots in-place without waiting for an RCU grace period.
        // Snapshot len/parent and copy name first, then verify the embedded head key + tail tag
        // before stamping state->challenge so userspace rejects any concurrently recycled slot.
        // Note: asm volatile("" ::: "memory") below is a compiler barrier only (portable smp_rmb() is
        // unavailable on older eBPF kernels), so mid-copy tear detection relies on x86 TSO and is
        // best-effort on weakly ordered architectures such as arm64.
        u16 len = *(volatile u16 *)&map_value->len;
        struct path_key_t parent = {};
        parent.ino = *(volatile u64 *)&map_value->parent.ino;
        parent.mount_id = *(volatile u32 *)&map_value->parent.mount_id;
        parent.path_id = *(volatile u32 *)&map_value->parent.path_id;
        if (len > DR_MAX_SEGMENT_LENGTH + 1) {
            resolution_err = DR_ERPC_KEY_MISMATCH;
            goto exit;
        }

        // make sure the fixed (DR_MAX_SEGMENT_LENGTH + 1)-byte name copy stays within buffer_size
        u32 name_cursor = state->cursor + sizeof(state->key);
        if (name_cursor >= state->buffer_size || name_cursor + DR_MAX_SEGMENT_LENGTH + 1 > state->buffer_size) {
            resolution_err = DR_ERPC_BUFFER_SIZE;
            goto exit;
        }

        state->ret = bpf_probe_write_user((void *)state->userspace_buffer + name_cursor, map_value->name, DR_MAX_SEGMENT_LENGTH + 1);
        if (state->ret < 0) {
            resolution_err = state->ret == -14 ? DR_ERPC_WRITE_PAGE_FAULT : DR_ERPC_UNKNOWN_ERROR;
            goto exit;
        }

        asm volatile("" ::: "memory");
        if (!path_leaf_matches_key(map_value, &iteration_key, path_key_tag(iteration_key))) {
            resolution_err = DR_ERPC_KEY_MISMATCH;
            goto exit;
        }

        iteration_key.path_id = state->challenge;
        state->ret = bpf_probe_write_user((void *)state->userspace_buffer + state->cursor, &iteration_key, sizeof(iteration_key));
        if (state->ret < 0) {
            resolution_err = state->ret == -14 ? DR_ERPC_WRITE_PAGE_FAULT : DR_ERPC_UNKNOWN_ERROR;
            goto exit;
        }

        state->cursor = name_cursor + len;

        state->key = parent;
        if (state->key.ino == 0) {
            goto exit;
        }
    }
    if (state->iteration < DR_MAX_TAIL_CALL) {
        tail_call_dr_progs(ctx, prog_type, DR_ERPC_KEY);
        resolution_err = DR_ERPC_TAIL_CALL_ERROR;
    }

exit:
    monitor_resolution_err(resolution_err);
    return 0;
}

TAIL_CALL_FNC(dentry_resolver_erpc_write_user, ctx_t *ctx) {
    return dentry_resolver_erpc_write_user(ctx, KPROBE_OR_FENTRY_TYPE);
}

static __always_inline int dentry_resolver_erpc_mmap(void *ctx, enum TAIL_CALL_PROG_TYPE prog_type) {
    u32 key = 0;
    u32 resolution_err = 0;
    struct path_leaf_t *map_value = 0;
    struct path_key_t iteration_key = {};
    char *mmapped_userspace_buffer = NULL;

    struct dr_erpc_state_t *state = bpf_map_lookup_elem(&dr_erpc_state, &key);
    if (state == NULL) {
        return 0;
    }

    mmapped_userspace_buffer = bpf_map_lookup_elem(&dr_erpc_buffer, &key);
    if (mmapped_userspace_buffer == NULL) {
        return 0;
    }

    state->iteration++;

#ifndef USE_FENTRY
#pragma unroll
#endif
    for (int i = 0; i < DR_MAX_ITERATION_DEPTH; i++) {
        iteration_key = state->key;
        map_value = bpf_map_lookup_elem(&pathnames, &iteration_key);
        if (map_value == NULL) {
            resolution_err = DR_ERPC_CACHE_MISS;
            goto exit;
        }

        // BPF_MAP_TYPE_LRU_HASH reuses evicted slots in-place without waiting for an RCU grace period.
        // Snapshot len/parent and copy name first, then verify the embedded head key + tail tag
        // before stamping state->challenge so userspace rejects any concurrently recycled slot.
        // Note: asm volatile("" ::: "memory") below is a compiler barrier only (portable smp_rmb() is
        // unavailable on older eBPF kernels), so mid-copy tear detection relies on x86 TSO and is
        // best-effort on weakly ordered architectures such as arm64.
        u16 len = *(volatile u16 *)&map_value->len;
        struct path_key_t parent = {};
        parent.ino = *(volatile u64 *)&map_value->parent.ino;
        parent.mount_id = *(volatile u32 *)&map_value->parent.mount_id;
        parent.path_id = *(volatile u32 *)&map_value->parent.path_id;
        if (len > DR_MAX_SEGMENT_LENGTH + 1) {
            resolution_err = DR_ERPC_KEY_MISMATCH;
            goto exit;
        }

        // make sure the fixed (DR_MAX_SEGMENT_LENGTH + 1)-byte name copy stays within buffer_size
        u32 name_cursor = state->cursor + sizeof(state->key);
        if (name_cursor >= state->buffer_size || name_cursor + DR_MAX_SEGMENT_LENGTH + 1 > state->buffer_size) {
            resolution_err = DR_ERPC_BUFFER_SIZE;
            goto exit;
        }

        state->ret = bpf_probe_read((void *)mmapped_userspace_buffer + (name_cursor & 0x7FFF), DR_MAX_SEGMENT_LENGTH + 1, map_value->name);
        if (state->ret < 0) {
            resolution_err = state->ret == -14 ? DR_ERPC_WRITE_PAGE_FAULT : DR_ERPC_UNKNOWN_ERROR;
            goto exit;
        }

        asm volatile("" ::: "memory");
        if (!path_leaf_matches_key(map_value, &iteration_key, path_key_tag(iteration_key))) {
            resolution_err = DR_ERPC_KEY_MISMATCH;
            goto exit;
        }

        iteration_key.path_id = state->challenge;
        state->ret = bpf_probe_read((void *)mmapped_userspace_buffer + (state->cursor & 0x7FFF), sizeof(iteration_key), &iteration_key);
        if (state->ret < 0) {
            resolution_err = state->ret == -14 ? DR_ERPC_WRITE_PAGE_FAULT : DR_ERPC_UNKNOWN_ERROR;
            goto exit;
        }

        state->cursor = name_cursor + len;

        state->key = parent;
        if (state->key.ino == 0) {
            goto exit;
        }
    }
    if (state->iteration < DR_MAX_TAIL_CALL) {
        tail_call_dr_progs(ctx, prog_type, DR_ERPC_KEY);
        resolution_err = DR_ERPC_TAIL_CALL_ERROR;
    }

exit:
    monitor_resolution_err(resolution_err);
    return 0;
}

TAIL_CALL_FNC(dentry_resolver_erpc_mmap, ctx_t *ctx) {
    return dentry_resolver_erpc_mmap(ctx, KPROBE_OR_FENTRY_TYPE);
}

TAIL_CALL_FNC(dentry_resolver_ad_filter, ctx_t *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_ANY);
    if (!syscall) {
        return 0;
    }

    // the open hooks may have checked it already: checking it again would take a second token of the rate limiter
    if (!(syscall->resolver.flags & RESOLVER_FLAG_ACTIVITY_DUMP_RUNNING) &&
        is_activity_dump_running(ctx, bpf_get_current_pid_tgid() >> 32, bpf_ktime_get_ns(), syscall->type)) {
        syscall->resolver.flags |= RESOLVER_FLAG_ACTIVITY_DUMP_RUNNING;
    }

    tail_call_dr_progs(ctx, KPROBE_OR_FENTRY_TYPE, DR_DENTRY_RESOLVER_KERN_KEY);
    return 0;
}

TAIL_CALL_TRACEPOINT_FNC(dentry_resolver_ad_filter, void *ctx) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_ANY);
    if (!syscall) {
        return 0;
    }

    // the open hooks may have checked it already: checking it again would take a second token of the rate limiter
    if (!(syscall->resolver.flags & RESOLVER_FLAG_ACTIVITY_DUMP_RUNNING) &&
        is_activity_dump_running(ctx, bpf_get_current_pid_tgid() >> 32, bpf_ktime_get_ns(), syscall->type)) {
        syscall->resolver.flags |= RESOLVER_FLAG_ACTIVITY_DUMP_RUNNING;
    }

    tail_call_dr_progs(ctx, TRACEPOINT_TYPE, DR_DENTRY_RESOLVER_KERN_KEY);
    return 0;
}

#endif
