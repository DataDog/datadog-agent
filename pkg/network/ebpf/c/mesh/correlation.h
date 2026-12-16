#ifndef __MESH_CORRELATION_H
#define __MESH_CORRELATION_H

#include "bpf_bypass.h"
#include "bpf_core_read.h"
#include "bpf_helpers.h"
#include "bpf_tracing.h"
#include "sock.h"

#include "maps.h"
#include "types.h"

// CO-RE compatibility flavor structs for struct iov_iter across Linux 5.8 - 7.0+:
//  - Linux 6.4+:   u8 iter_type (ITER_UBUF=0, ITER_IOVEC=1), void *ubuf, const struct iovec *__iov
//  - Linux 6.0-6.3: u8 iter_type (ITER_IOVEC=0, ITER_UBUF=5), void *ubuf, const struct iovec *iov
//  - Linux 5.14-5.19: u8 iter_type (ITER_IOVEC=0), const struct iovec *iov
//  - Linux 5.8-5.13: unsigned int type (ITER_IOVEC=4), const struct iovec *iov
struct iov_iter___v58 {
    unsigned int type;
    size_t iov_offset;
    size_t count;
    const struct iovec *iov;
    unsigned long nr_segs;
} __attribute__((preserve_access_index));

struct iov_iter___v514 {
    u8 iter_type;
    size_t iov_offset;
    size_t count;
    const struct iovec *iov;
    unsigned long nr_segs;
} __attribute__((preserve_access_index));

