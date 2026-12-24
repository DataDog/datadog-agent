#include <openssl/crypto.h>
#include <openssl/ssl.h>
#include <openssl/x509v3.h>

int check_openssl_symbols(void) {
    if (OpenSSL_version_num() != OPENSSL_VERSION_NUMBER)
        return 1;

    GENERAL_NAME *gn = GENERAL_NAME_new();
    if (gn == NULL)
        return 2;
    GENERAL_NAME_free(gn);

    SSL_CTX *ctx = SSL_CTX_new(TLS_method());
    if (ctx == NULL)
        return 3;
    SSL_CTX_free(ctx);
    return 0;
}
