// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package quic

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	gotls "crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

type flowKey struct{ a, b string }

func TestTrackerHandshake(t *testing.T) {
	dcid := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	scid := []byte{9, 9, 9, 9}
	tests := []struct {
		name         string
		version      uint32
		clientCurves []gotls.CurveID
		serverCurves []gotls.CurveID
		wantGroup    gotls.CurveID
	}{
		{"v1 x25519", versionV1, []gotls.CurveID{gotls.X25519}, nil, gotls.X25519},
		{"v1 post-quantum", versionV1, []gotls.CurveID{gotls.X25519MLKEM768, gotls.X25519}, []gotls.CurveID{gotls.X25519MLKEM768}, gotls.X25519MLKEM768},
		{"v2 post-quantum", versionV2, []gotls.CurveID{gotls.X25519MLKEM768, gotls.X25519}, []gotls.CurveID{gotls.X25519MLKEM768}, gotls.X25519MLKEM768},
		{"hello retry request", versionV1, []gotls.CurveID{gotls.X25519, gotls.CurveP256}, []gotls.CurveID{gotls.CurveP256}, gotls.CurveP256},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch, sh := handshakeInitials(t, tt.clientCurves, tt.serverCurves)
			require.Equal(t, tt.name == "hello retry request", bytes.Contains(sh, hrrRandom))
			ck, sk, err := deriveInitialKeys(tt.version, dcid)
			require.NoError(t, err)

			tr := NewTracker[flowKey](16, time.Minute)
			key := flowKey{"client", "server"}
			now := time.Now()
			var res Result
			for _, d := range initials(t, tt.version, ck, dcid, scid, ch, 1100, minClientInitial) {
				res = tr.Datagram(key, true, false, d, now)
			}
			require.True(t, res.Updated)
			require.Equal(t, tls.OfferedTLSVersion13, res.Tags.OfferedVersions)
			var wantOffered uint8
			if slices.Contains(tt.clientCurves, gotls.X25519MLKEM768) {
				wantOffered = tls.OfferedPQGroupX25519MLKEM768
			}
			require.Equal(t, wantOffered, res.Tags.OfferedPQGroups)
			require.False(t, res.Done)

			for _, d := range initials(t, tt.version, sk, scid, dcid, sh, 1100, 0) {
				res = tr.Datagram(key, false, true, d, now)
			}
			require.True(t, res.Done)
			require.Equal(t, uint16(gotls.VersionTLS13), res.Tags.ChosenVersion)
			require.Equal(t, uint16(gotls.TLS_AES_128_GCM_SHA256), res.Tags.CipherSuite)
			require.Equal(t, uint16(tt.wantGroup), res.Tags.KeyExchangeGroup)
			require.Zero(t, tr.Len())
		})
	}
}

// A server that greases the fixed bit (RFC 9287) may clear it in its Initials once it has the client's transport
// parameters.
func TestTrackerGreasedServerFixedBit(t *testing.T) {
	dcid := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	scid := []byte{8, 7, 6, 5, 4, 3, 2, 1}
	clientDatagrams, serverDatagrams := HandshakeDatagramsGreasedServer(t, versionV1, dcid, scid, []gotls.CurveID{gotls.X25519}, nil)
	for _, d := range serverDatagrams {
		require.Zero(t, d[0]&fixedBit, "server Initial keeps the fixed bit")
	}

	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	now := time.Now()
	for _, d := range clientDatagrams {
		tr.Datagram(key, true, false, d, now)
	}
	var res Result
	for _, d := range serverDatagrams {
		res = tr.Datagram(key, false, true, d, now)
	}
	require.True(t, res.Done)
	require.Equal(t, uint16(gotls.TLS_AES_128_GCM_SHA256), res.Tags.CipherSuite)
	require.Equal(t, uint16(gotls.X25519), res.Tags.KeyExchangeGroup)
}

// A GSO batch reaches the socket filter as one buffer holding several full-size datagrams back to back.
func TestTrackerMergedDatagrams(t *testing.T) {
	dcid := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	ch, sh := handshakeInitials(t, []gotls.CurveID{gotls.X25519MLKEM768}, []gotls.CurveID{gotls.X25519MLKEM768})
	ck, sk, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	cd := initials(t, versionV1, ck, dcid, nil, ch, 1100, minClientInitial)
	require.Greater(t, len(cd), 1, "a post-quantum ClientHello should span several Initials")

	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	res := tr.Datagram(key, true, false, bytes.Join(cd, nil), time.Now())
	require.True(t, res.Updated)
	res = tr.Datagram(key, false, true, bytes.Join(initials(t, versionV1, sk, nil, dcid, sh, 1100, 0), nil), time.Now())
	require.True(t, res.Done)
	require.Equal(t, uint16(gotls.X25519MLKEM768), res.Tags.KeyExchangeGroup)
}

