#ifndef __TRACER_SK_COUNTERS_H
#define __TRACER_SK_COUNTERS_H

// TCP "socket counters" mode for the fentry tracer (network_config.tcp_stats_source: socket_counters).
//
// Instead of running fexit programs on every tcp_sendmsg/tcp_recvmsg/tcp_sendpage/tcp_read_sock/
// tcp_retransmit_skb call, the tracer reads the kernel's own per-socket counters from struct tcp_sock:
// - when a connection is created (tcp_connect, tcp_finish_connect, inet_csk_accept, or the startup task_file walk for
//   pre-existing sockets) it stores the connection tuple and baselines in sk_storage;
// - before each userspace poll, an iter/bpf_sk_storage_map program walks every tracked socket and writes
//   the current counters into the usual conn_stats / tcp_stats / tcp_retransmits entries;
// - the close paths (tcp_close, tcp_disconnect, the tcp_v4_destroy_sock backstop) do the same right before
//   cleanup_conn; tcp_done freezes the sent bytes and leaves the flush to them, or to the next poll for a failure.
//
// Everything written is an absolute value derived from the socket, so a poll racing a close on another
// CPU can't double count. It can still write an older sample over the close's, which then flushes it: a
// poll re-checks flushed just before writing to narrow that window, but without the socket lock it can't
// close it.
//
// Only included by co-re/tracer-fentry.c: every sock pointer here must be a BTF pointer.

#include "ktypes.h"
#include "bpf_helpers.h"
#include "bpf_telemetry.h"
#include "map-defs.h"

#include "tracer/tracer.h"
#include "tracer/maps.h"
#include "tracer/stats.h"

// sent_bytes semantics (tcp_socket_counters_sent_bytes)
#define SK_COUNTERS_SENT_APP 0   // bytes the application wrote (write_seq), same as summing tcp_sendmsg returns
#define SK_COUNTERS_SENT_ACKED 1 // bytes the peer acknowledged (bytes_acked)
#define SK_COUNTERS_SENT_WIRE 2  // bytes put on the wire, retransmits included (bytes_sent), like the sk tracer

// recv_bytes semantics (tcp_socket_counters_recv_bytes)
#define SK_COUNTERS_RECV_APP 0      // bytes the application read (copied_seq), same as summing tcp_recvmsg returns
#define SK_COUNTERS_RECV_RECEIVED 1 // in-order bytes the kernel received, read or not (bytes_received)

typedef struct {
    // conn_stats key of this connection, including the pid of the task that connected or accepted
    conn_tuple_t tup;
    // values of the socket counters when tracking started
    __u64 base_bytes_acked;
    __u64 base_bytes_received;
    __u64 base_bytes_sent;
    __u32 base_write_seq;
    __u32 base_copied_seq;
    __u32 base_total_retrans;
    // base_copied_seq is derived on first use (an active open tracked at tcp_connect, before the peer's
    // initial sequence number is known)
    __u8 recv_base_lazy;
    // sent_bytes was frozen at tcp_done: after it the socket is in TCP_CLOSE, which no longer tells whether
    // write_seq includes a FIN
    __u8 sent_frozen;
    // the connection was flushed by a close path. The record is kept until the socket is freed (instead
    // of deleted) so that tcp_close can tell a flushed connection from one that was never tracked.
    __u8 flushed;
    // tcp_done recorded a failure; the next poll flushes the connection if no close path has
    __u8 failed;
    // the record is initialized: bpf_sk_storage_get links a zeroed record into the map, where the poll
    // iterator can see it, before its creator writes the tuple and baselines
    __u8 ready;
    // a poll merged the protocol classification since the counters last moved: idle sockets merge it once
    __u8 idle_merged;
    __u64 frozen_sent;
    // last absolute values written to conn_stats, and the offsets of the current conn_stats entry. When
    // userspace removes the entry (idle expiry) and traffic resumes, the new entry starts from zero like
    // it does with the syscall probes.
    __u64 reported_sent;
    __u64 reported_recv;
    __u64 offset_sent;
    __u64 offset_recv;
    // socket fields at the last sync: when none moved, nothing that a sync reports changed (data, ACKs,
    // retransmits and FINs move the segment counters; the application's writes and reads move write_seq
    // and copied_seq), so the poll skips the socket, after merging the classification once (idle_merged)
    __u32 last_segs_in;
    __u32 last_segs_out;
    __u32 last_write_seq;
    __u32 last_copied_seq;
} tcp_sk_counters_t;

