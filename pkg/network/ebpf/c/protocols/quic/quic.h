#ifndef __QUIC_H
#define __QUIC_H

#include "ktypes.h"
#include "bpf_helpers.h"
#include "bpf_telemetry.h"
#include "ip.h"
#include "port_range.h"
#include "tracer/maps.h"
#include "tracer/tracer.h"

// QUIC Initial packets are encrypted with keys derived from the client's first Destination Connection ID, so
// userspace can decrypt them and read the ClientHello and ServerHello (RFC 9001 Section 5.2). This program copies the
// first few long-header datagrams of each UDP flow that starts with a client Initial.

// The header form bit. The fixed bit next to it isn't checked: a peer that greases it (RFC 9287) may clear it in an
// Initial, and the version check rejects other UDP.
#define QUIC_LONG_HEADER_FORM 0x80
// BPF_F_CURRENT_CPU, which the headers that runtime compilation uses on older kernels lack
#define QUIC_CURRENT_CPU 0xffffffffULL
#define QUIC_V1 0x00000001
#define QUIC_V2 0x6b3343cf
// RFC 9000 Section 14.1: a client pads every datagram that carries an Initial to at least 1200 bytes
#define QUIC_MIN_CLIENT_INITIAL 1200
// RFC 9000 Section 7.2: a client's first Destination Connection ID is at least 8 bytes
#define QUIC_MIN_CLIENT_DCID 8
// Per side. The socket filter sees a datagram once per interface it crosses, twice on loopback and three or more times
// across veth and a bridge, and a post-quantum ClientHello can take 3 Initials.
#define QUIC_MAX_DATAGRAMS 12
#define QUIC_FLOW_DONE 0xff
// A GSO batch reaches the socket filter unsplit on loopback and veth; copy the first few datagrams' worth
#define QUIC_MAX_COPY 8192
#define QUIC_RATE_WINDOW_NS 1000000000ULL

static __always_inline bool quic_new_flow_allowed(__u64 now) {
    __u64 limit = 0;
    LOAD_CONSTANT("quic_new_flows_per_second", limit);
    __u32 key = 0;
    quic_rate_limit_t *rl = bpf_map_lookup_elem(&quic_rate_limit, &key);
    if (!rl) {
        return false;
    }
    // CPUs share the entry. Racing resets only let a few extra flows through, and the signed difference keeps a CPU
    // whose clock read trails another's from resetting the window again.
    if ((__s64)(now - rl->window_start) > (__s64)QUIC_RATE_WINDOW_NS) {
        rl->window_start = now;
        rl->new_flows = 0;
    }
    if (rl->new_flows >= limit) {
        return false;
    }
    __sync_fetch_and_add(&rl->new_flows, 1);
    return true;
}

// is_quic_long_header matches a QUIC v1 or v2 long-header packet and reports whether it is an Initial, and its
// Destination Connection ID length.
static __always_inline bool is_quic_long_header(struct __sk_buff *skb, __u32 off, bool *initial, __u8 *dcid_len) {
    __u8 hdr[6] = {0};
    if (bpf_skb_load_bytes(skb, off, hdr, sizeof(hdr)) < 0) {
        return false;
    }
    if (!(hdr[0] & QUIC_LONG_HEADER_FORM)) {
        return false;
    }
    __u32 version = (__u32)hdr[1] << 24 | (__u32)hdr[2] << 16 | (__u32)hdr[3] << 8 | hdr[4];
    __u8 type = (hdr[0] >> 4) & 0x3;
    if (version == QUIC_V1) {
        *initial = type == 0;
    } else if (version == QUIC_V2) {
        *initial = type == 1;
    } else {
        return false;
    }
    *dcid_len = hdr[5];
    return true;
}

static __always_inline void quic_copy_initials(struct __sk_buff *skb) {
    skb_info_t skb_info = {0};
    conn_tuple_t tup = {0};
    if (!read_conn_tuple_skb(skb, &skb_info, &tup)) {
        return;
    }
    // data_end comes from the IP header, which a packet socket sees before the kernel checks it
    if (skb_info.data_end <= skb_info.data_off || skb_info.data_end > skb->len) {
        return;
    }
    __u32 payload_len = skb_info.data_end - skb_info.data_off;
    bool initial = false;
    __u8 dcid_len = 0;
    if (!is_quic_long_header(skb, skb_info.data_off, &initial, &dcid_len)) {
        return;
    }

    conn_tuple_t normalized = tup;
    normalized.pid = 0;
    normalized.netns = 0;
    const bool flipped = normalize_tuple(&normalized);

    __u64 now = bpf_ktime_get_ns();
    quic_flow_budget_t *budget = bpf_map_lookup_elem(&quic_flow_budget, &normalized);
    bool from_client = true;
    if (!budget) {
        // Only a padded Initial starts a flow, and not one that looks like a server's reply, which would spend a token
        // on a flow whose first Initial was missed. A server pads its Initials too, and may use connection IDs as long
        // as a client's, so userspace swaps the sides when the other side's Initial is the one that decrypts as the
        // client's.
        if (!initial || payload_len < QUIC_MIN_CLIENT_INITIAL || dcid_len < QUIC_MIN_CLIENT_DCID) {
            return;
        }
        if (!is_ephemeral_port(tup.sport) && is_ephemeral_port(tup.dport)) {
            return;
        }
        if (!quic_new_flow_allowed(now)) {
            return;
        }
        quic_flow_budget_t fresh = { .updated = now, .client_count = 1, .client_flipped = flipped };
        if (bpf_map_update_with_telemetry(quic_flow_budget, &normalized, &fresh, BPF_NOEXIST, -EEXIST) < 0) {
            return;
        }
    } else {
        from_client = flipped == budget->client_flipped;
        if (from_client) {
            if (budget->client_count >= QUIC_MAX_DATAGRAMS) {
                return;
            }
            __sync_fetch_and_add(&budget->client_count, 1);
        } else {
            if (budget->server_count >= QUIC_MAX_DATAGRAMS) {
                return;
            }
            __sync_fetch_and_add(&budget->server_count, 1);
        }
        budget->updated = now;
    }

    quic_initial_event_t event = {
        .tup = normalized,
        .off = skb_info.data_off,
        .len = skb_info.data_end,
        .flipped = flipped,
        .client = from_client,
    };
    if (event.len > skb_info.data_off + QUIC_MAX_COPY) {
        event.len = skb_info.data_off + QUIC_MAX_COPY;
    }
    // For socket filters, the upper 32 bits of flags ask the kernel to append that many bytes of the packet.
    __u64 flags = QUIC_CURRENT_CPU | ((__u64)event.len << 32);
    bpf_perf_event_output(skb, &quic_initial_events, flags, &event, sizeof(event));
}

#endif
