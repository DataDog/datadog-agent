#ifndef _APPROVERS_H
#define _APPROVERS_H

#include "constants/offsets/filesystem.h"
#include "constants/enums.h"
#include "helpers/process.h"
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

static __always_inline u8 sampling_limiter_allow(u32 limiter_key, u32 pid, u16 rate) {
    if (rate == 0) {
        return 1;
    }

    u64 now = bpf_ktime_get_ns();
    struct rate_limiter_ctx *global_ctx = bpf_map_lookup_elem(&global_rate_limiters, &limiter_key);
    if (!global_ctx) {
        return 0;
    }

    u64 period = get_current_period(global_ctx);
    if (period == 0 || (now > period && (now - period) > SEC_TO_NS(1))) {
        *global_ctx = new_rate_limiter(now, 1);
        return 1;
    }

    u32 global_count = get_counter(global_ctx);
    if (global_count >= (u32)rate) {
        return 0;
    }

    if (pid != 0 && rate >= 8 && global_count >= (u32)((rate >> 1) + (rate >> 3))) {
        u32 pid_reserve = rate >> 3;
        struct rate_limiter_ctx *pid_ctx = bpf_map_lookup_elem(&open_sample_pid_limiters, &pid);
        if (pid_ctx == NULL) {
            struct rate_limiter_ctx new_ctx = new_rate_limiter(now, 1);
            bpf_map_update_elem(&open_sample_pid_limiters, &pid, &new_ctx, BPF_ANY);
        } else if (now > get_current_period(pid_ctx) && (now - get_current_period(pid_ctx)) > SEC_TO_NS(1)) {
            *pid_ctx = new_rate_limiter(now, 1);
        } else if (get_counter(pid_ctx) >= pid_reserve) {
            return 0;
        } else {
            inc_counter(pid_ctx, 1);
        }
    }

    inc_counter(global_ctx, 1);
    return 1;
}

