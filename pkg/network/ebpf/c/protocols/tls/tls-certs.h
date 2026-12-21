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

#if defined(COMPILE_RUNTIME) && LINUX_VERSION_CODE < KERNEL_VERSION(4, 17, 0)

// Cert collection needs raw tracepoints (4.17+) and bounded loops (5.4+, or a backport, as in RHEL
// 8's 4.18), so runtime builds for kernels before 4.17 leave the report out of the TCP send and
// receive probes it inlines into: with it, 4.4's verifier rejects tcp_recvmsg's.
static __always_inline void SSL_report_cert(conn_stats_ts_t *stats) {
}

#else

// Points the connection's slot for the side at the flight in its handshake state. The first
// flight of an SSL is a new handshake and replaces what the slot held, which can be another
// connection's on a reused tuple; when its leaf couldn't be parsed it writes CERT_ID_NONE. A later
// flight on the same SSL (a certificate serialized for another purpose, such as into a session
// ticket) only fills an empty slot, so it can't replace the handshake's, parsed or not. That holds
// while the handshake's state lasts, which is until it is both reported and published, so within
// the call that sent it.
// This runs in the TCP probes on every kernel, where map helpers only take keys on the stack and
// values too large for the stack can't be written, so publishing is left to the uprobes.
static __always_inline void SSL_report_cert_side(conn_stats_ts_t *stats, void *ssl_ctx, cert_side_t side) {
    ssl_handshake_key_t key = ssl_handshake_key(ssl_ctx, side);
    ssl_handshake_state_t *state = bpf_map_lookup_elem(&ssl_handshake_state, &key);
    if (state == NULL) {
        return;
    }

    cert_id_t cert_id = state->cert_id;
    __u64 *slot = side == CERT_SIDE_PEER ? &stats->peer_cert_id : &stats->cert_id;
    bool take = state->successor ? (cert_id && !*slot) : true;
    if (!state->reported && take) {
        // a first flight decides the slot even when its leaf couldn't be parsed
        *slot = cert_id ? cert_id : CERT_ID_NONE;
        log_debug("SSL_report_cert: side=%u cert id=%llx", key.side, cert_id);
    }

    // the state is done with once it's both reported and published
    if (state->published) {
        bpf_map_delete_elem(&ssl_handshake_state, &key);
    } else if (!state->reported) {
        state->reported = 1;
        // the flight is complete now. If the call that sent it hasn't returned by the TTL, the map
        // cleaner publishes it. Only the first report counts, so the TTL runs from it.
        state->cert_item.timestamp = bpf_ktime_get_ns();
    }
}

// Gives the connection the cert of the SSL call the current thread is inside. The report isn't bound
// to the SSL's socket: it goes to the first TCP send or receive by the current thread inside the SSL
// call after the leaf is serialized, whatever the socket, so a callback doing TCP I/O on another
// socket during the handshake gives that socket the cert (the KMT case "connection written to during
// the handshake" pins this). Likewise, since the TCP probes build the tuple's pid from the current
// task, a probe running in softirq on behalf of another socket (tcp_read_sock for kTLS RX,
// strparser, or sockmap) while an SSL call is on the CPU could take the report; connection setup,
// the common softirq case, is excluded by the caller. The cert reported is whatever uretprobe/i2d_X509
// recorded for the SSL, which can be the peer's leaf (see there).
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

    // nothing captures peer certificates yet, so the peer side's lookup would always miss; the
    // peer hook adds SSL_report_cert_side(stats, ssl_ctx, CERT_SIDE_PEER) here
    SSL_report_cert_side(stats, ssl_ctx, CERT_SIDE_LOCAL);
}

#endif // COMPILE_RUNTIME below 4.17


