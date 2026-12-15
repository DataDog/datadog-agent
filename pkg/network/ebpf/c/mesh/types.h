#ifndef __MESH_TYPES_H
#define __MESH_TYPES_H

#include "ktypes.h"
#include "conn_tuple.h"

#define MESH_MAX_PAYLOAD 16384
#define MESH_PLAINTEXT_CAP 1024
// Leg 1 responses only need an HTTP/1.1 status line or HTTP/2 frame headers and
// HEADERS blocks; bodies are not used.
#define MESH_PLAINTEXT_RESPONSE_CAP 1024
#define MESH_HBONE_PORT 15008
#define MESH_ENVOY_CAPTURE_PORT 15001

// Ringbuf bucket sizes (compile-time constants for BPF verifier bounds).
#define MESH_BUCKET_SMALL  256
#define MESH_BUCKET_MEDIUM 1024
#define MESH_BUCKET_LARGE  4096
#define MESH_BUCKET_MAX    MESH_MAX_PAYLOAD

typedef enum {
    MESH_EVENT_DATA  = 1,
    MESH_EVENT_BIND  = 2,
    MESH_EVENT_CLOSE = 3,
} mesh_event_type_t;

typedef enum {
    MESH_PROXY_NONE    = 0,
    MESH_PROXY_ENVOY   = 1,
    MESH_PROXY_ZTUNNEL = 2,
} mesh_proxy_type_t;

typedef enum {
    MESH_DIR_TX = 1, // SSL_write / EVP_AEAD_CTX_seal(_scatter)
    MESH_DIR_RX = 2, // SSL_read  / EVP_AEAD_CTX_open
} mesh_dir_t;

typedef enum {
    MESH_FLAG_TUPLE_BOUND  = 1 << 0,
    MESH_FLAG_TRUNCATED    = 1 << 1,
    MESH_FLAG_CLOSE_NOTIFY = 1 << 2,
    MESH_FLAG_PLAINTEXT    = 1 << 3,
    MESH_FLAG_SOCK_CLOSE   = 1 << 4,
    // Plaintext Leg 1 response Envoy writes back on its sidecar capture listener.
    MESH_FLAG_PLAINTEXT_RESPONSE = 1 << 5,
} mesh_event_flags_t;

typedef enum {
    MESH_ENVOY_FUNC_HANDSHAKE = 1,
    MESH_ENVOY_FUNC_READ      = 2,
    MESH_ENVOY_FUNC_WRITE     = 3,
} mesh_envoy_func_t;

typedef enum {
    MESH_STAT_EVENTS_EMITTED      = 0,
    MESH_STAT_EVENTS_DROPPED      = 1,
    MESH_STAT_BIND_EVENTS_EMITTED = 2,
    MESH_STAT_CLOSE_EVENTS        = 3,
    MESH_STAT_ENVOY_READ          = 4,
    MESH_STAT_ENVOY_WRITE         = 5,
    MESH_STAT_ENVOY_BOUND         = 6,
    MESH_STAT_ENVOY_UNBOUND       = 7,
    MESH_STAT_ZTUNNEL_SEAL        = 8,
    MESH_STAT_ZTUNNEL_SCATTER     = 9,
    MESH_STAT_ZTUNNEL_OPEN        = 10,
    MESH_STAT_ZTUNNEL_BOUND       = 11,
    MESH_STAT_ZTUNNEL_UNBOUND     = 12,
    MESH_STAT_TX_FP_MATCHED       = 13,
    MESH_STAT_RX_FP_MATCHED       = 14,
    MESH_STAT_TRUNCATED           = 15,
    MESH_STAT_HANDLE_REBIND       = 16,
    MESH_STAT_SOCK_CLOSE_UNBIND   = 17,
    MESH_STAT_SOCK_CLOSE_UNINDEXED = 18,
    MESH_STAT_MAX                 = 19,
} mesh_stat_idx_t;

// Naturally 8-byte aligned header (88 bytes) preceding payload in ringbuf events.
typedef struct {
    __u64 ts_ns;
    conn_tuple_t tuple;
    __u64 handle_ptr;
    __u32 pid;
    __u32 tid;
    __u32 len;
    __u8 event_type;
    __u8 proxy_type;
    __u8 dir;
    __u8 flags;
    __u8 ad[5];
    __u8 _pad[3];
} mesh_event_hdr_t;

typedef struct {
    __u64 handle_ptr;
    __u32 tgid;
    __u32 _pad;
} mesh_handle_key_t;

// Reverse index for mesh_handle_tuples: socket tuple (pid zeroed) + slot -> handle.
// Slot is MESH_SLOT_ENVOY or the ztunnel direction (MESH_DIR_TX / MESH_DIR_RX).
typedef struct {
    conn_tuple_t tuple;
    __u8 slot;
    __u8 _pad[7];
} mesh_sock_handle_key_t;

// The handle bound on a socket, plus the struct sock* so a late tcp_close on a dead
// socket cannot unbind a newer socket that has the same tuple.
typedef struct {
    mesh_handle_key_t hk;
    __u64 sk;
} mesh_sock_handle_t;

#define MESH_SLOT_ENVOY 0

typedef struct {
    __u8 bytes[16]; // TLS 1.3 record header ad[0..5] || ciphertext[0..11]
} mesh_fp_key_t;

typedef struct {
    conn_tuple_t tuple;
    __u64 sk;
} mesh_rx_fp_val_t;

typedef struct {
    __u64 ssl_ptr;
    __u64 buf_ptr;
    __u64 bound_sk; // socket already bound during this call
    __u32 func;
    __u32 _pad;
} mesh_envoy_call_t;

typedef struct {
    __u64 ctx_ptr;
    __u64 out_ptr;
    __u64 out_len_ptr;
    __u8 ad[5];
    __u8 valid_ad;
    __u8 _pad[2];
} mesh_aead_open_call_t;

typedef struct {
    __u64 ctx_ptr;
    __u64 out_ptr;
    __u8 ad[5];
    __u8 valid_ad;
    __u8 _pad[2];
} mesh_aead_seal_call_t;

typedef struct {
    conn_tuple_t tuple;
    __u64 sk;
    __u64 buf0;
    __u64 len0;
    __u64 buf1;
    __u64 len1;
    __u8 valid;
    __u8 proxy_type;
    __u8 _pad[6];
} mesh_tcp_recv_call_t;

#endif // __MESH_TYPES_H