static __always_inline u8 sampling_admission_check(u64 event_type, u32 limiter_key, u32 pid, u16 rate, u8 threshold) {
    u64 dynamic_sampling_enabled = 0;
    LOAD_CONSTANT("dynamic_sampling_enabled", dynamic_sampling_enabled);
    if (!dynamic_sampling_enabled) {
        return sampling_limiter_allow(limiter_key, pid, rate);
    }

#if USE_RING_BUFFER == 1
    u64 use_ring_buffer = 0;
    LOAD_CONSTANT("use_ring_buffer", use_ring_buffer);
    if (use_ring_buffer) {
        u64 ring_buffer_size = 0;
        LOAD_CONSTANT("ring_buffer_size", ring_buffer_size);

        if (ring_buffer_size > 0) {
            u64 usage = bpf_ringbuf_query(&events, 0);
            u64 raw_pct = (usage * 100 + ring_buffer_size / 2) / ring_buffer_size;
            u8 pressure_pct = raw_pct > 100 ? 100 : (u8)raw_pct;
            u8 allowed = 0;

            if (pressure_pct < threshold) {
                allowed = 1;
            } else if (pressure_pct < SAMPLING_PRESSURE_CRITICAL) {
                allowed = sampling_limiter_allow(limiter_key, pid, rate);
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

    return sampling_limiter_allow(limiter_key, pid, rate);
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

// get_net_syscall_tgid returns the tgid of the process that issued the syscall: the io_uring
// submitter when the request is run by a worker thread, the current task otherwise.
static u32 __attribute__((always_inline)) get_net_syscall_tgid(u64 syscall_pid_tgid) {
    u64 pid_tgid = syscall_pid_tgid ? syscall_pid_tgid : bpf_get_current_pid_tgid();
    return pid_tgid >> 32;
}

static u32 __attribute__((always_inline)) get_bind_tgid(struct syscall_cache_t *syscall) {
    return get_net_syscall_tgid(syscall->bind.pid_tgid);
}

static u32 __attribute__((always_inline)) get_connect_tgid(struct syscall_cache_t *syscall) {
    return get_net_syscall_tgid(syscall->connect.pid_tgid);
}

static u64 __attribute__((always_inline)) resolve_sample_cgroup_id(u32 pid, u64 syscall_pid_tgid) {
    // When syscall_pid_tgid is set, an io_uring worker executes the request on behalf of
    // another process, so current's cgroup is the worker's rather than the submitter's.
    u64 cgroup_id = syscall_pid_tgid == 0 ? get_current_cgroup_id() : 0;
    if (cgroup_id == 0) {
        cgroup_id = get_cgroup_id(pid);
    }
    return cgroup_id;
}

static bool __attribute__((always_inline)) is_cgroup_excluded_by_mask(u32 pid, u64 syscall_pid_tgid, u8 mask) {
    if (mask == 0) {
        return false;
    }

    u64 cgroup_id = resolve_sample_cgroup_id(pid, syscall_pid_tgid);
    if (cgroup_id == 0) {
        return false;
    }

    u8 *excluded = bpf_map_lookup_elem(&excluded_cgroups, &cgroup_id);
    return excluded != NULL && (*excluded & mask) != 0;
}

#define OPEN_SAMPLE_SKIP      0
#define OPEN_SAMPLE_ALL       1
#define OPEN_SAMPLE_SBOM_ONLY 2

#define TAIL3(a, b, c) (((u32)(a) << 16) | ((u32)(b) << 8) | (u32)(c))

static u8 __attribute__((always_inline)) open_sample_mode(u32 pid, u64 syscall_pid_tgid) {
    u64 sbom_open_usage_mask = 0;
    LOAD_CONSTANT("sbom_open_usage_mask", sbom_open_usage_mask);

    u64 v2_enabled = is_security_profile_v2_enabled();
    u8 skip_mask = (EXCLUDED_CGROUP_HOST | EXCLUDED_CGROUP_PROFILE) & ~(u8)sbom_open_usage_mask;
    u8 flags = 0;
    if (skip_mask != 0 || (v2_enabled && sbom_open_usage_mask != 0)) {
        u64 cgroup_id = resolve_sample_cgroup_id(pid, syscall_pid_tgid);
        if (cgroup_id != 0) {
            u8 *excluded = bpf_map_lookup_elem(&excluded_cgroups, &cgroup_id);
            if (excluded != NULL) {
                flags = *excluded;
            }
        }
    }

    if ((flags & skip_mask) != 0) {
        return OPEN_SAMPLE_SKIP;
    }

    if (!v2_enabled || (flags & (EXCLUDED_CGROUP_HOST | EXCLUDED_CGROUP_PROFILE)) != 0) {
        if (sbom_open_usage_mask == 0) {
            return OPEN_SAMPLE_SKIP;
        }
        return OPEN_SAMPLE_SBOM_ONLY;
    }

    return OPEN_SAMPLE_ALL;
}

static bool __attribute__((always_inline)) is_sbom_open_candidate(struct dentry *dentry, struct file_t *file, struct syscall_cache_t *syscall) {
    if (syscall != NULL && ((syscall->open.flags & O_PATH) || (syscall->open.flags & O_ACCMODE) == O_WRONLY)) {
        return false;
    }

    u16 mode = file->metadata.mode;
    u16 kind = mode & S_IFMT;
    if (kind != 0 && kind != S_IFREG) {
        return false;
    }
    if ((mode & 0111) != 0) {
        return true;
    }

    u32 len = get_dentry_name_len(dentry);
    if (len == 0) {
        return true;
    }
    if (len < 3) {
        return false;
    }

    const char *name = get_dentry_name_ptr(dentry);
    if (name == NULL) {
        return true;
    }

    unsigned char tail[3] = {0};
    bpf_probe_read(tail, sizeof(tail), (void *)name + len - sizeof(tail));

    if ((tail[0] >= '0' && tail[0] <= '9') ||
        (tail[1] >= '0' && tail[1] <= '9') ||
        (tail[2] >= '0' && tail[2] <= '9')) {
        return true;
    }

    u32 t3 = TAIL3(tail[0], tail[1], tail[2]);
    switch (t3) {
    case TAIL3('.', 'p', 'y'):
    case TAIL3('p', 'y', 'c'):
    case TAIL3('p', 'y', 'o'):
    case TAIL3('.', 'p', 'l'):
    case TAIL3('.', 'p', 'm'):
    case TAIL3('.', 'r', 'b'):
    case TAIL3('.', 'j', 's'):
    case TAIL3('m', 'j', 's'):
    case TAIL3('c', 'j', 's'):
    case TAIL3('o', 'd', 'e'):
    case TAIL3('j', 'a', 'r'):
    case TAIL3('w', 'a', 'r'):
    case TAIL3('e', 'a', 'r'):
    case TAIL3('e', 'g', 'g'):
    case TAIL3('a', 's', 's'):
    case TAIL3('l', 'u', 'a'):
    case TAIL3('p', 'h', 'p'):
    case TAIL3('h', 'a', 'r'):
    case TAIL3('t', 'c', 'l'):
    case TAIL3('.', 's', 'h'):
    case TAIL3('e', 'a', 'm'):
    case TAIL3('d', 'l', 'l'):
    case TAIL3('a', 's', 'm'):
    case TAIL3('.', 'k', 'o'):
    case TAIL3('.', 'g', 'z'):
    case TAIL3('.', 'x', 'z'):
    case TAIL3('z', 's', 't'):
    case TAIL3('.', 's', 'o'):
        return true;
    default:
        return false;
    }
}

// approve_bind_connect_sample dedups bind/connect endpoints via the provided LRU map:
// first hit is sampled, later hits only emit a refresh heartbeat.
static enum SYSCALL_STATE __attribute__((always_inline)) approve_bind_connect_sample(
    void *samples,
    u64 event_type,
    u32 limiter_key,
    u64 enabled,
    u16 rate,
    u8 threshold,
    u64 syscall_pid_tgid,
    u16 family,
    u16 port,
    u16 protocol,
    u64 *addr,
    struct syscall_cache_t *syscall) {
    // Sampling only feeds v2 profiles.
    if (!enabled || !is_security_profile_v2_enabled()) {
        return DISCARDED;
    }

    if (family != AF_INET && family != AF_INET6) {
        return DISCARDED;
    }

    u32 pid = get_net_syscall_tgid(syscall_pid_tgid);
    if (IS_KERNEL_THREAD(pid) || is_cgroup_excluded_by_mask(pid, syscall_pid_tgid, EXCLUDED_CGROUP_HOST | EXCLUDED_CGROUP_PROFILE)) {
        return DISCARDED;
    }

    u64 sample_refresh_period_ns = 0;
    LOAD_CONSTANT("sample_refresh_period_ns", sample_refresh_period_ns);

    struct bind_connect_sample_key_t key;
    __builtin_memset(&key, 0, sizeof(key));
    key.pid = pid;
    key.family = family;
    key.port = port;
    key.protocol = protocol;
    key.addr[0] = addr[0];
    key.addr[1] = addr[1];

    monitor_event_sample_total(event_type);

    u64 now = bpf_ktime_get_ns();

    struct sample_entry_t *existing = bpf_map_lookup_elem(samples, &key);
    if (existing != NULL) {
        if (sample_entry_is_stale(existing, now)) {
            if (!sampling_admission_check(event_type, limiter_key, 0, rate, threshold)) {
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

    if (!sampling_admission_check(event_type, limiter_key, 0, rate, threshold)) {
        return DISCARDED;
    }

    struct sample_entry_t new_entry = {
        .cookie = gen_sample_cookie(),
        .last_refresh_ns = now,
    };
    if (bpf_map_update_elem(samples, &key, &new_entry, BPF_NOEXIST) < 0) {
        return DISCARDED;
    }

    if (syscall != NULL) {
        syscall->sample_cookie = new_entry.cookie;
    }

    monitor_event_sample_sampled(event_type);
    return SAMPLED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_connect_sample(struct syscall_cache_t *syscall) {
    u64 enabled = 0;
    LOAD_CONSTANT("event_sampling_connect_enabled", enabled);
    u64 rate = 0;
    LOAD_CONSTANT("event_sampling_connect_rate", rate);
    u64 threshold = 40;
    LOAD_CONSTANT("event_sampling_connect_threshold", threshold);

    return approve_bind_connect_sample(
        &connect_samples, EVENT_CONNECT, CONNECT_SAMPLE_LIMITER,
        enabled, rate, (u8)threshold,
        syscall->connect.pid_tgid, syscall->connect.family, syscall->connect.port,
        syscall->connect.protocol, syscall->connect.addr, syscall);
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_bind_sample(struct syscall_cache_t *syscall) {
    u64 enabled = 0;
    LOAD_CONSTANT("event_sampling_bind_enabled", enabled);
    u64 rate = 0;
    LOAD_CONSTANT("event_sampling_bind_rate", rate);
    u64 threshold = 60;
    LOAD_CONSTANT("event_sampling_bind_threshold", threshold);

    return approve_bind_connect_sample(
        &bind_samples, EVENT_BIND, BIND_SAMPLE_LIMITER,
        enabled, rate, (u8)threshold,
        syscall->bind.pid_tgid, syscall->bind.family, syscall->bind.port,
        syscall->bind.protocol, syscall->bind.addr, syscall);
}

// The *_approvers functions return the state of the first approver approving the event: the auid approver, the only
// one returning ACCEPTED, comes first so that an event it approves bypasses the discarders whatever else approves it,
// then the others from the cheapest to the most costly, approve_by_basename last.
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

static int __attribute__((always_inline)) is_basename_in_map(struct basename_t *basename, u64 event_type) {
    struct event_mask_filter_t *filter = bpf_map_lookup_elem(&basename_approvers, basename);
    return filter && filter->event_mask & (1 << (event_type - 1));
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_by_basename(struct dentry *dentry, u64 event_type) {
    struct basename_t basename = {
        .type = LEAF_BASENAME,
    };
    get_dentry_name(dentry, basename.value, sizeof(basename.value));

    if (is_basename_in_map(&basename, event_type)) {
        monitor_event_approved(event_type, BASENAME_APPROVER_TYPE);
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

    if (is_basename_in_map(&affix, event_type)) {
        monitor_event_approved(event_type, BASENAME_APPROVER_TYPE);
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

        if (is_basename_in_map(&affix, event_type)) {
            monitor_event_approved(event_type, BASENAME_APPROVER_TYPE);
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
        if (is_basename_in_map(&parent_basename, event_type)) {
            monitor_event_approved(event_type, BASENAME_APPROVER_TYPE);
            return APPROVED;
        }
    }

    return DISCARDED;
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
    enum SYSCALL_STATE state = approve_by_auid(syscall, EVENT_CHMOD);
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->setattr.dentry, EVENT_CHMOD);
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) chown_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_auid(syscall, EVENT_CHOWN);
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->setattr.dentry, EVENT_CHOWN);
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
    enum SYSCALL_STATE state = approve_mmap_by_protection_flags(syscall);
    if (state == DISCARDED) {
        state = approve_mmap_by_flags(syscall);
    }
    if (state == DISCARDED && syscall->mmap.dentry != NULL) {
        state = approve_by_basename(syscall->mmap.dentry, EVENT_MMAP);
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
    enum SYSCALL_STATE state = approve_by_auid(syscall, EVENT_MKDIR);
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->mkdir.dentry, EVENT_MKDIR);
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) chdir_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_auid(syscall, EVENT_CHDIR);
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->chdir.dentry, EVENT_CHDIR);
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

    u64 syscall_pid_tgid = syscall != NULL ? syscall->open.pid_tgid : 0;
    u32 pid = get_net_syscall_tgid(syscall_pid_tgid);

    // ignore kworkers
    if (IS_KERNEL_THREAD(pid)) {
        return DISCARDED;
    }

    // Discard sampled open events from procfs, sysfs, cgroupfs, or devpts
    if (is_procfs(dentry) || is_sysfs(dentry) || is_cgroupfs(dentry) || is_cgroup2fs(dentry) || is_devpts(dentry)) {
        return DISCARDED;
    }

    u8 sample_mode = open_sample_mode(pid, syscall_pid_tgid);
    if (sample_mode == OPEN_SAMPLE_SKIP) {
        return DISCARDED;
    }
    if (sample_mode == OPEN_SAMPLE_SBOM_ONLY && !is_sbom_open_candidate(dentry, file, syscall)) {
        return DISCARDED;
    }

    struct path_key_t *process_path_key = bpf_map_lookup_elem(&pid_path_keys, &pid);
    if (process_path_key == NULL) {
        return DISCARDED;
    }

    monitor_event_sample_total(EVENT_OPEN);

    struct process_path_key_t key = {
        .process_path_key = *process_path_key,
        .file_path_key = file->path_key,
    };
    if (syscall_pid_tgid != 0 && syscall_pid_tgid != bpf_get_current_pid_tgid()) {
        key.ppid = pid;
        key.padding = 1;
        struct proc_cache_t *pc = get_proc_cache(pid);
        if (pc != NULL) {
            __builtin_memcpy(&key.comm, &pc->entry.comm, sizeof(key.comm));
        }
    } else {
        key.ppid = get_current_ppid();
        bpf_get_current_comm(&key.comm, sizeof(key.comm));
    }

    u64 now = bpf_ktime_get_ns();

    struct sample_entry_t *existing = bpf_map_lookup_elem(&open_samples, &key);
    if (existing != NULL && !sample_entry_is_stale(existing, now)) {
        if (sample_refresh_period_ns > 0 && syscall != NULL &&
            (now - existing->last_refresh_ns) >= sample_refresh_period_ns) {
            existing->last_refresh_ns = now;
            syscall->sample_cookie = existing->cookie;
            syscall->resolver.flags |= SAMPLE_REFRESH_NEEDED;
        }
        return DISCARDED;
    }

    u64 update_flags = existing != NULL ? BPF_ANY : BPF_NOEXIST;
    if (!sampling_admission_check(EVENT_OPEN, OPEN_SAMPLE_LIMITER, pid, event_sampling_open_rate, (u8)event_sampling_open_threshold)) {
        return DISCARDED;
    }

    struct sample_entry_t new_entry = {
        .cookie = gen_sample_cookie(),
        .last_refresh_ns = now,
    };
    if (bpf_map_update_elem(&open_samples, &key, &new_entry, update_flags) < 0) {
        return DISCARDED;
    }

    if (syscall != NULL) {
        syscall->sample_cookie = new_entry.cookie;
    }

    monitor_event_sample_sampled(EVENT_OPEN);

    return SAMPLED;
}


static __always_inline enum SYSCALL_STATE open_rule_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_auid(syscall, EVENT_OPEN);
    if (state == DISCARDED) {
        state = approve_by_in_upper_layer(EVENT_OPEN, &syscall->open.file);
    }
    if (state == DISCARDED) {
        state = approve_open_by_flags(syscall);
    }
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->open.dentry, EVENT_OPEN);
    }
    return state;
}

static __always_inline enum SYSCALL_STATE rename_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_auid(syscall, EVENT_RENAME);
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->rename.src_dentry, EVENT_RENAME);
    }
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->rename.target_dentry, EVENT_RENAME);
    }

    return state;
}

