// Enables the handle_*_btf / *_btf wrappers in tracer/stats.h. The *_btf field and tuple readers in sock.h, netns.h,
// skb.h and stats.h are not gated by this define: they exist in every CO-RE object. Only the fentry/fexit/tp_btf
// handlers call *_btf helpers, with BTF pointers (arguments, return values, or pointers loaded directly from them, like
// skb->sk). The kprobe and raw tracepoint programs in this file keep the probe-read helpers.
// Never pass a *_btf helper a pointer that came from a map, a probe read or PT_REGS: the direct loads in its body
// are only valid on BTF-typed pointers, and the verifier rejects them otherwise, so the fentry tracer fails to load.
// With network_config.allow_kprobe_fallback (on by default), system-probe then loads the kprobe tracer instead, so
// the mistake shows up only as lost performance; with it off, the network tracer fails to start.
#define SOCK_PTR_IS_BTF
#include "ktypes.h"
#include "bpf_telemetry.h"
#include "bpf_endian.h"
#include "bpf_tracing.h"
#include "bpf_metadata.h"

#include "bpf_bypass.h"

#include "ip.h"
#include "ipv6.h"
#include "sock.h"
#include "skb.h"
#include "pid_tgid.h"

#include "tracer/tracer.h"
#include "tracer/events.h"
#include "tracer/bind.h"
#include "tracer/maps.h"
#include "tracer/stats.h"
#include "tracer/sk-counters.h"
#include "tracer/telemetry.h"
#include "tracer/port.h"

#include "protocols/classification/protocol-classification.h"
#include "protocols/tls/tls-certs.h"

#define TCP_SKB_CB(__skb)	((struct tcp_skb_cb *)&((__skb)->cb[0]))

// Plain hash: a per-CPU hash insert initializes a value for every possible
// CPU, an O(CPUs) cost on every UDP send. Entry and exit run in the same task,
// so the key needs no per-CPU slot.
BPF_HASH_MAP(udp_send_skb_args, u64, conn_tuple_t, 1024)

static __always_inline int read_conn_tuple_partial_from_flowi4(conn_tuple_t *t, struct flowi4 *fl4, u64 pid_tgid, metadata_mask_t type) {
    t->pid = GET_USER_MODE_PID(pid_tgid);
    t->metadata = type;

    // The flow is IPv4 and fl4 holds what the kernel actually sends with. The
    // failed socket read may have left IPv6 address bits (an AF_INET6 socket
    // sending to an IPv4-mapped address) or a source that a per-send override
    // (IP_PKTINFO/IPV6_PKTINFO) replaced, so take everything from fl4.
    t->saddr_h = 0;
    t->daddr_h = 0;
    t->saddr_l = fl4->saddr;
    t->daddr_l = fl4->daddr;

    if (t->saddr_l == 0 || t->daddr_l == 0) {
        log_debug("ERR(fl4): src/dst addr not set src:%llu,dst:%llu", t->saddr_l, t->daddr_l);
        return 0;
    }

    t->sport = bpf_ntohs(fl4->fl4_sport);
    t->dport = bpf_ntohs(fl4->fl4_dport);

    if (t->sport == 0 || t->dport == 0) {
        log_debug("ERR(fl4): src/dst port not set: src:%d, dst:%d", t->sport, t->dport);
        return 0;
    }

    return 1;
}

static __always_inline int read_conn_tuple_partial_from_flowi6(conn_tuple_t *t, struct flowi6 *fl6, u64 pid_tgid, metadata_mask_t type) {
    t->pid = GET_USER_MODE_PID(pid_tgid);
    t->metadata = type;

    // fl6 holds what the kernel actually sends with. The failed socket read may
    // have left the bound source, which a per-send override (IPV6_PKTINFO)
    // replaced, so take everything from fl6.
    struct in6_addr saddr = fl6->saddr;
    copy_in6_addr_from_stack(&t->saddr_h, &t->saddr_l, &saddr);
    struct in6_addr daddr = fl6->daddr;
    copy_in6_addr_from_stack(&t->daddr_h, &t->daddr_l, &daddr);

    if (!(t->saddr_h || t->saddr_l)) {
        log_debug("ERR(fl6): src addr not set src_l:%llu,src_h:%llu", t->saddr_l, t->saddr_h);
        return 0;
    }
    if (!(t->daddr_h || t->daddr_l)) {
        log_debug("ERR(fl6): dst addr not set dst_l:%llu,dst_h:%llu", t->daddr_l, t->daddr_h);
        return 0;
    }

    // Check if we can map IPv6 to IPv4
    if (is_ipv4_mapped_ipv6(t->saddr_h, t->saddr_l, t->daddr_h, t->daddr_l)) {
        t->metadata |= CONN_V4;
        t->saddr_h = 0;
        t->daddr_h = 0;
        t->saddr_l = (u32)(t->saddr_l >> 32);
        t->daddr_l = (u32)(t->daddr_l >> 32);
    } else {
        t->metadata |= CONN_V6;
    }

    t->sport = bpf_ntohs(fl6->fl6_sport);
    t->dport = bpf_ntohs(fl6->fl6_dport);

    if (t->sport == 0 || t->dport == 0) {
        log_debug("ERR(fl6): src/dst port not set: src:%d, dst:%d", t->sport, t->dport);
        return 0;
    }


    return 1;
}

