#include <stdlib.h>
#include <stdio.h>
#include <errno.h>
#include <unistd.h>


#define TEST_BUILD_NO_EBPF

#include "../tls-certs-parser.h"


#define bail(format, ...) { printf(format "\n", ##__VA_ARGS__); exit(1); }


long read_file(char *path, char** buffer) {
    FILE *fp = fopen(path, "rb");
    if (!fp) {
        bail("failed to fopen '%s': %d", path, errno);
    }

    int err = fseek(fp, 0, SEEK_END);
    if (err) {
        bail("fseek SEEK_END error: %d", err);
    }

    long size = ftell(fp);
    if (size < 0) {
        bail("ftell error: %d", errno);
    }

    err = fseek(fp, 0, SEEK_SET);
    if (err) {
        bail("fseek SEEK_SET error: %d", err);
    }

    *buffer = calloc(size, 1);
    if (!*buffer) {
        bail("malloc failed");
    }

    int written = fread(*buffer, size, 1, fp);
    if (written != 1) {
        bail("fread failed for size %ld: %d", size, written);
    }

    fclose(fp);

    return size;
}

void hexdump(char *data, size_t size) {
    for (size_t i=0; i<size; i++) {
        if (i > 0 && i % 20 == 0) {
            printf("\n");
        }
        printf("%02x ", data[i]);
    }
    printf("\n");
}

bool memcmp_len(char *a_buf, size_t a_size, char *b_buf, size_t b_size) {
    if (a_size != b_size) {
        return false;
    }

    int cmp = memcmp(a_buf, b_buf, a_size);
    return cmp == 0;
}
bool matches_date(char *test_name, char *kind, char *expected, char *actual) {
    bool matches = !memcmp(expected, actual, CERT_DATE_LEN);
    if (!matches) {
        printf("[%s] mismatched %s, expected:\n", test_name, kind);
        printf("    %.*s\n", CERT_DATE_LEN, expected);
        printf("actual:\n");
        printf("    %.*s\n", CERT_DATE_LEN, actual);
    }

    return matches;
}

bool matches_oid(char *test_name, char *kind, cert_oid_t expected, cert_oid_t actual) {
    if (memcmp_len((char *)expected.data, expected.len, (char *)actual.data, actual.len)) {
        return true;
    }
    printf("[%s] mismatched %s oid.\n", test_name, kind);
    printf("expected: ");
    hexdump((char *)expected.data, expected.len);
    printf("  actual: ");
    hexdump((char *)actual.data, actual.len);
    return false;
}

bool check_memcmp_len(char *test_name, cert_t expected, cert_t actual) {
    bool passed = true;

    if (!memcmp_len((char *)expected.aki.data, expected.aki.len, (char *)actual.aki.data, actual.aki.len)) {
        passed = false;

        printf("[%s] mismatched aki.\n", test_name);
        printf("expected: ");
        hexdump((char *)expected.aki.data, expected.aki.len);
        printf("  actual: ");
        hexdump((char *)actual.aki.data, actual.aki.len);
    }

    if (expected.aki_uncaptured != actual.aki_uncaptured) {
        passed = false;
        printf("[%s] mismatched aki_uncaptured. expected: %u actual: %u\n", test_name, expected.aki_uncaptured, actual.aki_uncaptured);
    }

    if (actual.cert_id == 0) {
        passed = false;
        printf("[%s] cert_id is 0\n", test_name);
    }

    if (!memcmp_len((char *)expected.serial.data, expected.serial.len, (char *)actual.serial.data, actual.serial.len)) {
        passed = false;

        printf("[%s] mismatched serial.\n", test_name);
        printf("expected: ");
        hexdump((char *)expected.serial.data, expected.serial.len);
        printf("  actual: ");
        hexdump((char *)actual.serial.data, actual.serial.len);
    }

    if (!memcmp_len((char *)expected.domain.data, expected.domain.len, (char *)actual.domain.data, actual.domain.len)) {
        passed = false;

        printf("[%s] mismatched domain.\n", test_name);
        printf("expected: '%.*s'\n", expected.domain.len, expected.domain.data);
        printf("  actual: '%.*s'\n", actual.domain.len, actual.domain.data);
    }

    if (!matches_date(test_name, "not_before", (char *)expected.validity.not_before, (char *)actual.validity.not_before)) {
        passed = false;
    }
    if (!matches_date(test_name, "not_after", (char *)expected.validity.not_after, (char *)actual.validity.not_after)) {
        passed = false;
    }

    if (!matches_oid(test_name, "key_algorithm", expected.algs.key_algorithm, actual.algs.key_algorithm)) {
        passed = false;
    }
    if (!matches_oid(test_name, "key_params", expected.algs.key_params, actual.algs.key_params)) {
        passed = false;
    }
    if (!matches_oid(test_name, "signature_algorithm", expected.algs.signature_algorithm, actual.algs.signature_algorithm)) {
        passed = false;
    }
    if (!matches_oid(test_name, "signature_hash", expected.algs.signature_hash, actual.algs.signature_hash)) {
        passed = false;
    }
    if (expected.algs.key_bits != actual.algs.key_bits) {
        passed = false;
        printf("[%s] mismatched key_bits. expected: %u actual: %u\n", test_name, expected.algs.key_bits, actual.algs.key_bits);
    }

    if (!passed) {
        printf("========\n");
    }

    return passed;
}

