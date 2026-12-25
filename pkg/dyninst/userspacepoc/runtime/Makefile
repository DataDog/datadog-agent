# libdynpoc.so links no libc (see sys.h). Hence:
#   - no stack protector and no _FORTIFY_SOURCE, which call into libc and
#     use the thread pointer (owned by the Go runtime in static binaries);
#   - on arm64, x28 is never touched: it holds g, and the signal handlers
#     of a non-cgo Go program read g from it whatever code was interrupted;
#     atomics are inlined rather than calling libgcc's outline helpers;
#   - general registers only (no x87, SSE, AVX or FP/SIMD): the trampolines
#     save only the integer registers and flags.
ARCH := $(shell uname -m)
ifeq ($(ARCH),aarch64)
ARCHFLAGS = -ffixed-x28 -mno-outline-atomics
endif
BASEFLAGS = -O2 -g -fPIC -fno-omit-frame-pointer -fvisibility=hidden \
	-fno-semantic-interposition -fno-stack-protector -U_FORTIFY_SOURCE \
	-D_FORTIFY_SOURCE=0 -mgeneral-regs-only $(ARCHFLAGS)
CFLAGS ?= -Wall -Wextra
# The dyninst program is third-party code to this build: no extra warnings.
# -fsigned-char matches the BPF target, where plain char is signed (arm64
# makes it unsigned; probe_params.top_pc_offset is a char).
PROGFLAGS = $(BASEFLAGS) -fsigned-char -I../native/shim -I../../ebpf
LDFLAGS = -shared -nostdlib -Wl,-Bsymbolic -Wl,-z,now -Wl,--no-undefined \
	-Wl,-z,noexecstack
NATIVE = ../native
# The library is built twice: libdynpoc.so, and libdynpoc-test.so with the
# test hooks (-DDYNPOC_TEST: injected misbehavior, DYNPOC_NO_STW and
# DYNPOC_CLOBBER), from objects under test/.
LIB = libdynpoc.so
O =
DEFS =
OBJS = $(addprefix $(O),runtime.o sys.o tramp_amd64.o tramp_arm64.o prog.o \
	native.o)

all: $(LIB)
ifeq ($(O),)
	@$(MAKE) --no-print-directory LIB=libdynpoc-test.so O=test/ \
		DEFS=-DDYNPOC_TEST
endif

$(LIB): $(OBJS)
	$(CC) $(LDFLAGS) -o $@ $(OBJS) -lgcc
	@# Loadable by the pure-Go loader: no dependencies, nothing undefined,
	@# and only relative relocations.
	@! readelf -d $@ | grep -q NEEDED || (echo "$@ has DT_NEEDED" && false)
	@test -z "$$(nm -u $@)" || (nm -u $@ && false)
	@! readelf -rW $@ | awk '/R_(X86_64|AARCH64)_/ {print $$3}' | \
		grep -v RELATIVE | grep . || \
		(echo "$@ has non-relative relocations" && false)
	@# Nothing touches the FP or vector registers, which the trampolines
	@# do not save (libgcc is not built with -mgeneral-regs-only).
	@! objdump -d --no-show-raw-insn $@ | cut -f2- | \
		grep -E '%([xyz]?mm[0-9]|st\b|st\(|k[0-7]\b)|(^|[ ,[{])[qdsbhv][0-9]+([,.}]|\]|$$)|\b(fpsr|fpcr)\b' || \
		(echo "$@ uses FP or vector registers" && false)

$(O)runtime.o: runtime.c dynpoc.h sys.h $(NATIVE)/native.h
	@mkdir -p $(@D)
	$(CC) $(BASEFLAGS) $(CFLAGS) $(DEFS) -c -o $@ runtime.c

# -ffreestanding keeps the compiler from turning memcpy's loop into a call
# to memcpy.
$(O)sys.o: sys.c sys.h
	@mkdir -p $(@D)
	$(CC) $(BASEFLAGS) $(CFLAGS) -ffreestanding -c -o $@ sys.c

$(O)tramp_%.o: tramp_%.S
	@mkdir -p $(@D)
	$(CC) $(BASEFLAGS) -c -o $@ $<

$(O)prog.o: $(NATIVE)/prog.c $(NATIVE)/native.h $(wildcard $(NATIVE)/shim/*.h) \
		$(wildcard ../../ebpf/*.h) ../../ebpf/event.c
	@mkdir -p $(@D)
	$(CC) $(PROGFLAGS) -w -c -o $@ $(NATIVE)/prog.c

$(O)native.o: $(NATIVE)/native.c $(NATIVE)/native.h dynpoc.h sys.h \
		$(wildcard $(NATIVE)/shim/*.h)
	@mkdir -p $(@D)
	$(CC) $(PROGFLAGS) $(CFLAGS) $(DEFS) -c -o $@ $(NATIVE)/native.c

clean:
	rm -rf libdynpoc.so libdynpoc-test.so *.o test

.PHONY: all clean
