// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package quic

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInitialKeyMaterial(t *testing.T) {
	dcid, _ := hex.DecodeString("8394c8f03e515708")
	tests := []struct {
		name    string
		salt    []byte
		prefix  string
		label   string
		key, iv string
		hp      string
	}{
		// RFC 9001 Appendix A.1
		{"v1 client", saltV1, "quic ", "client in", "1f369613dd76d5467730efcbe3b1a22d", "fa044b2f42a3fd3b46fb255c", "9f50449e04a0e810283a1e9933adedd2"},
		{"v1 server", saltV1, "quic ", "server in", "cf3a5331653c364c88f0f379b6067e37", "0ac1493ca1905853b0bba03e", "c206b8d9b9f0f37644430b490eeaa314"},
		// RFC 9369 Appendix A.1
		{"v2 client", saltV2, "quicv2 ", "client in", "8b1a0bc121284290a29e0971b5cd045d", "91f73e2351d8fa91660e909f", "45b95e15235d6f45a6b19cbcb0294ba9"},
		{"v2 server", saltV2, "quicv2 ", "server in", "82db637861d55e1d011f19ea71d5d2a7", "dd13c276499c0249d3310652", "edf6d05c83121201b436e16877593c3a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initial, err := hkdf.Extract(sha256.New, dcid, tt.salt)
			require.NoError(t, err)
			key, iv, hp, err := initialKeyMaterial(initial, tt.label, tt.prefix)
			require.NoError(t, err)
			require.Equal(t, tt.key, hex.EncodeToString(key))
			require.Equal(t, tt.iv, hex.EncodeToString(iv))
			require.Equal(t, tt.hp, hex.EncodeToString(hp))
		})
	}
}

func TestPacketTypeV2(t *testing.T) {
	// RFC 9369 Section 3.2
	require.Equal(t, packetRetry, packetType(versionV2, 0))
	require.Equal(t, packetInitial, packetType(versionV2, 1))
	require.Equal(t, packetZeroRTT, packetType(versionV2, 2))
	require.Equal(t, packetHandshake, packetType(versionV2, 3))
}

func TestCryptoStreamOutOfOrder(t *testing.T) {
	var s cryptoStream
	msg := []byte{handshakeClientHello, 0, 0, 3, 'a', 'b', 'c'}
	s.add([]cryptoFrame{{offset: 4, data: msg[4:]}}, maxCryptoStream)
	require.Empty(t, s.messages())
	s.add([]cryptoFrame{{offset: 0, data: msg[:4]}, {offset: 4, data: msg[4:]}}, maxCryptoStream)
	m := s.messages()
	require.Len(t, m, 1)
	require.Equal(t, []byte("abc"), m[0].body)
}

func TestCryptoStreamParsesOnce(t *testing.T) {
	var s cryptoStream
	s.add([]cryptoFrame{{offset: 0, data: make([]byte, 4*100)}}, maxCryptoStream)
	require.Len(t, s.messages(), 100)
	require.Empty(t, s.messages())
	s.add([]cryptoFrame{{offset: 400, data: []byte{handshakeClientHello, 0, 0, 1}}}, maxCryptoStream)
	require.Empty(t, s.messages())
	s.add([]cryptoFrame{{offset: 404, data: []byte{'x'}}}, maxCryptoStream)
	m := s.messages()
	require.Len(t, m, 1)
	require.Equal(t, uint8(handshakeClientHello), m[0].typ)
}

func TestParseLongHeaderRejectsGarbage(t *testing.T) {
	for _, b := range [][]byte{
		nil,
		{0x40, 1, 2, 3, 4, 5, 6, 7},
		{0xc0, 0, 0, 0, 1, 0xff, 0, 0}, // dcid longer than the datagram
		{0xc0, 0x0a, 0x0a, 0x0a, 0x0a, 0, 0, 0, 0, 0, 0},                  // unknown version
		append([]byte{0xc0, 0, 0, 0, 1, 0, 0, 0x7f}, make([]byte, 10)...), // token past the end
	} {
		_, _, err := parseLongHeader(b)
		require.Error(t, err)
	}
}
