#ifndef __TLS_CERTS_PARSER_H
#define __TLS_CERTS_PARSER_H


#include "tls-certs-types.h"
#ifndef TEST_BUILD_NO_EBPF

#include "ktypes.h"

// there are enough places where log_bail is called that enabling it causes verifier trouble
#define log_bail()

#else

#include <stdio.h>
#include <stdbool.h>
#include <string.h>
#include <sys/types.h>

#define log_debug(format, ...) printf(format "\n", ##__VA_ARGS__)
#ifndef log_bail
#define log_bail() log_debug("certs parser bailed in func %s line %d\n", __func__, __LINE__)
#endif
#define bpf_memcmp(a, b, sz) memcmp(a, b, sz)
#define bpf_memcpy(a, b, sz) memcpy(a, b, sz)
#define bpf_memset(a, c, sz) memset(a, c, sz)
#define barrier_var(a)

static __always_inline long bpf_probe_read_user(void *dst, __u32 size, const void *unsafe_ptr) {
    memcpy(dst, unsafe_ptr, size);
    return 0;
}

#endif


static __always_inline __u32 data_size(data_t data) {
    return data.end - data.buf;
}
static __always_inline bool is_data_consumed(data_t data) {
    return data.buf >= data.end;
}

static __always_inline bool data_peek_impl(void *target, data_t *data, __u32 sizeof_target, __u32 size) {
    if (data->buf + size > data->end) {
        log_bail();
        return true;
    }
    // llvm will optimize out our bounds checks, failing the verifier, unless we use volatile
    volatile __u32 vol_size = size;
    __u32 checked_size = vol_size;
    if (checked_size > sizeof_target) {
        log_bail();
        return true;
    }

    int err = bpf_probe_read_user(target, checked_size, data->buf);
    if (err) {
        log_bail();
        return true;
    }

    return false;
}
static __always_inline bool data_read_impl(void *target, data_t *data, __u32 sizeof_target, __u32 size) {
    if (data_peek_impl(target, data, sizeof_target, size)) {
        log_bail();
        return true;
    }

    data->buf += size;
    return false;
}

#define data_peek(target, data, size) data_peek_impl((target), (data), sizeof(*target), size)
#define data_read(target, data, size) data_read_impl((target), (data), sizeof(*target), size)


static __always_inline __s32 read_elem_size(data_t *data) {
    // no need to consider sizes larger than 3 bytes, plus 1 byte for meta size
    __u8 size_buf[4] = {0};

    __u32 size_cap = data_size(*data);
    if (size_cap > sizeof(size_buf)) {
        size_cap = sizeof(size_buf);
    }
    if (data_peek(&size_buf, data, size_cap)) {
        log_bail();
        return -1;
    }
    data->buf++;

    __u8 meta_size = size_buf[0];
    if (meta_size < 128) {
        return meta_size;
    }

    // size >= 128 means we use "long form" length encoding
    meta_size -= 128;
    __u8 actual_size = meta_size + 1;
    if (actual_size > size_cap) {
        log_bail();
        return -1;
    }

    // this is a hand unrolled big endian decoding because the compiler couldn't figure out how
    __s32 retval = 0;
    __u8 *cursor = &size_buf[1];
    switch (meta_size) {
        case 3:
            retval <<= 8;
            retval += *cursor++;
            // passthrough
        case 2:
            retval <<= 8;
            retval += *cursor++;
            // passthrough
        case 1:
            retval <<= 8;
            retval += *cursor++;
            break;
        default:
            log_bail();
            return -1;
    }
    data->buf += meta_size;

    return retval;
}

#define BOOL_TYPE 0x01
#define INT_TYPE 0x02
#define BIT_STR_TYPE 0x03
#define OCTET_STR_TYPE 0x04
#define OBJECT_ID_TYPE 0x06
#define UTC_DATE_TYPE 0x17
#define SEQ_TYPE 0x30
#define CONTEXT_SPECIFIC_TYPE 0xa0

