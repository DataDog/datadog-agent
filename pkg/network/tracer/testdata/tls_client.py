#!/usr/bin/env python3
"""OpenSSL TLS client for the TLS certificate collection tests.

Prints "ready" once libssl and libcrypto are loaded, then waits for a line on stdin so the
test can wait for the uprobes to be attached. Then it optionally decodes a certificate with
d2i_X509 outside any handshake, connects, sends a line, reads the echo, and prints "done".

With --handshakes or --decodes it instead times that many handshakes, or d2i_X509 calls outside
a handshake, and prints them as JSON.
"""

import argparse
import ctypes
import json
import socket
import ssl
import sys
import time

VERSIONS = {"1.2": ssl.TLSVersion.TLSv1_2, "1.3": ssl.TLSVersion.TLSv1_3}


def load_libcrypto():
    # the libcrypto the ssl module uses, which is the one the uprobes are attached to
    with open("/proc/self/maps") as maps:
        for line in maps:
            path = line.split()[-1]
            if "libcrypto.so" in path:
                lib = ctypes.CDLL(path)
                lib.d2i_X509.restype = ctypes.c_void_p
                lib.d2i_X509.argtypes = [ctypes.c_void_p, ctypes.POINTER(ctypes.c_void_p), ctypes.c_long]
                lib.X509_free.restype = None
                lib.X509_free.argtypes = [ctypes.c_void_p]
                return lib
    raise RuntimeError("libcrypto is not loaded")


def decode(lib, der):
    buf = ctypes.create_string_buffer(der, len(der))
    ptr = ctypes.c_void_p(ctypes.addressof(buf))
    x509 = lib.d2i_X509(None, ctypes.byref(ptr), len(der))
    if not x509:
        raise RuntimeError("d2i_X509 failed")
    lib.X509_free(x509)


def context(args):
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    ctx.check_hostname = False
    if args.capath:
        # the issuer is loaded from the hashed directory while the chain is verified
        ctx.verify_mode = ssl.CERT_REQUIRED
        ctx.load_verify_locations(capath=args.capath)
    else:
        ctx.verify_mode = ssl.CERT_NONE
    ctx.minimum_version = VERSIONS[args.version]
    ctx.maximum_version = VERSIONS[args.version]
    return ctx


def exchange(ctx, host, port):
    with socket.create_connection((host, port)) as sock:
        with ctx.wrap_socket(sock) as tls:
            tls.sendall(b"ping\n")
            if not tls.recv(64):
                raise RuntimeError("no echo")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("host")
    parser.add_argument("port", type=int)
    parser.add_argument("version", choices=sorted(VERSIONS))
    parser.add_argument("--capath")
    parser.add_argument("--decode", help="DER certificate to decode outside a handshake")
    parser.add_argument("--handshakes", type=int, default=0)
    parser.add_argument("--decodes", type=int, default=0)
    args = parser.parse_args()

    ctx = context(args)
    lib = load_libcrypto()
    der = None
    if args.decode:
        with open(args.decode, "rb") as f:
            der = f.read()

    print("ready", flush=True)
    sys.stdin.readline()

    if args.handshakes or args.decodes:
        result = {}
        if args.decodes:
            start = time.perf_counter_ns()
            for _ in range(args.decodes):
                decode(lib, der)
            result["decode_ns"] = (time.perf_counter_ns() - start) / args.decodes
        if args.handshakes:
            start = time.perf_counter_ns()
            for _ in range(args.handshakes):
                exchange(ctx, args.host, args.port)
            result["handshake_ns"] = (time.perf_counter_ns() - start) / args.handshakes
        print(json.dumps(result), flush=True)
        return

    if der:
        decode(lib, der)
    exchange(ctx, args.host, args.port)
    print("done", flush=True)


if __name__ == "__main__":
    main()
