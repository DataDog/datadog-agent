#ifndef __TRACER_STATS_H
#define __TRACER_STATS_H

#include "bpf_builtins.h"
#include "bpf_core_read.h"
#include "defs.h"

#include "tracer/tracer.h"
#include "tracer/maps.h"
#include "tracer/telemetry.h"
#include "cookie.h"
#include "sock.h"
#include "port_range.h"
#include "protocols/classification/shared-tracer-maps.h"
#include "tracer/nat.h"
#include "protocols/classification/stack-helpers.h"
#include "protocols/tls/tags-types.h"
#include "ip.h"
#include "skb.h"
#include "pid_tgid.h"
#include "protocols/tls/tls-certs.h"

#ifdef COMPILE_PREBUILT
static __always_inline __u64 offset_rtt();
static __always_inline __u64 offset_rtt_var();
#endif

// Returns the TLS tags wrapper for an already-normalized tuple, and marks it as updated. There's deliberately no
// wrapper that normalizes the tuple: it would be unused, which fails runtime compilation against kernel headers whose
// `inline` doesn't imply __maybe_unused (e.g. CentOS 7's 3.10).
static __always_inline tls_info_wrapper_t* __get_tls_enhanced_tags_wrapper(conn_tuple_t* normalized_tup) {
    tls_info_wrapper_t *wrapper = bpf_map_lookup_elem(&tls_enhanced_tags, normalized_tup);
    if (!wrapper) {
        return NULL;
    }
    wrapper->updated = bpf_ktime_get_ns();
    return wrapper;
}

static __always_inline tls_info_t* __get_tls_enhanced_tags(conn_tuple_t* normalized_tup) {
    tls_info_wrapper_t *wrapper = __get_tls_enhanced_tags_wrapper(normalized_tup);
    return wrapper ? &wrapper->info : NULL;
}

// Returns the TLS tags for an already-normalized tuple, creating an empty entry if there isn't one.
// There's deliberately no wrapper that normalizes the tuple: it would be unused, which fails runtime compilation
// against kernel headers whose `inline` doesn't imply __maybe_unused (e.g. CentOS 7's 3.10).
static __always_inline tls_info_wrapper_t* __get_or_create_tls_enhanced_tags_wrapper(conn_tuple_t *normalized_tup) {
    tls_info_wrapper_t *wrapper = __get_tls_enhanced_tags_wrapper(normalized_tup);
    if (!wrapper) {
        tls_info_wrapper_t empty_tags_wrapper = {};
        empty_tags_wrapper.updated = bpf_ktime_get_ns();

        bpf_map_update_with_telemetry(tls_enhanced_tags, normalized_tup, &empty_tags_wrapper, BPF_ANY);
        wrapper = bpf_map_lookup_elem(&tls_enhanced_tags, normalized_tup);
    }
    return wrapper;
}

// Like __get_or_create_tls_enhanced_tags_wrapper, returning only the tags.
static __always_inline tls_info_t* __get_or_create_tls_enhanced_tags(conn_tuple_t *normalized_tup) {
    tls_info_wrapper_t *wrapper = __get_or_create_tls_enhanced_tags_wrapper(normalized_tup);
    return wrapper ? &wrapper->info : NULL;
}

// merge_tls_info fills the fields of `this` that are not set with those of `that`, and adds its offered versions.
// The version, cipher suite, key exchange group and DHE prime size come from a ServerHello and its flight, so they are
// filled only when `that` has none from another ServerHello: a view of another handshake, such as that of a tuple that saw no ClientHello, must not
// give a TLS 1.2 connection a TLS 1.3 key exchange group. An alert is filled under the same condition, and only from a
// view of the same handshake: one with the connection's ClientHello random (same_random), as a tuple that sees only
// the client's packets records the client's alert after the ServerHello another tuple saw, or one with the
// connection's ServerHello tags, as parse_tls_alert also records an alert sent after the ServerHello. A view with
// neither gives its alert only while `this` has no ServerHello tags either: when `this` has them, such a view's alert
// can be another handshake's.
static __always_inline void merge_tls_info(tls_info_t *this, tls_info_t *that, bool same_random) {
    if (!this || !that) {
        return;
    }

    const bool this_server_hello = this->cipher_suite != 0 || this->chosen_version != 0;
    const bool that_server_hello = that->cipher_suite != 0 || that->chosen_version != 0;
    const bool other_server_hello =
        (this->cipher_suite != 0 && that->cipher_suite != 0 && this->cipher_suite != that->cipher_suite) ||
        (this->chosen_version != 0 && that->chosen_version != 0 && this->chosen_version != that->chosen_version);
    if (!other_server_hello) {
        if (this->chosen_version == 0) {
            this->chosen_version = that->chosen_version;
        }
        if (this->cipher_suite == 0) {
            this->cipher_suite = that->cipher_suite;
        }
        if (this->key_exchange_group == 0) {
            this->key_exchange_group = that->key_exchange_group;
        }
        if (this->dhe_prime_size == 0) {
            this->dhe_prime_size = that->dhe_prime_size;
        }
        if (this->alert_description == 0 && (same_random || that_server_hello || !this_server_hello)) {
            this->alert_description = that->alert_description;
        }
    }

    // Merge offered_versions bitmask
    this->offered_versions |= that->offered_versions;

    // Merge offered_pq_groups bitmask
    this->offered_pq_groups |= that->offered_pq_groups;
}

