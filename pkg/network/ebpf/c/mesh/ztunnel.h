#ifndef __MESH_ZTUNNEL_H
#define __MESH_ZTUNNEL_H

#include "bpf_bypass.h"
#include "bpf_helpers.h"
#include "bpf_tracing.h"
#include "bpf_tracing_custom.h"

#include "maps.h"
#include "types.h"

#define TLS13_CONTENT_TYPE_ALERT     0x15
#define TLS13_CONTENT_TYPE_HANDSHAKE 0x16
#define TLS13_CONTENT_TYPE_APPDATA   0x17

static __always_inline void mesh_ztunnel_seal_entry(
    void *aead_ctx,
    void *out_ptr,
    const void *in_ptr,
    __u64 in_len,
    const void *ad_ptr,
    __u64 ad_len
) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    __u32 tgid = GET_USER_MODE_PID(pid_tgid);
    if (mesh_lookup_proxy_type(tgid) != MESH_PROXY_ZTUNNEL) {
        return;
    }

    if (ad_len != 5 || !ad_ptr || !in_ptr || in_len == 0) {
        return;
    }

    __u8 ad[5] = {};
    if (bpf_probe_read_user(ad, sizeof(ad), ad_ptr) != 0) {
        return;
    }
    // TLS 1.3 outer record header for encrypted records is always 0x17 0x03 0x03.
    if (ad[0] != 0x17 || ad[1] != 0x03 || ad[2] != 0x03) {
        return;
    }

    mesh_handle_key_t hk = { .handle_ptr = (__u64)aead_ctx, .tgid = tgid };
    conn_tuple_t *tp = bpf_map_lookup_elem(&mesh_handle_tuples, &hk);

    // If unbound, stash for uretprobe to capture ciphertext fingerprint -> kprobe/tcp_sendmsg.
    if (!tp && out_ptr) {
        mesh_aead_seal_call_t sc = {};
        sc.ctx_ptr = (__u64)aead_ctx;
        sc.out_ptr = (__u64)out_ptr;
        mesh_copy_ad(sc.ad, ad);
        sc.valid_ad = 1;
        bpf_map_update_elem(&mesh_aead_seal_calls, &pid_tgid, &sc, BPF_ANY);
    }

    // Inspect TLS 1.3 inner content type (last byte of plaintext buffer).
    __u8 inner_type = 0;
    if (bpf_probe_read_user(&inner_type, 1, (const __u8 *)in_ptr + (in_len - 1)) != 0) {
        return;
    }

    if (inner_type == TLS13_CONTENT_TYPE_ALERT) {
        if (tp) {
            mesh_event_hdr_t hdr = {};
            hdr.ts_ns = bpf_ktime_get_ns();
            hdr.tuple = *tp;
            hdr.handle_ptr = (__u64)aead_ctx;
            hdr.pid = tgid;
            hdr.tid = (__u32)pid_tgid;
            hdr.event_type = MESH_EVENT_CLOSE;
            hdr.proxy_type = MESH_PROXY_ZTUNNEL;
            hdr.dir = MESH_DIR_TX;
            hdr.flags = MESH_FLAG_TUPLE_BOUND | MESH_FLAG_CLOSE_NOTIFY;
            mesh_copy_ad(hdr.ad, ad);
            bpf_map_delete_elem(&mesh_handle_tuples, &hk);
            mesh_emit_hdr_event(&hdr);
            mesh_bump_stat(MESH_STAT_CLOSE_EVENTS);
        }
        return;
    }

    if (inner_type != TLS13_CONTENT_TYPE_APPDATA) {
        // Post-handshake TLS 1.3 control message (e.g., KeyUpdate / NewSessionTicket).
        return;
    }

    // Strip the 1-byte TLS 1.3 inner content type trailer.
    __u64 payload_len = in_len - 1;
    if (payload_len == 0) {
        return;
    }

    __u8 flags = 0;
    __u32 copy_len = 0;
    if (payload_len > MESH_MAX_PAYLOAD) {
        copy_len = MESH_MAX_PAYLOAD;
        flags |= MESH_FLAG_TRUNCATED;
        mesh_bump_stat(MESH_STAT_TRUNCATED);
    } else {
        copy_len = (__u32)payload_len;
    }

    mesh_event_hdr_t hdr = {};
    hdr.ts_ns = bpf_ktime_get_ns();
    hdr.handle_ptr = (__u64)aead_ctx;
    hdr.pid = tgid;
    hdr.tid = (__u32)pid_tgid;
    hdr.len = copy_len;
    hdr.event_type = MESH_EVENT_DATA;
    hdr.proxy_type = MESH_PROXY_ZTUNNEL;
    hdr.dir = MESH_DIR_TX;
    mesh_copy_ad(hdr.ad, ad);

    if (tp) {
        hdr.tuple = *tp;
        flags |= MESH_FLAG_TUPLE_BOUND;
        mesh_bump_stat(MESH_STAT_ZTUNNEL_BOUND);
    } else {
        mesh_bump_stat(MESH_STAT_ZTUNNEL_UNBOUND);
    }
    hdr.flags = flags;

    mesh_emit_data_event(&hdr, in_ptr, copy_len);
}