// Records a DER certificate that one side of the handshake of ssl_ctx sent, in wire order.
// The first certificate of a flight is the leaf and starts the handshake state; the following
// ones are its chain, whatever they say about being a CA. A flight is sent whole, so once it is
// reported or published it is complete, and a later certificate (serialized for another
// purpose, or a new handshake on a reused SSL address) starts a new flight. Callable from any
// probe that sees certificate DER, local or peer, inside a call into the state machine; the
// flight is published when that call returns.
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
        // keep the certificate's position in the flight, without any of its fields; its AKI is
        // unknown, so it clears the top AKI rather than leaving a lower certificate's
        bpf_memset(cert, 0, sizeof(*cert));
        cert->aki_uncaptured = 1;
    }

    ssl_handshake_key_t key = ssl_handshake_key(ssl_ctx, side);
    ssl_handshake_state_t *state = bpf_map_lookup_elem(&ssl_handshake_state, &key);
    if (!state || state->reported || state->published) {
        bool successor = state != NULL;
        if (state) {
            // a connection may already point at the flight this one replaces
            SSL_publish_state(state);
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

        // store the leaf as soon as it arrives, so a call that blocks after the handshake still
        // leaves it readable. This only fills an empty entry: another flight with the same leaf
        // may have stored its complete chain there.
        new_state->stored = SSL_store_flight(new_state, false) == 0;

        if (bpf_map_update_with_telemetry(ssl_handshake_state, &key, new_state, BPF_ANY)) {
            increment_telemetry_count(tls_cert_handshake_update_failed);
        }
        return;
    }

    __u8 depth = state->cert_item.chain_depth;
    if (depth < MAX_CHAIN_CAS) {
        state->cert_item.ca_algs[depth] = cert->algs;
    }
    if (depth < 255) {
        state->cert_item.chain_depth = depth + 1;
    }
    // a root sent without an AKI keeps the AKI of the certificate it signed. One whose AKI
    // couldn't be captured clears it, rather than leaving the AKI of the certificate below.
    if (cert->aki.len || cert->aki_uncaptured) {
        state->cert_item.top_aki = cert->aki;
    }
}

SEC("uprobe/i2d_X509")
int BPF_BYPASSABLE_UPROBE(uprobe__i2d_X509) {
    __u64 pid_tgid = bpf_get_current_pid_tgid();

    __u8 **out = (__u8**)PT_REGS_PARM2(ctx);
    if (!out) {
        // they're just testing the length of the cert by passing in a null pointer, skip. Drop
        // any args an earlier call on this thread left, so this call's return doesn't use them.
        bpf_map_delete_elem(&ssl_certs_i2d_X509_args, &pid_tgid);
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
        bpf_map_delete_elem(&ssl_certs_i2d_X509_args, &pid_tgid);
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

    // the args belong to this call only: take them and delete them before any early return, so a
    // later call on the thread can't read them
    i2d_X509_args_t* args_val = bpf_map_lookup_elem(&ssl_certs_i2d_X509_args, &pid_tgid);
    if (!args_val) {
        return 0;
    }
    i2d_X509_args_t args = *args_val;
    bpf_map_delete_elem(&ssl_certs_i2d_X509_args, &pid_tgid);

    int data_len = (int)PT_REGS_RC(ctx);
    if (data_len < 0) {
        log_debug("uretprobe/i2d_X509: i2d_X509 failed with err=%d", data_len);
        return 0;
    }
    log_debug("uretprobe/i2d_X509: pid=%u tgid=%u data_len=%d", PID_FROM(pid_tgid), TGID_FROM(pid_tgid), data_len);

    void **ssl_ctx_mapval = bpf_map_lookup_elem(&ssl_certs_statem_args, &pid_tgid);
    // we are not inside the SSL state machine, skip
    if (!ssl_ctx_mapval) {
        return 0;
    }

    __u8 **out = args.out;
    __u8 *out_deref = args.out_deref;
    if (!out_deref) {
        int err = bpf_probe_read_user(&out_deref, sizeof(u8*), out);
        if (err) {
            log_debug("i2d_X509 failed to read the data pointer %p: %d", out, err);
            return 0;
        }
    }

    // Any i2d_X509 inside an SSL call counts as this side's own certificate, whoever calls it. Code
    // that serializes the peer's certificate during the handshake, such as OpenSSL's certificate
    // transparency check (SCT_CTX_set1_cert) or a pinning verify callback, records the peer's leaf as
    // ours. Telling them apart needs a call-site check.
    data_t data = { out_deref, out_deref + data_len };
    SSL_add_cert(*ssl_ctx_mapval, CERT_SIDE_LOCAL, data);

    return 0;
}


SEC("raw_tracepoint/sched_process_exit")
int raw_tracepoint__sched_process_exit_ssl_cert(void *ctx) {
    CHECK_BPF_PROGRAM_BYPASSED()

    __u64 pid_tgid = bpf_get_current_pid_tgid();
    log_debug("raw_tracepoint/sched_process_exit: pid=%u tgid=%u", PID_FROM(pid_tgid), TGID_FROM(pid_tgid));

    bpf_map_delete_elem(&ssl_certs_statem_args, &pid_tgid);
    bpf_map_delete_elem(&ssl_certs_i2d_X509_args, &pid_tgid);

    return 0;
}


#else //COMPILE_PREBUILT

static __always_inline void SSL_report_cert(conn_stats_ts_t *stats) {
    // not supported on prebuilt
}

#endif //COMPILE_PREBUILT

#endif //__TLS_CERTS_H
