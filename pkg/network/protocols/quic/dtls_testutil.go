// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package quic

import (
	"bufio"
	"bytes"
	gotls "crypto/tls"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

//go:embed testdata/dtls1*.txt
var dtlsCaptures embed.FS

// DTLSCaptureCase names a captured handshake and the tags read from it.
type DTLSCaptureCase struct {
	Name string
	Tags tls.Tags
}

var dtls12Tags = tls.Tags{
	ChosenVersion:   tls.VersionDTLS12,
	CipherSuite:     gotls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
	OfferedVersions: tls.OfferedDTLSVersion12,
}

func dtls13Tags(group uint16) tls.Tags {
	return tls.Tags{
		ChosenVersion:    tls.VersionDTLS13,
		CipherSuite:      gotls.TLS_AES_256_GCM_SHA384,
		OfferedVersions:  tls.OfferedDTLSVersion13,
		KeyExchangeGroup: group,
	}
}

// DTLSCaptures lists the captured handshakes in testdata: DTLS 1.2 from OpenSSL and DTLS 1.3 from wolfSSL.
var DTLSCaptures = []DTLSCaptureCase{
	{"dtls12_hello_verify", dtls12Tags},
	{"dtls12_fragmented", dtls12Tags},
	{"dtls13_x25519_ml_kem_768", dtls13Tags(uint16(gotls.X25519MLKEM768))},
	{"dtls13_p384_ml_kem_1024", dtls13Tags(0x11ed)}, // SecP384r1MLKEM1024
	{"dtls13_hello_retry", dtls13Tags(uint16(gotls.CurveP521))},
}

// DTLSCapture returns the client's and the server's datagrams of a captured handshake, in the order they were sent.
// Each datagram is labeled with the side that sent it.
func DTLSCapture(t testing.TB, name string) []CapturedDatagram {
	t.Helper()
	data, err := dtlsCaptures.ReadFile("testdata/" + name + ".txt")
	require.NoError(t, err)
	var out []CapturedDatagram
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		side, payload, ok := strings.Cut(line, " ")
		require.True(t, ok, line)
		b, err := hex.DecodeString(payload)
		require.NoError(t, err)
		out = append(out, CapturedDatagram{FromClient: side == "c", Payload: b})
	}
	require.NoError(t, sc.Err())
	return out
}

// CapturedDatagram is a UDP payload and the side that sent it.
type CapturedDatagram struct {
	FromClient bool
	Payload    []byte
}

// DTLS13Datagrams runs a TLS 1.3 handshake through crypto/tls and returns its hellos encoded as DTLS 1.3 sends them
// (RFC 9147): legacy versions of DTLS 1.2, an empty cookie in the ClientHello, DTLS 1.3 in supported_versions, and
// each message in epoch 0 handshake records fragmented to datagrams of at most mtu bytes.
func DTLS13Datagrams(t testing.TB, clientCurves, serverCurves []gotls.CurveID, mtu int) (client, server [][]byte) {
	t.Helper()
	ch, sh := handshakeInitials(t, clientCurves, serverCurves)
	return dtlsFlight(t, ch, mtu), dtlsFlight(t, sh, mtu)
}

// dtlsFlight converts the TLS 1.3 hellos in data to DTLS 1.3 datagrams.
func dtlsFlight(t testing.TB, data []byte, mtu int) [][]byte {
	var out [][]byte
	maxFrag := mtu - dtlsRecordHeader - dtlsHandshakeHeader
	require.Positive(t, maxFrag)
	var recordSeq uint64
	for seq := uint16(0); len(data) > 0; seq++ {
		require.GreaterOrEqual(t, len(data), 4)
		typ, n := data[0], int(uint24(data[1:]))
		require.GreaterOrEqual(t, len(data), 4+n)
		body := toDTLS13Hello(t, typ, data[4:4+n])
		data = data[4+n:]
		for off := 0; off == 0 || off < len(body); off += maxFrag {
			frag := body[off:min(off+maxFrag, len(body))]
			d := []byte{dtlsHandshake, 0xfe, 0xfd, 0, 0}
			d = append(d, byte(recordSeq>>40), byte(recordSeq>>32), byte(recordSeq>>24), byte(recordSeq>>16), byte(recordSeq>>8), byte(recordSeq))
			d = binary.BigEndian.AppendUint16(d, uint16(dtlsHandshakeHeader+len(frag)))
			d = append(d, typ)
			d = appendUint24(d, len(body))
			d = binary.BigEndian.AppendUint16(d, seq)
			d = appendUint24(d, off)
			d = appendUint24(d, len(frag))
			out = append(out, append(d, frag...))
			recordSeq++
		}
	}
	return out
}

func appendUint24(b []byte, v int) []byte {
	return append(b, byte(v>>16), byte(v>>8), byte(v))
}

// toDTLS13Hello rewrites a TLS 1.3 ClientHello or ServerHello body as DTLS 1.3's.
func toDTLS13Hello(t testing.TB, typ uint8, body []byte) []byte {
	out := append([]byte{0xfe, 0xfd}, body[2:35]...) // legacy version, random, session ID length
	off := 35 + int(body[34])
	out = append(out, body[35:off]...)
	if typ == handshakeClientHello {
		out = append(out, 0) // empty cookie
		cipherLen := int(binary.BigEndian.Uint16(body[off:]))
		end := off + 2 + cipherLen
		end += 1 + int(body[end]) // compression methods
		out = append(out, body[off:end]...)
		off = end
	} else {
		out = append(out, body[off:off+3]...) // cipher suite and compression method
		off += 3
	}
	exts := body[off+2 : off+2+int(binary.BigEndian.Uint16(body[off:]))]
	var rewritten []byte
	for len(exts) >= 4 {
		et, l := binary.BigEndian.Uint16(exts), int(binary.BigEndian.Uint16(exts[2:]))
		v := append([]byte(nil), exts[4:4+l]...)
		exts = exts[4+l:]
		if et == extSupportedVersions {
			i := 0
			if typ == handshakeClientHello {
				i = 1
			}
			for ; i+1 < len(v); i += 2 {
				switch binary.BigEndian.Uint16(v[i:]) {
				case gotls.VersionTLS13:
					binary.BigEndian.PutUint16(v[i:], tls.VersionDTLS13)
				case gotls.VersionTLS12:
					binary.BigEndian.PutUint16(v[i:], tls.VersionDTLS12)
				}
			}
		}
		rewritten = binary.BigEndian.AppendUint16(rewritten, et)
		rewritten = binary.BigEndian.AppendUint16(rewritten, uint16(len(v)))
		rewritten = append(rewritten, v...)
	}
	require.Empty(t, exts)
	out = binary.BigEndian.AppendUint16(out, uint16(len(rewritten)))
	return append(out, rewritten...)
}