static __always_inline void mesh_ztunnel_seal_exit(int rc) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    mesh_aead_seal_call_t *sc = bpf_map_lookup_elem(&mesh_aead_seal_calls, &pid_tgid);
    if (!sc) {
        return;
    }

    mesh_aead_seal_call_t local = *sc;
    bpf_map_delete_elem(&mesh_aead_seal_calls, &pid_tgid);

    if (rc != 1 || !local.valid_ad || !local.out_ptr) {
        return;
    }

    mesh_fp_key_t fp = {};
    mesh_copy_ad(fp.bytes, local.ad);
    if (bpf_probe_read_user(fp.bytes + 5, 11, (const void *)local.out_ptr) != 0) {
        return;
    }

    mesh_handle_key_t hk = {
        .handle_ptr = local.ctx_ptr,
        .tgid = GET_USER_MODE_PID(pid_tgid),
    };
    bpf_map_update_elem(&mesh_tx_fp_to_handle, &fp, &hk, BPF_ANY);
}

// EVP_AEAD_CTX_seal(ctx[1], out[2], out_len[3], max_out_len[4], nonce[5], nonce_len[6],
//                   in[7], in_len[8], ad[9], ad_len[10])
SEC("uprobe/EVP_AEAD_CTX_seal")
int uprobe__mesh_aead_seal(struct pt_regs *ctx) {
    CHECK_BPF_PROGRAM_BYPASSED();
    mesh_bump_stat(MESH_STAT_ZTUNNEL_SEAL);

    int err = 0;
    void *aead_ctx = (void *)PT_REGS_PARM1(ctx);
    void *out_ptr  = (void *)PT_REGS_PARM2(ctx);
    void *in_ptr   = (void *)PT_REGS_USER_PARM7(ctx, err);
    if (err != 0) return 0;
    __u64 in_len   = PT_REGS_USER_PARM8(ctx, err);
    if (err != 0) return 0;
    void *ad_ptr   = (void *)PT_REGS_USER_PARM9(ctx, err);
    if (err != 0) return 0;
    __u64 ad_len   = PT_REGS_USER_PARM10(ctx, err);
    if (err != 0) return 0;

    mesh_ztunnel_seal_entry(aead_ctx, out_ptr, in_ptr, in_len, ad_ptr, ad_len);
    return 0;
}

SEC("uretprobe/EVP_AEAD_CTX_seal")
int BPF_BYPASSABLE_URETPROBE(uretprobe__mesh_aead_seal, int rc) {
    mesh_ztunnel_seal_exit(rc);
    return 0;
}

