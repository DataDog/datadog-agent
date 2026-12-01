#ifndef __CONNTRACK_NUMA_H
#define __CONNTRACK_NUMA_H

// Per-NUMA-node conntrack NAT maps (network_config.conntrack_numa_local_maps).
//
// With the setting on, userspace creates `conntrack_numa`, an ARRAY_OF_MAPS indexed by NUMA node ID whose inner maps
// are LRU hashes allocated on their node, and passes it to every program that reads or writes NAT translations in
// place of the placeholder each maps header declares. The `conntrack_numa_nodes` constant is then the outer map's
// size. With the setting off it is 0, the placeholder is a one-element array, and the verifier prunes every branch
// that reaches it, since the branch condition is a known constant.
//
// Writes go to the map of the node the program runs on. Both directions of a connection are written together, by the
// same program on the same CPU, so they land in the same node map.

#include "bpf_helpers.h"
#include "compiler.h"

#include "conntrack/types.h"

// CONNTRACK_NUMA_MAX_NODES bounds the lookups for the verifier, and is the number of steps conntrack_numa_lookup
// spells out. Hosts with more nodes keep the single map. It matches conntrackNUMAMaxNodes in
// pkg/network/tracer/conntrack_nat_maps.go.
#define CONNTRACK_NUMA_MAX_NODES 8

static __always_inline __u32 conntrack_numa_nodes() {
    __u64 val = 0;
    LOAD_CONSTANT("conntrack_numa_nodes", val);
    return (__u32)val;
}

// conntrack_numa_local_map returns the map of the node the program runs on. A node that had no CPUs when the maps were
// created has no map, so its CPUs use the map of conntrack_numa_fallback_node.
static __always_inline void *conntrack_numa_local_map() {
    __u32 node = bpf_get_numa_node_id();
    void *m = bpf_map_lookup_elem(&conntrack_numa, &node);
    if (m) {
        return m;
    }
    __u64 fallback = 0;
    LOAD_CONSTANT("conntrack_numa_fallback_node", fallback);
    node = (__u32)fallback;
    return bpf_map_lookup_elem(&conntrack_numa, &node);
}

// conntrack_numa_lookup_node looks key up in the map at slot i, counted from local and wrapping at n
static __always_inline conntrack_tuple_t *conntrack_numa_lookup_node(conntrack_tuple_t *key, void **found, __u32 local, __u32 n, __u32 i) {
    if (i >= n) {
        return NULL;
    }
    __u32 idx = local + i;
    if (idx >= n) {
        idx -= n;
    }
    void *m = bpf_map_lookup_elem(&conntrack_numa, &idx);
    if (!m) {
        return NULL;
    }
    conntrack_tuple_t *val = bpf_map_lookup_elem(m, key);
    if (val) {
        *found = m;
    }
    return val;
}

// conntrack_numa_lookup looks key up in the local node's map, then in the other nodes' maps. On success, *found is the
// map holding the entry, so the caller can check the other direction in the same map. Unrolled by hand, since clang
// doesn't unroll the loop: one step per slot, CONNTRACK_NUMA_MAX_NODES of them.
static __always_inline conntrack_tuple_t *conntrack_numa_lookup(conntrack_tuple_t *key, void **found) {
    __u32 n = conntrack_numa_nodes();
    __u32 local = bpf_get_numa_node_id();
    if (local >= n) {
        local = 0;
    }
    conntrack_tuple_t *val = NULL;
#define CONNTRACK_NUMA_LOOKUP_STEP(i)                                       \
    if (!val) {                                                             \
        val = conntrack_numa_lookup_node(key, found, local, n, i);          \
    }
    CONNTRACK_NUMA_LOOKUP_STEP(0)
    CONNTRACK_NUMA_LOOKUP_STEP(1)
    CONNTRACK_NUMA_LOOKUP_STEP(2)
    CONNTRACK_NUMA_LOOKUP_STEP(3)
    CONNTRACK_NUMA_LOOKUP_STEP(4)
    CONNTRACK_NUMA_LOOKUP_STEP(5)
    CONNTRACK_NUMA_LOOKUP_STEP(6)
    CONNTRACK_NUMA_LOOKUP_STEP(7)
#undef CONNTRACK_NUMA_LOOKUP_STEP
    _Static_assert(CONNTRACK_NUMA_MAX_NODES == 8, "conntrack_numa_lookup has a step per node");
    return val;
}

#endif