SEC("fexit/tcp_sendmsg")
int BPF_PROG(tcp_sendmsg_exit, struct sock *sk, struct msghdr *msg, size_t size, int sent) {
    if (sent < 0) {
        log_debug("fexit/tcp_sendmsg: tcp_sendmsg err=%d", sent);
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("fexit/tcp_sendmsg: pid_tgid: %llu, sent: %d, sock: %p", pid_tgid, sent, sk);

    conn_tuple_t t = {};
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }

    struct tcp_sock *tp = tcp_sk_btf(sk);
    handle_tcp_stats_btf(&t, sk, tp, 0);

    __u32 packets_in = 0;
    __u32 packets_out = 0;
    get_tcp_segment_counts_btf(sk, tp, &packets_in, &packets_out);

    return handle_message(&t, sent, 0, CONN_DIRECTION_UNKNOWN, packets_out, packets_in, PACKET_COUNT_ABSOLUTE, sk);
}

SEC("fexit/tcp_sendpage")
int BPF_PROG(tcp_sendpage_exit, struct sock *sk, struct page *page, int offset, size_t size, int flags, int sent) {
    if (sent < 0) {
        log_debug("fexit/tcp_sendpage: err=%d", sent);
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("fexit/tcp_sendpage: pid_tgid: %llu, sent: %d, sock: %p", pid_tgid, sent, sk);

    conn_tuple_t t = {};
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }

    struct tcp_sock *tp = tcp_sk_btf(sk);
    handle_tcp_stats_btf(&t, sk, tp, 0);

    __u32 packets_in = 0;
    __u32 packets_out = 0;
    get_tcp_segment_counts_btf(sk, tp, &packets_in, &packets_out);

    return handle_message(&t, sent, 0, CONN_DIRECTION_UNKNOWN, packets_out, packets_in, PACKET_COUNT_ABSOLUTE, sk);
}

SEC("fexit/udp_sendpage")
int BPF_PROG(udp_sendpage_exit, struct sock *sk, struct page *page, int offset, size_t size, int flags, int sent) {
    if (sent < 0) {
        log_debug("fexit/udp_sendpage: err=%d", sent);
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("fexit/udp_sendpage: pid_tgid: %llu, sent: %d, sock: %p", pid_tgid, sent, sk);

    conn_tuple_t t = {};
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_UDP)) {
        return 0;
    }

    return handle_message(&t, sent, 0, CONN_DIRECTION_UNKNOWN, 1, 0, PACKET_COUNT_INCREMENT, sk);
}