// EVP_AEAD_CTX_seal_scatter(ctx[1], out[2], out_tag[3], out_tag_len[4], max_out_tag_len[5],
//   nonce[6], nonce_len[7], in[8], in_len[9], extra_in[10], extra_in_len[11], ad[12], ad_len[13])
SEC("uprobe/EVP_AEAD_CTX_seal_scatter")
int uprobe__mesh_aead_seal_scatter(struct pt_regs *ctx) {
    CHECK_BPF_PROGRAM_BYPASSED();
    mesh_bump_stat(MESH_STAT_ZTUNNEL_SCATTER);

    int err = 0;
    void *aead_ctx = (void *)PT_REGS_PARM1(ctx);
    void *out_ptr  = (void *)PT_REGS_PARM2(ctx);
    void *in_ptr   = (void *)PT_REGS_USER_PARM8(ctx, err);
    if (err != 0) return 0;
    __u64 in_len   = PT_REGS_USER_PARM9(ctx, err);
    if (err != 0) return 0;
    void *ad_ptr   = (void *)PT_REGS_USER_PARM12(ctx, err);
    if (err != 0) return 0;
    __u64 ad_len   = PT_REGS_USER_PARM13(ctx, err);
    if (err != 0) return 0;

    mesh_ztunnel_seal_entry(aead_ctx, out_ptr, in_ptr, in_len, ad_ptr, ad_len);
    return 0;
}

SEC("uretprobe/EVP_AEAD_CTX_seal_scatter")
int BPF_BYPASSABLE_URETPROBE(uretprobe__mesh_aead_seal_scatter, int rc) {
    mesh_ztunnel_seal_exit(rc);
    return 0;
}

// EVP_AEAD_CTX_open(ctx[1], out[2], out_len[3], max_out_len[4], nonce[5], nonce_len[6],
//                   in[7], in_len[8], ad[9], ad_len[10])
SEC("uprobe/EVP_AEAD_CTX_open")
int uprobe__mesh_aead_open(struct pt_regs *ctx) {
    CHECK_BPF_PROGRAM_BYPASSED();

    __u64 pid_tgid = bpf_get_current_pid_tgid();
    __u32 tgid = GET_USER_MODE_PID(pid_tgid);
    if (mesh_lookup_proxy_type(tgid) != MESH_PROXY_ZTUNNEL) {
        return 0;
    }

    mesh_bump_stat(MESH_STAT_ZTUNNEL_OPEN);

    int err = 0;
    void *aead_ctx    = (void *)PT_REGS_PARM1(ctx);
    void *out_ptr     = (void *)PT_REGS_PARM2(ctx);
    void *out_len_ptr = (void *)PT_REGS_PARM3(ctx);
    void *in_ptr      = (void *)PT_REGS_USER_PARM7(ctx, err);
    if (err != 0) return 0;
    __u64 in_len      = PT_REGS_USER_PARM8(ctx, err);
    if (err != 0) return 0;
    void *ad_ptr      = (void *)PT_REGS_USER_PARM9(ctx, err);
    if (err != 0) return 0;
    __u64 ad_len      = PT_REGS_USER_PARM10(ctx, err);
    if (err != 0) return 0;

    if (ad_len != 5 || !ad_ptr || !out_ptr || !out_len_ptr) {
        return 0;
    }

    __u8 ad[5] = {};
    if (bpf_probe_read_user(ad, sizeof(ad), ad_ptr) != 0) {
        return 0;
    }
    if (ad[0] != 0x17 || ad[1] != 0x03 || ad[2] != 0x03) {
        return 0;
    }

    // Bind RX ctx via ciphertext fingerprint inserted by kretprobe/tcp_recvmsg. A match
    // identifies the socket this record arrived on, so it also replaces a stale binding.
    mesh_handle_key_t hk = { .handle_ptr = (__u64)aead_ctx, .tgid = tgid };
    if (in_ptr && in_len >= 11) {
        mesh_fp_key_t fp = {};
        mesh_copy_ad(fp.bytes, ad);
        if (bpf_probe_read_user(fp.bytes + 5, 11, in_ptr) == 0) {
            mesh_rx_fp_val_t *fv = bpf_map_lookup_elem(&mesh_rx_fp_to_tuple, &fp);
            if (fv) {
                mesh_rx_fp_val_t matched = *fv;
                bpf_map_delete_elem(&mesh_rx_fp_to_tuple, &fp);
                if (mesh_bind_handle(&hk, &matched.tuple, MESH_DIR_RX, matched.sk)) {
                    mesh_bump_stat(MESH_STAT_RX_FP_MATCHED);
                }
            }
        }
    }

    mesh_aead_open_call_t oc = {};
    oc.ctx_ptr = (__u64)aead_ctx;
    oc.out_ptr = (__u64)out_ptr;
    oc.out_len_ptr = (__u64)out_len_ptr;
    mesh_copy_ad(oc.ad, ad);
    oc.valid_ad = 1;
    bpf_map_update_elem(&mesh_aead_open_calls, &pid_tgid, &oc, BPF_ANY);
    return 0;
}

