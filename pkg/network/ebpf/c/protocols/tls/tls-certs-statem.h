#ifndef __TLS_CERTS_STATEM_H
#define __TLS_CERTS_STATEM_H

#ifndef COMPILE_PREBUILT

#include "ktypes.h"
#include "defs.h"
#include "bpf_builtins.h"
#include "bpf_tracing.h"
#include "bpf_bypass.h"


#include "bpf_telemetry.h"
#include "tracer/telemetry.h"
#include "tls-certs-maps.h"

// This file performs ssl_certs_statem_args bookkeeping for functions that enter the SSL state machine


static __always_inline void enter_state_machine(const char *probe, void *ssl_ctx) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("%s: pid=%u tgid=%u", probe, PID_FROM(pid_tgid), TGID_FROM(pid_tgid));

    bpf_map_update_with_telemetry(ssl_certs_statem_args, &pid_tgid, &ssl_ctx, BPF_ANY);
}

static __always_inline ssl_handshake_key_t cert_state_key(void *ssl_ctx, cert_side_t side) {
    ssl_handshake_key_t key = {
        .ssl_ctx = (__u64)ssl_ctx,
        .side = side,
        .tgid = bpf_get_current_pid_tgid() >> 32,
    };
    return key;
}

// The flights of each side live in their own maps; side is a constant at every call site, so each
// inlined copy uses one map.
static __always_inline ssl_handshake_state_t *cert_state_lookup(ssl_handshake_key_t *key) {
    if (key->side == CERT_SIDE_PEER) {
        return bpf_map_lookup_elem(&ssl_peer_handshake_state, key);
    }
    return bpf_map_lookup_elem(&ssl_handshake_state, key);
}

static __always_inline void cert_state_delete(ssl_handshake_key_t *key) {
    if (key->side == CERT_SIDE_PEER) {
        bpf_map_delete_elem(&ssl_peer_handshake_state, key);
        return;
    }
    bpf_map_delete_elem(&ssl_handshake_state, key);
}

static __always_inline long cert_state_update(ssl_handshake_key_t *key, ssl_handshake_state_t *state) {
    if (key->side == CERT_SIDE_PEER) {
        return bpf_map_update_with_telemetry(ssl_peer_handshake_state, key, state, BPF_ANY);
    }
    return bpf_map_update_with_telemetry(ssl_handshake_state, key, state, BPF_ANY);
}

static __always_inline long cert_info_update(cert_side_t side, cert_id_t *cert_id, cert_item_t *item) {
    if (side == CERT_SIDE_PEER) {
        return bpf_map_update_with_telemetry(ssl_peer_cert_info, cert_id, item, BPF_ANY);
    }
    return bpf_map_update_with_telemetry(ssl_cert_info, cert_id, item, BPF_ANY);
}

static __always_inline void cert_last_seen_update(cert_side_t side, cert_id_t *cert_id, __u64 *now) {
    if (side == CERT_SIDE_PEER) {
        bpf_map_update_with_telemetry(ssl_peer_cert_last_seen, cert_id, now, BPF_ANY);
        return;
    }
    bpf_map_update_with_telemetry(ssl_cert_last_seen, cert_id, now, BPF_ANY);
}

// Writes the flight as it stands to the side's cert info map, where userspace reads it.
static __always_inline void SSL_store_flight(cert_side_t side, ssl_handshake_state_t *state) {
    cert_id_t cert_id = state->cert_id;
    if (!cert_id) {
        return;
    }
    __u64 now = bpf_ktime_get_ns();
    state->cert_item.timestamp = now;
    if (cert_info_update(side, &cert_id, &state->cert_item)) {
        increment_telemetry_count(side == CERT_SIDE_PEER ? tls_peer_cert_info_update_failed : tls_cert_info_update_failed);
    } else {
        // only certs in the cert info map get a last-seen entry, so a full cert info map can't fill
        // the last-seen map with entries nothing reads
        cert_last_seen_update(side, &cert_id, &now);
    }
}

