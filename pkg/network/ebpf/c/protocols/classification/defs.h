#ifndef __PROTOCOL_CLASSIFICATION_DEFS_H
#define __PROTOCOL_CLASSIFICATION_DEFS_H

#include "ktypes.h"
#include "compiler.h"
#include "bpf_helpers_custom.h"

#include "protocols/amqp/defs.h"
#include "protocols/http/classification-defs.h"
#include "protocols/http2/defs.h"
#include "protocols/mongo/defs.h"
#include "protocols/mysql/defs.h"
#include "protocols/redis/defs.h"
#include "protocols/sql/defs.h"

// Represents the max buffer size required to classify protocols .
// We need to round it to be multiplication of 16 since we are reading blocks of 16 bytes in read_into_buffer_skb_all_kernels.
// ATM, it is HTTP2_MARKER_SIZE + 8 bytes for padding,
#define CLASSIFICATION_MAX_BUFFER (HTTP2_MARKER_SIZE)

// The maximum number of protocols per stack layer
#define MAX_ENTRIES_PER_LAYER 255

#define LAYER_API_BIT         (1 << 13)
#define LAYER_APPLICATION_BIT (1 << 14)
#define LAYER_ENCRYPTION_BIT  (1 << 15)

#define LAYER_API_MAX         (LAYER_API_BIT + MAX_ENTRIES_PER_LAYER)
#define LAYER_APPLICATION_MAX (LAYER_APPLICATION_BIT + MAX_ENTRIES_PER_LAYER)
#define LAYER_ENCRYPTION_MAX  (LAYER_ENCRYPTION_BIT + MAX_ENTRIES_PER_LAYER)

#define FLAG_FULLY_CLASSIFIED       1 << 0
#define FLAG_USM_ENABLED            1 << 1
#define FLAG_NPM_ENABLED            1 << 2
#define FLAG_TCP_CLOSE_DELETION     1 << 3
#define FLAG_SOCKET_FILTER_DELETION 1 << 4
#define FLAG_SERVER_SIDE            1 << 5
#define FLAG_CLIENT_SIDE            1 << 6
// A TLS ClientHello, ServerHello, or TLS 1.2 server flight is parsed across segments (see tls_handshake_continuation)
#define FLAG_TLS_CONTINUATION 1 << 7

// The enum below represents all different protocols we're able to
// classify. Entries are segmented such that it is possible to infer the
// protocol layer from its value. A `protocol_t` value can be represented by
// 16-bits which are encoded like the following:
//
// * Bits 0-7   : Represent the protocol number within a given layer
// * Bits 8-12  : Unused
// * Bits 13-15 : Designates the protocol layer
typedef enum {
    PROTOCOL_UNKNOWN = 0,

    __LAYER_API_MIN = LAYER_API_BIT,
    // Add API protocols here (eg. gRPC)
    PROTOCOL_GRPC,
    __LAYER_API_MAX = LAYER_API_MAX,

    __LAYER_APPLICATION_MIN = LAYER_APPLICATION_BIT,
    //  Add application protocols below (eg. HTTP)
    PROTOCOL_HTTP,
    PROTOCOL_HTTP2,
    PROTOCOL_KAFKA,
    PROTOCOL_MONGO,
    PROTOCOL_POSTGRES,
    PROTOCOL_AMQP,
    PROTOCOL_REDIS,
    PROTOCOL_MYSQL,
    __LAYER_APPLICATION_MAX = LAYER_APPLICATION_MAX,

    __LAYER_ENCRYPTION_MIN = LAYER_ENCRYPTION_BIT,
    //  Add encryption protocols below (eg. TLS)
    PROTOCOL_TLS,
    __LAYER_ENCRYPTION_MAX = LAYER_ENCRYPTION_MAX,
} __attribute__ ((packed)) protocol_t;

// This enum represents all existing protocol layers
//
// Each `protocol_t` entry is implicitly associated to a single
// `protocol_layer_t` value (see notes above).
//
// In order to determine which `protocol_layer_t` a `protocol_t` belongs to,
// users can call `get_protocol_layer`
typedef enum {
    LAYER_UNKNOWN,
    LAYER_API,
    LAYER_APPLICATION,
    LAYER_ENCRYPTION,
} __attribute__ ((packed)) protocol_layer_t;

typedef struct {
    __u8 layer_api;
    __u8 layer_application;
    __u8 layer_encryption;
    __u8 flags;
} protocol_stack_t;

// This wrapper type is being added so we can associate an update timestamp to
// each `protocol_stack_t` value.
//
// This timestamp acts as a heartbeat and it is used only in userspace to detect stale
// entries in the `connection_protocol` map which is currently leaking in some scenarios.
//
// Why create a wrapper type?
//
// `protocol_stack_t` is embedded in the `conn_stats_t` type, which is used
// across the whole NPM kernel code. If we added the 64-bit timestamp field
// directly to `protocol_stack_t`, we would go from 4 bytes to 12 bytes, which
// bloats the eBPF stack size of some NPM probes. Using the wrapper type
// prevents that, because we pretty much only store the wrapper type in the
// connection_protocol map, but elsewhere in the code we're still using
// protocol_stack_t, so this is change is "transparent" to most of the code.
typedef struct {
    __u64 updated;
    protocol_stack_t stack;
    // Packets left in which the socket filter still looks for a TLS handshake after a plaintext exchange that may
    // be followed by one (an HTTP CONNECT, a MySQL server greeting). It uses the struct's padding, so the map value
    // size doesn't change; it lives here rather than in protocol_stack_t so conn_stats_t doesn't grow.
    __u8 tls_upgrade_budget;
    // TLS_SIDE_* bits of the sides whose ChangeCipherSpec and application data records the TLS server program has
    // nothing left to learn from, so the socket filter stops sending it those, and TLS_CLASSIFICATION_DONE once the
    // socket filter can skip the connection. Also in the padding.
    __u8 tls_encrypted_sides;
    // While FLAG_TLS_CONTINUATION is set: the TLS_SIDE_* bit of the side whose segments continue the parse, and above
    // it the classification_progs index of the program that resumes it (see tls_continuation_route). The entry program
    // skips the other side's segments and tail calls that program directly. 0 otherwise. Also in the padding.
    __u8 tls_continuation;
} protocol_stack_wrapper_t;