// Extract up to two (user_ptr, len) spans from msg->msg_iter across Linux 5.8+.
static __always_inline int mesh_extract_iov_spans(
    struct msghdr *msg,
    __u64 *buf0, __u64 *len0,
    __u64 *buf1, __u64 *len1
) {
    *buf0 = 0;
    *len0 = 0;
    *buf1 = 0;
    *len1 = 0;

    if (!msg) {
        return 0;
    }

    // Kernel 6.4+: struct iov_iter has __iov and ubuf + iter_type
    if (bpf_core_field_exists(msg->msg_iter.__iov)) {
        __u8 itype = BPF_CORE_READ(msg, msg_iter.iter_type);
        __u64 iov_off = BPF_CORE_READ(msg, msg_iter.iov_offset);

        if (bpf_core_enum_value_exists(enum iter_type, ITER_UBUF) &&
            itype == bpf_core_enum_value(enum iter_type, ITER_UBUF)) {
            void *ubuf = BPF_CORE_READ(msg, msg_iter.ubuf);
            __u64 cnt = BPF_CORE_READ(msg, msg_iter.count);
            if (!ubuf || cnt == 0) {
                return 0;
            }
            *buf0 = (__u64)ubuf + iov_off;
            *len0 = cnt;
            return 1;
        }
        if (bpf_core_enum_value_exists(enum iter_type, ITER_IOVEC) &&
            itype == bpf_core_enum_value(enum iter_type, ITER_IOVEC)) {
            const struct iovec *iov = BPF_CORE_READ(msg, msg_iter.__iov);
            __u64 nr_segs = BPF_CORE_READ(msg, msg_iter.nr_segs);
            if (!iov || nr_segs == 0) {
                return 0;
            }
            struct iovec v0 = {};
            if (bpf_probe_read_kernel(&v0, sizeof(v0), iov) != 0) {
                return 0;
            }
            if (v0.iov_len > iov_off) {
                *buf0 = (__u64)v0.iov_base + iov_off;
                *len0 = v0.iov_len - iov_off;
            }
            if (nr_segs > 1) {
                struct iovec v1 = {};
                if (bpf_probe_read_kernel(&v1, sizeof(v1), iov + 1) == 0) {
                    *buf1 = (__u64)v1.iov_base;
                    *len1 = v1.iov_len;
                }
            }
            return (*buf0 != 0 && *len0 > 0);
        }
        return 0;
    }

    // Kernel 5.14 - 6.3: struct iov_iter has iter_type and iov (and ubuf on 6.0+)
    struct iov_iter___v514 *it514 = (struct iov_iter___v514 *)&msg->msg_iter;
    if (bpf_core_field_exists(it514->iter_type) && bpf_core_field_exists(it514->iov)) {
        __u8 itype = BPF_CORE_READ(it514, iter_type);
        __u64 iov_off = BPF_CORE_READ(it514, iov_offset);

        if (bpf_core_enum_value_exists(enum iter_type, ITER_UBUF) &&
            bpf_core_field_exists(msg->msg_iter.ubuf) &&
            itype == bpf_core_enum_value(enum iter_type, ITER_UBUF)) {
            void *ubuf = BPF_CORE_READ(msg, msg_iter.ubuf);
            __u64 cnt = BPF_CORE_READ(it514, count);
            if (!ubuf || cnt == 0) {
                return 0;
            }
            *buf0 = (__u64)ubuf + iov_off;
            *len0 = cnt;
            return 1;
        }
        if (bpf_core_enum_value_exists(enum iter_type, ITER_IOVEC) &&
            itype == bpf_core_enum_value(enum iter_type, ITER_IOVEC)) {
            const struct iovec *iov = BPF_CORE_READ(it514, iov);
            __u64 nr_segs = BPF_CORE_READ(it514, nr_segs);
            if (!iov || nr_segs == 0) {
                return 0;
            }
            struct iovec v0 = {};
            if (bpf_probe_read_kernel(&v0, sizeof(v0), iov) != 0) {
                return 0;
            }
            if (v0.iov_len > iov_off) {
                *buf0 = (__u64)v0.iov_base + iov_off;
                *len0 = v0.iov_len - iov_off;
            }
            if (nr_segs > 1) {
                struct iovec v1 = {};
                if (bpf_probe_read_kernel(&v1, sizeof(v1), iov + 1) == 0) {
                    *buf1 = (__u64)v1.iov_base;
                    *len1 = v1.iov_len;
                }
            }
            return (*buf0 != 0 && *len0 > 0);
        }
        return 0;
    }

    // Kernel 5.8 - 5.13: struct iov_iter has unsigned int type (ITER_IOVEC bitmask = 4) and iov
    struct iov_iter___v58 *it58 = (struct iov_iter___v58 *)&msg->msg_iter;
    if (bpf_core_field_exists(it58->type) && bpf_core_field_exists(it58->iov)) {
        unsigned int itype = BPF_CORE_READ(it58, type);
        // Strip direction bit (READ=0, WRITE=1) -> ITER_IOVEC == 4 on 5.8-5.13
        if ((itype & ~1u) != 4u) {
            return 0;
        }
        __u64 iov_off = BPF_CORE_READ(it58, iov_offset);
        const struct iovec *iov = BPF_CORE_READ(it58, iov);
        __u64 nr_segs = BPF_CORE_READ(it58, nr_segs);
        if (!iov || nr_segs == 0) {
            return 0;
        }
        struct iovec v0 = {};
        if (bpf_probe_read_kernel(&v0, sizeof(v0), iov) != 0) {
            return 0;
        }
        if (v0.iov_len > iov_off) {
            *buf0 = (__u64)v0.iov_base + iov_off;
            *len0 = v0.iov_len - iov_off;
        }
        if (nr_segs > 1) {
            struct iovec v1 = {};
            if (bpf_probe_read_kernel(&v1, sizeof(v1), iov + 1) == 0) {
                *buf1 = (__u64)v1.iov_base;
                *len1 = v1.iov_len;
            }
        }
        return (*buf0 != 0 && *len0 > 0);
    }

    return 0;
}

// Verifier-safe 16-byte fingerprint reader from (buf0, len0) + (buf1, len1).
static __always_inline int mesh_read_fp_from_spans(
    __u64 buf0, __u64 len0,
    __u64 buf1, __u64 len1,
    mesh_fp_key_t *fp
) {
    if (len0 >= 16) {
        return bpf_probe_read_user(fp->bytes, 16, (void *)buf0) == 0;
    }
    if (len0 == 5 && buf1 != 0 && len1 >= 11) {
        if (bpf_probe_read_user(fp->bytes, 5, (void *)buf0) != 0) {
            return 0;
        }
        if (bpf_probe_read_user(fp->bytes + 5, 11, (void *)buf1) != 0) {
            return 0;
        }
        return 1;
    }
    return 0;
}