// take_tls_tags updates the connection's TLS tags from a tuple's view of a handshake. A view of a handshake the
// connection has no tags from, told by its ClientHello random, replaces them: a new connection on a reused tuple must
// not keep the previous one's tags. A view of the same handshake, such as the NAT'd tuple's, or one without a
// ClientHello, only fills what the connection lacks (see merge_tls_info), so tags the connection already reported are
// not lost when another view has fewer. Both are copied to the stack, as old verifiers (4.4) reject the pointers into
// map values that clang computes for a merge of two map values.
static __always_inline void take_tls_tags(conn_stats_ts_t *stats, tls_info_wrapper_t *view) {
    tls_info_t view_tags = view->info;
    __u32 client_random = view->client_random;
    if (client_random != 0 && client_random != stats->tls_client_random) {
        stats->tls_tags = view_tags;
        stats->tls_client_random = client_random;
        return;
    }
    tls_info_t tags = stats->tls_tags;
    merge_tls_info(&tags, &view_tags, client_random != 0);
    stats->tls_tags = tags;
}

static __always_inline conn_stats_ts_t *get_conn_stats(conn_tuple_t *t, struct sock *sk) {
    conn_stats_ts_t *cs = bpf_map_lookup_elem(&conn_stats, t);
    if (cs) {
        return cs;
    }

    // initialize-if-no-exist the connection stat, and load it
    conn_stats_ts_t empty = {};
    bpf_memset(&empty, 0, sizeof(conn_stats_ts_t));
    empty.duration = bpf_ktime_get_ns();
    empty.cookie = get_sk_cookie(sk);

    // We skip EEXIST because of the use of BPF_NOEXIST flag. Emitting telemetry for EEXIST here spams metrics
    // and do not provide any useful signal since the key is expected to be present sometimes.
    bpf_map_update_with_telemetry(conn_stats, t, &empty, BPF_NOEXIST, -EEXIST);
    return bpf_map_lookup_elem(&conn_stats, t);
}

static __always_inline void update_conn_state(conn_tuple_t *t, conn_stats_ts_t *stats, size_t sent_bytes, size_t recv_bytes) {
    if (t->metadata & CONN_TYPE_TCP || stats->flags & CONN_ASSURED) {
        return;
    }

    if (stats->recv_bytes == 0 && sent_bytes > 0) {
        stats->flags |= CONN_L_INIT;
        return;
    }

    if (stats->sent_bytes == 0 && recv_bytes > 0) {
        stats->flags |= CONN_R_INIT;
        return;
    }

    // If a three-way "handshake" was established, we mark the connection as assured
    if ((stats->flags & CONN_L_INIT && stats->recv_bytes > 0 && sent_bytes > 0) || (stats->flags & CONN_R_INIT && stats->sent_bytes > 0 && recv_bytes > 0)) {
        stats->flags |= CONN_ASSURED;
    }
}

// this function marks the protocol stack object with the connection direction
//
// *how is the connection direction determined?*
//
// `flipped` says whether normalize_tuple flipped this socket's view of the
// tuple, with the socket's end as the source: for the socket's own tuple, and
// for the NAT'd tuple, the packets' tuple as it leaves the socket. If it didn't
// flip, this end is the normalized source and we mark the protocol stack with
// FLAG_CLIENT_SIDE, otherwise with FLAG_SERVER_SIDE. The two ends of a
// connection see the same normalized tuple in opposite orientations, so for two
// distinct ends exactly one of them flips it; a self-connect (the same address
// and port on both ends) flips for neither. Comparing source ports instead fails when the ports are
// equal, and under the NAT'd tuple when NAT rewrote the socket's own port.
//
// *why do we do that?*
//
// We do this to mitigate a race condition that may arise in the context of
// localhost traffic when deleting the protocol_stack_t entry. This means that
// we're pretty much only interested in the case where a protocol stack is
// annothed with *both* FLAG_SERVER_SIDE and FLAG_CLIENT_SIDE. For more context
// refer to classification/shared-tracer-maps.h
//
// *what if there is something wrong with the USM normalization?*
//
// This doesn't matter in our case. Even if FLAG_SERVER_SIDE and
// FLAG_CLIENT_SIDE are flipped, all we care about is the case where both flags
// are present.
static __always_inline void mark_protocol_direction(bool flipped, protocol_stack_t *protocol_stack) {
    if (!flipped) {
        set_protocol_flag(protocol_stack, FLAG_CLIENT_SIDE);
        return;
    }

    set_protocol_flag(protocol_stack, FLAG_SERVER_SIDE);
}