static __always_inline data_t expect_der_elem(data_t *data, __u8 expected_type) {
    __u8 actual_type = 0;
    data_t null_data = {0};
    if (data_read(&actual_type, data, 1)) {
        log_bail();
        return null_data;
    }
    if (expected_type != actual_type) {
        log_bail();
        return null_data;
    }

    __s32 size = read_elem_size(data);
    if (size < 0) {
        log_bail();
        return null_data;
    }

    data_t retval = { data->buf, data->buf + size };
    if (retval.end > data->end) {
        log_bail();
        return null_data;
    }
    data->buf = retval.end;

    return retval;
}


static __always_inline bool peek_type(data_t *data, __u8 *type) {
    if (is_data_consumed(*data)) {
        return true;
    }
    return data_peek(type, data, 1);
}

// The version is DEFAULT v1, so v1 certificates omit it
static __always_inline bool parse_cert_version(data_t *data) {
    __u8 next_type = 0;
    if (peek_type(data, &next_type)) {
        log_bail();
        return true;
    }
    if (next_type != (CONTEXT_SPECIFIC_TYPE | 0)) {
        return false;
    }

    data_t outer_version = expect_der_elem(data, CONTEXT_SPECIFIC_TYPE | 0);
    if (!outer_version.buf) {
        log_bail();
        return true;
    }
    data_t inner_version = expect_der_elem(&outer_version, INT_TYPE);
    if (!inner_version.buf) {
        log_bail();
        return true;
    }
    if (data_size(inner_version) != 1) {
        log_bail();
        return true;
    }
    __u8 version = 0;
    if (data_read(&version, &inner_version, 1)) {
        log_bail();
        return true;
    }

    // v1, v2 or v3
    if (version > 2) {
        log_bail();
        return true;
    }

    return false;
}



static __always_inline bool parse_cert_serial(data_t *data, cert_t *cert) {
    data_t serial_int = expect_der_elem(data, INT_TYPE);
    if (!serial_int.buf) {
        log_bail();
        return true;
    }

    __u32 size = data_size(serial_int);
    // a 20-octet serial with its high bit set takes a leading zero to stay positive
    if (size == MAX_SERIAL_LEN + 1) {
        __u8 lead = 0;
        if (data_read(&lead, &serial_int, 1) || lead != 0) {
            log_bail();
            return true;
        }
        size = MAX_SERIAL_LEN;
    }
    if (size > MAX_SERIAL_LEN) {
        log_bail();
        return true;
    }

    cert->serial.len = size;
    if (data_read(&cert->serial.data, &serial_int, size)) {
        log_bail();
        return true;
    }

    return false;
}

static __always_inline bool parse_cert_date(data_t *data, __u8 (*dst)[UTC_ZONELESS_LEN]) {
    data_t utc_data = expect_der_elem(data, UTC_DATE_TYPE);
    if (!utc_data.buf) {
        log_bail();
        return true;
    }

    if (data_size(utc_data) != UTC_ZONE_LEN) {
        log_bail();
        return true;
    }

    // read all of it except for the Z at the end
    if (data_read(dst, &utc_data, UTC_ZONELESS_LEN)) {
        log_bail();
        return true;
    }

    return false;
}

static __always_inline bool parse_cert_validity(data_t *data, cert_t *cert) {
    data_t validity_seq = expect_der_elem(data, SEQ_TYPE);
    if (!validity_seq.buf) {
        log_bail();
        return true;
    }

    if (parse_cert_date(&validity_seq, &cert->validity.not_before)) {
        log_bail();
        return true;
    }

    if (parse_cert_date(&validity_seq, &cert->validity.not_after)) {
        log_bail();
        return true;
    }

    return false;
}

// Reads an OBJECT IDENTIFIER into dst. OIDs longer than MAX_OID_LEN are skipped, leaving dst empty.
static __always_inline bool parse_oid(data_t *data, cert_oid_t *dst) {
    data_t oid = expect_der_elem(data, OBJECT_ID_TYPE);
    if (!oid.buf) {
        log_bail();
        return true;
    }

    __u32 size = data_size(oid);
    if (size == 0 || size > MAX_OID_LEN) {
        return false;
    }

    if (data_read(&dst->data, &oid, size)) {
        log_bail();
        return true;
    }
    dst->len = size;

    return false;
}