static __always_inline void mesh_bind_envoy_sock(struct sock *sk, __u64 pid_tgid, __u32 tgid) {
    mesh_envoy_call_t *call = bpf_map_lookup_elem(&mesh_envoy_calls, &pid_tgid);
    if (!call) {
        return;
    }

    // Re-read the socket once per SSL_* call: an SSL* address can be reused by a new
    // connection before SSL_free is seen, and the sock in hand is the live one. This also
    // means a stale stash (missed uretprobe) can rebind an already bound SSL*.
    if (call->bound_sk == (__u64)sk) {
        return;
    }
    mesh_handle_key_t hk = { .handle_ptr = call->ssl_ptr, .tgid = tgid };
    conn_tuple_t tuple = {};
    if (!read_conn_tuple(&tuple, sk, pid_tgid, CONN_TYPE_TCP)) {
        return;
    }
    mesh_bind_handle(&hk, &tuple, MESH_SLOT_ENVOY, (__u64)sk);
    call->bound_sk = (__u64)sk;
}

static __always_inline bool mesh_is_hbone_port(__u16 sport, __u16 dport) {
    __u64 port = 0;
    LOAD_CONSTANT("hbone_port", port);
    if (port == 0) {
        return true;
    }
    return sport == (__u16)port || dport == (__u16)port;
}

static __always_inline bool mesh_is_envoy_capture_port(__u16 sport) {
    __u64 port = 0;
    LOAD_CONSTANT("envoy_capture_port", port);
    if (port == 0) {
        return false;
    }
    return sport == (__u16)port;
}

static __always_inline void mesh_emit_envoy_plaintext_response(
    struct sock *sk, struct msghdr *msg, size_t size, __u64 pid_tgid, __u32 tgid
) {
    conn_tuple_t tuple = {};
    if (!read_conn_tuple(&tuple, sk, pid_tgid, CONN_TYPE_TCP)) {
        return;
    }
    if (!mesh_is_envoy_capture_port(tuple.sport)) {
        return;
    }

    __u64 b0, l0, b1, l1;
    if (!mesh_extract_iov_spans(msg, &b0, &l0, &b1, &l1)) {
        return;
    }
    __u64 n = l0;
    if (n > size) {
        n = size;
    }
    __u8 flags = MESH_FLAG_TUPLE_BOUND | MESH_FLAG_PLAINTEXT_RESPONSE;
    if (n < size) {
        flags |= MESH_FLAG_TRUNCATED;
    }
    if (n > MESH_PLAINTEXT_RESPONSE_CAP) {
        n = MESH_PLAINTEXT_RESPONSE_CAP;
        flags |= MESH_FLAG_TRUNCATED;
    }
    if (n == 0 || b0 == 0) {
        return;
    }

    mesh_event_hdr_t hdr = {};
    hdr.ts_ns = bpf_ktime_get_ns();
    hdr.tuple = tuple;
    hdr.pid = tgid;
    hdr.tid = (__u32)pid_tgid;
    hdr.len = (__u32)n;
    hdr.event_type = MESH_EVENT_DATA;
    hdr.proxy_type = MESH_PROXY_ENVOY;
    hdr.dir = MESH_DIR_TX;
    hdr.flags = flags;
    mesh_emit_data_event(&hdr, (const void *)b0, (__u32)n);
}

