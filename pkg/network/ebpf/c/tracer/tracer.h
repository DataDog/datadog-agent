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
    // Description of the first plaintext fatal alert of the handshake, or 0 if none
    __u8  alert_description;
    // Key exchange group: from the ServerHello key_share extension in TLS 1.3, or the named curve of the
    // ServerKeyExchange in TLS 1.2 ECDHE
    __u16 key_exchange_group;
    // DHE prime size of a TLS 1.0 to 1.2 ServerKeyExchange, in 64-bit units (2048 bits is 32), or 0 if unknown
    __u8  dhe_prime_size;
    // Post-quantum groups offered in the ClientHello supported_groups extension, as TLS_PQ_GROUP_* bits
    __u8  offered_pq_groups;
} tls_info_t;

typedef struct {
    __u64 updated;
    // The last 4 bytes of the random of the ClientHello that started the handshake in info, or 0 if none was seen.
    // Two handshakes share it with a probability of 1 in 2^32. Placed before info to avoid an interior hole.
    __u32 client_random;
    tls_info_t info;
    // TLS_TAGS_* bits about the handshake in info
    __u8 flags;
    // TLS_SIDE_* bits of the sides whose records are encrypted from now on in this handshake: they sent a TLS 1.2
    // ChangeCipherSpec, or an application data record. With flags, fills tail padding.
    __u8 encrypted_sides;
} tls_info_wrapper_t;

// The server flight of the handshake in a tls_info_wrapper_t was walked for its ServerKeyExchange, so that a ServerHello
// seen again after the walk ended doesn't start another one
#define TLS_TAGS_SERVER_FLIGHT_WALKED (1 << 0)
// The ClientHello of client_random was parsed whole, so that a copy of it isn't parsed again
#define TLS_TAGS_CLIENT_HELLO_PARSED (1 << 1)

// TLS_TAGS_* bits set once a ServerHello of this handshake has been seen, even one whose parse stopped before its
// version (split across segments, or past the extension limit).
// A ServerHello or HelloRetryRequest: a later alert counts as after the ServerHello
#define TLS_SERVER_HELLO_SEEN_ANY (1 << 2)
// A ServerHello that isn't a HelloRetryRequest: a later one with the same cipher suite is of the same handshake, and
// can't replace its tags with a cipher suite alone
#define TLS_SERVER_HELLO_SEEN_FINAL (1 << 3)

// Sides of a connection, relative to its normalized tuple: the normalized source, and the normalized destination
#define TLS_SIDE_SOURCE      (1 << 0)
#define TLS_SIDE_DESTINATION (1 << 1)

// What a hello parse resumes in the next segment
typedef enum {
    TLS_HELLO_RESUME_NONE,
    // The extension walk, at the next extension header
    TLS_HELLO_RESUME_EXTENSIONS,
    // An extension header that the segment boundary splits
    TLS_HELLO_RESUME_EXTENSION_HEADER,
    // The supported_versions list of a ClientHello, or the selected_version of a ServerHello
    TLS_HELLO_RESUME_SUPPORTED_VERSIONS,
    // The group of a ServerHello key_share that the segment boundary splits, then the extension walk
    TLS_HELLO_RESUME_KEY_SHARE_GROUP,
} tls_hello_resume_mode_t;

// Where a ClientHello or ServerHello parse resumes in the next segment. Offsets count bytes from the start of that
// segment.
typedef struct {
    // EXTENSIONS and KEY_SHARE_GROUP: bytes before the next extension header
    __u32 skip;
    // Bytes before the end of the extensions
    __u32 remaining;
    // SUPPORTED_VERSIONS: bytes before the end of the list, or of the extension if the list length is unread. For a
    // ServerHello, bytes before the end of the selected_version.
    __u32 versions_end;
    __u8 mode;
    // EXTENSION_HEADER: the bytes of the header before the boundary. KEY_SHARE_GROUP: the bytes of the group before the
    // boundary (0 or 1).
    __u8 header_length;
    __u8 header[3];
    // SUPPORTED_VERSIONS: the parse state of the list, and the versions read before the boundary
    __u8 versions_need_length;
    __u8 versions_read;
    __u8 versions_has_carry;
    // The first byte of a version that the boundary splits
    __u8 versions_carry;
    __u8 offered_versions;
    // The hello is a ServerHello
    __u8 server_hello;
    // ClientHello: supported_versions was parsed and published, and the walk goes on only for supported_groups
    __u8 groups_only;
    // ServerHello: the key_share group, read in the first or a continued segment, published when the parse ends
    __u16 key_exchange_group;
    // ServerHello: the cipher suite, which tells when the parse ends whether the tags entry still holds this handshake's
    __u16 cipher_suite;
    // ClientHello: a supported_groups extension was found, whether or not its list could be read
    __u8 groups_seen;
    // ServerHello: its first segment published its cipher suite, so the continuation publishes its group and version.
    // Clear for a later ServerHello of the same handshake (same cipher suite), which can't replace the tags of an
    // accepted one.
    __u8 publish;
    __u8 _pad[2];
} tls_hello_resume_t;

