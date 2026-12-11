// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package quic

import (
	gotls "crypto/tls"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

// feedDTLS feeds datagrams to a fresh tracker, each copies times as loopback delivers them, and returns the result of
// the datagram that finished the handshake and how many datagrams reported a start.
func feedDTLS(t *testing.T, datagrams []CapturedDatagram, copies int) (Result, int) {
	t.Helper()
	tr := NewDTLSTracker[int](4, time.Minute)
	now := time.Now()
	starts := 0
	var done Result
	for _, d := range datagrams {
		for range copies {
			res := tr.Datagram(1, !d.FromClient, d.Payload, now)
			require.False(t, res.Failed)
			if res.Started {
				starts++
			}
			if res.Done {
				require.False(t, done.Done, "handshake finished twice")
				done = res
			}
		}
	}
	return done, starts
}

func TestDTLSCaptures(t *testing.T) {
	for _, c := range DTLSCaptures {
		t.Run(c.Name, func(t *testing.T) {
			for _, copies := range []int{1, 2} {
				res, starts := feedDTLS(t, DTLSCapture(t, c.Name), copies)
				require.True(t, res.Done)
				assert.Equal(t, 1, starts)
				assert.Equal(t, c.Tags, res.Tags)
			}
		})
	}
}

// The server's flight is read before the client's, as separate perf buffers may deliver it, and the post-quantum
// ServerHello's records arrive in reverse.
func TestDTLS13FragmentedServerHelloOutOfOrder(t *testing.T) {
	var client, server []CapturedDatagram
	for _, d := range DTLSCapture(t, "dtls13_p384_ml_kem_1024") {
		if d.FromClient {
			client = append(client, d)
		} else {
			server = append(server, d)
		}
	}
	require.GreaterOrEqual(t, len(server), 3)
	server[1], server[2] = server[2], server[1]
	res, starts := feedDTLS(t, slices.Concat(server, client), 1)
	require.True(t, res.Done)
	assert.Equal(t, 1, starts)
	assert.Equal(t, uint16(0x11ed), res.Tags.KeyExchangeGroup)
}

// The fragmented capture's ClientHellos span three records; the tracker reads them in any order.
func TestDTLS12FragmentsOutOfOrder(t *testing.T) {
	datagrams := DTLSCapture(t, "dtls12_fragmented")
	var client, server []CapturedDatagram
	for _, d := range datagrams {
		if d.FromClient {
			client = append(client, d)
		} else {
			server = append(server, d)
		}
	}
	require.GreaterOrEqual(t, len(client), 3)
	// the first ClientHello's fragments in reverse, after the server's flight, as separate perf buffers may deliver
	reordered := slices.Concat(server, []CapturedDatagram{client[2], client[1], client[0]})
	res, starts := feedDTLS(t, reordered, 1)
	require.True(t, res.Done)
	assert.Equal(t, 1, starts)
	assert.Equal(t, tls.VersionDTLS12, res.Tags.ChosenVersion)
	assert.Equal(t, tls.OfferedDTLSVersion12, res.Tags.OfferedVersions)
}

// A ClientHello missing a fragment is never read, so the flow isn't tagged.
func TestDTLS12MissingFragment(t *testing.T) {
	datagrams := DTLSCapture(t, "dtls12_fragmented")
	var kept []CapturedDatagram
	clientSeen := 0
	for _, d := range datagrams {
		if d.FromClient {
			clientSeen++
			// the middle fragment of each ClientHello
			if clientSeen == 2 || clientSeen == 5 {
				continue
			}
		}
		kept = append(kept, d)
	}
	res, starts := feedDTLS(t, kept, 1)
	assert.False(t, res.Done)
	assert.Zero(t, starts)
}

func TestDTLS13(t *testing.T) {
	tests := []struct {
		name         string
		clientCurves []gotls.CurveID
		serverCurves []gotls.CurveID
		mtu          int
		group        gotls.CurveID
	}{
		{"x25519", []gotls.CurveID{gotls.X25519}, nil, 1400, gotls.X25519},
		{"post-quantum fragmented", []gotls.CurveID{gotls.X25519MLKEM768, gotls.X25519}, []gotls.CurveID{gotls.X25519MLKEM768}, 500, gotls.X25519MLKEM768},
		{"hello retry request", []gotls.CurveID{gotls.X25519, gotls.CurveP256}, []gotls.CurveID{gotls.CurveP256}, 1400, gotls.CurveP256},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, server := DTLS13Datagrams(t, tt.clientCurves, tt.serverCurves, tt.mtu)
			if tt.mtu < 1000 {
				require.Greater(t, len(client), 1, "the ClientHello isn't fragmented")
			}
			var datagrams []CapturedDatagram
			for _, d := range client {
				datagrams = append(datagrams, CapturedDatagram{FromClient: true, Payload: d})
			}
			for _, d := range server {
				datagrams = append(datagrams, CapturedDatagram{Payload: d})
			}
			res, starts := feedDTLS(t, datagrams, 2)
			require.True(t, res.Done)
			assert.Equal(t, 1, starts)
			assert.Equal(t, tls.Tags{
				ChosenVersion:    tls.VersionDTLS13,
				CipherSuite:      gotls.TLS_AES_128_GCM_SHA256,
				OfferedVersions:  tls.OfferedDTLSVersion13,
				KeyExchangeGroup: uint16(tt.group),
			}, res.Tags)
		})
	}
}