// Parses an AlgorithmIdentifier, capturing the algorithm OID and, if params is not NULL
// and the parameters are an OID, the parameters OID.
static __always_inline bool parse_alg_identifier(data_t *data, cert_oid_t *alg, cert_oid_t *params) {
    data_t alg_seq = expect_der_elem(data, SEQ_TYPE);
    if (!alg_seq.buf) {
        log_bail();
        return true;
    }

    if (parse_oid(&alg_seq, alg)) {
        log_bail();
        return true;
    }

    if (!params || is_data_consumed(alg_seq)) {
        return false;
    }

    __u8 next_type = 0;
    if (data_peek(&next_type, &alg_seq, 1)) {
        log_bail();
        return true;
    }
    if (next_type == OBJECT_ID_TYPE && parse_oid(&alg_seq, params)) {
        log_bail();
        return true;
    }

    return false;
}

// 1.3.14.3.2.26, the RSASSA-PSS default hash
#define SHA1_OID "\x2B\x0E\x03\x02\x1A"
#define SHA1_OID_LEN 5

static __always_inline bool is_rsa_pss_oid(cert_oid_t *oid);

// Parses TBSCertificate.signature. For RSASSA-PSS it also reads the hash algorithm from
// RSASSA-PSS-params ::= SEQUENCE { hashAlgorithm [0] AlgorithmIdentifier DEFAULT sha1, ... }.
// Unparseable parameters leave signature_hash empty rather than failing the certificate.
static __always_inline bool parse_signature_alg_identifier(data_t *data, cert_algs_t *algs) {
    data_t alg_seq = expect_der_elem(data, SEQ_TYPE);
    if (!alg_seq.buf) {
        log_bail();
        return true;
    }

    if (parse_oid(&alg_seq, &algs->signature_algorithm)) {
        log_bail();
        return true;
    }
    if (!is_rsa_pss_oid(&algs->signature_algorithm)) {
        return false;
    }

    __u8 next_type = 0;
    if (peek_type(&alg_seq, &next_type) || next_type != SEQ_TYPE) {
        return false;
    }
    data_t params = expect_der_elem(&alg_seq, SEQ_TYPE);
    if (!params.buf) {
        return false;
    }

    if (peek_type(&params, &next_type) || next_type != CONTEXT_SPECIFIC_TYPE) {
        algs->signature_hash.len = SHA1_OID_LEN;
        bpf_memcpy(algs->signature_hash.data, SHA1_OID, SHA1_OID_LEN);
        return false;
    }
    data_t hash_alg = expect_der_elem(&params, CONTEXT_SPECIFIC_TYPE);
    if (!hash_alg.buf) {
        return false;
    }
    if (parse_alg_identifier(&hash_alg, &algs->signature_hash, NULL)) {
        algs->signature_hash.len = 0;
    }

    return false;
}

// a 16384-bit modulus plus its leading zero byte
#define MAX_RSA_MODULUS_BYTES 2049

// Computes the RSA modulus size in bits from the subjectPublicKey BIT STRING,
// which holds RSAPublicKey ::= SEQUENCE { modulus INTEGER, publicExponent INTEGER }.
static __always_inline bool parse_rsa_key_bits(data_t key_bitstr, __u16 *bits) {
    __u8 unused_bits = 0;
    if (data_read(&unused_bits, &key_bitstr, 1) || unused_bits != 0) {
        log_bail();
        return true;
    }

    data_t rsa_seq = expect_der_elem(&key_bitstr, SEQ_TYPE);
    if (!rsa_seq.buf) {
        log_bail();
        return true;
    }
    data_t modulus = expect_der_elem(&rsa_seq, INT_TYPE);
    if (!modulus.buf) {
        log_bail();
        return true;
    }

    __u32 size = data_size(modulus);
    if (size < 2 || size > MAX_RSA_MODULUS_BYTES) {
        log_bail();
        return true;
    }

    __u8 head[2] = {0};
    if (data_peek(&head, &modulus, 2)) {
        log_bail();
        return true;
    }

    // a leading zero byte keeps the INTEGER positive and isn't part of the modulus
    __u8 top = head[0];
    if (top == 0) {
        top = head[1];
        size--;
    }
    if (top == 0) {
        log_bail();
        return true;
    }

    __u32 top_bits = 0;
    for (int i = 0; i < 8; i++) {
        if (top) {
            top_bits++;
            top >>= 1;
        }
    }

    *bits = (size - 1) * 8 + top_bits;
    return false;
}

