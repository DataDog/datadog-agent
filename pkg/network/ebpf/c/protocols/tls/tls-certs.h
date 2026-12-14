#ifndef __TLS_CERTS_H
#define __TLS_CERTS_H

// these maps still get referenced by ebpf-manager when loading prebuilt
#include "tls-certs-maps.h"

#ifndef COMPILE_PREBUILT

#include "ktypes.h"
#include "bpf_builtins.h"
#include "bpf_tracing.h"
#include "bpf_bypass.h"


#include "bpf_telemetry.h"
#include "tracer/telemetry.h"
#include "tls-certs-statem.h"
#include "tls-certs-parser.h"

// Points the connection's slot for the side at the flight in its handshake state. The first
// flight of an SSL is a new handshake and replaces what the slot held, which can be another
// connection's on a reused tuple. A later flight on the same SSL (a certificate serialized for
// another purpose, such as into a session ticket) only fills an empty slot, so it can't replace
// the handshake's. That holds while the handshake's state lasts, which is until it is both
// reported and published, so within the call that sent it.
// This runs in the TCP probes on every kernel, where map helpers only take keys on the stack and
// values too large for the stack can't be written, so publishing is left to the uprobes.
static __always_inline void SSL_report_cert_side(conn_stats_ts_t *stats, void *ssl_ctx, cert_side_t side) {
    ssl_handshake_key_t key = cert_state_key(ssl_ctx, side);
    ssl_handshake_state_t *state = cert_state_lookup(&key);
    if (state == NULL) {
        return;
    }

    cert_id_t cert_id = state->cert_id;
    __u64 *slot = side == CERT_SIDE_PEER ? &stats->peer_cert_id : &stats->cert_id;
    if (cert_id && !state->reported && (!*slot || !state->successor)) {
        *slot = cert_id;
        log_debug("SSL_report_cert: side=%u cert id=%llx", key.side, cert_id);
    }

    // the state is done with once it's both reported and published
    if (state->published) {
        cert_state_delete(&key);
    } else if (!state->reported) {
        state->reported = 1;
        // the map cleaner gives a reported state longer, until the call that sent it returns.
        // Only the first report counts, so a state whose call never returns still expires.
        state->cert_item.timestamp = bpf_ktime_get_ns();
    }
}

static __always_inline void SSL_report_cert(conn_stats_ts_t *stats) {
    // Runs on every TCP send and receive; without the cert uprobes the map below is always empty.
    __u64 cert_collection_enabled = 0;
    LOAD_CONSTANT("cert_collection_enabled", cert_collection_enabled);
    if (!cert_collection_enabled) {
        return;
    }

    __u64 pid_tgid = bpf_get_current_pid_tgid();

    void **ssl_ctx_mapval = bpf_map_lookup_elem(&ssl_certs_statem_args, &pid_tgid);
    // we are not inside the SSL state machine, skip
    if (ssl_ctx_mapval == NULL) {
        return;
    }
    void *ssl_ctx = *ssl_ctx_mapval;

    SSL_report_cert_side(stats, ssl_ctx, CERT_SIDE_LOCAL);
    SSL_report_cert_side(stats, ssl_ctx, CERT_SIDE_PEER);
}


