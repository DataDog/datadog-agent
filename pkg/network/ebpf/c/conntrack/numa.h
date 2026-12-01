#ifndef __CONNTRACK_NUMA_H
#define __CONNTRACK_NUMA_H

// Per-NUMA-node conntrack NAT maps (network_config.conntrack_numa_local_maps).
//
// With the setting on, userspace creates `conntrack_numa`, an ARRAY_OF_MAPS indexed by NUMA node ID whose inner maps
// are LRU hashes allocated on their node, and passes it to every program that reads or writes NAT translations in
// place of the placeholder each maps header declares. The `conntrack_numa_nodes` constant is then the outer map's
// size. With the setting off it is 0, and the placeholder is a one-element array that the per-node code can't use.
//
// So that code must never reach the verifier with the placeholder. Callers test conntrack_numa_nodes() == 0 first,
// then barrier_var() so the compiler can't fold that test into another one, such as n > 1: verifiers before 5.0 only
// follow the taken side of an equality test of a known value.
// - Before 4.14 (BPF_F_NUMA_NODE and bpf_map.numa_node), it is 0 without reading the constant: a compile-time 0 for
//   runtime compilation, and for CO-RE a field relocation, which loads as an immediate that every verifier tracks.
//   Userspace also keeps the single map before 4.14, so this never hides maps it created.
// - From 4.14, it reads the constant, whose value the verifier tracks.
//
// Writes go to the map of the node the program runs on. Both directions of a connection are written together, by the
// same program on the same CPU, so they land in the same node map. Each value's _pad holds a coarse insert time
// (conntrack_numa_stamp), so that when a reused tuple leaves an older pair in another node's map, lookups take the
// newest. _pad is zeroed wherever a value becomes a key.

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
#if defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE < KERNEL_VERSION(4, 14, 0)
    return 0;
#else
#ifdef COMPILE_CORE
    // from 4.14, along with map-in-map (4.12) and bpf_get_numa_node_id (4.10). A field relocation, unlike an enum
    // one, loads as a 32-bit immediate, whose value old verifiers track.
    if (!bpf_core_field_exists(((struct bpf_map *)0)->numa_node)) {
        return 0;
    }
#endif
    __u64 val = 0;
    LOAD_CONSTANT("conntrack_numa_nodes", val);
    return (__u32)val;
#endif
}

// conntrack_numa_stamp returns the coarse insert time stored in values' _pad: milliseconds, roughly, wrapping after
// about 50 days. Compare stamps with conntrack_numa_newer.
__maybe_unused static __always_inline __u32 conntrack_numa_stamp() {
    return (__u32)(bpf_ktime_get_ns() >> 20);
}

// conntrack_numa_newer says whether stamp a is later than b, allowing for wrapping
__maybe_unused static __always_inline bool conntrack_numa_newer(__u32 a, __u32 b) {
    return (__s32)(a - b) > 0;
}

// conntrack_numa_populated_slot returns the r-th slot that has a map, r < conntrack_numa_populated, for spreading
// the startup dump; userspace sets the slots' node IDs in conntrack_numa_slot<r>.
__maybe_unused static __always_inline __u32 conntrack_numa_populated_slot(__u32 r) {
    __u64 slot = 0;
    switch (r) {
    case 0:
        LOAD_CONSTANT("conntrack_numa_slot0", slot);
        break;
    case 1:
        LOAD_CONSTANT("conntrack_numa_slot1", slot);
        break;
    case 2:
        LOAD_CONSTANT("conntrack_numa_slot2", slot);
        break;
    default:
        LOAD_CONSTANT("conntrack_numa_slot3", slot);
        break;
    }
    _Static_assert(CONNTRACK_NUMA_MAX_NODES == 4, "conntrack_numa_populated_slot has a case per node");
    return (__u32)slot;
}

__maybe_unused static __always_inline __u32 conntrack_numa_populated() {
    __u64 val = 0;
    LOAD_CONSTANT("conntrack_numa_populated", val);
    return (__u32)val;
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
