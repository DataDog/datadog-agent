// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package mesh

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/uprobes"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

type testProcessMonitor struct {
	mu      sync.Mutex
	execCBs []func(uint32)
	exitCBs []func(uint32)
}

var _ uprobes.ProcessMonitor = &testProcessMonitor{}

func (m *testProcessMonitor) SubscribeExec(cb func(uint32)) func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.execCBs = append(m.execCBs, cb)
	idx := len(m.execCBs) - 1
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.execCBs[idx] = nil
	}
}

func (m *testProcessMonitor) SubscribeExit(cb func(uint32)) func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exitCBs = append(m.exitCBs, cb)
	idx := len(m.exitCBs) - 1
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.exitCBs[idx] = nil
	}
}

func (m *testProcessMonitor) notifyExec(pid uint32) {
	m.mu.Lock()
	cbs := append([]func(uint32){}, m.execCBs...)
	m.mu.Unlock()
	for _, cb := range cbs {
		if cb != nil {
			cb(pid)
		}
	}
}

func (m *testProcessMonitor) notifyExit(pid uint32) {
	m.mu.Lock()
	cbs := append([]func(uint32){}, m.exitCBs...)
	m.mu.Unlock()
	for _, cb := range cbs {
		if cb != nil {
			cb(pid)
		}
	}
}

func requireEBPFTestEnv(t *testing.T) *ddebpf.Config {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires root privileges for eBPF uprobe/kprobe integration test")
	}
	if err := ValidateSupported(); err != nil {
		t.Skipf("kernel does not support mesh stitching: %v", err)
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("C compiler (cc) not available on PATH")
	}
	return ddebpf.NewConfig()
}

func compileMockBinary(t *testing.T, name, src string) string {
	t.Helper()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, name+".c")
	binPath := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(srcPath, []byte(src), 0o600))
	cmd := exec.Command("cc", "-O1", "-fno-inline", "-g", "-o", binPath, srcPath)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "compile %s failed: %s", name, string(out))
	return binPath
}

const mockEnvoySrc = `
#include <arpa/inet.h>
#include <netinet/in.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

typedef struct { int fd; } fake_ssl_t;

__attribute__((noinline))
int SSL_do_handshake(void *ssl) {
	fake_ssl_t *s = (fake_ssl_t *)ssl;
	const char hs[] = "HS";
	if (send(s->fd, hs, 2, 0) != 2) return -1;
	return 1;
}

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
int SSL_shutdown(void *ssl) {
	asm volatile("" : : "r"(ssl) : "memory");
	return 1;
}

__attribute__((noinline))
void SSL_free(void *ssl) {
	asm volatile("" : : "r"(ssl) : "memory");
}

int main(void) {
	int srv = socket(AF_INET, SOCK_STREAM, 0);
	int one = 1;
	setsockopt(srv, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
	struct sockaddr_in addr = {0};
	addr.sin_family = AF_INET;
	addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
	addr.sin_port = 0;
	if (bind(srv, (struct sockaddr *)&addr, sizeof(addr)) != 0) return 1;
	if (listen(srv, 1) != 0) return 2;
	socklen_t alen = sizeof(addr);
	getsockname(srv, (struct sockaddr *)&addr, &alen);
	uint16_t dport = ntohs(addr.sin_port);

	int cli = socket(AF_INET, SOCK_STREAM, 0);
	if (connect(cli, (struct sockaddr *)&addr, sizeof(addr)) != 0) return 3;
	int peer = accept(srv, NULL, NULL);
	if (peer < 0) return 4;

	struct sockaddr_in caddr = {0};
	socklen_t clen = sizeof(caddr);
	getsockname(cli, (struct sockaddr *)&caddr, &clen);
	uint16_t sport = ntohs(caddr.sin_port);

	printf("READY %u %u\n", sport, dport);
	fflush(stdout);

	// Wait for Go test to attach uprobes and send "GO\n" on stdin.
	char line[16];
	if (!fgets(line, sizeof(line), stdin)) return 5;

	fake_ssl_t ssl = { .fd = cli };
	char tmp[64];

	SSL_do_handshake(&ssl);
	recv(peer, tmp, 2, 0);

	const char *tx_msg = "HELLO_ENVOY_TX";
	SSL_write(&ssl, tx_msg, (int)strlen(tx_msg));
	recv(peer, tmp, strlen(tx_msg), 0);

	const char *rx_msg = "HELLO_ENVOY_RX";
	send(peer, rx_msg, strlen(rx_msg), 0);
	char rbuf[64] = {0};
	SSL_read(&ssl, rbuf, (int)sizeof(rbuf));

	SSL_shutdown(&ssl);
	SSL_free(&ssl);

	close(cli);
	close(peer);
	close(srv);
	return 0;
}
`