func TestTrackerIgnoresNonInitialStart(t *testing.T) {
	dcid := []byte{1, 2, 3, 4}
	ck, _, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](1, time.Minute)

	// too short to be a client's first datagram
	small := sealInitial(t, versionV1, ck, dcid, nil, 0, 0, []byte{handshakeClientHello, 0, 0, 0}, 0)
	require.False(t, tr.Datagram(flowKey{"a", "b"}, true, false, small, time.Now()).Updated)
	require.Zero(t, tr.Len())

	// past the flow limit, the flow that started first is forgotten
	big := sealInitial(t, versionV1, ck, dcid, nil, 0, 0, []byte{handshakeClientHello, 0, 0, 0}, minClientInitial)
	start := time.Now()
	require.False(t, tr.Datagram(flowKey{"a", "b"}, true, false, big, start).Evicted)
	require.True(t, tr.Datagram(flowKey{"c", "d"}, true, false, big, start.Add(time.Second)).Evicted)
	require.Equal(t, 1, tr.Len())
	_, ok := tr.flows[flowKey{"c", "d"}]
	require.True(t, ok, "the newer flow is kept")

	tr.Expire(time.Now().Add(2 * time.Minute))
	require.Zero(t, tr.Len())
}

// First datagrams that don't decrypt as a client Initial, such as server Initials when the client's was missed, don't
// hold a slot, and the flow is given up once maxRejections of them were read.
func TestTrackerDropsUndecryptableStart(t *testing.T) {
	dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9}
	_, sk, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	// the server addresses the client's connection ID, so keys derived from it don't open the packet
	serverFirst := sealInitial(t, versionV1, sk, scid, dcid, 0, 0, []byte{handshakeServerHello, 0, 0, 0}, minClientInitial)
	// the first rejection keeps the flow's slot open; copies, and other datagrams to the same connection ID, don't count
	require.Equal(t, Result{}, tr.Datagram(flowKey{"a", "b"}, true, false, serverFirst, time.Now()))
	require.Equal(t, Result{}, tr.Datagram(flowKey{"a", "b"}, true, false, serverFirst, time.Now()))
	for i := range 2 * maxRejections {
		serverFirst[len(serverFirst)-1] = byte(i)
		require.Equal(t, Result{}, tr.Datagram(flowKey{"a", "b"}, true, false, serverFirst, time.Now()))
	}
	for i := 2; i <= maxRejections; i++ {
		serverFirst = sealInitial(t, versionV1, sk, []byte{9, 9, 9, byte(i)}, dcid, 0, 0, []byte{handshakeServerHello, 0, 0, 0}, minClientInitial)
		res := tr.Datagram(flowKey{"a", "b"}, true, false, serverFirst, time.Now())
		require.False(t, res.Updated)
		require.Equal(t, i == maxRejections, res.Rejected, i)
		require.False(t, res.Started)
		require.Zero(t, tr.Len())
	}
}

// A ServerHello without the ClientHello leaves the flow open, so the offered versions can still be read.
func TestTrackerDoneNeedsClientHello(t *testing.T) {
	dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, sk, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	now := time.Now()

	// the first datagram's ClientHello is truncated, as if its other half was lost
	res := tr.Datagram(key, true, false, sealInitial(t, versionV1, ck, dcid, scid, 0, 0, ch[:len(ch)/2], minClientInitial), now)
	require.False(t, res.Updated)
	require.True(t, res.Started)
	require.False(t, res.Rejected)
	res = tr.Datagram(key, false, true, sealInitial(t, versionV1, sk, scid, dcid, 0, 0, sh, 0), now)
	require.True(t, res.Updated)
	require.False(t, res.Done)
	require.False(t, res.Started)
	require.Equal(t, 1, tr.Len())

	// the rest of the ClientHello completes the handshake
	res = tr.Datagram(key, true, false, sealInitial(t, versionV1, ck, dcid, scid, 1, uint64(len(ch)/2), ch[len(ch)/2:], minClientInitial), now)
	require.True(t, res.Done)
	require.Equal(t, tls.OfferedTLSVersion13, res.Tags.OfferedVersions&tls.OfferedTLSVersion13)
	require.Equal(t, uint16(gotls.VersionTLS13), res.Tags.ChosenVersion)
	require.Zero(t, tr.Len())
}

// After a Retry, the client starts over on the Retry's connection ID and the server's Initials use keys from it.
func TestTrackerRetry(t *testing.T) {
	// a Retry may give an empty connection ID
	for _, rscid := range [][]byte{{0xaa, 0xbb, 0xcc, 0xdd}, {}} {
		for _, version := range []uint32{versionV1, versionV2} {
			testTrackerRetry(t, version, rscid)
		}
	}
}

