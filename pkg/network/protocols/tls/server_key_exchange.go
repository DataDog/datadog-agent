// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package tls

import (
	"bytes"
	"crypto/tls"
	"encoding/binary"
	"math"
	"math/bits"
)

const (
	handshakeServerKeyExchange = 12
	handshakeServerHelloDone   = 14
	curveTypeNamedCurve        = 3
)

type keyExchange uint8

const (
	keyExchangeOther keyExchange = iota
	keyExchangeDHE
	keyExchangeECDHE
)

// tls12KeyExchange returns the ServerKeyExchange format of a cipher suite. PSK suites prefix the parameters with an
// identity hint and count as other.
func tls12KeyExchange(cipherSuite uint16) keyExchange {
	switch cipherSuite {
	case 0x0011, 0x0012, 0x0013, 0x0014, 0x0015, 0x0016, 0x0017, 0x0018, 0x0019, 0x001A, 0x001B,
		0x0032, 0x0033, 0x0034, 0x0038, 0x0039, 0x003A, 0x0040, 0x0044, 0x0045, 0x0046,
		0x0067, 0x006A, 0x006B, 0x006C, 0x006D, 0x0087, 0x0088, 0x0089, 0x0099, 0x009A, 0x009B,
		0x009E, 0x009F, 0x00A2, 0x00A3, 0x00A6, 0x00A7, 0x00BD, 0x00BE, 0x00BF, 0x00C3, 0x00C4, 0x00C5,
		0xC042, 0xC043, 0xC044, 0xC045, 0xC046, 0xC047, 0xC052, 0xC053, 0xC056, 0xC057, 0xC05A, 0xC05B,
		0xC07C, 0xC07D, 0xC080, 0xC081, 0xC084, 0xC085, 0xC09E, 0xC09F, 0xC0A2, 0xC0A3, 0xCCAA:
		return keyExchangeDHE
	case 0xC006, 0xC007, 0xC008, 0xC009, 0xC00A, 0xC010, 0xC011, 0xC012, 0xC013, 0xC014,
		0xC015, 0xC016, 0xC017, 0xC018, 0xC019, 0xC023, 0xC024, 0xC027, 0xC028,
		0xC02B, 0xC02C, 0xC02F, 0xC030, 0xC048, 0xC049, 0xC04C, 0xC04D, 0xC05C, 0xC05D, 0xC060, 0xC061,
		0xC072, 0xC073, 0xC076, 0xC077, 0xC086, 0xC087, 0xC08A, 0xC08B, 0xC0AC, 0xC0AD, 0xC0AE, 0xC0AF,
		0xCCA8, 0xCCA9:
		return keyExchangeECDHE
	default:
		return keyExchangeOther
	}
}

// ParseServerKeyExchange walks the handshake messages after the TLS 1.2 ServerHello at the start of data, whose tags
// are in tags, to the ServerKeyExchange (RFC 5246 Section 7.4.3, RFC 8422 Section 5.4). It records the ECDHE named
// curve or the DHE prime size, and leaves tags unchanged when the message is not complete within data.
func ParseServerKeyExchange(data []byte, tags *Tags) {
	if tags.ChosenVersion != tls.VersionTLS12 {
		return
	}
	kind := tls12KeyExchange(tags.CipherSuite)
	if kind == keyExchangeOther {
		return
	}
	stream := handshakeStream(data)
	for offset := 0; offset+4 <= len(stream); {
		typ := stream[offset]
		length := int(stream[offset+1])<<16 | int(stream[offset+2])<<8 | int(stream[offset+3])
		offset += 4
		if offset+length > len(stream) || typ == handshakeServerHelloDone {
			return
		}
		if typ == handshakeServerKeyExchange {
			parseServerKeyExchangeParams(kind, stream[offset:offset+length], tags)
			return
		}
		offset += length
	}
}

func parseServerKeyExchangeParams(kind keyExchange, body []byte, tags *Tags) {
	switch kind {
	case keyExchangeECDHE:
		// curve_type, named curve, then a non-empty public point
		if len(body) < 5 || body[0] != curveTypeNamedCurve || body[3] == 0 || 4+int(body[3]) > len(body) {
			return
		}
		tags.KeyExchangeGroup = binary.BigEndian.Uint16(body[1:3])
	case keyExchangeDHE:
		if len(body) < 2 {
			return
		}
		length := int(binary.BigEndian.Uint16(body[:2]))
		if 2+length > len(body) {
			return
		}
		prime := bytes.TrimLeft(body[2:2+length], "\x00")
		if len(prime) == 0 {
			return
		}
		if primeBits := 8*len(prime) - bits.LeadingZeros8(prime[0]); primeBits <= math.MaxUint16 {
			tags.DHEPrimeBits = uint16(primeBits)
		}
	}
}

// handshakeStream joins the bodies of the leading handshake records, so messages can span records and records can
// hold several messages. The last record may be cut short.
func handshakeStream(data []byte) []byte {
	var stream []byte
	for len(data) >= RecordHeaderLength && data[0] == ContentTypeHandshake {
		length := int(binary.BigEndian.Uint16(data[3:5]))
		data = data[RecordHeaderLength:]
		if length > len(data) {
			return append(stream, data...)
		}
		stream = append(stream, data[:length]...)
		data = data[length:]
	}
	return stream
}