// Where the walk of a TLS 1.0 to 1.2 server flight from the end of the ServerHello to the ServerKeyExchange stands
typedef struct {
    // The bytes read so far of a record header, in the low bits
    __u64 rec_acc;
    // Bytes walked since the end of the ServerHello
    __u32 walked;
    // Bytes left in the current record, or 0 at a record header
    __u32 record_remaining;
    // SKIP: bytes left in the handshake message being skipped
    __u32 msg_remaining;
    // The bytes read so far of a handshake header or ServerKeyExchange prefix, in the low bits
    __u32 hs_acc;
    // A tls_flight_phase_t
    __u8 phase;
    __u8 hs_read;
    __u8 rec_read;
    // A tls_key_exchange_t
    __u8 key_exchange;
} tls_flight_progress_t;

typedef enum {
    // A ClientHello or ServerHello (see tls_hello_resume_t.server_hello)
    TLS_CONTINUATION_HELLO,
    TLS_CONTINUATION_SERVER_FLIGHT,
} tls_continuation_kind_t;

// A TLS handshake whose parse continues in a later segment, keyed by the normalized tuple: a ClientHello or
// ServerHello, or the server flight of a TLS 1.0 to 1.2 handshake up to its ServerKeyExchange. A connection needs one
// at a time: the server speaks only after the whole ClientHello, a ServerHello replaces a pending ClientHello, and
// the flight walk starts after a whole ServerHello.
typedef struct {
    // When the parse started, in bpf_ktime_get_ns time, so that the map cleaner can remove parses that never end
    __u64 started;
    // HELLO: sequence number of the next segment from the hello's sender. SERVER_FLIGHT: sequence number of the
    // next byte to walk.
    __u32 expected_seq;
    // Source port of the segments to parse, to ignore those of the other side
    __u16 sport;
    __u16 segments;
    // HELLO: sequence numbers of the start and end of the hello's first segment. A copy of the hello's segments
    // starts between start_seq and expected_seq.
    __u32 start_seq;
    __u32 first_end_seq;
    // A tls_continuation_kind_t
    __u8 kind;
    __u8 _pad[7];
    union {
        tls_hello_resume_t resume;
        tls_flight_progress_t flight;
    };
} tls_handshake_continuation_t;

// How many QUIC long-header datagrams each side of a UDP flow has had copied to userspace. Counting the sides apart
// keeps client retransmits from using up the datagrams the ServerHello needs. Userspace sets both counts to
// QUIC_FLOW_DONE once it has parsed the handshake, and expires entries by updated.
typedef struct {
    __u64 updated;
    __u32 client_count;
    __u32 server_count;
    __u8 client_flipped; // the flipped value of the client's packets
    __u8 _pad[7];
} quic_flow_budget_t;

// A QUIC long-header datagram sent to userspace. The packet bytes from offset 0 up to len follow it in the same
// perf sample.
typedef struct {
    conn_tuple_t tup; // normalized, with pid and netns zeroed: the tls_enhanced_tags key
    __u32 off; // where the UDP payload starts
    __u32 len;
    __u8 flipped; // the packet's source is the tuple's destination
    __u8 client; // the packet's source is the side whose Initial started the flow
    __u8 _pad[6];
} quic_initial_event_t;

// Host-wide limit on how many new QUIC flows per second are copied
typedef struct {
    __u64 window_start;
    __u32 new_flows;
    __u32 _pad;
} quic_rate_limit_t;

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
    // The client_random of the handshake that tls_tags come from
    __u32 tls_client_random;
    // ssl_cert_info key of the certificate this process sent, 0 if none
    __u64 cert_id;
    // ssl_cert_info key of the certificate this process received, 0 if none
    __u64 peer_cert_id;
} conn_stats_ts_t;

// Connection flags
typedef enum {
    CONN_L_INIT = 1 << 0, // initial/first message sent
    CONN_R_INIT = 1 << 1, // reply received for initial message from remote
    CONN_ASSURED = 1 << 2 // "3-way handshake" complete, i.e. response to initial reply sent
} conn_flags_t;

// Per-connection TCP event counters. Keyed by zero-PID conn_tuple_t (like tcp_retransmits)
// because tcp_enter_loss, tcp_enter_recovery, and tcp_send_probe0 all fire from kernel
// timer/softirq context without a reliable userspace PID.
// Stored in a separate BPF map for active-connection polling; also embedded
// in tcp_stats_t so closed connections carry the final values.
typedef struct {
    __u32 rto_count;
    __u32 recovery_count;
    __u32 probe0_count;
} tcp_event_stats_t;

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
    __u8 _pad[3]; // explicit padding to maintain 4-byte alignment

    // Explicit padding to make tcp_stats_t a multiple of 8 bytes (48 total).
    // Without this, conn_stats_ts_t (which starts with uint64 sent_bytes)
    // would be at offset 92 in conn_t — not 8-byte aligned — causing
    // different struct layouts on x86_64 vs ARM64.
    __u32 _pad2;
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
    __u64 tls_alert_before_server_hello;
    __u64 tls_alert_after_server_hello;
    __u64 tls_hello_continued;
    __u64 tls_ske_parsed;
    __u64 tls_ske_absent;
    __u64 tls_ske_truncated;
    __u64 tls_ske_limit;
    __u64 tls_ske_malformed;
    __u64 tls_server_flight_continued;
    __u64 tls_continuation_insert_failed;
    __u64 tls_cert_info_update_failed;
    __u64 tls_cert_handshake_update_failed;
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
