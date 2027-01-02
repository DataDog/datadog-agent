// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package tls

import (
	"crypto/tls"
	"encoding/binary"
)

// TLS record content types (RFC 8446 Section 5.1)
const (
	ContentTypeChangeCipherSpec uint8 = 20
	ContentTypeAlert            uint8 = 21
	ContentTypeHandshake        uint8 = 22
	ContentTypeApplicationData  uint8 = 23
)

// RecordHeaderLength is the length of a TLS record header: content type(1), version(2) and length(2)
const RecordHeaderLength = 5

const (
	handshakeClientHello       = 1
	handshakeServerHello       = 2
	extensionSupportedGroups   = 10
	extensionSupportedVersions = 43
	extensionKeyShare          = 51
	alertLevelFatal            = 2
	// alertLength is the length of a plaintext alert: level(1) and description(1). Encrypted alerts are longer.
	alertLength = 2
	// maxSupportedGroups is the number of supported_groups entries read, as in the eBPF socket filter
	maxSupportedGroups = 16
)

// RecordLength returns the length of the record at the start of data, header included, and false if data is shorter
// than a record header.
func RecordLength(data []byte) (int, bool) {
	if len(data) < RecordHeaderLength {
		return 0, false
	}
	return RecordHeaderLength + int(binary.BigEndian.Uint16(data[3:5])), true
}

// ParseHello parses the ClientHello or ServerHello at the start of data, which starts with a handshake record. It
// returns false if data doesn't start with a hello, or if the hello is truncated, spans records or is malformed. The
// rest of the record after the hello need not be in data.
func ParseHello(data []byte) (Tags, bool) {
	if len(data) < RecordHeaderLength+4 || data[0] != ContentTypeHandshake {
		return Tags{}, false
	}
	recordLength := int(binary.BigEndian.Uint16(data[3:5]))
	handshakeType := data[5]
	handshakeLength := int(data[6])<<16 | int(data[7])<<8 | int(data[8])
	if handshakeLength+4 > recordLength || RecordHeaderLength+4+handshakeLength > len(data) {
		return Tags{}, false
	}
	body := data[RecordHeaderLength+4 : RecordHeaderLength+4+handshakeLength]
	switch handshakeType {
	case handshakeClientHello:
		return parseClientHello(body)
	case handshakeServerHello:
		return parseServerHello(body)
	default:
		return Tags{}, false
	}
}

// ParseAlert returns the description of the fatal alert in the plaintext alert record at the start of data. It
// returns false for a warning, a close_notify, an encrypted alert, or a record that isn't a complete alert.
func ParseAlert(data []byte) (uint8, bool) {
	if len(data) < RecordHeaderLength+alertLength || data[0] != ContentTypeAlert || data[1] != 3 ||
		binary.BigEndian.Uint16(data[3:5]) != alertLength {
		return 0, false
	}
	level, description := data[RecordHeaderLength], data[RecordHeaderLength+1]
	// close_notify (0) isn't a rejection, and 0 means "no alert" in Tags
	if level != alertLevelFatal || description == 0 {
		return 0, false
	}
	return description, true
}

func parseClientHello(body []byte) (Tags, bool) {
	if len(body) < 35 {
		return Tags{}, false
	}
	legacyVersion := binary.BigEndian.Uint16(body[:2])
	offset := 34
	sessionLength := int(body[offset])
	offset++
	if offset+sessionLength+2 > len(body) {
		return Tags{}, false
	}
	offset += sessionLength
	cipherLength := int(binary.BigEndian.Uint16(body[offset : offset+2]))
	offset += 2
	if cipherLength%2 != 0 || offset+cipherLength+1 > len(body) {
		return Tags{}, false
	}
	offset += cipherLength
	compressionLength := int(body[offset])
	offset++
	if offset+compressionLength > len(body) {
		return Tags{}, false
	}
	offset += compressionLength

	// The legacy version is an offer only without supported_versions (RFC 8446 Section 4.2.1): TLS 1.3 clients set it
	// to TLS 1.2 whatever they offer.
	tags := Tags{OfferedVersions: offeredVersionBit(legacyVersion)}
	extensions, ok := helloExtensions(body, offset)
	if !ok {
		return tags, true
	}
	tags.OfferedPQGroups = offeredPQGroups(extensions[extensionSupportedGroups])
	if supported, found := extensions[extensionSupportedVersions]; found {
		tags.OfferedVersions = 0
		if len(supported) >= 1 {
			length := int(supported[0])
			if length <= len(supported)-1 && length%2 == 0 {
				for pos := 1; pos < 1+length; pos += 2 {
					tags.OfferedVersions |= offeredVersionBit(binary.BigEndian.Uint16(supported[pos : pos+2]))
				}
			}
		}
	}
	return tags, true
}

