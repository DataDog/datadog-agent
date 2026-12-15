// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package tls contains definitions and methods related to tags parsed from the TLS handshake
package tls

import (
	"crypto/tls"
	"fmt"
)

// Constants for tag keys
const (
	TagTLSVersion       = "tls.version:"
	TagTLSCipherSuiteID = "tls.cipher_suite_id:"
	TagTLSClientVersion = "tls.client_version:"
	// TagTLSKeyExchangeGroup is the key exchange group, as a NamedGroup code point: the TLS 1.3 key_share group or the
	// TLS 1.2 ECDHE named curve
	TagTLSKeyExchangeGroup = "tls.key_exchange_group:"
	// TagTLSDHEPrimeBits is the bit length of the TLS 1.2 DHE prime, in decimal
	TagTLSDHEPrimeBits = "tls.dhe_prime_bits:"
	// TagTLSAlert is the description code of a fatal alert sent before the ServerHello, i.e. a rejected handshake
	TagTLSAlert = "tls.alert:"
	version30   = "ssl_3.0"
	version10   = "tls_1.0"
	version11   = "tls_1.1"
	version12   = "tls_1.2"
	version13   = "tls_1.3"
	dtls10      = "dtls_1.0"
	dtls12      = "dtls_1.2"
	dtls13      = "dtls_1.3"
)

// VersionSSL30 is SSL 3.0, which crypto/tls deprecates, but which servers can still negotiate
const VersionSSL30 uint16 = 0x0300

// DTLS versions (RFC 6347, RFC 9147). They are reported as tls.version and tls.client_version values of their own, so
// queries on the TLS tags find DTLS flows and can still tell them apart.
const (
	VersionDTLS10 uint16 = 0xfeff
	VersionDTLS12 uint16 = 0xfefd
	VersionDTLS13 uint16 = 0xfefc
)

// Bitmask constants for Offered_versions matching kernelspace definitions
const (
	OfferedTLSVersion10  uint8 = 0x01
	OfferedTLSVersion11  uint8 = 0x02
	OfferedTLSVersion12  uint8 = 0x04
	OfferedTLSVersion13  uint8 = 0x08
	OfferedSSLVersion30  uint8 = 0x10
	OfferedDTLSVersion10 uint8 = 0x20
	OfferedDTLSVersion12 uint8 = 0x40
	OfferedDTLSVersion13 uint8 = 0x80
)

// VersionTags maps TLS versions to tag names for server chosen version (exported for testing)
var VersionTags = map[uint16]string{
	VersionSSL30:     TagTLSVersion + version30,
	tls.VersionTLS10: TagTLSVersion + version10,
	tls.VersionTLS11: TagTLSVersion + version11,
	tls.VersionTLS12: TagTLSVersion + version12,
	tls.VersionTLS13: TagTLSVersion + version13,
	VersionDTLS10:    TagTLSVersion + dtls10,
	VersionDTLS12:    TagTLSVersion + dtls12,
	VersionDTLS13:    TagTLSVersion + dtls13,
}

// ClientVersionTags maps TLS versions to tag names for client offered versions (exported for testing)
var ClientVersionTags = map[uint16]string{
	VersionSSL30:     TagTLSClientVersion + version30,
	tls.VersionTLS10: TagTLSClientVersion + version10,
	tls.VersionTLS11: TagTLSClientVersion + version11,
	tls.VersionTLS12: TagTLSClientVersion + version12,
	tls.VersionTLS13: TagTLSClientVersion + version13,
	VersionDTLS10:    TagTLSClientVersion + dtls10,
	VersionDTLS12:    TagTLSClientVersion + dtls12,
	VersionDTLS13:    TagTLSClientVersion + dtls13,
}

// Mapping of offered version bitmasks to version constants
var offeredVersionBitmask = []struct {
	bitMask uint8
	version uint16
}{
	{OfferedSSLVersion30, VersionSSL30},
	{OfferedTLSVersion10, tls.VersionTLS10},
	{OfferedTLSVersion11, tls.VersionTLS11},
	{OfferedTLSVersion12, tls.VersionTLS12},
	{OfferedTLSVersion13, tls.VersionTLS13},
	{OfferedDTLSVersion10, VersionDTLS10},
	{OfferedDTLSVersion12, VersionDTLS12},
	{OfferedDTLSVersion13, VersionDTLS13},
}