SEC("kprobe/tcp_sendmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__mesh_tcp_sendmsg, struct sock *sk, struct msghdr *msg, size_t size) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    __u32 tgid = GET_USER_MODE_PID(pid_tgid);
    __u8 ptype = mesh_lookup_proxy_type(tgid);
    if (ptype == MESH_PROXY_NONE) {
        return 0;
    }

    if (ptype == MESH_PROXY_ENVOY) {
        // Inside an active SSL_* call: bind SSL* -> conn_tuple_t via synchronous BIO.
        if (bpf_map_lookup_elem(&mesh_envoy_calls, &pid_tgid) != NULL) {
            mesh_bind_envoy_sock(sk, pid_tgid, tgid);
            return 0;
        }
        // Outside SSL_* calls: capture the head of plaintext Leg 1 responses Envoy writes
        // back on its sidecar capture listener, so userspace can retire the Leg 1 request
        // they answer (including local replies that never reach Leg 2).
        mesh_emit_envoy_plaintext_response(sk, msg, size, pid_tgid, tgid);
        return 0;
    }

    if (ptype == MESH_PROXY_ZTUNNEL) {
        if (size < 16) {
            return 0;
        }
        conn_tuple_t tuple = {};
        if (!read_conn_tuple(&tuple, sk, pid_tgid, CONN_TYPE_TCP)) {
            return 0;
        }
        if (!mesh_is_hbone_port(tuple.sport, tuple.dport)) {
            return 0;
        }

        __u64 b0, l0, b1, l1;
        if (!mesh_extract_iov_spans(msg, &b0, &l0, &b1, &l1)) {
            return 0;
        }
        mesh_fp_key_t fp = {};
        if (!mesh_read_fp_from_spans(b0, l0, b1, l1, &fp)) {
            return 0;
        }
        if (fp.bytes[0] != 0x17 || fp.bytes[1] != 0x03 || fp.bytes[2] != 0x03) {
            return 0;
        }

        mesh_handle_key_t *hk = bpf_map_lookup_elem(&mesh_tx_fp_to_handle, &fp);
        if (!hk) {
            return 0;
        }

        mesh_handle_key_t key = *hk;
        bpf_map_delete_elem(&mesh_tx_fp_to_handle, &fp);
        if (!mesh_bind_handle(&key, &tuple, MESH_DIR_TX, (__u64)sk)) {
            return 0;
        }
        mesh_bump_stat(MESH_STAT_TX_FP_MATCHED);

        // Emit BIND control event so userspace correlates TX call #1 (buffered before bind).
        mesh_event_hdr_t hdr = {};
        hdr.ts_ns = bpf_ktime_get_ns();
        hdr.tuple = tuple;
        hdr.handle_ptr = key.handle_ptr;
        hdr.pid = key.tgid;
        hdr.tid = (__u32)pid_tgid;
        hdr.event_type = MESH_EVENT_BIND;
        hdr.proxy_type = MESH_PROXY_ZTUNNEL;
        hdr.dir = MESH_DIR_TX;
        hdr.flags = MESH_FLAG_TUPLE_BOUND;
        mesh_emit_hdr_event(&hdr);
        mesh_bump_stat(MESH_STAT_BIND_EVENTS_EMITTED);
    }

    return 0;
}

