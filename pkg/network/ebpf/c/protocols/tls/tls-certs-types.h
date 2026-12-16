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


typedef __u64 cert_id_t;
// In a connection's cert slot: a handshake decided the slot, but its leaf couldn't be parsed.
// Userspace reads it as no certificate; unlike 0, a later flight on the SSL can't fill it.
#define CERT_ID_NONE 0xffffffffffffffffULL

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
    // hash algorithm of an RSASSA-PSS signature, empty for other signatures or unparseable parameters
    cert_oid_t signature_hash;
    // RSA modulus size in bits, 0 for other key types
    __u16 key_bits;
} cert_algs_t;

// keyIdentifier of the AuthorityKeyIdentifier extension. Longer identifiers are not captured.
#define KEY_ID_LEN 20
typedef struct {
    __u8 len;
    __u8 data[KEY_ID_LEN];
} cert_key_id_t;

// a span of certificate DER in user memory
typedef struct {
    __u8 *buf;
    __u8 *end;
} data_t;

// values of the extensions the parser reads, found while walking the extension list
typedef struct {
    data_t key_usage;
    data_t alt_name;
    data_t basic_constraints;
    data_t authority_key_id;
} cert_extensions_t;

typedef enum {
    // no basicConstraints or keyUsage extension, such as in v1 certificates
    CERT_CA_UNKNOWN = 0,
    CERT_CA_YES,
    CERT_CA_NO,
} cert_ca_status_t;

typedef struct {
    cert_id_t cert_id;

    cert_serial_t serial;
    cert_domain_t domain;
    cert_validity_t validity;
    cert_algs_t algs;
    cert_key_id_t aki;
    // the AKI has a key identifier that couldn't be captured (malformed, or longer than KEY_ID_LEN)
    __u8 aki_uncaptured;
    __u8 ca_status;

    // Parser scratch. Kept here rather than on the stack because cert_t lives in a map in eBPF,
    // where the verifier doesn't track the values, so walks over different extension lists can
    // share verifier states.
    cert_extensions_t exts;
} cert_t;

// number of certificates after the leaf whose algorithms are kept
#define MAX_CHAIN_CAS 3

// A certificate flight, as sent on the wire: the leaf followed by its chain.
// It doesn't say which side of the connection sent it; the connection slot does.
typedef struct {
    // in ssl_cert_info, when the flight was published; in the handshake state, its last activity
    __u64 timestamp;

    cert_serial_t serial;
    cert_domain_t domain;
    cert_validity_t validity;
    cert_algs_t algs;
    // AKI of the leaf
    cert_key_id_t aki;
    // AKI of the last certificate sent that has one, the leaf's when no chain was sent
    cert_key_id_t top_aki;
    // algorithms of the first certificates after the leaf, in wire order.
    // An entry with an empty key_algorithm could not be parsed.
    cert_algs_t ca_algs[MAX_CHAIN_CAS];
    // number of certificates sent after the leaf, which can exceed MAX_CHAIN_CAS.
    // Last, so that no padding hole precedes ca_algs.
    __u8 chain_depth;
} cert_item_t;

typedef enum {
    // a certificate this process sent
    CERT_SIDE_LOCAL = 0,
    // a certificate this process received
    CERT_SIDE_PEER,
} cert_side_t;

// An SSL's address is only unique within a process: forked workers can hold SSLs at the same
// address, so the key includes the TGID. Threads of one process share the SSL.
typedef struct {
    __u64 ssl_ctx;
    __u32 tgid;
    __u32 side;
} ssl_handshake_key_t;

typedef struct {
    cert_item_t cert_item;
    // 0 when the leaf couldn't be parsed; the flight is then never published
    cert_id_t cert_id;
    // the flight is in ssl_cert_info, as of its last certificate
    __u8 published;
    // a connection points at the flight
    __u8 reported;
    // the flight replaced an earlier one on the same SSL, so it isn't a new handshake
    __u8 successor;
    // the leaf's write on arrival created the ssl_cert_info entry, so the flight's publish may
    // replace it even for a successor
    __u8 stored;
    __u8 _pad[4];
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
