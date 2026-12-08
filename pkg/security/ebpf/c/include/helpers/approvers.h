#ifndef _APPROVERS_H
#define _APPROVERS_H

#include "constants/offsets/filesystem.h"
#include "constants/enums.h"
#include "maps.h"
#include "rate_limiter.h"

// size of the prefix and suffix basename keys, which share one key on the stack;
// has to be in sync with the userspace definition
#define PATTERN_AFFIX_SIZE 3

static struct approver_stats_t * __attribute__((always_inline)) get_active_approver_stats(u64 event_type) {
    struct bpf_map_def *approver_stats = select_buffer(&fb_approver_stats, &bb_approver_stats, APPROVER_MONITOR_KEY);
    if (approver_stats == NULL) {
        return NULL;
    }

    u32 key = event_type;
    return bpf_map_lookup_elem(approver_stats, &key);
}

static void __attribute__((always_inline)) monitor_event_approved(u64 event_type, u32 approver_type) {
    struct approver_stats_t *stats = get_active_approver_stats(event_type);
    if (stats == NULL) {
        return;
    }

    if (approver_type == POLICY_APPROVER_TYPE) {
        __sync_fetch_and_add(&stats->event_approved_by_policy, 1);
    } else if (approver_type == BASENAME_APPROVER_TYPE) {
        __sync_fetch_and_add(&stats->event_approved_by_basename, 1);
    } else if (approver_type == FLAG_APPROVER_TYPE) {
        __sync_fetch_and_add(&stats->event_approved_by_flag, 1);
    } else if (approver_type == AUID_APPROVER_TYPE) {
        __sync_fetch_and_add(&stats->event_approved_by_auid, 1);
    } else if (approver_type == IN_UPPER_LAYER_APPROVER_TYPE) {
        __sync_fetch_and_add(&stats->event_approved_by_in_upper_layer, 1);
    } else if (approver_type == BASENAME_FLAGS_APPROVER_TYPE) {
        __sync_fetch_and_add(&stats->event_approved_by_basename_flags, 1);
    } else if (approver_type == ANCESTOR_APPROVER_TYPE) {
        __sync_fetch_and_add(&stats->event_approved_by_ancestor, 1);
    } else if (approver_type == ANCESTOR_FLAGS_APPROVER_TYPE) {
        __sync_fetch_and_add(&stats->event_approved_by_ancestor_flags, 1);
    } else if (approver_type == ANCESTOR_FALLBACK_APPROVER_TYPE) {
        __sync_fetch_and_add(&stats->event_approved_by_ancestor_fallback, 1);
    }
}

static void __attribute__((always_inline)) monitor_event_rejected(u64 event_type) {
    struct approver_stats_t *stats = get_active_approver_stats(event_type);
    if (stats == NULL) {
        return;
    }
    __sync_fetch_and_add(&stats->event_rejected, 1);
}

static struct event_sample_stats_t * __attribute__((always_inline)) get_active_event_sample_stats(u64 event_type) {
    struct bpf_map_def *sample_stats = select_buffer(&fb_event_sample_stats, &bb_event_sample_stats, EVENT_SAMPLE_MONITOR_KEY);
    if (sample_stats == NULL) {
        return NULL;
    }

    u32 key = event_type;
    return bpf_map_lookup_elem(sample_stats, &key);
}

static void __attribute__((always_inline)) monitor_event_sample_total(u64 event_type) {
    struct event_sample_stats_t *stats = get_active_event_sample_stats(event_type);
    if (stats == NULL) {
        return;
    }
    __sync_fetch_and_add(&stats->events_total, 1);
}

static void __attribute__((always_inline)) monitor_event_sample_sampled(u64 event_type) {
    struct event_sample_stats_t *stats = get_active_event_sample_stats(event_type);
    if (stats == NULL) {
        return;
    }
    __sync_fetch_and_add(&stats->events_sampled, 1);
}

static __always_inline u8 sampling_admission_check(u64 event_type, u32 limiter_key, u16 rate, u8 threshold) {
    u64 dynamic_sampling_enabled = 0;
    LOAD_CONSTANT("dynamic_sampling_enabled", dynamic_sampling_enabled);
    if (!dynamic_sampling_enabled) {
        return (rate == 0) || global_limiter_allow(limiter_key, rate, 1);
    }

#if USE_RING_BUFFER == 1
    u64 use_ring_buffer = 0;
    LOAD_CONSTANT("use_ring_buffer", use_ring_buffer);
    if (use_ring_buffer) {
        u64 ring_buffer_size = 0;
        LOAD_CONSTANT("ring_buffer_size", ring_buffer_size);

        if (ring_buffer_size > 0) {
            u64 usage = bpf_ringbuf_query(&events, 0);
            u8 pressure_pct = (u8)(usage * 100 / ring_buffer_size);
            u8 allowed = 0;

            if (pressure_pct < threshold) {
                allowed = 1;
            } else if (pressure_pct < SAMPLING_PRESSURE_CRITICAL) {
                allowed = (rate == 0) || global_limiter_allow(limiter_key, rate, 1);
            }

            // Look up the per-CPU stats entry after all helper calls so Clang never spills
            // a nullable map_value_or_null pointer across helper calls on 4.14 kernels.
            struct event_sample_stats_t *event_stats = get_active_event_sample_stats(event_type);
            if (event_stats != NULL) {
                if ((u64)pressure_pct > event_stats->max_pressure) {
                    event_stats->max_pressure = (u64)pressure_pct;
                }
                if (pressure_pct >= SAMPLING_PRESSURE_CRITICAL) {
                    __sync_fetch_and_add(&event_stats->dropped_above_critical, 1);
                } else if (pressure_pct < threshold) {
                    __sync_fetch_and_add(&event_stats->sent_below_threshold, 1);
                } else if (allowed) {
                    __sync_fetch_and_add(&event_stats->allowed_between, 1);
                } else {
                    __sync_fetch_and_add(&event_stats->dropped_between, 1);
                }
            }
            return allowed;
        }
    }
#endif

    return (rate == 0) || global_limiter_allow(limiter_key, rate, 1);
}