BPF_SK_STORAGE_MAP(tcp_sk_counters, tcp_sk_counters_t);

static __always_inline bool sk_counters_enabled() {
    __u64 val = 0;
    LOAD_CONSTANT("tcp_socket_counters_enabled", val);
    return val > 0;
}

static __always_inline __u64 sk_counters_sent_mode() {
    __u64 val = 0;
    LOAD_CONSTANT("tcp_socket_counters_sent_mode", val);
    return val;
}

// tcp_socket_counters_pid: 0 = the pid that connected or accepted; 1 = move the bytes since the last poll to
// the pid that closes the connection, when it differs
#define SK_COUNTERS_PID_CONNECT 0
#define SK_COUNTERS_PID_CLOSER 1

static __always_inline __u64 sk_counters_pid_mode() {
    __u64 val = 0;
    LOAD_CONSTANT("tcp_socket_counters_pid_mode", val);
    return val;
}

static __always_inline __u64 sk_counters_recv_mode() {
    __u64 val = 0;
    LOAD_CONSTANT("tcp_socket_counters_recv_mode", val);
    return val;
}

// sk_counters_unwrap widens a u32 sequence-number delta to 64 bits. write_seq and copied_seq wrap every
// 4 GiB, so they are paired with a u64 counter that moves in step with them to within a socket buffer
// (< 2^31): bytes_acked lags the application's writes by the unacked + unsent data, and bytes_received
// leads its reads by the unread data. The result is the value congruent to d32 mod 2^32 that is nearest
// to ref.
// The nearest value can be negative, by a few bytes, when a baseline was read in a race with softirq (the poll
// iterator doesn't take the socket lock): that is 0, not d32, which would report about 4 GiB.
static __always_inline __u64 sk_counters_unwrap(__u32 d32, __u64 ref) {
    __u64 half = 1ULL << 31;
    if (ref + half < d32) {
        return 0;
    }
    __u64 k = (ref + half - d32) >> 32;
    return ((__u64)d32) + (k << 32);
}

static __always_inline bool sk_counters_fin_queued(unsigned char state) {
    // tcp_send_fin adds one to write_seq. These are the states reached by sending a FIN; a reset in
    // ESTABLISHED or CLOSE_WAIT goes to CLOSE without one.
    switch (state) {
    case TCP_FIN_WAIT1:
    case TCP_FIN_WAIT2:
    case TCP_CLOSING:
    case TCP_LAST_ACK:
        return true;
    default:
        return false;
    }
}

// sk_counters_delta returns now - base, or 0 if the counter went backwards (tcp_disconnect zeroes them)
static __always_inline __u64 sk_counters_delta(__u64 now, __u64 base) {
    return now > base ? now - base : 0;
}

static __always_inline bool sk_counters_fin_received(struct sock *sk) {
    // set by tcp_fin; a reset doesn't set it
    return sk->__sk_common.skc_flags & (1UL << SOCK_DONE);
}

