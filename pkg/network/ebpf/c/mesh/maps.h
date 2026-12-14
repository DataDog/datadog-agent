#ifndef __MESH_MAPS_H
#define __MESH_MAPS_H

#include "map-defs.h"
#include "types.h"

// Ring buffer size is configured by userspace (perf.UseRingBuffers).
BPF_RINGBUF_MAP(mesh_events, 1)

// Target proxy TGIDs populated by userspace on uprobe attach/detach: tgid -> mesh_proxy_type_t.
BPF_HASH_MAP(mesh_target_pids, __u32, __u8, 4096)

// Telemetry counters indexed by mesh_stat_idx_t.
BPF_ARRAY_MAP(mesh_stats, __u64, MESH_STAT_MAX)

// Active handle -> CNM-normalized conn_tuple_t correlation cache.
BPF_LRU_MAP(mesh_handle_tuples, mesh_handle_key_t, conn_tuple_t, 65536)

// Socket -> handle reverse index, used to drop bindings when the socket closes.
// Sized like mesh_handle_tuples; about 9 MiB of locked memory (~128 B per element plus
// buckets). Common LRU on purpose: BPF_F_NO_COMMON_LRU splits capacity per CPU and
// evicts sooner. An evicted entry leaves its handle bound after close (see
// MESH_STAT_SOCK_CLOSE_UNINDEXED).
BPF_LRU_MAP(mesh_sock_handles, mesh_sock_handle_key_t, mesh_sock_handle_t, 65536)

// Per-TID in-flight call stashes (cleaned up on return or sched_process_exit).
BPF_HASH_MAP(mesh_envoy_calls, __u64, mesh_envoy_call_t, 16384)
BPF_HASH_MAP(mesh_aead_open_calls, __u64, mesh_aead_open_call_t, 16384)
BPF_HASH_MAP(mesh_aead_seal_calls, __u64, mesh_aead_seal_call_t, 16384)
BPF_HASH_MAP(mesh_tcp_recv_calls, __u64, mesh_tcp_recv_call_t, 16384)

// Short-lived ztunnel TLS 1.3 ciphertext fingerprint -> ctx/tuple correlation maps.
BPF_LRU_MAP(mesh_tx_fp_to_handle, mesh_fp_key_t, mesh_handle_key_t, 16384)
BPF_LRU_MAP(mesh_rx_fp_to_tuple, mesh_fp_key_t, mesh_rx_fp_val_t, 16384)

static __always_inline void mesh_bump_stat(__u32 idx) {
    __u64 *val = bpf_map_lookup_elem(&mesh_stats, &idx);
    if (val) {
        __sync_fetch_and_add(val, 1);
    }
}

// Same socket, ignoring the pid of the task that read the tuple.
static __always_inline bool mesh_tuple_same_conn(const conn_tuple_t *a, const conn_tuple_t *b) {
    return a->saddr_h == b->saddr_h && a->saddr_l == b->saddr_l &&
           a->daddr_h == b->daddr_h && a->daddr_l == b->daddr_l &&
           a->sport == b->sport && a->dport == b->dport &&
           a->netns == b->netns && a->metadata == b->metadata;
}

// Binds a handle to the live connection's tuple. Replaces a binding that points at a
// different socket (handle address reused after a close we did not observe), and
// records (tuple, slot) -> (handle, sk) so tcp_close can drop it.
// Returns true when the tuple binding was created or changed.
static __always_inline bool mesh_bind_handle(const mesh_handle_key_t *hk, const conn_tuple_t *tuple, __u8 slot, __u64 sk) {
    bool changed = true;
    conn_tuple_t *cur = bpf_map_lookup_elem(&mesh_handle_tuples, hk);
    if (cur) {
        if (mesh_tuple_same_conn(cur, tuple)) {
            changed = false;
        } else {
            mesh_bump_stat(MESH_STAT_HANDLE_REBIND);
        }
    }
    if (changed) {
        bpf_map_update_elem(&mesh_handle_tuples, hk, tuple, BPF_ANY);
    }

    mesh_sock_handle_key_t sk_key = {};
    sk_key.tuple = *tuple;
    sk_key.tuple.pid = 0;
    sk_key.slot = slot;

    mesh_sock_handle_t *prev = bpf_map_lookup_elem(&mesh_sock_handles, &sk_key);
    if (prev) {
        if (prev->hk.handle_ptr == hk->handle_ptr && prev->hk.tgid == hk->tgid) {
            if (prev->sk == sk) {
                return changed;
            }
            // Same handle on a newer socket with the same tuple: refresh sk below.
        } else {
            // One live handle per socket and slot: a new one (e.g. after a TLS 1.3
            // KeyUpdate) supersedes the old, which would otherwise keep this tuple.
            mesh_handle_key_t old = prev->hk;
            conn_tuple_t *old_tuple = bpf_map_lookup_elem(&mesh_handle_tuples, &old);
            if (old_tuple && mesh_tuple_same_conn(old_tuple, tuple)) {
                bpf_map_delete_elem(&mesh_handle_tuples, &old);
            }
        }
    }
    mesh_sock_handle_t val = { .hk = *hk, .sk = sk };
    bpf_map_update_elem(&mesh_sock_handles, &sk_key, &val, BPF_ANY);
    return changed;
}

