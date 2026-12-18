#include "ktypes.h"
#ifndef COMPILE_CORE
#include "kconfig.h"
#endif
#include "bpf_telemetry.h"
#include "bpf_builtins.h"
#include "bpf_tracing.h"
#include "bpf_endian.h"
#include "bpf_metadata.h"
#include "bpf_bypass.h"

#ifdef COMPILE_PREBUILT
#include "prebuilt/offsets.h"
#endif
#include "skb.h"
#include "tracer/bind.h"
#include "tracer/events.h"
#include "tracer/maps.h"
#include "tracer/port.h"
#include "tracer/tcp_recv.h"
#include "protocols/classification/protocol-classification.h"
#include "pid_tgid.h"

#include "protocols/tls/tls-certs.h"

#ifdef COMPILE_RUNTIME
#include <net/tcp.h> // struct tcp_skb_cb
#endif

SEC("socket/classifier_entry")
int socket__classifier_entry(struct __sk_buff *skb) {
    protocol_classifier_entrypoint(skb);
    return 0;
}

SEC("socket/classifier_tls_handshake_client")
int socket__classifier_tls_handshake_client(struct __sk_buff *skb) {
    protocol_classifier_entrypoint_tls_handshake_client(skb);
    return 0;
}

SEC("socket/classifier_tls_handshake_server")
int socket__classifier_tls_handshake_server(struct __sk_buff *skb) {
    protocol_classifier_entrypoint_tls_handshake_server(skb);
    return 0;
}

SEC("socket/classifier_tls_hello_continuation")
int socket__classifier_tls_hello_continuation(struct __sk_buff *skb) {
    protocol_classifier_entrypoint_tls_hello_continuation(skb);
    return 0;
}

SEC("socket/classifier_tls_server_flight")
int socket__classifier_tls_server_flight(struct __sk_buff *skb) {
    protocol_classifier_entrypoint_tls_server_flight(skb);
    return 0;
}

SEC("socket/classifier_quic")
int socket__classifier_quic(struct __sk_buff *skb) {
    quic_copy_initials(skb);
    return 0;
}

SEC("socket/classifier_tls_server_hello_continuation")
int socket__classifier_tls_server_hello_continuation(struct __sk_buff *skb) {
    protocol_classifier_entrypoint_tls_server_hello_continuation(skb);
    return 0;
}

SEC("socket/classifier_tls_client_hello_groups")
int socket__classifier_tls_client_hello_groups(struct __sk_buff *skb) {
    protocol_classifier_entrypoint_tls_client_hello_groups(skb);
    return 0;
}

SEC("socket/classifier_queues")
int socket__classifier_queues(struct __sk_buff *skb) {
    protocol_classifier_entrypoint_queues(skb);
    return 0;
}

SEC("socket/classifier_dbs")
int socket__classifier_dbs(struct __sk_buff *skb) {
    protocol_classifier_entrypoint_dbs(skb);
    return 0;
}

SEC("socket/classifier_grpc")
int socket__classifier_grpc(struct __sk_buff *skb) {
    protocol_classifier_entrypoint_grpc(skb);
    return 0;
}

SEC("kprobe/tcp_sendmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_sendmsg) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("kprobe/tcp_sendmsg: pid_tgid: %llu", pid_tgid);
#if defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE < KERNEL_VERSION(4, 1, 0)
    struct sock *skp = (struct sock *)PT_REGS_PARM2(ctx);
#else
    struct sock *skp = (struct sock *)PT_REGS_PARM1(ctx);
#endif
    log_debug("kprobe/tcp_sendmsg: pid_tgid: %llu, sock: %p", pid_tgid, skp);
    bpf_map_update_with_telemetry(tcp_sendmsg_args, &pid_tgid, &skp, BPF_ANY);

    return 0;
}

#if defined(COMPILE_CORE) || defined(COMPILE_PREBUILT)
SEC("kprobe/tcp_sendmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_sendmsg__pre_4_1_0) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("kprobe/tcp_sendmsg: pid_tgid: %llu", pid_tgid);
    struct sock *skp = (struct sock *)PT_REGS_PARM2(ctx);
    bpf_map_update_with_telemetry(tcp_sendmsg_args, &pid_tgid, &skp, BPF_ANY);
    return 0;
}
#endif

SEC("kretprobe/tcp_sendmsg")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__tcp_sendmsg, int sent) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct sock **skpp = (struct sock **)bpf_map_lookup_elem(&tcp_sendmsg_args, &pid_tgid);
    if (!skpp) {
        log_debug("kretprobe/tcp_sendmsg: sock not found");
        return 0;
    }

    struct sock *skp = *skpp;
    bpf_map_delete_elem(&tcp_sendmsg_args, &pid_tgid);

    if (sent < 0) {
        return 0;
    }

    if (!skp) {
        return 0;
    }

    log_debug("kretprobe/tcp_sendmsg: pid_tgid: %llu, sent: %d, sock: %p", pid_tgid, sent, skp);
    conn_tuple_t t = {};
    if (!read_conn_tuple(&t, skp, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }

    handle_tcp_stats(&t, skp, 0);

    __u32 packets_in = 0;
    __u32 packets_out = 0;
    get_tcp_segment_counts(skp, &packets_in, &packets_out);

    return handle_message(&t, sent, 0, CONN_DIRECTION_UNKNOWN, packets_out, packets_in, PACKET_COUNT_ABSOLUTE, skp);
}

SEC("kprobe/tcp_sendpage")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_sendpage) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("kprobe/tcp_sendpage: pid_tgid: %llu", pid_tgid);
    struct sock *skp = (struct sock *)PT_REGS_PARM1(ctx);
    bpf_map_update_with_telemetry(tcp_sendpage_args, &pid_tgid, &skp, BPF_ANY);

    return 0;
}

SEC("kretprobe/tcp_sendpage")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__tcp_sendpage, int sent) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct sock **skpp = (struct sock **)bpf_map_lookup_elem(&tcp_sendpage_args, &pid_tgid);
    if (!skpp) {
        log_debug("kretprobe/tcp_sendpage: sock not found");
        return 0;
    }

    struct sock *skp = *skpp;
    bpf_map_delete_elem(&tcp_sendpage_args, &pid_tgid);

    if (sent < 0) {
        return 0;
    }

    if (!skp) {
        return 0;
    }

    log_debug("kretprobe/tcp_sendpage: pid_tgid: %llu, sent: %d, sock: %p", pid_tgid, sent, skp);
    conn_tuple_t t = {};
    if (!read_conn_tuple(&t, skp, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }

    handle_tcp_stats(&t, skp, 0);

    __u32 packets_in = 0;
    __u32 packets_out = 0;
    get_tcp_segment_counts(skp, &packets_in, &packets_out);

    return handle_message(&t, sent, 0, CONN_DIRECTION_UNKNOWN, packets_out, packets_in, PACKET_COUNT_ABSOLUTE, skp);
}

SEC("kprobe/udp_sendpage")
int BPF_BYPASSABLE_KPROBE(kprobe__udp_sendpage, struct sock *skp) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("kprobe/udp_sendpage: pid_tgid: %llu", pid_tgid);
    bpf_map_update_with_telemetry(udp_sendpage_args, &pid_tgid, &skp, BPF_ANY);
    return 0;
}

