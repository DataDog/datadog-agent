#ifndef __SK_CONN_H
#define __SK_CONN_H

#include "ktypes.h"
#include "bpf_helpers.h"
#include "bpf_core_read.h"

#include "defs.h"
#include "sk.h"
#include "tracer/tracer.h"

static __always_inline int create_tcp_conn(conn_t *conn, struct sock *sk, sk_tcp_stats_t *sk_stats, struct task_struct *task) {
    struct tcp_sock *tp = bpf_skc_to_tcp_sock(sk);
    if (!tp) {
        return 0;
    }

    if (sk_stats) {
        copy_conn_tuple(&conn->tup, &sk_stats->tup);
    }
    if (!read_conn_tuple_sk(&conn->tup, sk)) {
        return 0;
    }
    // The socket's pid is stored in sk_stats at connect or accept, or by the startup snapshot
    // (bpf_iter__task_file_initial_sockets) for a socket created before system-probe started.
    // It's missing when none of them saw the socket, e.g. one connected while system-probe was
    // starting, whose storage a later hook created. Then only an iterated task tells who owns the
    // socket, and bpf_iter__task_file_socket stores it, for the events sent later. The other
    // callers run in the orphan iterator (system-probe) or when the kernel ends the connection or
    // destroys the socket (often from a softirq or a timer, in whatever task it interrupted), so
    // the current task isn't the socket's owner there, and pid 0 is reported rather than a wrong
    // one. tcp_close_entry stores the pid of the closing process if it's still missing then.
    if (!conn->tup.pid && task) {
        conn->tup.pid = task->tgid;
    }
    conn->tup.metadata |= CONN_TYPE_TCP;

    conn->tcp_stats.rtt = tp->srtt_us >> 3;
    conn->tcp_stats.rtt_var = tp->mdev_us >> 2;
    conn->tcp_stats.retransmits = tp->total_retrans;
    conn->tcp_stats.reord_seen = tp->reord_seen;
    conn->tcp_stats.rcv_ooopack = tp->rcv_ooopack;
    conn->tcp_stats.delivered_ce = tp->delivered_ce;
    conn->tcp_stats.ecn_negotiated = tp->ecn_flags & TCP_ECN_OK;

    conn->conn_stats.sent_bytes = tp->bytes_sent;
    conn->conn_stats.recv_bytes = tp->bytes_received;
    conn->conn_stats.sent_packets = tp->segs_out;
    conn->conn_stats.recv_packets = tp->segs_in;
    conn->conn_stats.timestamp = tp->tcp_mstamp * NSEC_PER_USEC;
    conn->conn_stats.cookie = (__u32)(bpf_get_socket_cookie(sk) & 0xFFFFFFFF);
    // TODO conn->conn_stats.protocol_stack
    // TODO conn->conn_stats.tls_tags
    // TODO conn->conn_stats.cert_id

    if (sk_stats) {
        conn->tcp_stats.failure_reason = sk_stats->failure_reason;
        conn->tcp_stats.state_transitions = sk_stats->state_transitions;
        conn->tcp_stats.tcp_event_stats = sk_stats->tcp_event_stats;
        conn->conn_stats.duration = bpf_ktime_get_ns() - sk_stats->start_ns;
        conn->conn_stats.direction = sk_stats->direction;

        // offset absolute counters with initial values read
        conn->conn_stats.sent_bytes -= sk_stats->initial.sent_bytes;
        conn->conn_stats.recv_bytes -= sk_stats->initial.recv_bytes;
        conn->conn_stats.sent_packets -= sk_stats->initial.sent_packets;
        conn->conn_stats.recv_packets -= sk_stats->initial.recv_packets;
        conn->tcp_stats.retransmits -= sk_stats->initial.retransmits;
        conn->tcp_stats.reord_seen -= sk_stats->initial.reord_seen;
        conn->tcp_stats.rcv_ooopack -= sk_stats->initial.rcv_ooopack;
        conn->tcp_stats.delivered_ce -= sk_stats->initial.delivered_ce;
    }
    return 1;
}

// clear_close_state_for_listing removes what the hooks record about the end of the connection from
// a connection the iterators list as active: TCP_CLOSE, and the failure reason (e.g. ECONNRESET).
// The iterators skip the sockets whose close event was sent, which tcp_done does as soon as the
// kernel closes the connection, but a listed socket can still carry them: tcp_close records a
// failure (sk_err, or a cancelled connect) on a socket the orphan iterator lists until it's
// destroyed, and a connection can reach TCP_CLOSE without tcp_done (sockops sets the bit), e.g.
// when tcp_close resets it or tcp_v4_connect fails, before the socket is destroyed. If an active row carried TCP_CLOSE, a
// check would count the close then, and the close event would add nothing. If it carried the
// failure, every check that lists the socket would report it again, as failures are counted per
// row rather than as deltas. Only the close event reports the connection closed and its failure,
// see send_tcp_close_event. Both stay in sk_stats, which the hooks and the close event still read.
static __always_inline void clear_close_state_for_listing(conn_t *conn) {
    conn->tcp_stats.state_transitions &= ~(1 << TCP_CLOSE);
    conn->tcp_stats.failure_reason = 0;
}