func testTrackerRetry(t *testing.T, version uint32, rscid []byte) {
	odcid, cscid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{7, 7}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, _, err := deriveInitialKeys(version, odcid)
	require.NoError(t, err)
	ck2, sk2, err := deriveInitialKeys(version, rscid)
	require.NoError(t, err)
	token := []byte("retry-token")
	first := sealPacket(version, ck, odcid, cscid, nil, 0, encodeCryptoFrame(0, ch), minClientInitial)
	retry := retryPacket(version, odcid, cscid, rscid, token)
	again := sealPacket(version, ck2, rscid, cscid, token, 1, encodeCryptoFrame(0, ch), minClientInitial)
	serverHello := sealPacket(version, sk2, cscid, rscid, nil, 0, encodeCryptoFrame(0, sh), 0)

	type datagram struct {
		fromClient bool
		b          []byte
	}
	for name, order := range map[string][]datagram{
		"in order":   {{true, first}, {false, retry}, {true, again}, {false, serverHello}},
		"retry late": {{true, first}, {true, again}, {false, serverHello}, {false, retry}},
		// a second Retry is ignored, so it can't move the keys again
		"second retry": {{true, first}, {false, retry}, {false, retryPacket(version, odcid, cscid, []byte{1}, token)}, {true, again}, {false, serverHello}},
		// the server's Initial can be read before the client's, once the Retry was
		"server first": {{true, first}, {false, retry}, {false, serverHello}, {true, again}},
		// or before the Retry itself
		"server before retry": {{true, first}, {false, serverHello}, {false, retry}, {true, again}},
	} {
		tr := NewTracker[flowKey](16, time.Minute)
		key := flowKey{"client", "server"}
		var done Result
		for _, d := range order {
			if res := tr.Datagram(key, d.fromClient, !d.fromClient, d.b, time.Now()); res.Done {
				done = res
			}
		}
		require.True(t, done.Done, "%s: version %#x, retry scid %x", name, version, rscid)
		require.Equal(t, uint16(gotls.VersionTLS13), done.Tags.ChosenVersion)
		require.Equal(t, tls.OfferedTLSVersion13, done.Tags.OfferedVersions&tls.OfferedTLSVersion13)
	}
}

func retryPacket(version uint32, odcid, dcid, scid, token []byte) []byte {
	retryBits := byte(3)
	key, nonce := retryKeyV1, retryNonceV1
	if version == versionV2 {
		retryBits = 0
		key, nonce = retryKeyV2, retryNonceV2
	}
	retry := []byte{0xc0 | retryBits<<4}
	retry = binary.BigEndian.AppendUint32(retry, version)
	retry = append(retry, byte(len(dcid)))
	retry = append(retry, dcid...)
	retry = append(retry, byte(len(scid)))
	retry = append(retry, scid...)
	retry = append(retry, token...)
	block, _ := aes.NewCipher(key)
	aead, _ := cipher.NewGCM(block)
	pseudo := append(append([]byte{byte(len(odcid))}, odcid...), retry...)
	return aead.Seal(retry, nonce, nil, pseudo)
}

// The integrity tags of RFC 9001 Appendix A.4 and RFC 9369 Appendix A.4.
func TestRetryAuthentic(t *testing.T) {
	odcid, _ := hex.DecodeString("8394c8f03e515708")
	v1, _ := hex.DecodeString("ff000000010008f067a5502a4262b5746f6b656e04a265ba2eff4d829058fb3f0f2496ba")
	v2, _ := hex.DecodeString("cf6b3343cf0008f067a5502a4262b5746f6b656ec8646ce8bfe33952d955543665dcc7b6")
	require.True(t, retryAuthentic(versionV1, odcid, v1))
	require.True(t, retryAuthentic(versionV2, odcid, v2))
	require.False(t, retryAuthentic(versionV1, odcid[1:], v1))
	require.False(t, retryAuthentic(versionV2, odcid, v1))
}