SEC("kprobe/tcp_recvmsg")
int BPF_BYPASSABLE_KPROBE(kprobe__mesh_tcp_recvmsg, struct sock *sk, struct msghdr *msg) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    __u32 tgid = GET_USER_MODE_PID(pid_tgid);
    __u8 ptype = mesh_lookup_proxy_type(tgid);
    if (ptype == MESH_PROXY_NONE) {
        return 0;
    }

    if (ptype == MESH_PROXY_ENVOY) {
        // Inside an active SSL_* call: bind SSL* -> conn_tuple_t via synchronous BIO.
        if (bpf_map_lookup_elem(&mesh_envoy_calls, &pid_tgid) != NULL) {
            mesh_bind_envoy_sock(sk, pid_tgid, tgid);
            return 0;
        }
        // Outside SSL_* calls: capture plaintext Leg 1 inbound requests arriving on
        // Envoy's sidecar capture listener (default 127.0.0.1:15001) so userspace can
        // correlate client container podIP:ephemeralPort -> upstream mTLS Leg 2.
        conn_tuple_t tuple = {};
        if (!read_conn_tuple(&tuple, sk, pid_tgid, CONN_TYPE_TCP)) {
            return 0;
        }
        if (!mesh_is_envoy_capture_port(tuple.sport)) {
            return 0;
        }
        mesh_tcp_recv_call_t rc = {};
        rc.tuple = tuple;
        rc.proxy_type = MESH_PROXY_ENVOY;
        if (mesh_extract_iov_spans(msg, &rc.buf0, &rc.len0, &rc.buf1, &rc.len1)) {
            rc.valid = 1;
            bpf_map_update_elem(&mesh_tcp_recv_calls, &pid_tgid, &rc, BPF_ANY);
        }
        return 0;
    }

    if (ptype == MESH_PROXY_ZTUNNEL) {
        conn_tuple_t tuple = {};
        if (!read_conn_tuple(&tuple, sk, pid_tgid, CONN_TYPE_TCP)) {
            return 0;
        }
        if (!mesh_is_hbone_port(tuple.sport, tuple.dport)) {
            return 0;
        }

        mesh_tcp_recv_call_t rc = {};
        rc.tuple = tuple;
        rc.sk = (__u64)sk;
        rc.proxy_type = MESH_PROXY_ZTUNNEL;
        if (mesh_extract_iov_spans(msg, &rc.buf0, &rc.len0, &rc.buf1, &rc.len1)) {
            rc.valid = 1;
            bpf_map_update_elem(&mesh_tcp_recv_calls, &pid_tgid, &rc, BPF_ANY);
        }
    }

    return 0;
}

SEC("kretprobe/tcp_recvmsg")
int BPF_BYPASSABLE_KRETPROBE(kretprobe__mesh_tcp_recvmsg, int ret) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    mesh_tcp_recv_call_t *rc = bpf_map_lookup_elem(&mesh_tcp_recv_calls, &pid_tgid);
    if (!rc) {
        return 0;
    }

    mesh_tcp_recv_call_t local = *rc;
    bpf_map_delete_elem(&mesh_tcp_recv_calls, &pid_tgid);

    if (ret <= 0 || !local.valid) {
        return 0;
    }

    if (local.proxy_type == MESH_PROXY_ENVOY) {
        __u32 copy_len = (__u32)ret;
        __u8 flags = MESH_FLAG_TUPLE_BOUND | MESH_FLAG_PLAINTEXT;
        if (local.len0 > 0 && (__u64)copy_len > local.len0) {
            copy_len = (__u32)local.len0;
        }
        if (copy_len > MESH_PLAINTEXT_CAP) {
            copy_len = MESH_PLAINTEXT_CAP;
            flags |= MESH_FLAG_TRUNCATED;
        }
        if (copy_len == 0 || local.buf0 == 0) {
            return 0;
        }

        mesh_event_hdr_t hdr = {};
        hdr.ts_ns = bpf_ktime_get_ns();
        hdr.tuple = local.tuple;
        hdr.pid = GET_USER_MODE_PID(pid_tgid);
        hdr.tid = (__u32)pid_tgid;
        hdr.len = copy_len;
        hdr.event_type = MESH_EVENT_DATA;
        hdr.proxy_type = MESH_PROXY_ENVOY;
        hdr.dir = MESH_DIR_RX;
        hdr.flags = flags;
        mesh_emit_data_event(&hdr, (const void *)local.buf0, copy_len);
        return 0;
    }

    if (ret < 16) {
        return 0;
    }

    mesh_fp_key_t fp = {};
    if (!mesh_read_fp_from_spans(local.buf0, local.len0, local.buf1, local.len1, &fp)) {
        return 0;
    }
    if (fp.bytes[0] != 0x17 || fp.bytes[1] != 0x03 || fp.bytes[2] != 0x03) {
        return 0;
    }

    mesh_rx_fp_val_t fv = { .tuple = local.tuple, .sk = local.sk };
    bpf_map_update_elem(&mesh_rx_fp_to_tuple, &fp, &fv, BPF_ANY);
    return 0;
}