SEC("fexit/tcp_recvmsg")
int BPF_PROG(tcp_recvmsg_exit, struct sock *sk, struct msghdr *msg, size_t len, int flags, int *addr_len, int copied) {
    if (copied < 0) { // error
        return 0;
    }
    // A peek leaves the data in the receive queue, and the receive that later
    // consumes it is counted. Counting the peek too would double the received bytes.
    if (flags & MSG_PEEK) {
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    return handle_tcp_recv_btf(pid_tgid, sk, copied);
}

// The addr_len argument was removed upstream after 7.0 and backported to some
// 7.0 distro kernels (e.g. Ubuntu 7.0.0-38), so this variant is selected by the
// BTF parameter count rather than the kernel version.
SEC("fexit/tcp_recvmsg")
int BPF_PROG(tcp_recvmsg_exit_no_addr_len, struct sock *sk, struct msghdr *msg, size_t len, int flags, int copied) {
    if (copied < 0) { // error
        return 0;
    }
    if (flags & MSG_PEEK) { // see tcp_recvmsg_exit
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    return handle_tcp_recv_btf(pid_tgid, sk, copied);
}

SEC("fexit/tcp_recvmsg")
int BPF_PROG(tcp_recvmsg_exit_pre_5_19_0, struct sock *sk, struct msghdr *msg, size_t len, int nonblock, int flags, int *addr_len, int copied) {
    if (copied < 0) { // error
        return 0;
    }
    if (flags & MSG_PEEK) { // see tcp_recvmsg_exit
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    return handle_tcp_recv_btf(pid_tgid, sk, copied);
}

SEC("fentry/tcp_close")
int BPF_PROG(tcp_close, struct sock *sk, long timeout) {
    conn_tuple_t t = {};
    u64 pid_tgid = bpf_get_current_pid_tgid();

    // Get network namespace id
    log_debug("fentry/tcp_close: kernel thread id: %llu, user mode pid: %llu", GET_KERNEL_THREAD_ID(pid_tgid), GET_USER_MODE_PID(pid_tgid));
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }
    log_debug("fentry/tcp_close: netns: %u, sport: %u, dport: %u", t.netns, t.sport, t.dport);

    // Pass the entry-time tuple to fexit/tcp_close for protocol-classification
    // cleanup. sk is guaranteed valid here; at fexit it may not be.
    if (is_protocol_classification_supported()) {
        store_tcp_close_args(pid_tgid, &t);
    }

    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = t};
    skp_conn.tup.pid = 0;

    // tcp_done already reported the failure of a connection it claimed (see claim_tcp_ongoing_connect_for_done)
    if (remove_tcp_ongoing_connect(&skp_conn) != TCP_ONGOING_CONNECT_DONE) {
        handle_tcp_failure_btf(sk, &t);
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
SEC("fentry/tcp_disconnect")
int BPF_PROG(tcp_disconnect, struct sock *sk, int flags) {
    conn_tuple_t t = {};
    u64 pid_tgid = bpf_get_current_pid_tgid();
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }
    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = t};
    skp_conn.tup.pid = 0;
    if (remove_tcp_ongoing_connect(&skp_conn) == TCP_ONGOING_CONNECT_REMOVED) {
        handle_tcp_failure_btf(sk, &t);
    }

    if (cleanup_conn(ctx, &t, sk) == 0) {
        increment_telemetry_count(tcp_close_connection_flush);
    }
    return 0;
}

// Socket-counters mode loads these instead of tcp_close and tcp_disconnect. Their work is split between
// a thin program and subprograms it calls one after the other, so the frames don't add up: in one frame,
// the socket-counters locals and cleanup_conn's conn_t exceed the verifier's 512-byte stack limit (6.8).

static __noinline int sk_counters_cleanup_conn(void *ctx, conn_tuple_t *t, struct sock *sk) {
    return cleanup_conn(ctx, t, sk);
}

static __noinline void sk_counters_store_tcp_close_args(u64 pid_tgid, conn_tuple_t *t) {
    store_tcp_close_args(pid_tgid, t);
}

static __noinline bool sk_counters_close_noinline(struct sock *sk, conn_tuple_t *t) {
    return sk_counters_close(sk, t);
}

// sk_counters_remove_ongoing_connect removes the connection's ongoing-connect entry, or tcp_done's claim
// marker, and returns which it found (see remove_tcp_ongoing_connect).
static __noinline int sk_counters_remove_ongoing_connect(struct sock *sk, conn_tuple_t *t) {
    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = *t};
    skp_conn.tup.pid = 0;
    return remove_tcp_ongoing_connect(&skp_conn);
}

// sk_counters_recover_noinline tracks a connection never tracked before (see sk_counters_recover)
static __noinline void sk_counters_recover_noinline(struct sock *sk, conn_tuple_t *t) {
    sk_counters_recover(sk, t);
}

static __noinline void sk_counters_handle_failure(struct sock *sk, conn_tuple_t *t) {
    handle_tcp_failure_btf(sk, t);
}

SEC("fentry/tcp_close")
int BPF_PROG(sk_counters_tcp_close, struct sock *sk, long timeout) {
    conn_tuple_t t = {};
    u64 pid_tgid = bpf_get_current_pid_tgid();
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }
    // pass the entry-time tuple to fexit/tcp_close for protocol-classification cleanup
    if (is_protocol_classification_supported()) {
        sk_counters_store_tcp_close_args(pid_tgid, &t);
    }
    // remove the entry (or tcp_done's claim marker) before any early return, so it doesn't stay in the map
    // until the userspace cleaner expires it
    int ongoing = sk_counters_remove_ongoing_connect(sk, &t);
    if (sk_counters_was_flushed(sk)) {
        // already reported by tcp_done or a poll; recording the failure again would report a duplicate
        return 0;
    }
    if (ongoing == TCP_ONGOING_CONNECT_DONE) {
        // tcp_done claimed the connection (see claim_tcp_ongoing_connect_for_done) and may still be recording its
        // failure on another CPU: flushing now would lose it. tcp_close takes the socket lock after this, which waits
        // for tcp_done, then destroys the closed socket, and the tcp_v4_destroy_sock backstop reports the connection.
        return 0;
    }
    // the connection is keyed by the pid that connected or accepted it, not the pid closing it, and its
    // final counters are written before the flush; t becomes that key
    sk_counters_recover_noinline(sk, &t);
    bool tracked = sk_counters_close_noinline(sk, &t);
    sk_counters_handle_failure(sk, &t);
    // marked before the flush, so a poll racing it doesn't recreate the entry the flush deletes
    if (tracked) {
        sk_counters_untrack(sk);
    }
    if (sk_counters_cleanup_conn(ctx, &t, sk) == 0) {
        increment_telemetry_count(tcp_close_connection_flush);
    }
    return 0;
}