// A Retry whose integrity tag doesn't match the client's DCID, as a spoofed one, leaves the keys alone.
func TestTrackerIgnoresSpoofedRetry(t *testing.T) {
	odcid, cscid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{7, 7}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, sk, err := deriveInitialKeys(versionV1, odcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	now := time.Now()
	tr.Datagram(key, true, false, sealPacket(versionV1, ck, odcid, cscid, nil, 0, encodeCryptoFrame(0, ch), minClientInitial), now)
	spoofed := retryPacket(versionV1, []byte{9, 9, 9, 9, 9, 9, 9, 9}, cscid, []byte{0xee, 0xee}, []byte("token"))
	tr.Datagram(key, false, true, spoofed, now)
	res := tr.Datagram(key, false, true, sealPacket(versionV1, sk, cscid, []byte{5, 5, 5, 5}, nil, 0, encodeCryptoFrame(0, sh), 0), now)
	require.True(t, res.Done)
}

// A client resuming with a NEW_TOKEN token sends it in every Initial, including after it moves to the server's
// connection ID, and keeps its keys.
func TestTrackerNewTokenKeepsKeys(t *testing.T) {
	odcid, cscid, sscid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{7, 7}, []byte{5, 5, 5, 5}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, sk, err := deriveInitialKeys(versionV1, odcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	now := time.Now()
	token := []byte("new-token")
	half := len(ch) / 2

	require.True(t, tr.Datagram(key, true, false, sealPacket(versionV1, ck, odcid, cscid, token, 0, encodeCryptoFrame(0, ch[:half]), minClientInitial), now).Started)
	require.True(t, tr.Datagram(key, false, true, sealPacket(versionV1, sk, cscid, sscid, nil, 0, encodeCryptoFrame(0, sh), 0), now).Updated)
	res := tr.Datagram(key, true, false, sealPacket(versionV1, ck, sscid, cscid, token, 1, encodeCryptoFrame(uint64(half), ch[half:]), minClientInitial), now)
	require.True(t, res.Done)
	require.Equal(t, tls.OfferedTLSVersion13, res.Tags.OfferedVersions&tls.OfferedTLSVersion13)
}

// A client Initial that doesn't start the flow, such as one on the server's connection ID read before the first,
// keeps the server datagrams held for it.
func TestTrackerRejectedStartKeepsHeld(t *testing.T) {
	odcid, cscid, sscid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{7, 7}, []byte{5, 5, 5, 5}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, sk, err := deriveInitialKeys(versionV1, odcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	now := time.Now()

	tr.Datagram(key, false, true, sealPacket(versionV1, sk, cscid, sscid, nil, 0, encodeCryptoFrame(0, sh), 0), now)
	// the client's second flight is addressed to the server's connection ID, so it can't start the flow
	require.False(t, tr.Datagram(key, true, false, sealPacket(versionV1, ck, sscid, cscid, nil, 1, encodeCryptoFrame(0, []byte{0}), minClientInitial), now).Started)
	res := tr.Datagram(key, true, false, sealPacket(versionV1, ck, odcid, cscid, nil, 0, encodeCryptoFrame(0, ch), minClientInitial), now)
	require.True(t, res.Started)
	require.True(t, res.Done)
}

// Non-Initial client datagrams read before the flow's first don't count against it.
func TestTrackerIgnoresEarlyNonInitial(t *testing.T) {
	tr := NewTracker[flowKey](16, time.Minute)
	zeroRTT := append([]byte{0xd0, 0, 0, 0, 1, 8, 1, 2, 3, 4, 5, 6, 7, 8, 0, 0x40, 20}, make([]byte, 1200)...)
	require.Equal(t, Result{}, tr.Datagram(flowKey{"a", "b"}, true, false, zeroRTT, time.Now()))
}

// Client Initials that follow a Retry read later are kept until it is, even once a decoy used up the one try at
// rekeying from a client Initial.
func TestTrackerStashesClientInitialsBeforeRetry(t *testing.T) {
	odcid, cscid, rscid, sscid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{7, 7}, []byte{0xaa, 0xbb, 0xcc, 0xdd}, []byte{5, 5, 5, 5}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, _, err := deriveInitialKeys(versionV1, odcid)
	require.NoError(t, err)
	ck2, sk2, err := deriveInitialKeys(versionV1, rscid)
	require.NoError(t, err)
	token := []byte("retry-token")
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	now := time.Now()

	require.True(t, tr.Datagram(key, true, false, sealPacket(versionV1, ck, odcid, cscid, nil, 0, encodeCryptoFrame(0, ch[:len(ch)/2]), minClientInitial), now).Started)
	// a later client Initial, already on the server's connection ID, is read before the Retry
	tr.Datagram(key, true, false, sealPacket(versionV1, ck2, sscid, cscid, token, 2, encodeCryptoFrame(0, ch), minClientInitial), now)
	tr.Datagram(key, true, false, sealPacket(versionV1, ck2, rscid, cscid, token, 1, encodeCryptoFrame(0, ch), minClientInitial), now)
	tr.Datagram(key, false, true, sealPacket(versionV1, sk2, cscid, sscid, nil, 0, encodeCryptoFrame(0, sh), 0), now)
	res := tr.Datagram(key, false, true, retryPacket(versionV1, odcid, cscid, rscid, token), now)
	require.True(t, res.Done)
	require.Equal(t, tls.OfferedTLSVersion13, res.Tags.OfferedVersions&tls.OfferedTLSVersion13)
}

// A start datagram of coalesced junk Initials stops at the first that doesn't decrypt.
func TestTrackerRejectsJunkStartCheaply(t *testing.T) {
	var junk []byte
	for i := range maxPacketsPerDatagram {
		p := []byte{0xc0, 0, 0, 0, 1, 8, byte(i), 2, 3, 4, 5, 6, 7, 8, 0, 1, 't', 0x40, 24}
		junk = append(junk, append(p, make([]byte, 24)...)...)
	}
	junk = append(junk, make([]byte, minClientInitial)...)
	tr := NewTracker[int](16, time.Minute)
	n := 0
	allocs := testing.AllocsPerRun(10, func() {
		n++
		require.False(t, tr.Datagram(n, true, false, junk, time.Now()).Started)
	})
	require.Less(t, allocs, 150.0, "one key derivation costs about 90 allocations")

	// a flow is given up once maxRejections datagrams failed to start it, so the rest of its copies cost nothing
	junk[len(junk)-1] = 1
	allocs = testing.AllocsPerRun(10, func() { res := tr.Datagram(n, true, false, junk, time.Now()); _ = res })
	require.Zero(t, allocs, "another datagram to a connection ID that failed isn't tried")
	for i := 2; i <= maxRejections; i++ {
		junk[6] = byte(0x80 + i)
		require.Equal(t, i == maxRejections, tr.Datagram(n, true, false, junk, time.Now()).Rejected, i)
	}
	var res Result
	allocs = testing.AllocsPerRun(10, func() { res = tr.Datagram(n, true, false, junk, time.Now()) })
	require.Equal(t, Result{}, res)
	require.Zero(t, allocs)
}

// A Retry read in the middle of a ClientHello sent in several Initials keeps what was read, and the Initials sent
// before it still open with the first connection ID's keys.
func TestTrackerRetryMidClientHello(t *testing.T) {
	odcid, cscid, rscid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{7, 7}, []byte{0xaa, 0xbb, 0xcc, 0xdd}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, _, err := deriveInitialKeys(versionV1, odcid)
	require.NoError(t, err)
	_, sk2, err := deriveInitialKeys(versionV1, rscid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	now := time.Now()
	third := len(ch) / 3
	part := func(pn uint32, from, to int) []byte {
		return sealPacket(versionV1, ck, odcid, cscid, nil, pn, encodeCryptoFrame(uint64(from), ch[from:to]), minClientInitial)
	}

	require.True(t, tr.Datagram(key, true, false, part(0, 0, third), now).Started)
	tr.Datagram(key, false, true, retryPacket(versionV1, odcid, cscid, rscid, []byte("token")), now)
	tr.Datagram(key, true, false, part(1, third, 2*third), now)
	tr.Datagram(key, true, false, part(2, 2*third, len(ch)), now)
	res := tr.Datagram(key, false, true, sealPacket(versionV1, sk2, cscid, rscid, nil, 0, encodeCryptoFrame(0, sh), 0), now)
	require.True(t, res.Done)
	require.Equal(t, tls.OfferedTLSVersion13, res.Tags.OfferedVersions&tls.OfferedTLSVersion13)
}

// Copies of a finished flow's datagrams, as from the other interfaces a datagram crosses, don't start it again.
func TestTrackerIgnoresFinishedCopies(t *testing.T) {
	dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, sk, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	client := sealInitial(t, versionV1, ck, dcid, scid, 0, 0, ch, minClientInitial)
	server := sealInitial(t, versionV1, sk, scid, dcid, 0, 0, sh, 0)
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	now := time.Now()

	require.True(t, tr.Datagram(key, true, false, client, now).Started)
	require.True(t, tr.Datagram(key, false, true, server, now).Done)
	require.Equal(t, Result{}, tr.Datagram(key, true, false, client, now))
	require.Equal(t, Result{}, tr.Datagram(key, false, true, server, now))
	require.Equal(t, Result{Finished: true}, tr.Datagram(key, true, false, client, now.Add(finishedRecopy)), "the kernel copies again")
	require.Equal(t, Result{}, tr.Datagram(key, false, true, server, now.Add(finishedRecopy)), "marked done once per interval")
	require.Zero(t, tr.Len())
	require.Empty(t, tr.held)

	tr.Expire(now.Add(2 * finishedIdle))
	require.True(t, tr.Datagram(key, true, false, client, now).Started, "a later connection on the same tuple starts")
}

// Client Initials with a token on a new connection ID cost one key derivation per flow, however many arrive.
func TestTrackerTriesRetryOnce(t *testing.T) {
	dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9}
	ch, _ := handshakeInitials(t, nil, nil)
	ck, _, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	require.True(t, tr.Datagram(key, true, false, sealInitial(t, versionV1, ck, dcid, scid, 0, 0, ch[:len(ch)/2], minClientInitial), time.Now()).Started)

	// 32 coalesced Initials with junk ciphertext, each on its own connection ID
	var junk []byte
	for i := range maxPacketsPerDatagram {
		p := []byte{0xc0, 0, 0, 0, 1, 8, byte(i), 2, 3, 4, 5, 6, 7, 8, 0, 1, 't', 0x40, 24}
		junk = append(junk, append(p, make([]byte, 24)...)...)
	}
	allocs := testing.AllocsPerRun(10, func() { tr.Datagram(key, true, false, junk, time.Now()) })
	require.Less(t, allocs, 50.0, "a key derivation costs about 90 allocations")
	require.True(t, tr.flows[key].retryTried)
}

// The perf buffers are read one CPU at a time, so a server datagram can be read before the client Initial that started
// its flow. It is held until that Initial is read.
func TestTrackerHoldsEarlyServerDatagrams(t *testing.T) {
	dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, sk, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	now := time.Now()

	res := tr.Datagram(key, false, true, sealInitial(t, versionV1, sk, scid, dcid, 0, 0, sh, 0), now)
	require.Equal(t, Result{}, res)
	require.Zero(t, tr.Len())

	res = tr.Datagram(key, true, false, sealInitial(t, versionV1, ck, dcid, scid, 0, 0, ch, minClientInitial), now)
	require.True(t, res.Started)
	require.True(t, res.Done)
	require.Equal(t, uint16(gotls.VersionTLS13), res.Tags.ChosenVersion)
	require.Equal(t, tls.OfferedTLSVersion13, res.Tags.OfferedVersions&tls.OfferedTLSVersion13)
	require.Empty(t, tr.held)
}

// Held datagrams are bounded per flow and across flows, and expire.
func TestTrackerBoundsHeldDatagrams(t *testing.T) {
	tr := NewTracker[int](16, time.Minute)
	now := time.Now()
	d := rawInitial(1200, 0)
	tr.Datagram(0, false, true, d, now)
	tr.Datagram(0, false, true, d, now)
	require.Len(t, tr.held[0].datagrams, 1, "a copy of a held datagram isn't held again")
	for i := range 2 * maxHeldDatagrams {
		tr.Datagram(0, false, true, rawInitial(1200, byte(i+1)), now)
	}
	require.Len(t, tr.held[0].datagrams, maxHeldDatagrams)
	tr.Datagram(1, false, true, rawInitial(maxHeldBytes+1, 0), now)
	require.Empty(t, tr.held[1].datagrams, "a datagram over the byte limit isn't held")
	tr.Datagram(2, false, true, make([]byte, 1200), now)
	require.NotContains(t, tr.held, 2, "a short header isn't held")
	tr.Datagram(3, false, true, append([]byte{0xe0, 0, 0, 0, 1, 0, 0, 0x44, 0xb0}, make([]byte, 1200)...), now)
	require.NotContains(t, tr.held, 3, "a Handshake packet isn't held")

	for k := range 2 * tr.maxHeld {
		tr.Datagram(k, false, true, d, now.Add(time.Duration(k)*time.Millisecond))
	}
	require.Len(t, tr.held, tr.maxHeld)
	_, ok := tr.held[2*tr.maxHeld-1]
	require.True(t, ok, "the newest flow is kept")

	tr.Expire(now.Add(time.Minute))
	require.Empty(t, tr.held)
}

// A stream's buffer grows no larger than its limit.
func TestCryptoStreamGrowthBounded(t *testing.T) {
	var s cryptoStream
	for off := 0; off < maxCryptoStream-100; off += 100 {
		s.add([]cryptoFrame{{offset: uint64(off), data: make([]byte, 100)}}, maxCryptoStream)
	}
	require.LessOrEqual(t, cap(s.buf), maxCryptoStream)
}

// CRYPTO frames at far offsets only cost the bytes they carry.
func TestCryptoStreamBoundsMemory(t *testing.T) {
	var s cryptoStream
	s.add([]cryptoFrame{{offset: maxCryptoStream - 1, data: []byte{0xaa}}}, maxCryptoStream)
	require.Empty(t, s.buf)
	require.Equal(t, 1, s.held)

	for off := uint64(1); off < maxCryptoStream; off += 2 {
		s.add([]cryptoFrame{{offset: off, data: []byte{0xbb}}}, maxCryptoStream)
	}
	require.LessOrEqual(t, s.held, maxCryptoStream)
	require.Empty(t, s.buf)

	// past the frame limit, further frames ahead of the gap are dropped
	require.Len(t, s.pending, maxPendingFrames)

	// filling offset 0 joins every frame that follows without a gap
	s.add([]cryptoFrame{{offset: 0, data: []byte{0x01}}}, maxCryptoStream)
	require.Equal(t, []byte{0x01, 0xbb}, s.buf)
	s.add([]cryptoFrame{{offset: 1, data: []byte{0xcc, 0xdd}}}, maxCryptoStream)
	require.Equal(t, []byte{0x01, 0xbb, 0xdd, 0xbb}, s.buf, "bytes already received are kept")
}

// Frames that arrive in reverse order are joined as each gap closes.
func TestCryptoStreamReverseOrder(t *testing.T) {
	var s cryptoStream
	data := []byte("0123456789")
	for i := len(data) - 2; i >= 0; i -= 2 {
		s.add([]cryptoFrame{{offset: uint64(i), data: data[i : i+2]}}, maxCryptoStream)
	}
	require.Equal(t, data, s.buf)
	require.Empty(t, s.pending)
	require.Zero(t, s.held)
}

// The RFC 9001 A.3 and RFC 9369 A.3 server Initials, which a real stack sealed with a 2-byte packet number.
func TestRFCServerInitials(t *testing.T) {
	dcid := []byte{0x83, 0x94, 0xc8, 0xf0, 0x3e, 0x51, 0x57, 0x08}
	for name, packet := range map[string]string{
		"v1": "cf000000010008f067a5502a4262b5004075c0d95a482cd0991cd25b0aac406a" +
			"5816b6394100f37a1c69797554780bb38cc5a99f5ede4cf73c3ec2493a1839b3" +
			"dbcba3f6ea46c5b7684df3548e7ddeb9c3bf9c73cc3f3bded74b562bfb19fb84" +
			"022f8ef4cdd93795d77d06edbb7aaf2f58891850abbdca3d20398c276456cbc4" +
			"2158407dd074ee",
		"v2": "dc6b3343cf0008f067a5502a4262b5004075d92faaf16f05d8a4398c47089698" +
			"baeea26b91eb761d9b89237bbf87263017915358230035f7fd3945d88965cf17" +
			"f9af6e16886c61bfc703106fbaf3cb4cfa52382dd16a393e42757507698075b2" +
			"c984c707f0a0812d8cd5a6881eaf21ceda98f4bd23f6fe1a3e2c43edd9ce7ca8" +
			"4bed8521e2e140",
	} {
		t.Run(name, func(t *testing.T) {
			b, err := hex.DecodeString(packet)
			require.NoError(t, err)
			h, _, err := parseLongHeader(b)
			require.NoError(t, err)
			require.Equal(t, packetInitial, h.typ)
			_, sk, err := deriveInitialKeys(h.version, dcid)
			require.NoError(t, err)
			payload, err := h.decrypt(sk)
			require.NoError(t, err)
			frames, err := cryptoFrames(payload)
			require.NoError(t, err)
			var s cryptoStream
			s.add(frames, maxCryptoStream)
			msgs := s.messages()
			require.Len(t, msgs, 1)
			sh, err := parseServerHello(msgs[0].body)
			require.NoError(t, err)
			require.Equal(t, uint16(gotls.VersionTLS13), sh.version)
			require.Equal(t, uint16(gotls.TLS_AES_128_GCM_SHA256), sh.cipher)
			require.Equal(t, uint16(gotls.X25519), sh.group)
		})
	}
}

// A stream that doesn't start with its hello can never produce tags, so the flow is given up.
func TestTrackerFailsHopelessStream(t *testing.T) {
	dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9}
	ck, _, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	for name, msg := range map[string][]byte{
		"not a ClientHello": {handshakeServerHello, 0, 0, 1, 0},
		"too long":          {handshakeClientHello, 0xff, 0xff, 0xff},
	} {
		tr := NewTracker[flowKey](16, time.Minute)
		res := tr.Datagram(flowKey{"a", "b"}, true, false, sealInitial(t, versionV1, ck, dcid, scid, 0, 0, msg, minClientInitial), time.Now())
		require.True(t, res.Failed, name)
		require.False(t, res.Started, name)
		require.Zero(t, tr.Len(), name)
	}
}

// Datagrams that can't start a flow count once per connection ID, so copies of one malformed datagram don't give the
// flow up.
func TestTrackerRejectsJunkStart(t *testing.T) {
	tr := NewTracker[int](16, time.Minute)
	for key, b := range [][]byte{{0x40, 1, 2, 3, 4, 5, 6, 7}, make([]byte, minClientInitial)} {
		// copies of one malformed datagram count once
		for range 2 * maxRejections {
			require.Equal(t, Result{}, tr.Datagram(key, true, false, b, time.Now()))
		}
		require.Zero(t, tr.Len())
		require.EqualValues(t, 1, tr.rejected[key].n)
	}
}

// rawInitial is a v1 Initial header of size bytes with an undecryptable payload that starts with tag.
func rawInitial(size int, tag byte) []byte {
	l := size - 10
	return append([]byte{0xc0, 0, 0, 0, 1, 0, 0, 0, 0x40 | byte(l>>8), byte(l), tag}, make([]byte, l-1)...)
}

// A server Initial stashed before a Retry makes room by dropping only as many client Initials as it needs.
func TestTrackerStashPrefersServer(t *testing.T) {
	f := &flow{decrypted: true}
	for i := range maxStashed + 1 {
		f.stashPacket(true, rawInitial(1200, byte(i)))
	}
	require.Equal(t, maxStashed, len(f.stash))
	f.stashPacket(false, rawInitial(1200, 0xff))
	require.Equal(t, maxStashed, len(f.stash))
	var tags []byte
	for _, s := range f.stash {
		require.Equal(t, s.packet[10] != 0xff, s.fromClient)
		tags = append(tags, s.packet[10])
	}
	require.Equal(t, []byte{1, 2, 3, 0xff}[4-maxStashed:], tags, "the oldest client Initial is dropped")
	f.stashPacket(true, rawInitial(1200, 0xfe))
	require.Equal(t, maxStashed, len(f.stash), "a client Initial doesn't drop a server one")
	f.stashPacket(false, rawInitial(maxStashBytes-1100, 0xfd))
	require.Equal(t, maxStashed, len(f.stash), "client Initials aren't dropped for a server Initial that won't fit anyway")
	f.stashPacket(false, rawInitial(3000, 0xfd))
	require.Equal(t, 3, len(f.stash), "the byte limit drops as many client Initials as needed")
	require.Equal(t, 5400, f.stashBytes)
}

// A key already counted keeps counting when the rejection map is full, so it is still given up after maxRejections.
func TestTrackerRejectionsCountWhenFull(t *testing.T) {
	tr := NewTracker[int](4, time.Minute)
	now := time.Now()
	for k := range 4 * tr.maxFlows {
		tr.reject(k, []byte{byte(k)}, now)
	}
	require.Equal(t, Result{}, tr.reject(4*tr.maxFlows, []byte{1}, now))
	require.NotContains(t, tr.rejected, 4*tr.maxFlows, "a new key isn't counted when full")
	for i := 2; i < maxRejections; i++ {
		require.Equal(t, Result{}, tr.reject(0, []byte{0xff, byte(i)}, now))
	}
	require.Equal(t, Result{Rejected: true}, tr.reject(0, []byte{0xfe}, now))
}

// A corrupted copy of the first client Initial read before the real one doesn't lose the flow.
func TestTrackerCorruptedFirstInitial(t *testing.T) {
	dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9}
	ch, _ := handshakeInitials(t, nil, nil)
	ck, _, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	first := sealInitial(t, versionV1, ck, dcid, scid, 0, 0, ch, minClientInitial)
	corrupted := bytes.Clone(first)
	corrupted[len(corrupted)-1] ^= 0xff
	require.Equal(t, Result{}, tr.Datagram(key, true, false, corrupted, time.Now()))
	require.True(t, tr.Datagram(key, true, false, first, time.Now()).Started)
}

// A flow whose kernel budget entry the server's padded Initial started has its sides swapped, in either read order,
// though the server sends one Initial datagram.
func TestTrackerServerStartedFlow(t *testing.T) {
	dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9, 9, 9, 9, 9}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, sk, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	client := sealInitial(t, versionV1, ck, dcid, scid, 0, 0, ch, minClientInitial)
	// the server may keep the client's first connection ID or choose its own
	servers := [][]byte{
		sealInitial(t, versionV1, sk, scid, dcid, 0, 0, sh, minClientInitial),
		sealInitial(t, versionV1, sk, scid, []byte{5, 5, 5, 5, 5, 5, 5, 5}, 0, 0, sh, minClientInitial),
	}
	for i := range 4 {
		clientFirst, server := i%2 == 1, servers[i/2]
		tr := NewTracker[flowKey](16, time.Minute)
		key := flowKey{"client", "server"}
		// the kernel calls the server the client; the client sends with the tuple flipped
		var res Result
		if clientFirst {
			require.Equal(t, Result{}, tr.Datagram(key, false, true, client, time.Now()))
			res = tr.Datagram(key, true, false, server, time.Now())
		} else {
			require.Equal(t, Result{}, tr.Datagram(key, true, false, server, time.Now()))
			res = tr.Datagram(key, false, true, client, time.Now())
		}
		require.True(t, res.Started, clientFirst)
		require.True(t, res.Done, clientFirst)
		require.Equal(t, uint16(gotls.VersionTLS13), res.Tags.ChosenVersion)
	}
}

