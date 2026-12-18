// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package tls

import (
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func helloExtension(typ uint16, data []byte) []byte {
	extension := binary.BigEndian.AppendUint16(nil, typ)
	extension = binary.BigEndian.AppendUint16(extension, uint16(len(data)))
	return append(extension, data...)
}

// handshakeRecord wraps a handshake message in a record whose length is recordLength, or that of the message if 0
func handshakeRecord(handshakeType byte, body []byte, recordLength int) []byte {
	message := []byte{handshakeType, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	message = append(message, body...)
	if recordLength == 0 {
		recordLength = len(message)
	}
	record := []byte{ContentTypeHandshake, 0x03, 0x03}
	record = binary.BigEndian.AppendUint16(record, uint16(recordLength))
	return append(record, message...)
}

func serverHelloBody(extensions ...[]byte) []byte {
	body := binary.BigEndian.AppendUint16(nil, tls.VersionTLS12)
	body = append(body, make([]byte, 32)...)
	body = append(body, 0) // session ID
	body = binary.BigEndian.AppendUint16(body, tls.TLS_AES_256_GCM_SHA384)
	body = append(body, 0) // null compression method
	var encoded []byte
	for _, extension := range extensions {
		encoded = append(encoded, extension...)
	}
	body = binary.BigEndian.AppendUint16(body, uint16(len(encoded)))
	return append(body, encoded...)
}

func clientHelloBody(versions ...uint16) []byte {
	body := binary.BigEndian.AppendUint16(nil, tls.VersionTLS12)
	body = append(body, make([]byte, 32)...)
	body = append(body, 0) // session ID
	body = binary.BigEndian.AppendUint16(body, 2)
	body = binary.BigEndian.AppendUint16(body, tls.TLS_AES_128_GCM_SHA256)
	body = append(body, 1, 0) // one null compression method
	list := []byte{byte(2 * len(versions))}
	for _, version := range versions {
		list = binary.BigEndian.AppendUint16(list, version)
	}
	extensions := helloExtension(extensionSupportedVersions, list)
	body = binary.BigEndian.AppendUint16(body, uint16(len(extensions)))
	return append(body, extensions...)
}

func TestParseHelloPostQuantumServerHello(t *testing.T) {
	keyShare := binary.BigEndian.AppendUint16(nil, uint16(tls.X25519MLKEM768))
	keyShare = binary.BigEndian.AppendUint16(keyShare, 1120)
	keyShare = append(keyShare, make([]byte, 1120)...)
	record := handshakeRecord(handshakeServerHello, serverHelloBody(
		helloExtension(extensionSupportedVersions, binary.BigEndian.AppendUint16(nil, tls.VersionTLS13)),
		helloExtension(extensionKeyShare, keyShare),
	), 0)

	tags, ok := ParseHello(record)
	require.True(t, ok)
	require.Equal(t, Tags{ChosenVersion: tls.VersionTLS13, CipherSuite: tls.TLS_AES_256_GCM_SHA384, KeyExchangeGroup: 0x11EC}, tags)
	require.Contains(t, tags.GetDynamicTags(), "tls.key_exchange_group:0x11EC")
}

func TestParseHelloClientHello(t *testing.T) {
	tags, ok := ParseHello(handshakeRecord(handshakeClientHello, clientHelloBody(tls.VersionTLS13, tls.VersionTLS12, 0x0a0a), 0))
	require.True(t, ok)
	require.Equal(t, Tags{OfferedVersions: OfferedTLSVersion12 | OfferedTLSVersion13}, tags)
}

func TestParseHelloRecordShapes(t *testing.T) {
	body := clientHelloBody(tls.VersionTLS13)
	message := 4 + len(body)

	// the hello is followed by another message in its record, which is not captured
	tags, ok := ParseHello(handshakeRecord(handshakeClientHello, body, message+100))
	require.True(t, ok)
	require.Equal(t, OfferedTLSVersion13, tags.OfferedVersions)

	// the hello continues in the next record
	_, ok = ParseHello(handshakeRecord(handshakeClientHello, body, message-1))
	require.False(t, ok)

	// the hello is truncated
	record := handshakeRecord(handshakeClientHello, body, 0)
	for length := range len(record) {
		_, ok = ParseHello(record[:length])
		require.False(t, ok, "length %d", length)
	}

	// other handshake messages and record types
	_, ok = ParseHello(handshakeRecord(11, body, 0))
	require.False(t, ok)
	other := append([]byte(nil), record...)
	other[0] = ContentTypeApplicationData
	_, ok = ParseHello(other)
	require.False(t, ok)
}

func TestParseAlert(t *testing.T) {
	alert := func(length uint16, body ...byte) []byte {
		record := binary.BigEndian.AppendUint16([]byte{ContentTypeAlert, 0x03, 0x03}, length)
		return append(record, body...)
	}
	tests := []struct {
		name        string
		record      []byte
		description uint8
		ok          bool
	}{
		{"fatal-handshake-failure", alert(2, 2, 40), 40, true},
		{"fatal-protocol-version", alert(2, 2, 70), 70, true},
		{"warning", alert(2, 1, 40), 0, false},
		{"close-notify", alert(2, 2, 0), 0, false},
		{"encrypted", append(alert(26, 2, 40), make([]byte, 24)...), 0, false},
		{"truncated", alert(2, 2), 0, false},
		{"not-tls-version", []byte{ContentTypeAlert, 0x02, 0x00, 0x00, 0x02, 2, 40}, 0, false},
		{"not-an-alert", append([]byte{ContentTypeHandshake, 0x03, 0x03, 0x00, 0x02}, 2, 40), 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			description, ok := ParseAlert(tt.record)
			require.Equal(t, tt.ok, ok)
			require.Equal(t, tt.description, description)
		})
	}
}

func TestRecordLength(t *testing.T) {
	_, ok := RecordLength([]byte{ContentTypeHandshake, 3, 3, 0})
	require.False(t, ok)
	length, ok := RecordLength([]byte{ContentTypeHandshake, 3, 3, 0x01, 0x02})
	require.True(t, ok)
	require.Equal(t, 5+0x0102, length)
}

// clientHelloRecord returns the first record a crypto/tls client sends with cfg
func clientHelloRecord(t *testing.T, cfg *tls.Config) []byte {
	clientConn, serverConn := net.Pipe()
	defer serverConn.Close()
	go func() {
		defer clientConn.Close()
		cfg.InsecureSkipVerify = true
		_ = tls.Client(clientConn, cfg).Handshake()
	}()
	header := make([]byte, RecordHeaderLength)
	_, err := io.ReadFull(serverConn, header)
	require.NoError(t, err)
	length, _ := RecordLength(header)
	record := append(header, make([]byte, length-RecordHeaderLength)...)
	_, err = io.ReadFull(serverConn, record[RecordHeaderLength:])
	require.NoError(t, err)
	return record
}

func TestParseHelloOfferedPQGroupsCryptoTLS(t *testing.T) {
	// the module's godebug settings turn the ML-KEM hybrids off, but the processes the tracer observes use them
	t.Setenv("GODEBUG", "tlsmlkem=1")
	tags, ok := ParseHello(clientHelloRecord(t, &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519MLKEM768, tls.X25519}}))
	require.True(t, ok)
	require.Equal(t, OfferedPQGroupX25519MLKEM768, tags.OfferedPQGroups)

	tags, ok = ParseHello(clientHelloRecord(t, &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256}}))
	require.True(t, ok)
	require.Zero(t, tags.OfferedPQGroups)
	require.NotZero(t, tags.OfferedVersions)
}

