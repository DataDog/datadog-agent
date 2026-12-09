#ifndef __TRACER_EVENTS_H
#define __TRACER_EVENTS_H

#include "bpf_helpers.h"
#include "bpf_telemetry.h"
#include "bpf_builtins.h"

#include "tracer/tracer.h"
#include "tracer/maps.h"
#include "tracer/stats.h"
#include "tracer/nat.h"
#include "tracer/telemetry.h"
#include "cookie.h"
#include "ip.h"
#include "port_range.h"

#ifdef COMPILE_CORE
#define MSG_PEEK 2
#endif

// store_tcp_close_args saves what the tcp_close return hook needs to clean up protocol classification. The packets'
// tuple is resolved now, because userspace deletes a NAT'd connection's conntrack entry once it sees the close event.
static __always_inline void store_tcp_close_args(__u64 pid_tgid, conn_tuple_t *t) {
    tcp_close_args_t args = {};
    args.tup = *t;
    conn_tuple_t norm = *t;
    norm.pid = 0;
    norm.netns = 0;
    normalize_tuple(&norm);
    args.has_skb_tup = get_skb_tuple(t, &norm, &args.skb_tup, NULL);
    bpf_map_update_with_telemetry(tcp_close_args, &pid_tgid, &args, BPF_ANY);
}

static __always_inline void clean_protocol_classification(tcp_close_args_t *args) {
    conn_tuple_t conn_tuple = args->tup;
    conn_tuple.pid = 0;
    conn_tuple.netns = 0;
    normalize_tuple(&conn_tuple);
    delete_protocol_stack(&conn_tuple, NULL, FLAG_TCP_CLOSE_DELETION);
    bpf_map_delete_elem(&tls_enhanced_tags, &conn_tuple);

    conn_tuple_t skb_tup;
    if (args->has_skb_tup) {
        skb_tup = args->skb_tup;
    } else if (nat_lookup_mode() == NAT_LOOKUP_CONNTRACK || !get_skb_tuple(&args->tup, &conn_tuple, &skb_tup, NULL)) {
        // retried because net_dev_queue may first have recorded the packets' tuple for the FIN or RST that
        // tcp_close itself sent
        return;
    }

    delete_protocol_stack(&skb_tup, NULL, FLAG_TCP_CLOSE_DELETION);
    bpf_map_delete_elem(&tls_enhanced_tags, &skb_tup);
    bpf_map_delete_elem(&conn_tuple_to_socket_skb_conn_tuple, &conn_tuple);
}

// clean_skb_tuple_protocol_classification deletes the protocol classification under the tuple of a NAT'd socket's
// packets, for a connection tcp_done flushes before close(). Call it before the flush: once userspace sees the flush it
// deletes the connection's conntrack entry, and then tcp_close can't find that tuple. The net_dev_queue cache isn't
// deleted from userspace, so tcp_close still cleans up in that mode.
static __always_inline void clean_skb_tuple_protocol_classification(conn_tuple_t *t) {
    if (!is_protocol_classification_supported() || nat_lookup_mode() == NAT_LOOKUP_SKB_CACHE) {
        return;
    }
    conn_tuple_t norm = *t;
    norm.pid = 0;
    norm.netns = 0;
    normalize_tuple(&norm);
    conn_tuple_t skb_tup;
    if (!get_skb_tuple(t, &norm, &skb_tup, NULL)) {
        return;
    }
    delete_protocol_stack(&skb_tup, NULL, FLAG_TCP_CLOSE_DELETION);
    bpf_map_delete_elem(&tls_enhanced_tags, &skb_tup);
}

__maybe_unused static __always_inline __u64 get_ringbuf_flags(size_t data_size) {
    __u64 ringbuffer_wakeup_size = 0;
    LOAD_CONSTANT("ringbuffer_wakeup_size", ringbuffer_wakeup_size);
    if (ringbuffer_wakeup_size == 0) {
        return 0;
    }

    __u64 sz = bpf_ringbuf_query(&conn_close_event, DD_BPF_RB_AVAIL_DATA);
    return (sz + data_size) >= ringbuffer_wakeup_size ? DD_BPF_RB_FORCE_WAKEUP : DD_BPF_RB_NO_WAKEUP;
}

__maybe_unused static __always_inline void submit_closed_conn_event(void *ctx, int cpu, void *event_data, size_t data_size) {
    __u64 ringbuffers_enabled = 0;
    LOAD_CONSTANT("ringbuffers_enabled", ringbuffers_enabled);
    if (ringbuffers_enabled > 0) {
        bpf_ringbuf_output(&conn_close_event, event_data, data_size, get_ringbuf_flags(data_size));
    } else {
        bpf_perf_event_output(ctx, &conn_close_event, cpu, event_data, data_size);
    }
}