func TestCaptureManagerEnvoyEndToEnd(t *testing.T) {
	ebpfCfg := requireEBPFTestEnv(t)
	binPath := compileMockBinary(t, "mock-envoy", mockEnvoySrc)

	var (
		mu     sync.Mutex
		events []Event
	)
	onEvent := func(ev Event) {
		copied := Event{Header: ev.Header}
		if len(ev.Payload) > 0 {
			copied.Payload = append([]byte(nil), ev.Payload...)
		}
		mu.Lock()
		events = append(events, copied)
		mu.Unlock()
	}

	pm := &testProcessMonitor{}
	cm, err := NewCaptureManager(CaptureConfig{
		EbpfConfig:      ebpfCfg,
		EnableEnvoy:     true,
		EnvoyBinaryName: "mock-envoy",
		HBONEPort:       0,
		RingBufferSize:  1 * 1024 * 1024,
		ProcRoot:        kernel.ProcFSRoot(),
		ProcessMonitor:  pm,
	}, onEvent)
	require.NoError(t, err)
	require.NoError(t, cm.Start())
	defer cm.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { _ = cmd.Wait() }()

	// Read READY <sport> <dport>
	scanner := bufio.NewScanner(stdout)
	require.True(t, scanner.Scan(), "mock-envoy did not print READY")
	parts := strings.Fields(scanner.Text())
	require.Len(t, parts, 3)
	require.Equal(t, "READY", parts[0])
	sport, err := strconv.Atoi(parts[1])
	require.NoError(t, err)
	dport, err := strconv.Atoi(parts[2])
	require.NoError(t, err)

	// Notify attacher and wait until PID is tracked and all 8 mock-envoy uprobes are attached.
	pid := uint32(cmd.Process.Pid)
	pm.notifyExec(pid)
	require.Eventually(t, func() bool {
		return cm.TrackedPIDs()[pid] == ProxyTypeEnvoy && cm.AttachedProbeCount() >= 8
	}, 5*time.Second, 20*time.Millisecond)

	_, err = fmt.Fprintln(stdin, "GO")
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
	pm.notifyExit(pid)

	loopback := netip.MustParseAddr("127.0.0.1")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		var gotTX, gotRX, gotClose bool
		for _, ev := range events {
			if ev.Header.Pid != pid {
				continue
			}
			ck := ev.Header.Tuple.ToConnKey()
			switch ev.Header.EventType {
			case EventTypeData:
				if ev.Header.Dir == DirectionTX && string(ev.Payload) == "HELLO_ENVOY_TX" {
					if (ev.Header.Flags&FlagTupleBound) != 0 && ck.SrcAddr == loopback && ck.DstAddr == loopback && ck.Sport == uint16(sport) && ck.Dport == uint16(dport) {
						gotTX = true
					}
				}
				if ev.Header.Dir == DirectionRX && string(ev.Payload) == "HELLO_ENVOY_RX" {
					if (ev.Header.Flags&FlagTupleBound) != 0 && ck.SrcAddr == loopback && ck.DstAddr == loopback && ck.Sport == uint16(sport) && ck.Dport == uint16(dport) {
						gotRX = true
					}
				}
			case EventTypeClose:
				if (ev.Header.Flags&FlagTupleBound) != 0 && ck.Sport == uint16(sport) && ck.Dport == uint16(dport) {
					gotClose = true
				}
			}
		}
		return gotTX && gotRX && gotClose
	}, 5*time.Second, 25*time.Millisecond)

	stats := cm.Stats()
	assert.Equal(t, uint64(0), stats.EventsDropped)
	assert.GreaterOrEqual(t, stats.EnvoyBound, uint64(2))
}

