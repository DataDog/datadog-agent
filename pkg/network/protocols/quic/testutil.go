// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package quic

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	gotls "crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Version1 and Version2 are the QUIC versions the tracker reads
const (
	Version1 = versionV1
	Version2 = versionV2
)

// HandshakeDatagrams runs a TLS 1.3 handshake through crypto/tls's QUIC API and returns the client's and the server's
// Initial datagrams for it, as a QUIC stack would send them for a client that picked dcid and a server that picked
// scid. Client datagrams are padded to the 1200-byte minimum.
func HandshakeDatagrams(t testing.TB, version uint32, dcid, scid []byte, clientCurves, serverCurves []gotls.CurveID) (client, server [][]byte) {
	t.Helper()
	ch, sh := handshakeInitials(t, clientCurves, serverCurves)
	ck, sk, err := deriveInitialKeys(version, dcid)
	require.NoError(t, err)
	return initials(t, version, ck, dcid, scid, ch, 1100, minClientInitial), initials(t, version, sk, scid, dcid, sh, 1100, 0)
}

// handshakeInitials runs a TLS 1.3 handshake through crypto/tls's QUIC API and returns the CRYPTO data each side
// sends at the Initial level: the ClientHello, and the ServerHello (after any HelloRetryRequest).
func handshakeInitials(t testing.TB, clientCurves, serverCurves []gotls.CurveID) (client, server []byte) {
	t.Helper()
	// the module's godebug settings turn the ML-KEM hybrids off
	if tt, ok := t.(interface{ Setenv(string, string) }); ok {
		tt.Setenv("GODEBUG", "tlsmlkem=1")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "quic.test"}, DNSNames: []string{"quic.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	cc := gotls.QUICClient(&gotls.QUICConfig{TLSConfig: &gotls.Config{
		ServerName: "quic.test", InsecureSkipVerify: true, NextProtos: []string{"h3"}, MinVersion: gotls.VersionTLS13, CurvePreferences: clientCurves,
	}})
	sc := gotls.QUICServer(&gotls.QUICConfig{TLSConfig: &gotls.Config{
		Certificates: []gotls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, NextProtos: []string{"h3"}, MinVersion: gotls.VersionTLS13, CurvePreferences: serverCurves,
	}})
	cc.SetTransportParameters([]byte{})
	ctx := context.Background()
	require.NoError(t, cc.Start(ctx))
	require.NoError(t, sc.Start(ctx))
	defer cc.Close()
	defer sc.Close()

	// drain returns the Initial data a side has to send and feeds everything else to the peer
	drain := func(from, to *gotls.QUICConn, initial *[]byte) bool {
		sent := false
		for {
			e := from.NextEvent()
			switch e.Kind {
			case gotls.QUICNoEvent:
				return sent
			case gotls.QUICWriteData:
				sent = true
				if e.Level == gotls.QUICEncryptionLevelInitial {
					*initial = append(*initial, e.Data...)
				}
				require.NoError(t, to.HandleData(e.Level, e.Data))
			case gotls.QUICTransportParametersRequired:
				from.SetTransportParameters([]byte{})
			}
		}
	}
	for i := 0; i < 10; i++ {
		c := drain(cc, sc, &client)
		s := drain(sc, cc, &server)
		if !c && !s {
			break
		}
	}
	require.NotEmpty(t, client)
	require.NotEmpty(t, server)
	return client, server
}

func appendVarint(b []byte, v uint64) []byte {
	switch {
	case v < 1<<6:
		return append(b, byte(v))
	case v < 1<<14:
		return binary.BigEndian.AppendUint16(b, uint16(v)|0x4000)
	default:
		return binary.BigEndian.AppendUint32(b, uint32(v)|0x80000000)
	}
}

// sealInitial builds a protected Initial packet carrying one CRYPTO frame, padded to at least minLen bytes.
func sealInitial(t testing.TB, version uint32, keys *initialKeys, dcid, scid []byte, pn uint32, offset uint64, data []byte, minLen int) []byte {
	t.Helper()
	return sealPacket(version, keys, dcid, scid, nil, pn, encodeCryptoFrame(offset, data), minLen)
}

// encodeCryptoFrame encodes a CRYPTO frame.
func encodeCryptoFrame(offset uint64, data []byte) []byte {
	f := []byte{0x06}
	f = appendVarint(f, offset)
	f = appendVarint(f, uint64(len(data)))
	return append(f, data...)
}

// sealPacket builds a protected Initial packet carrying frames, padded to at least minLen bytes.
func sealPacket(version uint32, keys *initialKeys, dcid, scid, token []byte, pn uint32, frames []byte, minLen int) []byte {
	typeBits := byte(0)
	if version == versionV2 {
		typeBits = 1
	}
	hdr := []byte{0xc0 | typeBits<<4 | 0x03}
	hdr = binary.BigEndian.AppendUint32(hdr, version)
	hdr = append(hdr, byte(len(dcid)))
	hdr = append(hdr, dcid...)
	hdr = append(hdr, byte(len(scid)))
	hdr = append(hdr, scid...)
	hdr = appendVarint(hdr, uint64(len(token)))
	hdr = append(hdr, token...)
	frames = append([]byte(nil), frames...)
	overhead := len(hdr) + 2 + 4 + keys.aead.Overhead()
	if pad := minLen - overhead - len(frames); pad > 0 {
		frames = append(frames, make([]byte, pad)...)
	}
	// header protection samples 16 bytes starting 4 bytes after the packet number
	if len(frames) < 4 {
		frames = append(frames, make([]byte, 4-len(frames))...)
	}
	hdr = binary.BigEndian.AppendUint16(hdr, uint16(4+len(frames)+keys.aead.Overhead())|0x4000)
	pnOffset := len(hdr)
	hdr = binary.BigEndian.AppendUint32(hdr, pn)

	nonce := append([]byte(nil), keys.iv...)
	for i := 0; i < 8; i++ {
		nonce[len(nonce)-1-i] ^= byte(uint64(pn) >> (8 * i))
	}
	pkt := keys.aead.Seal(append([]byte(nil), hdr...), nonce, frames, hdr)
	var mask [16]byte
	keys.hp.Encrypt(mask[:], pkt[pnOffset+4:pnOffset+20])
	pkt[0] ^= mask[0] & 0x0f
	for i := 0; i < 4; i++ {
		pkt[pnOffset+i] ^= mask[1+i]
	}
	return pkt
}

// initials splits data into Initial packets of at most chunk bytes of CRYPTO data each.
func initials(t testing.TB, version uint32, keys *initialKeys, dcid, scid, data []byte, chunk, minLen int) [][]byte {
	var out [][]byte
	for off := 0; off < len(data); off += chunk {
		end := min(off+chunk, len(data))
		out = append(out, sealInitial(t, version, keys, dcid, scid, uint32(len(out)), uint64(off), data[off:end], minLen))
	}
	return out
}
