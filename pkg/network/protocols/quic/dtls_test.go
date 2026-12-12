// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package quic

import (
	gotls "crypto/tls"
	"encoding/binary"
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

// A ClientHello missing a fragment is never read. The flow is still tagged from the one resent with the cookie, unless
// that one misses a fragment too.
func TestDTLS12MissingFragment(t *testing.T) {
	for _, tt := range []struct {
		name string
		drop []int // which of the client's datagrams are lost
		done bool
	}{
		{"first ClientHello", []int{2}, true},
		{"both ClientHellos", []int{2, 5}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var kept []CapturedDatagram
			clientSeen := 0
			for _, d := range DTLSCapture(t, "dtls12_fragmented") {
				if d.FromClient {
					clientSeen++
					if slices.Contains(tt.drop, clientSeen) {
						continue
					}
				}
				kept = append(kept, d)
			}
			res, starts := feedDTLS(t, kept, 1)
			assert.Equal(t, tt.done, res.Done)
			if tt.done {
				assert.Equal(t, 1, starts)
				assert.Equal(t, dtls12Tags, res.Tags)
			} else {
				assert.Zero(t, starts)
			}
		})
	}
}

// A DTLS 1.3 ClientHello may carry a legacy cookie; its offered versions still come from supported_versions, not the
// legacy version.
func TestDTLS13LegacyCookie(t *testing.T) {
	ch, _ := handshakeInitials(t, []gotls.CurveID{gotls.X25519}, nil)
	body := toDTLS13Hello(t, handshakeClientHello, ch[4:4+int(uint24(ch[1:]))])
	cookieAt := 35 + int(body[34])
	require.Zero(t, body[cookieAt])
	cookie := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	body = slices.Concat(body[:cookieAt], []byte{byte(len(cookie))}, cookie, body[cookieAt+1:])
	tr := NewDTLSTracker[int](4, time.Minute)
	res := tr.Datagram(1, false, dtlsFragment(handshakeClientHello, len(body), 0, body), time.Now())
	require.True(t, res.Started)
	assert.Equal(t, tls.OfferedDTLSVersion13, res.Tags.OfferedVersions)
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

// Only epoch 0 records carry the hellos: an epoch 1 ClientHello neither starts a flow nor is read in one.
func TestDTLSIgnoresLaterEpochs(t *testing.T) {
	random := make([]byte, 32)
	ch := slices.Concat([]byte{0xfe, 0xff}, random, []byte{0, 0, 0, 2, 0xc0, 0x14, 1, 0})
	epoch1 := dtlsFragment(handshakeClientHello, len(ch), 0, ch)
	epoch1[4] = 1
	tr := NewDTLSTracker[int](4, time.Minute)
	now := time.Now()

	assert.Equal(t, Result{}, tr.Datagram(1, false, epoch1, now))
	assert.Zero(t, tr.Len())

	tr.Datagram(2, false, dtlsFragment(handshakeClientHello, 200, 0, make([]byte, 100)), now)
	require.Equal(t, 1, tr.Len())
	assert.Equal(t, Result{}, tr.Datagram(2, false, epoch1, now))
	assert.Equal(t, messageCost(200), tr.held)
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
	f.Add(dtlsFragment(handshakeClientHello, 100, 90, make([]byte, 50)), false)
	f.Add(slices.Concat(dtlsFragment(handshakeClientHello, 100, 0, make([]byte, 50)),
		dtlsFragment(handshakeClientHello, 100, 90, make([]byte, 50))), false)
	f.Fuzz(func(_ *testing.T, b []byte, flipped bool) {
		tr := NewDTLSTracker[int](4, time.Minute)
		now := time.Now()
		tr.Datagram(1, flipped, b, now)
		tr.Datagram(1, !flipped, b, now)
	})
}

// DTLS 1.0 hellos have no supported_versions extension: the legacy versions are the versions.
func TestDTLS10(t *testing.T) {
	random := make([]byte, 32)
	ch := slices.Concat([]byte{0xfe, 0xff}, random, []byte{0, 0, 0, 2, 0xc0, 0x14, 1, 0})
	sh := slices.Concat([]byte{0xfe, 0xff}, random, []byte{0, 0xc0, 0x14, 0})
	res, starts := feedDTLS(t, []CapturedDatagram{
		{FromClient: true, Payload: dtlsFragment(handshakeClientHello, len(ch), 0, ch)},
		{Payload: dtlsFragment(handshakeServerHello, len(sh), 0, sh)},
	}, 1)
	require.True(t, res.Done)
	assert.Equal(t, 1, starts)
	assert.Equal(t, tls.Tags{
		ChosenVersion:   tls.VersionDTLS10,
		CipherSuite:     gotls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
		OfferedVersions: tls.OfferedDTLSVersion10,
	}, res.Tags)
}

// A fragmented message is charged its declared length up front. A later message_seq replaces the message it follows,
// a side starting more messages than a handshake has fails the flow, and a flow holds at most maxDTLSFlowHeld.
func TestDTLSFragmentsBounded(t *testing.T) {
	tr := NewDTLSTracker[int](4, time.Minute)
	now := time.Now()

	tr.Datagram(1, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, maxDTLSMessage-100, make([]byte, 100)), now)
	assert.Equal(t, messageCost(maxDTLSMessage), tr.held)
	// a copy adds nothing
	tr.Datagram(1, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, maxDTLSMessage-100, make([]byte, 100)), now)
	assert.Equal(t, messageCost(maxDTLSMessage), tr.held)

	// fragments whose message_seq no hello has are ignored
	var d []byte
	for seq := uint16(2); seq < 12; seq++ {
		d = append(d, dtlsFragmentSeq(handshakeClientHello, seq, maxDTLSMessage, maxDTLSMessage-10, make([]byte, 10))...)
	}
	assert.Equal(t, Result{}, tr.Datagram(1, false, d, now))
	assert.Equal(t, messageCost(maxDTLSMessage), tr.held)

	// the ClientHello resent after a HelloVerifyRequest replaces the first
	assert.False(t, tr.Datagram(1, false, dtlsFragmentSeq(handshakeClientHello, 1, 500, 0, make([]byte, 10)), now).Failed)
	assert.Equal(t, messageCost(500), tr.held)
	// a second message with the same message_seq is held, a third fails the flow and releases its bytes
	assert.False(t, tr.Datagram(1, false, dtlsFragmentSeq(handshakeServerHello, 1, 500, 0, make([]byte, 10)), now).Failed)
	assert.Equal(t, 2*messageCost(500), tr.held)
	assert.True(t, tr.Datagram(1, false, dtlsFragmentSeq(handshakeClientHello, 1, 600, 0, make([]byte, 10)), now).Failed)
	assert.Zero(t, tr.Len())
	assert.Zero(t, tr.held)

	// a largest ClientHello and ServerHello fit in a flow, a third largest message doesn't
	big := make([]byte, 100)
	assert.False(t, tr.Datagram(2, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, 0, big), now).Dropped)
	assert.False(t, tr.Datagram(2, true, dtlsFragment(handshakeServerHello, maxDTLSMessage, 0, big), now).Dropped)
	res := tr.Datagram(2, false, dtlsFragment(handshakeServerHello, maxDTLSMessage, 0, big), now)
	assert.True(t, res.Dropped)
	assert.False(t, res.Failed)
	assert.Equal(t, maxDTLSFlowHeld, tr.held)
}

