#include <dlfcn.h>
#include <stdio.h>
#include <string.h>

int main(int argc, char **argv) {
    if (argc != 2) {
        fprintf(stderr, "usage: %s <shared_library>\n", argv[0]);
        return 1;
    }

    void *handle = dlopen(argv[1], RTLD_NOW | RTLD_LOCAL);
    if (handle == NULL) {
        fprintf(stderr, "dlopen(%s) failed: %s\n", argv[1], dlerror());
        return 1;
    }

    void *sym = dlsym(handle, "check_openssl_symbols");
    if (sym == NULL) {
        fprintf(stderr, "dlsym(check_openssl_symbols) failed: %s\n", dlerror());
        dlclose(handle);
        return 1;
    }

    int (*check)(void) = NULL;
    memcpy(&check, &sym, sizeof(check));
    int rc = check();
    dlclose(handle);
    return rc;
}