SEC("fentry/tcp_disconnect")
int BPF_PROG(sk_counters_tcp_disconnect, struct sock *sk, int flags) {
    conn_tuple_t t = {};
    u64 pid_tgid = bpf_get_current_pid_tgid();
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }
    // the ongoing-connect entry is keyed by the tuple tcp_disconnect sees, before t becomes the tracked key
    int ongoing = sk_counters_remove_ongoing_connect(sk, &t);
    bool tracked = sk_counters_close_noinline(sk, &t);
    // a still-present entry means tcp_close hasn't reported a failure yet (see tcp_disconnect)
    if (ongoing == TCP_ONGOING_CONNECT_REMOVED) {
        sk_counters_handle_failure(sk, &t);
    }
    // marked before the flush, so a poll racing it doesn't recreate the entry the flush deletes
    if (tracked) {
        sk_counters_untrack(sk);
    }
    if (sk_counters_cleanup_conn(ctx, &t, sk) == 0) {
        increment_telemetry_count(tcp_close_connection_flush);
    }
    return 0;
}

SEC("fexit/tcp_close")
int BPF_PROG(tcp_close_exit, struct sock *sk, long timeout) {
    if (!is_protocol_classification_supported()) {
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    tcp_close_args_t *args = bpf_map_lookup_elem(&tcp_close_args, &pid_tgid);
    if (args == NULL) {
        return 0;
    }

    clean_protocol_classification(args, sk_counters_enabled());
    bpf_map_delete_elem(&tcp_close_args, &pid_tgid);
    return 0;
}

SEC("fentry/tcp_done")
int BPF_PROG(tcp_done, struct sock *sk) {
    conn_tuple_t t = {};

    if (!read_conn_tuple_btf(&t, sk, 0, CONN_TYPE_TCP)) {
        increment_telemetry_count(tcp_done_failed_tuple);
        return 0;
    }
    log_debug("fentry/tcp_done: netns: %u, sport: %u, dport: %u", t.netns, t.sport, t.dport);
    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = t};

    // The socket leaves its state for TCP_CLOSE here, so freeze the socket-counters sent bytes first,
    // even for connections this handler doesn't flush (e.g. a close that completed its FIN exchange).
    tcp_sk_counters_t *sto = sk_counters_lookup(sk);
    if (sto) {
        struct tcp_sock *tp = tcp_sk_btf(sk);
        if (tp) {
            sk_counters_freeze_sent(sk, tp, sto);
        }
    }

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

    bool untrack = false;
    if (sk_counters_enabled()) {
        // a failed connection that was never tracked (see sk_counters_recover) is tracked now
        if (!sto) {
            sk_counters_recover(sk, &t);
            sto = sk_counters_lookup(sk);
            struct tcp_sock *tp = tcp_sk_btf(sk);
            if (sto && tp) {
                sk_counters_freeze_sent(sk, tp, sto);
            }
        }
        if (sto) {
            t = sto->tup;
            unsigned char state = sk->__sk_common.skc_state;
            if (state == TCP_SYN_SENT || state == TCP_SYN_RECV) {
                // never established, so there is nothing to count: flush it below, now
                untrack = true;
            } else {
                // Record the failure under the connection's key and leave the flush to the next poll
                // (sk_counters_sync_iter), tcp_close or the tcp_v4_destroy_sock backstop, whichever comes
                // first: the connection is reported once, with its final counters, and this program
                // stays within the stack limit.
                if (handle_tcp_failure_btf(sk, &t)) {
                    sto->failed = 1;
                    // Clean up the classification under the NAT'd tuple now, as the syscall probes do
                    // here: the peer's flush can make userspace delete the conntrack entry that maps it
                    // before this connection is flushed. Merge the protocol into the connection first.
                    conn_stats_ts_t *cs = bpf_map_lookup_elem(&conn_stats, &t);
                    if (cs && is_protocol_classification_supported()) {
                        update_protocol_classification_information(&t, cs);
                    }
                    clean_skb_tuple_protocol_classification(&t);
                }
                return 0;
            }
        }
    }

    if (!handle_tcp_failure_btf(sk, &t)) {
        // not flushed here, so tcp_close must still flush it
        return 0;
    }
    if (untrack) {
        sk_counters_untrack(sk);
    }

    clean_skb_tuple_protocol_classification(&t);
    if (cleanup_conn(ctx, &t, sk) == 0) {
        increment_telemetry_count(tcp_done_connection_flush);
    }

    return 0;
}

static __always_inline int handle_udp_send(struct sock *sk, int sent) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    conn_tuple_t * t = bpf_map_lookup_elem(&udp_send_skb_args, &pid_tgid);
    if (!t) {
        return 0;
    }

    if (sent > 0) {
        log_debug("udp_sendmsg: sent: %d", sent);
        handle_message(t, sent, 0, CONN_DIRECTION_UNKNOWN, 1, 0, PACKET_COUNT_INCREMENT, sk);
    }

    bpf_map_delete_elem(&udp_send_skb_args, &pid_tgid);
    return 0;
}