// A fragment that ends past its message's declared length is ignored, whether it would start a message or add to one.
func TestDTLSFragmentPastMessage(t *testing.T) {
	tr := NewDTLSTracker[int](4, time.Minute)
	now := time.Now()
	past := dtlsFragment(handshakeClientHello, 100, 90, make([]byte, 50))

	assert.False(t, tr.Datagram(1, false, past, now).Failed)
	assert.Zero(t, tr.held)

	tr.Datagram(2, false, dtlsFragment(handshakeClientHello, 100, 0, make([]byte, 50)), now)
	assert.False(t, tr.Datagram(2, false, past, now).Failed)
	assert.Equal(t, messageCost(100), tr.held)
	assert.Equal(t, 50, tr.flows[2].pending[0][0].got)
}

// Fragments across many flows hold at most maxDTLSHeldBytes: starting a message releases those of the flows that
// progressed least recently, and is reported. Expiring the flows releases the rest.
func TestDTLSHeldBytesCapped(t *testing.T) {
	tr := NewDTLSTracker[int](1024, time.Minute)
	now := time.Now()
	frag := make([]byte, 1000)
	dropped := 0
	for k := range 300 {
		for side := range 2 {
			for seq := range uint16(2) {
				if tr.Datagram(k, side == 1, dtlsFragmentSeq(handshakeClientHello, seq, maxDTLSMessage, 0, frag), now).Dropped {
					dropped++
				}
			}
		}
	}
	assert.Equal(t, 300, tr.Len())
	assert.LessOrEqual(t, tr.held, maxDTLSHeldBytes)
	assert.Greater(t, tr.held, maxDTLSHeldBytes-messageCost(maxDTLSMessage))
	assert.Positive(t, dropped)
	assert.Equal(t, 2*messageCost(maxDTLSMessage), tr.flows[299].held)
	assert.Zero(t, tr.flows[0].held)
	tr.Expire(now.Add(2 * time.Minute))
	assert.Zero(t, tr.Len())
	assert.Zero(t, tr.held)
}