static __always_inline int create_udp_conn(conn_t *conn, struct sock *sk, sk_udp_stats_t *sk_stats, struct task_struct *task) {
    if (sk_stats) {
        copy_conn_tuple(&conn->tup, &sk_stats->tup);
    }
    if (!read_conn_tuple_sk(&conn->tup, sk)) {
        return 0;
    }
    if (!conn->tup.pid) {
        conn->tup.pid = task ? task->tgid : GET_USER_MODE_PID(bpf_get_current_pid_tgid());
    }
    conn->tup.metadata |= CONN_TYPE_UDP;
    conn->conn_stats.cookie = (__u32)(bpf_get_socket_cookie(sk) & 0xFFFFFFFF);
    // TODO conn->conn_stats.protocol_stack
    // TODO conn->conn_stats.tls_tags
    // TODO conn->conn_stats.cert_id

    if (sk_stats) {
        conn->conn_stats.duration = bpf_ktime_get_ns() - sk_stats->start_ns;
        conn->conn_stats.direction = sk_stats->direction;
        conn->conn_stats.sent_bytes = sk_stats->sent_bytes;
        conn->conn_stats.recv_bytes = sk_stats->recv_bytes;
        conn->conn_stats.sent_packets = sk_stats->sent_packets;
        conn->conn_stats.recv_packets = sk_stats->recv_packets;
        conn->conn_stats.timestamp = sk_stats->timestamp_ns;
        conn->conn_stats.flags = sk_stats->flags;
    }
    return 1;
}

SEC("iter/task_file")
int bpf_iter__task_file_socket(struct bpf_iter__task_file *ctx) {
    struct task_struct *task = ctx->task;
    struct file *file = ctx->file;
    struct seq_file *seq = ctx->meta->seq;
    if (!task || !file) {
        return 0;
    }
    struct socket *sock = bpf_sock_from_file(file);
    if (!sock) {
        return 0;
    }
    struct sock *sk = sock->sk;
    if (!is_protocol_family_enabled(sk)) {
        return 0;
    }

    conn_t conn = {};
    if (sk->sk_protocol == IPPROTO_TCP || sk->sk_protocol == IPPROTO_MPTCP) {
        log_debug("iterate tcp: sk=%p pid=%d", sk, task->tgid);
        sk_tcp_stats_t *sk_stats = bpf_sk_storage_get(&sk_tcp_stats, sk, 0, 0);
        if (sk_stats && sk_stats->close_sent) {
            // the connection was reported closed (ended by the kernel, or disconnected), and the
            // socket not connected again
            return 0;
        }
        if (sk_stats && !sk_stats->tup.pid) {
            // No hook stored the socket's owner (see create_tcp_conn), so store the first one
            // listed: the close event is sent from tcp_done or the socket's destruction, which
            // don't run in the owner's task. A socket shared by several processes keeps the first
            // one seen, as with connect and accept.
            sk_stats->tup.pid = task->tgid;
        }
        if (!create_tcp_conn(&conn, sk, sk_stats, task)) {
            return 0;
        }
        clear_close_state_for_listing(&conn);
    } else if (sk->sk_protocol == IPPROTO_UDP) {
        log_debug("iterate udp: sk=%p pid=%d", sk, task->tgid);
        sk_udp_stats_t *sk_stats = bpf_sk_storage_get(&sk_udp_stats, sk, 0, 0);
        if (!create_udp_conn(&conn, sk, sk_stats, task)) {
            return 0;
        }
    }

    if (!conn.tup.pid) {
        conn.tup.pid = task->tgid;
    }
    bpf_seq_write(seq, &conn, sizeof(conn_t));
    return 0;
}

static __always_inline bool is_sock_dead(struct sock *sk) {
    unsigned long flags = BPF_CORE_READ(sk, __sk_common.skc_flags);
    return flags & (1UL << SOCK_DEAD);
}

// bpf_iter__sk_storage_map_tcp_orphans lists the TCP sockets the application has closed, but
// the kernel is still tearing down (FIN_WAIT, CLOSING, LAST_ACK). They have no file anymore,
// so bpf_iter__task_file_socket doesn't find them, and their close event is only sent once
// the kernel ends the connection (tcp_done) or destroys them, see send_tcp_close_event. It is
// attached to the sk_tcp_stats map.
//
// That includes a socket whose tcp_close is still running: with SO_LINGER, tcp_close waits (up
// to the linger time) for the queued data to be sent before orphaning the socket, and the file
// is already gone from the fd table by then.
//
// The file is removed from the fd table before tcp_close runs, so a socket can't be listed by both
// iterators for that reason. It can be if the application closes it between the two iterations of
// a check, in which case userspace keeps a single entry for the socket's cookie (mergeByCookie).
SEC("iter/bpf_sk_storage_map")
int bpf_iter__sk_storage_map_tcp_orphans(struct bpf_iter__bpf_sk_storage_map *ctx) {
    struct sock *sk = ctx->sk;
    sk_tcp_stats_t *sk_stats = ctx->value;
    if (!sk || !sk_stats) {
        return 0;
    }
    if (sk_stats->close_sent) {
        return 0;
    }
    // app_closed is set at the start of tcp_close, and SOCK_DEAD by sock_orphan, when tcp_close
    // detaches the socket from its file. SOCK_DEAD is still needed for the sockets that are
    // orphaned by __tcp_close without going through tcp_close, such as the MPTCP subflows that
    // __mptcp_close_ssk disposes of. The children a listener had not accepted yet when it was
    // closed (inet_child_forget) are not among them: they go through tcp_disconnect first, which
    // sends their close event and sets close_sent.
    if (!sk_stats->app_closed && !is_sock_dead(sk)) {
        return 0;
    }
    if (!is_protocol_family_enabled(sk)) {
        return 0;
    }

    conn_t conn = {};
    if (!create_tcp_conn(&conn, sk, sk_stats, NULL)) {
        return 0;
    }
    clear_close_state_for_listing(&conn);
    bpf_seq_write(ctx->meta->seq, &conn, sizeof(conn_t));
    return 0;
}

#endif
