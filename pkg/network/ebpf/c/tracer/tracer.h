#ifndef __TRACER_TRACER_H
#define __TRACER_TRACER_H

#include "ktypes.h"

#include "conn_tuple.h"
#include "protocols/classification/defs.h"

#define bool _Bool
#define true 1
#define false 0

// TCP Failures
#define TCP_CONN_FAILED_RESET 104
#define TCP_CONN_FAILED_TIMEOUT 110
#define TCP_CONN_FAILED_REFUSED 111
#define TCP_CONN_FAILED_EHOSTUNREACH 113
#define TCP_CONN_FAILED_ENETUNREACH 101
// this isn't really a failure from the kernel, this happens when userspace closes the socket during SYN_SENT
#define TCP_CONN_FAILED_CANCELED 125

typedef enum {
    CONN_DIRECTION_UNKNOWN = 0b00,
    CONN_DIRECTION_INCOMING = 0b01,
    CONN_DIRECTION_OUTGOING = 0b10,
} conn_direction_t;

typedef enum {
    PACKET_COUNT_NONE = 0,
    PACKET_COUNT_ABSOLUTE = 1,
    PACKET_COUNT_INCREMENT = 2,
} packet_count_increment_t;

#define CONN_DIRECTION_MASK 0b11

typedef struct {
    __u16 chosen_version;
    __u16 cipher_suite;
    __u8  offered_versions;
    __u8  _pad; // explicit padding so Go map decoding matches the C size
    // TLS 1.3 key exchange group from the ServerHello key_share extension
    __u16 key_exchange_group;
} tls_info_t;

typedef struct {
    __u64 updated;
    tls_info_t info;
} tls_info_wrapper_t;

typedef struct {
    __u64 sent_bytes;
    __u64 recv_bytes;
    __u32 sent_packets;
    __u32 recv_packets;
    __u64 timestamp;
    // duration of the connection.
    // this is initialized to the current unix
    // timestamp when a conn_stats_ts_t is created.
    // the field remains unchanged until this object
    // is removed from the conn_stats map when it
    // is updated with (CURRENT_TIME - duration)
    __u64 duration;
    // "cookie" that uniquely identifies
    // a conn_stas_ts_t. This is used
    // in user space to distinguish between
    // stats for two or more connections that
    // may share the same conn_tuple_t (this can
    // happen when we're aggregating connections).
    // This is not the same as a TCP cookie or
    // the cookie in struct sock in the kernel
    __u32 cookie;
    protocol_stack_t protocol_stack;
    __u8 flags;
    __u8 direction;
    tls_info_t tls_tags;
    __u8 _pad[2]; // explicit padding so Go map decoding matches the C size
    __u32 cert_id;
} conn_stats_ts_t;

// Connection flags
typedef enum {
    CONN_L_INIT = 1 << 0, // initial/first message sent
    CONN_R_INIT = 1 << 1, // reply received for initial message from remote
    CONN_ASSURED = 1 << 2 // "3-way handshake" complete, i.e. response to initial reply sent
} conn_flags_t;

// Index into the per-state counters: 0 is unknown, the kernel's icsk_ca_state
// values TCP_CA_Open..TCP_CA_Loss (0..4) map to 1..5. Matches TcpCaStateCounts.
#define TCP_CA_STATE_COUNT 6
#define TCP_CA_STATE_UNKNOWN 0xff

// Per-connection TCP event counters. Keyed by zero-PID conn_tuple_t (like tcp_retransmits)
// because tcp_enter_loss, tcp_enter_recovery, and tcp_send_probe0 all fire from kernel
// timer/softirq context without a reliable userspace PID.
// Stored in a separate BPF map for active-connection polling; also embedded
// in tcp_stats_t so closed connections carry the final values.
typedef struct {
    __u32 rto_count;
    __u32 recovery_count;
    __u32 probe0_count;

    // TCP congestion context attribution (network_config.collect_tcp_congestion_context).
    // Lives here, not in tcp_stats_t, because the tcp_cong_state_set tracepoint fires from
    // timer/softirq context without a reliable PID, like the counters above.
    // Segments sent / retransmitted so far, and the tcp_sock counters at the last
    // attribution, so the next one only charges the difference.
    __u32 last_segs_out;
    __u32 last_total_retrans;
    // Cumulative segments sent / retransmitted while in each congestion state,
    // indexed as described above (0 = unknown, 1 = Open ... 5 = Loss).
    __u32 segs_out_by_state[TCP_CA_STATE_COUNT];
    __u32 retrans_by_state[TCP_CA_STATE_COUNT];
} tcp_event_stats_t;

