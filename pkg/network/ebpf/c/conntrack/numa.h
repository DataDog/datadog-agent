#ifndef __CONNTRACK_NUMA_H
#define __CONNTRACK_NUMA_H

// Per-NUMA-node conntrack NAT maps (network_config.conntrack_numa_local_maps).
//
// With the setting on, userspace creates `conntrack_numa`, an ARRAY_OF_MAPS indexed by NUMA node ID whose inner maps
// are LRU hashes allocated on their node, and passes it to every program that reads or writes NAT translations in
// place of the placeholder each maps header declares. The `conntrack_numa_nodes` constant is then the outer map's
// size. With the setting off it is 0, and the placeholder is a one-element array that the per-node code can't use.
//
// So that code must never reach the verifier with the placeholder. Callers branch on conntrack_numa_nodes() == 0:
// - On kernels without ARRAY_OF_MAPS (4.12), and so possibly without bpf_get_numa_node_id (4.10), it is 0 without
//   reading the constant: a compile-time 0 for runtime compilation, and a CO-RE field relocation, which loads as an
//   immediate, for CO-RE. Verifiers of all versions follow only the taken side of an equality test of an immediate.
// - On newer kernels, it reads the constant. The verifier tracks the values of constants since 4.14, and follows only
//   the taken side of the equality test.
// Kernels 4.12 and 4.13 have both features but don't track constants; there the flag-off programs may be rejected.

// Writes go to the map of the node the program runs on. Both directions of a connection are written together, by the
// same program on the same CPU, so they land in the same node map.

#include "bpf_helpers.h"
#include "bpf_core_read.h"
#include "compiler.h"
#ifdef COMPILE_RUNTIME
#include <linux/version.h>
#endif

#include "conntrack/types.h"

// CONNTRACK_NUMA_MAX_NODES bounds the lookups for the verifier, and is the number of steps the lookup in tracer/nat.h
// spells out. Hosts with more nodes keep the single map. It matches conntrackNUMAMaxNodes in
// pkg/network/tracer/conntrack_nat_maps.go.
#define CONNTRACK_NUMA_MAX_NODES 4

// conntrack_numa_nodes returns the number of slots of conntrack_numa, 0 without per-node maps. See above for why
// callers must test it for equality with 0 before any other use of the per-node maps.
__maybe_unused static __always_inline __u32 conntrack_numa_nodes() {
#if defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE < KERNEL_VERSION(4, 12, 0)
    return 0;
#else
#ifdef COMPILE_CORE
    // the map-in-map field, from 4.12, along with bpf_get_numa_node_id (4.10). A field relocation, unlike an enum one,
    // loads as a 32-bit immediate, whose value old verifiers track.
    if (!bpf_core_field_exists(((struct bpf_map *)0)->inner_map_meta)) {
        return 0;
    }
#endif
    __u64 val = 0;
    LOAD_CONSTANT("conntrack_numa_nodes", val);
    return (__u32)val;
#endif
}

// conntrack_numa_local_map returns the map of the node the program runs on. A node that had no CPUs when the maps were
// created has no map, so its CPUs use the map of conntrack_numa_fallback_node.
__maybe_unused static __always_inline void *conntrack_numa_local_map() {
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

// conntrack_numa_slot_map returns the map at slot i of the lookup order: the local node's slot first, then the
// following slots, wrapping at n. NULL past the last slot, or for a slot without a map.
__maybe_unused static __always_inline void *conntrack_numa_slot_map(__u32 local, __u32 n, __u32 i) {
    if (i >= n) {
        return NULL;
    }
    __u32 idx = local + i;
    if (idx >= n) {
        idx -= n;
    }
    return bpf_map_lookup_elem(&conntrack_numa, &idx);
}

// conntrack_numa_local_slot returns the local node's slot, for conntrack_numa_slot_map
__maybe_unused static __always_inline __u32 conntrack_numa_local_slot(__u32 n) {
    __u32 local = bpf_get_numa_node_id();
    return local < n ? local : 0;
}

#endif
