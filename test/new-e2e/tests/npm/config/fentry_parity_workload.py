#!/usr/bin/env python3
# Unless explicitly stated otherwise all files in this repository are licensed
# under the Apache License Version 2.0.
# This product includes software developed at Datadog (https://www.datadoghq.com/).
# Copyright 2026-present Datadog, Inc.

"""Deterministic workload for the kprobe vs fentry tracer parity e2e test.

Everything runs in this one process (servers in threads), so every connection,
client and server side, carries this process's PID, which is how the test picks
the workload out of the rest of the host's traffic. All servers listen on
ephemeral ports, so the workload can't collide with anything already listening.

Both tracers read a TCP socket's counters (segments in and out, RTT) when it
closes, a few instructions apart from each other. A segment that arrives on
another CPU between the two reads would be counted by only one of them, so
every TCP connection here is quiet when either side closes it: each side waits
until it has received everything its peer will send before closing.

Every connection is closed before the script exits. The script prints one JSON
object on stdout: the PID and what was done, with the ports of every
connection and the bytes each plain TCP and UDP exchange carried, which the
test uses as ground truth.
"""

import json
import os
import socket
import ssl
import struct
import subprocess
import tempfile
import threading
import time

LOOPBACK = {socket.AF_INET: "127.0.0.1", socket.AF_INET6: "::1"}
FAMILY_NAME = {socket.AF_INET: "v4", socket.AF_INET6: "v6"}
# no step should take more than a few milliseconds; this only stops a broken
# step from hanging the test
TIMEOUT = 10

summary = {
    "pid": os.getpid(),
    "tcp": [],  # plain TCP exchanges: family, lport, rport, bytes each way, from the client's side
    "tcp_refused": 0,
    "tcp_reset": [],  # reset connections: lport, rport, kind (econnreset or epipe), what the client saw
    "udp": [],  # UDP exchanges: name, client lport, server port, datagrams, bytes each way
    "dns": {"lport": 0, "queries": 0, "responses": 0, "names": []},
    "tls": {"connections": [], "error": ""},  # lport, rport of each TLS connection
}


def recv_exactly(sock, n):
    buf = bytearray()
    while len(buf) < n:
        chunk = sock.recv(min(65536, n - len(buf)))
        if not chunk:
            break
        buf += chunk
    return bytes(buf)


def recv_until_eof(sock):
    while sock.recv(65536):
        pass


def listen_tcp(family):
    srv = socket.socket(family, socket.SOCK_STREAM)
    srv.bind((LOOPBACK[family], 0))
    srv.listen(16)
    return srv


def serve_tcp(srv, handler, count):
    def run():
        try:
            for _ in range(count):
                conn, _ = srv.accept()
                conn.settimeout(TIMEOUT)
                with conn:
                    handler(conn)
        finally:
            # closing the listener makes any client still waiting fail fast
            srv.close()

    srv.settimeout(TIMEOUT)
    t = threading.Thread(target=run, daemon=True)
    t.start()
    return t


def tcp_client(family, port):
    c = socket.socket(family, socket.SOCK_STREAM)
    c.settimeout(TIMEOUT)
    c.connect((LOOPBACK[family], port))
    return c


def tcp_exchanges(family, count):
    """connection i sends 4 KiB * (i+1) and gets 1 KiB * (i+1) back

    The client then sends one byte to say it has the reply. The server closes
    once it has that byte, and the client closes once it has the server's FIN,
    so neither side has anything in flight towards it when it closes.
    """

    def handler(conn):
        want, reply = struct.unpack("!II", recv_exactly(conn, 8))
        recv_exactly(conn, want)
        conn.sendall(b"r" * reply)
        recv_exactly(conn, 1)

    srv = listen_tcp(family)
    port = srv.getsockname()[1]
    t = serve_tcp(srv, handler, count)
    for i in range(count):
        send, reply = 4096 * (i + 1), 1024 * (i + 1)
        with tcp_client(family, port) as c:
            c.sendall(struct.pack("!II", send, reply) + b"s" * send)
            got = recv_exactly(c, reply)
            c.sendall(b"d")
            recv_until_eof(c)
            summary["tcp"].append(
                {
                    "family": FAMILY_NAME[family],
                    "lport": c.getsockname()[1],
                    "rport": port,
                    "sent": 8 + send + 1,
                    "recv": len(got),
                }
            )
    t.join(TIMEOUT)