#define OID(...) ((cert_oid_t){ .len = sizeof((__u8[]){ __VA_ARGS__ }), .data = { __VA_ARGS__ } })
#define NO_OID ((cert_oid_t){0})

// 1.2.840.113549.1.1.1
#define OID_RSA_ENCRYPTION OID(0x2A, 0x86, 0x48, 0x86, 0xF7, 0x0D, 0x01, 0x01, 0x01)
// 1.2.840.113549.1.1.11
#define OID_SHA256_RSA OID(0x2A, 0x86, 0x48, 0x86, 0xF7, 0x0D, 0x01, 0x01, 0x0B)
// 1.2.840.113549.1.1.12
#define OID_SHA384_RSA OID(0x2A, 0x86, 0x48, 0x86, 0xF7, 0x0D, 0x01, 0x01, 0x0C)
// 1.2.840.10045.2.1
#define OID_EC_PUBLIC_KEY OID(0x2A, 0x86, 0x48, 0xCE, 0x3D, 0x02, 0x01)
// 1.2.840.10045.3.1.7
#define OID_P256 OID(0x2A, 0x86, 0x48, 0xCE, 0x3D, 0x03, 0x01, 0x07)
// 1.3.132.0.34
#define OID_P384 OID(0x2B, 0x81, 0x04, 0x00, 0x22)
// 1.2.840.10045.4.3.2
#define OID_ECDSA_SHA256 OID(0x2A, 0x86, 0x48, 0xCE, 0x3D, 0x04, 0x03, 0x02)
// 1.2.840.10045.4.3.3
#define OID_ECDSA_SHA384 OID(0x2A, 0x86, 0x48, 0xCE, 0x3D, 0x04, 0x03, 0x03)
// 1.3.101.112
#define OID_ED25519 OID(0x2B, 0x65, 0x70)
// 1.2.840.113549.1.1.10
#define OID_RSASSA_PSS OID(0x2A, 0x86, 0x48, 0x86, 0xF7, 0x0D, 0x01, 0x01, 0x0A)
// 2.16.840.1.101.3.4.2.1
#define OID_SHA1 OID(0x2B, 0x0E, 0x03, 0x02, 0x1A)
#define OID_SHA256 OID(0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04, 0x02, 0x01)
// 2.16.840.1.101.3.4.3.18
#define OID_ML_DSA_65 OID(0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04, 0x03, 0x12)

bool run_test(char *test_name, char *path, cert_t expected) {
    char *buffer;
    long size = read_file(path, &buffer);

    data_t data = { (__u8 *)buffer, (__u8 *)buffer + size };
    cert_t actual = {0};
    bool failed = parse_cert(data, &actual);
    free(buffer);
    if (failed) {
        printf("[%s] parse_cert failed\n", test_name);
        return false;
    }

    return check_memcmp_len(test_name, expected, actual);
}

void set_aki(cert_t *cert, const char *hex) {
    cert->aki.len = strlen(hex) / 2;
    for (int i = 0; i < cert->aki.len; i++) {
        sscanf(hex + 2 * i, "%2hhx", &cert->aki.data[i]);
    }
}