// clientHelloWithGroups is a TLS 1.3 ClientHello whose supported_groups extension holds data
func clientHelloWithGroups(data []byte) []byte {
	body := binary.BigEndian.AppendUint16(nil, tls.VersionTLS12)
	body = append(body, make([]byte, 32)...)
	body = append(body, 0) // session ID
	body = binary.BigEndian.AppendUint16(body, 2)
	body = binary.BigEndian.AppendUint16(body, tls.TLS_AES_128_GCM_SHA256)
	body = append(body, 1, 0) // one null compression method
	extensions := helloExtension(extensionSupportedGroups, data)
	extensions = append(extensions, helloExtension(extensionSupportedVersions, []byte{2, 0x03, 0x04})...)
	body = binary.BigEndian.AppendUint16(body, uint16(len(extensions)))
	body = append(body, extensions...)
	return handshakeRecord(handshakeClientHello, body, 0)
}

func groupList(groups ...uint16) []byte {
	list := binary.BigEndian.AppendUint16(nil, uint16(2*len(groups)))
	for _, group := range groups {
		list = binary.BigEndian.AppendUint16(list, group)
	}
	return list
}

func TestParseHelloOfferedPQGroups(t *testing.T) {
	sixteen := make([]uint16, maxSupportedGroups)
	for i := range sixteen {
		sixteen[i] = 0x0a0a // GREASE
	}
	tests := []struct {
		name string
		data []byte
		want uint8
	}{
		{name: "hybrids", data: groupList(0x0a0a, 0x11EC, 0x11EB, uint16(tls.X25519)), want: OfferedPQGroupX25519MLKEM768 | OfferedPQGroupSecP256r1MLKEM768},
		{name: "classical", data: groupList(uint16(tls.X25519), uint16(tls.CurveP256))},
		{name: "16th group read", data: groupList(append(sixteen[:maxSupportedGroups-1:maxSupportedGroups-1], 0x11EC)...), want: OfferedPQGroupX25519MLKEM768},
		{name: "17th group not read", data: groupList(append(sixteen, 0x11EC)...)},
		{name: "list shorter than extension", data: append(groupList(0x11EC), 0, 0)},
		{name: "odd list length", data: []byte{0, 3, 0x11, 0xEC, 0}},
		{name: "truncated length", data: []byte{0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tags, ok := ParseHello(clientHelloWithGroups(tt.data))
			require.True(t, ok)
			require.Equal(t, tt.want, tags.OfferedPQGroups)
			// a malformed list leaves the rest of the hello valid
			require.Equal(t, OfferedTLSVersion13, tags.OfferedVersions)
		})
	}
}
