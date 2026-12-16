// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package quic

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

// helloExtension builds an extension with its type and length.
func helloExtension(typ uint16, data []byte) []byte {
	out := binary.BigEndian.AppendUint16(nil, typ)
	out = binary.BigEndian.AppendUint16(out, uint16(len(data)))
	return append(out, data...)
}

// groupList builds supported_groups extension data with a correct list length.
func groupList(groups ...uint16) []byte {
	out := binary.BigEndian.AppendUint16(nil, uint16(2*len(groups)))
	for _, g := range groups {
		out = binary.BigEndian.AppendUint16(out, g)
	}
	return out
}

// clientHelloBody builds a ClientHello body offering TLS 1.3 in supported_versions, followed by extra extensions.
func clientHelloBody(extra ...[]byte) []byte {
	body := []byte{0x03, 0x03}
	body = append(body, make([]byte, 32)...)    // random
	body = append(body, 0)                      // session id
	body = append(body, 0x00, 0x02, 0x13, 0x01) // cipher suites
	body = append(body, 0x01, 0x00)             // compression methods
	exts := helloExtension(extSupportedVersions, []byte{0x02, 0x03, 0x04})
	for _, e := range extra {
		exts = append(exts, e...)
	}
	body = binary.BigEndian.AppendUint16(body, uint16(len(exts)))
	return append(body, exts...)
}

func TestParseClientHelloOfferedPQGroups(t *testing.T) {
	allGroups := tls.OfferedPQGroupSecP256r1MLKEM768 | tls.OfferedPQGroupX25519MLKEM768 | tls.OfferedPQGroupSecP384r1MLKEM1024 |
		tls.OfferedPQGroupMLKEM512 | tls.OfferedPQGroupMLKEM768 | tls.OfferedPQGroupMLKEM1024 | tls.OfferedPQGroupX25519Kyber768Draft00
	// 16 classical groups fill the entries read
	classical := []uint16{0x001D, 0x0017, 0x0018, 0x0019, 0x001E, 0x0100, 0x0101, 0x0102, 0x0103, 0x0104, 0x001D, 0x0017, 0x0018, 0x0019, 0x001E, 0x0100}
	tests := []struct {
		name string
		ext  []byte
		want uint8
	}{
		{"no supported_groups", nil, 0},
		{"classical only", helloExtension(extSupportedGroups, groupList(0x001D, 0x0017, 0x0018)), 0},
		{"hybrid", helloExtension(extSupportedGroups, groupList(0x11EC, 0x001D, 0x0017)), tls.OfferedPQGroupX25519MLKEM768},
		{"all seven", helloExtension(extSupportedGroups, groupList(0x0202, 0x0201, 0x0200, 0x6399, 0x11ED, 0x11EB, 0x11EC)), allGroups},
		{"grease and duplicates", helloExtension(extSupportedGroups, groupList(0x0A0A, 0x11EC, 0xFAFA, 0x11EC, 0x001D, 0x11EC)), tls.OfferedPQGroupX25519MLKEM768},
		{"odd list length", helloExtension(extSupportedGroups, []byte{0x00, 0x03, 0x11, 0xEC, 0x00}), 0},
		{"list shorter than the extension", helloExtension(extSupportedGroups, append(groupList(0x11EC), 0x11, 0xEB)), 0},
		{"list longer than the extension", helloExtension(extSupportedGroups, []byte{0x00, 0x04, 0x11, 0xEC}), 0},
		{"no list length", helloExtension(extSupportedGroups, []byte{0x00}), 0},
		{"17th entry ignored", helloExtension(extSupportedGroups, groupList(append(classical, 0x11EC)...)), 0},
		{"16th entry read", helloExtension(extSupportedGroups, groupList(append(classical[:15], 0x11EC, 0x11EB)...)), tls.OfferedPQGroupX25519MLKEM768},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch, err := parseClientHello(clientHelloBody(tt.ext))
			require.NoError(t, err)
			require.Equal(t, tt.want, ch.offeredPQGroups)
			// a malformed group list leaves the other hello tags
			require.Equal(t, []uint16{0x0304}, ch.offeredVersions)
		})
	}
}

// The tags report at most tls.MaxClientOfferedGroupTags offered groups, in tls.PQGroups order whatever the order the
// client listed them in.
func TestParseClientHelloOfferedPQGroupTags(t *testing.T) {
	ch, err := parseClientHello(clientHelloBody(helloExtension(extSupportedGroups, groupList(0x0202, 0x0201, 0x0200, 0x6399, 0x11ED, 0x11EB, 0x11EC))))
	require.NoError(t, err)
	tags := tls.Tags{OfferedPQGroups: ch.offeredPQGroups}
	got := []string{}
	for tag := range tags.GetDynamicTags() {
		got = append(got, tag)
	}
	require.ElementsMatch(t, []string{
		tls.TagTLSClientOfferedGroup + "0x11EC",
		tls.TagTLSClientOfferedGroup + "0x11EB",
		tls.TagTLSClientOfferedGroup + "0x11ED",
		tls.TagTLSClientOfferedGroup + "0x6399",
	}, got)
}