// Tags holds the TLS tags. It is used to store the TLS version, cipher suite, offered versions and key exchange
// group. We can't use the struct from eBPF as the definition is shared with windows.
type Tags struct {
	ChosenVersion   uint16
	CipherSuite     uint16
	OfferedVersions uint8
	// KeyExchangeGroup is the key exchange group the server chose: the ServerHello key_share group in TLS 1.3, or
	// the ServerKeyExchange named curve for a TLS 1.2 ECDHE suite
	KeyExchangeGroup uint16
	// DHEPrimeBits is the bit length of the ServerKeyExchange dh_p for a TLS 1.2 DHE suite
	DHEPrimeBits uint16
	// AlertDescription is the description of the first fatal alert sent before a ServerHello, or 0 if none
	AlertDescription uint8
}

// MergeWith fills the fields of t that are not set with those of that. It is meant for two views of the same
// connection: tags of different connections must not be merged, as the result could mix their fields.
func (t *Tags) MergeWith(that Tags) {
	if t.ChosenVersion == 0 {
		t.ChosenVersion = that.ChosenVersion
	}
	if t.CipherSuite == 0 {
		t.CipherSuite = that.CipherSuite
	}
	if t.OfferedVersions == 0 {
		t.OfferedVersions = that.OfferedVersions
	}
	if t.KeyExchangeGroup == 0 {
		t.KeyExchangeGroup = that.KeyExchangeGroup
	}
	if t.DHEPrimeBits == 0 {
		t.DHEPrimeBits = that.DHEPrimeBits
	}
	if t.AlertDescription == 0 {
		t.AlertDescription = that.AlertDescription
	}
}

// IsEmpty returns true if all fields are zero
func (t *Tags) IsEmpty() bool {
	if t == nil {
		return true
	}
	return t.ChosenVersion == 0 && t.CipherSuite == 0 && t.OfferedVersions == 0 && t.KeyExchangeGroup == 0 &&
		t.DHEPrimeBits == 0 && t.AlertDescription == 0
}

// String returns a string representation of the Tags struct
func (t *Tags) String() string {
	return fmt.Sprintf("ChosenVersion: %d, CipherSuite: %d, OfferedVersions: %d, KeyExchangeGroup: %d, DHEPrimeBits: %d, AlertDescription: %d", t.ChosenVersion, t.CipherSuite, t.OfferedVersions, t.KeyExchangeGroup, t.DHEPrimeBits, t.AlertDescription)
}

// parseOfferedVersions parses the Offered_versions bitmask into a slice of version strings
func parseOfferedVersions(offeredVersions uint8) []string {
	versions := make([]string, 0, len(offeredVersionBitmask))
	for _, ov := range offeredVersionBitmask {
		if (offeredVersions & ov.bitMask) != 0 {
			if name := ClientVersionTags[ov.version]; name != "" {
				versions = append(versions, name)
			}
		}
	}
	return versions
}

func hexCipherSuiteTag(cipherSuite uint16) string {
	return fmt.Sprintf("%s0x%04X", TagTLSCipherSuiteID, cipherSuite)
}

func hexKeyExchangeGroupTag(group uint16) string {
	return fmt.Sprintf("%s0x%04X", TagTLSKeyExchangeGroup, group)
}

func hexAlertTag(description uint8) string {
	return fmt.Sprintf("%s0x%02X", TagTLSAlert, description)
}

// GetDynamicTags generates dynamic tags based on TLS information
func (t *Tags) GetDynamicTags() map[string]struct{} {
	if t.IsEmpty() {
		return nil
	}
	tags := make(map[string]struct{})

	// Server chosen version
	if tag, ok := VersionTags[t.ChosenVersion]; ok {
		tags[tag] = struct{}{}
	}

	// Client offered versions
	for _, versionName := range parseOfferedVersions(t.OfferedVersions) {
		tags[versionName] = struct{}{}
	}

	// Cipher suite ID as hex string
	if t.CipherSuite != 0 {
		tags[hexCipherSuiteTag(t.CipherSuite)] = struct{}{}
	}

	// Key exchange group as hex string
	if t.KeyExchangeGroup != 0 {
		tags[hexKeyExchangeGroupTag(t.KeyExchangeGroup)] = struct{}{}
	}

	if t.DHEPrimeBits != 0 {
		tags[fmt.Sprintf("%s%d", TagTLSDHEPrimeBits, t.DHEPrimeBits)] = struct{}{}
	}

	// Pre-ServerHello alert description as hex string
	if t.AlertDescription != 0 {
		tags[hexAlertTag(t.AlertDescription)] = struct{}{}
	}

	return tags
}