static __always_inline enum SYSCALL_STATE rmdir_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_auid(syscall, EVENT_RMDIR);
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->rmdir.dentry, EVENT_RMDIR);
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
    enum SYSCALL_STATE state = approve_splice_by_exit_flags(syscall);
    if (state == DISCARDED) {
        state = approve_splice_by_entry_flags(syscall);
    }
    if (state == DISCARDED && syscall->splice.dentry != NULL) {
        state = approve_by_basename(syscall->splice.dentry, EVENT_SPLICE);
    }

    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) unlink_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_auid(syscall, EVENT_UNLINK);
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->unlink.dentry, EVENT_UNLINK);
    }
    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) utime_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_auid(syscall, EVENT_UTIME);
    if (state == DISCARDED) {
        state = approve_by_basename(syscall->setattr.dentry, EVENT_UTIME);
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

static enum SYSCALL_STATE __attribute__((always_inline)) approve_by_port(void *port_approvers, u64 event_type, u16 family, u16 be_port) {
    if (family != AF_INET && family != AF_INET6) {
        return DISCARDED;
    }

    u16 port = ntohs(be_port);
    if (port == 0) {
        return DISCARDED;
    }

    u8 *approved = bpf_map_lookup_elem(port_approvers, &port);
    if (approved && *approved) {
        monitor_event_approved(event_type, FLAG_APPROVER_TYPE);
        return APPROVED;
    }

    return DISCARDED;
}

static enum SYSCALL_STATE __attribute__((always_inline)) approve_by_net_addr(void *family_approvers, void *port_approvers, u64 event_type, u16 family, u16 be_port) {
    u32 key = 0;
    struct u64_flags_filter_t *filter = bpf_map_lookup_elem(family_approvers, &key);
    enum SYSCALL_STATE state = flag_approver(filter, event_type, family);
    if (state == DISCARDED) {
        state = approve_by_port(port_approvers, event_type, family, be_port);
    }
    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) connect_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_net_addr(&connect_addr_family_approvers, &connect_port_approvers, syscall->type, syscall->connect.family, syscall->connect.port);
    if (state == DISCARDED && (syscall->retval == 0 || syscall->retval == -EINPROGRESS || syscall->retval == -EAGAIN)) {
        return approve_connect_sample(syscall);
    }
    return state;
}

