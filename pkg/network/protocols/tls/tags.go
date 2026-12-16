// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package tls contains definitions and methods related to tags parsed from the TLS handshake
package tls

import (
	"crypto/tls"
	"fmt"
	"strconv"
	"sync"
)

// Constants for tag keys
const (
	TagTLSVersion       = "tls.version:"
	TagTLSCipherSuiteID = "tls.cipher_suite_id:"
	TagTLSClientVersion = "tls.client_version:"
	// TagTLSKeyExchangeGroup is the negotiated key exchange group, as a NamedGroup code point: the TLS 1.3 group, or
	// the TLS 1.2 ECDHE curve
	TagTLSKeyExchangeGroup = "tls.key_exchange_group:"
	// TagTLSClientOfferedGroup is a post-quantum or hybrid group the client offered in its ClientHello
	// supported_groups extension, as a NamedGroup code point
	TagTLSClientOfferedGroup = "tls.client_offered_group:"
	// TagTLSDHEPrimeBits is the size in bits of the prime of a TLS 1.2 DHE key exchange
	TagTLSDHEPrimeBits = "tls.dhe_prime_bits:"
	// TagTLSAlert is the description code of a plaintext fatal alert sent during the handshake, i.e. a rejected handshake
	TagTLSAlert = "tls.alert:"
	// TagTLSPreexisting marks a TLS connection whose handshake happened before system-probe started,
	// so it carries no handshake tags
	TagTLSPreexisting = "tls.preexisting:true"
	version30         = "ssl_3.0"
	version10         = "tls_1.0"
	version11         = "tls_1.1"
	version12         = "tls_1.2"
	version13         = "tls_1.3"
	dtls10            = "dtls_1.0"
	dtls12            = "dtls_1.2"
	dtls13            = "dtls_1.3"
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

// MaxClientOfferedGroupTags is the most tls.client_offered_group tags reported for a connection
const MaxClientOfferedGroupTags = 4

// Bitmask constants for OfferedPQGroups matching kernelspace definitions (TLS_PQ_GROUP_*_BIT)
const (
	OfferedPQGroupSecP256r1MLKEM768     uint8 = 1 << 0
	OfferedPQGroupX25519MLKEM768        uint8 = 1 << 1
	OfferedPQGroupSecP384r1MLKEM1024    uint8 = 1 << 2
	OfferedPQGroupMLKEM512              uint8 = 1 << 3
	OfferedPQGroupMLKEM768              uint8 = 1 << 4
	OfferedPQGroupMLKEM1024             uint8 = 1 << 5
	OfferedPQGroupX25519Kyber768Draft00 uint8 = 1 << 6
)

// PQGroups maps each OfferedPQGroups bit to its NamedGroup code point, in the order the tags are reported in,
// most widely deployed first.
var PQGroups = []struct {
	Bit   uint8
	Group uint16
}{
	{OfferedPQGroupX25519MLKEM768, 0x11EC},
	{OfferedPQGroupSecP256r1MLKEM768, 0x11EB},
	{OfferedPQGroupSecP384r1MLKEM1024, 0x11ED},
	{OfferedPQGroupX25519Kyber768Draft00, 0x6399},
	{OfferedPQGroupMLKEM512, 0x0200},
	{OfferedPQGroupMLKEM768, 0x0201},
	{OfferedPQGroupMLKEM1024, 0x0202},
}

// OfferedPQGroupBit returns the OfferedPQGroups bit of a post-quantum or hybrid group, or 0 for any other group.
func OfferedPQGroupBit(group uint16) uint8 {
	for _, g := range PQGroups {
		if g.Group == group {
			return g.Bit
		}
	}
	return 0
}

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
// parameters. We can't use the struct from eBPF as the definition is shared with windows.
type Tags struct {
	ChosenVersion   uint16
	CipherSuite     uint16
	OfferedVersions uint8
	// KeyExchangeGroup is the key exchange group the server chose: in TLS 1.3 from the ServerHello key_share
	// extension, in TLS 1.2 ECDHE from the ServerKeyExchange named curve
	KeyExchangeGroup uint16
	// DHEPrimeBits is the size in bits of the TLS 1.2 DHE prime from the ServerKeyExchange, or 0 if unknown
	DHEPrimeBits uint16
	// AlertDescription is the description of the first plaintext fatal alert of the handshake, or 0 if none
	AlertDescription uint8
	// OfferedPQGroups holds the post-quantum and hybrid groups of the ClientHello supported_groups extension, as
	// OfferedPQGroup* bits
	OfferedPQGroups uint8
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
	if t.OfferedPQGroups == 0 {
		t.OfferedPQGroups = that.OfferedPQGroups
	}
}

// IsEmpty returns true if all fields are zero
func (t *Tags) IsEmpty() bool {
	if t == nil {
		return true
	}
	return t.ChosenVersion == 0 && t.CipherSuite == 0 && t.OfferedVersions == 0 && t.KeyExchangeGroup == 0 && t.DHEPrimeBits == 0 && t.AlertDescription == 0 && t.OfferedPQGroups == 0
}

// HasHandshakeTags reports whether any field set only by parsing a handshake is present. ChosenVersion is left
// out because it can also come from the record header of application data, which a connection whose
// handshake was not observed still sends.
func (t *Tags) HasHandshakeTags() bool {
	if t == nil {
		return false
	}
	return t.CipherSuite != 0 || t.OfferedVersions != 0 || t.KeyExchangeGroup != 0 || t.DHEPrimeBits != 0 || t.AlertDescription != 0 || t.OfferedPQGroups != 0
}

// String returns a string representation of the Tags struct
func (t *Tags) String() string {
	return fmt.Sprintf("ChosenVersion: %d, CipherSuite: %d, OfferedVersions: %d, KeyExchangeGroup: %d, DHEPrimeBits: %d, AlertDescription: %d, OfferedPQGroups: 0x%X", t.ChosenVersion, t.CipherSuite, t.OfferedVersions, t.KeyExchangeGroup, t.DHEPrimeBits, t.AlertDescription, t.OfferedPQGroups)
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

// hexTags caches the tags formatted from code points, since connections share a few of them and GetDynamicTags runs
// for each connection in every payload. It stops growing at maxCachedHexTags, past which tags are formatted each time.
var hexTags struct {
	sync.RWMutex
	m map[hexTagKey]string
}

type hexTagKey struct {
	prefix string
	value  uint16
}

const maxCachedHexTags = 4096

func cachedHexTag(prefix string, value uint16, format string) string {
	key := hexTagKey{prefix, value}
	hexTags.RLock()
	tag, ok := hexTags.m[key]
	hexTags.RUnlock()
	if ok {
		return tag
	}
	tag = fmt.Sprintf(format, prefix, value)
	hexTags.Lock()
	if hexTags.m == nil {
		hexTags.m = make(map[hexTagKey]string)
	}
	if len(hexTags.m) < maxCachedHexTags {
		hexTags.m[key] = tag
	}
	hexTags.Unlock()
	return tag
}

func hexCipherSuiteTag(cipherSuite uint16) string {
	return cachedHexTag(TagTLSCipherSuiteID, cipherSuite, "%s0x%04X")
}

func hexKeyExchangeGroupTag(group uint16) string {
	return cachedHexTag(TagTLSKeyExchangeGroup, group, "%s0x%04X")
}

func hexAlertTag(description uint8) string {
	return cachedHexTag(TagTLSAlert, uint16(description), "%s0x%02X")
}

func hexClientOfferedGroupTag(group uint16) string {
	return cachedHexTag(TagTLSClientOfferedGroup, group, "%s0x%04X")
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

	// DHE prime size in bits
	if t.DHEPrimeBits != 0 {
		tags[TagTLSDHEPrimeBits+strconv.Itoa(int(t.DHEPrimeBits))] = struct{}{}
	}

	// Handshake alert description as hex string
	if t.AlertDescription != 0 {
		tags[hexAlertTag(t.AlertDescription)] = struct{}{}
	}

	// Post-quantum groups the client offered, as hex strings
	offered := 0
	for _, g := range PQGroups {
		if offered == MaxClientOfferedGroupTags {
			break
		}
		if t.OfferedPQGroups&g.Bit != 0 {
			tags[hexClientOfferedGroupTag(g.Group)] = struct{}{}
			offered++
		}
	}

	return tags
}
