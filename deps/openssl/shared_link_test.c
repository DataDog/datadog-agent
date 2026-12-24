// Each API call requires a different shared library at link time.
#include <openssl/crypto.h>
#include <openssl/ssl.h>

int main(void) {
    if (OpenSSL_version_num() != OPENSSL_VERSION_NUMBER)
        return 1;

    SSL_CTX *ctx = SSL_CTX_new(TLS_method());
    if (ctx == NULL)
        return 1;
    SSL_CTX_free(ctx);
    return 0;
}