static __always_inline void update_protocol_classification_information(conn_tuple_t *t, conn_stats_ts_t *stats) {
    const bool fully_classified = is_fully_classified(&stats->protocol_stack);
    if (fully_classified && !is_protocol_layer_known(&stats->protocol_stack, LAYER_ENCRYPTION)) {
        return;
    }

    conn_tuple_t conn_tuple_copy = *t;
    // The classifier is a socket filter and there we are not accessible for pid and netns.
    // The key is based of the source & dest addresses and ports, and the metadata.
    conn_tuple_copy.netns = 0;
    conn_tuple_copy.pid = 0;
    bool flipped = normalize_tuple(&conn_tuple_copy);

    if (fully_classified) {
        // The stack is final, but a TLS connection's tags are not: a new connection on a leaked entry's tuple takes a
        // fully classified stack at once, and its handshake comes after. Only the socket tuple's view is read, to keep
        // this path to one lookup.
        tls_info_wrapper_t *tls_wrapper = __get_tls_enhanced_tags_wrapper(&conn_tuple_copy);
        if (tls_wrapper) {
            take_tls_tags(stats, tls_wrapper);
        }
        return;
    }

    // Using __get_protocol_stack_if_exists and __get_tls_enhanced_tags_wrapper as `conn_tuple_copy` is already normalized.
    protocol_stack_t *protocol_stack = __get_protocol_stack_if_exists(&conn_tuple_copy);
    set_protocol_flag(protocol_stack, FLAG_NPM_ENABLED);
    mark_protocol_direction(flipped, protocol_stack);
    merge_protocol_stacks(&stats->protocol_stack, protocol_stack);

    tls_info_wrapper_t *tls_wrapper = __get_tls_enhanced_tags_wrapper(&conn_tuple_copy);
    if (tls_wrapper) {
        take_tls_tags(stats, tls_wrapper);
    }

    conn_tuple_t skb_tup;
    if (!get_skb_tuple(t, &conn_tuple_copy, &skb_tup, &flipped)) {
        return;
    }

    // Using __get_protocol_stack_if_exists and __get_tls_enhanced_tags_wrapper as `skb_tup` is already normalized.
    protocol_stack = __get_protocol_stack_if_exists(&skb_tup);
    set_protocol_flag(protocol_stack, FLAG_NPM_ENABLED);
    mark_protocol_direction(flipped, protocol_stack);
    merge_protocol_stacks(&stats->protocol_stack, protocol_stack);

    // Using __get_tls_enhanced_tags_wrapper as `skb_tup` is already normalized.
    tls_wrapper = __get_tls_enhanced_tags_wrapper(&skb_tup);
    if (tls_wrapper) {
        take_tls_tags(stats, tls_wrapper);
    }
}

static __always_inline void determine_connection_direction(conn_tuple_t *t, conn_stats_ts_t *conn_stats) {
    if (conn_stats->direction != CONN_DIRECTION_UNKNOWN) {
        return;
    }

    u32 *port_count = NULL;
    port_binding_t pb = {};
    pb.port = t->sport;
    pb.netns = t->netns;
    if (t->metadata & CONN_TYPE_TCP) {
        port_count = bpf_map_lookup_elem(&port_bindings, &pb);
    } else {
        port_count = bpf_map_lookup_elem(&udp_port_bindings, &pb);
    }
    conn_stats->direction = (port_count != NULL && *port_count > 0) ? CONN_DIRECTION_INCOMING : CONN_DIRECTION_OUTGOING;
}

// update_conn_stats update the connection metadata : protocol, tags, timestamp, direction, packets, bytes sent and received
static __always_inline void update_conn_stats(conn_tuple_t *t, size_t sent_bytes, size_t recv_bytes, u64 ts, conn_direction_t dir,
    __u32 packets_out, __u32 packets_in, packet_count_increment_t segs_type, struct sock *sk) {
    conn_stats_ts_t *val = NULL;
    val = get_conn_stats(t, sk);
    // The 4.4 verifier marks only the checked register as non-null, not a copy taken before the check, so make the
    // compiler check the register it keeps and take its copies of val after the check.
    barrier_var(val);
    if (!val) {
        return;
    }
    barrier_var(val);

    // Connection setup (tcp_finish_connect, which can run in softirq, and accept) carries no
    // handshake data, and the current task there needn't be the one inside the SSL call.
    if (segs_type != PACKET_COUNT_NONE) {
        SSL_report_cert(val);
    }

    if (is_protocol_classification_supported()) {
        update_protocol_classification_information(t, val);
    }

    // If already in our map, increment size in-place
    update_conn_state(t, val, sent_bytes, recv_bytes);
    if (sent_bytes) {
        __sync_fetch_and_add(&val->sent_bytes, sent_bytes);
    }
    if (recv_bytes) {
        __sync_fetch_and_add(&val->recv_bytes, recv_bytes);
    }
    if (packets_in) {
        if (segs_type == PACKET_COUNT_INCREMENT) {
            __sync_fetch_and_add(&val->recv_packets, packets_in);
        } else if (segs_type == PACKET_COUNT_ABSOLUTE) {
            val->recv_packets = packets_in;
        }
    }
    if (packets_out) {
        if (segs_type == PACKET_COUNT_INCREMENT) {
            __sync_fetch_and_add(&val->sent_packets, packets_out);
        } else if (segs_type == PACKET_COUNT_ABSOLUTE) {
            val->sent_packets = packets_out;
        }
    }
    val->timestamp = ts;

    if (dir != CONN_DIRECTION_UNKNOWN) {
        val->direction = dir;
    } else {
        determine_connection_direction(t, val);
    }
}

