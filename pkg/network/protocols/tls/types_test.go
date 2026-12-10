// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package tls

import (
	"crypto/tls"
	"fmt"
	"reflect"
	"testing"
)

func TestParseOfferedVersions(t *testing.T) {
	tests := []struct {
		offeredVersions uint8
		expected        []string
	}{
		{0x00, []string{}}, // No versions offered
		{OfferedTLSVersion10, []string{"tls.client_version:tls_1.0"}},
		{OfferedTLSVersion11, []string{"tls.client_version:tls_1.1"}},
		{OfferedTLSVersion12, []string{"tls.client_version:tls_1.2"}},
		{OfferedTLSVersion13, []string{"tls.client_version:tls_1.3"}},
		{OfferedTLSVersion10 | OfferedTLSVersion12, []string{"tls.client_version:tls_1.0", "tls.client_version:tls_1.2"}},
		{OfferedTLSVersion11 | OfferedTLSVersion13, []string{"tls.client_version:tls_1.1", "tls.client_version:tls_1.3"}},
		{OfferedSSLVersion30, []string{"tls.client_version:ssl_3.0"}},
		{OfferedSSLVersion30 | OfferedTLSVersion10, []string{"tls.client_version:ssl_3.0", "tls.client_version:tls_1.0"}},
		{0xFF, []string{"tls.client_version:ssl_3.0", "tls.client_version:tls_1.0", "tls.client_version:tls_1.1", "tls.client_version:tls_1.2", "tls.client_version:tls_1.3"}}, // All bits set
		{0x40, []string{}}, // Undefined bit set
		{0x80, []string{}}, // Undefined bit set
	}

	for _, test := range tests {
		t.Run(fmt.Sprintf("OfferedVersions_0x%02X", test.offeredVersions), func(t *testing.T) {
			result := parseOfferedVersions(test.offeredVersions)
			if !reflect.DeepEqual(result, test.expected) {
				t.Errorf("parseOfferedVersions(0x%02X) = %v; want %v", test.offeredVersions, result, test.expected)
			}
		})
	}
}

func TestGetTLSDynamicTags(t *testing.T) {
	tests := []struct {
		name     string
		tlsTags  *Tags
		expected map[string]struct{}
	}{
		{
			name:     "Nil_TLSTags",
			tlsTags:  nil,
			expected: nil,
		},
		{
			name: "All_Fields_Populated",
			tlsTags: &Tags{
				ChosenVersion:   tls.VersionTLS12,
				CipherSuite:     0x009C,
				OfferedVersions: OfferedTLSVersion11 | OfferedTLSVersion12,
			},
			expected: map[string]struct{}{
				"tls.version:tls_1.2":        {},
				"tls.cipher_suite_id:0x009C": {},
				"tls.client_version:tls_1.1": {},
				"tls.client_version:tls_1.2": {},
			},
		},
		{
			name: "Unknown_Chosen_Version",
			tlsTags: &Tags{
				ChosenVersion:   0xFFFF, // Unknown version
				CipherSuite:     0x00FF,
				OfferedVersions: OfferedTLSVersion13,
			},
			expected: map[string]struct{}{
				"tls.cipher_suite_id:0x00FF": {},
				"tls.client_version:tls_1.3": {},
			},
		},
		{
			name: "No_Offered_Versions",
			tlsTags: &Tags{
				ChosenVersion:   tls.VersionTLS13,
				CipherSuite:     0x1301,
				OfferedVersions: 0x00,
			},
			expected: map[string]struct{}{
				"tls.version:tls_1.3":        {},
				"tls.cipher_suite_id:0x1301": {},
			},
		},
		{
			name: "Zero_Cipher_Suite",
			tlsTags: &Tags{
				ChosenVersion:   tls.VersionTLS10,
				OfferedVersions: OfferedTLSVersion10,
			},
			expected: map[string]struct{}{
				"tls.version:tls_1.0":        {},
				"tls.client_version:tls_1.0": {},
			},
		},
		{
			name: "SSL30",
			tlsTags: &Tags{
				ChosenVersion:   VersionSSL30,
				CipherSuite:     0x000A,
				OfferedVersions: OfferedSSLVersion30,
			},
			expected: map[string]struct{}{
				"tls.version:ssl_3.0":        {},
				"tls.cipher_suite_id:0x000A": {},
				"tls.client_version:ssl_3.0": {},
			},
		},
		{
			name: "All_Bits_Set_In_Offered_Versions",
			tlsTags: &Tags{
				ChosenVersion:   tls.VersionTLS12,
				CipherSuite:     0xC02F,
				OfferedVersions: 0xFF, // All bits set
			},
			expected: map[string]struct{}{
				"tls.version:tls_1.2":        {},
				"tls.cipher_suite_id:0xC02F": {},
				"tls.client_version:ssl_3.0": {},
				"tls.client_version:tls_1.0": {},
				"tls.client_version:tls_1.1": {},
				"tls.client_version:tls_1.2": {},
				"tls.client_version:tls_1.3": {},
			},
		},
		{
			name: "Post_Quantum_Key_Exchange_Group",
			tlsTags: &Tags{
				ChosenVersion:    tls.VersionTLS13,
				CipherSuite:      0x1301,
				OfferedVersions:  OfferedTLSVersion13,
				KeyExchangeGroup: uint16(tls.X25519MLKEM768),
			},
			expected: map[string]struct{}{
				"tls.version:tls_1.3":           {},
				"tls.cipher_suite_id:0x1301":    {},
				"tls.client_version:tls_1.3":    {},
				"tls.key_exchange_group:0x11EC": {},
			},
		},
		{
			name: "Key_Exchange_Group_Padded_To_Four_Digits",
			tlsTags: &Tags{
				KeyExchangeGroup: uint16(tls.X25519),
			},
			expected: map[string]struct{}{
				"tls.key_exchange_group:0x001D": {},
			},
		},
		{
			// A server rejecting a TLS 1.2-only client with protocol_version (70)
			name: "Rejected_With_Alert",
			tlsTags: &Tags{
				OfferedVersions:  OfferedTLSVersion12,
				AlertDescription: 70,
			},
			expected: map[string]struct{}{
				"tls.client_version:tls_1.2": {},
				"tls.alert:0x46":             {},
			},
		},
		{
			// A TLS 1.2 ECDHE curve shares the TLS 1.3 group tag.
			name: "TLS12_ECDHE_Curve",
			tlsTags: &Tags{
				ChosenVersion:    tls.VersionTLS12,
				CipherSuite:      tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
				KeyExchangeGroup: uint16(tls.CurveP384),
			},
			expected: map[string]struct{}{
				"tls.version:tls_1.2":           {},
				"tls.cipher_suite_id:0xC02F":    {},
				"tls.key_exchange_group:0x0018": {},
			},
		},
		{
			name: "TLS12_DHE_Prime_Bits",
			tlsTags: &Tags{
				ChosenVersion: tls.VersionTLS12,
				CipherSuite:   0x009E,
				DHEPrimeBits:  1024,
			},
			expected: map[string]struct{}{
				"tls.version:tls_1.2":        {},
				"tls.cipher_suite_id:0x009E": {},
				"tls.dhe_prime_bits:1024":    {},
			},
		},
		{
			name: "Alert_Padded_To_Two_Digits",
			tlsTags: &Tags{
				AlertDescription: 10,
			},
			expected: map[string]struct{}{
				"tls.alert:0x0A": {},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := test.tlsTags.GetDynamicTags()
			if !reflect.DeepEqual(result, test.expected) {
				t.Errorf("GetDynamicTags(%v) = %v; want %v", test.tlsTags, result, test.expected)
			}
		})
	}
}

