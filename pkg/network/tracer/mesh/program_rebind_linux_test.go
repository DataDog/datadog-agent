// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package mesh

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// Two client sockets plus a shared listener port, printed as "READY <sport_a> <sport_b> <dport>".
const mockConnPairSetup = `
#include <arpa/inet.h>
#include <netinet/in.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

static int srv;
static struct sockaddr_in srv_addr;

static void setup_listener(void) {
	srv = socket(AF_INET, SOCK_STREAM, 0);
	int one = 1;
	setsockopt(srv, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
	srv_addr.sin_family = AF_INET;
	srv_addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
	srv_addr.sin_port = 0;
	if (bind(srv, (struct sockaddr *)&srv_addr, sizeof(srv_addr)) != 0) exit(1);
	if (listen(srv, 4) != 0) exit(2);
	socklen_t alen = sizeof(srv_addr);
	getsockname(srv, (struct sockaddr *)&srv_addr, &alen);
}

static uint16_t open_conn(int *cli, int *peer) {
	*cli = socket(AF_INET, SOCK_STREAM, 0);
	if (connect(*cli, (struct sockaddr *)&srv_addr, sizeof(srv_addr)) != 0) exit(3);
	*peer = accept(srv, NULL, NULL);
	if (*peer < 0) exit(4);
	struct sockaddr_in caddr = {0};
	socklen_t clen = sizeof(caddr);
	getsockname(*cli, (struct sockaddr *)&caddr, &clen);
	return ntohs(caddr.sin_port);
}

static void wait_go(void) {
	char line[16];
	if (!fgets(line, sizeof(line), stdin)) exit(5);
}
`

const mockEnvoyReuseSrc = mockConnPairSetup + `
typedef struct { int fd; } fake_ssl_t;

__attribute__((noinline))
int SSL_do_handshake(void *ssl) { asm volatile("" : : "r"(ssl) : "memory"); return 1; }

__attribute__((noinline))
int SSL_write(void *ssl, const void *buf, int num) {
	fake_ssl_t *s = (fake_ssl_t *)ssl;
	return (int)send(s->fd, buf, (size_t)num, 0);
}

__attribute__((noinline))
int SSL_read(void *ssl, void *buf, int num) {
	fake_ssl_t *s = (fake_ssl_t *)ssl;
	return (int)recv(s->fd, buf, (size_t)num, 0);
}

__attribute__((noinline))
int SSL_shutdown(void *ssl) { asm volatile("" : : "r"(ssl) : "memory"); return 1; }

__attribute__((noinline))
void SSL_free(void *ssl) { asm volatile("" : : "r"(ssl) : "memory"); }

int main(void) {
	// One SSL* address reused by a second connection without SSL_shutdown/SSL_free.
	fake_ssl_t ssl = { .fd = -1 };
	setup_listener();
	int cli_a, peer_a, cli_b, peer_b;
	uint16_t sport_a = open_conn(&cli_a, &peer_a);
	uint16_t sport_b = open_conn(&cli_b, &peer_b);
	printf("READY %u %u %u\n", sport_a, sport_b, ntohs(srv_addr.sin_port));
	fflush(stdout);
	wait_go();

	char tmp[64];
	ssl.fd = cli_a;
	SSL_write(&ssl, "ENVOY_ON_A", 10);
	recv(peer_a, tmp, 10, 0);

	ssl.fd = cli_b;
	SSL_write(&ssl, "ENVOY_ON_B", 10);
	recv(peer_b, tmp, 10, 0);

	// Socket closes with no SSL_free: tcp_close must drop the binding.
	close(cli_b);
	close(peer_b);
	close(cli_a);
	close(peer_a);
	close(srv);
	return 0;
}
`