// Drops the binding recorded for (socket, slot) if the handle still points at this socket.
// Returns false when nothing is indexed for (socket, slot).
static __always_inline bool mesh_unbind_sock_slot(mesh_sock_handle_key_t *sk_key, __u8 slot, __u64 sk, __u64 pid_tgid, __u8 ptype) {
    sk_key->slot = slot;
    mesh_sock_handle_t *val = bpf_map_lookup_elem(&mesh_sock_handles, sk_key);
    if (!val) {
        return false;
    }
    if (val->sk != sk) {
        return true; // Indexed by a newer socket with the same tuple.
    }
    mesh_handle_key_t hk = val->hk;
    bpf_map_delete_elem(&mesh_sock_handles, sk_key);

    conn_tuple_t *cur = bpf_map_lookup_elem(&mesh_handle_tuples, &hk);
    if (!cur || !mesh_tuple_same_conn(cur, &sk_key->tuple)) {
        return true; // Already closed or rebound to another socket.
    }

    // Stamped before the unbind: userspace drops pending seals older than this close.
    mesh_event_hdr_t hdr = {};
    hdr.ts_ns = bpf_ktime_get_ns();
    hdr.tuple = *cur;
    hdr.handle_ptr = hk.handle_ptr;
    hdr.pid = hk.tgid;
    hdr.tid = (__u32)pid_tgid;
    hdr.event_type = MESH_EVENT_CLOSE;
    hdr.proxy_type = ptype;
    hdr.dir = slot;
    hdr.flags = MESH_FLAG_TUPLE_BOUND | MESH_FLAG_SOCK_CLOSE;

    // Delete before emitting: a seal racing this close is then emitted unbound and
    // buffered for its own BIND (userspace keeps pending data on a socket close).
    bpf_map_delete_elem(&mesh_handle_tuples, &hk);
    mesh_emit_hdr_event(&hdr);
    mesh_bump_stat(MESH_STAT_SOCK_CLOSE_UNBIND);
    mesh_bump_stat(MESH_STAT_CLOSE_EVENTS);
    return true;
}

// Covers closes without close_notify / SSL_free (RST, idle drop, peer gone, proxy exit).
SEC("kprobe/tcp_close")
int BPF_BYPASSABLE_KPROBE(kprobe__mesh_tcp_close, struct sock *sk) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    __u32 tgid = GET_USER_MODE_PID(pid_tgid);
    __u8 ptype = mesh_lookup_proxy_type(tgid);
    if (ptype == MESH_PROXY_NONE) {
        return 0;
    }

    mesh_sock_handle_key_t sk_key = {};
    if (!read_conn_tuple(&sk_key.tuple, sk, pid_tgid, CONN_TYPE_TCP)) {
        return 0;
    }
    sk_key.tuple.pid = 0;

    if (ptype == MESH_PROXY_ENVOY) {
        mesh_unbind_sock_slot(&sk_key, MESH_SLOT_ENVOY, (__u64)sk, pid_tgid, ptype);
        return 0;
    }
    if (!mesh_is_hbone_port(sk_key.tuple.sport, sk_key.tuple.dport)) {
        return 0;
    }
    // An HBONE socket with no TX index never sealed a record or lost its entry to LRU
    // eviction; the latter leaves the TX handle bound to this tuple.
    if (!mesh_unbind_sock_slot(&sk_key, MESH_DIR_TX, (__u64)sk, pid_tgid, ptype)) {
        mesh_bump_stat(MESH_STAT_SOCK_CLOSE_UNINDEXED);
    }
    mesh_unbind_sock_slot(&sk_key, MESH_DIR_RX, (__u64)sk, pid_tgid, ptype);
    return 0;
}

SEC("raw_tracepoint/sched_process_exit")
int raw_tracepoint__mesh_sched_process_exit(void *ctx) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    bpf_map_delete_elem(&mesh_envoy_calls, &pid_tgid);
    bpf_map_delete_elem(&mesh_aead_open_calls, &pid_tgid);
    bpf_map_delete_elem(&mesh_aead_seal_calls, &pid_tgid);
    bpf_map_delete_elem(&mesh_tcp_recv_calls, &pid_tgid);
    return 0;
}

#endif // __MESH_CORRELATION_H