// 1.2.840.113549.1.1, the PKCS #1 arc
#define PKCS1_ARC "\x2A\x86\x48\x86\xF7\x0D\x01\x01"
#define PKCS1_ARC_LEN 8
#define PKCS1_RSA_ENCRYPTION 1
#define PKCS1_RSASSA_PSS 10

static __always_inline bool is_rsa_pss_oid(cert_oid_t *oid) {
    if (oid->len != PKCS1_ARC_LEN + 1) {
        return false;
    }
    if (bpf_memcmp(PKCS1_ARC, oid->data, PKCS1_ARC_LEN)) {
        return false;
    }
    return oid->data[PKCS1_ARC_LEN] == PKCS1_RSASSA_PSS;
}

static __always_inline bool is_rsa_key_oid(cert_oid_t *oid) {
    if (oid->len != PKCS1_ARC_LEN + 1) {
        return false;
    }
    if (bpf_memcmp(PKCS1_ARC, oid->data, PKCS1_ARC_LEN)) {
        return false;
    }
    __u8 last = oid->data[PKCS1_ARC_LEN];
    return last == PKCS1_RSA_ENCRYPTION || last == PKCS1_RSASSA_PSS;
}

static __always_inline bool parse_subject_public_key_info(data_t *data, cert_algs_t *algs) {
    data_t spki_seq = expect_der_elem(data, SEQ_TYPE);
    if (!spki_seq.buf) {
        log_bail();
        return true;
    }

    if (parse_alg_identifier(&spki_seq, &algs->key_algorithm, &algs->key_params)) {
        log_bail();
        return true;
    }

    data_t key_bitstr = expect_der_elem(&spki_seq, BIT_STR_TYPE);
    if (!key_bitstr.buf) {
        log_bail();
        return true;
    }

    // an unparseable RSA key only loses the key size, not the rest of the cert
    if (is_rsa_key_oid(&algs->key_algorithm) && parse_rsa_key_bits(key_bitstr, &algs->key_bits)) {
        algs->key_bits = 0;
    }

    return false;
}

static __always_inline bool parse_key_usage(data_t *data, cert_t *cert) {
    data_t usage_bitstr = expect_der_elem(data, BIT_STR_TYPE);
    if (!usage_bitstr.buf) {
        log_bail();
        return true;
    }
    
    __u32 size = data_size(usage_bitstr);
    if (size < 2) {
        log_bail();
        return true;
    }

    __u8 extra_bits = 0;
    if (data_read(&extra_bits, &usage_bitstr, 1)) {
        log_bail();
        return true;
    }
    __u8 set_bits = (size - 1) * 8 - extra_bits;

    __u8 usage_bits = 0;
    if (data_read(&usage_bits, &usage_bitstr, 1)) {
        log_bail();
        return true;
    }

    // based off RFC 2459, section 4.2.1.3 -- Key Usage,
    // we know keyCertSign is bit #5, and it's MSB first
    const __u8 CA_BIT = 5;
    // bits are zero indexed, so we start from 7
    const __u8 CA_MASK = 1 << (7 - CA_BIT);
    bool cert_sign = set_bits > CA_BIT && (usage_bits & CA_MASK);
    // basicConstraints takes precedence when present
    if (cert->ca_status == CERT_CA_UNKNOWN) {
        cert->ca_status = cert_sign ? CERT_CA_YES : CERT_CA_NO;
    }

    return false;
}