const mockZtunnelSrc = `
#include <arpa/inet.h>
#include <netinet/in.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

// Exact 10-argument AWS-LC EVP_AEAD_CTX_seal signature.
__attribute__((noinline))
int aws_lc_0_46_0_EVP_AEAD_CTX_seal(
	const void *ctx, uint8_t *out, size_t *out_len, size_t max_out_len,
	const uint8_t *nonce, size_t nonce_len,
	const uint8_t *in, size_t in_len,
	const uint8_t *ad, size_t ad_len
) {
	(void)ctx; (void)max_out_len; (void)nonce; (void)nonce_len; (void)ad; (void)ad_len;
	// Deterministic "ciphertext": XOR each byte with 0x5A + 16-byte fake tag.
	for (size_t i = 0; i < in_len; i++) out[i] = in[i] ^ 0x5A;
	for (size_t i = 0; i < 16; i++) out[in_len + i] = (uint8_t)(0xA0 + i);
	*out_len = in_len + 16;
	return 1;
}

// Exact 13-argument AWS-LC EVP_AEAD_CTX_seal_scatter signature.
__attribute__((noinline))
int aws_lc_0_46_0_EVP_AEAD_CTX_seal_scatter(
	const void *ctx, uint8_t *out, uint8_t *out_tag, size_t *out_tag_len, size_t max_out_tag_len,
	const uint8_t *nonce, size_t nonce_len,
	const uint8_t *in, size_t in_len,
	const uint8_t *extra_in, size_t extra_in_len,
	const uint8_t *ad, size_t ad_len
) {
	(void)ctx; (void)max_out_tag_len; (void)nonce; (void)nonce_len;
	(void)extra_in; (void)extra_in_len; (void)ad; (void)ad_len;
	for (size_t i = 0; i < in_len; i++) out[i] = in[i] ^ 0x3C;
	for (size_t i = 0; i < 16; i++) out_tag[i] = (uint8_t)(0xB0 + i);
	*out_tag_len = 16;
	return 1;
}

// Exact 10-argument AWS-LC EVP_AEAD_CTX_open signature.
__attribute__((noinline))
int aws_lc_0_46_0_EVP_AEAD_CTX_open(
	const void *ctx, uint8_t *out, size_t *out_len, size_t max_out_len,
	const uint8_t *nonce, size_t nonce_len,
	const uint8_t *in, size_t in_len,
	const uint8_t *ad, size_t ad_len
) {
	(void)ctx; (void)max_out_len; (void)nonce; (void)nonce_len; (void)ad; (void)ad_len;
	if (in_len < 16) return 0;
	size_t plen = in_len - 16;
	for (size_t i = 0; i < plen; i++) out[i] = in[i] ^ 0x5A;
	*out_len = plen;
	return 1;
}

static void send_tls_record(int fd, const uint8_t ad[5], const uint8_t *ct, size_t ct_len) {
	uint8_t wire[512];
	memcpy(wire, ad, 5);
	memcpy(wire + 5, ct, ct_len);
	send(fd, wire, 5 + ct_len, 0);
}

int main(void) {
	int srv = socket(AF_INET, SOCK_STREAM, 0);
	int one = 1;
	setsockopt(srv, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
	struct sockaddr_in addr = {0};
	addr.sin_family = AF_INET;
	addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
	addr.sin_port = 0;
	if (bind(srv, (struct sockaddr *)&addr, sizeof(addr)) != 0) return 1;
	if (listen(srv, 1) != 0) return 2;
	socklen_t alen = sizeof(addr);
	getsockname(srv, (struct sockaddr *)&addr, &alen);
	uint16_t dport = ntohs(addr.sin_port);

	int cli = socket(AF_INET, SOCK_STREAM, 0);
	if (connect(cli, (struct sockaddr *)&addr, sizeof(addr)) != 0) return 3;
	int peer = accept(srv, NULL, NULL);
	if (peer < 0) return 4;

	struct sockaddr_in caddr = {0};
	socklen_t clen = sizeof(caddr);
	getsockname(cli, (struct sockaddr *)&caddr, &clen);
	uint16_t sport = ntohs(caddr.sin_port);

	printf("READY %u %u\n", sport, dport);
	fflush(stdout);

	char line[16];
	if (!fgets(line, sizeof(line), stdin)) return 5;

	uint8_t nonce[12] = {1,2,3,4,5,6,7,8,9,10,11,12};
	uint8_t ct[256], tag[16], pt_out[256], wire[512];
	size_t out_len = 0, tag_len = 0;

	int tx_ctx1 = 1, tx_ctx2 = 2, rx_ctx = 3;

	// 1. TX seal call #1 (triggers EventTypeBind when tcp_sendmsg matches fingerprint)
	const char *m1 = "ZTUNNEL_SEAL_ONE\x17";
	size_t m1_len = strlen(m1);
	uint8_t ad1[5] = {0x17, 0x03, 0x03, 0x00, (uint8_t)(m1_len + 16)};
	aws_lc_0_46_0_EVP_AEAD_CTX_seal(&tx_ctx1, ct, &out_len, sizeof(ct), nonce, 12, (const uint8_t *)m1, m1_len, ad1, 5);
	send_tls_record(cli, ad1, ct, out_len);
	recv(peer, wire, 5 + out_len, 0);

	// 2. TX seal call #2 (ctx1 already bound -> fast path FlagTupleBound directly)
	const char *m2 = "ZTUNNEL_SEAL_TWO\x17";
	size_t m2_len = strlen(m2);
	uint8_t ad2[5] = {0x17, 0x03, 0x03, 0x00, (uint8_t)(m2_len + 16)};
	aws_lc_0_46_0_EVP_AEAD_CTX_seal(&tx_ctx1, ct, &out_len, sizeof(ct), nonce, 12, (const uint8_t *)m2, m2_len, ad2, 5);
	send_tls_record(cli, ad2, ct, out_len);
	recv(peer, wire, 5 + out_len, 0);

	// 3. TX seal_scatter (13-arg ABI verification on ctx2)
	const char *m3 = "ZTUNNEL_SCATTER!\x17";
	size_t m3_len = strlen(m3);
	uint8_t ad3[5] = {0x17, 0x03, 0x03, 0x00, (uint8_t)(m3_len + 16)};
	aws_lc_0_46_0_EVP_AEAD_CTX_seal_scatter(&tx_ctx2, ct, tag, &tag_len, sizeof(tag), nonce, 12,
		(const uint8_t *)m3, m3_len, NULL, 0, ad3, 5);
	memcpy(ct + m3_len, tag, tag_len);
	send_tls_record(cli, ad3, ct, m3_len + tag_len);
	recv(peer, wire, 5 + m3_len + tag_len, 0);

	// 4. RX open (peer sends TLS 1.3 record -> cli recv() -> open() binds on call #1!)
	const char *rxm = "ZTUNNEL_OPEN_RX!\x17";
	size_t rxm_len = strlen(rxm);
	uint8_t ad4[5] = {0x17, 0x03, 0x03, 0x00, (uint8_t)(rxm_len + 16)};
	for (size_t i = 0; i < rxm_len; i++) ct[i] = ((uint8_t)rxm[i]) ^ 0x5A;
	for (size_t i = 0; i < 16; i++) ct[rxm_len + i] = (uint8_t)(0xA0 + i);
	send_tls_record(peer, ad4, ct, rxm_len + 16);
	ssize_t n = recv(cli, wire, sizeof(wire), 0);
	if (n >= 21) {
		aws_lc_0_46_0_EVP_AEAD_CTX_open(&rx_ctx, pt_out, &out_len, sizeof(pt_out), nonce, 12,
			wire + 5, (size_t)(n - 5), wire, 5);
	}

	// 5. RX TLS 1.3 close_notify alert (inner content type 0x15 -> EventTypeClose)
	uint8_t alert_pt[3] = {0x01, 0x00, 0x15};
	uint8_t ad5[5] = {0x17, 0x03, 0x03, 0x00, 19};
	for (size_t i = 0; i < 3; i++) ct[i] = alert_pt[i] ^ 0x5A;
	for (size_t i = 0; i < 16; i++) ct[3 + i] = (uint8_t)(0xA0 + i);
	send_tls_record(peer, ad5, ct, 19);
	n = recv(cli, wire, sizeof(wire), 0);
	if (n >= 21) {
		aws_lc_0_46_0_EVP_AEAD_CTX_open(&rx_ctx, pt_out, &out_len, sizeof(pt_out), nonce, 12,
			wire + 5, (size_t)(n - 5), wire, 5);
	}

	close(cli);
	close(peer);
	close(srv);
	return 0;
}
`