// sk_counters_read_sent returns the connection's sent bytes since tracking started
static __always_inline __u64 sk_counters_read_sent(struct sock *sk, struct tcp_sock *tp, tcp_sk_counters_t *sto) {
    if (sto->sent_frozen) {
        return sto->frozen_sent;
    }
    // Read the counters before the state. The poll doesn't take the socket lock, and tcp_close and
    // tcp_shutdown set a FIN state before tcp_send_fin adds the FIN to write_seq: reading the state first
    // could count the FIN as a byte, which the clamp in sk_counters_sync would then keep. In this order a
    // race only gives a sample a byte low, which the next sync corrects. (The barrier orders the compiler's
    // loads, not a weakly ordered CPU's.)
    __u32 write_seq = tp->write_seq, snd_una = tp->snd_una;
    __u64 bytes_acked = tp->bytes_acked, bytes_sent = tp->bytes_sent;
    barrier();
    bool fin = sk_counters_fin_queued(sk->__sk_common.skc_state);
    barrier();
    if (sto->sent_frozen) {
        // tcp_done froze the value, then set TCP_CLOSE, which isn't a FIN state: this write_seq may hold the FIN
        return sto->frozen_sent;
    }
    // bytes_acked counts the SYN (excluded by the baseline) and the FIN once it is acknowledged
    __u64 acked = sk_counters_delta(bytes_acked, sto->base_bytes_acked);
    bool fin_acked = fin && snd_una == write_seq;

    switch (sk_counters_sent_mode()) {
    case SK_COUNTERS_SENT_ACKED:
        return (fin_acked && acked > 0) ? acked - 1 : acked;
    case SK_COUNTERS_SENT_WIRE:
        return sk_counters_delta(bytes_sent, sto->base_bytes_sent);
    default: {
        __u64 s = sk_counters_unwrap(write_seq - sto->base_write_seq, acked);
        return (fin && s > 0) ? s - 1 : s;
    }
    }
}

// sk_counters_read_recv returns the connection's received bytes since tracking started
static __always_inline __u64 sk_counters_read_recv(struct sock *sk, struct tcp_sock *tp, tcp_sk_counters_t *sto) {
    if (sto->recv_base_lazy) {
        // Normally set at tcp_finish_connect (see sk_counters_set_recv_base); left for a simultaneous open. The
        // state first: the kernel writes rcv_nxt before it leaves SYN_SENT, so a later state means a later rcv_nxt.
        if (sk->__sk_common.skc_state == TCP_SYN_SENT) {
            return 0;
        }
        barrier();
        // nothing but data and a FIN advance rcv_nxt past the peer's ISN + 1, and bytes_received counts
        // both (not the SYN), so their difference is the peer's ISN + 1, where the reads start
        sto->base_copied_seq = tp->rcv_nxt - (__u32)tp->bytes_received;
        barrier();
        sto->recv_base_lazy = 0;
    }
    // The counters before SOCK_DONE. Unlike the sent side this doesn't close the race: tcp_fin sets SOCK_DONE
    // after the FIN is counted in bytes_received and rcv_nxt, so a sample racing a FIN can count it as a byte
    // (received mode; app mode only counts the FIN once copied_seq passes it, long after SOCK_DONE).
    __u64 raw_received = tp->bytes_received;
    __u32 copied_seq = tp->copied_seq, rcv_nxt = tp->rcv_nxt;
    barrier();
    bool fin = sk_counters_fin_received(sk);
    // bytes_received counts the FIN
    __u64 received = sk_counters_delta(raw_received, sto->base_bytes_received);
    if (fin && received > 0) {
        received--;
    }
    if (sk_counters_recv_mode() == SK_COUNTERS_RECV_RECEIVED) {
        return received;
    }
    __u64 r = sk_counters_unwrap(copied_seq - sto->base_copied_seq, received);
    // tcp_recvmsg adds one to copied_seq when it reads past the FIN, and rcv_nxt includes the FIN, so
    // copied_seq == rcv_nxt means the FIN was consumed
    if (fin && r > 0 && copied_seq == rcv_nxt) {
        r--;
    }
    return r;
}

