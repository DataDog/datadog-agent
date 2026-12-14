// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package tls

import (
	"crypto/tls"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

func handshakeMessage(typ byte, body []byte) []byte {
	return append([]byte{typ, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
}

// tls12Flight is a TLS 1.2 ServerHello, Certificate, ServerKeyExchange and ServerHelloDone, split into records of at
// most recordSize bytes of handshake data
func tls12Flight(suite uint16, ske []byte, recordSize int) []byte {
	hello := binary.BigEndian.AppendUint16(nil, tls.VersionTLS12)
	hello = append(hello, make([]byte, 32)...) // random
	hello = append(hello, 0)                   // session id
	hello = binary.BigEndian.AppendUint16(hello, suite)
	hello = append(hello, 0) // compression
	var stream []byte
	stream = append(stream, handshakeMessage(handshakeServerHello, hello)...)
	stream = append(stream, handshakeMessage(11, make([]byte, 300))...) // Certificate
	stream = append(stream, handshakeMessage(handshakeServerKeyExchange, ske)...)
	stream = append(stream, handshakeMessage(handshakeServerHelloDone, nil)...)
	var data []byte
	for len(stream) > 0 {
		n := min(recordSize, len(stream))
		data = append(data, ContentTypeHandshake, 0x03, 0x03)
		data = binary.BigEndian.AppendUint16(data, uint16(n))
		data = append(data, stream[:n]...)
		stream = stream[n:]
	}
	return data
}

func ecdheParams(curve tls.CurveID) []byte {
	params := []byte{curveTypeNamedCurve}
	params = binary.BigEndian.AppendUint16(params, uint16(curve))
	params = append(params, 32)
	return append(params, make([]byte, 32+8)...) // point, then a signature
}

func dheParams(prime []byte) []byte {
	params := binary.BigEndian.AppendUint16(nil, uint16(len(prime)))
	return append(params, prime...)
}

func TestParseServerKeyExchange(t *testing.T) {
	prime := append([]byte{0x00, 0x7F}, make([]byte, 127)...) // leading zero byte, then a 1023-bit value
	tests := []struct {
		name       string
		suite      uint16
		ske        []byte
		recordSize int
		cut        int
		want       Tags
	}{
		{name: "ecdhe one record", suite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, ske: ecdheParams(tls.CurveP256),
			recordSize: 1 << 14, want: Tags{KeyExchangeGroup: uint16(tls.CurveP256)}},
		{name: "ecdhe fragmented", suite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, ske: ecdheParams(tls.X25519),
			recordSize: 50, want: Tags{KeyExchangeGroup: uint16(tls.X25519)}},
		{name: "dhe", suite: 0x009E, ske: dheParams(prime), recordSize: 1 << 14, want: Tags{DHEPrimeBits: 1023}},
		{name: "rsa key exchange", suite: tls.TLS_RSA_WITH_AES_128_GCM_SHA256, ske: ecdheParams(tls.CurveP256),
			recordSize: 1 << 14},
		{name: "truncated", suite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, ske: ecdheParams(tls.CurveP256),
			recordSize: 1 << 14, cut: 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := tls12Flight(tt.suite, tt.ske, tt.recordSize)
			data = data[:len(data)-tt.cut]
			tags := Tags{ChosenVersion: tls.VersionTLS12, CipherSuite: tt.suite}
			ParseServerKeyExchange(data, &tags)
			tt.want.ChosenVersion, tt.want.CipherSuite = tls.VersionTLS12, tt.suite
			require.Equal(t, tt.want, tags)
		})
	}

	t.Run("tls 1.3 ignored", func(t *testing.T) {
		tags := Tags{ChosenVersion: tls.VersionTLS13, CipherSuite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}
		ParseServerKeyExchange(tls12Flight(tags.CipherSuite, ecdheParams(tls.CurveP256), 1<<14), &tags)
		require.Zero(t, tags.KeyExchangeGroup)
	})

	t.Run("stops at ServerHelloDone", func(t *testing.T) {
		suite := tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256
		data := handshakeRecord(handshakeServerHelloDone, nil, 0)
		data = append(data, handshakeRecord(handshakeServerKeyExchange, ecdheParams(tls.CurveP256), 0)...)
		tags := Tags{ChosenVersion: tls.VersionTLS12, CipherSuite: suite}
		ParseServerKeyExchange(data, &tags)
		require.Zero(t, tags.KeyExchangeGroup)
	})
}