func parseServerHello(body []byte) (Tags, bool) {
	if len(body) < 38 {
		return Tags{}, false
	}
	chosenVersion := binary.BigEndian.Uint16(body[:2])
	offset := 34
	sessionLength := int(body[offset])
	offset++
	if offset+sessionLength+3 > len(body) {
		return Tags{}, false
	}
	offset += sessionLength
	cipherSuite := binary.BigEndian.Uint16(body[offset : offset+2])
	offset += 3 // cipher suite plus compression method
	var keyExchangeGroup uint16
	if extensions, ok := helloExtensions(body, offset); ok {
		if supported := extensions[extensionSupportedVersions]; len(supported) == 2 {
			chosenVersion = binary.BigEndian.Uint16(supported)
		}
		// A ServerHello key_share starts with the group, and a HelloRetryRequest's is the selected group alone.
		if keyShare := extensions[extensionKeyShare]; len(keyShare) >= 2 {
			keyExchangeGroup = binary.BigEndian.Uint16(keyShare)
		}
	}
	return Tags{
		ChosenVersion:    chosenVersion,
		CipherSuite:      cipherSuite,
		KeyExchangeGroup: keyExchangeGroup,
	}, true
}

// offeredPQGroups returns the post-quantum and hybrid groups among the first maxSupportedGroups of a ClientHello
// supported_groups extension (RFC 8446 Section 4.2.7), or 0 if the list is malformed.
func offeredPQGroups(extension []byte) uint8 {
	if len(extension) < 2 {
		return 0
	}
	length := int(binary.BigEndian.Uint16(extension))
	if length != len(extension)-2 || length%2 != 0 {
		return 0
	}
	var groups uint8
	list := extension[2:]
	for pos := 0; pos < len(list) && pos < 2*maxSupportedGroups; pos += 2 {
		groups |= OfferedPQGroupBit(binary.BigEndian.Uint16(list[pos:]))
	}
	return groups
}

func helloExtensions(body []byte, offset int) (map[uint16][]byte, bool) {
	if offset+2 > len(body) {
		return nil, false
	}
	length := int(binary.BigEndian.Uint16(body[offset : offset+2]))
	offset += 2
	if offset+length > len(body) {
		return nil, false
	}
	extensions := make(map[uint16][]byte)
	for end := offset + length; offset+4 <= end; {
		typ := binary.BigEndian.Uint16(body[offset : offset+2])
		extensionLength := int(binary.BigEndian.Uint16(body[offset+2 : offset+4]))
		offset += 4
		if offset+extensionLength > end {
			return nil, false
		}
		extensions[typ] = body[offset : offset+extensionLength]
		offset += extensionLength
	}
	return extensions, true
}

func offeredVersionBit(version uint16) uint8 {
	switch version {
	case VersionSSL30:
		return OfferedSSLVersion30
	case tls.VersionTLS10:
		return OfferedTLSVersion10
	case tls.VersionTLS11:
		return OfferedTLSVersion11
	case tls.VersionTLS12:
		return OfferedTLSVersion12
	case tls.VersionTLS13:
		return OfferedTLSVersion13
	default:
		return 0
	}
}
