// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package quic

import (
	"bytes"
	gotls "crypto/tls"
	"encoding/binary"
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
				res = tr.Datagram(key, true, d, now)
			}
			require.True(t, res.Updated)
			require.Equal(t, tls.OfferedTLSVersion13, res.Tags.OfferedVersions)
			require.False(t, res.Done)

			for _, d := range initials(t, tt.version, sk, scid, dcid, sh, 1100, 0) {
				res = tr.Datagram(key, false, d, now)
			}
			require.True(t, res.Done)
			require.Equal(t, uint16(gotls.VersionTLS13), res.Tags.ChosenVersion)
			require.Equal(t, uint16(gotls.TLS_AES_128_GCM_SHA256), res.Tags.CipherSuite)
			require.Equal(t, uint16(tt.wantGroup), res.Tags.KeyExchangeGroup)
			require.Zero(t, tr.Len())
		})
	}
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
	res := tr.Datagram(key, true, bytes.Join(cd, nil), time.Now())
	require.True(t, res.Updated)
	res = tr.Datagram(key, false, bytes.Join(initials(t, versionV1, sk, nil, dcid, sh, 1100, 0), nil), time.Now())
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
	require.False(t, tr.Datagram(flowKey{"a", "b"}, true, small, time.Now()).Updated)
	require.Zero(t, tr.Len())

	// past the flow limit
	big := sealInitial(t, versionV1, ck, dcid, nil, 0, 0, []byte{handshakeClientHello, 0, 0, 0}, minClientInitial)
	tr.Datagram(flowKey{"a", "b"}, true, big, time.Now())
	require.True(t, tr.Datagram(flowKey{"c", "d"}, true, big, time.Now()).Full)
	require.Equal(t, 1, tr.Len())

	tr.Expire(time.Now().Add(2 * time.Minute))
	require.Zero(t, tr.Len())
}

// A datagram that doesn't decrypt as a client Initial, such as the server's Initial seen first, doesn't hold a slot.
func TestTrackerDropsUndecryptableStart(t *testing.T) {
	dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9}
	_, sk, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](16, time.Minute)
	// the server addresses the client's connection ID, so keys derived from it don't open the packet
	serverFirst := sealInitial(t, versionV1, sk, scid, dcid, 0, 0, []byte{handshakeServerHello, 0, 0, 0}, minClientInitial)
	require.False(t, tr.Datagram(flowKey{"a", "b"}, false, serverFirst, time.Now()).Updated)
	require.Zero(t, tr.Len())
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
	res := tr.Datagram(key, true, sealInitial(t, versionV1, ck, dcid, scid, 0, 0, ch[:len(ch)/2], minClientInitial), now)
	require.False(t, res.Updated)
	res = tr.Datagram(key, false, sealInitial(t, versionV1, sk, scid, dcid, 0, 0, sh, 0), now)
	require.True(t, res.Updated)
	require.False(t, res.Done)
	require.Equal(t, 1, tr.Len())

	res = tr.Datagram(key, true, sealInitial(t, versionV1, ck, dcid, scid, 1, uint64(len(ch)/2), ch[len(ch)/2:], minClientInitial), now)
	require.True(t, res.Updated)
	require.Equal(t, tls.OfferedTLSVersion13, res.Tags.OfferedVersions&tls.OfferedTLSVersion13)
	res = tr.Datagram(key, false, sealInitial(t, versionV1, sk, scid, dcid, 1, uint64(len(sh)), nil, 0), now)
	require.True(t, res.Done)
}

// After a Retry, the client starts over on the Retry's connection ID and the server's Initials use keys from it.
func TestTrackerRetry(t *testing.T) {
	for _, version := range []uint32{versionV1, versionV2} {
		odcid, cscid, rscid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{7, 7}, []byte{0xaa, 0xbb, 0xcc, 0xdd}
		ch, sh := handshakeInitials(t, nil, nil)
		ck, _, err := deriveInitialKeys(version, odcid)
		require.NoError(t, err)
		tr := NewTracker[flowKey](16, time.Minute)
		key := flowKey{"client", "server"}
		now := time.Now()
		token := []byte("retry-token")

		require.True(t, tr.Datagram(key, true, sealPacket(version, ck, odcid, cscid, nil, 0, encodeCryptoFrame(0, ch), minClientInitial), now).Updated)

		retryBits := byte(3)
		if version == versionV2 {
			retryBits = 0
		}
		retry := []byte{0xc0 | retryBits<<4}
		retry = binary.BigEndian.AppendUint32(retry, version)
		retry = append(retry, byte(len(cscid)))
		retry = append(retry, cscid...)
		retry = append(retry, byte(len(rscid)))
		retry = append(retry, rscid...)
		retry = append(retry, token...)
		retry = append(retry, make([]byte, 16)...) // integrity tag
		tr.Datagram(key, false, retry, now)

		ck2, sk2, err := deriveInitialKeys(version, rscid)
		require.NoError(t, err)
		tr.Datagram(key, true, sealPacket(version, ck2, rscid, cscid, token, 1, encodeCryptoFrame(0, ch), minClientInitial), now)
		res := tr.Datagram(key, false, sealPacket(version, sk2, cscid, rscid, nil, 0, encodeCryptoFrame(0, sh), 0), now)
		require.True(t, res.Done, "version %#x", version)
		require.Equal(t, uint16(gotls.VersionTLS13), res.Tags.ChosenVersion)
		require.Equal(t, tls.OfferedTLSVersion13, res.Tags.OfferedVersions&tls.OfferedTLSVersion13)
	}
}

// CRYPTO frames at far offsets only cost the bytes they carry.
func TestCryptoStreamBoundsMemory(t *testing.T) {
	var s cryptoStream
	s.add([]cryptoFrame{{offset: maxCryptoStream - 1, data: []byte{0xaa}}})
	require.Empty(t, s.buf)
	require.Equal(t, 1, s.held)

	for off := uint64(1); off < maxCryptoStream; off += 2 {
		s.add([]cryptoFrame{{offset: off, data: []byte{0xbb}}})
	}
	require.LessOrEqual(t, s.held, maxCryptoStream)
	require.Empty(t, s.buf)

	// filling offset 0 joins every frame that follows without a gap
	s.add([]cryptoFrame{{offset: 0, data: []byte{0x01}}})
	require.Equal(t, []byte{0x01, 0xbb}, s.buf)
	s.add([]cryptoFrame{{offset: 1, data: []byte{0xcc, 0xdd}}})
	require.Equal(t, []byte{0x01, 0xbb, 0xdd, 0xbb}, s.buf, "bytes already received are kept")
}