static __always_inline __u8 mesh_lookup_proxy_type(__u32 tgid) {
    __u8 *pt = bpf_map_lookup_elem(&mesh_target_pids, &tgid);
    if (!pt) {
        return MESH_PROXY_NONE;
    }
    return *pt;
}

static __always_inline void mesh_copy_ad(__u8 dst[5], const __u8 src[5]) {
    dst[0] = src[0];
    dst[1] = src[1];
    dst[2] = src[2];
    dst[3] = src[3];
    dst[4] = src[4];
}

static __always_inline void mesh_emit_hdr_event(const mesh_event_hdr_t *hdr) {
    mesh_event_hdr_t *e = bpf_ringbuf_reserve(&mesh_events, sizeof(mesh_event_hdr_t), 0);
    if (!e) {
        mesh_bump_stat(MESH_STAT_EVENTS_DROPPED);
        return;
    }
    *e = *hdr;
    bpf_ringbuf_submit(e, 0);
}

// Size-bucketed ringbuf emitter: reserves only the smallest verifier-constant bucket
// that fits copy_len (256 / 1024 / 4096 / 16384) to minimize ringbuf bandwidth and Go GC churn.
#define MESH_EMIT_BUCKET(BUCKET_SZ)                                                                \
    do {                                                                                           \
        __u8 *buf = bpf_ringbuf_reserve(&mesh_events, sizeof(mesh_event_hdr_t) + (BUCKET_SZ), 0); \
        if (!buf) {                                                                                \
            mesh_bump_stat(MESH_STAT_EVENTS_DROPPED);                                              \
            return;                                                                                \
        }                                                                                          \
        *(mesh_event_hdr_t *)buf = *hdr;                                                           \
        __u32 __n = copy_len;                                                                      \
        if (__n >= (BUCKET_SZ)) {                                                                  \
            bpf_probe_read_user(buf + sizeof(mesh_event_hdr_t), (BUCKET_SZ), src_ptr);             \
        } else if (__n > 0) {                                                                      \
            asm volatile("" : "+r"(__n));                                                          \
            __n &= ((BUCKET_SZ) - 1);                                                              \
            if (__n > 0) {                                                                         \
                bpf_probe_read_user(buf + sizeof(mesh_event_hdr_t), __n, src_ptr);                 \
            }                                                                                      \
        }                                                                                          \
        asm volatile("" : "+r"(buf) : "i"(BUCKET_SZ) : "memory");                                  \
        bpf_ringbuf_submit(buf, 0);                                                                \
        mesh_bump_stat(MESH_STAT_EVENTS_EMITTED);                                                  \
        return;                                                                                    \
    } while (0)

static __always_inline void mesh_emit_data_event(
    const mesh_event_hdr_t *hdr,
    const void *src_ptr,
    __u32 copy_len
) {
    if (copy_len <= MESH_BUCKET_SMALL) {
        MESH_EMIT_BUCKET(MESH_BUCKET_SMALL);
    } else if (copy_len <= MESH_BUCKET_MEDIUM) {
        MESH_EMIT_BUCKET(MESH_BUCKET_MEDIUM);
    } else if (copy_len <= MESH_BUCKET_LARGE) {
        MESH_EMIT_BUCKET(MESH_BUCKET_LARGE);
    } else {
        if (copy_len > MESH_BUCKET_MAX) {
            copy_len = MESH_BUCKET_MAX;
        }
        MESH_EMIT_BUCKET(MESH_BUCKET_MAX);
    }
}

#undef MESH_EMIT_BUCKET

#endif // __MESH_MAPS_H
