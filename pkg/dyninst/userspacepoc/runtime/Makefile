CFLAGS ?= -O2 -g -Wall -Wextra -fPIC -fno-omit-frame-pointer
# The dyninst program is third-party code to this build: no extra warnings.
# -fsigned-char matches the BPF target, where plain char is signed (arm64
# makes it unsigned; probe_params.top_pc_offset is a char).
PROGFLAGS = -O2 -g -fPIC -fno-omit-frame-pointer -fvisibility=hidden -fsigned-char \
	-fno-semantic-interposition -I../native/shim -I../../ebpf
NATIVE = ../native

libdynpoc.so: runtime.c tramp_amd64.S tramp_arm64.S dynpoc.h prog.o native.o
	$(CC) $(CFLAGS) -shared -o $@ runtime.c tramp_amd64.S tramp_arm64.S \
		prog.o native.o -lpthread

prog.o: $(NATIVE)/prog.c $(NATIVE)/native.h $(wildcard $(NATIVE)/shim/*.h) \
		$(wildcard ../../ebpf/*.h) ../../ebpf/event.c
	$(CC) $(PROGFLAGS) -w -c -o $@ $(NATIVE)/prog.c

native.o: $(NATIVE)/native.c $(NATIVE)/native.h dynpoc.h \
		$(wildcard $(NATIVE)/shim/*.h)
	$(CC) $(PROGFLAGS) -Wall -Wextra -c -o $@ $(NATIVE)/native.c

clean:
	rm -f libdynpoc.so prog.o native.o