func TestTagsKeyExchangeGroup(t *testing.T) {
	onlyGroup := Tags{KeyExchangeGroup: uint16(tls.CurveP256)}
	if onlyGroup.IsEmpty() {
		t.Errorf("IsEmpty() = true for %v", &onlyGroup)
	}
	if got, want := onlyGroup.String(), "ChosenVersion: 0, CipherSuite: 0, OfferedVersions: 0, KeyExchangeGroup: 23, DHEPrimeBits: 0, AlertDescription: 0"; got != want {
		t.Errorf("String() = %q; want %q", got, want)
	}

	// A connection seen without its ServerHello takes the group of one that saw it.
	merged := Tags{ChosenVersion: tls.VersionTLS13}
	merged.MergeWith(Tags{KeyExchangeGroup: uint16(tls.X25519MLKEM768)})
	if merged.KeyExchangeGroup != uint16(tls.X25519MLKEM768) {
		t.Errorf("MergeWith set KeyExchangeGroup to 0x%04X; want 0x%04X", merged.KeyExchangeGroup, uint16(tls.X25519MLKEM768))
	}

	// A group already set is kept.
	merged.MergeWith(Tags{KeyExchangeGroup: uint16(tls.X25519)})
	if merged.KeyExchangeGroup != uint16(tls.X25519MLKEM768) {
		t.Errorf("MergeWith replaced KeyExchangeGroup with 0x%04X", merged.KeyExchangeGroup)
	}
}

func TestTagsAlertDescription(t *testing.T) {
	onlyAlert := Tags{AlertDescription: 40}
	if onlyAlert.IsEmpty() {
		t.Errorf("IsEmpty() = true for %v", &onlyAlert)
	}

	merged := Tags{OfferedVersions: OfferedTLSVersion12}
	merged.MergeWith(Tags{AlertDescription: 40})
	if merged.AlertDescription != 40 {
		t.Errorf("MergeWith set AlertDescription to %d; want 40", merged.AlertDescription)
	}

	// An alert already set is kept.
	merged.MergeWith(Tags{AlertDescription: 71})
	if merged.AlertDescription != 40 {
		t.Errorf("MergeWith replaced AlertDescription with %d", merged.AlertDescription)
	}
}

func TestTagsDHEPrimeBits(t *testing.T) {
	onlyBits := Tags{DHEPrimeBits: 2048}
	if onlyBits.IsEmpty() {
		t.Errorf("IsEmpty() = true for %v", &onlyBits)
	}

	merged := Tags{ChosenVersion: tls.VersionTLS12}
	merged.MergeWith(Tags{DHEPrimeBits: 2048})
	if merged.DHEPrimeBits != 2048 {
		t.Errorf("MergeWith set DHEPrimeBits to %d; want 2048", merged.DHEPrimeBits)
	}

	// A size already set is kept.
	merged.MergeWith(Tags{DHEPrimeBits: 1024})
	if merged.DHEPrimeBits != 2048 {
		t.Errorf("MergeWith replaced DHEPrimeBits with %d", merged.DHEPrimeBits)
	}
}