// Writes the complete flight to the side's cert info map, over what was stored as its certificates
// arrived, unless that is already done. A failed write isn't retried.
static __always_inline void SSL_publish_state(cert_side_t side, ssl_handshake_state_t *state) {
    if (!state->published) {
        SSL_store_flight(side, state);
    }
    state->published = 1;
}

// Publishes the side's flight. A flight is only added to within one call into the state
// machine, so it is complete when that call returns. The state is deleted once a connection
// points at it.
static __always_inline void SSL_publish_cert_side(void *ssl_ctx, cert_side_t side) {
    ssl_handshake_key_t key = cert_state_key(ssl_ctx, side);
    ssl_handshake_state_t *state = cert_state_lookup(&key);
    if (!state) {
        return;
    }

    SSL_publish_state(side, state);

    if (state->reported) {
        cert_state_delete(&key);
    }
}

static __always_inline void exit_state_machine(const char *probe) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("%s: pid=%u tgid=%u", probe, PID_FROM(pid_tgid), TGID_FROM(pid_tgid));

    void **ssl_ctx_mapval = bpf_map_lookup_elem(&ssl_certs_statem_args, &pid_tgid);
    if (ssl_ctx_mapval) {
        void *ssl_ctx = *ssl_ctx_mapval;
        SSL_publish_cert_side(ssl_ctx, CERT_SIDE_LOCAL);
        SSL_publish_cert_side(ssl_ctx, CERT_SIDE_PEER);
    }
    bpf_map_delete_elem(&ssl_certs_statem_args, &pid_tgid);
}

SEC("uprobe/SSL_do_handshake")
int BPF_BYPASSABLE_UPROBE(uprobe__SSL_do_handshake, void *ssl_ctx) {
    enter_state_machine("uprobe/SSL_do_handshake", ssl_ctx);
    return 0;
}

SEC("uretprobe/SSL_do_handshake")
int BPF_BYPASSABLE_URETPROBE(uretprobe__SSL_do_handshake) {
    exit_state_machine("uretprobe/SSL_do_handshake");
    return 0;
}

SEC("uprobe/SSL_read")
int BPF_BYPASSABLE_UPROBE(uprobe__SSL_read, void *ssl_ctx) {
    enter_state_machine("uprobe/SSL_read", ssl_ctx);
    return 0;
}

SEC("uretprobe/SSL_read")
int BPF_BYPASSABLE_URETPROBE(uretprobe__SSL_read) {
    exit_state_machine("uretprobe/SSL_read");
    return 0;
}

SEC("uprobe/SSL_read_ex")
int BPF_BYPASSABLE_UPROBE(uprobe__SSL_read_ex, void *ssl_ctx) {
    enter_state_machine("uprobe/SSL_read_ex", ssl_ctx);
    return 0;
}

SEC("uretprobe/SSL_read_ex")
int BPF_BYPASSABLE_URETPROBE(uretprobe__SSL_read_ex) {
    exit_state_machine("uretprobe/SSL_read_ex");
    return 0;
}

SEC("uprobe/SSL_write")
int BPF_BYPASSABLE_UPROBE(uprobe__SSL_write, void *ssl_ctx) {
    enter_state_machine("uprobe/SSL_write", ssl_ctx);
    return 0;
}

SEC("uretprobe/SSL_write")
int BPF_BYPASSABLE_URETPROBE(uretprobe__SSL_write) {
    exit_state_machine("uretprobe/SSL_write");
    return 0;
}


SEC("uprobe/SSL_write_ex")
int BPF_BYPASSABLE_UPROBE(uprobe__SSL_write_ex, void *ssl_ctx) {
    enter_state_machine("uprobe/SSL_write_ex", ssl_ctx);
    return 0;
}

SEC("uretprobe/SSL_write_ex")
int BPF_BYPASSABLE_URETPROBE(uretprobe__SSL_write_ex) {
    exit_state_machine("uretprobe/SSL_write_ex");
    return 0;
}

#endif //COMPILE_PREBUILT


#endif //__TLS_CERTS_STATEM_H