// Records a DER certificate that one side of the handshake of ssl_ctx sent, in wire order.
// The first certificate of a flight is the leaf and starts the handshake state; the following
// ones are its chain. A flight is sent whole, so once it is reported or published it is
// complete, and a later certificate (serialized for another purpose, or a new handshake on a
// reused SSL address) starts a new flight. So does a certificate that says it is not a CA,
// since it can't be part of the chain. Callable from any probe that sees certificate DER, local or peer, inside
// a call into the state machine; the flight is published when that call returns.
static __always_inline void SSL_add_cert(void *ssl_ctx, cert_side_t side, data_t data) {
    __u32 zero = 0;
    ssl_cert_scratch_t *scratch = bpf_map_lookup_elem(&ssl_cert_scratch, &zero);
    if (!scratch) {
        return;
    }

    cert_t *cert = &scratch->cert;
    bpf_memset(cert, 0, sizeof(*cert));
    bool failed = parse_cert(data, cert);
    if (failed) {
        log_debug("SSL_add_cert failed to parse the cert");
        // keep the certificate's position in the flight, without any of its fields
        bpf_memset(cert, 0, sizeof(*cert));
    }

    ssl_handshake_key_t key = cert_state_key(ssl_ctx, side);
    ssl_handshake_state_t *state = cert_state_lookup(&key);
    if (state && side == CERT_SIDE_PEER && (state->closed || cert->ca_status == CERT_CA_NO)) {
        // The peer sends one flight per handshake, and its state lasts until it is published and
        // a connection points at it. A certificate decoded once the flight is verified, or a leaf
        // decoded after it, is one this process loaded, such as its own certificate in a client
        // certificate callback.
        return;
    }
    if (!state || state->reported || state->published || cert->ca_status == CERT_CA_NO) {
        bool successor = state != NULL;
        if (state) {
            // a connection may already point at the flight this one replaces
            SSL_publish_state(side, state);
        }
        // a leaf that fails to parse still starts a flight, with cert_id 0, so its chain isn't
        // mistaken for a leaf
        ssl_handshake_state_t *new_state = &scratch->state;
        bpf_memset(new_state, 0, sizeof(*new_state));

        new_state->cert_id = cert->cert_id;
        new_state->successor = successor;

        new_state->cert_item.timestamp = bpf_ktime_get_ns();
        new_state->cert_item.serial = cert->serial;
        new_state->cert_item.domain = cert->domain;
        new_state->cert_item.validity = cert->validity;
        new_state->cert_item.algs = cert->algs;
        new_state->cert_item.aki = cert->aki;
        new_state->cert_item.top_aki = cert->aki;

        if (cert_state_update(&key, new_state)) {
            increment_telemetry_count(side == CERT_SIDE_PEER ? tls_peer_cert_handshake_update_failed : tls_cert_handshake_update_failed);
            return;
        }
        if (side == CERT_SIDE_PEER) {
            increment_telemetry_count(tls_peer_cert_flights);
        }
        // store the flight as it stands, so a call that never returns still leaves it readable
        SSL_store_flight(side, new_state);
        return;
    }

    __u8 depth = state->cert_item.chain_depth;
    if (depth < MAX_CHAIN_CAS) {
        state->cert_item.ca_algs[depth] = cert->algs;
    }
    if (depth < 255) {
        state->cert_item.chain_depth = depth + 1;
    }
    // a root sent without an AKI keeps the AKI of the certificate it signed
    if (cert->aki.len) {
        state->cert_item.top_aki = cert->aki;
    }
    SSL_store_flight(side, state);
}

SEC("uprobe/i2d_X509")
int BPF_BYPASSABLE_UPROBE(uprobe__i2d_X509) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();

    __u8 **out = (__u8**)PT_REGS_PARM2(ctx);
    if (!out) {
        // they're just testing the length of the cert by passing in a null pointer, skip
        return 0;
    }
    log_debug("uprobe/i2d_X509: pid=%u tgid=%u", PID_FROM(pid_tgid), TGID_FROM(pid_tgid));

    // i2d_X509 has two behaviors:
    // 1. if *out is NULL, it will allocate a new buffer for the output
    // 2. if *out is not NULL, it will use the buffer pointed to by *out, AND overwrite the pointer so
    //    that it points past the end of what it wrote
    // out_deref stores *out so we can handle these cases
    __u8 *out_deref = 0;
    int err = bpf_probe_read_user_with_telemetry(&out_deref, sizeof(u8*), out);
    if (err) {
        log_debug("i2d_X509 failed to read *out at %p: %d", out, err);
        return 0;
    }

    i2d_X509_args_t args = {
        .out = out,
        .out_deref = out_deref,
    };
    bpf_map_update_with_telemetry(ssl_certs_i2d_X509_args, &pid_tgid, &args, BPF_ANY);

    return 0;
}


