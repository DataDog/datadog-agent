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


static __always_inline ssl_handshake_key_t ssl_handshake_key(void *ssl_ctx, cert_side_t side) {
    ssl_handshake_key_t key = {
        .ssl_ctx = (__u64)ssl_ctx,
        .tgid = TGID_FROM(bpf_get_current_pid_tgid()),
        .side = side,
    };
    return key;
}

static __always_inline void enter_state_machine(const char *probe, void *ssl_ctx) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("%s: pid=%u tgid=%u", probe, PID_FROM(pid_tgid), TGID_FROM(pid_tgid));

    bpf_map_update_with_telemetry(ssl_certs_statem_args, &pid_tgid, &ssl_ctx, BPF_ANY);
}

// Writes the flight to ssl_cert_info, where userspace reads it. Flights with the same leaf share
// an entry, so only the complete rewrite of a new handshake's flight replaces one; other writes
// only fill an empty entry and return -EEXIST otherwise.
static __always_inline long SSL_store_flight(ssl_handshake_state_t *state, bool replace) {
    cert_id_t cert_id = state->cert_id;
    if (!cert_id) {
        return 0;
    }
    __u64 now = bpf_ktime_get_ns();
    state->cert_item.timestamp = now;
    __u64 flags = replace ? BPF_ANY : BPF_NOEXIST;
    long err = bpf_map_update_with_telemetry(ssl_cert_info, &cert_id, &state->cert_item, flags, -EEXIST);
    if (!err || err == -EEXIST) {
        // only certs in ssl_cert_info get a last-seen entry, so a full ssl_cert_info can't fill
        // ssl_cert_last_seen with entries nothing reads
        bpf_map_update_with_telemetry(ssl_cert_last_seen, &cert_id, &now, BPF_ANY);
    }
    return err;
}

// Writes the complete flight to ssl_cert_info, unless that is already done. A new handshake's
// flight replaces the entry; a successor's only fills an empty one or the one its own leaf
// created, so a certificate serialized for another purpose can't replace a handshake's chain.
// A failed write isn't retried.
static __always_inline void SSL_publish_state(ssl_handshake_state_t *state) {
    if (!state->published) {
        long err = SSL_store_flight(state, !state->successor || state->stored);
        if (err && err != -EEXIST) {
            increment_telemetry_count(tls_cert_info_update_failed);
        }
    }
    state->published = 1;
}

// Publishes the side's flight. A flight is only added to within one call into the state
// machine, so it is complete when that call returns. The state is deleted once a connection
// points at it.
static __always_inline void SSL_publish_cert_side(void *ssl_ctx, cert_side_t side) {
    ssl_handshake_key_t key = ssl_handshake_key(ssl_ctx, side);
    ssl_handshake_state_t *state = bpf_map_lookup_elem(&ssl_handshake_state, &key);
    if (!state) {
        return;
    }

    SSL_publish_state(state);

    if (state->reported) {
        bpf_map_delete_elem(&ssl_handshake_state, &key);
    }
}

static __always_inline void exit_state_machine(const char *probe) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("%s: pid=%u tgid=%u", probe, PID_FROM(pid_tgid), TGID_FROM(pid_tgid));

    void **ssl_ctx_mapval = bpf_map_lookup_elem(&ssl_certs_statem_args, &pid_tgid);
    if (ssl_ctx_mapval) {
        void *ssl_ctx = *ssl_ctx_mapval;
        // the peer hook adds SSL_publish_cert_side(ssl_ctx, CERT_SIDE_PEER) here
        SSL_publish_cert_side(ssl_ctx, CERT_SIDE_LOCAL);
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

// A freed SSL makes no more calls, so its handshake states can't be reported anymore. One that
// was published but never reported (its flight's write failed, for instance) would otherwise
// outlive the SSL and give its cert to a new connection whose SSL reuses the address and sends
// no certificate, such as a resumed session.
SEC("uprobe/SSL_free")
int BPF_BYPASSABLE_UPROBE(uprobe__SSL_free, void *ssl_ctx) {
    ssl_handshake_key_t key = ssl_handshake_key(ssl_ctx, CERT_SIDE_LOCAL);
    bpf_map_delete_elem(&ssl_handshake_state, &key);
    key.side = CERT_SIDE_PEER;
    bpf_map_delete_elem(&ssl_handshake_state, &key);
    return 0;
}

#endif //COMPILE_PREBUILT


#endif //__TLS_CERTS_STATEM_H
