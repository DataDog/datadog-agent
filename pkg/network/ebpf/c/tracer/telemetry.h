#ifndef __TRACER_TELEMETRY_H
#define __TRACER_TELEMETRY_H

#include "ktypes.h"

#if defined(COMPILE_RUNTIME) || defined(COMPILE_PREBUILT)
#include <linux/socket.h>
#include <uapi/linux/in.h>
#endif

#include "bpf_endian.h"

#include "ip.h"
#include "tracer/maps.h"
#include "compiler.h"

enum telemetry_counter {
    udp_send_processed,
    udp_send_missed,
    udp_dropped_conns,
    tcp_done_missing_pid,
    tcp_connect_failed_tuple,
    tcp_done_failed_tuple,
    tcp_finish_connect_failed_tuple,
    tcp_close_target_failures,
    tcp_done_connection_flush,
    tcp_close_connection_flush,
    tcp_syn_retransmit,
    tls_hello_parsed,
    tls_hello_multi_message,
    tls_hello_record_longer_than_skb,
    tls_hello_truncated,
    tls_hello_extension_limit,
    tls_hello_malformed,
    tls_alert_before_server_hello,
    tls_alert_after_server_hello,
    tls_hello_continued,
    tls_ske_parsed,
    tls_ske_absent,
    tls_ske_truncated,
    tls_ske_limit,
    tls_ske_malformed,
    tls_server_flight_continued,
    tls_continuation_insert_failed,
    tls_cert_info_update_failed,
    tls_cert_handshake_update_failed,
    tls_peer_cert_flights,
    tls_peer_cert_info_update_failed,
    tls_peer_cert_handshake_update_failed,
};

static __always_inline void __increment_telemetry_count(enum telemetry_counter counter_name, int times) {
    __u64 key = 0;
    telemetry_t *val = NULL;
    val = bpf_map_lookup_elem(&telemetry, &key);
    if (val == NULL) {
        return;
    }

    switch (counter_name) {
    case udp_send_processed:
        __sync_fetch_and_add(&val->udp_sends_processed, times);
        break;
    case udp_send_missed:
        __sync_fetch_and_add(&val->udp_sends_missed, times);
        break;
    case udp_dropped_conns:
        __sync_fetch_and_add(&val->udp_dropped_conns, times);
        break;
    case tcp_done_missing_pid:
        __sync_fetch_and_add(&val->tcp_done_missing_pid, times);
        break;
    case tcp_connect_failed_tuple:
        __sync_fetch_and_add(&val->tcp_connect_failed_tuple, times);
        break;
    case tcp_done_failed_tuple:
        __sync_fetch_and_add(&val->tcp_done_failed_tuple, times);
        break;
    case tcp_finish_connect_failed_tuple:
        __sync_fetch_and_add(&val->tcp_finish_connect_failed_tuple, times);
        break;
    case tcp_close_target_failures:
        __sync_fetch_and_add(&val->tcp_close_target_failures, times);
        break;
    case tcp_done_connection_flush:
        __sync_fetch_and_add(&val->tcp_done_connection_flush, times);
        break;
    case tcp_close_connection_flush:
        __sync_fetch_and_add(&val->tcp_close_connection_flush, times);
        break;
    case tcp_syn_retransmit:
        __sync_fetch_and_add(&val->tcp_syn_retransmit, times);
        break;
    case tls_hello_parsed:
        __sync_fetch_and_add(&val->tls_hello_parsed, times);
        break;
    case tls_hello_multi_message:
        __sync_fetch_and_add(&val->tls_hello_multi_message, times);
        break;
    case tls_hello_record_longer_than_skb:
        __sync_fetch_and_add(&val->tls_hello_record_longer_than_skb, times);
        break;
    case tls_hello_truncated:
        __sync_fetch_and_add(&val->tls_hello_truncated, times);
        break;
    case tls_hello_extension_limit:
        __sync_fetch_and_add(&val->tls_hello_extension_limit, times);
        break;
    case tls_hello_malformed:
        __sync_fetch_and_add(&val->tls_hello_malformed, times);
        break;
    case tls_alert_before_server_hello:
        __sync_fetch_and_add(&val->tls_alert_before_server_hello, times);
        break;
    case tls_alert_after_server_hello:
        __sync_fetch_and_add(&val->tls_alert_after_server_hello, times);
        break;
    case tls_hello_continued:
        __sync_fetch_and_add(&val->tls_hello_continued, times);
        break;
    case tls_ske_parsed:
        __sync_fetch_and_add(&val->tls_ske_parsed, times);
        break;
    case tls_ske_absent:
        __sync_fetch_and_add(&val->tls_ske_absent, times);
        break;
    case tls_ske_truncated:
        __sync_fetch_and_add(&val->tls_ske_truncated, times);
        break;
    case tls_ske_limit:
        __sync_fetch_and_add(&val->tls_ske_limit, times);
        break;
    case tls_ske_malformed:
        __sync_fetch_and_add(&val->tls_ske_malformed, times);
        break;
    case tls_server_flight_continued:
        __sync_fetch_and_add(&val->tls_server_flight_continued, times);
        break;
    case tls_continuation_insert_failed:
        __sync_fetch_and_add(&val->tls_continuation_insert_failed, times);
        break;
    case tls_cert_info_update_failed:
        __sync_fetch_and_add(&val->tls_cert_info_update_failed, times);
        break;
    case tls_cert_handshake_update_failed:
        __sync_fetch_and_add(&val->tls_cert_handshake_update_failed, times);
        break;
    case tls_peer_cert_flights:
        __sync_fetch_and_add(&val->tls_peer_cert_flights, times);
        break;
    case tls_peer_cert_info_update_failed:
        __sync_fetch_and_add(&val->tls_peer_cert_info_update_failed, times);
        break;
    case tls_peer_cert_handshake_update_failed:
        __sync_fetch_and_add(&val->tls_peer_cert_handshake_update_failed, times);
        break;
    }
}