void set_serial(cert_t *cert, __u8 *serial, size_t len) {
    cert->serial.len = len;
    memcpy(cert->serial.data, serial, len);
}

void set_domain(cert_t *cert, const char *domain) {
    cert->domain.len = strlen(domain);
    memcpy(cert->domain.data, domain, cert->domain.len);
}

void set_validity(cert_t *cert, const char *not_before, const char *not_after) {
    memcpy(cert->validity.not_before, not_before, CERT_DATE_LEN);
    memcpy(cert->validity.not_after, not_after, CERT_DATE_LEN);
}

bool test_datadoghq() {
    cert_t expected = {0};
    __u8 serial[] = {0x07, 0x7C, 0x68, 0xDF, 0xBA, 0x21, 0x15, 0x28, 0xFA, 0xB6, 0x4E, 0x47, 0xC5, 0x1C, 0x7E, 0xB7};
    set_serial(&expected, serial, sizeof(serial));
    set_validity(&expected, "20250702000000", "20260702235959");
    set_domain(&expected, "*.datadoghq.com");
    set_aki(&expected, "748580C066C7DF37DECFBD2937AA031DBEEDCD17");
    expected.algs.key_algorithm = OID_RSA_ENCRYPTION;
    expected.algs.signature_algorithm = OID_SHA256_RSA;
    expected.algs.key_bits = 2048;

    return run_test("datadoghq", "datadoghq.der", expected);
}

bool test_digicert_ca() {
    cert_t expected = {0};
    set_aki(&expected, "4E2254201895E6E36EE60FFAFAB912ED06178F39");
    __u8 serial[] = {0x0C, 0xF5, 0xBD, 0x06, 0x2B, 0x56, 0x02, 0xF4, 0x7A, 0xB8, 0x50, 0x2C, 0x23, 0xCC, 0xF0, 0x66};
    set_serial(&expected, serial, sizeof(serial));
    set_validity(&expected, "20210330000000", "20310329235959");
    expected.algs.key_algorithm = OID_RSA_ENCRYPTION;
    expected.algs.signature_algorithm = OID_SHA256_RSA;
    expected.algs.key_bits = 2048;

    return run_test("digicert_ca", "digicert_ca.der", expected);
}

/*
 * The fixtures below are self-signed leaf certs generated with openssl 3.5:
 *   openssl req -x509 -new -newkey <alg> -nodes -subj "/CN=<name>.example" \
 *     -addext "subjectAltName=DNS:<name>.example" -addext "keyUsage=critical,digitalSignature" \
 *     -addext "basicConstraints=critical,CA:FALSE" -set_serial <serial> \
 *     -not_before 20260101000000Z -not_after 20270101000000Z -outform DER -out <name>.der
 */
bool test_generated(char *name, __u16 serial, const char *aki, cert_algs_t algs) {
    cert_t expected = {0};
    __u8 serial_bytes[] = {serial >> 8, serial & 0xff};
    set_serial(&expected, serial_bytes, sizeof(serial_bytes));
    set_validity(&expected, "20260101000000", "20270101000000");

    char domain[DOMAIN_LEN];
    snprintf(domain, sizeof(domain), "%s.example", name);
    set_domain(&expected, domain);
    set_aki(&expected, aki);
    expected.algs = algs;

    char path[64];
    snprintf(path, sizeof(path), "%s.der", name);
    return run_test(name, path, expected);
}

#define ALGS(key, params, sig, bits) ((cert_algs_t){ .key_algorithm = key, .key_params = params, .signature_algorithm = sig, .key_bits = bits })

/*
 * Certificates without a version or extensions are generated from a request:
 *   openssl x509 -req -in <csr> -key <key> -set_serial 0x1007 -sha256 \
 *     -extfile <file with subjectKeyIdentifier=none and authorityKeyIdentifier=none> -outform DER
 * which gives noext.der, a v3 certificate without extensions. v1.der is the same
 * TBSCertificate with the version removed, signed again with openssl dgst -sha256 -sign.
 */
bool test_without_extensions(char *name) {
    cert_t expected = {0};
    __u8 serial[] = {0x10, 0x07};
    set_serial(&expected, serial, sizeof(serial));
    set_validity(&expected, "20260101000000", "20270101000000");
    expected.algs = ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0);

    char path[64];
    snprintf(path, sizeof(path), "%s.der", name);
    return run_test(name, path, expected);
}

