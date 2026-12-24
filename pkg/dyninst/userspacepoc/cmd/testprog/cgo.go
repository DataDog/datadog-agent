//go:build cgo

package main

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdlib.h>

static int cgo_add(int a, int b) { return a + b; }

// load_dynpoc does what a tracer does to start the probe runtime in a
// running program: dlopen libdynpoc.so, whose constructor starts it, then
// call dynpoc_start, which reports the result (and starts the runtime if the
// process set DYNPOC_NO_AUTOSTART=1). It returns 0 or a negative errno; on a
// dlopen or dlsym failure it returns -1 and sets *err.
static int load_dynpoc(const char *path, const char **err) {
	void *h = dlopen(path, RTLD_NOW | RTLD_LOCAL);
	if (!h) {
		*err = dlerror();
		return -1;
	}
	int (*start)(void) = (int (*)(void))dlsym(h, "dynpoc_start");
	if (!start) {
		*err = dlerror();
		return -1;
	}
	return start();
}
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

const loadMethod = "dlopen"

func cgoAdd(a, b int) int { return int(C.cgo_add(C.int(a), C.int(b))) }

// loadRuntime starts the probe runtime from a running program, while the
// workers are calling the probe targets.
func loadRuntime(path string) error {
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	var cerr *C.char
	if r := C.load_dynpoc(cpath, &cerr); r != 0 {
		if cerr != nil {
			return errors.New(C.GoString(cerr))
		}
		return fmt.Errorf("loading %s: errno %d", path, -r)
	}
	return nil
}