static __always_inline void increment_telemetry_count(enum telemetry_counter counter_name) {
    __increment_telemetry_count(counter_name, 1);
}

static __always_inline void increment_telemetry_count_times(enum telemetry_counter counter_name, int times) {
    __increment_telemetry_count(counter_name, times);
}

__maybe_unused static __always_inline void sockaddr_to_addr(struct sockaddr *sa, u64 *addr_h, u64 *addr_l, u16 *port, u32 *metadata) {
    if (!sa) {
        return;
    }

    u16 family = 0;
    bpf_probe_read_kernel(&family, sizeof(family), &sa->sa_family);

    struct sockaddr_in *sin;
    struct sockaddr_in6 *sin6;
    switch (family) {
    case AF_INET:
        *metadata |= CONN_V4;
        sin = (struct sockaddr_in *)sa;
        if (addr_l) {
            bpf_probe_read_kernel(addr_l, sizeof(__be32), &(sin->sin_addr.s_addr));
        }
        if (port) {
            bpf_probe_read_kernel(port, sizeof(__be16), &sin->sin_port);
            *port = bpf_ntohs(*port);
        }
        break;
    case AF_INET6:
        *metadata |= CONN_V6;
        sin6 = (struct sockaddr_in6 *)sa;
        if (addr_l && addr_h) {
            bpf_probe_read_kernel(addr_h, sizeof(u64), sin6->sin6_addr.in6_u.u6_addr8);
            bpf_probe_read_kernel(addr_l, sizeof(u64), &(sin6->sin6_addr.in6_u.u6_addr8[8]));
        }
        if (port) {
            bpf_probe_read_kernel(port, sizeof(u16), &sin6->sin6_port);
            *port = bpf_ntohs(*port);
        }
        break;
    default:
        log_debug("ERR(sockaddr_to_addr): invalid family: %u", family);
    }
}

#endif // __TRACER_TELEMETRY_H