// When the kernel's budget entry is evicted and the server's Initial starts it again, the kernel's labels invert, but
// the tuple direction keeps each datagram's side.
func TestTrackerKernelLabelsInvert(t *testing.T) {
	dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9, 9, 9, 9, 9}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, sk, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	res := tr.Datagram(key, true, false, sealInitial(t, versionV1, ck, dcid, scid, 0, 0, ch, minClientInitial), time.Now())
	require.True(t, res.Started)
	require.False(t, res.Done)
	res = tr.Datagram(key, true, true, sealInitial(t, versionV1, sk, scid, dcid, 0, 0, sh, minClientInitial), time.Now())
	require.True(t, res.Done)
	require.Equal(t, uint16(gotls.VersionTLS13), res.Tags.ChosenVersion)
}

// When the server's Initial started the kernel's budget entry, its Retry carries the client label and is still read.
func TestTrackerServerStartedRetry(t *testing.T) {
	odcid, cscid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{7, 7, 7, 7, 7, 7, 7, 7}
	rscid, sscid := []byte{3, 3, 3, 3, 3, 3, 3, 3}, []byte{4, 4, 4, 4, 4, 4, 4, 4}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, _, err := deriveInitialKeys(versionV1, odcid)
	require.NoError(t, err)
	ck2, sk2, err := deriveInitialKeys(versionV1, rscid)
	require.NoError(t, err)
	token := []byte("retry-token")
	retry := retryPacket(versionV1, odcid, cscid, rscid, token)
	first := sealPacket(versionV1, ck, odcid, cscid, nil, 0, encodeCryptoFrame(0, ch[:len(ch)/2]), minClientInitial)
	again := sealPacket(versionV1, ck2, rscid, cscid, token, 1, encodeCryptoFrame(0, ch[:len(ch)/2]), minClientInitial)
	// the client's later Initials go to the server's connection ID, under the keys from the Retry's
	ack := sealPacket(versionV1, ck2, sscid, cscid, token, 2, []byte{0x02, 0, 0, 0, 0}, minClientInitial)
	rest := sealPacket(versionV1, ck2, sscid, cscid, token, 3, encodeCryptoFrame(uint64(len(ch)/2), ch[len(ch)/2:]), minClientInitial)
	serverHello := sealPacket(versionV1, sk2, cscid, sscid, nil, 0, encodeCryptoFrame(0, sh), minClientInitial)

	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	// the kernel calls the server the client; the client sends with the tuple flipped
	var done Result
	for _, d := range []struct {
		fromServer bool
		b          []byte
	}{{true, retry}, {false, ack}, {false, first}, {true, serverHello}, {false, again}, {false, rest}} {
		if res := tr.Datagram(key, d.fromServer, d.fromServer, d.b, time.Now()); res.Done {
			done = res
		}
	}
	require.True(t, done.Done)
	require.Equal(t, uint16(gotls.VersionTLS13), done.Tags.ChosenVersion)
}