func TestCaptureManagerZtunnelEndToEnd(t *testing.T) {
	ebpfCfg := requireEBPFTestEnv(t)
	binPath := compileMockBinary(t, "mock-ztunnel", mockZtunnelSrc)

	var (
		mu     sync.Mutex
		events []Event
	)
	onEvent := func(ev Event) {
		copied := Event{Header: ev.Header}
		if len(ev.Payload) > 0 {
			copied.Payload = append([]byte(nil), ev.Payload...)
		}
		mu.Lock()
		events = append(events, copied)
		mu.Unlock()
	}

	pm := &testProcessMonitor{}
	cm, err := NewCaptureManager(CaptureConfig{
		EbpfConfig:        ebpfCfg,
		EnableZtunnel:     true,
		ZtunnelBinaryName: "mock-ztunnel",
		HBONEPort:         0, // allow ephemeral loopback port in unit test
		RingBufferSize:    1 * 1024 * 1024,
		ProcRoot:          kernel.ProcFSRoot(),
		ProcessMonitor:    pm,
	}, onEvent)
	require.NoError(t, err)
	require.NoError(t, cm.Start())
	defer cm.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { _ = cmd.Wait() }()

	scanner := bufio.NewScanner(stdout)
	require.True(t, scanner.Scan(), "mock-ztunnel did not print READY")
	parts := strings.Fields(scanner.Text())
	require.Len(t, parts, 3)
	require.Equal(t, "READY", parts[0])
	sport, err := strconv.Atoi(parts[1])
	require.NoError(t, err)
	dport, err := strconv.Atoi(parts[2])
	require.NoError(t, err)

	pid := uint32(cmd.Process.Pid)
	pm.notifyExec(pid)
	require.Eventually(t, func() bool {
		return cm.TrackedPIDs()[pid] == ProxyTypeZtunnel && cm.AttachedProbeCount() >= 6
	}, 5*time.Second, 20*time.Millisecond)

	_, err = fmt.Fprintln(stdin, "GO")
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
	pm.notifyExit(pid)

	loopback := netip.MustParseAddr("127.0.0.1")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		var gotSeal1, gotBind1, gotSeal2Bound, gotScatter, gotBindScatter, gotOpenRX, gotCloseNotify bool
		var ctx1, ctx2 uint64

		for _, ev := range events {
			if ev.Header.Pid != pid {
				continue
			}
			ck := ev.Header.Tuple.ToConnKey()
			tupleMatches := (ev.Header.Flags&FlagTupleBound) != 0 &&
				ck.SrcAddr == loopback && ck.DstAddr == loopback &&
				ck.Sport == uint16(sport) && ck.Dport == uint16(dport)

			switch ev.Header.EventType {
			case EventTypeData:
				switch string(ev.Payload) {
				case "ZTUNNEL_SEAL_ONE":
					gotSeal1 = true
					ctx1 = ev.Header.HandlePtr
				case "ZTUNNEL_SEAL_TWO":
					if tupleMatches {
						gotSeal2Bound = true
					}
				case "ZTUNNEL_SCATTER!":
					gotScatter = true
					ctx2 = ev.Header.HandlePtr
				case "ZTUNNEL_OPEN_RX!":
					if ev.Header.Dir == DirectionRX && tupleMatches {
						gotOpenRX = true
					}
				}
			case EventTypeBind:
				if tupleMatches && ev.Header.HandlePtr != 0 {
					if ctx1 != 0 && ev.Header.HandlePtr == ctx1 {
						gotBind1 = true
					}
					if ctx2 != 0 && ev.Header.HandlePtr == ctx2 {
						gotBindScatter = true
					}
				}
			case EventTypeClose:
				if tupleMatches && (ev.Header.Flags&FlagCloseNotify) != 0 {
					gotCloseNotify = true
				}
			}
		}
		return gotSeal1 && gotBind1 && gotSeal2Bound && gotScatter && gotBindScatter && gotOpenRX && gotCloseNotify
	}, 5*time.Second, 25*time.Millisecond)

	stats := cm.Stats()
	assert.Equal(t, uint64(0), stats.EventsDropped)
	assert.GreaterOrEqual(t, stats.TxFPMatched, uint64(2))
	assert.GreaterOrEqual(t, stats.RxFPMatched, uint64(1))
	assert.GreaterOrEqual(t, stats.ZtunnelScatter, uint64(1))
}