// The flow that progressed least recently is released, not the one that started first, and a duplicate fragment
// isn't progress.
func TestDTLSReleasesLeastRecentlyProgressed(t *testing.T) {
	tr := NewDTLSTracker[int](1024, time.Minute)
	now := time.Now()
	const a, b = 1, 2
	tr.Datagram(a, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, 0, make([]byte, 100)), now)
	tr.Datagram(b, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, 0, make([]byte, 100)), now)
	// a progresses after b started; b's duplicate doesn't
	tr.Datagram(a, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, 100, make([]byte, 100)), now)
	tr.Datagram(b, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, 0, make([]byte, 100)), now)
	// fill the cap, so the next message releases one flow
	k := 3
	for ; tr.held+messageCost(maxDTLSMessage) <= maxDTLSHeldBytes; k++ {
		tr.Datagram(k, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, 0, make([]byte, 100)), now)
	}
	require.Positive(t, tr.flows[a].held)
	require.Positive(t, tr.flows[b].held)
	assert.True(t, tr.Datagram(k, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, 0, make([]byte, 100)), now).Dropped)
	assert.Zero(t, tr.flows[b].held)
	assert.Empty(t, tr.flows[b].pending[0])
	assert.Equal(t, messageCost(maxDTLSMessage), tr.flows[a].held)
	assert.Equal(t, 200, tr.flows[a].pending[0][0].got)
}

// Flows stalled with partial hellos don't keep a later post-quantum handshake from being read.
func TestDTLSStalledFlowsYield(t *testing.T) {
	tr := NewDTLSTracker[int](1024, time.Minute)
	now := time.Now()
	// leave less room than a post-quantum hello takes
	for k := 1; tr.held+2*messageCost(1000) <= maxDTLSHeldBytes; k++ {
		tr.Datagram(k, false, dtlsFragment(handshakeClientHello, 1000, 0, make([]byte, 100)), now)
		tr.Datagram(k, true, dtlsFragment(handshakeServerHello, 1000, 0, make([]byte, 100)), now)
	}
	require.Less(t, maxDTLSHeldBytes-tr.held, messageCost(1500))
	done := false
	for _, d := range DTLSCapture(t, "dtls13_p384_ml_kem_1024") {
		res := tr.Datagram(0, !d.FromClient, d.Payload, now)
		require.False(t, res.Failed)
		done = done || res.Done
	}
	assert.True(t, done)
	assert.LessOrEqual(t, tr.held, maxDTLSHeldBytes)
}

// A side's bytes are released as soon as its fragmented hello is read.
func TestDTLSReleasedOnRead(t *testing.T) {
	tr := NewDTLSTracker[int](4, time.Minute)
	now := time.Now()
	started := false
	// its first ClientHello spans three datagrams
	for _, d := range DTLSCapture(t, "dtls12_fragmented") {
		if !d.FromClient {
			continue
		}
		res := tr.Datagram(1, false, d.Payload, now)
		if !started && res.Started {
			started = true
			assert.Zero(t, tr.held)
			assert.Empty(t, tr.flows[1].pending[0])
			assert.Empty(t, tr.flows[1].pending[1])
		}
	}
	assert.True(t, started)
}

