#ifndef _HOOKS_CONNECT_H_
#define _HOOKS_CONNECT_H_

#include "constants/offsets/netns.h"
#include "constants/syscall_macro.h"
#include "helpers/approvers.h"
#include "helpers/discarders.h"
#include "helpers/span_fill.h"
#include "hooks/network/flow.h"

static __always_inline int sys_connect(void *ctx, u64 pid_tgid) {
    struct policy_t policy = fetch_policy(EVENT_CONNECT);
    struct syscall_cache_t syscall = {
        .policy = policy,
        .type = EVENT_CONNECT,
        .async = pid_tgid ? 1: 0,
        .connect = {
            .pid_tgid = pid_tgid,
        }
    };
    cache_syscall_update_cgroup(ctx, &syscall);
    return 0;
}

HOOK_SYSCALL_ENTRY3(connect, int, socket, struct sockaddr *, addr, unsigned int, addr_len) {
    if (!addr) {
        return 0;
    }

    return sys_connect(ctx, 0);
}

static __always_inline int sys_connect_ret_impl(void *ctx, int retval, enum TAIL_CALL_PROG_TYPE prog_type) {
    struct syscall_cache_t *syscall = peek_syscall(EVENT_CONNECT);
    if (!syscall) {
        return 0;
    }

    // Handled errors (EACCES, EPERM, or any error when capture_all_errors is enabled) are kept for
    // rule evaluation, while connect_approvers only samples connects with retval 0, -EINPROGRESS, or -EAGAIN.
    // EAGAIN may be returned on Fedora 37 (kernel 6.0.7-301.fc37.x86_64).
    if (IS_UNHANDLED_ERROR(retval) && retval != -EINPROGRESS && retval != -EAGAIN) {
        goto pop_and_exit;
    }

    syscall->retval = retval;
    approve_syscall_with_tgid(get_connect_tgid(syscall), syscall, connect_approvers);

    register_connecting_flow(syscall->connect.sk, syscall->connect.pid_tgid ? syscall->connect.pid_tgid : bpf_get_current_pid_tgid());

    // these probes are also loaded with the network probes, only send the event when a rule asks for it
    if (!is_event_enabled(EVENT_CONNECT)) {
        goto pop_and_exit;
    }

    // emit a sample refresh if the dedup map flagged one
    if (syscall->state == DISCARDED && (syscall->resolver.flags & SAMPLE_REFRESH_NEEDED)) {
        struct sample_refresh_event_t ev = {};
        ev.cookie = syscall->sample_cookie;
        send_event(ctx, EVENT_SAMPLE_REFRESH, ev);
    }

    if (syscall->state == DISCARDED) {
        goto pop_and_exit;
    }

    /* pre-fill the event */
    struct connect_event_t *event = SPAN_FILL_EVENT(struct connect_event_t, EVENT_CONNECT);
    if (!event) {
        goto pop_and_exit;
    }
    event->syscall.retval = retval;
    event->addr[0] = syscall->connect.addr[0];
    event->addr[1] = syscall->connect.addr[1];
    event->family = syscall->connect.family;
    event->port = syscall->connect.port;
    event->protocol = syscall->connect.protocol;
    event->event.flags = (syscall->resolver.flags & RESOLVER_FLAG_SAVED_BY_ACTIVITY_DUMP ? (EVENT_FLAGS_SAVED_BY_AD | EVENT_FLAGS_ACTIVITY_DUMP_SAMPLE) : 0);
    event->sample_cookie = syscall->sample_cookie;

    struct proc_cache_t *entry;
    if (syscall->connect.pid_tgid != 0) {
        entry = fill_process_context_with_pid_tgid(&event->process, syscall->connect.pid_tgid);
    } else {
        entry = fill_process_context(&event->process);
    }

    pop_syscall(EVENT_CONNECT);
    fill_cgroup_context(entry, &event->cgroup);

    // v1: check if this PID is traced by an activity dump
    struct activity_dump_config *config = lookup_or_delete_traced_pid(event->process.pid, bpf_ktime_get_ns(), NULL);
    if (config) {
        if (mask_has_event(config->event_mask, EVENT_CONNECT)) {
            event->event.flags |= EVENT_FLAGS_ACTIVITY_DUMP_SAMPLE;
        }
    }

    span_fill_tail_call(ctx, prog_type);

pop_and_exit:
    pop_syscall(EVENT_CONNECT);
    return 0;
}

static __always_inline int sys_connect_ret(void *ctx, int retval) {
    return sys_connect_ret_impl(ctx, retval, KPROBE_OR_FENTRY_TYPE);
}

HOOK_SYSCALL_EXIT(connect) {
    int retval = SYSCALL_PARMRET(ctx);
    return sys_connect_ret(ctx, retval);
}

HOOK_ENTRY("security_socket_connect")
int hook_security_socket_connect(ctx_t *ctx) {
    struct socket *sock = (struct socket *)CTX_PARM1(ctx);
    struct sockaddr *address = (struct sockaddr *)CTX_PARM2(ctx);

    // fill syscall_cache if necessary
    struct syscall_cache_t *syscall = peek_syscall(EVENT_CONNECT);
    if (!syscall) {
        return 0;
    }

    // Extract IP and port from the sockaddr structure
    bpf_probe_read(&syscall->connect.family, sizeof(syscall->connect.family), &address->sa_family);

    if (syscall->connect.family == AF_INET) {
        struct sockaddr_in *addr_in = (struct sockaddr_in *)address;
        bpf_probe_read(&syscall->connect.port, sizeof(addr_in->sin_port), &addr_in->sin_port);
        bpf_probe_read(&syscall->connect.addr, sizeof(addr_in->sin_addr.s_addr), &addr_in->sin_addr.s_addr);
    } else if (syscall->connect.family == AF_INET6) {
        struct sockaddr_in6 *addr_in6 = (struct sockaddr_in6 *)address;
        bpf_probe_read(&syscall->connect.port, sizeof(addr_in6->sin6_port), &addr_in6->sin6_port);
        bpf_probe_read(&syscall->connect.addr, sizeof(u64) * 2, (char *)addr_in6 + offsetof(struct sockaddr_in6, sin6_addr));
    }

    struct sock *sk = get_sock_from_socket(sock);
    syscall->connect.protocol = get_protocol_from_sock(sk);
    syscall->connect.sk = sk;
    return 0;
}

TAIL_CALL_TRACEPOINT_FNC(handle_sys_connect_exit, struct tracepoint_raw_syscalls_sys_exit_t *args) {
    return sys_connect_ret_impl(args, args->ret, TRACEPOINT_TYPE);
}

HOOK_ENTRY("io_connect")
int hook_io_connect(ctx_t *ctx) {
    void *raw_req = (void *)CTX_PARM1(ctx);
    u64 pid_tgid = get_pid_tgid_from_iouring(raw_req);
    return sys_connect(ctx, pid_tgid);
}

HOOK_EXIT("io_connect")
int rethook_io_connect(ctx_t *ctx) {
    return sys_connect_ret(ctx, CTX_PARMRET(ctx));
}

#endif /* _CONNECT_H_ */