SEC("kretprobe/udp_sendpage")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__udp_sendpage, int sent) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct sock **skpp = (struct sock **)bpf_map_lookup_elem(&udp_sendpage_args, &pid_tgid);
    if (!skpp) {
        log_debug("kretprobe/udp_sendpage: sock not found");
        return 0;
    }

    struct sock *skp = *skpp;
    bpf_map_delete_elem(&udp_sendpage_args, &pid_tgid);

    if (sent < 0) {
        return 0;
    }
    if (!skp) {
        return 0;
    }

    log_debug("kretprobe/udp_sendpage: pid_tgid: %llu, sent: %d, sock: %p", pid_tgid, sent, skp);
    conn_tuple_t t = {};
    if (!read_conn_tuple(&t, skp, pid_tgid, CONN_TYPE_UDP)) {
        return 0;
    }

    return handle_message(&t, sent, 0, CONN_DIRECTION_UNKNOWN, 1, 0, PACKET_COUNT_INCREMENT, skp);
}

SEC("kprobe/tcp_done")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_done, struct sock *sk) {
    conn_tuple_t t = {};

    if (!read_conn_tuple(&t, sk, 0, CONN_TYPE_TCP)) {
        increment_telemetry_count(tcp_done_failed_tuple);
        return 0;
    }
    log_debug("kprobe/tcp_done: netns: %u, sport: %u, dport: %u", t.netns, t.sport, t.dport);
    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = t};

    // connection timeouts will have 0 pids as they are cleaned up by an idle process.
    // resets can also have kernel pids as they are triggered by receiving an RST packet from the peer
    // get the pid from tcp_ongoing_connect_pid instead, which tcp_connect (client side) or
    // inet_csk_accept (server side) set. else bail
    pid_ts_t *failed_conn_pid = bpf_map_lookup_elem(&tcp_ongoing_connect_pid, &skp_conn);
    if (failed_conn_pid) {
        // read the pid before deleting: preallocated elements are reused without an RCU grace
        // period, so this narrows (but doesn't close) the race with a concurrent delete
        t.pid = GET_USER_MODE_PID(failed_conn_pid->pid_tgid);
        if (!claim_tcp_ongoing_connect_for_done(&skp_conn)) {
            return 0;
        }
    } else {
        increment_telemetry_count(tcp_done_missing_pid);
        return 0;
    }

    if (!handle_tcp_failure(sk, &t)) {
        return 0;
    }

    clean_skb_tuple_protocol_classification(&t);
    if (cleanup_conn(ctx, &t, sk) == 0) {
        increment_telemetry_count(tcp_done_connection_flush);
    }

    return 0;
}

SEC("kprobe/tcp_close")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_close, struct sock *sk) {
    conn_tuple_t t = {};
    u64 pid_tgid = bpf_get_current_pid_tgid();

    // Get network namespace id
    log_debug("kprobe/tcp_close: kernel thread id: %llu, user mode pid: %llu", GET_KERNEL_THREAD_ID(pid_tgid), GET_USER_MODE_PID(pid_tgid));
    if (!read_conn_tuple(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }
    log_debug("kprobe/tcp_close: netns: %u, sport: %u, dport: %u", t.netns, t.sport, t.dport);

    // If protocol classification is disabled, then we don't have kretprobe__tcp_close_clean_protocols hook
    // so, there is no one to use the map and clean it.
    if (is_protocol_classification_supported()) {
        store_tcp_close_args(pid_tgid, &t);
    }

    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = t};
    skp_conn.tup.pid = 0;

    // tcp_done already reported the failure of a connection it claimed (see claim_tcp_ongoing_connect_for_done)
    if (remove_tcp_ongoing_connect(&skp_conn) != TCP_ONGOING_CONNECT_DONE) {
        handle_tcp_failure(sk, &t);
    }

    if (cleanup_conn(ctx, &t, sk) == 0) {
        increment_telemetry_count(tcp_close_connection_flush);
    }

    return 0;
}

// tcp_disconnect zeroes the destination port and source address, so tcp_close
// can no longer read the tuple. Flush the connection here instead. When called
// from tcp_close (SO_LINGER 0) the entries are already gone, so nothing is emitted.
// A still-present tcp_ongoing_connect_pid entry means tcp_close hasn't reported
// a failure yet, e.g. shutdown() cancelling a SYN_SENT connect.
SEC("kprobe/tcp_disconnect")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_disconnect, struct sock *sk) {
    conn_tuple_t t = {};
    u64 pid_tgid = bpf_get_current_pid_tgid();
    if (!read_conn_tuple(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }
    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = t};
    skp_conn.tup.pid = 0;
    if (remove_tcp_ongoing_connect(&skp_conn) == TCP_ONGOING_CONNECT_REMOVED) {
        handle_tcp_failure(sk, &t);
    }

    if (cleanup_conn(ctx, &t, sk) == 0) {
        increment_telemetry_count(tcp_close_connection_flush);
    }
    return 0;
}

SEC("kretprobe/tcp_close")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__tcp_close_clean_protocols) {
    u64 pid_tgid = bpf_get_current_pid_tgid();

    tcp_close_args_t *args = bpf_map_lookup_elem(&tcp_close_args, &pid_tgid);
    if (args) {
        clean_protocol_classification(args);
        bpf_map_delete_elem(&tcp_close_args, &pid_tgid);
    }

    return 0;
}

#if !defined(COMPILE_RUNTIME) || defined(FEATURE_UDPV6_ENABLED)

static __always_inline void fl6_saddr(struct flowi6 *fl6, u64 *addr_h, u64 *addr_l) {
    if (!fl6 || !addr_h || !addr_l) {
        return;
    }

    struct in6_addr in6 = {};
#ifdef COMPILE_PREBUILT
    bpf_probe_read_kernel_with_telemetry(&in6, sizeof(in6), ((char *)fl6) + offset_saddr_fl6());
#elif defined(COMPILE_CORE) || defined(COMPILE_RUNTIME)
    BPF_CORE_READ_INTO(&in6, fl6, saddr);
#endif
    read_in6_addr(addr_h, addr_l, &in6);
}

static __always_inline void fl6_daddr(struct flowi6 *fl6, u64 *addr_h, u64 *addr_l) {
    if (!fl6 || !addr_h || !addr_l) {
        return;
    }

    struct in6_addr in6 = {};
#ifdef COMPILE_PREBUILT
    bpf_probe_read_kernel_with_telemetry(&in6, sizeof(in6), ((char *)fl6) + offset_daddr_fl6());
#elif defined(COMPILE_CORE) || defined(COMPILE_RUNTIME)
    BPF_CORE_READ_INTO(&in6, fl6, daddr);
#endif
    read_in6_addr(addr_h, addr_l, &in6);
}

static __always_inline u16 _fl6_sport(struct flowi6 *fl6) {
    u16 sport = 0;
#ifdef COMPILE_PREBUILT
    bpf_probe_read_kernel_with_telemetry(&sport, sizeof(sport), ((char *)fl6) + offset_sport_fl6());
#elif defined(COMPILE_CORE) || defined(COMPILE_RUNTIME)
    BPF_CORE_READ_INTO(&sport, fl6, fl6_sport);
#endif

    return sport;
}