// sk_counters_read computes the connection's absolute sent and received bytes since tracking started
static __always_inline void sk_counters_read(struct sock *sk, struct tcp_sock *tp, tcp_sk_counters_t *sto, __u64 *sent, __u64 *recv) {
    *sent = sk_counters_read_sent(sk, tp, sto);
    *recv = sk_counters_read_recv(sk, tp, sto);
}

// sk_counters_freeze_sent records the sent bytes at tcp_done entry, while the state still tells whether
// a FIN was sent. Nothing can be sent afterwards.
static __always_inline void sk_counters_freeze_sent(struct sock *sk, struct tcp_sock *tp, tcp_sk_counters_t *sto) {
    if (sto->sent_frozen) {
        return;
    }
    sto->frozen_sent = sk_counters_read_sent(sk, tp, sto);
    sto->sent_frozen = 1;
}

// sk_counters_sync writes the socket's current counters into the conn_stats, tcp_stats and tcp_retransmits
// entries of its connection. The tuple is copied out of sto first, since sto may be an iterator buffer.
// A close path passes force: a poll can race it (the iterator doesn't take the socket lock) and store last_*
// before it writes conn_stats, so a close that trusted last_* could flush the previous poll's bytes.
static __always_inline void sk_counters_sync(struct sock *sk, struct tcp_sock *tp, tcp_sk_counters_t *sto, const bool force) {
    __u32 segs_in = tp->segs_in, segs_out = tp->segs_out, write_seq = tp->write_seq, copied_seq = tp->copied_seq;
    // Nothing moved since the last sync: only the classification may have, as the socket filter records
    // the protocol and TLS tags after the segments that carry them, so it's still merged below.
    bool moved = force || segs_in != sto->last_segs_in || segs_out != sto->last_segs_out ||
                 write_seq != sto->last_write_seq || copied_seq != sto->last_copied_seq;

    conn_tuple_t t = sto->tup;
    __u64 sent = 0, recv = 0;
    bool changed = false;
    if (moved) {
        sto->last_segs_in = segs_in;
        sto->last_segs_out = segs_out;
        sto->last_write_seq = write_seq;
        sto->last_copied_seq = copied_seq;
        sk_counters_read(sk, tp, sto, &sent, &recv);
        // The byte values only grow, so a lower one is a sample older than one already reported (a poll racing
        // a close), or the previous sample read a byte high: the iterator doesn't take the socket lock, so it
        // can see a FIN in write_seq or bytes_received before the state or SOCK_DONE that discounts it. Keep
        // the reported value rather than skip the sync, which would freeze the connection for good after a
        // high sample.
        if (sent < sto->reported_sent) {
            sent = sto->reported_sent;
        }
        if (recv < sto->reported_recv) {
            recv = sto->reported_recv;
        }
        changed = sent != sto->reported_sent || recv != sto->reported_recv;
    }

    if (moved) {
        sto->idle_merged = 0;
    } else if (sto->idle_merged) {
        // idle, and the classification was merged since it last moved
        return;
    } else {
        sto->idle_merged = 1;
    }

    conn_stats_ts_t *val = bpf_map_lookup_elem(&conn_stats, &t);
    if (!val) {
        if (!changed || sto->flushed) {
            return;
        }
        // userspace removed the entry (or it was never created): count from what it last saw
        sto->offset_sent = sto->reported_sent;
        sto->offset_recv = sto->reported_recv;
        val = get_conn_stats(&t, sk);
        if (!val) {
            return;
        }
    }
    barrier_var(val);

    if (is_protocol_classification_supported()) {
        update_protocol_classification_information(&t, val);
    }
    if (!moved) {
        return;
    }
    if (!force) {
        // a close flushed the connection while this poll read it: don't write an older sample over it
        if (sto->flushed) {
            return;
        }
        barrier();
        // flushed before ready, the reverse of sk_counters_reset's stores; and a closer-mode close re-keyed it
        // (and moved the offsets) after this poll copied the opener's key
        if (!sto->ready || sto->tup.pid != t.pid) {
            return;
        }
    }

    if (changed) {
        val->sent_bytes = sent - sto->offset_sent;
        val->recv_bytes = recv - sto->offset_recv;
        val->timestamp = bpf_ktime_get_ns();
        sto->reported_sent = sent;
        sto->reported_recv = recv;
    }
    // Segments moved even if no application bytes did (ACKs, retransmits): refresh packets, RTT and the
    // congestion fields. The timestamp moves with the bytes only, like with the syscall probes.
    val->sent_packets = tp->segs_out;
    val->recv_packets = tp->segs_in;
    handle_tcp_stats_btf(&t, sk, tp, 0);
    determine_connection_direction(&t, val);

    __u32 retrans = tp->total_retrans - sto->base_total_retrans;
    if (retrans > 0) {
        t.pid = 0;
        bpf_map_update_with_telemetry(tcp_retransmits, &t, &retrans, BPF_ANY);
    }
}