// udp_send_skb is fentry-traceable (the SK tracer attaches fentry to it too).
// fentry gives typed access to the skb and resolved routing flow (flowi6), which
// carries the destination even for unconnected UDP sockets. We capture the tuple
// here and join it to the byte count at fexit/udpv6_sendmsg via udp_send_skb_args.
SEC("fentry/udp_v6_send_skb")
int BPF_PROG(udp_v6_send_skb_entry, struct sk_buff *skb, struct flowi6 *fl6) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct sock *sk = skb->sk;
    conn_tuple_t t;
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_UDP) &&
        !read_conn_tuple_partial_from_flowi6(&t, fl6, pid_tgid, CONN_TYPE_UDP)) {
        goto miss;
    }

    bpf_map_update_elem(&udp_send_skb_args, &pid_tgid, &t, BPF_ANY);
    return 0;

 miss:
    increment_telemetry_count(udp_send_missed);
    return 0;
}

SEC("fexit/udpv6_sendmsg")
int BPF_PROG(udpv6_sendmsg_exit, struct sock *sk, struct msghdr *msg, size_t len, int sent) {
    return handle_udp_send(sk, sent);
}

// See udp_v6_send_skb_entry above: fentry capture of the resolved IPv4 flow,
// joined to the byte count at fexit/udp_sendmsg via udp_send_skb_args.
SEC("fentry/udp_send_skb")
int BPF_PROG(udp_send_skb_entry, struct sk_buff *skb, struct flowi4 *fl4) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    struct sock *sk = skb->sk;
    conn_tuple_t t;
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_UDP) &&
        !read_conn_tuple_partial_from_flowi4(&t, fl4, pid_tgid, CONN_TYPE_UDP)) {
        goto miss;
    }

    bpf_map_update_elem(&udp_send_skb_args, &pid_tgid, &t, BPF_ANY);
    return 0;

 miss:
    increment_telemetry_count(udp_send_missed);
    return 0;
}

SEC("fexit/udp_sendmsg")
int BPF_PROG(udp_sendmsg_exit, struct sock *sk, struct msghdr *msg, size_t len, int sent) {
    return handle_udp_send(sk, sent);
}

static __always_inline int handle_udp_recvmsg(struct sock *sk, int flags) {
    if (flags & MSG_PEEK) {
        return 0;
    }
    // keep track of non-peeking calls, since skb_free_datagram_locked doesn't have that argument
    u64 pid_tgid = bpf_get_current_pid_tgid();
    udp_recv_sock_t t = {};
    bpf_map_update_with_telemetry(udp_recv_sock, &pid_tgid, &t, BPF_ANY);
    return 0;
}

static __always_inline int handle_udp_recvmsg_ret() {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    bpf_map_delete_elem(&udp_recv_sock, &pid_tgid);
    return 0;
}

SEC("fentry/udp_recvmsg")
int BPF_PROG(udp_recvmsg, struct sock *sk, struct msghdr *msg, size_t len, int flags) {
    log_debug("fentry/udp_recvmsg: flags: %x", flags);
    return handle_udp_recvmsg(sk, flags);
}

SEC("fentry/udp_recvmsg")
int BPF_PROG(udp_recvmsg_pre_5_19_0, struct sock *sk, struct msghdr *msg, size_t len, int noblock, int flags) {
    log_debug("fentry/udp_recvmsg (pre-5.19): flags: %x", flags);
    return handle_udp_recvmsg(sk, flags);
}

SEC("fentry/udpv6_recvmsg")
int BPF_PROG(udpv6_recvmsg, struct sock *sk, struct msghdr *msg, size_t len, int flags) {
    log_debug("fentry/udpv6_recvmsg: flags: %x", flags);
    return handle_udp_recvmsg(sk, flags);
}

SEC("fentry/udpv6_recvmsg")
int BPF_PROG(udpv6_recvmsg_pre_5_19_0, struct sock *sk, struct msghdr *msg, size_t len, int noblock, int flags) {
    log_debug("fentry/udpv6_recvmsg (pre-5.19): flags: %x", flags);
    return handle_udp_recvmsg(sk, flags);
}

SEC("fexit/udp_recvmsg")
int BPF_PROG(udp_recvmsg_exit, struct sock *sk, struct msghdr *msg, size_t len,
             int flags, int *addr_len,
             int copied) {
    return handle_udp_recvmsg_ret();
}

// see tcp_recvmsg_exit_no_addr_len
SEC("fexit/udp_recvmsg")
int BPF_PROG(udp_recvmsg_exit_no_addr_len, struct sock *sk, struct msghdr *msg, size_t len, int flags, int copied) {
    return handle_udp_recvmsg_ret();
}

SEC("fexit/udp_recvmsg")
int BPF_PROG(udp_recvmsg_exit_pre_5_19_0, struct sock *sk, struct msghdr *msg, size_t len, int noblock,
             int flags, int *addr_len,
             int copied) {
    return handle_udp_recvmsg_ret();
}

SEC("fexit/udpv6_recvmsg")
int BPF_PROG(udpv6_recvmsg_exit, struct sock *sk, struct msghdr *msg, size_t len,
             int flags, int *addr_len,
             int copied) {
    return handle_udp_recvmsg_ret();
}