def free_port(family, kind):
    """a port nothing listens on: bind one, then release it"""
    with socket.socket(family, kind) as s:
        s.bind((LOOPBACK[family], 0))
        return s.getsockname()[1]


def tcp_refused(family, count):
    for _ in range(count):
        port = free_port(family, socket.SOCK_STREAM)
        with socket.socket(family, socket.SOCK_STREAM) as c:
            c.settimeout(TIMEOUT)
            try:
                c.connect((LOOPBACK[family], port))
            except ConnectionRefusedError:
                summary["tcp_refused"] += 1


def tcp_state(sock):
    """the socket's TCP state, from TCP_INFO, which (unlike SO_ERROR) has no side effect"""
    return sock.getsockopt(socket.IPPROTO_TCP, socket.TCP_INFO, 104)[0]


TCP_CLOSE = 7


def wait_for_reset(sock):
    """wait until the server's reset has closed the socket; True if it did"""
    for _ in range(int(TIMEOUT / 0.01)):
        if tcp_state(sock) == TCP_CLOSE:
            return True
        time.sleep(0.01)
    return False


def tcp_reset(kind, count):
    """the server resets each connection (SO_LINGER 0) once it has the client's 1 KiB

    econnreset: the reset reaches an established client. The kernel sets the
    socket error to ECONNRESET and calls tcp_done, where the tracers record the
    connection as failed with ECONNRESET, whatever the client does next.
    epipe: the server sends its FIN first, so the reset reaches a client in
    CLOSE_WAIT, which the kernel reports to the client's next write as EPIPE.
    The tracers don't record EPIPE as a failure; the case is there to compare
    how both handle a reset in CLOSE_WAIT.
    """

    def handler(conn):
        recv_exactly(conn, 1024)
        if kind == "epipe":
            conn.shutdown(socket.SHUT_WR)
            recv_exactly(conn, 1)
        conn.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))

    srv = listen_tcp(socket.AF_INET)
    port = srv.getsockname()[1]
    t = serve_tcp(srv, handler, count)
    for _ in range(count):
        with tcp_client(socket.AF_INET, port) as c:
            lport = c.getsockname()[1]
            c.sendall(b"x" * 1024)
            seen = "none"
            if kind == "epipe":
                try:
                    recv_until_eof(c)
                    c.sendall(b"k")
                    # the reset follows the server reading "k"; nothing more is
                    # sent until it has arrived
                    if wait_for_reset(c):
                        c.sendall(b"z")
                except BrokenPipeError:
                    seen = "epipe"
                except ConnectionResetError:
                    seen = "econnreset"
            elif wait_for_reset(c):
                seen = "reset"
            summary["tcp_reset"].append({"lport": lport, "rport": port, "kind": kind, "seen": seen})
    t.join(TIMEOUT)


def udp_exchange(name, server_family, server_addr, client_family, target, datagrams, v6only=None):
    """a server that echoes each datagram back, and a client that sends datagrams of different sizes"""
    srv = socket.socket(server_family, socket.SOCK_DGRAM)
    if v6only is not None:
        srv.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1 if v6only else 0)
    srv.bind((server_addr, 0))
    port = srv.getsockname()[1]
    srv.settimeout(TIMEOUT)

    def run():
        for _ in range(datagrams):
            data, peer = srv.recvfrom(65536)
            srv.sendto(data, peer)

    t = threading.Thread(target=run, daemon=True)
    t.start()
    sent = recv = 0
    with socket.socket(client_family, socket.SOCK_DGRAM) as c:
        c.settimeout(TIMEOUT)
        for i in range(datagrams):
            payload = b"u" * (100 * (i + 1))
            c.sendto(payload, (target, port))
            data, _ = c.recvfrom(65536)
            sent += len(payload)
            recv += len(data)
        lport = c.getsockname()[1]
    t.join(TIMEOUT)
    srv.close()
    summary["udp"].append(
        {"name": name, "lport": lport, "rport": port, "datagrams": datagrams, "sent": sent, "recv": recv}
    )