// sk_counters_mark_side marks this end's side on the connection's protocol classification entry when
// tracking starts. The syscall probes mark it on every send and receive, so by the time an end closes, both
// ends of a connection whose ends are both on this host have marked it, and the first close leaves the entry
// to the last one (see delete_protocol_stack). Here the sides would otherwise only be marked at a poll, so two
// ends closing before one would lose the classification for the second. The entry is created only when both
// ends have the same address (loopback, or the host's own address): connection_protocol is a fixed-size map
// shared with USM, and creating an entry for every connection would crowd out the classifier. Ends on one host
// with different addresses (containers on a bridge) are marked once the entry exists, at a poll. The entry
// under the NAT'd tuple is marked only if it exists; later syncs mark it again.
static __always_inline void sk_counters_mark_side(conn_tuple_t *t) {
    if (!is_protocol_classification_supported()) {
        return;
    }
    conn_tuple_t norm = *t;
    norm.netns = 0;
    norm.pid = 0;
    bool flipped = normalize_tuple(&norm);
    bool same_host = t->saddr_h == t->daddr_h && t->saddr_l == t->daddr_l;
    protocol_stack_t *stack = same_host ? __get_or_create_protocol_stack(&norm) : __get_protocol_stack_if_exists(&norm);
    set_protocol_flag(stack, FLAG_NPM_ENABLED);
    mark_protocol_direction(flipped, stack);

    conn_tuple_t skb_tup;
    if (get_skb_tuple(t, &norm, &skb_tup, &flipped)) {
        stack = __get_protocol_stack_if_exists(&skb_tup);
        set_protocol_flag(stack, FLAG_NPM_ENABLED);
        mark_protocol_direction(flipped, stack);
    }
}

// sk_counters_publish marks a record initialized, after its tuple and baselines are written. The barrier only
// orders the compiler's stores: that closes the window on x86, and narrows it on weakly ordered CPUs.
static __always_inline void sk_counters_publish(tcp_sk_counters_t *sto) {
    barrier();
    sto->ready = 1;
}

// sk_counters_reset clears a record before its creator fills it in. A reused socket's record (tcp_disconnect, then
// connect) is already published, so ready is cleared first: memset's stores have no order, and a poll that saw
// flushed cleared but ready still set would sync a half-cleared record. The readers load flushed, then ready.
static __always_inline void sk_counters_reset(tcp_sk_counters_t *sto) {
    sto->ready = 0;
    barrier();
    bpf_memset(sto, 0, sizeof(tcp_sk_counters_t));
}