// mockEnvoyLeg1Src is mock-envoy acting as a sidecar capture listener: a client
// sends a plaintext HTTP/1.1 request to the capture port and the listener answers it
// with a local reply, outside any SSL_* call.
const mockEnvoyLeg1Src = `
#include <arpa/inet.h>
#include <netinet/in.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

__attribute__((noinline)) int SSL_do_handshake(void *ssl) { asm volatile("" : : "r"(ssl) : "memory"); return 1; }
__attribute__((noinline)) int SSL_write(void *ssl, const void *buf, int num) { asm volatile("" : : "r"(ssl), "r"(buf) : "memory"); return num; }
__attribute__((noinline)) int SSL_read(void *ssl, void *buf, int num) { asm volatile("" : : "r"(ssl), "r"(buf) : "memory"); return num; }
__attribute__((noinline)) int SSL_shutdown(void *ssl) { asm volatile("" : : "r"(ssl) : "memory"); return 1; }
__attribute__((noinline)) void SSL_free(void *ssl) { asm volatile("" : : "r"(ssl) : "memory"); }

int main(int argc, char **argv) {
	if (argc < 2) return 1;
	int srv = socket(AF_INET, SOCK_STREAM, 0);
	int one = 1;
	setsockopt(srv, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
	struct sockaddr_in addr = {0};
	addr.sin_family = AF_INET;
	addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
	addr.sin_port = htons((uint16_t)atoi(argv[1]));
	if (bind(srv, (struct sockaddr *)&addr, sizeof(addr)) != 0) return 2;
	if (listen(srv, 1) != 0) return 3;

	int cli = socket(AF_INET, SOCK_STREAM, 0);
	if (connect(cli, (struct sockaddr *)&addr, sizeof(addr)) != 0) return 4;
	int peer = accept(srv, NULL, NULL);
	if (peer < 0) return 5;

	struct sockaddr_in caddr = {0};
	socklen_t clen = sizeof(caddr);
	getsockname(cli, (struct sockaddr *)&caddr, &clen);
	printf("READY %u\n", ntohs(caddr.sin_port));
	fflush(stdout);

	char line[16];
	if (!fgets(line, sizeof(line), stdin)) return 6;

	const char *req = "GET /svc HTTP/1.1\r\nHost: sb1-server:8080\r\n\r\n";
	send(cli, req, strlen(req), 0);
	char buf[256];
	recv(peer, buf, sizeof(buf), 0);
	const char *resp = "HTTP/1.1 503 Service Unavailable\r\ncontent-length: 19\r\n\r\nno healthy upstream";
	send(peer, resp, strlen(resp), 0);
	recv(cli, buf, sizeof(buf), 0);

	close(cli);
	close(peer);
	close(srv);
	return 0;
}
`