// When the budget entry is restarted mid-handshake, the kernel's client side can hold Initials from both sides, on two
// connection IDs, before the client's first Initial is read with the server label.
func TestTrackerSwapAfterTwoRejections(t *testing.T) {
	dcid, cscid, sscid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{7, 7, 7, 7, 7, 7, 7, 7}, []byte{4, 4, 4, 4, 4, 4, 4, 4}
	ch, sh := handshakeInitials(t, nil, nil)
	ck, sk, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	first := sealInitial(t, versionV1, ck, dcid, cscid, 0, 0, ch, minClientInitial)
	ack := sealPacket(versionV1, ck, sscid, cscid, nil, 1, []byte{0x02, 0, 0, 0, 0}, minClientInitial)
	serverHello := sealInitial(t, versionV1, sk, cscid, sscid, 0, 0, sh, minClientInitial)

	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	require.Equal(t, Result{}, tr.Datagram(key, true, true, serverHello, time.Now()))
	require.Equal(t, Result{}, tr.Datagram(key, true, false, ack, time.Now()))
	require.Equal(t, uint8(2), tr.rejected[key].n)
	res := tr.Datagram(key, false, false, first, time.Now())
	require.True(t, res.Done)
	require.Equal(t, uint16(gotls.VersionTLS13), res.Tags.ChosenVersion)
}
