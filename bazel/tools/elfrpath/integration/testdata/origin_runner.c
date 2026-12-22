#include <dlfcn.h>
#include <stdio.h>

int main(void) {
    void *h = dlopen("liborigin_dep.so", RTLD_NOW);
    if (!h) {
        fprintf(stderr, "dlopen failed: %s\n", dlerror());
        return 1;
    }
    int (*fn)(void) = (int (*)(void))dlsym(h, "origin_value");
    if (!fn) {
        fprintf(stderr, "dlsym failed: %s\n", dlerror());
        return 1;
    }
    printf("%d\n", fn());
    return 0;
}