// Only a hello starts a flow, and an evicted flow is remembered as finished and handed to the caller to mark done.
func TestDTLSEvictsOldest(t *testing.T) {
	tr := NewDTLSTracker[int](2, time.Minute)
	now := time.Now()
	hello := dtlsFragment(handshakeClientHello, 200, 0, make([]byte, 100))
	certificate := dtlsFragmentSeq(11, 2, 200, 0, make([]byte, 100))

	assert.Equal(t, Result{}, tr.Datagram(9, false, certificate, now))
	assert.Zero(t, tr.Len())

	assert.False(t, tr.Datagram(1, false, hello, now).Evicted)
	assert.False(t, tr.Datagram(2, false, hello, now.Add(time.Millisecond)).Evicted)
	assert.True(t, tr.Datagram(3, false, hello, now.Add(2*time.Millisecond)).Evicted)
	assert.Equal(t, 2, tr.Len())
	_, ok := tr.flows[1]
	assert.False(t, ok)

	// handed over once, for the caller to mark done in the kernel
	assert.Equal(t, []int{1}, tr.TakeEvicted())
	assert.Empty(t, tr.TakeEvicted())
	// copies queued before the kernel read it was done, even of a hello, don't start it again
	assert.Equal(t, Result{}, tr.Datagram(1, false, hello, now.Add(3*time.Millisecond)))
	assert.Equal(t, 2, tr.Len())
	_, ok = tr.flows[1]
	assert.False(t, ok)

	tr.Expire(now.Add(2 * time.Minute))
	assert.Zero(t, tr.Len())
	assert.Zero(t, tr.held)
}

// dtlsFragmentSeq is dtlsFragment with a message_seq.
func dtlsFragmentSeq(typ uint8, seq uint16, length, offset int, frag []byte) []byte {
	d := dtlsFragment(typ, length, offset, frag)
	d[dtlsRecordHeader+4], d[dtlsRecordHeader+5] = byte(seq>>8), byte(seq)
	return d
}

// A HelloRetryRequest is skipped: the tags come from the ServerHello after it. The captured one carries the same key
// share group as the ServerHello, so it is stripped to a cookie-only one, as servers that only want a cookie send.
func TestDTLS13HelloRetryRequestSkipped(t *testing.T) {
	datagrams := DTLSCapture(t, "dtls13_hello_retry")
	hrr := -1
	for i, d := range datagrams {
		if !d.FromClient && hrr < 0 {
			hrr = i
			datagrams[i].Payload = stripExtension(t, d.Payload, extKeyShare)
		}
	}
	require.GreaterOrEqual(t, hrr, 0)
	tr := NewDTLSTracker[int](4, time.Minute)
	now := time.Now()
	for i, d := range datagrams {
		res := tr.Datagram(1, !d.FromClient, d.Payload, now)
		require.False(t, res.Failed)
		if res.Done {
			assert.Greater(t, i, hrr+1, "finished before the ServerHello")
			assert.Equal(t, dtls13Tags(uint16(gotls.CurveP521)), res.Tags)
			return
		}
	}
	t.Fatal("handshake not finished")
}