func TestDTLSOversizedMessageFails(t *testing.T) {
	tr := NewDTLSTracker[int](4, time.Minute)
	d := dtlsFragment(handshakeClientHello, maxDTLSMessage+1, 0, make([]byte, 100))
	res := tr.Datagram(1, false, d, time.Now())
	assert.True(t, res.Failed)
	assert.Zero(t, tr.Len())
}

func TestDTLSIgnoresOtherRecords(t *testing.T) {
	tr := NewDTLSTracker[int](4, time.Minute)
	now := time.Now()
	// application data, an epoch 1 handshake record, and a QUIC long header
	for _, d := range [][]byte{
		{0x17, 0xfe, 0xfd, 0, 1, 0, 0, 0, 0, 0, 1, 0, 2, 0xaa, 0xbb},
		{0x16, 0xfe, 0xfd, 0, 1, 0, 0, 0, 0, 0, 1, 0, 2, 0xaa, 0xbb},
		{0xc0, 0, 0, 0, 1, 8, 1, 2, 3, 4, 5, 6, 7, 8, 0, 0},
	} {
		assert.Equal(t, Result{}, tr.Datagram(1, false, d, now))
	}
}

func TestDTLSFinished(t *testing.T) {
	tr := NewDTLSTracker[int](4, time.Minute)
	now := time.Now()
	client, server := DTLS13Datagrams(t, []gotls.CurveID{gotls.X25519}, nil, 1400)
	require.False(t, tr.Datagram(1, false, client[0], now).Done)
	require.True(t, tr.Datagram(1, true, server[0], now).Done)
	assert.Zero(t, tr.Len())
	// a copy queued before the kernel read the flow was done
	assert.Equal(t, Result{}, tr.Datagram(1, false, client[0], now.Add(finishedRecopy/2)))
	// a datagram well after means the kernel copies the flow again
	assert.True(t, tr.Datagram(1, false, client[0], now.Add(2*finishedRecopy)).Finished)
	assert.Zero(t, tr.Len())
	tr.Expire(now.Add(time.Hour))
	assert.True(t, tr.Datagram(1, false, client[0], now.Add(time.Hour)).Started)
}

func TestDTLSEvictsOldest(t *testing.T) {
	tr := NewDTLSTracker[int](2, time.Minute)
	now := time.Now()
	// fragments that start flows without finishing a hello
	d := dtlsFragment(handshakeClientHello, 200, 0, make([]byte, 100))
	assert.False(t, tr.Datagram(1, false, d, now).Evicted)
	assert.False(t, tr.Datagram(2, false, d, now.Add(time.Millisecond)).Evicted)
	assert.True(t, tr.Datagram(3, false, d, now.Add(2*time.Millisecond)).Evicted)
	assert.Equal(t, 2, tr.Len())
	_, ok := tr.flows[1]
	assert.False(t, ok)
	tr.Expire(now.Add(2 * time.Minute))
	assert.Zero(t, tr.Len())
}

// dtlsFragment builds a datagram holding one epoch 0 record with one handshake fragment.
func dtlsFragment(typ uint8, length, offset int, frag []byte) []byte {
	d := []byte{dtlsHandshake, 0xfe, 0xfd, 0, 0, 0, 0, 0, 0, 0, 0}
	n := dtlsHandshakeHeader + len(frag)
	d = append(d, byte(n>>8), byte(n), typ)
	d = appendUint24(d, length)
	d = append(d, 0, 0)
	d = appendUint24(d, offset)
	d = appendUint24(d, len(frag))
	return append(d, frag...)
}

// FuzzDTLS feeds arbitrary records to the DTLS tracker.
func FuzzDTLS(f *testing.F) {
	f.Add(dtlsFragment(handshakeClientHello, 4, 0, []byte{0xfe, 0xfd, 0, 0}), false)
	f.Add(dtlsFragment(handshakeServerHello, 40, 10, make([]byte, 30)), true)
	f.Fuzz(func(_ *testing.T, b []byte, flipped bool) {
		tr := NewDTLSTracker[int](4, time.Minute)
		now := time.Now()
		tr.Datagram(1, flipped, b, now)
		tr.Datagram(1, !flipped, b, now)
	})
}