// get_or_create_tcp_stats returns the tcp_stats entry for the tuple, inserting a zeroed one if missing.
// The entry exists on nearly every call, so look it up first: a BPF_NOEXIST update on an existing key
// takes the bucket lock only to return -EEXIST.
static __always_inline tcp_stats_t *get_or_create_tcp_stats(conn_tuple_t *t) {
    tcp_stats_t *val = bpf_map_lookup_elem(&tcp_stats, t);
    if (val) {
        return val;
    }

    tcp_stats_t empty = {};
    bpf_memset(&empty, 0, sizeof(tcp_stats_t));

    // We skip EEXIST because of the use of BPF_NOEXIST flag. Emitting telemetry for EEXIST here spams metrics
    // and do not provide any useful signal since the key is expected to be present sometimes.
    bpf_map_update_with_telemetry(tcp_stats, t, &empty, BPF_NOEXIST, -EEXIST);
    return bpf_map_lookup_elem(&tcp_stats, t);
}

// update_tcp_stats update rtt, retransmission and state on of a TCP connection, returning the entry
static __always_inline tcp_stats_t *update_tcp_stats(conn_tuple_t *t, tcp_stats_t stats) {
    tcp_stats_t *val = get_or_create_tcp_stats(t);
    if (val == NULL) {
        return NULL;
    }

    if (stats.rtt > 0) {
        // For more information on the bit shift operations see:
        // https://elixir.bootlin.com/linux/v4.6/source/net/ipv4/tcp.c#L2686
        val->rtt = stats.rtt >> 3;
        val->rtt_var = stats.rtt_var >> 2;
    }

    if (stats.state_transitions > 0) {
        val->state_transitions |= stats.state_transitions;
    }

    if (stats.failure_reason != 0) {
        val->failure_reason = stats.failure_reason;
    }
    return val;
}

static __always_inline int handle_message(conn_tuple_t *t, size_t sent_bytes, size_t recv_bytes, conn_direction_t dir,
    __u32 packets_out, __u32 packets_in, packet_count_increment_t segs_type, struct sock *sk) {
    u64 ts = bpf_ktime_get_ns();
    update_conn_stats(t, sent_bytes, recv_bytes, ts, dir, packets_out, packets_in, segs_type, sk);
    return 0;
}

// With btf set, sk must be a BTF-typed pointer.
static __always_inline int __handle_retransmit(struct sock *sk, int count, const bool btf) {
    conn_tuple_t t = {};
    u64 zero = 0;
    if (!BTF_OR_PROBE_READ(btf, read_conn_tuple, &t, sk, zero, CONN_TYPE_TCP)) {
        return 0;
    }

    u32 *val = bpf_map_lookup_elem(&tcp_retransmits, &t);
    if (val == NULL) {
        u32 u32_zero = 0;
        bpf_map_update_with_telemetry(tcp_retransmits, &t, &u32_zero, BPF_NOEXIST, -EEXIST);
        val = bpf_map_lookup_elem(&tcp_retransmits, &t);
        if (val == NULL) {
            return 0;
        }
    }

    __sync_fetch_and_add(val, count);

    return 0;
}

static __always_inline int handle_retransmit(struct sock *sk, int count) {
    return __handle_retransmit(sk, count, false);
}

// handle_congestion_stats reads TCP congestion fields from tcp_sock into the
// tcp_stats map.
static __always_inline void handle_congestion_stats(tcp_stats_t *val, struct sock *sk) {
#if !defined(COMPILE_PREBUILT)
    if (val == NULL) {
        return;
    }
#if defined(COMPILE_CORE)
    __u8 ecn = 0;
    if (bpf_core_field_exists(struct tcp_sock, reord_seen)) {
        BPF_CORE_READ_INTO(&val->reord_seen, tcp_sk(sk), reord_seen);
    }
    if (bpf_core_field_exists(struct tcp_sock, rcv_ooopack)) {
        BPF_CORE_READ_INTO(&val->rcv_ooopack, tcp_sk(sk), rcv_ooopack);
    }
    if (bpf_core_field_exists(struct tcp_sock, delivered_ce)) {
        BPF_CORE_READ_INTO(&val->delivered_ce, tcp_sk(sk), delivered_ce);
    }
    if (bpf_core_field_exists(struct tcp_sock, ecn_flags)) {
        BPF_CORE_READ_INTO(&ecn, tcp_sk(sk), ecn_flags);
        val->ecn_negotiated = ecn & 1; // ecn_flags bit 0 (TCP_ECN_OK) indicates whether ECN was negotiated for this connection
    }
#elif LINUX_VERSION_CODE >= KERNEL_VERSION(4, 19, 0)
    __u8 ecn = 0;
    BPF_CORE_READ_INTO(&val->reord_seen,   tcp_sk(sk), reord_seen);
    BPF_CORE_READ_INTO(&val->delivered_ce, tcp_sk(sk), delivered_ce);
#if LINUX_VERSION_CODE >= KERNEL_VERSION(5, 4, 0)
    BPF_CORE_READ_INTO(&val->rcv_ooopack,  tcp_sk(sk), rcv_ooopack);
#endif
    BPF_CORE_READ_INTO(&ecn, tcp_sk(sk), ecn_flags);
    val->ecn_negotiated = ecn & 1;
#endif
#endif
}