// see tcp_recvmsg_exit_no_addr_len
SEC("fexit/udpv6_recvmsg")
int BPF_PROG(udpv6_recvmsg_exit_no_addr_len, struct sock *sk, struct msghdr *msg, size_t len, int flags, int copied) {
    return handle_udp_recvmsg_ret();
}

SEC("fexit/udpv6_recvmsg")
int BPF_PROG(udpv6_recvmsg_exit_pre_5_19_0, struct sock *sk, struct msghdr *msg, size_t len, int noblock,
             int flags, int *addr_len,
             int copied) {
    return handle_udp_recvmsg_ret();
}

SEC("fentry/skb_free_datagram_locked")
int BPF_PROG(skb_free_datagram_locked, struct sock *sk, struct sk_buff *skb) {
    return handle_skb_consume_udp_btf(sk, skb, 0);
}

SEC("fentry/__skb_free_datagram_locked")
int BPF_PROG(__skb_free_datagram_locked, struct sock *sk, struct sk_buff *skb, int len) {
    return handle_skb_consume_udp_btf(sk, skb, len);
}

SEC("fentry/skb_consume_udp")
int BPF_PROG(skb_consume_udp, struct sock *sk, struct sk_buff *skb, int len) {
    return handle_skb_consume_udp_btf(sk, skb, len);
}

SEC("fexit/tcp_retransmit_skb")
int BPF_PROG(tcp_retransmit_skb_exit, struct sock *sk, struct sk_buff *skb, int segs, int err) {
    log_debug("fexit/tcp_retransmit");
    if (err != 0) {
        return 0;
    }

    u16 skb_pcount = TCP_SKB_CB(skb)->tcp_gso_segs;
    return handle_retransmit_btf(sk, skb_pcount);
}

SEC("fentry/tcp_connect")
int BPF_PROG(tcp_connect, struct sock *sk) {
    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("fentry/tcp_connect: kernel thread id: %llu, user mode pid: %llu", GET_KERNEL_THREAD_ID(pid_tgid), GET_USER_MODE_PID(pid_tgid));

    conn_tuple_t t = {};
    if (!read_conn_tuple_btf(&t, sk, 0, CONN_TYPE_TCP)) {
        increment_telemetry_count(tcp_connect_failed_tuple);
        return 0;
    }

    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = t};
    pid_ts_t pid_ts = {.pid_tgid = pid_tgid, .timestamp = bpf_ktime_get_ns()};
    bpf_map_update_with_telemetry(tcp_ongoing_connect_pid, &skp_conn, &pid_ts, BPF_ANY);

    return 0;
}

// Backstop for socket counters: every TCP socket (IPv6 included) is destroyed through here, with its
// counters still valid. A tracked socket still has its record only if no close path flushed it, e.g. when
// a tcp_close run was skipped (fentry recursion guard). Without this its connection would keep the bytes
// of the last poll, or none, and stay open until it expires.
SEC("fentry/tcp_v4_destroy_sock")
int BPF_PROG(sk_counters_tcp_destroy_sock, struct sock *sk) {
    conn_tuple_t t = {};
    if (!sk_counters_close_noinline(sk, &t)) {
        return 0;
    }
    sk_counters_untrack(sk);
    if (sk_counters_cleanup_conn(ctx, &t, sk) == 0) {
        increment_telemetry_count(tcp_close_connection_flush);
    }
    return 0;
}

SEC("fexit/tcp_connect")
int BPF_PROG(sk_counters_tcp_connect_exit, struct sock *sk, int ret) {
    if (ret != 0) {
        return 0;
    }
    sk_counters_track_connect(sk, bpf_get_current_pid_tgid());
    return 0;
}

SEC("fentry/tcp_finish_connect")
int BPF_PROG(tcp_finish_connect, struct sock *sk, struct sk_buff *skb, int rc) {
    conn_tuple_t t = {};
    if (!read_conn_tuple_btf(&t, sk, 0, CONN_TYPE_TCP)) {
        increment_telemetry_count(tcp_finish_connect_failed_tuple);
        return 0;
    }
    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = t};
    pid_ts_t *pid_tgid_p = bpf_map_lookup_elem(&tcp_ongoing_connect_pid, &skp_conn);
    if (!pid_tgid_p) {
        return 0;
    }
    u64 pid_tgid = pid_tgid_p->pid_tgid;
    t.pid = GET_USER_MODE_PID(pid_tgid);
    log_debug("fentry/tcp_finish_connect: kernel thread id: %llu, user mode pid: %llu", GET_KERNEL_THREAD_ID(pid_tgid), GET_USER_MODE_PID(pid_tgid));

    struct tcp_sock *tp = tcp_sk_btf(sk);
    handle_tcp_stats_btf(&t, sk, tp, TCP_ESTABLISHED);
    handle_message(&t, 0, 0, CONN_DIRECTION_OUTGOING, 0, 0, PACKET_COUNT_NONE, sk);
    // normally already tracked from tcp_connect, which couldn't know the receive baseline yet
    if (sk_counters_enabled() && tp) {
        tcp_sk_counters_t *sto = sk_counters_lookup(sk);
        if (sto) {
            sk_counters_set_recv_base(tp, sto);
        } else {
            sk_counters_track(sk, tp, &t, false);
        }
    }

    log_debug("fentry/tcp_connect: netns: %u, sport: %u, dport: %u", t.netns, t.sport, t.dport);

    return 0;
}

