#ifndef _HOOKS_CAPS_H_
#define _HOOKS_CAPS_H_

// Since kernel 6.13, override_creds/revert_creds are static inline and can no longer be hooked to
// track whether we are running under temporarily overridden credentials. On such kernels (which
// always ship BTF) we detect it directly: override_creds only swaps current->cred and leaves
// current->real_cred untouched, so cred != real_cred exactly while an override is in effect
// (commit_creds sets both, so they are otherwise equal). This requires the task_struct cred/real_cred
// offsets, without which capabilities monitoring is disabled from userspace.
static __attribute__((always_inline)) int is_in_creds_override() {
    u64 cred_offset = get_task_struct_cred_offset();
    u64 real_cred_offset = get_task_struct_real_cred_offset();
    if (cred_offset == 0 || real_cred_offset == 0) {
        return 0;
    }

    void *task = (void *)bpf_get_current_task();

    void *cred = NULL;
    bpf_probe_read(&cred, sizeof(cred), (char *)task + cred_offset);

    void *real_cred = NULL;
    bpf_probe_read(&real_cred, sizeof(real_cred), (char *)task + real_cred_offset);

    return cred != real_cred;
}

static __attribute__((always_inline)) int is_current_task_cred(void *cred) {
    u64 cred_offset = get_task_struct_cred_offset();
    if (cred_offset == 0) {
        return 1;
    }

    void *task = (void *)bpf_get_current_task();

    void *current_cred = NULL;
    bpf_probe_read(&current_cred, sizeof(current_cred), (char *)task + cred_offset);

    return cred == current_cred;
}

// On kernels < 6.13, override_creds/revert_creds are still out-of-line and hookable. They maintain a
// per-thread depth counter so that capability checks made under overridden credentials are skipped.
HOOK_ENTRY("override_creds")
int hook_override_creds(ctx_t *ctx) {
    u64 tgid_tid = bpf_get_current_pid_tgid();
    u32 tid = (u32)tgid_tid;

    struct capabilities_context_t *cap_context = get_capabilities_context(tid);
    if (!cap_context) {
        struct capabilities_context_t new_context = {
            .cap_as_mask = 0, // No capabilities checked yet
            .override_creds_depth = 1, // We are entering an override_creds context
        };
        new_capabilities_context(tid, &new_context);
    } else {
        cap_context->override_creds_depth++;
    }

    return 0;
}

HOOK_ENTRY("revert_creds")
int hook_revert_creds(ctx_t *ctx) {
    u64 tgid_tid = bpf_get_current_pid_tgid();
    u32 tid = (u32)tgid_tid;

    struct capabilities_context_t *cap_context = get_capabilities_context(tid);
    if (!cap_context) {
        // unexpected but we handle it gracefully
        return 0;
    }

    if (cap_context->override_creds_depth > 0) {
        cap_context->override_creds_depth--;
        if (cap_context->override_creds_depth == 0) {
            // If we reached zero, we can remove the context
            delete_capabilities_context(tid);
        }
    }

    return 0;
}

// capable() is ns_capable(&init_user_ns, cap) and netlink_capable() reaches the same check through
// a netlink wrapper: both check for the capability in the initial user namespace (init_user_ns).
// Nothing in the arguments of security_capable() tells apart a check against init_user_ns from a check aimed at the
// user namespace of the task, so we have to rely on these two hooks to make that distinction.
static __attribute__((always_inline)) int collect_host_userns_cap(u64 cap) {
    if (cap >= 64) { // a shift past the mask width would collect a meaningless capability
        return 0;
    }

    u64 tgid_tid = bpf_get_current_pid_tgid();
    u32 tid = (u32)tgid_tid;

    struct capabilities_context_t *cap_context = get_capabilities_context(tid);
    if (cap_context) {
        cap_context->host_userns_cap_as_mask = 1ULL << cap;
    } else {
        struct capabilities_context_t new_context = {
            .host_userns_cap_as_mask = 1ULL << cap,
        };
        new_capabilities_context(tid, &new_context);
    }

    return 0;
}

HOOK_ENTRY("capable")
int hook_capable(ctx_t *ctx) {
    return collect_host_userns_cap(CTX_PARM1(ctx));
}

HOOK_ENTRY("netlink_capable")
int hook_netlink_capable(ctx_t *ctx) {
    return collect_host_userns_cap(CTX_PARM2(ctx));
}

#ifndef CAP_OPT_NOAUDIT
#define CAP_OPT_NOAUDIT (1 << 1)
#endif

