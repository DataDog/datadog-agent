#ifndef __TRACER_NAT_H
#define __TRACER_NAT_H

#include "bpf_helpers.h"
#include "bpf_builtins.h"
#include "conn_tuple.h"
#include "conntrack/types.h"
#include "port_range.h"
#include "tracer/maps.h"
#ifndef COMPILE_PREBUILT
#include "conntrack/numa.h"
#endif

// Values of the nat_lookup_mode constant. Only one of the maps can hold entries, so userspace
// picks it at load time and the other lookups are skipped. Without the constant, conntrack and the skb cache are tried.
#define NAT_LOOKUP_CONNTRACK 1
#define NAT_LOOKUP_SKB_CACHE 2
// the eBPF conntracker's per-NUMA-node maps, conntrack_numa, see conntrack/numa.h
#define NAT_LOOKUP_CONNTRACK_NUMA 3

static __always_inline __u64 nat_lookup_mode() {
    __u64 val = 0;
    LOAD_CONSTANT("nat_lookup_mode", val);
    return val;
}

// nat_lookup_uses_conntracker says whether NAT'd tuples come from the eBPF conntracker's maps, single or per node
static __always_inline bool nat_lookup_uses_conntracker() {
    __u64 mode = nat_lookup_mode();
    return mode == NAT_LOOKUP_CONNTRACK || mode == NAT_LOOKUP_CONNTRACK_NUMA;
}

// conntrack_entry_maps_back copies the conntrack entry at other into copy, and checks that the entry for the other
// direction, in ct_map, maps back to sock_tup. The map's elements are preallocated, so a concurrent update can reuse one
// while it's being read; the check rejects a copy torn by that, or taken after it.
static __always_inline bool conntrack_entry_maps_back(void *ct_map, conntrack_tuple_t *other, conntrack_tuple_t *copy, conn_tuple_t *sock_tup) {
    *copy = *other;
    conntrack_tuple_t *back = bpf_map_lookup_elem(ct_map, copy);
    return back &&
        back->saddr_h == sock_tup->saddr_h && back->saddr_l == sock_tup->saddr_l &&
        back->daddr_h == sock_tup->daddr_h && back->daddr_l == sock_tup->daddr_l &&
        back->sport == sock_tup->sport && back->dport == sock_tup->dport &&
        back->netns == sock_tup->netns;
}

// get_skb_tuple finds the tuple the protocol classifier saw for a socket whose packets were NAT'd. sock_tup is the
// socket's tuple, netns included; norm_sock_tup is the same tuple normalized, without netns and pid. On success
// skb_tup holds the packets' tuple, normalized, without netns and pid, and, unless flipped is NULL, flipped says whether
// normalizing it flipped it from the socket's side (the socket's end as the source).
static __always_inline bool get_skb_tuple(conn_tuple_t *sock_tup, conn_tuple_t *norm_sock_tup, conn_tuple_t *skb_tup, bool *flipped) {
    __u64 mode = nat_lookup_mode();
    if (mode == NAT_LOOKUP_SKB_CACHE) {
        goto skb_cache;
    }

    conntrack_tuple_t key;
    bpf_memset(&key, 0, sizeof(key));
    key.saddr_h = sock_tup->saddr_h;
    key.saddr_l = sock_tup->saddr_l;
    key.daddr_h = sock_tup->daddr_h;
    key.daddr_l = sock_tup->daddr_l;
    key.sport = sock_tup->sport;
    key.dport = sock_tup->dport;
    key.netns = sock_tup->netns;
    key.metadata = sock_tup->metadata & (CONN_TYPE_TCP | CONN_V6);

    // keyed by the socket's netns: like net_dev_queue, this only sees NAT in the socket's own namespace. The value is
    // the other direction of the connection, so the packets on the socket's side are its inverse.
    bool found = false;
#ifndef COMPILE_PREBUILT
    // the prebuilt tracer leaves this out, and userspace never sets the mode for it
    if (mode == NAT_LOOKUP_CONNTRACK_NUMA) {
        // both directions are written to the same node map, so the reverse entry is checked in the map that held this one
        void *node_map = NULL;
        conntrack_tuple_t *other = conntrack_numa_lookup(&key, &node_map);
        found = other && node_map && conntrack_entry_maps_back(node_map, other, &key, sock_tup);
    } else
#endif
    {
        conntrack_tuple_t *other = bpf_map_lookup_elem(&conntrack, &key);
        found = other && conntrack_entry_maps_back(&conntrack, other, &key, sock_tup);
    }
    if (found) {
        bpf_memset(skb_tup, 0, sizeof(conn_tuple_t));
        skb_tup->saddr_h = key.daddr_h;
        skb_tup->saddr_l = key.daddr_l;
        skb_tup->daddr_h = key.saddr_h;
        skb_tup->daddr_l = key.saddr_l;
        skb_tup->sport = key.dport;
        skb_tup->dport = key.sport;
        skb_tup->metadata = sock_tup->metadata;
        bool f = normalize_tuple(skb_tup);
        if (flipped) {
            *flipped = f;
        }
        return true;
    }

    if (nat_lookup_uses_conntracker()) {
        return false;
    }

skb_cache:
    // without the conntracker's map, the net_dev_queue probe recorded the mapping, with the packets' tuple as it left
    // the socket
    conn_tuple_t *cached = bpf_map_lookup_elem(&conn_tuple_to_socket_skb_conn_tuple, norm_sock_tup);
    if (!cached) {
        return false;
    }
    *skb_tup = *cached;
    bool f = normalize_tuple(skb_tup);
    if (flipped) {
        *flipped = f;
    }
    return true;
}

#endif