def dns_query(name, qid):
    labels = b"".join(bytes([len(p)]) + p.encode() for p in name.split("."))
    # header: id, flags (recursion desired), 1 question; question: name, type A, class IN
    return struct.pack("!HHHHHH", qid, 0x0100, 1, 0, 0, 0) + labels + b"\x00" + struct.pack("!HH", 1, 1)


def dns_queries():
    """queries to the local stub resolver: one name it answers, one it can't"""
    names = ["localhost", "fentry-parity.invalid"]
    summary["dns"]["names"] = names
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as c:
        c.settimeout(3)
        for i, name in enumerate(names * 2):
            c.sendto(dns_query(name, 0x5000 + i), ("127.0.0.53", 53))
            summary["dns"]["lport"] = c.getsockname()[1]
            summary["dns"]["queries"] += 1
            try:
                c.recvfrom(4096)
                summary["dns"]["responses"] += 1
            except OSError:
                pass


def tls_exchanges(count):
    """TLS connections, closed the same quiet way as the plain TCP ones"""
    tmp = tempfile.mkdtemp()
    cert, key = os.path.join(tmp, "cert.pem"), os.path.join(tmp, "key.pem")
    try:
        subprocess.run(
            [
                "openssl",
                "req",
                "-x509",
                "-newkey",
                "rsa:2048",
                "-nodes",
                "-subj",
                "/CN=fentry-parity",
                "-days",
                "1",
                "-keyout",
                key,
                "-out",
                cert,
            ],
            check=True,
            capture_output=True,
        )
    except (OSError, subprocess.CalledProcessError) as e:
        summary["tls"]["error"] = "openssl: %s" % e
        return

    server_ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    server_ctx.load_cert_chain(cert, key)
    client_ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    client_ctx.check_hostname = False
    client_ctx.verify_mode = ssl.CERT_NONE

    def handler(conn):
        with server_ctx.wrap_socket(conn, server_side=True) as s:
            recv_exactly(s, 2048)
            s.sendall(b"t" * 4096)
            recv_exactly(s, 1)

    srv = listen_tcp(socket.AF_INET)
    port = srv.getsockname()[1]
    t = serve_tcp(srv, handler, count)
    try:
        for _ in range(count):
            with tcp_client(socket.AF_INET, port) as raw:
                lport = raw.getsockname()[1]
                with client_ctx.wrap_socket(raw, server_hostname="fentry-parity") as s:
                    s.sendall(b"c" * 2048)
                    recv_exactly(s, 4096)
                    s.sendall(b"d")
                    # the server closes without a close_notify, which reads as EOF
                    recv_until_eof(s)
                summary["tls"]["connections"].append({"lport": lport, "rport": port})
    except (OSError, ssl.SSLError) as e:
        summary["tls"]["error"] = "tls: %s" % e
    t.join(TIMEOUT)


def main():
    tcp_exchanges(socket.AF_INET, 8)
    tcp_exchanges(socket.AF_INET6, 4)
    tcp_refused(socket.AF_INET, 3)
    tcp_refused(socket.AF_INET6, 2)
    tcp_reset("econnreset", 2)
    tcp_reset("epipe", 2)
    udp_exchange("udp4", socket.AF_INET, "127.0.0.1", socket.AF_INET, "127.0.0.1", 5)
    udp_exchange("udp6", socket.AF_INET6, "::1", socket.AF_INET6, "::1", 5)
    # IPv4 client to a dual-stack IPv6 server, which replies to the v4-mapped peer
    udp_exchange("udp-dual-stack", socket.AF_INET6, "::", socket.AF_INET, "127.0.0.1", 5, v6only=False)
    dns_queries()
    tls_exchanges(3)
    print(json.dumps(summary))


if __name__ == "__main__":
    main()