// sk_counters_track starts tracking a connection whose conn_stats key is t
static __always_inline void sk_counters_track(struct sock *sk, struct tcp_sock *tp, conn_tuple_t *t, bool passive) {
    if (!tp) {
        return;
    }
    tcp_sk_counters_t *sto = bpf_sk_storage_get_or_create(tcp_sk_counters, sk, 0);
    if (!sto) {
        return;
    }
    sk_counters_reset(sto);
    sto->tup = *t;
    // An accepted socket's byte counters start at zero when the handshake completes, and data that
    // arrived before accept() is the connection's own, so its counter baselines are zero. At
    // tcp_finish_connect bytes_acked already counts the SYN.
    sto->base_bytes_acked = passive ? 0 : tp->bytes_acked;
    sto->base_bytes_received = passive ? 0 : tp->bytes_received;
    sto->base_bytes_sent = passive ? 0 : tp->bytes_sent;
    sto->base_write_seq = tp->write_seq;
    // An accepted socket's copied_seq starts at the peer's ISN + 1, and data that arrived before accept()
    // is still unread. At tcp_finish_connect, rcv_nxt is already the peer's ISN + 1 and nothing has been
    // read yet.
    sto->base_copied_seq = passive ? tp->copied_seq : tp->rcv_nxt;
    sto->base_total_retrans = tp->total_retrans;
    sk_counters_publish(sto);
    sk_counters_mark_side(&sto->tup);
}

// sk_counters_track_connect starts tracking an active open when tcp_connect has queued the SYN, so that
// connections established without tcp_finish_connect (a simultaneous open, e.g. a self-connect) are
// tracked too. write_seq is then the ISN + 1; the receive baseline is derived once the peer's SYN is in.
static __always_inline void sk_counters_track_connect(struct sock *sk, u64 pid_tgid) {
    struct tcp_sock *tp = tcp_sk_btf(sk);
    if (!tp) {
        return;
    }
    conn_tuple_t t = {};
    if (!read_conn_tuple_btf(&t, sk, pid_tgid, CONN_TYPE_TCP)) {
        return;
    }
    tcp_sk_counters_t *sto = bpf_sk_storage_get_or_create(tcp_sk_counters, sk, 0);
    if (!sto) {
        return;
    }
    sk_counters_reset(sto);
    sto->tup = t;
    // bytes_acked will count the SYN
    sto->base_bytes_acked = tp->bytes_acked + 1;
    sto->base_bytes_received = tp->bytes_received;
    // snd_una is still the ISN, so the application's first byte is at snd_una + 1. write_seq is already past
    // any data sent in a TCP Fast Open SYN, as bytes_sent is once that SYN went out; both count it.
    __u32 syn_data = tp->write_seq - (tp->snd_una + 1);
    sto->base_bytes_sent = sk_counters_delta(tp->bytes_sent, syn_data);
    sto->base_write_seq = tp->snd_una + 1;
    sto->base_total_retrans = tp->total_retrans;
    sto->recv_base_lazy = 1;
    sk_counters_publish(sto);
    sk_counters_mark_side(&t);
}

// sk_counters_set_recv_base sets the receive baseline of an active open tracked at tcp_connect. At
// fentry/tcp_finish_connect, which holds the socket lock, rcv_nxt is the peer's ISN + 1 and stable, where a poll
// deriving it from two unlocked reads could race a segment and count it out for the connection's lifetime.
static __always_inline void sk_counters_set_recv_base(struct tcp_sock *tp, tcp_sk_counters_t *sto) {
    if (!sto->recv_base_lazy) {
        return;
    }
    sto->base_copied_seq = tp->rcv_nxt - (__u32)tp->bytes_received;
    barrier();
    sto->recv_base_lazy = 0;
}