// BasicConstraints ::= SEQUENCE { cA BOOLEAN DEFAULT FALSE, pathLenConstraint INTEGER OPTIONAL }
static __always_inline bool parse_basic_constraints(data_t *data, cert_t *cert) {
    data_t constraints_seq = expect_der_elem(data, SEQ_TYPE);
    if (!constraints_seq.buf) {
        log_bail();
        return true;
    }

    cert->ca_status = CERT_CA_NO;

    __u8 next_type = 0;
    if (peek_type(&constraints_seq, &next_type) || next_type != BOOL_TYPE) {
        return false;
    }
    data_t ca_bool = expect_der_elem(&constraints_seq, BOOL_TYPE);
    if (!ca_bool.buf || data_size(ca_bool) != 1) {
        log_bail();
        return true;
    }
    __u8 is_ca = 0;
    if (data_read(&is_ca, &ca_bool, 1)) {
        log_bail();
        return true;
    }
    if (is_ca) {
        cert->ca_status = CERT_CA_YES;
    }

    return false;
}

// AuthorityKeyIdentifier ::= SEQUENCE { keyIdentifier [0] IMPLICIT OCTET STRING OPTIONAL, ... }
static __always_inline bool parse_authority_key_id(data_t *data, cert_t *cert) {
    data_t aki_seq = expect_der_elem(data, SEQ_TYPE);
    if (!aki_seq.buf) {
        log_bail();
        return true;
    }

    // the key identifier is context specific primitive [0]
    const __u8 KEY_ID_TYPE = 0x80;
    __u8 next_type = 0;
    if (peek_type(&aki_seq, &next_type) || next_type != KEY_ID_TYPE) {
        return false;
    }
    data_t key_id = expect_der_elem(&aki_seq, KEY_ID_TYPE);
    if (!key_id.buf) {
        log_bail();
        return true;
    }

    __u32 size = data_size(key_id);
    if (size == 0 || size > KEY_ID_LEN) {
        cert->aki_uncaptured = 1;
        return false;
    }
    if (data_read(&cert->aki.data, &key_id, size)) {
        log_bail();
        return true;
    }
    cert->aki.len = size;

    return false;
}

static __always_inline bool parse_domain(data_t *data, cert_t *cert) {
    __u8 next_type = 0;
    if (data_peek(&next_type, data, 1)) {
        log_bail();
        return true;
    }

    data_t name = expect_der_elem(data, next_type);
    if (!name.buf) {
        log_bail();
        return true;
    }

    // this is context specific and thus not applicable elsewhere
    const __u8 DNS_NAME_TYPE = 0x82;
    if (next_type != DNS_NAME_TYPE) {
        return false;
    }

    __u8 domain_len = DOMAIN_LEN;
    __u32 size = data_size(name);
    if (size < DOMAIN_LEN) {
        domain_len = size;
    }

    cert->domain.len = domain_len;
    if (data_read(&cert->domain.data, &name, domain_len)) {
        log_bail();
        return true;
    }

    return false;
}



static __always_inline bool parse_alternative_names(data_t *data, cert_t *cert) {
    data_t alt_name_seq = expect_der_elem(data, SEQ_TYPE);
    if (!alt_name_seq.buf) {
        log_bail();
        return true;
    }

    for (int i = 0; i < 8; i++) {
        if (is_data_consumed(alt_name_seq)) {
            break;
        }

        if (parse_domain(&alt_name_seq, cert)) {
            log_bail();
            return true;
        }
        // if we found a domain, stop searching
        if (cert->domain.len) {
            break;
        }
    }

    return false;
}

#define SUBJECT_ALT_NAME_ID "\x55\x1D\x11"
#define KEY_USAGE_ID "\x55\x1D\x0F"
#define BASIC_CONSTRAINTS_ID "\x55\x1D\x13"
#define AUTHORITY_KEY_ID_ID "\x55\x1D\x23"

