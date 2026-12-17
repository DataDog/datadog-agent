// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package quic

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

const (
	handshakeClientHello uint8 = 1
	handshakeServerHello uint8 = 2

	extSupportedGroups   = 10
	extSupportedVersions = 43
	extKeyShare          = 51

	// maxSupportedGroups is the number of supported_groups entries read, as in the eBPF parser
	maxSupportedGroups = 16
)

type clientHello struct {
	offeredVersions []uint16
	offeredPQGroups uint8
}

type serverHello struct {
	version uint16
	cipher  uint16
	group   uint16
	isHRR   bool
}

// RFC 8446 Section 4.1.3: a HelloRetryRequest is a ServerHello with this random
var hrrRandom = []byte{0xcf, 0x21, 0xad, 0x74, 0xe5, 0x9a, 0x61, 0x11, 0xbe, 0x1d, 0x8c, 0x02, 0x1e, 0x65, 0xb8, 0x91, 0xc2, 0xa2, 0x11, 0x16, 0x7a, 0xbb, 0x8c, 0x5e, 0x07, 0x9e, 0x09, 0xe2, 0xc8, 0xa8, 0x33, 0x9c}

// extensions walks the extensions block at offset. ok is false if an extension runs past the block, or if bytes too
// few for an extension header are left after the last one; in that last case the extensions walked are returned.
func extensions(body []byte, offset int) (out map[uint16][]byte, ok bool) {
	if offset+2 > len(body) {
		return nil, false
	}
	length := int(binary.BigEndian.Uint16(body[offset:]))
	offset += 2
	if offset+length > len(body) {
		return nil, false
	}
	out = map[uint16][]byte{}
	end := offset + length
	for offset+4 <= end {
		typ := binary.BigEndian.Uint16(body[offset:])
		l := int(binary.BigEndian.Uint16(body[offset+2:]))
		offset += 4
		if offset+l > end {
			return nil, false
		}
		out[typ] = body[offset : offset+l]
		offset += l
	}
	return out, offset == end
}

func u16list(b []byte) []uint16 {
	out := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		out = append(out, binary.BigEndian.Uint16(b[i:]))
	}
	return out
}

// offeredPQGroups returns the post-quantum and hybrid groups of a supported_groups extension, as
// tls.OfferedPQGroup* bits. Only the first maxSupportedGroups entries are read, and a malformed list gives 0.
func offeredPQGroups(ext []byte) uint8 {
	if len(ext) < 2 {
		return 0
	}
	length := int(binary.BigEndian.Uint16(ext))
	if length != len(ext)-2 || length%2 != 0 {
		return 0
	}
	list := ext[2:]
	if len(list) > maxSupportedGroups*2 {
		list = list[:maxSupportedGroups*2]
	}
	var groups uint8
	for i := 0; i < len(list); i += 2 {
		groups |= tls.OfferedPQGroupBit(binary.BigEndian.Uint16(list[i:]))
	}
	return groups
}

// parseClientHello reads the offered versions and post-quantum groups from a ClientHello body.
func parseClientHello(body []byte) (*clientHello, error) {
	if len(body) < 35 {
		return nil, errors.New("client hello too short")
	}
	legacy := binary.BigEndian.Uint16(body)
	off := 34
	off += 1 + int(body[off])
	if off+2 > len(body) {
		return nil, errors.New("bad session id")
	}
	off += 2 + int(binary.BigEndian.Uint16(body[off:]))
	if off+1 > len(body) {
		return nil, errors.New("bad cipher list")
	}
	off += 1 + int(body[off])
	ch := &clientHello{offeredVersions: []uint16{legacy}}
	// The extensions are optional
	if off == len(body) {
		return ch, nil
	}
	// A malformed hello reports nothing, as in the eBPF parser
	ext, ok := extensions(body, off)
	if !ok {
		return nil, errors.New("bad extensions")
	}
	if sv, ok := ext[extSupportedVersions]; ok {
		// A one-byte list length, then at least one version, within the extension
		if len(sv) < 1 || sv[0] < 2 || sv[0]%2 != 0 || int(sv[0]) > len(sv)-1 {
			return nil, errors.New("bad supported_versions")
		}
		ch.offeredVersions = u16list(sv[1 : 1+int(sv[0])])
	}
	ch.offeredPQGroups = offeredPQGroups(ext[extSupportedGroups])
	return ch, nil
}

// parseServerHello reads the chosen version, cipher suite, and key exchange group from a ServerHello body.
func parseServerHello(body []byte) (*serverHello, error) {
	if len(body) < 38 {
		return nil, errors.New("server hello too short")
	}
	sh := &serverHello{version: binary.BigEndian.Uint16(body), isHRR: bytes.Equal(body[2:34], hrrRandom)}
	off := 34
	off += 1 + int(body[off])
	if off+3 > len(body) {
		return nil, errors.New("bad session id")
	}
	sh.cipher = binary.BigEndian.Uint16(body[off:])
	off += 3 // cipher suite and compression method
	// A ServerHello keeps the extensions walked before any trailing bytes
	if ext, _ := extensions(body, off); ext != nil {
		if sv := ext[extSupportedVersions]; len(sv) == 2 {
			sh.version = binary.BigEndian.Uint16(sv)
		}
		if ks := ext[extKeyShare]; len(ks) >= 2 {
			sh.group = binary.BigEndian.Uint16(ks)
		}
	}
	return sh, nil
}