const mockZtunnelReuseSrc = mockConnPairSetup + `
__attribute__((noinline))
int aws_lc_0_46_0_EVP_AEAD_CTX_seal(
	const void *ctx, uint8_t *out, size_t *out_len, size_t max_out_len,
	const uint8_t *nonce, size_t nonce_len,
	const uint8_t *in, size_t in_len,
	const uint8_t *ad, size_t ad_len
) {
	(void)ctx; (void)max_out_len; (void)nonce; (void)nonce_len; (void)ad_len;
	// Real AEADs read ad; without this, GCC 15 sinks the caller's ad stores past the call.
	asm volatile("" : : "r"(ad), "r"(in) : "memory");
	for (size_t i = 0; i < in_len; i++) out[i] = in[i] ^ 0x5A;
	for (size_t i = 0; i < 16; i++) out[in_len + i] = (uint8_t)(0xA0 + i);
	*out_len = in_len + 16;
	return 1;
}

__attribute__((noinline))
int aws_lc_0_46_0_EVP_AEAD_CTX_open(
	const void *ctx, uint8_t *out, size_t *out_len, size_t max_out_len,
	const uint8_t *nonce, size_t nonce_len,
	const uint8_t *in, size_t in_len,
	const uint8_t *ad, size_t ad_len
) {
	(void)ctx; (void)max_out_len; (void)nonce; (void)nonce_len; (void)ad_len;
	asm volatile("" : : "r"(ad), "r"(in) : "memory");
	if (in_len < 16) return 0;
	size_t plen = in_len - 16;
	for (size_t i = 0; i < plen; i++) out[i] = in[i] ^ 0x5A;
	*out_len = plen;
	return 1;
}

static uint8_t nonce[12] = {1,2,3,4,5,6,7,8,9,10,11,12};

static void seal_send(void *ctx, int cli, int peer, const char *msg) {
	uint8_t ct[256], wire[512];
	size_t len = strlen(msg), out_len = 0;
	uint8_t ad[5] = {0x17, 0x03, 0x03, 0x00, (uint8_t)(len + 16)};
	aws_lc_0_46_0_EVP_AEAD_CTX_seal(ctx, ct, &out_len, sizeof(ct), nonce, 12, (const uint8_t *)msg, len, ad, 5);
	memcpy(wire, ad, 5);
	memcpy(wire + 5, ct, out_len);
	send(cli, wire, 5 + out_len, 0);
	recv(peer, wire, 5 + out_len, 0);
}

static void recv_open(void *ctx, int cli, int peer, const char *msg) {
	uint8_t wire[512], pt[256];
	size_t len = strlen(msg), out_len = 0;
	memcpy(wire, (uint8_t[5]){0x17, 0x03, 0x03, 0x00, (uint8_t)(len + 16)}, 5);
	for (size_t i = 0; i < len; i++) wire[5 + i] = ((uint8_t)msg[i]) ^ 0x5A;
	for (size_t i = 0; i < 16; i++) wire[5 + len + i] = (uint8_t)(0xA0 + i);
	send(peer, wire, 5 + len + 16, 0);
	ssize_t n = recv(cli, wire, sizeof(wire), 0);
	if (n >= 21) {
		aws_lc_0_46_0_EVP_AEAD_CTX_open(ctx, pt, &out_len, sizeof(pt), nonce, 12, wire + 5, (size_t)(n - 5), wire, 5);
	}
}

int main(void) {
	// AEAD ctx addresses reused across connections without a close_notify. Distinct stack
	// values: zeroed never-written statics can be folded into one address by the compiler.
	int rx_ctx = 11, tx_ctx = 12, ku_ctx1 = 13, ku_ctx2 = 14;
	setup_listener();
	int cli_a, peer_a, cli_b, peer_b;
	uint16_t sport_a = open_conn(&cli_a, &peer_a);
	uint16_t sport_b = open_conn(&cli_b, &peer_b);
	printf("READY %u %u %u\n", sport_a, sport_b, ntohs(srv_addr.sin_port));
	fflush(stdout);
	wait_go();

	// RX: ctx bound to A, then reused on B while A is still open (fingerprint rebind).
	recv_open(&rx_ctx, cli_a, peer_a, "ZT_RX_ON_A\x17");
	recv_open(&rx_ctx, cli_b, peer_b, "ZT_RX_ON_B\x17");

	// TX: ctx bound to A, A closes without close_notify, ctx reused on B.
	seal_send(&tx_ctx, cli_a, peer_a, "ZT_TX_ON_A\x17");
	close(cli_a);
	close(peer_a);
	seal_send(&tx_ctx, cli_b, peer_b, "ZT_TX_ON_B1\x17");
	seal_send(&tx_ctx, cli_b, peer_b, "ZT_TX_ON_B2\x17");

	// KeyUpdate: ctx1 then ctx2 on C, C closes, ctx1's address is reused on B.
	int cli_c, peer_c;
	open_conn(&cli_c, &peer_c);
	seal_send(&ku_ctx1, cli_c, peer_c, "ZT_KU1_ON_C\x17");
	seal_send(&ku_ctx2, cli_c, peer_c, "ZT_KU2_ON_C\x17");
	close(cli_c);
	close(peer_c);
	seal_send(&ku_ctx1, cli_b, peer_b, "ZT_KU1_ON_B1\x17");
	seal_send(&ku_ctx1, cli_b, peer_b, "ZT_KU1_ON_B2\x17");

	close(cli_b);
	close(peer_b);
	close(srv);
	return 0;
}
`

type eventRecorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *eventRecorder) onEvent(ev Event) {
	copied := Event{Header: ev.Header}
	if len(ev.Payload) > 0 {
		copied.Payload = append([]byte(nil), ev.Payload...)
	}
	r.mu.Lock()
	r.events = append(r.events, copied)
	r.mu.Unlock()
}

func (r *eventRecorder) snapshot() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Event(nil), r.events...)
}

// runReuseMock starts the mock, waits for attachment, runs it to completion and returns
// its pid and the client ports of connections A and B.
func runReuseMock(t *testing.T, cm *CaptureManager, pm *testProcessMonitor, binPath string, ptype ProxyType, minProbes uint64) (uint32, uint16, uint16) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())

	scanner := bufio.NewScanner(stdout)
	require.True(t, scanner.Scan(), "mock did not print READY")
	parts := strings.Fields(scanner.Text())
	require.Len(t, parts, 4)
	require.Equal(t, "READY", parts[0])
	sportA, err := strconv.Atoi(parts[1])
	require.NoError(t, err)
	sportB, err := strconv.Atoi(parts[2])
	require.NoError(t, err)

	pid := uint32(cmd.Process.Pid)
	pm.notifyExec(pid)
	require.Eventually(t, func() bool {
		return cm.TrackedPIDs()[pid] == ptype && cm.AttachedProbeCount() >= minProbes
	}, 5*time.Second, 20*time.Millisecond)

	_, err = fmt.Fprintln(stdin, "GO")
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
	pm.notifyExit(pid)
	return pid, uint16(sportA), uint16(sportB)
}

func boundToSport(ev Event, sport uint16) bool {
	return (ev.Header.Flags&FlagTupleBound) != 0 && ev.Header.Tuple.ToConnKey().Sport == sport
}

func TestCaptureManagerEnvoyHandleReuse(t *testing.T) {
	ebpfCfg := requireEBPFTestEnv(t)
	binPath := compileMockBinary(t, "mock-envoy-reuse", mockEnvoyReuseSrc)

	rec := &eventRecorder{}
	pm := &testProcessMonitor{}
	cm, err := NewCaptureManager(CaptureConfig{
		EbpfConfig:      ebpfCfg,
		EnableEnvoy:     true,
		EnvoyBinaryName: "mock-envoy-reuse",
		RingBufferSize:  1 * 1024 * 1024,
		ProcRoot:        kernel.ProcFSRoot(),
		ProcessMonitor:  pm,
	}, rec.onEvent)
	require.NoError(t, err)
	require.NoError(t, cm.Start())
	defer cm.Stop()

	pid, sportA, sportB := runReuseMock(t, cm, pm, binPath, ProxyTypeEnvoy, 8)

	require.Eventually(t, func() bool {
		var gotA, gotB, gotSockClose bool
		for _, ev := range rec.snapshot() {
			if ev.Header.Pid != pid {
				continue
			}
			switch ev.Header.EventType {
			case EventTypeData:
				switch string(ev.Payload) {
				case "ENVOY_ON_A":
					gotA = boundToSport(ev, sportA)
				case "ENVOY_ON_B":
					gotB = boundToSport(ev, sportB)
				}
			case EventTypeClose:
				if (ev.Header.Flags&FlagSockClose) != 0 && boundToSport(ev, sportB) {
					gotSockClose = true
				}
			}
		}
		return gotA && gotB && gotSockClose
	}, 5*time.Second, 25*time.Millisecond, "reused SSL* must follow the live socket and unbind on tcp_close")

	stats := cm.Stats()
	assert.GreaterOrEqual(t, stats.HandleRebinds, uint64(1))
	assert.GreaterOrEqual(t, stats.SockCloseUnbinds, uint64(1))
}

