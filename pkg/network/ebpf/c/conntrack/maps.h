#ifndef __CONNTRACK_MAPS_H
#define __CONNTRACK_MAPS_H

#include "bpf_helpers.h"
#include "map-defs.h"
#include "bpf_telemetry.h"
#include "compiler.h"

#include "conn_tuple.h"
#include "conntrack/types.h"

/* This map is used to hold struct nf_conn * from __nf_conntrack_confirm and
 * nf_conntrack_hash_check_insert kprobes to be used in their respective kretprobes
 */
BPF_HASH_MAP(conntrack_args, u64, struct nf_conn *, 1024)

/* This map is used for tracking conntrack entries
 */
BPF_HASH_MAP(conntrack, conntrack_tuple_t, conntrack_tuple_t, 1)

#ifndef COMPILE_PREBUILT
/* Placeholder for the per-NUMA-node conntrack maps, see conntrack/numa.h. With them, `conntrack` is unused.
 */
BPF_ARRAY_MAP(conntrack_numa, __u32, 1)

#include "conntrack/numa.h"

// conntrack_numa_update stores one direction of a translation in a node map, recording errors against conntrack_numa
__maybe_unused static __always_inline void conntrack_numa_update(void *node_map, conntrack_tuple_t *key, conntrack_tuple_t *val) {
    long errno_ret = bpf_map_update_elem(node_map, key, val, BPF_ANY);
    if (errno_ret < 0) {
        __record_map_telemetry(conntrack_numa, errno_ret);
    }
}

// conntrack_numa_store_pair stores both directions of a translation in a node map, each value stamped with the insert
// time. The keys keep _pad 0.
__maybe_unused static __always_inline void conntrack_numa_store_pair(void *node_map, conntrack_tuple_t *orig, conntrack_tuple_t *reply) {
    __u32 stamp = conntrack_numa_stamp();
    conntrack_tuple_t val = *reply;
    val._pad = stamp;
    conntrack_numa_update(node_map, orig, &val);
    val = *orig;
    val._pad = stamp;
    conntrack_numa_update(node_map, reply, &val);
}
#endif

// conntrack_store_translation stores both directions of a NAT'd connection: in the map of the node the program runs
// on with per-NUMA-node maps, else in `conntrack`.
// Prebuilt objects leave the per-node maps out, so they keep running on kernels without map-in-map or
// bpf_get_numa_node_id.
static __always_inline void conntrack_store_translation(conntrack_tuple_t *orig, conntrack_tuple_t *reply) {
#ifndef COMPILE_PREBUILT
    __u32 n = conntrack_numa_nodes();
    // see conntrack/numa.h for why this tests for 0 before anything else
    if (n != 0) {
        void *node_map = conntrack_numa_local_map();
        if (node_map) {
            conntrack_numa_store_pair(node_map, orig, reply);
        }
        return;
    }
#endif
    bpf_map_update_with_telemetry(conntrack, orig, reply, BPF_ANY);
    bpf_map_update_with_telemetry(conntrack, reply, orig, BPF_ANY);
}

#ifndef COMPILE_PREBUILT
// conntrack_store_dumped_translation stores a translation from the startup dump of the conntrack table. The dump runs
// on system-probe's CPU, so with per-NUMA-node maps the translations are spread at random over the slots that have a
// map, instead of filling system-probe's node's map; both directions still go to the same map.
__maybe_unused static __always_inline void conntrack_store_dumped_translation(conntrack_tuple_t *orig, conntrack_tuple_t *reply) {
    __u32 n = conntrack_numa_nodes();
    // see conntrack/numa.h: test for 0 first, and keep the compiler from folding it into the tests below
    if (n == 0) {
        bpf_map_update_with_telemetry(conntrack, orig, reply, BPF_ANY);
        bpf_map_update_with_telemetry(conntrack, reply, orig, BPF_ANY);
        return;
    }
    barrier_var(n);
    __u32 populated = conntrack_numa_populated();
    if (populated > 1 && populated <= CONNTRACK_NUMA_MAX_NODES) {
        __u32 slot = conntrack_numa_populated_slot(bpf_get_prandom_u32() % populated);
        void *node_map = bpf_map_lookup_elem(&conntrack_numa, &slot);
        if (node_map) {
            conntrack_numa_store_pair(node_map, orig, reply);
            return;
        }
    }
    conntrack_store_translation(orig, reply);
}
#endif

#endif