static __always_inline u16 _fl6_dport(struct flowi6 *fl6) {
    u16 dport = 0;
#ifdef COMPILE_PREBUILT
    bpf_probe_read_kernel_with_telemetry(&dport, sizeof(dport), ((char *)fl6) + offset_dport_fl6());
#elif defined(COMPILE_CORE) || defined(COMPILE_RUNTIME)
    BPF_CORE_READ_INTO(&dport, fl6, fl6_dport);
#endif

    return dport;
}

static __always_inline int handle_ip6_skb(struct sock *sk, size_t size, struct flowi6 *fl6) {
    if (size <= sizeof(struct udphdr)) {
        return 0;
    }

    size -= sizeof(struct udphdr);
    u64 pid_tgid = bpf_get_current_pid_tgid();

    conn_tuple_t t = {};
    if (!read_conn_tuple(&t, sk, pid_tgid, CONN_TYPE_UDP)) {
        // The failed read may have set CONN_V6 from the socket's family, and
        // CONN_V4 is 0 so OR-ing it in below can't clear that bit. Reset it.
        t.metadata = CONN_TYPE_UDP;
#ifdef COMPILE_PREBUILT
        if (!are_fl6_offsets_known()) {
            log_debug("ERR: src/dst addr not set, fl6 offsets are not known");
            increment_telemetry_count(udp_send_missed);
            return 0;
        }
#endif
        fl6_saddr(fl6, &t.saddr_h, &t.saddr_l);
        if (!(t.saddr_h || t.saddr_l)) {
            log_debug("ERR(fl6): src addr not set src_l:%llu,src_h:%llu", t.saddr_l, t.saddr_h);
            increment_telemetry_count(udp_send_missed);
            return 0;
        }

        fl6_daddr(fl6, &t.daddr_h, &t.daddr_l);
        if (!(t.daddr_h || t.daddr_l)) {
            log_debug("ERR(fl6): dst addr not set dst_l:%llu,dst_h:%llu", t.daddr_l, t.daddr_h);
            increment_telemetry_count(udp_send_missed);
            return 0;
        }

        // Check if we can map IPv6 to IPv4
        if (is_ipv4_mapped_ipv6(t.saddr_h, t.saddr_l, t.daddr_h, t.daddr_l)) {
            t.metadata |= CONN_V4;
            t.saddr_h = 0;
            t.daddr_h = 0;
            t.saddr_l = (u32)(t.saddr_l >> 32);
            t.daddr_l = (u32)(t.daddr_l >> 32);
        } else {
            t.metadata |= CONN_V6;
        }

        t.sport = _fl6_sport(fl6);
        t.dport = _fl6_dport(fl6);

        if (t.sport == 0 || t.dport == 0) {
            log_debug("ERR(fl6): src/dst port not set: src:%d, dst:%d", t.sport, t.dport);
            increment_telemetry_count(udp_send_missed);
            return 0;
        }

        t.sport = bpf_ntohs(t.sport);
        t.dport = bpf_ntohs(t.dport);
    }

    log_debug("kprobe/ip6_make_skb: pid_tgid: %llu, size: %zu", pid_tgid, size);
    handle_message(&t, size, 0, CONN_DIRECTION_UNKNOWN, 1, 0, PACKET_COUNT_INCREMENT, sk);
    increment_telemetry_count(udp_send_processed);

    return 0;
}

#if defined(COMPILE_CORE) || defined(COMPILE_PREBUILT)
// commit: https://github.com/torvalds/linux/commit/26879da58711aa604a1b866cbeedd7e0f78f90ad
// changed the arguments to ip6_make_skb and introduced the struct ipcm6_cookie
SEC("kprobe/ip6_make_skb")
int BPF_BYPASSABLE_KPROBE(kprobe__ip6_make_skb__pre_4_7_0, struct sock *sk) {
    size_t len = (size_t)PT_REGS_PARM4(ctx);
    struct flowi6 *fl6 = (struct flowi6 *)PT_REGS_PARM9(ctx);

    u64 pid_tgid = bpf_get_current_pid_tgid();
    ip_make_skb_args_t args = {};
    bpf_probe_read_kernel_with_telemetry(&args.sk, sizeof(args.sk), &sk);
    bpf_probe_read_kernel_with_telemetry(&args.len, sizeof(args.len), &len);
    bpf_probe_read_kernel_with_telemetry(&args.fl6, sizeof(args.fl6), &fl6);
    bpf_map_update_with_telemetry(ip_make_skb_args, &pid_tgid, &args, BPF_ANY);
    return 0;
}

SEC("kprobe/ip6_make_skb")
int BPF_BYPASSABLE_KPROBE(kprobe__ip6_make_skb__pre_5_18_0, struct sock *sk) {
    size_t len = (size_t)PT_REGS_PARM4(ctx);
    struct flowi6 *fl6 = (struct flowi6 *)PT_REGS_PARM7(ctx);

    u64 pid_tgid = bpf_get_current_pid_tgid();
    ip_make_skb_args_t args = {};
    bpf_probe_read_kernel_with_telemetry(&args.sk, sizeof(args.sk), &sk);
    bpf_probe_read_kernel_with_telemetry(&args.len, sizeof(args.len), &len);
    bpf_probe_read_kernel_with_telemetry(&args.fl6, sizeof(args.fl6), &fl6);
    bpf_map_update_with_telemetry(ip_make_skb_args, &pid_tgid, &args, BPF_ANY);
    return 0;
}

#endif // COMPILE_CORE || COMPILE_PREBUILT

#if defined(COMPILE_RUNTIME) || defined(COMPILE_CORE)

SEC("kprobe/ip6_make_skb")
int BPF_BYPASSABLE_KPROBE(kprobe__ip6_make_skb, struct sock *sk) {
    size_t len = (size_t)PT_REGS_PARM4(ctx);
#if defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE >= KERNEL_VERSION(5, 18, 0)
    // commit: https://github.com/torvalds/linux/commit/f37a4cc6bb0ba08c2d9fd7d18a1da87161cbb7f9
    struct inet_cork_full *cork_full = (struct inet_cork_full *)PT_REGS_PARM9(ctx);
    struct flowi6 *fl6 = &cork_full->fl.u.ip6;
#elif defined(COMPILE_CORE)
    struct inet_cork_full *cork_full = (struct inet_cork_full *)PT_REGS_PARM9(ctx);
    struct flowi6 *fl6 = (struct flowi6 *)__builtin_preserve_access_index(&cork_full->fl.u.ip6);
#elif LINUX_VERSION_CODE >= KERNEL_VERSION(4, 7, 0)
    // commit: https://github.com/torvalds/linux/commit/26879da58711aa604a1b866cbeedd7e0f78f90ad
    // changed the arguments to ip6_make_skb and introduced the struct ipcm6_cookie
    struct flowi6 *fl6 = (struct flowi6 *)PT_REGS_PARM7(ctx);
#else
    struct flowi6 *fl6 = (struct flowi6 *)PT_REGS_PARM9(ctx);
#endif

    u64 pid_tgid = bpf_get_current_pid_tgid();
    ip_make_skb_args_t args = {};
    bpf_probe_read_kernel_with_telemetry(&args.sk, sizeof(args.sk), &sk);
    bpf_probe_read_kernel_with_telemetry(&args.len, sizeof(args.len), &len);
    bpf_probe_read_kernel_with_telemetry(&args.fl6, sizeof(args.fl6), &fl6);
    bpf_map_update_with_telemetry(ip_make_skb_args, &pid_tgid, &args, BPF_ANY);
    return 0;
}