// finalize_congestion_stats reads the final tcp_sock congestion field values at
// connection close time and takes the max of the tcp_stats value vs the sock value.
static __always_inline void finalize_congestion_stats(struct sock *sk, tcp_stats_t *ts) {
#if !defined(COMPILE_PREBUILT)
#if defined(COMPILE_CORE)
    __u32 val = 0;
    __u8 ecn = 0;
    if (bpf_core_field_exists(struct tcp_sock, reord_seen)) {
        BPF_CORE_READ_INTO(&val, tcp_sk(sk), reord_seen);
        if (val > ts->reord_seen)
            ts->reord_seen = val;
    }
    if (bpf_core_field_exists(struct tcp_sock, rcv_ooopack)) {
        val = 0;
        BPF_CORE_READ_INTO(&val, tcp_sk(sk), rcv_ooopack);
        if (val > ts->rcv_ooopack)
            ts->rcv_ooopack = val;
    }
    if (bpf_core_field_exists(struct tcp_sock, delivered_ce)) {
        val = 0;
        BPF_CORE_READ_INTO(&val, tcp_sk(sk), delivered_ce);
        if (val > ts->delivered_ce)
            ts->delivered_ce = val;
    }
    if (bpf_core_field_exists(struct tcp_sock, ecn_flags)) {
        BPF_CORE_READ_INTO(&ecn, tcp_sk(sk), ecn_flags);
        ts->ecn_negotiated = ecn & 1; // ecn_flags bit 0 (TCP_ECN_OK) indicates whether ECN was negotiated for this connection
    }
#elif LINUX_VERSION_CODE >= KERNEL_VERSION(4, 19, 0)
    __u32 val = 0;
    __u8 ecn = 0;
    BPF_CORE_READ_INTO(&val, tcp_sk(sk), reord_seen);
    if (val > ts->reord_seen)
        ts->reord_seen = val;
    val = 0;
    BPF_CORE_READ_INTO(&val, tcp_sk(sk), delivered_ce);
    if (val > ts->delivered_ce)
        ts->delivered_ce = val;
#if LINUX_VERSION_CODE >= KERNEL_VERSION(5, 4, 0)
    val = 0;
    BPF_CORE_READ_INTO(&val, tcp_sk(sk), rcv_ooopack);
    if (val > ts->rcv_ooopack)
        ts->rcv_ooopack = val;
#endif
    BPF_CORE_READ_INTO(&ecn, tcp_sk(sk), ecn_flags);
    ts->ecn_negotiated = ecn & 1;
#endif
#endif
}

// get_or_create_tcp_event_stats returns a pointer to the tcp_event_stats entry
// for this socket, creating it if needed. Returns NULL if the socket tuple
// can't be read. Shared between tracer.c and tracer-fentry.c.
static __always_inline tcp_event_stats_t *get_or_create_tcp_event_stats(struct sock *sk) {
    conn_tuple_t t = {};
    if (!read_conn_tuple(&t, sk, 0, CONN_TYPE_TCP)) {
        return NULL;
    }
    tcp_event_stats_t *tes = bpf_map_lookup_elem(&tcp_event_stats, &t);
    if (!tes) {
        tcp_event_stats_t empty = {};
        bpf_memset(&empty, 0, sizeof(tcp_event_stats_t));
        bpf_map_update_with_telemetry(tcp_event_stats, &t, &empty, BPF_NOEXIST, -EEXIST);
        tes = bpf_map_lookup_elem(&tcp_event_stats, &t);
    }
    return tes;
}

static __always_inline void handle_tcp_enter_loss(struct sock *sk) {
    tcp_event_stats_t *tes = get_or_create_tcp_event_stats(sk);
    if (tes) {
        __sync_fetch_and_add(&tes->rto_count, 1);
    }
}

static __always_inline void handle_tcp_enter_recovery(struct sock *sk) {
    tcp_event_stats_t *tes = get_or_create_tcp_event_stats(sk);
    if (tes) {
        __sync_fetch_and_add(&tes->recovery_count, 1);
    }
}

static __always_inline void handle_tcp_send_probe0(struct sock *sk) {
    tcp_event_stats_t *tes = get_or_create_tcp_event_stats(sk);
    if (tes) {
        __sync_fetch_and_add(&tes->probe0_count, 1);
    }
}