// get_or_create_capabilities_usage returns the capabilities usage entry of the process. The threads of a process share
// it: a thread that loses the race to create it merges its capabilities into the entry of the winner. A new entry
// isn't dirty, so the ticker can't send it before the caller sets its first capability.
static __attribute__((always_inline)) struct capabilities_usage_entry_t *get_or_create_capabilities_usage(struct capabilities_usage_key_t *key) {
    struct capabilities_usage_entry_t *entry = bpf_map_lookup_elem(&capabilities_usage, key);
    if (entry) {
        return entry;
    }

    struct capabilities_usage_entry_t new_entry = {0};
    bpf_map_update_elem(&capabilities_usage, key, &new_entry, BPF_NOEXIST);
    return bpf_map_lookup_elem(&capabilities_usage, key);
}

static __attribute__((always_inline)) void record_attempted_cap(struct capabilities_usage_key_t *key, u64 cap_as_mask, u64 host_userns_cap_as_mask) {
    struct capabilities_usage_entry_t *entry = get_or_create_capabilities_usage(key);
    if (!entry) {
        return;
    }

    // a successful CAP_OPT_NOAUDIT check only sets used, which send_capabilities_usage_event reports as attempted
    // too: such a capability is already part of the attempted capabilities sent, so checking it again isn't new
    u64 attempted = entry->usage.attempted | entry->usage.used;
    u64 attempted_host_userns = entry->usage.attempted_host_userns | entry->usage.used_host_userns;
    int is_new = (attempted & cap_as_mask) == 0 || (host_userns_cap_as_mask && (attempted_host_userns & cap_as_mask) == 0);
    entry->usage.attempted |= cap_as_mask; // Mark the capability as checked
    if (host_userns_cap_as_mask) {
        // skip the write otherwise: storing back a stale mask could drop a bit set by another thread
        entry->usage.attempted_host_userns |= host_userns_cap_as_mask;
    }
    update_dirty(entry, is_new);
}

static __attribute__((always_inline)) void record_used_cap(struct capabilities_usage_entry_t *entry, u64 cap_as_mask, u64 host_userns_check) {
    int is_new = (entry->usage.used & cap_as_mask) == 0 || (host_userns_check && (entry->usage.used_host_userns & cap_as_mask) == 0);
    entry->usage.used |= cap_as_mask;
    if (host_userns_check) {
        entry->usage.used_host_userns |= cap_as_mask;
    }
    update_dirty(entry, is_new);
}

HOOK_ENTRY("security_capable")
int hook_security_capable(ctx_t *ctx) {
    u64 tgid_tid = bpf_get_current_pid_tgid();
    u32 tid = (u32)tgid_tid;
    struct capabilities_context_t *cap_context = get_capabilities_context(tid);

    // clear before any early return: this program can be skipped while the return still runs, and a
    // collected capability left behind would be attributed to the next check of that capability
    u64 collected_host_userns_cap = 0;
    if (cap_context) {
        cap_context->cap_as_mask = 0;
        collected_host_userns_cap = cap_context->host_userns_cap_as_mask;
        cap_context->host_userns_cap_as_mask = 0;
    }

    if (is_in_creds_override() || (cap_context && cap_context->override_creds_depth != 0)) {
        // do not track capabilities checked under temporarily overridden credentials
        return 0;
    }

    // security_capable() can be called for credentials that are not the current task's: another
    // task's real_cred, a file's f_cred, a tracer
    if (!is_current_task_cred((void *)CTX_PARM1(ctx))) {
        // netlink_capable() checks the socket opener's f_cred before the current task's credentials:
        // keep what was collected for that second check
        if (cap_context) {
            cap_context->host_userns_cap_as_mask = collected_host_userns_cap;
        }
        return 0;
    }

    u64 cap = CTX_PARM3(ctx); // The capability being checked
    if (cap >= 64) { // a shift past the mask width would collect a meaningless capability
        return 0;
    }

    // capabilities are a per-thread attribute, but as our process model is process-based we use
    // the tgid to aggregate capabilities usage per process.
    u32 tgid = tgid_tid >> 32;
    struct pid_cache_t *pid_entry = get_pid_cache(tgid);
    if (!pid_entry) {
        return 0;
    }

    // Check if the process has a cookie set, if not, we cannot track capabilities
    if (!pid_entry->cookie) {
        return 0;
    }

    // Create a key for the capabilities usage map
    struct capabilities_usage_key_t key = {
        .cookie = pid_entry->cookie,
        .tgid = tgid,
    };

    // we can use a bitmask here because CAP_LAST_CAP is less than 64
    u64 cap_as_mask = 1ULL << cap;

    // merge what collect_host_userns_cap collected for this call: anything collected for a different
    // capability belongs to a call we never saw the entry, so better drop it
    u64 host_userns_cap_as_mask = 0;
    if (collected_host_userns_cap == cap_as_mask) {
        host_userns_cap_as_mask = cap_as_mask;
    }

    // the kernel makes CAP_OPT_NOAUDIT checks speculatively, expecting that they may fail without the operation
    // failing (fallback paths, opportunistic checks), so they are only recorded once they succeed, from the return hook
    u64 noaudit_check = (CTX_PARM4(ctx) & CAP_OPT_NOAUDIT) != 0;

    if (!noaudit_check) {
        record_attempted_cap(&key, cap_as_mask, host_userns_cap_as_mask);
    }

    if (cap_context) {
        cap_context->cap_as_mask = cap_as_mask;
        cap_context->host_userns_check = host_userns_cap_as_mask;
        cap_context->noaudit_check = noaudit_check;
    } else {
        // If no context exists, we create a new one
        struct capabilities_context_t new_context = {
            .cap_as_mask = cap_as_mask,
            .host_userns_check = host_userns_cap_as_mask,
            .noaudit_check = noaudit_check,
        };
        new_capabilities_context(tid, &new_context);
    }

    return 0;
}