static __always_inline int handle_inet_csk_accept_exit(struct sock *sk) {
    if (sk == NULL) {
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("fexit/inet_csk_accept: kernel thread id: %llu, user mode pid: %llu", GET_KERNEL_THREAD_ID(pid_tgid), GET_USER_MODE_PID(pid_tgid));

    conn_tuple_t t = {};
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }
    struct tcp_sock *tp = tcp_sk_btf(sk);
    handle_tcp_stats_btf(&t, sk, tp, TCP_ESTABLISHED);
    handle_message(&t, 0, 0, CONN_DIRECTION_INCOMING, 0, 0, PACKET_COUNT_NONE, sk);
    if (sk_counters_enabled()) {
        sk_counters_track(sk, tp, &t, true);
    }

    port_binding_t pb = {};
    pb.netns = t.netns;
    pb.port = t.sport;
    add_port_bind(&pb, port_bindings);

    // tcp_close and tcp_done look this entry up with a zero pid, as in the kprobe
    // tracer (tcp_done can run without process context), so key it with one too
    skp_conn_tuple_t skp_conn = {.sk = sk, .tup = t};
    skp_conn.tup.pid = 0;
    pid_ts_t pid_ts = {.pid_tgid = pid_tgid, .timestamp = bpf_ktime_get_ns()};
    bpf_map_update_with_telemetry(tcp_ongoing_connect_pid, &skp_conn, &pid_ts, BPF_ANY);
    log_debug("fexit/inet_csk_accept: netns: %u, sport: %u, dport: %u", t.netns, t.sport, t.dport);
    return 0;
}

SEC("fexit/inet_csk_accept")
int BPF_PROG(inet_csk_accept_exit_pre_6_10_0, struct sock *_sk, int flags, int *err, bool kern, struct sock *sk) {
    return handle_inet_csk_accept_exit(sk);
}

SEC("fexit/inet_csk_accept")
int BPF_PROG(inet_csk_accept_exit, struct sock *_sk, struct proto_accept_arg *arg, struct sock *sk) {
    return handle_inet_csk_accept_exit(sk);
}

SEC("fentry/inet_csk_listen_stop")
int BPF_PROG(inet_csk_listen_stop_enter, struct sock *sk) {
    __u16 lport = read_sport_btf(sk);
    if (lport == 0) {
        log_debug("ERR(inet_csk_listen_stop): lport is 0 ");
        return 0;
    }

    port_binding_t pb = {};
    pb.netns = get_netns_from_sock_btf(sk);
    pb.port = lport;
    remove_port_bind(&pb, &port_bindings);
    log_debug("fentry/inet_csk_listen_stop: net ns: %u, lport: %u", pb.netns, pb.port);
    return 0;
}

static __always_inline int handle_udp_destroy_sock(void *ctx, struct sock *sk) {
    conn_tuple_t tup = {};
    u64 pid_tgid = bpf_get_current_pid_tgid();
    int valid_tuple = read_conn_tuple_btf(&tup, sk, pid_tgid, CONN_TYPE_UDP);

    __u16 lport = 0;
    if (valid_tuple) {
        cleanup_conn(ctx, &tup, sk);
        lport = tup.sport;
    } else {
        // get the port for the current sock
        lport = read_sport_btf(sk);
    }

    if (lport == 0) {
        log_debug("ERR(udp_destroy_sock): lport is 0");
        return 0;
    }

    port_binding_t pb = {};
    pb.netns = get_netns_from_sock_btf(sk);
    pb.port = lport;
    remove_port_bind(&pb, &udp_port_bindings);

    log_debug("fentry/udp_destroy_sock: port %d marked as closed", lport);

    return 0;
}

SEC("fentry/udp_destroy_sock")
int BPF_PROG(udp_destroy_sock, struct sock *sk) {
    return handle_udp_destroy_sock(ctx, sk);
}

SEC("fentry/udpv6_destroy_sock")
int BPF_PROG(udpv6_destroy_sock, struct sock *sk) {
    return handle_udp_destroy_sock(ctx, sk);
}

SEC("fentry/inet_bind")
int BPF_PROG(inet_bind_enter, struct socket *sock, struct sockaddr *uaddr, int addr_len) {
    log_debug("fentry/inet_bind");
    return sys_enter_bind(sock, uaddr);
}

SEC("fentry/inet6_bind")
int BPF_PROG(inet6_bind_enter, struct socket *sock, struct sockaddr *uaddr, int addr_len) {
    log_debug("fentry/inet6_bind");
    return sys_enter_bind(sock, uaddr);
}

