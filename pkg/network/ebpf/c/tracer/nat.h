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
__maybe_unused static __always_inline bool nat_lookup_uses_conntracker() {
    __u64 mode = nat_lookup_mode();
    return mode == NAT_LOOKUP_CONNTRACK || mode == NAT_LOOKUP_CONNTRACK_NUMA;
}

// conntrack_entry_maps_back copies the conntrack entry at other into copy, and checks that the entry for the other
// direction, in ct_map, maps back to sock_tup. The map's elements are preallocated, so a concurrent update can reuse one
// while it's being read; the check rejects a copy torn by that, or taken after it. The copy becomes a key, so its _pad,
// the insert stamp of the per-node maps, is moved to stamp, when not NULL, and zeroed.
static __always_inline bool conntrack_entry_maps_back(void *ct_map, conntrack_tuple_t *other, conntrack_tuple_t *copy, conn_tuple_t *sock_tup, __u32 *stamp) {
    *copy = *other;
    if (stamp) {
        *stamp = copy->_pad;
    }
    copy->_pad = 0;
    conntrack_tuple_t *back = bpf_map_lookup_elem(ct_map, copy);
    return back &&
        back->saddr_h == sock_tup->saddr_h && back->saddr_l == sock_tup->saddr_l &&
        back->daddr_h == sock_tup->daddr_h && back->daddr_l == sock_tup->daddr_l &&
        back->sport == sock_tup->sport && back->dport == sock_tup->dport &&
        back->netns == sock_tup->netns;
}

// conntrack_key_from_sock sets key to the conntrack tuple of the socket's own direction
__maybe_unused static __always_inline void conntrack_key_from_sock(conntrack_tuple_t *key, conn_tuple_t *sock_tup) {
    bpf_memset(key, 0, sizeof(*key));
    key->saddr_h = sock_tup->saddr_h;
    key->saddr_l = sock_tup->saddr_l;
    key->daddr_h = sock_tup->daddr_h;
    key->daddr_l = sock_tup->daddr_l;
    key->sport = sock_tup->sport;
    key->dport = sock_tup->dport;
    key->netns = sock_tup->netns;
    key->metadata = sock_tup->metadata & (CONN_TYPE_TCP | CONN_V6);
}

#ifndef COMPILE_PREBUILT
// conntrack_numa_try_slot looks the socket's tuple up in the node map at slot i of the lookup order, and checks its
// other direction in the same map. On success key holds the other direction and stamp its insert stamp. key is reset
// first, since a failed check leaves a copy of the entry in it.
__maybe_unused static __always_inline bool conntrack_numa_try_slot(__u32 local, __u32 n, __u32 i, conntrack_tuple_t *key, conn_tuple_t *sock_tup, __u32 *stamp) {
    void *node_map = conntrack_numa_slot_map(local, n, i);
    if (!node_map) {
        return false;
    }
    conntrack_key_from_sock(key, sock_tup);
    conntrack_tuple_t *other = bpf_map_lookup_elem(node_map, key);
    return other && conntrack_entry_maps_back(node_map, other, key, sock_tup, stamp);
}

// conntrack_numa_find finds the socket's translation in the eBPF conntracker's per-node maps. Each map is checked for
// both directions, so a map whose other direction was evicted doesn't hide a complete copy in another map. When more
// than one map has a complete pair, the tuple was reused on another node before the older connection's entries were
// deleted, so the newest insert wins; on a tie, the earliest in the lookup order, which starts at the local node.
// Spelled out, since clang doesn't unroll the loop: one step per slot. The winning slot is looked up again rather
// than copied, to spare the stack.
__maybe_unused static __always_inline bool conntrack_numa_find(__u32 n, conntrack_tuple_t *key, conn_tuple_t *sock_tup) {
    __u32 local = conntrack_numa_local_slot(n);
    bool found = false;
    __u32 best = 0;
    __u32 best_stamp = 0;
    __u32 stamp = 0;
#define CONNTRACK_NUMA_FIND_STEP(i)                                                           \
    if (conntrack_numa_try_slot(local, n, i, key, sock_tup, &stamp) &&                        \
        (!found || conntrack_numa_newer(stamp, best_stamp))) {                                \
        found = true;                                                                         \
        best = i;                                                                             \
        best_stamp = stamp;                                                                   \
    }
    CONNTRACK_NUMA_FIND_STEP(0)
    CONNTRACK_NUMA_FIND_STEP(1)
    CONNTRACK_NUMA_FIND_STEP(2)
    CONNTRACK_NUMA_FIND_STEP(3)
#undef CONNTRACK_NUMA_FIND_STEP
    _Static_assert(CONNTRACK_NUMA_MAX_NODES == 4, "conntrack_numa_find has a step per node");
    // a concurrent update can remove the pair in between; that's a miss, as it would have been a moment later
    return found && conntrack_numa_try_slot(local, n, best, key, sock_tup, &stamp);
}
#endif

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
    conntrack_key_from_sock(&key, sock_tup);

    // keyed by the socket's netns: like net_dev_queue, this only sees NAT in the socket's own namespace. The value is
    // the other direction of the connection, so the packets on the socket's side are its inverse.
    bool found = false;
#ifndef COMPILE_PREBUILT
    // the prebuilt tracer leaves this out. Userspace sets the number of nodes, with NAT_LOOKUP_CONNTRACK_NUMA, only
    // when it shares the per-node maps; see conntrack/numa.h for why the test is on it rather than on the mode.
    __u32 numa_nodes = conntrack_numa_nodes();
    if (numa_nodes != 0) {
        barrier_var(numa_nodes);
        found = conntrack_numa_find(numa_nodes, &key, sock_tup);
    } else
#endif
    {
        conntrack_tuple_t *other = bpf_map_lookup_elem(&conntrack, &key);
        found = other && conntrack_entry_maps_back(&conntrack, other, &key, sock_tup, NULL);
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