HOOK_EXIT("security_capable")
int rethook_security_capable(ctx_t *ctx) {
    u64 tgid_tid = bpf_get_current_pid_tgid();
    u32 tid = (u32)tgid_tid;
    struct capabilities_context_t *cap_context = get_capabilities_context(tid);
    if (!cap_context) {
        // unexpected, we should have a context at this point since we created one in hook_security_capable
        return 0;
    }

    u64 cap_as_mask = cap_context->cap_as_mask; // The capability being checked as a bitmask
    u64 override_creds_depth = cap_context->override_creds_depth;
    u64 host_userns_check = cap_context->host_userns_check;
    u64 noaudit_check = cap_context->noaudit_check;
    int retval = CTX_PARMRET(ctx); // The return value of the capability check, (0 for success, !0 for failure)

    // the entry only keeps a collected capability pending for the socket opener check of netlink_capable():
    // if that check failed, __netlink_ns_capable() short-circuits and never checks the current task's credentials
    // so we need to clear host_userns_cap_as_mask here.
    if (retval != 0) {
        cap_context->host_userns_cap_as_mask = 0;
    }

    // a pending capability has to outlive this call, for the check against the current task's credentials
    if (override_creds_depth == 0 && cap_context->host_userns_cap_as_mask == 0) {
        // delete the context now to prevent a previous cap from being picked up by an another call to security_capable
        delete_capabilities_context(tid);
    } else {
        // reset the caps in case of override_creds or a pending host_userns cap
        cap_context->cap_as_mask = 0;
        cap_context->host_userns_check = 0;
        cap_context->noaudit_check = 0;
        // the depth counter has to outlive the call
    }

    if (!cap_as_mask || override_creds_depth != 0 || is_in_creds_override()) {
        return 0;
    }

    if (retval != 0) { // If the capability check was not successful, we do not need to update the used capabilities set
        return 0;
    }

    u32 tgid = tgid_tid >> 32;
    struct pid_cache_t *pid_entry = get_pid_cache(tgid);
    if (!pid_entry) {
        return 0;
    }

    // Check if the process has a cookie set, if not, we cannot track capabilities
    if (!pid_entry->cookie) {
        return 0;
    }

    // Create a key for the capabilities usage map
    struct capabilities_usage_key_t key = {
        .cookie = pid_entry->cookie,
        .tgid = tgid,
    };

    // a successful CAP_OPT_NOAUDIT check is only recorded as used: hook_security_capable skipped it, and
    // send_capabilities_usage_event reports the capabilities used as attempted too
    struct capabilities_usage_entry_t *entry = noaudit_check ? get_or_create_capabilities_usage(&key) : bpf_map_lookup_elem(&capabilities_usage, &key);
    if (!entry) {
        // unexpected for an audited check, as hook_security_capable created the entry
        return 0;
    }

    record_used_cap(entry, cap_as_mask, host_userns_check);

    return 0;
}

struct callback_context_t {
    struct bpf_perf_event_data *ctx;
};

static long for_each_capabilities_usage_cb(struct bpf_map *map, const void *k, void *value, void *callback_ctx) {
    struct capabilities_usage_key_t *key = (struct capabilities_usage_key_t *)k;
    struct capabilities_usage_entry_t *entry = (struct capabilities_usage_entry_t *)value;
    struct bpf_perf_event_data *ctx = ((struct callback_context_t *)callback_ctx)->ctx;

    if (!period_reached_or_new_entry(entry, bpf_ktime_get_ns())) {
        return 0;
    }

    send_capabilities_usage_event(ctx, key, entry);

    return 0;
}

SEC("perf_event/cpu_clock")
int capabilities_usage_ticker(struct bpf_perf_event_data *ctx) {
    // we want a single core to trigger capabilities usage events
    if (bpf_get_smp_processor_id() > 0) {
        return 0;
    }

    struct callback_context_t callback_ctx = {
        .ctx = ctx,
    };

    bpf_for_each_map_elem(&capabilities_usage, &for_each_capabilities_usage_cb, &callback_ctx, 0);

    return 0;
};

#endif /* _HOOKS_CAPS_H_ */