#endif // COMPILE_RUNTIME || COMPILE_CORE

SEC("kretprobe/ip6_make_skb")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__ip6_make_skb, void *rc) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    ip_make_skb_args_t *args = bpf_map_lookup_elem(&ip_make_skb_args, &pid_tgid);
    if (!args) {
        return 0;
    }

    struct sock *sk = args->sk;
    struct flowi6 *fl6 = args->fl6;
    size_t size = args->len;
    bpf_map_delete_elem(&ip_make_skb_args, &pid_tgid);

    if (IS_ERR_OR_NULL(rc)) {
        return 0;
    }

    return handle_ip6_skb(sk, size, fl6);
}

#endif // !COMPILE_RUNTIME || FEATURE_UDPV6_ENABLED

static __always_inline u32 fl4_saddr(struct flowi4 *fl4) {
    u32 addr = 0;
#ifdef COMPILE_PREBUILT
    bpf_probe_read_kernel_with_telemetry(&addr, sizeof(addr), ((char *)fl4) + offset_saddr_fl4());
#elif defined(COMPILE_CORE) || defined(COMPILE_RUNTIME)
    BPF_CORE_READ_INTO(&addr, fl4, saddr);
#endif

    return addr;
}

static __always_inline u32 fl4_daddr(struct flowi4 *fl4) {
    u32 addr = 0;
#ifdef COMPILE_PREBUILT
    bpf_probe_read_kernel_with_telemetry(&addr, sizeof(addr), ((char *)fl4) + offset_daddr_fl4());
#elif defined(COMPILE_CORE) || defined(COMPILE_RUNTIME)
    BPF_CORE_READ_INTO(&addr, fl4, daddr);
#endif

    return addr;
}

static __always_inline u16 _fl4_sport(struct flowi4 *fl4) {
    u16 sport = 0;
#ifdef COMPILE_PREBUILT
    bpf_probe_read_kernel_with_telemetry(&sport, sizeof(sport), ((char *)fl4) + offset_sport_fl4());
#elif defined(COMPILE_CORE) || defined(COMPILE_RUNTIME)
    BPF_CORE_READ_INTO(&sport, fl4, fl4_sport);
#endif

    return sport;
}

static __always_inline u16 _fl4_dport(struct flowi4 *fl4) {
    u16 dport = 0;
#ifdef COMPILE_PREBUILT
    bpf_probe_read_kernel_with_telemetry(&dport, sizeof(dport), ((char *)fl4) + offset_dport_fl4());
#elif defined(COMPILE_CORE) || defined(COMPILE_RUNTIME)
    BPF_CORE_READ_INTO(&dport, fl4, fl4_dport);
#endif

    return dport;
}

static __always_inline int handle_ip_skb(struct sock *sk, size_t size, struct flowi4 *fl4) {
    if (size <= sizeof(struct udphdr)) {
        return 0;
    }

    size -= sizeof(struct udphdr);
    u64 pid_tgid = bpf_get_current_pid_tgid();
    conn_tuple_t t = {};
    if (!read_conn_tuple(&t, sk, pid_tgid, CONN_TYPE_UDP)) {
        // An AF_INET6 socket sending to an IPv4-mapped address goes through
        // udp_sendmsg, so the failed read may have set CONN_V6 and the high
        // address bits. The flow is IPv4: reset them.
        t.metadata = CONN_TYPE_UDP | CONN_V4;
        t.saddr_h = 0;
        t.daddr_h = 0;
#ifdef COMPILE_PREBUILT
        if (!are_fl4_offsets_known()) {
            log_debug("ERR: src/dst addr not set src:%llu,dst:%llu. fl4 offsets are not known", t.saddr_l, t.daddr_l);
            increment_telemetry_count(udp_send_missed);
            return 0;
        }
#endif

        t.saddr_l = fl4_saddr(fl4);
        t.daddr_l = fl4_daddr(fl4);

        if (!t.saddr_l || !t.daddr_l) {
            log_debug("ERR(fl4): src/dst addr not set src:%llu,dst:%llu", t.saddr_l, t.daddr_l);
            increment_telemetry_count(udp_send_missed);
            return 0;
        }

        t.sport = _fl4_sport(fl4);
        t.dport = _fl4_dport(fl4);

        if (t.sport == 0 || t.dport == 0) {
            log_debug("ERR(fl4): src/dst port not set: src:%d, dst:%d", t.sport, t.dport);
            increment_telemetry_count(udp_send_missed);
            return 0;
        }

        t.sport = bpf_ntohs(t.sport);
        t.dport = bpf_ntohs(t.dport);
    }

    log_debug("kprobe/ip_make_skb: pid_tgid: %llu, size: %zu", pid_tgid, size);

    handle_message(&t, size, 0, CONN_DIRECTION_UNKNOWN, 1, 0, PACKET_COUNT_INCREMENT, sk);
    increment_telemetry_count(udp_send_processed);

    return 0;
}

__maybe_unused static __always_inline bool udp_send_page_enabled() {
    __u64 val = 0;
    LOAD_CONSTANT("udp_send_page_enabled", val);
    return val > 0;
}

// Note: This is used only in the UDP send path.
SEC("kprobe/ip_make_skb")
int BPF_BYPASSABLE_KPROBE(kprobe__ip_make_skb, struct sock *sk) {
    size_t len = (size_t)PT_REGS_PARM5(ctx);
    struct flowi4 *fl4 = (struct flowi4 *)PT_REGS_PARM2(ctx);
#if defined(COMPILE_PREBUILT) || defined(COMPILE_CORE) || (defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE >= KERNEL_VERSION(4, 18, 0))
    unsigned int flags = PT_REGS_PARM10(ctx);
    if (flags & MSG_SPLICE_PAGES && udp_send_page_enabled()) {
        return 0;
    }
#endif

    u64 pid_tgid = bpf_get_current_pid_tgid();
    ip_make_skb_args_t args = {};
    bpf_probe_read_kernel_with_telemetry(&args.sk, sizeof(args.sk), &sk);
    bpf_probe_read_kernel_with_telemetry(&args.len, sizeof(args.len), &len);
    bpf_probe_read_kernel_with_telemetry(&args.fl4, sizeof(args.fl4), &fl4);
    bpf_map_update_with_telemetry(ip_make_skb_args, &pid_tgid, &args, BPF_ANY);

    return 0;
}