// The tls_continuation of a protocol_stack_wrapper_t holds the TLS_SIDE_* bit of the side that sends a continued
// handshake in its low bits, and the program that resumes its parse from TLS_CONTINUATION_PROG_SHIFT up.
#define TLS_CONTINUATION_PROG_SHIFT 2
#define tls_continuation_route(sender, prog) ((__u8)((sender) | ((prog) << TLS_CONTINUATION_PROG_SHIFT)))

// The number of packets after the plaintext exchange in which a TLS handshake is still looked for. The socket filter
// can see each packet once per interface it crosses (for example a veth and its bridge), and a MySQL client sends an
// SSL request before its ClientHello, so this leaves room for a few duplicates.
#define TLS_UPGRADE_BUDGET 8

typedef enum {
    CLASSIFICATION_PROG_UNKNOWN = 0,
    __PROG_APPLICATION,
    // Application classification programs go here
    CLASSIFICATION_QUEUES_PROG,
    CLASSIFICATION_DBS_PROG,
    __PROG_API,
    // API classification programs go here. The application-layer programs skip this layer
    // (see application_layer_next_program), which is only correct while gRPC is the sole entry.
    CLASSIFICATION_GRPC_PROG,
    __PROG_ENCRYPTION,
    // Encryption classification programs go here
    CLASSIFICATION_PROG_MAX,
} classification_prog_t;

_Static_assert(__PROG_ENCRYPTION - __PROG_API == 2,
               "application_layer_next_program skips the API layer, which is only correct while gRPC is its sole program");

// The TLS and QUIC programs share classification_progs with the routed programs, in the slots of the layer markers
// and in the slots after the last routed program, which routing never tail-calls.
typedef enum {
    CLASSIFICATION_TLS_CLIENT_PROG = CLASSIFICATION_PROG_UNKNOWN,
    CLASSIFICATION_TLS_SERVER_PROG = __PROG_APPLICATION,
    CLASSIFICATION_TLS_HELLO_CONTINUATION_PROG = __PROG_API,
    CLASSIFICATION_QUIC_PROG = __PROG_ENCRYPTION,
    // Routing stops at CLASSIFICATION_PROG_MAX without tail calling it, or anything after it.
    CLASSIFICATION_TLS_SERVER_FLIGHT_PROG = CLASSIFICATION_PROG_MAX,
    CLASSIFICATION_TLS_SERVER_HELLO_CONTINUATION_PROG,
    CLASSIFICATION_TLS_PROG_MAX,
} classification_tls_prog_t;

// The number of entries of classification_progs
#define CLASSIFICATION_PROGS_SIZE CLASSIFICATION_TLS_PROG_MAX

_Static_assert((CLASSIFICATION_TLS_PROG_MAX << TLS_CONTINUATION_PROG_SHIFT) <= 0xff,
               "the tls_continuation of a protocol_stack_wrapper_t must hold the index of a continuation program");

typedef enum {
    DISPATCHER_KAFKA_PROG = 0,
    // Add before this value.
    DISPATCHER_PROG_MAX,
} dispatcher_prog_t;

typedef enum {
    PROG_UNKNOWN = 0,
    PROG_HTTP,
    PROG_HTTP_TERMINATION,
    PROG_HTTP2_HANDLE_FIRST_FRAME,
    PROG_HTTP2_FRAME_FILTER,
    PROG_HTTP2_HEADERS_PARSER,
    PROG_HTTP2_DYNAMIC_TABLE_CLEANER,
    PROG_HTTP2_EOS_PARSER,
    PROG_HTTP2_TERMINATION,
    PROG_KAFKA,
    PROG_KAFKA_FETCH_RESPONSE_PARTITION_PARSER_V0,
    PROG_KAFKA_FETCH_RESPONSE_PARTITION_PARSER_V12,
    PROG_KAFKA_FETCH_RESPONSE_RECORD_BATCH_PARSER_V0,
    PROG_KAFKA_FETCH_RESPONSE_RECORD_BATCH_PARSER_V12,
    PROG_KAFKA_PRODUCE_RESPONSE_PARTITION_PARSER_V0,
    PROG_KAFKA_PRODUCE_RESPONSE_PARTITION_PARSER_V9,
    PROG_KAFKA_TERMINATION,
    PROG_GRPC,
    PROG_POSTGRES,
    PROG_POSTGRES_HANDLE_RESPONSE,
    PROG_POSTGRES_PROCESS_PARSE_MESSAGE,
    PROG_POSTGRES_TERMINATION,
    PROG_REDIS,
    PROG_REDIS_TERMINATION,
    // Add before this value.
    PROG_MAX,
} protocol_prog_t;

#endif