static __always_inline bool parse_single_extension(data_t *data, cert_extensions_t *exts) {
    data_t single_ext_seq = expect_der_elem(data, SEQ_TYPE);
    if (!single_ext_seq.buf) {
        log_bail();
        return true;
    }

    data_t obj_id = expect_der_elem(&single_ext_seq, OBJECT_ID_TYPE);
    if (!obj_id.buf) {
        log_bail();
        return true;
    }

    __u8 next_type = 0;
    if (data_peek(&next_type, &single_ext_seq, 1)) {
        log_bail();
        return true;
    }
    if (next_type == BOOL_TYPE) {
        // if they added the "critical" boolean, skip
        if (!expect_der_elem(&single_ext_seq, BOOL_TYPE).buf) {
            log_bail();
            return true;
        }
    }

    data_t extension_value = expect_der_elem(&single_ext_seq, OCTET_STR_TYPE);
    if (!extension_value.buf) {
        log_bail();
        return true;
    }

    // the IDs we care about are all length 3
    if (data_size(obj_id) != 3) {
        return false;
    }

    char obj_id_buf[3] = {0};
    if (data_read(&obj_id_buf, &obj_id, 3)) {
        log_bail();
        return true;
    }

    if (!bpf_memcmp(KEY_USAGE_ID, obj_id_buf, 3)) {
        exts->key_usage = extension_value;
    } else if (!bpf_memcmp(SUBJECT_ALT_NAME_ID, obj_id_buf, 3)) {
        exts->alt_name = extension_value;
    } else if (!bpf_memcmp(BASIC_CONSTRAINTS_ID, obj_id_buf, 3)) {
        exts->basic_constraints = extension_value;
    } else if (!bpf_memcmp(AUTHORITY_KEY_ID_ID, obj_id_buf, 3)) {
        exts->authority_key_id = extension_value;
    }

    return false;
}


#define MAX_CERT_EXTENSIONS 24

// Extensions are optional (v1 and v2 certificates have none). Extensions past
// MAX_CERT_EXTENSIONS are ignored rather than failing the certificate.
static __always_inline bool parse_cert_extensions(data_t *data, cert_t *cert) {
    __u8 next_type = 0;
    if (peek_type(data, &next_type) || next_type != (CONTEXT_SPECIFIC_TYPE | 3)) {
        return false;
    }

    data_t extensions = expect_der_elem(data, CONTEXT_SPECIFIC_TYPE | 3);
    if (!extensions.buf) {
        log_bail();
        return true;
    }

    data_t extensions_seq = expect_der_elem(&extensions, SEQ_TYPE);
    if (!extensions_seq.buf) {
        log_bail();
        return true;
    }

    cert_extensions_t *exts = &cert->exts;
    bpf_memset(exts, 0, sizeof(*exts));

    for (int i = 0; i < MAX_CERT_EXTENSIONS; i++) {
        if (is_data_consumed(extensions_seq)) {
            break;
        }
        if (parse_single_extension(&extensions_seq, exts)) {
            log_bail();
            return true;
        }
    }

    // read each value into a local first: the parsers advance it.
    // basicConstraints and the AKI are best-effort: a malformed one leaves its field unknown
    // rather than failing the certificate.
    data_t value = exts->basic_constraints;
    if (value.buf && parse_basic_constraints(&value, cert)) {
        cert->ca_status = CERT_CA_UNKNOWN;
    }

    value = exts->key_usage;
    if (value.buf && parse_key_usage(&value, cert)) {
        log_bail();
        return true;
    }

    value = exts->authority_key_id;
    if (value.buf && parse_authority_key_id(&value, cert)) {
        cert->aki.len = 0;
        cert->aki_uncaptured = 1;
    }

    value = exts->alt_name;
    if (value.buf && parse_alternative_names(&value, cert)) {
        log_bail();
        return true;
    }

    return false;
}