static __always_inline int cleanup_conn(void *ctx, conn_tuple_t *tup, struct sock *sk) {
    u32 cpu = bpf_get_smp_processor_id();
    // Will hold the full connection data to send through the perf or ring buffer
    conn_t conn = {};
    bpf_memset(&conn, 0, sizeof(conn_t));
    conn.tup = *tup;
    conn_stats_entry_t *cse = NULL;
    tcp_nopid_stats_t *nps = NULL;
    bool is_tcp = get_proto(&conn.tup) == CONN_TYPE_TCP;
    bool is_udp = get_proto(&conn.tup) == CONN_TYPE_UDP;
    bool flushable = false;

    // One entry holds both the TCP and the connection stats. A TCP-only entry (see conn_stats_entry_t) has a
    // zeroed conn_stats half and is reported with zeroed conn_stats.
    cse = bpf_map_lookup_elem(&conn_stats, &(conn.tup));
    // if we were able to delete the entry, it signals that no other threads have flushed it
    if (cse && (bpf_map_delete_elem(&conn_stats, &(conn.tup)) == 0)) {
        flushable = true;
        conn.conn_stats = cse->conn_stats;
        conn.tcp_stats = cse->tcp_stats;
    }

    // A TCP connection with no conn_stats entry (conn_stats was full) may have its TCP stats in
    // tcp_stats_fallback: report it with those and zeroed conn_stats. Any other connection can still have a
    // fallback entry left by a race with adoption; just delete it. That includes one whose conn_stats entry
    // another CPU is flushing (our delete lost): reporting the fallback entry would emit a second close.
    if (is_tcp && tcp_stats_fallback_in_use()) {
        bool report = !cse;
        bool taken = take_tcp_stats_fallback(&conn.tup, report ? &conn.tcp_stats : NULL, false);
        flushable = flushable || (report && taken);
    }

    if (is_udp && !flushable) {
        increment_telemetry_count(udp_dropped_conns);
        return -1;
    }

    if (is_tcp) {
        if (!flushable) {
            // Nothing to report. The SYN-retransmit lookup uses the PID-bearing tuple, so it only matches (and
            // deletes) the zero-PID entry when the PID is 0: another PID sharing the socket may still own it.
            nps = bpf_map_lookup_elem(&tcp_nopid_stats, &(conn.tup));
            if (nps) {
                increment_telemetry_count_times(tcp_syn_retransmit, nps->retransmits);
                bpf_map_delete_elem(&tcp_nopid_stats, &(conn.tup));
            }
#if !defined(COMPILE_PREBUILT)
            // Drop the zero-PID event counters. An entry with no retransmits holds nothing else, so delete it;
            // otherwise keep the retransmit count and clear only the event counters.
            conn.tup.pid = 0;
            nps = bpf_map_lookup_elem(&tcp_nopid_stats, &(conn.tup));
            if (nps) {
                if (nps->retransmits == 0) {
                    bpf_map_delete_elem(&tcp_nopid_stats, &(conn.tup));
                } else {
                    nps->events.rto_count = 0;
                    nps->events.recovery_count = 0;
                    nps->events.probe0_count = 0;
                }
            }
#endif
            return -1;
        }

        // Retransmits and RTO/recovery/probe0 counters (zero-PID keyed): one lookup, one delete.
        // Copy the value out before deleting the entry.
        conn.tup.pid = 0;
        nps = bpf_map_lookup_elem(&tcp_nopid_stats, &(conn.tup));
        if (nps) {
            conn.tcp_stats.retransmits = nps->retransmits;
#if !defined(COMPILE_PREBUILT)
            // Prebuilt doesn't hook the RTO/recovery/probe0 functions, so its counters are always zero.
            conn.tcp_stats.tcp_event_stats = nps->events;
#endif
            bpf_map_delete_elem(&tcp_nopid_stats, &(conn.tup));
        }
        conn.tup.pid = tup->pid;
        conn.tcp_stats.state_transitions |= (1 << TCP_CLOSE);

        if (sk) {
            __u32 packets_in = 0;
            __u32 packets_out = 0;
            __u32 total_retrans = 0;
            get_tcp_segment_counts(sk, &packets_in, &packets_out);
            get_tcp_retrans_counts(sk, &total_retrans);

            if (packets_out > conn.conn_stats.sent_packets) {
                conn.conn_stats.sent_packets = packets_out;
            }
            if (packets_in > conn.conn_stats.recv_packets) {
                conn.conn_stats.recv_packets = packets_in;
            }
            if (total_retrans > conn.tcp_stats.retransmits) {
                conn.tcp_stats.retransmits = total_retrans;
            }
#if !defined(COMPILE_PREBUILT)
            finalize_congestion_stats(sk, &conn.tcp_stats);
#endif
        }
    }

    // update the `duration` field to reflect the duration of the
    // connection; `duration` had the creation timestamp for
    // the conn_stats_ts_t object up to now. we re-use this field
    // for the duration since we would overrun stack size limits
    // if we added another field
    conn.conn_stats.duration = bpf_ktime_get_ns() - conn.conn_stats.duration;

    submit_closed_conn_event(ctx, cpu, &conn, sizeof(conn_t));
    return 0;
}

#endif // __TRACER_EVENTS_H