/*
 * Certificates with only the extensions under test are generated from a request:
 *   openssl x509 -req -in <csr> -key <key> -set_serial <serial> \
 *     -not_before 20260101000000Z -not_after 20270101000000Z \
 *     -extfile <file with subjectKeyIdentifier=none, authorityKeyIdentifier=none and the
 *     extensions under test> -outform DER
 */
bool test_from_request(char *name, __u16 serial, cert_algs_t algs) {
    cert_t expected = {0};
    __u8 serial_bytes[] = {serial >> 8, serial & 0xff};
    set_serial(&expected, serial_bytes, sizeof(serial_bytes));
    set_validity(&expected, "20260101000000", "20270101000000");
    expected.algs = algs;

    char path[64];
    snprintf(path, sizeof(path), "%s.der", name);
    return run_test(name, path, expected);
}

/*
 * Certificates with malformed or oversized fields are signed by openssl 3.0's `openssl ca -selfsign`
 * from an EC P-256 request, with -startdate 20260101000000Z -enddate 20270101000000Z, the serial in
 * the serial file, and an extfile with subjectKeyIdentifier=none, authorityKeyIdentifier=none and
 * the extensions under test (raw ones as <oid>=DER:<bytes>).
 */
bool test_edge_case(char *name, __u8 *serial, size_t serial_len, __u8 aki_uncaptured, cert_algs_t algs) {
    cert_t expected = {0};
    set_serial(&expected, serial, serial_len);
    set_validity(&expected, "20260101000000", "20270101000000");
    expected.aki_uncaptured = aki_uncaptured;
    expected.algs = algs;

    char path[64];
    snprintf(path, sizeof(path), "%s.der", name);
    return run_test(name, path, expected);
}

/*
 * A certificate signed like the edge cases, with subjectAltName=DNS:uid.example.com and
 * 2.5.29.35=DER:301680140102030405060708090A0B0C0D0E0F1011121314, then issuerUniqueID [1] and
 * subjectUniqueID [2] inserted before the extensions and the TBS and certificate lengths fixed:
 * the parser skips them and still reads the domain and AKI
 */
bool test_unique_ids(char *name) {
    cert_t expected = {0};
    __u8 serial[] = {0x10, 0x17};
    set_serial(&expected, serial, sizeof(serial));
    set_validity(&expected, "20260101000000", "20270101000000");
    set_domain(&expected, "uid.example.com");
    set_aki(&expected, "0102030405060708090A0B0C0D0E0F1011121314");
    expected.algs = ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0);

    char path[64];
    snprintf(path, sizeof(path), "%s.der", name);
    return run_test(name, path, expected);
}

/*
 * Dates, signed like the edge cases but with -startdate 600101000000Z -enddate 20510101000000Z:
 * gentime.der has a UTCTime notBefore in 1960, which RFC 5280 reads as 19YY for YY of 50 or more,
 * and a GeneralizedTime notAfter, which it requires from 2050. baddate.der is gentime.der with the
 * notAfter tag patched to PrintableString (13): the parser keeps the cert and leaves that date empty.
 * cutoff.der has UTCTime dates on each side of the century cutoff, -startdate 500101000000Z
 * -enddate 491231235959Z, which are 1950 and 2049.
 */
bool test_dates(char *name, const char *not_before, const char *not_after) {
    cert_t expected = {0};
    __u8 serial[] = {0x10, 0x18};
    set_serial(&expected, serial, sizeof(serial));
    set_validity(&expected, not_before, not_after);
    expected.algs = ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0);

    char path[64];
    snprintf(path, sizeof(path), "%s.der", name);
    return run_test(name, path, expected);
}

// rejected checks that the parser refuses a certificate
bool rejected(char *test_name, char *path) {
    char *buffer;
    long size = read_file(path, &buffer);

    data_t data = { (__u8 *)buffer, (__u8 *)buffer + size };
    cert_t actual = {0};
    bool failed = parse_cert(data, &actual);
    free(buffer);
    if (!failed) {
        printf("[%s] parse_cert accepted it\n", test_name);
    }
    return failed;
}