// Values match the TcpCongestionControl enum of agent-payload.
typedef enum {
    TCP_CA_FLAVOR_UNKNOWN = 0,
    TCP_CA_FLAVOR_RENO = 1,
    TCP_CA_FLAVOR_CUBIC = 2,
    TCP_CA_FLAVOR_BBR = 3,
    TCP_CA_FLAVOR_OTHER = 4,
    TCP_CA_FLAVOR_DCTCP = 5,
    TCP_CA_FLAVOR_HTCP = 6,
    TCP_CA_FLAVOR_VEGAS = 7,
    TCP_CA_FLAVOR_WESTWOOD = 8,
} tcp_ca_flavor_t;

typedef struct {
    __u32 rtt;
    __u32 rtt_var;
    __u32 retransmits;

    // Bit mask containing all TCP state transitions tracked by our tracer
    __u16 state_transitions;
    __u16 failure_reason;

    // Discrete TCP event counters (RTO, fast recovery, zero-window probes)
    tcp_event_stats_t tcp_event_stats;

    // TCP congestion stats (from tcp_sock reads in sendmsg/recvmsg, CO-RE/runtime only)
    __u32 reord_seen;
    __u32 rcv_ooopack;
    __u32 delivered_ce;
    __u8 ecn_negotiated;

    // TCP congestion context (network_config.collect_tcp_congestion_context, CO-RE only).
    // All zero means unknown: never "not congested".
    __u8 ca_flavor;     // tcp_ca_flavor_t; 0 = unknown/not yet read
    __u8 last_ca_state; // last icsk_ca_state sampled (TCP_CA_STATE_UNKNOWN when unread)
    __u8 _pad;
    __u32 mss;          // tcp_sock mss_cache at the last sample
    __u32 cwnd;         // snd_cwnd (segments) at the last sample
    __u32 ssthresh;     // snd_ssthresh (segments) at the last sample
    // The per-state segment counters are in tcp_event_stats.

    // Layout note: tcp_stats_t must stay a multiple of 8 bytes (112 total; the per-state counters live in tcp_event_stats).
    // Otherwise conn_stats_ts_t (which starts with uint64 sent_bytes) would not
    // be 8-byte aligned in conn_t, giving different layouts on x86_64 vs ARM64.
} tcp_stats_t;

// Full data for a tcp connection
typedef struct {
    conn_tuple_t tup;
    // move tcp_stats here to align conn_stats on a cacheline boundary
    tcp_stats_t tcp_stats;
    conn_stats_ts_t conn_stats;
} conn_t;

// Telemetry names
typedef struct {
    __u64 tcp_sent_miscounts;
    __u64 udp_sends_processed;
    __u64 udp_sends_missed;
    __u64 udp_dropped_conns;
    __u64 tcp_done_missing_pid;
    __u64 tcp_connect_failed_tuple;
    __u64 tcp_done_failed_tuple;
    __u64 tcp_finish_connect_failed_tuple;
    __u64 tcp_close_target_failures;
    __u64 tcp_done_connection_flush;
    __u64 tcp_close_connection_flush;
    __u64 tcp_syn_retransmit;
    __u64 tls_hello_parsed;
    __u64 tls_hello_multi_message;
    __u64 tls_hello_record_longer_than_skb;
    __u64 tls_hello_truncated;
    __u64 tls_hello_extension_limit;
    __u64 tls_hello_malformed;
} telemetry_t;

typedef struct {
    struct sockaddr *addr;
    struct sock *sk;
} bind_syscall_args_t;

typedef struct {
    struct sock *sk;
    struct sk_buff *skb;
    int segs;
} tcp_retransmit_skb_args_t;

typedef struct {
    __u64 pid_tgid;
    __u32 cpu;
    __u32 pad;
} pending_retransmit_key_t;

typedef struct {
    __u32 netns;
    __u16 port;
} port_binding_t;

typedef struct {
    struct sock *sk;
    struct msghdr *msg;
} udp_recv_sock_t;

typedef struct {
    struct sock *sk;
    size_t len;
    union {
        struct flowi4 *fl4;
        struct flowi6 *fl6;
    };
} ip_make_skb_args_t;

typedef struct {
    struct sock *sk;
    conn_tuple_t tup;
} skp_conn_tuple_t;

// A closing TCP socket's tuple, and the tuple its packets carry if they're NAT'd in its namespace.
typedef struct {
    conn_tuple_t tup;
    conn_tuple_t skb_tup;
    __u8 has_skb_tup;
} tcp_close_args_t;

typedef struct {
    __u64 pid_tgid;
    __u64 timestamp;
} pid_ts_t;

#endif