static __always_inline void handle_tcp_stats(conn_tuple_t* t, struct sock* sk, u8 state) {
    u32 rtt = 0, rtt_var = 0;
#ifdef COMPILE_PREBUILT
    bpf_probe_read_kernel(&rtt, sizeof(rtt), (char*)sk + offset_rtt());
    bpf_probe_read_kernel(&rtt_var, sizeof(rtt_var), (char*)sk + offset_rtt_var());
#else
    BPF_CORE_READ_INTO(&rtt, tcp_sk(sk), srtt_us);
    BPF_CORE_READ_INTO(&rtt_var, tcp_sk(sk), mdev_us);
#endif

    tcp_stats_t stats = {};
    bpf_memset(&stats, 0, sizeof(tcp_stats_t));
    stats.rtt = rtt;
    stats.rtt_var = rtt_var;
    if (state > 0) {
        stats.state_transitions = (1 << state);
    }
    tcp_stats_t *val = update_tcp_stats(t, stats);
    handle_congestion_stats(val, sk);
}

// With btf set, sk and skb must be BTF-typed pointers.
static __always_inline int __handle_skb_consume_udp(struct sock *sk, struct sk_buff *skb, int len, const bool btf) {
    if (len < 0) {
        // peeking or an error happened
        return 0;
    }

    u64 pid_tgid = bpf_get_current_pid_tgid();
    udp_recv_sock_t *st = bpf_map_lookup_elem(&udp_recv_sock, &pid_tgid);
    if (!st) { // no entry means a peek
        return 0;
    }

    conn_tuple_t t;
    bpf_memset(&t, 0, sizeof(conn_tuple_t));
    int data_len = BTF_OR_PROBE_READ(btf, sk_buff_to_tuple, skb, &t);
    if (data_len <= 0) {
        log_debug("ERR(skb_consume_udp): error reading tuple ret=%d", data_len);
        return 0;
    }
    // we are receiving, so we want the daddr to become the laddr
    flip_tuple(&t);

    log_debug("skb_consume_udp: bytes=%d", data_len);
    t.pid = GET_USER_MODE_PID(pid_tgid);
    t.netns = BTF_OR_PROBE_READ(btf, get_netns_from_sock, sk);
    return handle_message(&t, 0, data_len, CONN_DIRECTION_UNKNOWN, 0, 1, PACKET_COUNT_INCREMENT, sk);
}

static __always_inline int handle_skb_consume_udp(struct sock *sk, struct sk_buff *skb, int len) {
    return __handle_skb_consume_udp(sk, skb, len, false);
}

