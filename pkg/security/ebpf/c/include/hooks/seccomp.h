#ifndef _HOOKS_SECCOMP_H_
#define _HOOKS_SECCOMP_H_

#include "helpers/syscall_usage.h"

// The seccomp filters of a task run before the raw_syscalls/sys_enter tracepoint, so a syscall that they
// prevent from running never reaches sys_enter_syscall_usage. __seccomp_filter() runs them and returns -1
// when the syscall must be skipped: errno, trap, kill, user notification, or trace without a tracer.
// Its first argument is the syscall number on every kernel version, but kretprobes don't have access to
// the arguments, so the entry hook keeps it for the return hook.
HOOK_ENTRY("__seccomp_filter")
int hook_seccomp_filter(ctx_t *ctx) {
    u32 tid = (u32)bpf_get_current_pid_tgid();
    u32 syscall_id = (u32)CTX_PARM1(ctx);
    bpf_map_update_elem(&seccomp_filter_syscalls, &tid, &syscall_id, BPF_ANY);
    return 0;
}

HOOK_EXIT("__seccomp_filter")
int rethook_seccomp_filter(ctx_t *ctx) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    u32 tid = (u32)pid_tgid;

    u32 *syscall_id = bpf_map_lookup_elem(&seccomp_filter_syscalls, &tid);
    if (syscall_id == NULL) {
        return 0;
    }
    long id = *syscall_id;
    bpf_map_delete_elem(&seccomp_filter_syscalls, &tid);

    if ((int)CTX_PARMRET(ctx) != -1) {
        return 0;
    }

    record_blocked_syscall_usage(pid_tgid >> 32, id);
    return 0;
}

#endif /* _HOOKS_SECCOMP_H_ */