int main(int argc, char **argv) {
    // under bazel, the fixtures directory is passed as an argument
    if (argc > 1 && chdir(argv[1])) {
        bail("failed to chdir to '%s': %d", argv[1], errno);
    }

    int fails = 0;
    fails += !test_datadoghq();
    fails += !test_digicert_ca();
    // -newkey rsa:2048 -sha256
    fails += !test_generated("rsa2048", 0x1001, "4EC34C3FDC90F26B23F6CA49DB36D8BCCC4B7271", ALGS(OID_RSA_ENCRYPTION, NO_OID, OID_SHA256_RSA, 2048));
    // -newkey rsa:3072 -sha384
    fails += !test_generated("rsa3072", 0x1002, "02AA1A8849645912858C84BDBDF00860DD08DA95", ALGS(OID_RSA_ENCRYPTION, NO_OID, OID_SHA384_RSA, 3072));
    // -newkey ec -pkeyopt ec_paramgen_curve:P-256 -sha256
    fails += !test_generated("p256", 0x1003, "38AC230F2ADA5A24C87FE04E299C73D2CFFC0D76", ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // -newkey ec -pkeyopt ec_paramgen_curve:P-384 -sha384
    fails += !test_generated("p384", 0x1004, "E343B21105194B49B7ACA854DE83C4F55737CA6D", ALGS(OID_EC_PUBLIC_KEY, OID_P384, OID_ECDSA_SHA384, 0));
    // -newkey ed25519
    fails += !test_generated("ed25519", 0x1005, "B66A695DCAAAAB5C77A645E317C88C9A6D0D9D96", ALGS(OID_ED25519, NO_OID, OID_ED25519, 0));
    // -newkey ml-dsa-65
    fails += !test_generated("mldsa65", 0x1006, "40340BD721F72EC8258C4BA5484D199582524F71", ALGS(OID_ML_DSA_65, NO_OID, OID_ML_DSA_65, 0));
    // -newkey rsa:2048 -sha256 -sigopt rsa_padding_mode:pss -sigopt rsa_pss_saltlen:32
    cert_algs_t pss = ALGS(OID_RSA_ENCRYPTION, NO_OID, OID_RSASSA_PSS, 2048);
    pss.signature_hash = OID_SHA256;
    fails += !test_generated("rsapss", 0x1009, "ADCC1D578A812C76B152F9565E5AA77E82069C72", pss);
    // EC P-256 with basicConstraints=critical,CA:TRUE and no keyUsage, which the parser skips
    fails += !test_generated("noku", 0x1008, "91A413BCD79E03037EE71AE2F3E8D6F51D7559AC", ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // EC P-256 with 33 extensions, 28 of them -addext 1.3.6.1.4.1.99999.<n>=ASN1:UTF8String:x
    fails += !test_generated("manyext", 0x100a, "B2BE3B2CA42505D7469B633B785D02B5A653DB16", ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // keyUsage and basicConstraints, which the parser skips, in various combinations:
    // keyUsage=critical,keyCertSign,cRLSign without basicConstraints
    fails += !test_from_request("kucertsign", 0x100b, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // keyUsage=critical,digitalSignature without basicConstraints
    fails += !test_from_request("kudigsig", 0x100c, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // basicConstraints=critical,CA:FALSE with keyUsage=critical,keyCertSign
    fails += !test_from_request("bcfalseku", 0x100d, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // RSA 2048 with -sha1 -sigopt rsa_padding_mode:pss -sigopt rsa_pss_saltlen:20, which encodes
    // the default parameters as an empty sequence, so the hash is the default SHA-1
    cert_algs_t pss_default = ALGS(OID_RSA_ENCRYPTION, NO_OID, OID_RSASSA_PSS, 2048);
    pss_default.signature_hash = OID_SHA1;
    fails += !test_from_request("rsapss1", 0x100e, pss_default);
    // serial 0x800102...13: 20 octets with the high bit set, so DER adds a leading zero
    __u8 serial21[] = {0x80, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F, 0x10, 0x11, 0x12, 0x13};
    fails += !test_edge_case("serial21", serial21, sizeof(serial21), 0, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // serial 0x8A0102...0F: 16 octets with the high bit set, whose leading zero is dropped too
    __u8 serial17[] = {0x8A, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D, 0x0E, 0x0F};
    fails += !test_edge_case("serial17", serial17, sizeof(serial17), 0, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // 2.5.29.35=DER:3009A104A4023000820101, an AKI with only an issuer and a serial: uncaptured
    __u8 serial_akinokeyid[] = {0x10, 0x14};
    fails += !test_edge_case("akinokeyid", serial_akinokeyid, sizeof(serial_akinokeyid), 1, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // 26 extensions 1.3.6.1.4.1.99999.<n>=ASN1:UTF8String:x, then 2.5.29.35=DER:30168014<0102..14>:
    // the AKI is past the extensions read, so it is uncaptured
    __u8 serial_lateaki[] = {0x10, 0x16};
    fails += !test_edge_case("lateaki", serial_lateaki, sizeof(serial_lateaki), 1, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // the same 26 extensions without an AKI: one may sit past those read, so it is uncaptured too
    __u8 serial_noaki26[] = {0x10, 0x15};
    fails += !test_edge_case("noaki26", serial_noaki26, sizeof(serial_noaki26), 1, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // 2.5.29.35 with a 32-byte keyIdentifier, longer than KEY_ID_LEN
    __u8 serial_longaki[] = {0x10, 0x0F};
    fails += !test_edge_case("longaki", serial_longaki, sizeof(serial_longaki), 1, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // 2.5.29.19 holding a BOOLEAN instead of a SEQUENCE: skipped like any basicConstraints
    __u8 serial_badbc[] = {0x10, 0x10};
    fails += !test_edge_case("badbc", serial_badbc, sizeof(serial_badbc), 0, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // longaki.der with the AKI's SEQUENCE tag patched to OCTET STRING (openssl won't emit an AKI it
    // can't decode; the parser doesn't check signatures)
    fails += !test_edge_case("badaki", serial_longaki, sizeof(serial_longaki), 1, ALGS(OID_EC_PUBLIC_KEY, OID_P256, OID_ECDSA_SHA256, 0));
    // RSA 2048 with -md sha1 -sigopt rsa_padding_mode:pss -sigopt rsa_pss_saltlen:32: the
    // parameters hold only saltLength [2], so the hash is the default SHA-1
    __u8 serial_psssalt[] = {0x10, 0x12};
    cert_algs_t pss_salt = ALGS(OID_RSA_ENCRYPTION, NO_OID, OID_RSASSA_PSS, 2048);
    pss_salt.signature_hash = OID_SHA1;
    fails += !test_edge_case("psssalt", serial_psssalt, sizeof(serial_psssalt), 0, pss_salt);
    // psssalt.der with the parameters' [2] tag patched to OCTET STRING: the hash is unknown, not SHA-1
    fails += !test_edge_case("pssbadtag", serial_psssalt, sizeof(serial_psssalt), 0, ALGS(OID_RSA_ENCRYPTION, NO_OID, OID_RSASSA_PSS, 2048));
    // p256.der with its signature replaced by an empty BIT STRING (03 00). Fixtures the parser must
    // reject are .bad, since the fuzz replay requires every .der fixture to parse. This only shows
    // the cert is rejected: parse_signature's size guard is defensive, keeping the pointer from
    // moving past the end, and the later length and bounds checks reject it without the guard too.
    fails += !rejected("emptysig", "emptysig.bad");
    // serial 0x0102...15: 21 octets without a leading zero, past RFC 5280's 20. The KMT fixtures use
    // such serials for certificates the parser must reject.
    fails += !rejected("longserial", "longserial.bad");
    fails += !test_dates("gentime", "19600101000000", "20510101000000");
    fails += !test_dates("cutoff", "19500101000000", "20491231235959");
    fails += !test_dates("baddate", "19600101000000", "\0\0\0\0\0\0\0\0\0\0\0\0\0");
    // the unique IDs as primitive tags (81 02 00 AA, 82 02 00 BB)
    fails += !test_unique_ids("uniqueids");
    // and as constructed tags holding a BIT STRING (A1 04 03 02 00 99, A2 04 03 02 00 88)
    fails += !test_unique_ids("uniqueidscons");
    fails += !test_without_extensions("noext");
    fails += !test_without_extensions("v1");

    if (fails > 0) {
        printf("%d tests failed\n", fails);
        return 1;
    }

    printf("all tests passed\n");

    return 0;
}