SEC("kprobe/ip_make_skb")
int BPF_BYPASSABLE_KPROBE(kprobe__ip_make_skb__pre_4_18_0, struct sock *sk) {
    size_t len = (size_t)PT_REGS_PARM5(ctx);
    struct flowi4 *fl4 = (struct flowi4 *)PT_REGS_PARM2(ctx);

    u64 pid_tgid = bpf_get_current_pid_tgid();
    ip_make_skb_args_t args = {};
    bpf_probe_read_kernel_with_telemetry(&args.sk, sizeof(args.sk), &sk);
    bpf_probe_read_kernel_with_telemetry(&args.len, sizeof(args.len), &len);
    bpf_probe_read_kernel_with_telemetry(&args.fl4, sizeof(args.fl4), &fl4);
    bpf_map_update_with_telemetry(ip_make_skb_args, &pid_tgid, &args, BPF_ANY);

    return 0;
}

SEC("kretprobe/ip_make_skb")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__ip_make_skb, void *rc) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    ip_make_skb_args_t *args = bpf_map_lookup_elem(&ip_make_skb_args, &pid_tgid);
    if (!args) {
        return 0;
    }

    struct sock *sk = args->sk;
    struct flowi4 *fl4 = args->fl4;
    size_t size = args->len;
    bpf_map_delete_elem(&ip_make_skb_args, &pid_tgid);

    if (IS_ERR_OR_NULL(rc)) {
        return 0;
    }

    return handle_ip_skb(sk, size, fl4);
}

#define handle_udp_recvmsg(sk, msg, flags, udp_sock_map)                                                 \
    do {                                                                                                 \
        log_debug("kprobe/udp_recvmsg: flags: %x", flags);                                               \
        u64 pid_tgid = bpf_get_current_pid_tgid();                                                       \
        if (flags & MSG_PEEK) {                                                                          \
            /* The receive probes treat a missing entry as a peek. Before 4.13 the kernel */             \
            /* passes a non-negative length to the skb free function even for a peek, so the */          \
            /* entry is the only way to tell. Delete any entry a missed kretprobe left behind */         \
            /* for this thread, or the peek would be counted as a receive. */                            \
            bpf_map_delete_elem(&udp_sock_map, &pid_tgid);                                               \
            return 0;                                                                                    \
        }                                                                                                \
                                                                                                         \
        /* keep track of non-peeking calls, since skb_free_datagram_locked doesn't have that argument */ \
        udp_recv_sock_t t = { .sk = sk, .msg = msg };                                                    \
        bpf_map_update_with_telemetry(udp_sock_map, &pid_tgid, &t, BPF_ANY);                             \
        return 0;                                                                                        \
    } while (0);

SEC("kprobe/udp_recvmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__udp_recvmsg) {
#if defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE < KERNEL_VERSION(4, 1, 0)
    int flags = (int)PT_REGS_PARM6(ctx);
#elif defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE < KERNEL_VERSION(5, 19, 0)
    int flags = (int)PT_REGS_PARM5(ctx);
#else
    int flags = (int)PT_REGS_PARM4(ctx);
#endif
    struct sock *sk = NULL;
    struct msghdr *msg = NULL;
    handle_udp_recvmsg(sk, msg, flags, udp_recv_sock);
}

#if !defined(COMPILE_RUNTIME) || defined(FEATURE_UDPV6_ENABLED)
SEC("kprobe/udpv6_recvmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__udpv6_recvmsg) {
#if defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE < KERNEL_VERSION(4, 1, 0)
    int flags = (int)PT_REGS_PARM6(ctx);
#elif defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE < KERNEL_VERSION(5, 19, 0)
    int flags = (int)PT_REGS_PARM5(ctx);
#else
    int flags = (int)PT_REGS_PARM4(ctx);
#endif
    struct sock *sk = NULL;
    struct msghdr *msg = NULL;
    handle_udp_recvmsg(sk, msg, flags, udp_recv_sock);
}
#endif // !COMPILE_RUNTIME || defined(FEATURE_UDPV6_ENABLED)

static __always_inline int handle_udp_recvmsg_ret() {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    bpf_map_delete_elem(&udp_recv_sock, &pid_tgid);
    return 0;
}

SEC("kretprobe/udp_recvmsg")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__udp_recvmsg) {
    return handle_udp_recvmsg_ret();
}

#if !defined(COMPILE_RUNTIME) || defined(FEATURE_UDPV6_ENABLED)
SEC("kretprobe/udpv6_recvmsg")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__udpv6_recvmsg) {
    return handle_udp_recvmsg_ret();
}
#endif // !COMPILE_RUNTIME || defined(FEATURE_UDPV6_ENABLED)

#if defined(COMPILE_CORE) || defined(COMPILE_PREBUILT)

static __always_inline int handle_ret_udp_recvmsg_pre_4_7_0(int copied, void *udp_sock_map) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("kretprobe/udp_recvmsg: kernel thread id: %llu, user mode pid: %llu", GET_KERNEL_THREAD_ID(pid_tgid), GET_USER_MODE_PID(pid_tgid));

    // Retrieve socket pointer from kprobe via pid/tgid
    udp_recv_sock_t *st = bpf_map_lookup_elem(udp_sock_map, &pid_tgid);
    if (!st) { // Missed entry
        return 0;
    }

    if (copied < 0) { // Non-zero values are errors (or a peek) (e.g -EINVAL)
        log_debug("kretprobe/udp_recvmsg: ret=%d < 0, pid_tgid=%llu", copied, pid_tgid);
        // Make sure we clean up the key
        bpf_map_delete_elem(udp_sock_map, &pid_tgid);
        return 0;
    }

    log_debug("kretprobe/udp_recvmsg: ret=%d", copied);

    conn_tuple_t t = {};
    bpf_memset(&t, 0, sizeof(conn_tuple_t));
    if (st->msg) {
        struct sockaddr *sap = NULL;
        bpf_probe_read_kernel_with_telemetry(&sap, sizeof(sap), &(st->msg->msg_name));
        sockaddr_to_addr(sap, &t.daddr_h, &t.daddr_l, &t.dport, &t.metadata);
    }

    if (!read_conn_tuple_partial(&t, st->sk, pid_tgid, CONN_TYPE_UDP)) {
        log_debug("ERR(kretprobe/udp_recvmsg): error reading conn tuple, pid_tgid=%llu", pid_tgid);
        bpf_map_delete_elem(udp_sock_map, &pid_tgid);
        return 0;
    }
    bpf_map_delete_elem(udp_sock_map, &pid_tgid);

    log_debug("kretprobe/udp_recvmsg: pid_tgid: %llu, return: %d", pid_tgid, copied);
    handle_message(&t, 0, copied, CONN_DIRECTION_UNKNOWN, 0, 1, PACKET_COUNT_INCREMENT, st->sk);

    return 0;
}

SEC("kprobe/udp_recvmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__udp_recvmsg_pre_5_19_0) {
    struct sock *sk = NULL;
    struct msghdr *msg = NULL;
    int flags = (int)PT_REGS_PARM5(ctx);
    handle_udp_recvmsg(sk, msg, flags, udp_recv_sock);
}