// issuerUniqueID [1] and subjectUniqueID [2] are IMPLICIT OPTIONAL and long deprecated
static __always_inline bool skip_unique_ids(data_t *data) {
    for (int i = 0; i < 2; i++) {
        __u8 next_type = 0;
        if (peek_type(data, &next_type)) {
            return false;
        }
        // primitive or constructed [1] or [2]
        __u8 tag = next_type & ~0x20;
        if (tag != 0x81 && tag != 0x82) {
            return false;
        }
        if (!expect_der_elem(data, next_type).buf) {
            log_bail();
            return true;
        }
    }
    return false;
}


static __always_inline bool parse_tbs_cert(data_t *data, cert_t *cert) {
    data_t tbs_cert_seq = expect_der_elem(data, SEQ_TYPE);
    if (!tbs_cert_seq.buf) {
        log_bail();
        return true;
    }

    if (parse_cert_version(&tbs_cert_seq)) {
        log_bail();
        return true;
    }

    if (parse_cert_serial(&tbs_cert_seq, cert)) {
        log_bail();
        return true;
    }

    if (parse_signature_alg_identifier(&tbs_cert_seq, &cert->algs)) {
        log_bail();
        return true;
    }
    // issuer -- also irrelevant
    if (!expect_der_elem(&tbs_cert_seq, SEQ_TYPE).buf) {
        log_bail();
        return true;
    }

    if (parse_cert_validity(&tbs_cert_seq, cert)) {
        log_bail();
        return true;
    }

    // subject -- also irrelevant
    if (!expect_der_elem(&tbs_cert_seq, SEQ_TYPE).buf) {
        log_bail();
        return true;
    }

    if (parse_subject_public_key_info(&tbs_cert_seq, &cert->algs)) {
        log_bail();
        return true;
    }

    if (skip_unique_ids(&tbs_cert_seq)) {
        log_bail();
        return true;
    }

    if (parse_cert_extensions(&tbs_cert_seq, cert)) {
        log_bail();
        return true;
    }
    
    return false;
}


#define SIG_CHUNKS 8
static __always_inline bool parse_signature(data_t *data, cert_t *cert) {
    // algorithm -- irrelevant, it repeats TBSCertificate.signature
    if (!expect_der_elem(data, SEQ_TYPE).buf) {
        log_bail();
        return true;
    }

    data_t sig_bitstr = expect_der_elem(data, BIT_STR_TYPE);
    if (!sig_bitstr.buf) {
        log_bail();
        return true;
    }
    // skip the first byte which indicates how many bits are missing
    sig_bitstr.buf++;

    // the signature is a source of random bits, so fold its start into a unique-enough ID
    __u64 chunks[SIG_CHUNKS] = {0};

    __u32 to_copy_bytes = data_size(sig_bitstr);
    if (to_copy_bytes > sizeof(chunks)) {
        to_copy_bytes = sizeof(chunks);
    }
    if (to_copy_bytes < sizeof(__u64)) {
        log_bail();
        return true;
    }

    if (data_read(&chunks, &sig_bitstr, to_copy_bytes)) {
        log_bail();
        return true;
    }

    // rotating each chunk keeps repeated chunks from cancelling out
    __u64 id = 0;
    for (int i = 0; i < SIG_CHUNKS; i++) {
        __u64 rot = i * 8;
        id ^= rot ? (chunks[i] << rot) | (chunks[i] >> (64 - rot)) : chunks[i];
    }
    // 0 and CERT_ID_NONE mean no certificate
    if (!id || id == CERT_ID_NONE) {
        id = 1;
    }

    cert->cert_id = id;

    return false;
}

static __always_inline bool parse_cert(data_t data, cert_t *cert) {
    data_t cert_seq = expect_der_elem(&data, SEQ_TYPE);
    if (!cert_seq.buf) {
        log_bail();
        return true;
    }

    if (parse_tbs_cert(&cert_seq, cert)) {
        log_bail();
        return true;
    }

    if (parse_signature(&cert_seq, cert)) {
        log_bail();
        return true;
    }

    return false;
}


#endif //__TLS_CERTS_PARSER_H

