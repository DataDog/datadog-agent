// Fuzz target for the X.509 DER parser used by the TLS cert uprobes.
//
// With libFuzzer (see test.sh):
//   clang -g -fsanitize=fuzzer,address,undefined parser-fuzz.c -o parser-fuzz && ./parser-fuzz -dict=... corpus/
// Without it, main() replays every fixture given on the command line along with all of its
// truncations and single-byte corruptions, which is what the cc_test runs.

#include <stdlib.h>
#include <stdio.h>
#include <string.h>

#define TEST_BUILD_NO_EBPF
#define log_bail()

#include "../tls-certs-parser.h"

static int parse_input(const __u8 *input, size_t size) {
    // a copy of exactly size bytes, so sanitizers catch any read past the end
    __u8 *copy = malloc(size ? size : 1);
    if (!copy) {
        abort();
    }
    memcpy(copy, input, size);

    data_t data = { copy, copy + size };
    cert_t cert = {0};
    bool failed = parse_cert(data, &cert);
    if (!failed) {
        // fields stay within their declared lengths
        if (cert.serial.len > MAX_SERIAL_LEN || cert.domain.len > DOMAIN_LEN || cert.aki.len > KEY_ID_LEN ||
            cert.algs.key_algorithm.len > MAX_OID_LEN || cert.algs.key_params.len > MAX_OID_LEN ||
            cert.algs.signature_algorithm.len > MAX_OID_LEN || cert.algs.signature_hash.len > MAX_OID_LEN ||
            cert.cert_id == 0 || cert.cert_id == CERT_ID_NONE) {
            abort();
        }
    }

    free(copy);
    return failed;
}

int LLVMFuzzerTestOneInput(const __u8 *data, size_t size) {
    parse_input(data, size);
    return 0;
}

#ifndef FUZZING_BUILD_MODE_UNSAFE_FOR_PRODUCTION

static long read_file(const char *path, __u8 **buffer) {
    FILE *fp = fopen(path, "rb");
    if (!fp) {
        printf("failed to open '%s'\n", path);
        exit(1);
    }
    fseek(fp, 0, SEEK_END);
    long size = ftell(fp);
    fseek(fp, 0, SEEK_SET);
    *buffer = malloc(size);
    if (!*buffer || fread(*buffer, size, 1, fp) != 1) {
        printf("failed to read '%s'\n", path);
        exit(1);
    }
    fclose(fp);
    return size;
}

int main(int argc, char **argv) {
    if (argc < 2) {
        printf("usage: %s <der file>...\n", argv[0]);
        return 1;
    }

    long runs = 0;
    for (int i = 1; i < argc; i++) {
        __u8 *buffer;
        long size = read_file(argv[i], &buffer);

        if (parse_input(buffer, size)) {
            printf("[%s] the fixture itself failed to parse\n", argv[i]);
            return 1;
        }
        runs++;

        // every strict prefix is truncated DER and must fail
        for (long len = 0; len < size; len++) {
            if (!parse_input(buffer, len)) {
                printf("[%s] parse succeeded on a %ld of %ld byte prefix\n", argv[i], len, size);
                return 1;
            }
            runs++;
        }

        // corrupt each byte in a few ways; these may parse or not, but must not crash
        const __u8 corruptions[] = {0x00, 0xff, 0x80, 0x7f};
        for (long pos = 0; pos < size; pos++) {
            __u8 orig = buffer[pos];
            for (size_t c = 0; c < sizeof(corruptions); c++) {
                buffer[pos] = corruptions[c];
                parse_input(buffer, size);
                buffer[pos] = orig ^ (1 << c);
                parse_input(buffer, size);
                runs += 2;
            }
            buffer[pos] = orig;
        }

        free(buffer);
    }

    printf("%ld inputs parsed without crashing\n", runs);
    return 0;
}

#endif