// sk_counters_track_existing starts tracking a socket found by the startup walk. It counts from now,
// like the syscall probes do for connections that predate the tracer.
static __always_inline void sk_counters_track_existing(struct sock *sk, __u32 tgid) {
    unsigned char state = sk->__sk_common.skc_state;
    if (state != TCP_ESTABLISHED && state != TCP_CLOSE_WAIT) {
        return;
    }
    if (bpf_sk_storage_get(&tcp_sk_counters, sk, 0, 0)) {
        // already tracked: shared with another fd or task, or created after the tracer started
        return;
    }
    struct tcp_sock *tp = bpf_skc_to_tcp_sock(sk);
    if (!tp) {
        return;
    }
    conn_tuple_t t = {};
    if (!read_conn_tuple_btf(&t, sk, ((__u64)tgid) << 32, CONN_TYPE_TCP)) {
        return;
    }
    tcp_sk_counters_t *sto = bpf_sk_storage_get_or_create(tcp_sk_counters, sk, 0);
    if (!sto || sto->ready) {
        // created since the check above, by a close path that may already have flushed it
        return;
    }
    sk_counters_reset(sto);
    sto->tup = t;
    sto->base_bytes_acked = tp->bytes_acked;
    sto->base_bytes_received = tp->bytes_received;
    sto->base_bytes_sent = tp->bytes_sent;
    sto->base_write_seq = tp->write_seq;
    sto->base_copied_seq = tp->copied_seq;
    sto->base_total_retrans = tp->total_retrans;
    sk_counters_publish(sto);
    sk_counters_mark_side(&sto->tup);
}

// sk_counters_lookup returns the tracking record of sk, if it is tracked and not yet flushed
static __always_inline tcp_sk_counters_t *sk_counters_lookup(struct sock *sk) {
    if (!sk_counters_enabled()) {
        return NULL;
    }
    tcp_sk_counters_t *sto = bpf_sk_storage_get(&tcp_sk_counters, sk, 0, 0);
    if (!sto || sto->flushed) {
        return NULL;
    }
    // A record another CPU is still filling in (an RST's tcp_done racing fexit/inet_csk_accept) has no baselines.
    // flushed is read first: sk_counters_reset clears ready before the memset clears flushed.
    barrier();
    if (!sto->ready) {
        return NULL;
    }
    return sto;
}

// PF_KTHREAD from include/linux/sched.h, which BTF doesn't carry
#define SK_COUNTERS_PF_KTHREAD 0x00200000

// sk_counters_close syncs a closing connection and returns its conn_stats key in key. Returns false
// when the socket isn't tracked; key is then unchanged.
static __always_inline bool sk_counters_close(struct sock *sk, conn_tuple_t *key) {
    tcp_sk_counters_t *sto = sk_counters_lookup(sk);
    if (!sto) {
        return false;
    }
    // With the closer pid mode, a connection closed by another process than the one that opened it (a
    // pre-fork server's worker, a forked child that inherited it) is reported under the closer, with the
    // bytes not yet reported under the opener, like the syscall probes report the bytes under the pid
    // that sent or received them. The opener's entry keeps what it reported and expires.
    // Not for a failed connection, whose failure tcp_done recorded under the opener's key, nor for a kernel thread:
    // the last fd of a socket caught in an SCM_RIGHTS cycle is released by the unix GC, and tcp_close then runs in a
    // kworker (delayed_fput).
    __u32 opener = sto->tup.pid;
    bool rekeyed = false;
    if (sk_counters_pid_mode() == SK_COUNTERS_PID_CLOSER && key->pid != 0 && key->pid != opener && !sto->failed &&
        !(bpf_get_current_task_btf()->flags & SK_COUNTERS_PF_KTHREAD)) {
        sto->offset_sent = sto->reported_sent;
        sto->offset_recv = sto->reported_recv;
        sto->tup.pid = key->pid;
        rekeyed = true;
    }
    struct tcp_sock *tp = bpf_skc_to_tcp_sock(sk);
    if (tp) {
        sk_counters_sync(sk, tp, sto, true);
    }
    if (rekeyed && !bpf_map_lookup_elem(&conn_stats, &sto->tup)) {
        // nothing moved since the opener's entry last reported, so the sync created none for the closer: report the
        // close under the opener rather than under nobody
        sto->tup.pid = opener;
    }
    *key = sto->tup;
    return true;
}