SEC("fexit/inet_bind")
int BPF_PROG(inet_bind_exit, struct socket *sock, struct sockaddr *uaddr, int addr_len, int rc) {
    log_debug("fexit/inet_bind: rc=%d", rc);
    return sys_exit_bind(rc);
}

SEC("fexit/inet6_bind")
int BPF_PROG(inet6_bind_exit, struct socket *sock, struct sockaddr *uaddr, int addr_len, int rc) {
    log_debug("fexit/inet6_bind: rc=%d", rc);
    return sys_exit_bind(rc);
}

// Writes every tracked socket's counters into its connection's map entries. Userspace runs it before
// each read of conn_stats. Attached by userspace with the tcp_sk_counters map.
SEC("iter/bpf_sk_storage_map")
int sk_counters_sync_iter(struct bpf_iter__bpf_sk_storage_map *ctx) {
    struct sock *sk = ctx->sk;
    tcp_sk_counters_t *sto = ctx->value;
    if (!sk || !sto) {
        return 0;
    }
    // One byte of output per socket, so that a read() returns once it has filled the reader's buffer: an
    // iterator that writes nothing walks up to a million sockets in one read, without rescheduling.
    bpf_seq_write(ctx->meta->seq, &sto->flushed, 1);
    // flushed, then ready: see sk_counters_reset
    if (sto->flushed) {
        return 0;
    }
    barrier();
    if (!sto->ready) {
        return 0;
    }
    struct tcp_sock *tp = bpf_skc_to_tcp_sock(sk);
    if (!tp) {
        return 0;
    }
    sk_counters_sync(sk, tp, sto, false);
    if (sto->failed) {
        // flush a failed connection whose socket the application hasn't closed yet, as tcp_done does
        // with the syscall probes
        // (tcp_done already cleaned up the classification under the NAT'd tuple)
        conn_tuple_t t = sto->tup;
        // marked first, which narrows (without an atomic on a byte, can't close) the race with a tcp_close
        // flushing it too
        sto->flushed = 1;
        cleanup_conn(ctx, &t, sk);
    }
    return 0;
}

// Starts tracking the TCP connections that existed before the tracer. Run once at startup.
SEC("iter/task_file")
int sk_counters_init_iter(struct bpf_iter__task_file *ctx) {
    struct task_struct *task = ctx->task;
    struct file *file = ctx->file;
    if (!task || !file) {
        return 0;
    }
    struct socket *sock = bpf_sock_from_file(file);
    if (!sock) {
        return 0;
    }
    struct sock *sk = sock->sk;
    if (!sk || sk->sk_protocol != IPPROTO_TCP) {
        return 0;
    }
    sk_counters_track_existing(sk, task->tgid);
    return 0;
}

// tcp_read_sock fexit probe — fexit gives us both args and return value,
// so no fentry entry probe is needed
SEC("fexit/tcp_read_sock")
int BPF_PROG(tcp_read_sock_exit, struct sock *sk, read_descriptor_t *desc, sk_read_actor_t recv_actor, int recv) {
    if (recv < 0) {
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    return handle_tcp_recv_btf(pid_tgid, sk, recv);
}

// Protocol classification socket filters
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

static __always_inline struct sock *fentry_sk_buff_sk(struct sk_buff *skb) {
    struct sock *sk = NULL;
    BPF_CORE_READ_INTO(&sk, skb, sk);
    return sk;
}

static __always_inline struct sock *fentry_sk_buff_sk_btf(struct sk_buff *skb) {
    return skb->sk;
}

// With btf set, skb must be a BTF-typed pointer (tp_btf argument).
static __always_inline int fentry_handle_net_dev_queue(struct sk_buff* skb, const bool btf) {
    struct sock *sk = BTF_OR_PROBE_READ(btf, fentry_sk_buff_sk, skb);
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

// Preferred over the raw tracepoint when the kernel can load it.
SEC("tp_btf/net_dev_queue")
int BPF_PROG(tp_btf__net__net_dev_queue, struct sk_buff *skb) {
    if (!skb) {
        return 0;
    }
    return fentry_handle_net_dev_queue(skb, true);
}

// fentry requires 5.8+ which always supports raw tracepoints (4.17+),
// so no tracepoint or kprobe fallbacks are needed.
SEC("raw_tracepoint/net/net_dev_queue")
int BPF_PROG(raw_tracepoint__net__net_dev_queue, struct sk_buff *skb) {
    if (!skb) {
        return 0;
    }
    return fentry_handle_net_dev_queue(skb, false);
}

// tcp_enter_loss, tcp_enter_recovery, and tcp_send_probe0 are static kernel
// functions (not exported via BTF), so they must use kprobes even in the
// fentry tracer. They fire from kernel timer/softirq context. The shared
// helpers in tracer/stats.h handle the map lookup and atomic increment.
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

char _license[] SEC("license") = "GPL";