static __always_inline int handle_tcp_recv(u64 pid_tgid, struct sock *skp, int recv) {
    conn_tuple_t t = {};
    if (!read_conn_tuple(&t, skp, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }

    handle_tcp_stats(&t, skp, 0);

    __u32 packets_in = 0;
    __u32 packets_out = 0;
    get_tcp_segment_counts(skp, &packets_in, &packets_out);

    return handle_message(&t, 0, recv, CONN_DIRECTION_UNKNOWN, packets_out, packets_in, PACKET_COUNT_ABSOLUTE, skp);
}

#if defined(COMPILE_CORE) && defined(SOCK_PTR_IS_BTF)
// Variants for programs whose sock pointers are BTF pointers (fentry/fexit arguments and return values).
// They take the tcp_sock pointer once per handler and load tcp_sock fields directly instead of through
// bpf_probe_read_kernel. With a NULL tcp_sock pointer they run the probe-read helpers above.

// tcp_sk_btf returns NULL when the kernel lacks bpf_skc_to_tcp_sock (5.9+) or sk isn't a full TCP socket.
static __always_inline struct tcp_sock *tcp_sk_btf(struct sock *sk) {
    if (!bpf_helper_exists(BPF_FUNC_skc_to_tcp_sock)) {
        return NULL;
    }
    return bpf_skc_to_tcp_sock(sk);
}

static __always_inline void handle_congestion_stats_btf(tcp_stats_t *val, struct tcp_sock *tp) {
    if (val == NULL) {
        return;
    }
    if (bpf_core_field_exists(struct tcp_sock, reord_seen)) {
        val->reord_seen = tp->reord_seen;
    }
    if (bpf_core_field_exists(struct tcp_sock, rcv_ooopack)) {
        val->rcv_ooopack = tp->rcv_ooopack;
    }
    if (bpf_core_field_exists(struct tcp_sock, delivered_ce)) {
        val->delivered_ce = tp->delivered_ce;
    }
    if (bpf_core_field_exists(struct tcp_sock, ecn_flags)) {
        __u8 ecn = tp->ecn_flags;
        val->ecn_negotiated = ecn & 1; // ecn_flags bit 0 (TCP_ECN_OK) indicates whether ECN was negotiated for this connection
    }
}

static __always_inline void handle_tcp_stats_btf(conn_tuple_t *t, struct sock *sk, struct tcp_sock *tp, u8 state) {
    if (!tp) {
        handle_tcp_stats(t, sk, state);
        return;
    }

    tcp_stats_t stats = {};
    bpf_memset(&stats, 0, sizeof(tcp_stats_t));
    stats.rtt = tp->srtt_us;
    stats.rtt_var = tp->mdev_us;
    if (state > 0) {
        stats.state_transitions = (1 << state);
    }
    tcp_stats_t *val = update_tcp_stats(t, stats);
    handle_congestion_stats_btf(val, tp);
}

static __always_inline void get_tcp_segment_counts_btf(struct sock *sk, struct tcp_sock *tp, __u32 *packets_in, __u32 *packets_out) {
    if (!tp) {
        get_tcp_segment_counts(sk, packets_in, packets_out);
        return;
    }
    *packets_out = tp->segs_out;
    *packets_in = tp->segs_in;
}

static __always_inline int handle_tcp_recv_btf(u64 pid_tgid, struct sock *skp, int recv) {
    conn_tuple_t t = {};
    if (!read_conn_tuple_btf(&t, skp, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }

    struct tcp_sock *tp = tcp_sk_btf(skp);
    handle_tcp_stats_btf(&t, skp, tp, 0);

    __u32 packets_in = 0;
    __u32 packets_out = 0;
    get_tcp_segment_counts_btf(skp, tp, &packets_in, &packets_out);

    return handle_message(&t, 0, recv, CONN_DIRECTION_UNKNOWN, packets_out, packets_in, PACKET_COUNT_ABSOLUTE, skp);
}

static __always_inline int handle_retransmit_btf(struct sock *sk, int count) {
    return __handle_retransmit(sk, count, true);
}

static __always_inline int handle_skb_consume_udp_btf(struct sock *sk, struct sk_buff *skb, int len) {
    return __handle_skb_consume_udp(sk, skb, len, true);
}
#endif

__maybe_unused static __always_inline bool tcp_failed_connections_enabled() {
    __u64 val = 0;
    LOAD_CONSTANT("tcp_failed_connections_enabled", val);
    return val > 0;
}

// Field readers for __get_tcp_failure. The _btf variants take a BTF-typed sock pointer and use direct loads.
static __always_inline void read_sk_err(struct sock *sk, int *err) {
    BPF_CORE_READ_INTO(err, sk, sk_err);
}

static __always_inline void read_skc_state(struct sock *sk, unsigned char *state) {
    struct sock_common *skc = (struct sock_common*) sk;
    // the fact that this field is volatile breaks BPF_CORE_READ_INTO, so it must be cast separately
    bpf_probe_read_kernel(state, 1, (unsigned char*) &skc->skc_state);
}

// These readers are gated by COMPILE_CORE only, not SOCK_PTR_IS_BTF like handle_tcp_failure_btf: BTF_OR_PROBE_READ
// names fn##_btf in every CO-RE object (including the kprobe CO-RE tracer, which doesn't define SOCK_PTR_IS_BTF), so
// they must exist there even though only the btf=true path calls them.
#ifdef COMPILE_CORE
static __maybe_unused __always_inline void read_sk_err_btf(struct sock *sk, int *err) {
    *err = sk->sk_err;
}

static __maybe_unused __always_inline void read_skc_state_btf(struct sock *sk, unsigned char *state) {
    *state = sk->__sk_common.skc_state;
}
#endif

// __get_tcp_failure returns an error code for tcp_done/tcp_close, if there was one.
// With btf set, sk must be a BTF-typed pointer.
static __always_inline int __get_tcp_failure(struct sock *sk, const bool btf) {
    int err = 0;
    BTF_OR_PROBE_READ(btf, read_sk_err, sk, &err);
    if (err != 0) {
        return err;
    }

    unsigned char state = 0;
    BTF_OR_PROBE_READ(btf, read_skc_state, sk, &state);
    // we are still in SYN_SENT when the socket closed, meaning the connect was cancelled
    if (state == TCP_SYN_SENT) {
        return TCP_CONN_FAILED_CANCELED;
    }

    return 0;
}

static __always_inline bool is_tcp_failure_recognized(int err) {
    switch(err) {
        case TCP_CONN_FAILED_RESET:
        case TCP_CONN_FAILED_TIMEOUT:
        case TCP_CONN_FAILED_REFUSED:
        case TCP_CONN_FAILED_EHOSTUNREACH:
        case TCP_CONN_FAILED_ENETUNREACH:
        case TCP_CONN_FAILED_CANCELED:
            return true;
        default:
            return false;
    }
}

static __always_inline void report_unrecognized_tcp_failure(int err) {
    // initialize if no-exist
    __u64 one = 1;
    bpf_map_update_with_telemetry(tcp_failure_telemetry, &err, &one, BPF_NOEXIST, -EEXIST);
    __u64 *count = bpf_map_lookup_elem(&tcp_failure_telemetry, &err);
    if (count != NULL) {
        __sync_fetch_and_add(count, one);
    }
}

// record_tcp_failure adds the given TCP failure error code (from __get_tcp_failure) to the connection tuple's stats
// returns an integer to the caller indicating if there was a failure or not
static __always_inline bool record_tcp_failure(conn_tuple_t *t, int err) {
    if (err == 0) {
        return false;
    }
    if (is_tcp_failure_recognized(err)) {
        tcp_stats_t stats = {};
        bpf_memset(&stats, 0, sizeof(tcp_stats_t));
        stats.failure_reason = err;
        update_tcp_stats(t, stats);
        return true;
    }

    report_unrecognized_tcp_failure(err);

    return false;
}

// __handle_tcp_failure handles TCP connection failures on the socket pointer and adds them to the connection tuple
// returns an integer to the caller indicating if there was a failure or not. With btf set, sk must be a BTF-typed
// pointer.
static __always_inline bool __handle_tcp_failure(struct sock *sk, conn_tuple_t *t, const bool btf) {
    if (!tcp_failed_connections_enabled()) {
        return false;
    }
    return record_tcp_failure(t, __get_tcp_failure(sk, btf));
}

static __always_inline bool handle_tcp_failure(struct sock *sk, conn_tuple_t *t) {
    return __handle_tcp_failure(sk, t, false);
}

#if defined(COMPILE_CORE) && defined(SOCK_PTR_IS_BTF)
// handle_tcp_failure for a BTF-typed sock pointer.
static __always_inline bool handle_tcp_failure_btf(struct sock *sk, conn_tuple_t *t) {
    return __handle_tcp_failure(sk, t, true);
}
#endif

// When tcp_done runs before tcp_close (e.g. an RST processed before the application
// closes the socket), it reports the connection's failure and flushes it, but sk_err
// still holds the failure at close. Reporting it there too would flush a second, empty
// record for the connection.
//
// tcp_done and tcp_close (or tcp_disconnect) both delete the connection's
// tcp_ongoing_connect_pid entry, and only the one whose delete succeeds reports the
// failure. A tcp_done that wins leaves a mark, under the same key with this pid, so the
// later tcp_close knows the failure was reported. tcp_done writes the mark before its
// delete, and removes it again if it loses, so a tcp_close whose delete fails always
// sees the mark of a tcp_done that won. A mark tcp_close never consumes (e.g. when it
// can't read the tuple after tcp_done) ages out with the userspace TTL. Prebuilt doesn't
// track failed connections, so it can't report one twice, and leaves no mark: its
// tcp_close usually can't read the tuple after tcp_done, which would leave the mark
// until the TTL.
#define TCP_ONGOING_CONNECT_DONE_PID ((__u32)-1)

// claim_tcp_ongoing_connect_for_done deletes the connection's entry for tcp_done. It
// returns false when a concurrent tcp_close or tcp_disconnect deleted it first: that
// one reports the failure.
__maybe_unused static __always_inline bool claim_tcp_ongoing_connect_for_done(skp_conn_tuple_t *skp_conn) {
#ifndef COMPILE_PREBUILT
    skp_conn_tuple_t done_key = *skp_conn;
    done_key.tup.pid = TCP_ONGOING_CONNECT_DONE_PID;
    pid_ts_t done = {.pid_tgid = 0, .timestamp = bpf_ktime_get_ns()};
    bpf_map_update_with_telemetry(tcp_ongoing_connect_pid, &done_key, &done, BPF_ANY);
#endif
    if (bpf_map_delete_elem(&tcp_ongoing_connect_pid, skp_conn) == 0) {
        return true;
    }
#ifndef COMPILE_PREBUILT
    bpf_map_delete_elem(&tcp_ongoing_connect_pid, &done_key);
#endif
    return false;
}

typedef enum {
    TCP_ONGOING_CONNECT_MISSING, // no entry: it aged out, or the connection predates system-probe
    TCP_ONGOING_CONNECT_REMOVED, // the caller deleted the entry
    TCP_ONGOING_CONNECT_DONE,    // tcp_done deleted it first, and reported any failure it saw
} tcp_ongoing_connect_state_t;

// remove_tcp_ongoing_connect deletes the connection's entry for tcp_close and
// tcp_disconnect, or the mark of a tcp_done that deleted it first.
__maybe_unused static __always_inline tcp_ongoing_connect_state_t remove_tcp_ongoing_connect(skp_conn_tuple_t *skp_conn) {
    if (bpf_map_delete_elem(&tcp_ongoing_connect_pid, skp_conn) == 0) {
        return TCP_ONGOING_CONNECT_REMOVED;
    }
#ifndef COMPILE_PREBUILT
    skp_conn_tuple_t done_key = *skp_conn;
    done_key.tup.pid = TCP_ONGOING_CONNECT_DONE_PID;
    if (bpf_map_delete_elem(&tcp_ongoing_connect_pid, &done_key) == 0) {
        return TCP_ONGOING_CONNECT_DONE;
    }
#endif
    return TCP_ONGOING_CONNECT_MISSING;
}

#endif // __TRACER_STATS_H