// sk_counters_untrack marks a flushed connection's record
static __always_inline void sk_counters_untrack(struct sock *sk) {
    tcp_sk_counters_t *sto = bpf_sk_storage_get(&tcp_sk_counters, sk, 0, 0);
    if (sto) {
        sto->flushed = 1;
    }
}

// sk_counters_was_flushed reports whether a close path already reported this socket's connection
static __always_inline bool sk_counters_was_flushed(struct sock *sk) {
    if (!sk_counters_enabled()) {
        return false;
    }
    tcp_sk_counters_t *sto = bpf_sk_storage_get(&tcp_sk_counters, sk, 0, 0);
    if (!sto || !sto->flushed) {
        return false;
    }
    barrier();
    return sto->ready;
}

// sk_counters_recover starts tracking, at close, a connection that was never tracked, with baselines at
// the start of the connection, so that the close sync that follows reports its whole-lifetime counters
// under key t. A connection is never
// tracked when the programs that start tracking it (fexit/inet_csk_accept, fexit/tcp_connect,
// fentry/tcp_finish_connect) were skipped (fentry recursion guard) or couldn't allocate its record. The
// syscall probes would still have counted its sends and receives.
//
// The lifetime counts need no baseline: rcv_nxt - bytes_received is the peer's ISN + 1 (bytes_received
// counts data and the FIN, rcv_nxt both plus the SYN), and snd_una - bytes_acked is this end's ISN for an
// active open (bytes_acked counts the SYN) and its ISN + 1 for a passive one (it doesn't count the SYN-ACK).
// A socket that predates the tracer and was missed by the startup walk gets its lifetime counts too.
// Inlined: as a subprogram, its frame plus tcp_close's exceeds the 512-byte combined limit on 6.8.
static __always_inline void sk_counters_recover(struct sock *sk, conn_tuple_t *t) {
    if (!sk_counters_enabled() || bpf_sk_storage_get(&tcp_sk_counters, sk, 0, 0)) {
        return;
    }
    switch (sk->__sk_common.skc_state) {
    case TCP_ESTABLISHED:
    case TCP_CLOSE_WAIT:
    case TCP_FIN_WAIT1:
    case TCP_FIN_WAIT2:
    case TCP_CLOSING:
    case TCP_LAST_ACK:
    case TCP_CLOSE:
        break;
    default:
        return;
    }
    struct tcp_sock *tp = bpf_skc_to_tcp_sock(sk);
    if (!tp) {
        return;
    }
    // the accept hook records the direction when it ran; otherwise fall back to the listening port, which
    // is gone if the listener closed first
    bool passive = false;
    conn_stats_ts_t *cs = bpf_map_lookup_elem(&conn_stats, t);
    if (cs && cs->direction != CONN_DIRECTION_UNKNOWN) {
        passive = cs->direction == CONN_DIRECTION_INCOMING;
    } else {
        // zero the whole key, padding included: before 6.x the verifier rejects a map key with
        // uninitialized stack bytes, which a designated initializer leaves in the padding
        port_binding_t pb = {};
        bpf_memset(&pb, 0, sizeof(pb));
        pb.netns = t->netns;
        pb.port = t->sport;
        u32 *port_count = bpf_map_lookup_elem(&port_bindings, &pb);
        passive = port_count != NULL && *port_count > 0;
    }

    tcp_sk_counters_t *sto = bpf_sk_storage_get_or_create(tcp_sk_counters, sk, 0);
    if (!sto) {
        return;
    }
    sk_counters_reset(sto);
    sto->tup = *t;
    sto->base_bytes_acked = passive ? 0 : 1;
    // the application's first byte is at the ISN + 1
    sto->base_write_seq = tp->snd_una - (__u32)tp->bytes_acked + (passive ? 0 : 1);
    sto->base_copied_seq = tp->rcv_nxt - (__u32)tp->bytes_received;
    sk_counters_publish(sto);
}

#endif // __TRACER_SK_COUNTERS_H
