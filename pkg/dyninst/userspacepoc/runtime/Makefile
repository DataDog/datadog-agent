CFLAGS ?= -O2 -g -Wall -Wextra -fPIC -fno-omit-frame-pointer

libdynpoc.so: runtime.c tramp_amd64.S tramp_arm64.S dynpoc.h
	$(CC) $(CFLAGS) -shared -o $@ runtime.c tramp_amd64.S tramp_arm64.S -lpthread

clean:
	rm -f libdynpoc.so