SEC("kprobe/udpv6_recvmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__udpv6_recvmsg_pre_5_19_0) {
    struct sock *sk = NULL;
    struct msghdr *msg = NULL;
    int flags = (int)PT_REGS_PARM5(ctx);
    handle_udp_recvmsg(sk, msg, flags, udp_recv_sock);
}

SEC("kprobe/udp_recvmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__udp_recvmsg_pre_4_7_0, struct sock *sk, struct msghdr *msg) {
    int flags = (int)PT_REGS_PARM5(ctx);
    handle_udp_recvmsg(sk, msg, flags, udp_recv_sock);
}

SEC("kprobe/udpv6_recvmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__udpv6_recvmsg_pre_4_7_0, struct sock *sk, struct msghdr *msg) {
    int flags = (int)PT_REGS_PARM5(ctx);
#ifdef COMPILE_CORE
    // on CO-RE we use only use the map to check if the
    // receive was a peek, since we the use the kprobes
    // on `skb_consume_udp` (and alternatives). These
    // kprobes explicitly check the `udp_recv_sock` map
    handle_udp_recvmsg(sk, msg, flags, udp_recv_sock);
#else
    handle_udp_recvmsg(sk, msg, flags, udpv6_recv_sock);
#endif
}

SEC("kprobe/udp_recvmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__udp_recvmsg_pre_4_1_0) {
    struct sock *sk = (struct sock *)PT_REGS_PARM2(ctx);
    struct msghdr *msg = (struct msghdr *)PT_REGS_PARM3(ctx);
    int flags = (int)PT_REGS_PARM6(ctx);
    handle_udp_recvmsg(sk, msg, flags, udp_recv_sock);
}

SEC("kprobe/udpv6_recvmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__udpv6_recvmsg_pre_4_1_0) {
    struct sock *sk = (struct sock *)PT_REGS_PARM2(ctx);
    struct msghdr *msg = (struct msghdr *)PT_REGS_PARM3(ctx);
    int flags = (int)PT_REGS_PARM6(ctx);
#ifdef COMPILE_CORE
    // on CO-RE we use only use the map to check if the
    // receive was a peek, since we the use the kprobes
    // on `skb_consume_udp` (and alternatives). These
    // kprobes explicitly check the `udp_recv_sock` map
    handle_udp_recvmsg(sk, msg, flags, udp_recv_sock);
#else
    handle_udp_recvmsg(sk, msg, flags, udpv6_recv_sock);
#endif
}

SEC("kretprobe/udp_recvmsg")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__udp_recvmsg_pre_4_7_0, int copied) {
    return handle_ret_udp_recvmsg_pre_4_7_0(copied, &udp_recv_sock);
}

SEC("kretprobe/udpv6_recvmsg")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__udpv6_recvmsg_pre_4_7_0, int copied) {
    return handle_ret_udp_recvmsg_pre_4_7_0(copied, &udpv6_recv_sock);
}

#endif // COMPILE_CORE || COMPILE_PREBUILT

SEC("kprobe/skb_free_datagram_locked")
int BPF_BYPASSABLE_KPROBE(kprobe__skb_free_datagram_locked, struct sock *sk, struct sk_buff *skb) {
    return handle_skb_consume_udp(sk, skb, 0);
}

SEC("kprobe/__skb_free_datagram_locked")
int BPF_BYPASSABLE_KPROBE(kprobe____skb_free_datagram_locked, struct sock *sk, struct sk_buff *skb, int len) {
    return handle_skb_consume_udp(sk, skb, len);
}

SEC("kprobe/skb_consume_udp")
int BPF_BYPASSABLE_KPROBE(kprobe__skb_consume_udp, struct sock *sk, struct sk_buff *skb, int len) {
    return handle_skb_consume_udp(sk, skb, len);
}

// pending_retransmit_key keys a tcp_retransmit_skb call by pid_tgid, and by CPU only when pid_tgid is 0.
// Retransmits from timers on idle CPUs all run as pid_tgid 0, so without the CPU one call's return can pick
// up another CPU's entry. A task's call can migrate CPUs before it returns, so its key uses the thread id
// instead. No constant default: clang hoists one above the bypass stub, which then can't be injected.
static __always_inline pending_retransmit_key_t pending_retransmit_key() {
    pending_retransmit_key_t key = {};
    key.pid_tgid = bpf_get_current_pid_tgid();
    key.cpu = key.pid_tgid ? (u32)key.pid_tgid : bpf_get_smp_processor_id();
    return key;
}

#ifdef COMPILE_PREBUILT

SEC("kprobe/tcp_retransmit_skb")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_retransmit_skb, struct sock *sk) {
    int segs = (int)PT_REGS_PARM3(ctx);
    log_debug("kprobe/tcp_retransmit: segs: %d", segs);
    pending_retransmit_key_t key = pending_retransmit_key();
    tcp_retransmit_skb_args_t args = {};
    args.sk = sk;
    args.segs = segs;
    bpf_map_update_with_telemetry(pending_tcp_retransmit_skb, &key, &args, BPF_ANY);
    return 0;
}

SEC("kprobe/tcp_retransmit_skb")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_retransmit_skb_pre_4_7_0, struct sock *sk) {
    log_debug("kprobe/tcp_retransmit");
    pending_retransmit_key_t key = pending_retransmit_key();
    tcp_retransmit_skb_args_t args = {};
    args.sk = sk;
    args.segs = 1;
    bpf_map_update_with_telemetry(pending_tcp_retransmit_skb, &key, &args, BPF_ANY);
    return 0;
}

SEC("kretprobe/tcp_retransmit_skb")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__tcp_retransmit_skb, int ret) {
    pending_retransmit_key_t key = pending_retransmit_key();
    if (ret != 0) {
        bpf_map_delete_elem(&pending_tcp_retransmit_skb, &key);
        return 0;
    }
    tcp_retransmit_skb_args_t *args = bpf_map_lookup_elem(&pending_tcp_retransmit_skb, &key);
    if (args == NULL) {
        return 0;
    }
    struct sock *sk = args->sk;
    int segs = args->segs;
    bpf_map_delete_elem(&pending_tcp_retransmit_skb, &key);
    log_debug("kretprobe/tcp_retransmit: segs: %d", segs);
    return handle_retransmit(sk, segs);
}

#endif // COMPILE_PREBUILT

#if defined(COMPILE_CORE) || defined(COMPILE_RUNTIME)

// tcp_skb_pcount(): kernels before 3.18 keep the segment count in skb_shinfo(skb)->gso_segs,
// not in tcp_skb_cb
static __always_inline u16 skb_shinfo_gso_segs(struct sk_buff *skb) {
    u16 segs = 0;
    unsigned char *head = NULL;
    u32 end = 0; // sk_buff_data_t is an offset from head on 64-bit kernels
    BPF_CORE_READ_INTO(&head, skb, head);
    BPF_CORE_READ_INTO(&end, skb, end);
    BPF_CORE_READ_INTO(&segs, (struct skb_shared_info *)(head + end), gso_segs);
    return segs;
}

