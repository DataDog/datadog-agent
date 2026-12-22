#ifndef _HOOKS_SECCOMP_H_
#define _HOOKS_SECCOMP_H_

#include "helpers/syscall_usage.h"

// The seccomp filters of a task run before the raw_syscalls/sys_enter tracepoint, so a syscall that they
// prevent from running never reaches sys_enter_syscall_usage. __seccomp_filter() runs them and returns -1
// when the syscall must be skipped: errno, trap, kill, user notification, or trace without a tracer.
// Its first argument is the syscall number on every kernel version.
//
// These hooks run for every syscall of a task with a seccomp filter, so they stay as light as possible:
// the syscalls allowed by the filters return right away, and a blocked syscall already recorded during
// the current period costs a single syscall_usage lookup.

#ifdef USE_FENTRY

// fexit programs read the arguments along with the return value: no entry hook is needed
HOOK_EXIT("__seccomp_filter")
int rethook_seccomp_filter(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) != -1) {
        return 0;
    }

    record_blocked_syscall_usage(bpf_get_current_pid_tgid() >> 32, (int)CTX_PARM1(ctx));
    return 0;
}

#else

// kretprobes don't have access to the arguments, so the entry hook keeps the syscall number in a per-CPU
// slot for the return hook. The filters run without sleeping, except for user notifications: a thread
// that waits for its supervisor can find its slot reused by another thread, or resume on another CPU.
// The tid check then drops the syscall rather than recording the wrong one.
HOOK_ENTRY("__seccomp_filter")
int hook_seccomp_filter(ctx_t *ctx) {
    u32 key = 0;
    struct seccomp_filter_syscall_t *slot = bpf_map_lookup_elem(&seccomp_filter_syscall, &key);
    if (slot == NULL) {
        return 0;
    }

    slot->tid = (u32)bpf_get_current_pid_tgid();
    slot->syscall_id = (u32)CTX_PARM1(ctx);
    return 0;
}

HOOK_EXIT("__seccomp_filter")
int rethook_seccomp_filter(ctx_t *ctx) {
    u32 key = 0;
    struct seccomp_filter_syscall_t *slot = bpf_map_lookup_elem(&seccomp_filter_syscall, &key);
    if (slot == NULL) {
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    if (slot->tid != (u32)pid_tgid) {
        return 0;
    }
    // a missed entry hook must not attribute a later return to this syscall
    slot->tid = 0;

    if ((int)CTX_PARMRET(ctx) != -1) {
        return 0;
    }

    record_blocked_syscall_usage(pid_tgid >> 32, (int)slot->syscall_id);
    return 0;
}

#endif /* USE_FENTRY */

#endif /* _HOOKS_SECCOMP_H_ */