// gen_sample_cookie returns a non-zero 64-bit cookie (0 is reserved as "unset").
static __always_inline u64 gen_sample_cookie(void) {
    return ((u64)bpf_get_prandom_u32() << 32) | (bpf_get_prandom_u32() | 1);
}

// sample_entry_is_stale reports whether userspace has aged out the node this entry points
// at, in which case the tuple must be re-sampled rather than refreshed.
static __always_inline int sample_entry_is_stale(struct sample_entry_t *entry, u64 now) {
    u64 sample_entry_ttl_ns = 0;
    LOAD_CONSTANT("sample_entry_ttl_ns", sample_entry_ttl_ns);

    return sample_entry_ttl_ns > 0 && (now - entry->last_refresh_ns) >= sample_entry_ttl_ns;
}

// approve_bind_connect_sample dedups bind/connect endpoints via the provided LRU map:
// first hit is sampled, later hits only emit a refresh heartbeat.
static enum SYSCALL_STATE __attribute__((always_inline)) approve_bind_connect_sample(void *samples, u64 event_type, u32 limiter_key, u16 rate, u8 threshold, struct bind_connect_sample_key_t *key, struct syscall_cache_t *syscall) {
    u64 sample_refresh_period_ns = 0;
    LOAD_CONSTANT("sample_refresh_period_ns", sample_refresh_period_ns);

    if (key->family != AF_INET && key->family != AF_INET6) {
        return DISCARDED;
    }

    // ignore kworkers. key->pid is the process that issued the syscall, which differs from the
    // current task for io_uring requests run by a worker thread
    u32 pid = key->pid;
    if (IS_KERNEL_THREAD(pid)) {
        return DISCARDED;
    }

    monitor_event_sample_total(event_type);

    u64 now = bpf_ktime_get_ns();

    struct sample_entry_t *existing = bpf_map_lookup_elem(samples, key);
    if (existing != NULL) {
        if (sample_entry_is_stale(existing, now)) {
            if (!sampling_admission_check(event_type, limiter_key, rate, threshold)) {
                return DISCARDED;
            }
            existing->cookie = gen_sample_cookie();
            existing->last_refresh_ns = now;
            if (syscall != NULL) {
                syscall->sample_cookie = existing->cookie;
            }
            monitor_event_sample_sampled(event_type);
            return SAMPLED;
        }
        if (sample_refresh_period_ns > 0 && syscall != NULL &&
            (now - existing->last_refresh_ns) >= sample_refresh_period_ns) {
            existing->last_refresh_ns = now;
            syscall->sample_cookie = existing->cookie;
            syscall->resolver.flags |= SAMPLE_REFRESH_NEEDED;
        }
        return DISCARDED;
    }

    if (!sampling_admission_check(event_type, limiter_key, rate, threshold)) {
        return DISCARDED;
    }

    struct sample_entry_t new_entry = {
        .cookie = gen_sample_cookie(),
        .last_refresh_ns = now,
    };
    if (bpf_map_update_elem(samples, key, &new_entry, BPF_NOEXIST) < 0) {
        return DISCARDED;
    }

    if (syscall != NULL) {
        syscall->sample_cookie = new_entry.cookie;
    }