static __always_inline u16 tcp_skb_segs(struct sk_buff *skb) {
    u16 segs = 0;
#ifdef COMPILE_CORE
    if (!bpf_core_field_exists(struct tcp_skb_cb, tcp_gso_segs)) {
        return skb_shinfo_gso_segs(skb);
    }
    BPF_CORE_READ_INTO(&segs, (struct tcp_skb_cb *)&skb->cb[0], tcp_gso_segs);
#elif LINUX_VERSION_CODE >= KERNEL_VERSION(3, 18, 0)
    BPF_CORE_READ_INTO(&segs, (struct tcp_skb_cb *)&skb->cb[0], tcp_gso_segs);
#else
    segs = skb_shinfo_gso_segs(skb);
#endif
    return segs;
}

SEC("kprobe/tcp_retransmit_skb")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_retransmit_skb, struct sock *sk, struct sk_buff *skb) {
    pending_retransmit_key_t key = pending_retransmit_key();
    tcp_retransmit_skb_args_t args = {};
    args.sk = sk;
    args.skb = skb;
    bpf_map_update_with_telemetry(pending_tcp_retransmit_skb, &key, &args, BPF_ANY);
    return 0;
}

SEC("kretprobe/tcp_retransmit_skb")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__tcp_retransmit_skb, int rc) {
    log_debug("kretprobe/tcp_retransmit");
    pending_retransmit_key_t key = pending_retransmit_key();
    if (rc != 0) {
        bpf_map_delete_elem(&pending_tcp_retransmit_skb, &key);
        return 0;
    }
    tcp_retransmit_skb_args_t *args = bpf_map_lookup_elem(&pending_tcp_retransmit_skb, &key);
    if (args == NULL) {
        return 0;
    }
    struct sock *sk = args->sk;
    struct sk_buff *skb = args->skb;
    bpf_map_delete_elem(&pending_tcp_retransmit_skb, &key);
    // count the segments the call resent, as the fentry tracer does, not the change in
    // retrans_out: that's a gauge, not a total, so the change between the two probes can be
    // negative and wrap the count
    return handle_retransmit(sk, tcp_skb_segs(skb));
}

// These kprobes fire from kernel timer/softirq context. The shared helpers
// in stats.h handle the map lookup and atomic increment.
SEC("kprobe/tcp_enter_loss")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_enter_loss, struct sock *sk) {
    handle_tcp_enter_loss(sk);
    return 0;
}

SEC("kprobe/tcp_enter_recovery")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_enter_recovery, struct sock *sk) {
    handle_tcp_enter_recovery(sk);
    return 0;
}

SEC("kprobe/tcp_send_probe0")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_send_probe0, struct sock *sk) {
    handle_tcp_send_probe0(sk);
    return 0;
}

#endif // COMPILE_CORE || COMPILE_RUNTIME

SEC("kprobe/tcp_connect")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_connect, struct sock *skp) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("kprobe/tcp_connect: kernel thread id: %llu, user mode pid: %llu", GET_KERNEL_THREAD_ID(pid_tgid), GET_USER_MODE_PID(pid_tgid));

    conn_tuple_t t = {};
    if (!read_conn_tuple(&t, skp, 0, CONN_TYPE_TCP)) {
        increment_telemetry_count(tcp_connect_failed_tuple);
        return 0;
    }

    skp_conn_tuple_t skp_conn = {.sk = skp, .tup = t};
    pid_ts_t pid_ts = {.pid_tgid = pid_tgid, .timestamp = bpf_ktime_get_ns()};
    bpf_map_update_with_telemetry(tcp_ongoing_connect_pid, &skp_conn, &pid_ts, BPF_ANY);

    return 0;
}

SEC("kprobe/tcp_finish_connect")
int BPF_BYPASSABLE_KPROBE(kprobe__tcp_finish_connect, struct sock *skp) {
    conn_tuple_t t = {};
    if (!read_conn_tuple(&t, skp, 0, CONN_TYPE_TCP)) {
        increment_telemetry_count(tcp_finish_connect_failed_tuple);
        return 0;
    }
    skp_conn_tuple_t skp_conn = {.sk = skp, .tup = t};
    pid_ts_t *pid_tgid_p = bpf_map_lookup_elem(&tcp_ongoing_connect_pid, &skp_conn);
    if (!pid_tgid_p) {
        return 0;
    }

    u64 pid_tgid = pid_tgid_p->pid_tgid;
    t.pid = GET_USER_MODE_PID(pid_tgid);
    log_debug("kprobe/tcp_finish_connect: kernel thread id: %llu, user mode pid: %llu", GET_KERNEL_THREAD_ID(pid_tgid), GET_USER_MODE_PID(pid_tgid));

    handle_tcp_stats(&t, skp, TCP_ESTABLISHED);
    handle_message(&t, 0, 0, CONN_DIRECTION_OUTGOING, 0, 0, PACKET_COUNT_NONE, skp);

    log_debug("kprobe/tcp_finish_connect: netns: %u, sport: %u, dport: %u", t.netns, t.sport, t.dport);

    return 0;
}

SEC("kretprobe/inet_csk_accept")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__inet_csk_accept, struct sock *sk) {
    if (!sk) {
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("kretprobe/inet_csk_accept: kernel thread id: %llu, user mode pid: %llu", GET_KERNEL_THREAD_ID(pid_tgid), GET_USER_MODE_PID(pid_tgid));

    conn_tuple_t t = {};
    if (!read_conn_tuple(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }
    log_debug("kretprobe/inet_csk_accept: netns: %u, sport: %u, dport: %u", t.netns, t.sport, t.dport);

    handle_tcp_stats(&t, sk, TCP_ESTABLISHED);
    handle_message(&t, 0, 0, CONN_DIRECTION_INCOMING, 0, 0, PACKET_COUNT_NONE, sk);

    port_binding_t pb = {};
    pb.netns = t.netns;
    pb.port = t.sport;
    add_port_bind(&pb, port_bindings);

    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = t};
    skp_conn.tup.pid = 0;
    pid_ts_t pid_ts = {.pid_tgid = pid_tgid, .timestamp = bpf_ktime_get_ns()};
    bpf_map_update_with_telemetry(tcp_ongoing_connect_pid, &skp_conn, &pid_ts, BPF_ANY);

    return 0;
}

SEC("kprobe/inet_csk_listen_stop")
int BPF_BYPASSABLE_KPROBE(kprobe__inet_csk_listen_stop, struct sock *skp) {
    __u16 lport = read_sport(skp);
    if (lport == 0) {
        log_debug("ERR(inet_csk_listen_stop): lport is 0 ");
        return 0;
    }

    port_binding_t pb = { .netns = 0, .port = 0 };
    pb.netns = get_netns_from_sock(skp);
    pb.port = lport;
    remove_port_bind(&pb, &port_bindings);

    log_debug("kprobe/inet_csk_listen_stop: net ns: %u, lport: %u", pb.netns, pb.port);
    return 0;
}

static __always_inline int handle_udp_destroy_sock(void *ctx, struct sock *skp) {
    conn_tuple_t tup = {};
    u64 pid_tgid = bpf_get_current_pid_tgid();
    int valid_tuple = read_conn_tuple(&tup, skp, pid_tgid, CONN_TYPE_UDP);

    __u16 lport = 0;
    if (valid_tuple) {
        cleanup_conn(ctx, &tup, skp);
        lport = tup.sport;
    } else {
        lport = read_sport(skp);
    }

    if (lport == 0) {
        log_debug("ERR(udp_destroy_sock): lport is 0");
        return 0;
    }

    port_binding_t pb = {};
    pb.netns = get_netns_from_sock(skp);
    pb.port = lport;
    remove_port_bind(&pb, &udp_port_bindings);
    return 0;
}

SEC("kprobe/udp_destroy_sock")
int BPF_BYPASSABLE_KPROBE(kprobe__udp_destroy_sock, struct sock *sk) {
    return handle_udp_destroy_sock(ctx, sk);
}

SEC("kprobe/udpv6_destroy_sock")
int BPF_BYPASSABLE_KPROBE(kprobe__udpv6_destroy_sock, struct sock *sk) {
    return handle_udp_destroy_sock(ctx, sk);
}

SEC("kprobe/inet_bind")
int BPF_BYPASSABLE_KPROBE(kprobe__inet_bind, struct socket *sock, struct sockaddr *addr) {
    log_debug("kprobe/inet_bind: sock=%p, umyaddr=%p", sock, addr);
    return sys_enter_bind(sock, addr);
}

SEC("kprobe/inet6_bind")
int BPF_BYPASSABLE_KPROBE(kprobe__inet6_bind, struct socket *sock, struct sockaddr *addr) {
    log_debug("kprobe/inet6_bind: sock=%p, umyaddr=%p", sock, addr);
    return sys_enter_bind(sock, addr);
}

SEC("kretprobe/inet_bind")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__inet_bind, __s64 ret) {
    log_debug("kretprobe/inet_bind: ret=%lld", ret);
    return sys_exit_bind(ret);
}