SEC("uretprobe/i2d_X509")
int BPF_BYPASSABLE_URETPROBE(uretprobe__i2d_X509) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();

    int data_len = (int)PT_REGS_RC(ctx);
    if (data_len < 0) {
        log_debug("uretprobe/i2d_X509: i2d_X509 failed with err=%d", data_len);
        return 0;
    }

    i2d_X509_args_t* args = bpf_map_lookup_elem(&ssl_certs_i2d_X509_args, &pid_tgid);
    if (!args) {
        return 0;
    }
    log_debug("uretprobe/i2d_X509: pid=%u tgid=%u data_len=%d", PID_FROM(pid_tgid), TGID_FROM(pid_tgid), data_len);

    void **ssl_ctx_mapval = bpf_map_lookup_elem(&ssl_certs_statem_args, &pid_tgid);
    // we are not inside the SSL state machine, skip
    if (!ssl_ctx_mapval) {
        return 0;
    }

    __u8 **out = args->out;
    __u8 *out_deref = args->out_deref;
    if (!out_deref) {
        int err = bpf_probe_read_user(&out_deref, sizeof(u8*), out);
        if (err) {
            log_debug("i2d_X509 failed to read the data pointer %p: %d", out, err);
            return 0;
        }
    }

    bpf_map_delete_elem(&ssl_certs_i2d_X509_args, &pid_tgid);

    data_t data = { out_deref, out_deref + data_len };
    SSL_add_cert(*ssl_ctx_mapval, CERT_SIDE_LOCAL, data);

    return 0;
}

// Functions that decode certificates which are not the peer's but can run inside a handshake:
// X509_verify_cert loads trust store certificates (a hashed CApath), and certificate, SNI and
// verification callbacks can load files. d2i_X509 is ignored while a thread is inside one.
static __always_inline void enter_not_peer_cert_loader(void) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    if (!bpf_map_lookup_elem(&ssl_certs_statem_args, &pid_tgid)) {
        return;
    }
    // these functions call each other, so count the depth
    __u32 *depth = bpf_map_lookup_elem(&ssl_certs_not_peer_depth, &pid_tgid);
    if (depth) {
        *depth += 1;
        return;
    }
    __u32 one = 1;
    bpf_map_update_with_telemetry(ssl_certs_not_peer_depth, &pid_tgid, &one, BPF_ANY);
}

static __always_inline void exit_not_peer_cert_loader(void) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    __u32 *depth = bpf_map_lookup_elem(&ssl_certs_not_peer_depth, &pid_tgid);
    if (!depth) {
        return;
    }
    if (*depth > 1) {
        *depth -= 1;
        return;
    }
    bpf_map_delete_elem(&ssl_certs_not_peer_depth, &pid_tgid);
}

