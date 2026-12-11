#ifndef __TLS_CERTS_TYPES_H
#define __TLS_CERTS_TYPES_H

// macros to split pid_tgid to pid and tgid
#define PID_FROM(pid_tgid) ((__u32) pid_tgid)
#define TGID_FROM(pid_tgid) ((__u32) (pid_tgid >> 32))

#ifndef TEST_BUILD_NO_EBPF

#include "ktypes.h"

#else

#include <stdbool.h>

typedef unsigned char __u8;
typedef unsigned short __u16;
typedef int __s32;
typedef unsigned int __u32;
typedef long long unsigned int __u64;

#endif


typedef __u32 cert_id_t;

// RFC 5280 states that serial numbers can't be longer than 20 bytes
#define MAX_SERIAL_LEN 20
// technically alt names can be longer than this, but common names are limited to 64
#define DOMAIN_LEN 64

// UTC time length including Z for zulu:
// YYMMDDhhmmssZ
#define UTC_ZONE_LEN 13
// UTC time without the Z at the end
#define UTC_ZONELESS_LEN 12
typedef struct {
    __u8 not_before[UTC_ZONELESS_LEN];
    __u8 not_after[UTC_ZONELESS_LEN];
} cert_validity_t;

typedef struct {
    __u8 len;
    __u8 data[MAX_SERIAL_LEN];
} cert_serial_t;

typedef struct {
    __u8 len;
    __u8 data[DOMAIN_LEN];
} cert_domain_t;


// DER-encoded OID contents (without tag and length). Longer OIDs are not captured.
#define MAX_OID_LEN 15
typedef struct {
    __u8 len;
    __u8 data[MAX_OID_LEN];
} cert_oid_t;

// Key and signature algorithms of a certificate, as raw OIDs. Userspace maps them to names.
typedef struct {
    // SubjectPublicKeyInfo algorithm
    cert_oid_t key_algorithm;
    // SubjectPublicKeyInfo parameters, when they are an OID (the named curve for EC keys)
    cert_oid_t key_params;
    // signature algorithm of the certificate (TBSCertificate.signature)
    cert_oid_t signature_algorithm;
    // RSA modulus size in bits, 0 for other key types
    __u16 key_bits;
} cert_algs_t;

typedef struct {
    cert_id_t cert_id;

    cert_serial_t serial;
    cert_domain_t domain;
    cert_validity_t validity;
    cert_algs_t algs;
    bool is_ca;
} cert_t;

typedef struct {
    __u64 timestamp;

    cert_serial_t serial;
    cert_domain_t domain;
    cert_validity_t validity;
    cert_algs_t algs;
    // algorithms of the issuing CA, the first CA certificate sent after the leaf.
    // ca_algs.key_algorithm.len is 0 when no CA was seen.
    cert_algs_t ca_algs;
} cert_item_t;

typedef struct {
    cert_item_t cert_item;
    cert_id_t cert_id;
} ssl_handshake_state_t;

// per-CPU scratch space for parsing, since these structs don't fit on the eBPF stack
typedef struct {
    cert_t cert;
    ssl_handshake_state_t state;
} ssl_cert_scratch_t;

typedef struct {
    __u8 **out;
    // i2d_X509 has two behaviors:
    // 1. if *out is NULL, it will allocate a new buffer for the output
    // 2. if *out is not NULL, it will use the buffer pointed to by *out, AND overwrite the pointer so
    //    that it points past the end of what it wrote
    // out_deref stores *out so we can handle these cases
    __u8 *out_deref;
} i2d_X509_args_t;


#endif //__TLS_CERTS_TYPES_H