func TestCaptureManagerZtunnelHandleReuse(t *testing.T) {
	ebpfCfg := requireEBPFTestEnv(t)
	binPath := compileMockBinary(t, "mock-ztunnel-reuse", mockZtunnelReuseSrc)

	rec := &eventRecorder{}
	pm := &testProcessMonitor{}
	cm, err := NewCaptureManager(CaptureConfig{
		EbpfConfig:        ebpfCfg,
		EnableZtunnel:     true,
		ZtunnelBinaryName: "mock-ztunnel-reuse",
		HBONEPort:         0, // allow ephemeral loopback port in unit test
		RingBufferSize:    1 * 1024 * 1024,
		ProcRoot:          kernel.ProcFSRoot(),
		ProcessMonitor:    pm,
	}, rec.onEvent)
	require.NoError(t, err)
	require.NoError(t, cm.Start())
	defer cm.Stop()

	pid, sportA, sportB := runReuseMock(t, cm, pm, binPath, ProxyTypeZtunnel, 4)

	type ztunnelReuseState struct {
		RxA, RxB, TxClosedA, TxBindB, TxB2, KeyUpdateB bool
	}
	check := func() ztunnelReuseState {
		var st ztunnelReuseState
		var txCtx uint64
		for _, ev := range rec.snapshot() {
			if ev.Header.Pid != pid {
				continue
			}
			switch ev.Header.EventType {
			case EventTypeData:
				switch string(ev.Payload) {
				case "ZT_RX_ON_A":
					st.RxA = boundToSport(ev, sportA)
				case "ZT_RX_ON_B":
					st.RxB = boundToSport(ev, sportB)
				case "ZT_TX_ON_A":
					txCtx = ev.Header.HandlePtr
				case "ZT_TX_ON_B2":
					st.TxB2 = boundToSport(ev, sportB)
				case "ZT_KU1_ON_B2":
					// The superseded ctx must not keep connection C's tuple.
					st.KeyUpdateB = boundToSport(ev, sportB)
				}
			case EventTypeClose:
				if (ev.Header.Flags&FlagSockClose) != 0 && ev.Header.Dir == DirectionTX && boundToSport(ev, sportA) {
					st.TxClosedA = true
				}
			case EventTypeBind:
				if txCtx != 0 && ev.Header.HandlePtr == txCtx && boundToSport(ev, sportB) {
					st.TxBindB = true
				}
			}
		}
		return st
	}
	ok := assert.Eventually(t, func() bool {
		st := check()
		return st.RxA && st.RxB && st.TxClosedA && st.TxBindB && st.TxB2 && st.KeyUpdateB
	}, 5*time.Second, 25*time.Millisecond, "reused AEAD ctx must follow the live socket")
	if !ok {
		t.Logf("state: %+v (sport A=%d B=%d)", check(), sportA, sportB)
		t.Logf("stats: %+v", cm.Stats())
		for _, ev := range rec.snapshot() {
			if ev.Header.Pid != pid {
				continue
			}
			t.Logf("event type=%d dir=%d flags=%#x handle=%#x sport=%d dport=%d payload=%q",
				ev.Header.EventType, ev.Header.Dir, ev.Header.Flags, ev.Header.HandlePtr,
				ev.Header.Tuple.Sport, ev.Header.Tuple.Dport, ev.Payload)
		}
		t.FailNow()
	}

	stats := cm.Stats()
	assert.GreaterOrEqual(t, stats.HandleRebinds, uint64(1))
	assert.GreaterOrEqual(t, stats.SockCloseUnbinds, uint64(1))
	assert.Equal(t, uint64(0), stats.EventsDropped)
}