    monitor_event_sample_sampled(event_type);
    return SAMPLED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_connect_sample(struct bind_connect_sample_key_t *key, struct syscall_cache_t *syscall) {
    // Sampling only feeds v2 profiles.
    if (!is_security_profile_v2_enabled()) {
        return DISCARDED;
    }

    u64 event_sampling_connect_enabled = 0;
    LOAD_CONSTANT("event_sampling_connect_enabled", event_sampling_connect_enabled);
    u64 event_sampling_connect_rate = 0;
    LOAD_CONSTANT("event_sampling_connect_rate", event_sampling_connect_rate);
    u64 event_sampling_connect_threshold = 40;
    LOAD_CONSTANT("event_sampling_connect_threshold", event_sampling_connect_threshold);

    if (!event_sampling_connect_enabled) {
        return DISCARDED;
    }

    return approve_bind_connect_sample(&connect_samples, EVENT_CONNECT, CONNECT_SAMPLE_LIMITER, event_sampling_connect_rate, (u8)event_sampling_connect_threshold, key, syscall);
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_bind_sample(struct bind_connect_sample_key_t *key, struct syscall_cache_t *syscall) {
    // Sampling only feeds v2 profiles.
    if (!is_security_profile_v2_enabled()) {
        return DISCARDED;
    }

    u64 event_sampling_bind_enabled = 0;
    LOAD_CONSTANT("event_sampling_bind_enabled", event_sampling_bind_enabled);
    u64 event_sampling_bind_rate = 0;
    LOAD_CONSTANT("event_sampling_bind_rate", event_sampling_bind_rate);
    u64 event_sampling_bind_threshold = 60;
    LOAD_CONSTANT("event_sampling_bind_threshold", event_sampling_bind_threshold);

    if (!event_sampling_bind_enabled) {
        return DISCARDED;
    }

    return approve_bind_connect_sample(&bind_samples, EVENT_BIND, BIND_SAMPLE_LIMITER, event_sampling_bind_rate, (u8)event_sampling_bind_threshold, key, syscall);
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_by_auid(struct syscall_cache_t *syscall, u64 event_type) {
    u32 pid = bpf_get_current_pid_tgid() >> 32;
    struct pid_cache_t *pid_entry = (struct pid_cache_t *)bpf_map_lookup_elem(&pid_cache, &pid);
    if (!pid_entry || !pid_entry->credentials.is_auid_set) {
        return DISCARDED;
    }

    u32 auid = pid_entry->credentials.auid;

    struct event_mask_filter_t *mask_filter = bpf_map_lookup_elem(&auid_approvers, &auid);
    if (mask_filter && mask_filter->event_mask & (1 << (event_type - 1))) {
        monitor_event_approved(syscall->type, AUID_APPROVER_TYPE);
        return ACCEPTED;
    }

    struct u32_range_filter_t *range_filter = bpf_map_lookup_elem(&auid_range_approvers, &event_type);
    if (range_filter && auid >= range_filter->min && auid <= range_filter->max) {
        monitor_event_approved(syscall->type, AUID_APPROVER_TYPE);
        return ACCEPTED;
    }

    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) flag_approver (struct u64_flags_filter_t *filter, u32 type, u64 value) {
    if (filter == NULL || !filter->is_set) {
        return DISCARDED;
    }
    if ((((u64)1 << (value % 64)) & filter->flags) > 0) {
        monitor_event_approved(type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }
    return DISCARDED;
}

// basename_filter_approves returns the approver type approving an event on the value of
// a basename approver, 0 if none does. open_flags are the flags of an open, unused for the
// other event types.
static u32 __attribute__((always_inline)) basename_filter_approves(struct basename_filter_t *filter, u64 event_type, u32 open_flags) {
    if (filter == NULL) {
        return 0;
    }
    if (filter->event_mask & (1 << (event_type - 1))) {
        return BASENAME_APPROVER_TYPE;
    }
    if (event_type == EVENT_OPEN && ((open_flags & filter->open_flags) || (filter->open_rdonly && (open_flags & O_ACCMODE) == O_RDONLY))) {
        return BASENAME_FLAGS_APPROVER_TYPE;
    }
    return 0;
}

static u32 __attribute__((always_inline)) basename_approves(struct basename_t *basename, u64 event_type, u32 open_flags) {
    return basename_filter_approves(bpf_map_lookup_elem(&basename_approvers, basename), event_type, open_flags);
}

// approve_by_basename_and_flags approves an event on the basename of its file, or of the
// parent directory of its file. A basename may approve an open only on its flags: when they
// don't match, the next basename is tested, another rule may approve the open on it.
static enum SYSCALL_STATE __attribute__((always_inline)) approve_by_basename_and_flags(struct dentry *dentry, u64 event_type, u32 open_flags) {
    struct basename_t basename = {
        .type = LEAF_BASENAME,
    };
    get_dentry_name(dentry, basename.value, sizeof(basename.value));

    u32 approver_type = basename_approves(&basename, event_type, open_flags);
    if (approver_type) {
        monitor_event_approved(event_type, approver_type);
        return APPROVED;
    }

    // prefix fallback: build a key from the first PATTERN_AFFIX_SIZE bytes of
    // the event basename with type=LEAF_BASENAME_PREFIX. Userspace inserts the
    // same shape for any rule whose basename contains '*' (e.g. rule
    // "abc*xyz" -> key {LEAF_BASENAME_PREFIX, "abc"}), so this matches every
    // event whose basename shares that prefix — broader than the rule. The
    // userspace re-evaluation rejects the false positives; distinct rules
    // sharing an N-byte prefix collide on a single map entry.
    struct basename_t affix = {
        .type = LEAF_BASENAME_PREFIX,
    };
    #ifndef USE_FENTRY
    #pragma unroll
    #endif
    for (int i = 0; i != PATTERN_AFFIX_SIZE; i++) {
        affix.value[i] = basename.value[i];
    }

    approver_type = basename_approves(&affix, event_type, open_flags);
    if (approver_type) {
        monitor_event_approved(event_type, approver_type);
        return APPROVED;
    }

    // suffix fallback: same idea for rules whose basename starts with '*' ("*.php" -> key
    // {LEAF_BASENAME_SUFFIX, "php"}). The tail is read from the dentry name itself, not from
    // basename.value, which truncates names longer than BASENAME_FILTER_SIZE - 1 and would lose it.
    u32 len = get_dentry_name_len(dentry);
    if (len >= PATTERN_AFFIX_SIZE) {
        // reuse the key: only its first PATTERN_AFFIX_SIZE bytes were written, all overwritten below
        affix.type = LEAF_BASENAME_SUFFIX;
        const char *name = get_dentry_name_ptr(dentry);
        bpf_probe_read(affix.value, PATTERN_AFFIX_SIZE, (void *)name + len - PATTERN_AFFIX_SIZE);

        approver_type = basename_approves(&affix, event_type, open_flags);
        if (approver_type) {
            monitor_event_approved(event_type, approver_type);
            return APPROVED;
        }
    }

    struct dentry *d_parent = NULL;
    read_dentry_parent(dentry, &d_parent);
    if (d_parent && d_parent != dentry) {
        struct basename_t parent_basename = {
            .type = PARENT_BASENAME,
        };
        get_dentry_name(d_parent, parent_basename.value, sizeof(parent_basename.value));
        approver_type = basename_approves(&parent_basename, event_type, open_flags);
        if (approver_type) {
            monitor_event_approved(event_type, approver_type);
            return APPROVED;
        }
    }

    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_by_basename(struct dentry *dentry, u64 event_type) {
    return approve_by_basename_and_flags(dentry, event_type, 0);
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_by_in_upper_layer(u64 event_type, struct file_t *file) {
    u32 key = 0;
    struct event_mask_filter_t *filter = bpf_map_lookup_elem(&in_upper_layer_approvers, &key);
    if (filter && filter->event_mask & (1 << (event_type - 1)) && (file->flags & UPPER_LAYER) > 0) {
        monitor_event_approved(event_type, IN_UPPER_LAYER_APPROVER_TYPE);
        return APPROVED;
    }
    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) chmod_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_basename(syscall->setattr.dentry, EVENT_CHMOD);
    if (state == DISCARDED) {
        state = approve_by_auid(syscall, EVENT_CHMOD);
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) chown_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_basename(syscall->setattr.dentry, EVENT_CHOWN);
    if (state == DISCARDED) {
        state = approve_by_auid(syscall, EVENT_CHOWN);
    }

    return state;
}

static int __attribute__((always_inline)) lookup_u32_flags(void *map, u32 *flags) {
    u32 key = 0;
    struct u32_flags_filter_t *filter = bpf_map_lookup_elem(map, &key);
    if (filter == NULL || !filter->is_set) {
        return 0;
    }
    *flags = filter->flags;

    return 1;
}

static int __attribute__((always_inline)) approve_mmap_by_flags(struct syscall_cache_t *syscall) {
    u32 flags = 0;

    int exists = lookup_u32_flags(&mmap_flags_approvers, &flags);
    if (!exists) {
        return DISCARDED;
    }

    if ((syscall->mmap.flags & flags) > 0) {
        monitor_event_approved(syscall->type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }
    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_mmap_by_protection_flags(struct syscall_cache_t *syscall) {
    u32 flags = 0;

    int exists = lookup_u32_flags(&mmap_protection_approvers, &flags);
    if (!exists) {
        return DISCARDED;
    }

    if ((flags == 0 && syscall->mmap.protection == 0) || (syscall->mmap.protection & flags) > 0) {
        monitor_event_approved(syscall->type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }
    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) mmap_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = DISCARDED;

    if (syscall->mmap.dentry != NULL) {
        state = approve_by_basename(syscall->mmap.dentry, EVENT_MMAP);
    }

    if (state == DISCARDED) {
        state = approve_mmap_by_protection_flags(syscall);
    }
    if (state == DISCARDED) {
        state = approve_mmap_by_flags(syscall);
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) link_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_basename(syscall->link.src_dentry, EVENT_LINK);
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->link.target_dentry, EVENT_LINK);
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) mkdir_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_basename(syscall->mkdir.dentry, EVENT_MKDIR);
    if (state == DISCARDED) {
        state = approve_by_auid(syscall, EVENT_MKDIR);
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) chdir_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_basename(syscall->chdir.dentry, EVENT_CHDIR);
    if (state == DISCARDED) {
        state = approve_by_auid(syscall, EVENT_CHDIR);
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_mprotect_by_vm_protection(struct syscall_cache_t *syscall) {
    u32 flags = 0;

    int exists = lookup_u32_flags(&mprotect_vm_protection_approvers, &flags);
    if (!exists) {
        return DISCARDED;
    }

    if ((syscall->mprotect.vm_protection & flags) > 0) {
        monitor_event_approved(syscall->type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }
    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_mprotect_by_req_protection(struct syscall_cache_t *syscall) {
    u32 flags = 0;

    int exists = lookup_u32_flags(&mprotect_req_protection_approvers, &flags);
    if (!exists) {
        return DISCARDED;
    }

    if ((syscall->mprotect.req_protection & flags) > 0) {
        monitor_event_approved(syscall->type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }
    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) mprotect_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_mprotect_by_vm_protection(syscall);
    if (state == DISCARDED) {
        state = approve_mprotect_by_req_protection(syscall);
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_open_by_flags(struct syscall_cache_t *syscall) {
    u32 key = 0;
    u8 *rdonly_approver = bpf_map_lookup_elem(&open_flags_rdonly_approver, &key);
    if (rdonly_approver && *rdonly_approver && ((syscall->open.flags & O_ACCMODE) == O_RDONLY)) {
        monitor_event_approved(syscall->type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }

    u32 flags = 0;
    int exists = lookup_u32_flags(&open_flags_approvers, &flags);
    if (!exists) {
        return DISCARDED;
    }

    if ((syscall->open.flags & flags) > 0) {
        monitor_event_approved(syscall->type, FLAG_APPROVER_TYPE);

#if defined(DEBUG_APPROVERS)
        bpf_printk("open flags %d approved", syscall->open.flags);
#endif

        return APPROVED;
    }
    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_open_sample(struct dentry *dentry, struct file_t *file, struct syscall_cache_t *syscall) {
    // event_sampling_open_enabled covers v2 profiles and runtime package usage.
    u64 event_sampling_open_enabled = 0;
    LOAD_CONSTANT("event_sampling_open_enabled", event_sampling_open_enabled);

    u64 event_sampling_open_rate = 0;
    LOAD_CONSTANT("event_sampling_open_rate", event_sampling_open_rate);
    u64 event_sampling_open_threshold = 80;
    LOAD_CONSTANT("event_sampling_open_threshold", event_sampling_open_threshold);

    u64 sample_refresh_period_ns = 0;
    LOAD_CONSTANT("sample_refresh_period_ns", sample_refresh_period_ns);

    if (!event_sampling_open_enabled) {
        return DISCARDED;
    }

    u32 pid = bpf_get_current_pid_tgid() >> 32;

    // ignore kworkers
    if (IS_KERNEL_THREAD(pid)) {
        return DISCARDED;
    }

    // Discard sampled open events from procfs, sysfs, cgroupfs, or devpts
    if (is_procfs(dentry) || is_sysfs(dentry) || is_cgroupfs(dentry) || is_cgroup2fs(dentry) || is_devpts(dentry)) {
        return DISCARDED;
    }

    struct path_key_t *process_path_key = bpf_map_lookup_elem(&pid_path_keys, &pid);
    if (process_path_key == NULL) {
        return DISCARDED;
    }

    monitor_event_sample_total(EVENT_OPEN);

    u32 ppid = get_current_ppid();

    struct process_path_key_t key = {
        .ppid = ppid,
        .process_path_key = *process_path_key,
        .file_path_key = file->path_key,
    };
    bpf_get_current_comm(&key.comm, sizeof(key.comm));

    u64 now = bpf_ktime_get_ns();

    struct sample_entry_t *existing = bpf_map_lookup_elem(&open_samples, &key);
    if (existing != NULL) {
        if (sample_entry_is_stale(existing, now)) {
            if (!sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, event_sampling_open_rate, (u8)event_sampling_open_threshold)) {
                return DISCARDED;
            }
            existing->cookie = gen_sample_cookie();
            existing->last_refresh_ns = now;
            if (syscall != NULL) {
                syscall->sample_cookie = existing->cookie;
            }
            monitor_event_sample_sampled(EVENT_OPEN);
            return SAMPLED;
        }
        if (sample_refresh_period_ns > 0 && syscall != NULL &&
            (now - existing->last_refresh_ns) >= sample_refresh_period_ns) {
            existing->last_refresh_ns = now;
            syscall->sample_cookie = existing->cookie;
            syscall->resolver.flags |= SAMPLE_REFRESH_NEEDED;
        }
        return DISCARDED;
    }

    if (!sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, event_sampling_open_rate, (u8)event_sampling_open_threshold)) {
        return DISCARDED;
    }

    struct sample_entry_t new_entry = {
        .cookie = gen_sample_cookie(),
        .last_refresh_ns = now,
    };
    if (bpf_map_update_elem(&open_samples, &key, &new_entry, BPF_NOEXIST) < 0) {
        return DISCARDED;
    }

    if (syscall != NULL) {
        syscall->sample_cookie = new_entry.cookie;
    }

    monitor_event_sample_sampled(EVENT_OPEN);

    return SAMPLED;
}

// ANCESTOR_MAX_LEVELS bounds the walk of the ancestor approvers: the components of the path of
// the file plus the mounts crossed, plus the root. A file whose ancestry doesn't fit is approved.
// The kprobe walk is unrolled, and its programs must fit in the 4096 instructions of the kernels
// before 5.2: each level of the lookup costs about 160 instructions, 12 levels leave about 220 in
// the x86_64 syscall wrapper build.
#ifdef USE_FENTRY
#define ANCESTOR_MAX_LEVELS 16
#else
#define ANCESTOR_MAX_LEVELS 12
#endif

// the position of the ancestor walk: a dentry, and the mount it is seen through
struct ancestor_walk_t {
    struct dentry *dentry;
    struct dentry *mnt_root;
    void *mnt; // struct mount
};

enum ANCESTOR_STEP
{
    ANCESTOR_STEP_FOLDER, // moved to the parent folder
    ANCESTOR_STEP_MOUNT,  // moved from the root of a mount to its mount point, the same folder
    ANCESTOR_STEP_ROOT,   // at the root of the mount namespace, or of a detached mount
    ANCESTOR_STEP_ERROR,  // the ancestry can't be read
};

static __always_inline int ancestor_walk_init(struct ancestor_walk_t *walk, struct path *path) {
    struct vfsmount *vfsmount = get_path_vfsmount(path);
    if (vfsmount == NULL) {
        return -1;
    }
    walk->dentry = get_path_dentry(path);
    walk->mnt_root = get_vfsmount_dentry(vfsmount);
    walk->mnt = get_vfsmount_mount(vfsmount);
    return walk->dentry == NULL || walk->mnt_root == NULL ? -1 : 0;
}

// ancestor_walk_step moves one folder up, crossing to the parent mount at the root of a
// mount the way the kernel's d_path does, and stopping where the mount paths of userspace
// stop: at a mount that is its own parent.
static __always_inline int ancestor_walk_step(struct ancestor_walk_t *walk) {
    if (walk->dentry == walk->mnt_root) {
        void *parent = get_mount_parent(walk->mnt);
        if (parent == NULL) {
            return ANCESTOR_STEP_ERROR;
        }
        if (parent == walk->mnt) {
            return ANCESTOR_STEP_ROOT;
        }
        struct dentry *mountpoint = get_mount_mountpoint_dentry(walk->mnt);
        struct dentry *mnt_root = get_vfsmount_dentry(get_mount_vfsmount(parent));
        if (mountpoint == NULL || mnt_root == NULL) {
            return ANCESTOR_STEP_ERROR;
        }
        walk->dentry = mountpoint;
        walk->mnt_root = mnt_root;
        walk->mnt = parent;
        return ANCESTOR_STEP_MOUNT;
    }

    struct dentry *d_parent = NULL;
    read_dentry_parent(walk->dentry, &d_parent);
    // the root of a filesystem that isn't the root of the mount: a disconnected dentry
    if (d_parent == NULL || d_parent == walk->dentry) {
        return ANCESTOR_STEP_ERROR;
    }
    walk->dentry = d_parent;
    return ANCESTOR_STEP_FOLDER;
}

// ancestor_approves returns the type of an ancestor approving an open, 0 if none does
static __always_inline u32 ancestor_approves(struct basename_t *key, u32 open_flags) {
    u32 approver_type = basename_approves(key, EVENT_OPEN, open_flags);
    if (approver_type == BASENAME_APPROVER_TYPE) {
        return ANCESTOR_APPROVER_TYPE;
    }
    if (approver_type == BASENAME_FLAGS_APPROVER_TYPE) {
        return ANCESTOR_FLAGS_APPROVER_TYPE;
    }
    return 0;
}

// The ancestor approvers approve an open on the name of a folder of the path of its file, at a
// depth from the root: {ANCESTOR_BASENAME, 2, "pam.d"} approves the files under /etc/pam.d.
// A first walk counts the depth of the file, a second one looks up its folders. Each walk is a
// tail call of its own: together they don't fit in the instruction budget of a kprobe program.
// An open whose ancestry can't be read up to the root is approved, a folder of it could be one
// of a rule.
//
// No branch depends on the value of the depth or of the distance: the verifier would track
// their values exactly and couldn't prune the states of the walks.

// ancestor_depth returns the number of folders above the file of a path, from the root of its
// mount namespace, or -1 if its ancestry can't be read up to the root, or if the file is on an
// overlay mounted below the root: userspace also matches its path relative to the mount point
// of the overlay (OverlayFSPathname), where its folders are at other depths. The root overlay
// of a container is mounted on the root of a hidden rootfs: no folder follows its mount point.
static __always_inline int ancestor_depth(struct path *path) {
    struct ancestor_walk_t walk = {};
    if (path == NULL || ancestor_walk_init(&walk, path) < 0) {
        return -1;
    }
    int overlay = is_overlayfs(walk.dentry);
    int left_overlay = 0;

    int depth = 0;
#ifndef USE_FENTRY
#pragma unroll
#endif
    for (int i = 0; i < ANCESTOR_MAX_LEVELS; i++) {
        int step = ancestor_walk_step(&walk);
        if (step == ANCESTOR_STEP_ROOT) {
            return depth;
        }
        if (step == ANCESTOR_STEP_ERROR || (step == ANCESTOR_STEP_FOLDER && left_overlay)) {
            return -1;
        }
        left_overlay |= step == ANCESTOR_STEP_MOUNT && overlay;
        depth += step == ANCESTOR_STEP_FOLDER;
    }
    return -1;
}

static __always_inline enum SYSCALL_STATE approve_open_by_ancestor_fallback() {
    monitor_event_approved(EVENT_OPEN, ANCESTOR_FALLBACK_APPROVER_TYPE);
    return APPROVED;
}

// approve_open_by_ancestor looks up the folders of the path of a file at the given depth
static __always_inline enum SYSCALL_STATE approve_open_by_ancestor(struct path *path, u32 open_flags, u32 depth) {
    u32 zero = 0;
    u32 *max_depth = bpf_map_lookup_elem(&ancestor_approvers_max_depth, &zero);
    if (max_depth == NULL || path == NULL) {
        return DISCARDED;
    }

    struct ancestor_walk_t walk = {};
    if (ancestor_walk_init(&walk, path) < 0) {
        return approve_open_by_ancestor_fallback();
    }

    struct basename_t prefix = {};
    u32 approver_type = 0;
    u32 distance = 0; // from the file to the folder of the walk
    int step = ANCESTOR_STEP_FOLDER;
#ifndef USE_FENTRY
#pragma unroll
#endif
    for (int i = 0; i < ANCESTOR_MAX_LEVELS; i++) {
        step = ancestor_walk_step(&walk);
        if (step != ANCESTOR_STEP_FOLDER && step != ANCESTOR_STEP_MOUNT) {
            break;
        }
        distance += step == ANCESTOR_STEP_FOLDER;

        // the name of the root of a mount is the one of its mount point, read at the next step.
        // A file mounted on its own is looked up too, a harmless approval of its name.
        u32 folder_depth = depth - distance;
        if (walk.dentry == walk.mnt_root || folder_depth > *max_depth) {
            continue;
        }

        // bpf_probe_read_str doesn't clear the bytes after the name, the key of a folder
        // read after a longer one would keep the end of its name
        struct basename_t key = {
            .type = ANCESTOR_BASENAME,
            .depth = folder_depth,
        };
        long len = bpf_probe_read_str(key.value, sizeof(key.value), (void *)get_dentry_name_ptr(walk.dentry));
        if (len <= 1) {
            return approve_open_by_ancestor_fallback();
        }
        approver_type = ancestor_approves(&key, open_flags);
        if (approver_type) {
            break;
        }

        prefix.type = ANCESTOR_BASENAME_PREFIX;
        prefix.depth = folder_depth;
#ifndef USE_FENTRY
#pragma unroll
#endif
        for (int j = 0; j != PATTERN_AFFIX_SIZE; j++) {
            prefix.value[j] = key.value[j];
        }
        approver_type = ancestor_approves(&prefix, open_flags);
        if (approver_type) {
            break;
        }
    }

    if (approver_type) {
        monitor_event_approved(EVENT_OPEN, approver_type);
        return APPROVED;
    }

    // a rename between the two walks can move the file: its folders were looked up at the
    // depths of its previous path
    if (step != ANCESTOR_STEP_ROOT || distance != depth) {
        return approve_open_by_ancestor_fallback();
    }
    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) open_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_basename_and_flags(syscall->open.dentry, EVENT_OPEN, syscall->open.flags);
    if (state == DISCARDED) {
        state = approve_open_by_flags(syscall);
    }
    if (state == DISCARDED) {
        state = approve_by_auid(syscall, EVENT_OPEN);
    }
    if (state == DISCARDED) {
        state = approve_by_in_upper_layer(EVENT_OPEN, &syscall->open.file);
    }
    // the ancestor approvers and the sampling are tested by the open hook, after

    return state;
}

static __always_inline enum SYSCALL_STATE rename_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_basename(syscall->rename.src_dentry, EVENT_RENAME);
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->rename.target_dentry, EVENT_RENAME);
    }
    if (state == DISCARDED) {
        state = approve_by_auid(syscall, EVENT_RENAME);
    }

    return state;
}

static __always_inline enum SYSCALL_STATE rmdir_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_basename(syscall->rmdir.dentry, EVENT_RMDIR);
    if (state == DISCARDED) {
        state = approve_by_auid(syscall, EVENT_RMDIR);
    }
    return state;
}

static __always_inline enum SYSCALL_STATE approve_splice_by_entry_flags(struct syscall_cache_t *syscall) {
    u32 flags = 0;

    int exists = lookup_u32_flags(&splice_entry_flags_approvers, &flags);
    if (!exists) {
        return DISCARDED;
    }

    if ((syscall->splice.pipe_entry_flag & flags) > 0) {
        monitor_event_approved(syscall->type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }
    return DISCARDED;
}

static __always_inline enum SYSCALL_STATE approve_splice_by_exit_flags(struct syscall_cache_t *syscall) {
    u32 flags = 0;

    int exists = lookup_u32_flags(&splice_exit_flags_approvers, &flags);
    if (!exists) {
        return DISCARDED;
    }

    if ((syscall->splice.pipe_exit_flag & flags) > 0) {
        monitor_event_approved(syscall->type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }
    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) splice_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = DISCARDED;

    if (syscall->splice.dentry != NULL) {
        state = approve_by_basename(syscall->splice.dentry, EVENT_SPLICE);
    }

    if (state == DISCARDED) {
        state = approve_splice_by_exit_flags(syscall);
    }
    if (state == DISCARDED) {
        state = approve_splice_by_entry_flags(syscall);
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) unlink_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_basename(syscall->unlink.dentry, EVENT_UNLINK);
    if (state == DISCARDED) {
        state = approve_by_auid(syscall, EVENT_UNLINK);
    }
    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) utime_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_basename(syscall->setattr.dentry, EVENT_UTIME);
    if (state == DISCARDED) {
        state = approve_by_auid(syscall, EVENT_UTIME);
    }
    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) bpf_approvers(struct syscall_cache_t *syscall) {
    u32 key = 0;
    struct u64_flags_filter_t *filter = bpf_map_lookup_elem(&bpf_cmd_approvers, &key);
    u64 cmd = syscall->bpf.cmd;
    return flag_approver(filter, syscall->type, cmd);
}

static enum SYSCALL_STATE __attribute__((always_inline)) sysctl_approvers(struct syscall_cache_t *syscall) {
    u32 key = 0;
    struct u32_flags_filter_t *filter = bpf_map_lookup_elem(&sysctl_action_approvers, &key);
    if (filter == NULL || !filter->is_set) {
        return DISCARDED;
    }

    if ((syscall->sysctl.action & filter->flags) > 0) {
        monitor_event_approved(syscall->type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }

    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) connect_approvers(struct syscall_cache_t *syscall) {
    u32 key = 0;
    struct u64_flags_filter_t *filter = bpf_map_lookup_elem(&connect_addr_family_approvers, &key);
    u64 family = syscall->connect.family;
    enum SYSCALL_STATE state = flag_approver(filter, syscall->type, family);

    if (state == DISCARDED && (syscall->retval == 0 || syscall->retval == -EINPROGRESS || syscall->retval == -EAGAIN)) {
        u32 pid = bpf_get_current_pid_tgid() >> 32;
        struct bind_connect_sample_key_t conn_key;
        __builtin_memset(&conn_key, 0, sizeof(conn_key));
        conn_key.pid = pid;
        conn_key.family = syscall->connect.family;
        conn_key.port = syscall->connect.port;
        conn_key.protocol = syscall->connect.protocol;
        conn_key.addr[0] = syscall->connect.addr[0];
        conn_key.addr[1] = syscall->connect.addr[1];

        if (approve_connect_sample(&conn_key, syscall) == SAMPLED) {
            return SAMPLED;
        }
    }

    return state;
}

// get_bind_tgid returns the tgid of the process that issued the bind: the io_uring submitter when the
// request is run by a worker thread, the current task otherwise
static u32 __attribute__((always_inline)) get_bind_tgid(struct syscall_cache_t *syscall) {
    u64 pid_tgid = syscall->bind.pid_tgid ? syscall->bind.pid_tgid : bpf_get_current_pid_tgid();
    return pid_tgid >> 32;
}

static enum SYSCALL_STATE __attribute__((always_inline)) bind_approvers(struct syscall_cache_t *syscall) {
    u32 key = 0;
    struct u64_flags_filter_t *filter = bpf_map_lookup_elem(&bind_addr_family_approvers, &key);
    u64 family = syscall->bind.family;
    enum SYSCALL_STATE state = flag_approver(filter, syscall->type, family);

    // Only sample successful binds: profiles drop failed ones, so a failure would take the
    // bind_samples entry and suppress a later successful bind to the same endpoint.
    if (state == DISCARDED && syscall->retval == 0) {
        struct bind_connect_sample_key_t bind_key;
        __builtin_memset(&bind_key, 0, sizeof(bind_key));
        bind_key.pid = get_bind_tgid(syscall);
        bind_key.family = syscall->bind.family;
        bind_key.port = syscall->bind.port;
        bind_key.protocol = syscall->bind.protocol;
        bind_key.addr[0] = syscall->bind.addr[0];
        bind_key.addr[1] = syscall->bind.addr[1];

        if (approve_bind_sample(&bind_key, syscall) == SAMPLED) {
            return SAMPLED;
        }
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) prctl_approvers(struct syscall_cache_t *syscall) {
    u32 key = 0;
    struct u64_flags_filter_t *filter = bpf_map_lookup_elem(&prctl_option_approvers, &key);
    u64 option = syscall->prctl.option;
    return flag_approver(filter, syscall->type, option);
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_by_optname(struct syscall_cache_t *syscall) {
    u32 key = 1;
    struct u64_flags_filter_t *filter = bpf_map_lookup_elem(&setsockopt_level_or_optname_approvers, &key);
    u64 optname = syscall->setsockopt.optname;
    return flag_approver(filter, syscall->type, optname);
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_by_sock_level(struct syscall_cache_t *syscall) {
    u32 key = 0;
    struct u64_flags_filter_t *filter = bpf_map_lookup_elem(&setsockopt_level_or_optname_approvers, &key);
    u64 level = syscall->setsockopt.level;
    return flag_approver(filter, syscall->type, level);
}

static enum SYSCALL_STATE __attribute__((always_inline)) setsockopt_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_sock_level(syscall);
    if (state == DISCARDED) {
        state = approve_by_optname(syscall);
    }
    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_socket_by_domain(struct syscall_cache_t *syscall) {
    u32 key = SOCKET_DOMAIN_APPROVER_KEY;
    struct u64_flags_filter_t *filter = bpf_map_lookup_elem(&socket_field_approvers, &key);
    return flag_approver(filter, syscall->type, (u64)syscall->socket.domain);
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_socket_by_type(struct syscall_cache_t *syscall) {
    u32 key = SOCKET_TYPE_APPROVER_KEY;
    struct u64_flags_filter_t *filter = bpf_map_lookup_elem(&socket_field_approvers, &key);
    return flag_approver(filter, syscall->type, (u64)syscall->socket.type);
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_socket_by_protocol(struct syscall_cache_t *syscall) {
    u32 key = SOCKET_PROTOCOL_APPROVER_KEY;
    struct u64_flags_filter_t *filter = bpf_map_lookup_elem(&socket_field_approvers, &key);
    return flag_approver(filter, syscall->type, (u64)syscall->socket.protocol);
}

static enum SYSCALL_STATE __attribute__((always_inline)) socket_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_socket_by_type(syscall);
    if (state == DISCARDED) {
        state = approve_socket_by_domain(syscall);
    }
    if (state == DISCARDED) {
        state = approve_socket_by_protocol(syscall);
    }
    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) unshare_approvers(struct syscall_cache_t *syscall) {
    u32 flags = 0;

    int exists = lookup_u32_flags(&unshare_flags_approvers, &flags);
    if (!exists) {
        return DISCARDED;
    }

    if ((flags == 0 && syscall->mount.unshare_flags == 0) || (syscall->mount.unshare_flags & flags) > 0) {
        monitor_event_approved(syscall->type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }
    return DISCARDED;
}

// approved_syscall_with_tgid completes the state the approvers of a syscall decided
static enum SYSCALL_STATE __attribute__((always_inline)) approved_syscall_with_tgid(u32 tgid, struct syscall_cache_t *syscall) {
    if (syscall->state == DISCARDED) {
        monitor_event_rejected(syscall->type);
    }

    u64 *cookie = bpf_map_lookup_elem(&traced_pids, &tgid);
    if (cookie != NULL) {
        u64 now = bpf_ktime_get_ns();
        struct activity_dump_config *config = lookup_or_delete_traced_pid(tgid, now, cookie);
        if (config != NULL) {
            // is this event type traced ?
            if (mask_has_event(config->event_mask, syscall->type) && activity_dump_rate_limiter_allow(config->events_rate, *cookie, now, 0)) {
                if (syscall->state == DISCARDED) {
                    syscall->resolver.flags |= RESOLVER_FLAG_SAVED_BY_ACTIVITY_DUMP;
                }

                // force to be accepted as this event will be part of a dump
                syscall->state = ACCEPTED;
            }
        }
    }

    if (syscall->state == SAMPLED) {
        syscall->resolver.flags |= RESOLVER_FLAG_SAVED_BY_ACTIVITY_DUMP;

        // force to be accepted as this event will be part of a dump
        syscall->state = ACCEPTED;
    }

    return syscall->state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_syscall_with_tgid(u32 tgid, struct syscall_cache_t *syscall, enum SYSCALL_STATE (*check_approvers)(struct syscall_cache_t *syscall)) {
    if (syscall->policy.mode != DENY) {
        monitor_event_approved(syscall->type, POLICY_APPROVER_TYPE);
        return syscall->state = APPROVED;
    }

    syscall->state = check_approvers(syscall);
    return approved_syscall_with_tgid(tgid, syscall);
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_syscall(struct syscall_cache_t *syscall, enum SYSCALL_STATE (*check_approvers)(struct syscall_cache_t *syscall)) {
    u32 tgid = bpf_get_current_pid_tgid() >> 32;
    return approve_syscall_with_tgid(tgid, syscall, check_approvers);
}

static __always_inline int has_ancestor_approvers(void) {
    u32 zero = 0;
    u32 *max_depth = bpf_map_lookup_elem(&ancestor_approvers_max_depth, &zero);
    return max_depth != NULL && *max_depth > 0;
}

#endif
