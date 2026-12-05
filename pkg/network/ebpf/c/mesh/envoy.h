#ifndef __MESH_ENVOY_H
#define __MESH_ENVOY_H

#include "bpf_bypass.h"
#include "bpf_helpers.h"
#include "bpf_tracing.h"

#include "maps.h"
#include "types.h"

static __always_inline void mesh_envoy_enter(void *ssl, void *buf, __u32 func) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    __u32 tgid = GET_USER_MODE_PID(pid_tgid);
    if (mesh_lookup_proxy_type(tgid) != MESH_PROXY_ENVOY) {
        return;
    }
    mesh_envoy_call_t call = {
        .ssl_ptr = (__u64)ssl,
        .buf_ptr = (__u64)buf,
        .func = func,
    };
    bpf_map_update_elem(&mesh_envoy_calls, &pid_tgid, &call, BPF_ANY);
}

static __always_inline void mesh_envoy_exit(int rc, __u8 dir) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    mesh_envoy_call_t *call = bpf_map_lookup_elem(&mesh_envoy_calls, &pid_tgid);
    if (!call) {
        return;
    }

    mesh_envoy_call_t local = *call;
    bpf_map_delete_elem(&mesh_envoy_calls, &pid_tgid);

    if (local.func == MESH_ENVOY_FUNC_HANDSHAKE || rc <= 0 || local.buf_ptr == 0) {
        return;
    }

    __u32 tgid = GET_USER_MODE_PID(pid_tgid);
    mesh_bump_stat(dir == MESH_DIR_RX ? MESH_STAT_ENVOY_READ : MESH_STAT_ENVOY_WRITE);

    __u32 copy_len = (__u32)rc;
    __u8 flags = 0;
    if (copy_len > MESH_MAX_PAYLOAD) {
        copy_len = MESH_MAX_PAYLOAD;
        flags |= MESH_FLAG_TRUNCATED;
        mesh_bump_stat(MESH_STAT_TRUNCATED);
    }

    mesh_event_hdr_t hdr = {};
    hdr.ts_ns = bpf_ktime_get_ns();
    hdr.handle_ptr = local.ssl_ptr;
    hdr.pid = tgid;
    hdr.tid = (__u32)pid_tgid;
    hdr.len = copy_len;
    hdr.event_type = MESH_EVENT_DATA;
    hdr.proxy_type = MESH_PROXY_ENVOY;
    hdr.dir = dir;

    mesh_handle_key_t hk = { .handle_ptr = local.ssl_ptr, .tgid = tgid };
    conn_tuple_t *tp = bpf_map_lookup_elem(&mesh_handle_tuples, &hk);
    if (tp) {
        hdr.tuple = *tp;
        flags |= MESH_FLAG_TUPLE_BOUND;
        mesh_bump_stat(MESH_STAT_ENVOY_BOUND);
    } else {
        mesh_bump_stat(MESH_STAT_ENVOY_UNBOUND);
    }
    hdr.flags = flags;

    mesh_emit_data_event(&hdr, (const void *)local.buf_ptr, copy_len);
}

static __always_inline void mesh_envoy_close(void *ssl) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    __u32 tgid = GET_USER_MODE_PID(pid_tgid);
    if (mesh_lookup_proxy_type(tgid) != MESH_PROXY_ENVOY) {
        return;
    }

    mesh_handle_key_t hk = { .handle_ptr = (__u64)ssl, .tgid = tgid };
    conn_tuple_t *tp = bpf_map_lookup_elem(&mesh_handle_tuples, &hk);
    if (!tp) {
        return;
    }

    mesh_event_hdr_t hdr = {};
    hdr.ts_ns = bpf_ktime_get_ns();
    hdr.tuple = *tp;
    hdr.handle_ptr = (__u64)ssl;
    hdr.pid = tgid;
    hdr.tid = (__u32)pid_tgid;
    hdr.event_type = MESH_EVENT_CLOSE;
    hdr.proxy_type = MESH_PROXY_ENVOY;
    hdr.flags = MESH_FLAG_TUPLE_BOUND;

    bpf_map_delete_elem(&mesh_handle_tuples, &hk);
    mesh_emit_hdr_event(&hdr);
    mesh_bump_stat(MESH_STAT_CLOSE_EVENTS);
}

SEC("uprobe/SSL_do_handshake")
int BPF_BYPASSABLE_UPROBE(uprobe__mesh_ssl_do_handshake, void *ssl) {
    mesh_envoy_enter(ssl, NULL, MESH_ENVOY_FUNC_HANDSHAKE);
    return 0;
}

SEC("uretprobe/SSL_do_handshake")
int BPF_BYPASSABLE_URETPROBE(uretprobe__mesh_ssl_do_handshake, int rc) {
    mesh_envoy_exit(rc, MESH_DIR_RX);
    return 0;
}

SEC("uprobe/SSL_read")
int BPF_BYPASSABLE_UPROBE(uprobe__mesh_ssl_read, void *ssl, void *buf) {
    mesh_envoy_enter(ssl, buf, MESH_ENVOY_FUNC_READ);
    return 0;
}

SEC("uretprobe/SSL_read")
int BPF_BYPASSABLE_URETPROBE(uretprobe__mesh_ssl_read, int rc) {
    mesh_envoy_exit(rc, MESH_DIR_RX);
    return 0;
}

SEC("uprobe/SSL_write")
int BPF_BYPASSABLE_UPROBE(uprobe__mesh_ssl_write, void *ssl, void *buf) {
    mesh_envoy_enter(ssl, buf, MESH_ENVOY_FUNC_WRITE);
    return 0;
}

SEC("uretprobe/SSL_write")
int BPF_BYPASSABLE_URETPROBE(uretprobe__mesh_ssl_write, int rc) {
    mesh_envoy_exit(rc, MESH_DIR_TX);
    return 0;
}

SEC("uprobe/SSL_shutdown")
int BPF_BYPASSABLE_UPROBE(uprobe__mesh_ssl_shutdown, void *ssl) {
    mesh_envoy_close(ssl);
    return 0;
}

SEC("uprobe/SSL_free")
int BPF_BYPASSABLE_UPROBE(uprobe__mesh_ssl_free, void *ssl) {
    mesh_envoy_close(ssl);
    return 0;
}

#endif // __MESH_ENVOY_H