static enum SYSCALL_STATE __attribute__((always_inline)) bind_approvers(struct syscall_cache_t *syscall) {
    enum SYSCALL_STATE state = approve_by_net_addr(&bind_addr_family_approvers, &bind_port_approvers, syscall->type, syscall->bind.family, syscall->bind.port);
    // Only sample successful binds: profiles drop failed ones, so a failure would take the
    // bind_samples entry and suppress a later successful bind to the same endpoint.
    if (state == DISCARDED && syscall->retval == 0) {
        return approve_bind_sample(syscall);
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

static enum SYSCALL_STATE __attribute__((always_inline)) approve_syscall_with_tgid(u32 tgid, struct syscall_cache_t *syscall, enum SYSCALL_STATE (*check_approvers)(struct syscall_cache_t *syscall)) {
    if (syscall->policy.mode != DENY) {
        monitor_event_approved(syscall->type, POLICY_APPROVER_TYPE);
        return syscall->state = APPROVED;
    }

    syscall->state = check_approvers(syscall);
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

static enum SYSCALL_STATE __attribute__((always_inline)) approve_syscall(struct syscall_cache_t *syscall, enum SYSCALL_STATE (*check_approvers)(struct syscall_cache_t *syscall)) {
    u32 tgid = bpf_get_current_pid_tgid() >> 32;
    return approve_syscall_with_tgid(tgid, syscall, check_approvers);
}

static __always_inline enum SYSCALL_STATE approve_open_syscall(struct syscall_cache_t *syscall) {
    u32 tgid = bpf_get_current_pid_tgid() >> 32;
    u8 need_sample = 0;

    if (syscall->policy.mode != DENY) {
        monitor_event_approved(syscall->type, POLICY_APPROVER_TYPE);
        syscall->state = APPROVED;
        need_sample = (syscall->policy.mode == ACCEPT);
    } else {
        syscall->state = open_rule_approvers(syscall);
        need_sample = (syscall->state == DISCARDED);
    }

    if (need_sample && approve_open_sample(syscall->open.dentry, &syscall->open.file, syscall) == SAMPLED) {
        if (syscall->policy.mode == ACCEPT) {
            syscall->resolver.flags |= RESOLVER_FLAG_SAMPLED;
        } else {
            syscall->state = SAMPLED;
        }
    }

    if (syscall->policy.mode != DENY) {
        return syscall->state;
    }

    if (syscall->state == DISCARDED) {
        monitor_event_rejected(syscall->type);
    }

    u64 *cookie = bpf_map_lookup_elem(&traced_pids, &tgid);
    if (cookie != NULL) {
        u64 now = bpf_ktime_get_ns();
        struct activity_dump_config *config = lookup_or_delete_traced_pid(tgid, now, cookie);
        if (config != NULL) {
            if (mask_has_event(config->event_mask, syscall->type) && activity_dump_rate_limiter_allow(config->events_rate, *cookie, now, 0)) {
                if (syscall->state == DISCARDED) {
                    syscall->resolver.flags |= RESOLVER_FLAG_SAVED_BY_ACTIVITY_DUMP;
                }
                syscall->state = ACCEPTED;
            }
        }
    }

    if (syscall->state == SAMPLED) {
        syscall->resolver.flags |= RESOLVER_FLAG_SAVED_BY_ACTIVITY_DUMP;
        syscall->state = ACCEPTED;
    }

    return syscall->state;
}

#endif