SEC("kretprobe/inet6_bind")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__inet6_bind, __s64 ret) {
    log_debug("kretprobe/inet6_bind: ret=%lld", ret);
    return sys_exit_bind(ret);
}

// Represents the parameters being passed to the tracepoint net/net_dev_queue
struct net_dev_queue_ctx {
    u64 unused;
    struct sk_buff *skb;
};

static __always_inline struct sock *sk_buff_sk(struct sk_buff *skb) {
    struct sock *sk = NULL;
#ifdef COMPILE_PREBUILT
    bpf_probe_read(&sk, sizeof(struct sock *), (char *)skb + offset_sk_buff_sock());
#elif defined(COMPILE_CORE) || defined(COMPILE_RUNTIME)
    BPF_CORE_READ_INTO(&sk, skb, sk);
#endif

    return sk;
}

#ifdef COMPILE_CORE
static __always_inline struct sock *sk_buff_sk_btf(struct sk_buff *skb) {
    return skb->sk;
}
#endif

// With btf set, skb must be a BTF-typed pointer (tp_btf argument).
static __always_inline int handle_net_dev_queue(struct sk_buff* skb, const bool btf) {
    struct sock *sk = BTF_OR_PROBE_READ(btf, sk_buff_sk, skb);
    if (!sk) {
        return 0;
    }

    conn_tuple_t skb_tup;
    bpf_memset(&skb_tup, 0, sizeof(conn_tuple_t));
    if (BTF_OR_PROBE_READ(btf, sk_buff_to_tcp_tuple, skb, &skb_tup) <= 0) {
        return 0;
    }

    if (!(skb_tup.metadata & CONN_TYPE_TCP)) {
        return 0;
    }

    conn_tuple_t sock_tup;
    // netns and pid stay zero: the map is keyed without them.
    if (!BTF_OR_PROBE_READ(btf, read_conn_tuple_no_netns, &sock_tup, sk, 0, CONN_TYPE_TCP)) {
        return 0;
    }

    if (!is_equal(&skb_tup, &sock_tup)) {
        // the key is normalized, but the value keeps the packet's orientation, with the socket's end as the
        // source: get_skb_tuple normalizes it and uses the orientation to tell the ends apart when the ports are
        // equal.
        // Look up first and write only when the entry is missing or differs, so the last value wins (a stale value,
        // e.g. from a reused 4-tuple, doesn't stick) without a write on every egress packet: the lookup doesn't take
        // the bucket lock that an update takes.
        normalize_tuple(&sock_tup);
        conn_tuple_t *cur = bpf_map_lookup_elem(&conn_tuple_to_socket_skb_conn_tuple, &sock_tup);
        if (!cur || !is_equal(cur, &skb_tup)) {
            bpf_map_update_with_telemetry(conn_tuple_to_socket_skb_conn_tuple, &sock_tup, &skb_tup, BPF_ANY);
        }
    }

    return 0;
}

#ifdef COMPILE_CORE
// Typed arguments let the verifier turn the skb and sock field reads into BPF_PROBE_MEM loads.
SEC("tp_btf/net_dev_queue")
int BPF_BYPASSABLE_PROG(tp_btf__net__net_dev_queue, struct sk_buff *skb) {
    if (!skb) {
        return 0;
    }

    return handle_net_dev_queue(skb, true);
}
#endif

// BPF_BYPASSABLE_PROG runs the bypass check before skb is loaded from ctx,
// so the injected bypass instructions cannot clobber it.
SEC("raw_tracepoint/net/net_dev_queue")
int BPF_BYPASSABLE_PROG(raw_tracepoint__net__net_dev_queue, struct sk_buff *skb) {
    if (!skb) {
        return 0;
    }

    return handle_net_dev_queue(skb, false);
}

SEC("tracepoint/net/net_dev_queue")
int tracepoint__net__net_dev_queue(struct net_dev_queue_ctx* ctx) {
    CHECK_BPF_PROGRAM_BYPASSED()
    struct sk_buff* skb = ctx->skb;
    if (!skb) {
        return 0;
    }

    return handle_net_dev_queue(skb, false);
}

// Kprobe fallback for kernels < 4.15 that don't support multiple tracepoint attachments
//
// Background:
// - On kernel >= 4.17: We use raw_tracepoint/net/net_dev_queue (most efficient)
// - On kernel >= 4.15 but < 4.17: We use tracepoint/net/net_dev_queue
// - On kernel < 4.15: Multiple tracepoint attachments fail with "file exists" error
//                      So we use a kprobe on the underlying kernel function instead
//
// The net/net_dev_queue tracepoint is triggered by dev_queue_xmit_nit() kernel function,
// which is called during packet transmission to notify monitoring tools.
// This allows us to correlate sk_buff data with socket information for protocol classification.

// kprobe on dev_queue_xmit_nit - kernel function that triggers net_dev_queue tracepoint
// Kernel function signature: void dev_queue_xmit_nit(struct sk_buff *skb, struct net_device *dev)
// This replaces:
// - raw_tracepoint/net/net_dev_queue
// - tracepoint/net/net_dev_queue
SEC("kprobe/dev_queue_xmit_nit")
int BPF_BYPASSABLE_KPROBE(kprobe__dev_queue_xmit_nit, struct sk_buff *skb) {
    if (!skb) {
        return 0;
    }

    return handle_net_dev_queue(skb, false);
}

char _license[] SEC("license") = "GPL";