SEC("uretprobe/EVP_AEAD_CTX_open")
int BPF_BYPASSABLE_URETPROBE(uretprobe__mesh_aead_open, int rc) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    mesh_aead_open_call_t *oc = bpf_map_lookup_elem(&mesh_aead_open_calls, &pid_tgid);
    if (!oc) {
        return 0;
    }

    mesh_aead_open_call_t local = *oc;
    bpf_map_delete_elem(&mesh_aead_open_calls, &pid_tgid);

    if (rc != 1 || !local.valid_ad || !local.out_ptr || !local.out_len_ptr) {
        return 0;
    }

    __u64 out_len = 0;
    if (bpf_probe_read_user(&out_len, sizeof(out_len), (const void *)local.out_len_ptr) != 0 || out_len == 0) {
        return 0;
    }

    __u8 inner_type = 0;
    if (bpf_probe_read_user(&inner_type, 1, (const __u8 *)local.out_ptr + (out_len - 1)) != 0) {
        return 0;
    }

    __u32 tgid = GET_USER_MODE_PID(pid_tgid);
    mesh_handle_key_t hk = { .handle_ptr = local.ctx_ptr, .tgid = tgid };
    conn_tuple_t *tp = bpf_map_lookup_elem(&mesh_handle_tuples, &hk);

    if (inner_type == TLS13_CONTENT_TYPE_ALERT) {
        if (tp) {
            mesh_event_hdr_t hdr = {};
            hdr.ts_ns = bpf_ktime_get_ns();
            hdr.tuple = *tp;
            hdr.handle_ptr = local.ctx_ptr;
            hdr.pid = tgid;
            hdr.tid = (__u32)pid_tgid;
            hdr.event_type = MESH_EVENT_CLOSE;
            hdr.proxy_type = MESH_PROXY_ZTUNNEL;
            hdr.dir = MESH_DIR_RX;
            hdr.flags = MESH_FLAG_TUPLE_BOUND | MESH_FLAG_CLOSE_NOTIFY;
            mesh_copy_ad(hdr.ad, local.ad);
            bpf_map_delete_elem(&mesh_handle_tuples, &hk);
            mesh_emit_hdr_event(&hdr);
            mesh_bump_stat(MESH_STAT_CLOSE_EVENTS);
        }
        return 0;
    }

    if (inner_type != TLS13_CONTENT_TYPE_APPDATA) {
        return 0;
    }

    // Only emit bound HBONE traffic on RX (filters out unbound istiod:15012 xDS control plane).
    if (!tp) {
        mesh_bump_stat(MESH_STAT_ZTUNNEL_UNBOUND);
        return 0;
    }

    __u64 payload_len = out_len - 1;
    if (payload_len == 0) {
        return 0;
    }

    __u8 flags = MESH_FLAG_TUPLE_BOUND;
    __u32 copy_len = 0;
    if (payload_len > MESH_MAX_PAYLOAD) {
        copy_len = MESH_MAX_PAYLOAD;
        flags |= MESH_FLAG_TRUNCATED;
        mesh_bump_stat(MESH_STAT_TRUNCATED);
    } else {
        copy_len = (__u32)payload_len;
    }

    mesh_event_hdr_t hdr = {};
    hdr.ts_ns = bpf_ktime_get_ns();
    hdr.tuple = *tp;
    hdr.handle_ptr = local.ctx_ptr;
    hdr.pid = tgid;
    hdr.tid = (__u32)pid_tgid;
    hdr.len = copy_len;
    hdr.event_type = MESH_EVENT_DATA;
    hdr.proxy_type = MESH_PROXY_ZTUNNEL;
    hdr.dir = MESH_DIR_RX;
    hdr.flags = flags;
    mesh_copy_ad(hdr.ad, local.ad);

    mesh_bump_stat(MESH_STAT_ZTUNNEL_BOUND);
    mesh_emit_data_event(&hdr, (const void *)local.out_ptr, copy_len);
    return 0;
}

#endif // __MESH_ZTUNNEL_H
