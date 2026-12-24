# libdynpoc.so links no libc (see sys.h). Hence:
#   - no stack protector and no _FORTIFY_SOURCE, which call into libc and
#     use the thread pointer (owned by the Go runtime in static binaries);
#   - on arm64, x28 is never touched: it holds g, and the signal handlers
#     of a non-cgo Go program read g from it whatever code was interrupted;
#     atomics are inlined rather than calling libgcc's outline helpers.
ARCH := $(shell uname -m)
ifeq ($(ARCH),aarch64)
ARCHFLAGS = -ffixed-x28 -mno-outline-atomics
endif
BASEFLAGS = -O2 -g -fPIC -fno-omit-frame-pointer -fvisibility=hidden \
	-fno-semantic-interposition -fno-stack-protector -U_FORTIFY_SOURCE \
	-D_FORTIFY_SOURCE=0 $(ARCHFLAGS)
CFLAGS ?= -Wall -Wextra
# The dyninst program is third-party code to this build: no extra warnings.
# -fsigned-char matches the BPF target, where plain char is signed (arm64
# makes it unsigned; probe_params.top_pc_offset is a char).
PROGFLAGS = $(BASEFLAGS) -fsigned-char -I../native/shim -I../../ebpf
LDFLAGS = -shared -nostdlib -Wl,-Bsymbolic -Wl,-z,now -Wl,--no-undefined \
	-Wl,-z,noexecstack
NATIVE = ../native
OBJS = runtime.o sys.o tramp_amd64.o tramp_arm64.o prog.o native.o

libdynpoc.so: $(OBJS)
	$(CC) $(LDFLAGS) -o $@ $(OBJS) -lgcc
	@# Loadable by the pure-Go loader: no dependencies, nothing undefined,
	@# and only relative relocations.
	@! readelf -d $@ | grep -q NEEDED || (echo "$@ has DT_NEEDED" && false)
	@test -z "$$(nm -u $@)" || (nm -u $@ && false)
	@! readelf -rW $@ | awk '/R_(X86_64|AARCH64)_/ {print $$3}' | \
		grep -v RELATIVE | grep . || \
		(echo "$@ has non-relative relocations" && false)

runtime.o: runtime.c dynpoc.h sys.h $(NATIVE)/native.h
	$(CC) $(BASEFLAGS) $(CFLAGS) -c -o $@ runtime.c

# -ffreestanding keeps the compiler from turning memcpy's loop into a call
# to memcpy.
sys.o: sys.c sys.h
	$(CC) $(BASEFLAGS) $(CFLAGS) -ffreestanding -c -o $@ sys.c

tramp_%.o: tramp_%.S
	$(CC) $(BASEFLAGS) -c -o $@ $<

prog.o: $(NATIVE)/prog.c $(NATIVE)/native.h $(wildcard $(NATIVE)/shim/*.h) \
		$(wildcard ../../ebpf/*.h) ../../ebpf/event.c
	$(CC) $(PROGFLAGS) -w -c -o $@ $(NATIVE)/prog.c

native.o: $(NATIVE)/native.c $(NATIVE)/native.h dynpoc.h sys.h \
		$(wildcard $(NATIVE)/shim/*.h)
	$(CC) $(PROGFLAGS) $(CFLAGS) -c -o $@ $(NATIVE)/native.c

clean:
	rm -f libdynpoc.so $(OBJS)
