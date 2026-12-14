#!/usr/bin/env python3
"""OpenSSL TLS client for the TLS certificate collection tests.

Prints "ready" once libssl and libcrypto are loaded, then waits for a line on stdin so the
test can wait for the uprobes to be attached. Then it connects, sends a line, reads the echo,
and prints "done <negotiated version>". With --load-in-handshake, it loads a certificate file
from the message callback, which runs inside the handshake. It prints "skip: <reason>" instead
of "ready" when this Python or its OpenSSL lacks what the options need.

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

if not hasattr(ssl, "TLSVersion"):
    print("skip: ssl.TLSVersion needs Python 3.7", flush=True)
    sys.exit(0)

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
    if args.cert:
        ctx.load_cert_chain(args.cert, args.key)
    if args.load_in_handshake:
        ctx._msg_callback = handshake_loader(args)
    return ctx


def handshake_loader(args):
    """A message callback loading args.load_cert on every handshake message, as a certificate or
    SNI callback loading certificate files would. With "der", it decodes the DER certificate once,
    after the server's certificate is processed and before the client sends anything, as a
    client certificate callback decoding its certificate with d2i_X509 would."""

    if args.load_in_handshake == "der":
        lib = load_libcrypto()
        with open(args.load_cert, "rb") as f:
            der = f.read()
        state = {"server_cert": False, "decoded": False}

        def decode_after_server_cert(conn, direction, version, content_type, msg_type, data):
            if content_type != ssl._TLSContentType.HANDSHAKE or state["decoded"]:
                return
            if state["server_cert"]:
                # the callback for a received message runs before it is processed
                decode(lib, der)
                state["decoded"] = True
            elif direction == "read" and msg_type == ssl._TLSMessageType.CERTIFICATE:
                state["server_cert"] = True

        return decode_after_server_cert

    def load(*_):
        other = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        if args.load_in_handshake == "chain":
            # PEM_read_bio_X509_AUX, through SSL_CTX_use_certificate_chain_file
            other.load_cert_chain(args.load_cert, args.load_key)
        else:
            # PEM_X509_INFO_read_bio, through X509_load_cert_crl_file
            other.load_verify_locations(cafile=args.load_cert)

    return load


def exchange(ctx, host, port):
    with socket.create_connection((host, port)) as sock:
        with ctx.wrap_socket(sock) as tls:
            tls.sendall(b"ping\n")
            if not tls.recv(64):
                raise RuntimeError("no echo")
            return tls.version()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("host")
    parser.add_argument("port", type=int)
    parser.add_argument("version", choices=sorted(VERSIONS))
    parser.add_argument("--capath")
    parser.add_argument("--decode", help="DER certificate to decode in --decodes mode")
    parser.add_argument("--cert", help="client certificate chain")
    parser.add_argument("--key", help="client certificate key")
    parser.add_argument("--load-in-handshake", choices=["chain", "cafile", "der"])
    parser.add_argument("--load-cert", help="certificate file loaded with --load-in-handshake")
    parser.add_argument("--load-key", help="key of --load-cert, for --load-in-handshake chain")
    parser.add_argument("--handshakes", type=int, default=0)
    parser.add_argument("--decodes", type=int, default=0)
    args = parser.parse_args()

    if args.version == "1.3" and not ssl.HAS_TLSv1_3:
        print("skip: %s has no TLS 1.3" % ssl.OPENSSL_VERSION, flush=True)
        return
    if args.load_in_handshake and not hasattr(ssl.SSLContext, "_msg_callback"):
        print("skip: SSLContext._msg_callback needs Python 3.8", flush=True)
        return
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

    print("done", exchange(ctx, args.host, args.port), flush=True)


if __name__ == "__main__":
    main()