#define NOT_PEER_CERT_LOADER(fn)                                \
    SEC("uprobe/" #fn)                                          \
    int BPF_BYPASSABLE_UPROBE(uprobe__##fn) {                   \
        enter_not_peer_cert_loader();                           \
        return 0;                                               \
    }                                                           \
    SEC("uretprobe/" #fn)                                       \
    int BPF_BYPASSABLE_URETPROBE(uretprobe__##fn) {             \
        exit_not_peer_cert_loader();                            \
        return 0;                                               \
    }

// OpenSSL verifies the peer's chain with X509_verify_cert once all of it is decoded, even when
// verification is off, so the received flight is complete when it is entered. Inside it, trust store
// certificates can be loaded (a hashed CApath).
SEC("uprobe/X509_verify_cert")
int BPF_BYPASSABLE_UPROBE(uprobe__X509_verify_cert) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();
    void **ssl_ctx_mapval = bpf_map_lookup_elem(&ssl_certs_statem_args, &pid_tgid);
    if (ssl_ctx_mapval) {
        ssl_handshake_key_t key = cert_state_key(*ssl_ctx_mapval, CERT_SIDE_PEER);
        ssl_handshake_state_t *state = bpf_map_lookup_elem(&ssl_peer_handshake_state, &key);
        if (state) {
            state->closed = 1;
        }
    }
    enter_not_peer_cert_loader();
    return 0;
}

SEC("uretprobe/X509_verify_cert")
int BPF_BYPASSABLE_URETPROBE(uretprobe__X509_verify_cert) {
    exit_not_peer_cert_loader();
    return 0;
}

// PEM_read_bio_X509 and PEM_read_bio_X509_AUX, used by the certificate file and chain loaders
NOT_PEER_CERT_LOADER(PEM_ASN1_read_bio)
NOT_PEER_CERT_LOADER(PEM_read_bio_X509)
NOT_PEER_CERT_LOADER(PEM_read_bio_X509_AUX)
// CA file loads (X509_load_cert_crl_file); the _ex variant exists from OpenSSL 3.0
NOT_PEER_CERT_LOADER(PEM_X509_INFO_read_bio)
NOT_PEER_CERT_LOADER(PEM_X509_INFO_read_bio_ex)
// DER certificates loaded into an SSL or SSL_CTX, for instance in a client certificate callback
NOT_PEER_CERT_LOADER(SSL_use_certificate_ASN1)
NOT_PEER_CERT_LOADER(SSL_CTX_use_certificate_ASN1)

// SSL_free(SSL *s) drops the flights its handshake left unreported, so a later SSL allocated at the
// same address doesn't inherit them.
SEC("uprobe/SSL_free")
int BPF_BYPASSABLE_UPROBE(uprobe__SSL_free) {
    void *ssl_ctx = (void *)PT_REGS_PARM1(ctx);
    if (!ssl_ctx) {
        return 0;
    }
    ssl_handshake_key_t key = cert_state_key(ssl_ctx, CERT_SIDE_PEER);
    bpf_map_delete_elem(&ssl_peer_handshake_state, &key);
    key.side = CERT_SIDE_LOCAL;
    bpf_map_delete_elem(&ssl_handshake_state, &key);
    return 0;
}

// d2i_X509(X509 **a, const unsigned char **in, long len) decodes a certificate. Inside the SSL
// state machine and outside the loaders above, that is the peer's chain in wire order, in TLS 1.3 too
// since it runs after decryption. The DER is complete at entry, and the parser rejects malformed DER.
SEC("uprobe/d2i_X509")
int BPF_BYPASSABLE_UPROBE(uprobe__d2i_X509) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();

    // certificates decoded outside a handshake (config loads, CA bundles) belong to no connection
    void **ssl_ctx_mapval = bpf_map_lookup_elem(&ssl_certs_statem_args, &pid_tgid);
    if (!ssl_ctx_mapval) {
        return 0;
    }
    void *ssl_ctx = *ssl_ctx_mapval;
    if (bpf_map_lookup_elem(&ssl_certs_not_peer_depth, &pid_tgid)) {
        return 0;
    }

    __u8 **in = (__u8 **)PT_REGS_PARM2(ctx);
    long len = (long)PT_REGS_PARM3(ctx);
    if (!in || len <= 0) {
        return 0;
    }

    __u8 *der = 0;
    int err = bpf_probe_read_user_with_telemetry(&der, sizeof(der), in);
    if (err || !der) {
        log_debug("d2i_X509 failed to read *in at %p: %d", in, err);
        return 0;
    }
    log_debug("uprobe/d2i_X509: pid=%u tgid=%u len=%ld", PID_FROM(pid_tgid), TGID_FROM(pid_tgid), len);

    data_t data = { der, der + len };
    SSL_add_cert(ssl_ctx, CERT_SIDE_PEER, data);

    return 0;
}


SEC("raw_tracepoint/sched_process_exit")
int raw_tracepoint__sched_process_exit_ssl_cert(void *ctx) {
    CHECK_BPF_PROGRAM_BYPASSED()

    __u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("raw_tracepoint/sched_process_exit: pid=%u tgid=%u", PID_FROM(pid_tgid), TGID_FROM(pid_tgid));

    bpf_map_delete_elem(&ssl_certs_statem_args, &pid_tgid);
    bpf_map_delete_elem(&ssl_certs_i2d_X509_args, &pid_tgid);
    bpf_map_delete_elem(&ssl_certs_not_peer_depth, &pid_tgid);

    return 0;
}


#else //COMPILE_PREBUILT

static __always_inline void SSL_report_cert(conn_stats_ts_t *stats) {
    // not supported on prebuilt
}

#endif //COMPILE_PREBUILT

#endif //__TLS_CERTS_H
