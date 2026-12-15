// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package quic

import (
	"testing"
	"time"
)

// FuzzDatagram feeds raw datagrams to the tracker and the header and decryption code.
func FuzzDatagram(f *testing.F) {
	f.Add([]byte{0xc0, 0, 0, 0, 1, 8, 1, 2, 3, 4, 5, 6, 7, 8, 0, 0, 0x40, 0x20})
	f.Add([]byte{0xf0, 0, 0, 0, 1, 0, 0})
	f.Fuzz(func(_ *testing.T, b []byte) {
		tr := NewTracker[int](4, time.Minute)
		now := time.Now()
		tr.Datagram(1, true, false, append(append([]byte(nil), b...), make([]byte, minClientInitial)...), now)
		tr.Datagram(1, false, true, b, now)
		if h, _, err := parseLongHeader(b); err == nil {
			if c, s, err := deriveInitialKeys(h.version, h.dcid); err == nil {
				_, _ = h.decrypt(c)
				_, _ = h.decrypt(s)
			}
		}
	})
}

// FuzzFrames seals arbitrary frames with valid Initial keys, so they reach CRYPTO reassembly and the hello parsers.
func FuzzFrames(f *testing.F) {
	f.Add([]byte{0x06, 0x00, 0x08, 1, 0, 0, 4, 3, 3, 0, 0}, []byte{0x06, 0x00, 0x04, 2, 0, 0, 0}, false)
	f.Add([]byte{0x02, 0, 0, 1, 0, 1, 1}, []byte{0x06, 0x7f, 0xff, 0x01, 0xaa}, true)
	f.Fuzz(func(t *testing.T, clientFrames, serverFrames []byte, v2 bool) {
		version := versionV1
		if v2 {
			version = versionV2
		}
		dcid, scid := []byte{1, 2, 3, 4, 5, 6, 7, 8}, []byte{9, 9, 9, 9}
		ck, sk, err := deriveInitialKeys(version, dcid)
		if err != nil {
			t.Fatal(err)
		}
		tr := NewTracker[int](4, time.Minute)
		now := time.Now()
		tr.Datagram(1, true, false, sealPacket(version, ck, dcid, scid, nil, 0, clientFrames, minClientInitial), now)
		tr.Datagram(1, false, true, sealPacket(version, sk, scid, dcid, nil, 0, serverFrames, 0), now)
		tr.Datagram(1, true, false, sealPacket(version, ck, dcid, scid, nil, 1, serverFrames, 0), now)
		tr.Datagram(1, false, true, sealPacket(version, sk, scid, dcid, nil, 1, clientFrames, 0), now)
	})
}

// FuzzHellos feeds arbitrary bytes to the handshake parsers.
func FuzzHellos(f *testing.F) {
	f.Add([]byte{3, 3})
	f.Fuzz(func(_ *testing.T, b []byte) {
		_, _ = parseClientHello(b, false)
		_, _ = parseClientHello(b, true)
		_, _ = parseServerHello(b)
		var s cryptoStream
		s.add([]cryptoFrame{{offset: 0, data: b}}, maxCryptoStream)
		s.messages()
		_, _ = cryptoFrames(b)
	})
}