// stripExtension removes an extension from the unfragmented ServerHello that starts a datagram's first record.
func stripExtension(t *testing.T, datagram []byte, ext uint16) []byte {
	recordLen := int(binary.BigEndian.Uint16(datagram[11:]))
	record := datagram[dtlsRecordHeader : dtlsRecordHeader+recordLen]
	require.Equal(t, handshakeServerHello, record[0])
	length := int(uint24(record[1:]))
	require.Equal(t, length, int(uint24(record[9:])), "fragmented")
	body := record[dtlsHandshakeHeader : dtlsHandshakeHeader+length]
	off := 35 + int(body[34]) + 3
	extsLen := int(binary.BigEndian.Uint16(body[off:]))
	var exts []byte
	for e := body[off+2 : off+2+extsLen]; len(e) >= 4; {
		l := 4 + int(binary.BigEndian.Uint16(e[2:]))
		if binary.BigEndian.Uint16(e) != ext {
			exts = append(exts, e[:l]...)
		}
		e = e[l:]
	}
	require.Less(t, len(exts), extsLen, "extension not found")
	newBody := slices.Concat(body[:off], binary.BigEndian.AppendUint16(nil, uint16(len(exts))), exts, body[off+2+extsLen:])
	out := dtlsFragment(handshakeServerHello, len(newBody), 0, newBody)
	copy(out[:11], datagram[:11]) // the record's version, epoch, and sequence number
	return slices.Concat(out, datagram[dtlsRecordHeader+recordLen:])
}

// A whole retransmission of a hello partly received is read when the tracker holds as many bytes as it may, and
// releases the partial copy.
func TestDTLSWholeRetransmissionUnderPressure(t *testing.T) {
	ch, _ := handshakeInitials(t, []gotls.CurveID{gotls.X25519}, nil)
	body := toDTLS13Hello(t, handshakeClientHello, ch[4:4+int(uint24(ch[1:]))])
	tr := NewDTLSTracker[int](1024, time.Minute)
	now := time.Now()
	for k := 1; tr.held+messageCost(maxDTLSMessage) <= maxDTLSHeldBytes; k++ {
		tr.Datagram(k, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, 0, make([]byte, 1000)), now)
	}
	require.False(t, tr.Datagram(0, false, dtlsFragment(handshakeClientHello, len(body), 0, body[:100]), now).Started)
	require.Positive(t, tr.flows[0].held)
	// no room for another largest message
	require.Less(t, maxDTLSHeldBytes-tr.held, messageCost(maxDTLSMessage))
	res := tr.Datagram(0, false, dtlsFragment(handshakeClientHello, len(body), 0, body), now)
	assert.False(t, res.Dropped)
	assert.True(t, res.Started)
	assert.Equal(t, tls.OfferedDTLSVersion13, res.Tags.OfferedVersions)
	assert.Zero(t, tr.flows[0].held)
	assert.Empty(t, tr.flows[0].pending[0])
}

// A ClientHello with a message_seq no first hello has doesn't start a flow.
func TestDTLSLaterHelloDoesNotStart(t *testing.T) {
	tr := NewDTLSTracker[int](4, time.Minute)
	for _, seq := range []uint16{2, 5} {
		ch := dtlsFragmentSeq(handshakeClientHello, seq, 200, 0, make([]byte, 100))
		assert.Equal(t, Result{}, tr.Datagram(int(seq), false, ch, time.Now()))
	}
	assert.Zero(t, tr.Len())
}

// Making room never releases the flow it is made for, even when that flow progressed least recently.
func TestDTLSReserveKeepsOwnFlow(t *testing.T) {
	tr := NewDTLSTracker[int](1024, time.Minute)
	now := time.Now()
	tr.Datagram(1, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, 0, make([]byte, 100)), now)
	for k := 2; tr.held+messageCost(maxDTLSMessage) <= maxDTLSHeldBytes; k++ {
		tr.Datagram(k, false, dtlsFragment(handshakeClientHello, maxDTLSMessage, 0, make([]byte, 100)), now)
	}
	assert.True(t, tr.Datagram(1, true, dtlsFragment(handshakeServerHello, maxDTLSMessage, 0, make([]byte, 100)), now).Dropped)
	assert.Equal(t, 2*messageCost(maxDTLSMessage), tr.flows[1].held)
	assert.Zero(t, tr.flows[2].held)
}

// The flows remembered as finished are bounded.
func TestDTLSFinishedBounded(t *testing.T) {
	tr := NewDTLSTracker[int](2, time.Minute)
	oversized := dtlsFragment(handshakeClientHello, maxDTLSMessage+1, 0, make([]byte, 100))
	for k := range 50 {
		require.True(t, tr.Datagram(k, false, oversized, time.Now()).Failed)
	}
	assert.Len(t, tr.finished, 4*2)
}