// TestCaptureManagerEnvoyLeg1Plaintext checks that a plaintext Leg 1 request read on
// the capture port and the response written back on it both reach userspace, on the
// same connection, with their flags.
func TestCaptureManagerEnvoyLeg1Plaintext(t *testing.T) {
	ebpfCfg := requireEBPFTestEnv(t)
	binPath := compileMockBinary(t, "mock-envoy", mockEnvoyLeg1Src)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	capturePort := uint16(l.Addr().(*net.TCPAddr).Port)
	require.NoError(t, l.Close())

	var (
		mu     sync.Mutex
		events []Event
	)
	onEvent := func(ev Event) {
		copied := Event{Header: ev.Header}
		if len(ev.Payload) > 0 {
			copied.Payload = append([]byte(nil), ev.Payload...)
		}
		mu.Lock()
		events = append(events, copied)
		mu.Unlock()
	}

	pm := &testProcessMonitor{}
	cm, err := NewCaptureManager(CaptureConfig{
		EbpfConfig:       ebpfCfg,
		EnableEnvoy:      true,
		EnvoyBinaryName:  "mock-envoy",
		EnvoyCapturePort: capturePort,
		HBONEPort:        0,
		RingBufferSize:   1 * 1024 * 1024,
		ProcRoot:         kernel.ProcFSRoot(),
		ProcessMonitor:   pm,
	}, onEvent)
	require.NoError(t, err)
	require.NoError(t, cm.Start())
	defer cm.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, strconv.Itoa(int(capturePort)))
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() { _ = cmd.Wait() }()

	scanner := bufio.NewScanner(stdout)
	require.True(t, scanner.Scan(), "mock-envoy did not print READY")
	parts := strings.Fields(scanner.Text())
	require.Len(t, parts, 2)
	clientPort, err := strconv.Atoi(parts[1])
	require.NoError(t, err)

	pid := uint32(cmd.Process.Pid)
	pm.notifyExec(pid)
	require.Eventually(t, func() bool {
		return cm.TrackedPIDs()[pid] == ProxyTypeEnvoy
	}, 5*time.Second, 20*time.Millisecond)

	_, err = fmt.Fprintln(stdin, "GO")
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
	pm.notifyExit(pid)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		var reqConn, respConn *ConnKey
		for _, ev := range events {
			if ev.Header.Pid != pid || ev.Header.EventType != EventTypeData {
				continue
			}
			ck := ev.Header.Tuple.ToConnKey()
			if ck.Sport != capturePort || ck.Dport != uint16(clientPort) {
				continue
			}
			if ev.Header.Dir == DirectionRX && ev.Header.Flags&FlagPlaintext != 0 && bytes.HasPrefix(ev.Payload, []byte("GET /svc ")) {
				reqConn = &ck
			}
			if ev.Header.Dir == DirectionTX && ev.Header.Flags&FlagPlaintextResponse != 0 && bytes.HasPrefix(ev.Payload, []byte("HTTP/1.1 503 ")) {
				respConn = &ck
			}
		}
		return reqConn != nil && respConn != nil && *reqConn == *respConn
	}, 5*time.Second, 25*time.Millisecond)

	assert.Equal(t, uint64(0), cm.Stats().EventsDropped)
}
