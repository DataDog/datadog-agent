// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package network

import (
	"encoding/asn1"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// oidDER returns the DER contents (no tag or length) of a dotted OID
func oidDER(t *testing.T, oid ...int) []byte {
	der, err := asn1.Marshal(asn1.ObjectIdentifier(oid))
	require.NoError(t, err)
	return der[2:]
}

func TestOIDToDotted(t *testing.T) {
	// ML-DSA-65, as it appears in a certificate
	dotted, ok := oidToDotted([]byte{0x60, 0x86, 0x48, 0x01, 0x65, 0x03, 0x04, 0x03, 0x12})
	require.True(t, ok)
	assert.Equal(t, "2.16.840.1.101.3.4.3.18", dotted)

	_, ok = oidToDotted(nil)
	assert.False(t, ok)
	// truncated multi-byte arc
	_, ok = oidToDotted([]byte{0x2A, 0x86})
	assert.False(t, ok)
}

func TestCertAlgorithmsFromOIDs(t *testing.T) {
	rsa := oidDER(t, 1, 2, 840, 113549, 1, 1, 1)
	rsaPSS := oidDER(t, 1, 2, 840, 113549, 1, 1, 10)
	ecPublicKey := oidDER(t, 1, 2, 840, 10045, 2, 1)
	mldsa65 := oidDER(t, 2, 16, 840, 1, 101, 3, 4, 3, 18)

	tests := []struct {
		name      string
		keyAlg    []byte
		keyParams []byte
		sigAlg    []byte
		keyBits   uint16
		expected  CertAlgorithms
	}{
		{
			name:     "rsa-2048",
			keyAlg:   rsa,
			sigAlg:   oidDER(t, 1, 2, 840, 113549, 1, 1, 11),
			keyBits:  2048,
			expected: CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
		},
		{
			name:     "rsa-3072",
			keyAlg:   rsa,
			sigAlg:   oidDER(t, 1, 2, 840, 113549, 1, 1, 12),
			keyBits:  3072,
			expected: CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 3072, SignatureAlgorithm: "sha384-rsa"},
		},
		{
			name:     "rsa-pss",
			keyAlg:   rsaPSS,
			sigAlg:   rsaPSS,
			keyBits:  4096,
			expected: CertAlgorithms{KeyAlgorithm: "rsa-pss", KeySize: 4096, SignatureAlgorithm: "rsa-pss"},
		},
		{
			name:      "p256",
			keyAlg:    ecPublicKey,
			keyParams: oidDER(t, 1, 2, 840, 10045, 3, 1, 7),
			sigAlg:    oidDER(t, 1, 2, 840, 10045, 4, 3, 2),
			expected:  CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha256"},
		},
		{
			name:      "p384",
			keyAlg:    ecPublicKey,
			keyParams: oidDER(t, 1, 3, 132, 0, 34),
			sigAlg:    oidDER(t, 1, 2, 840, 10045, 4, 3, 3),
			expected:  CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p384", SignatureAlgorithm: "ecdsa-sha384"},
		},
		{
			name:      "p521",
			keyAlg:    ecPublicKey,
			keyParams: oidDER(t, 1, 3, 132, 0, 35),
			sigAlg:    oidDER(t, 1, 2, 840, 10045, 4, 3, 4),
			expected:  CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p521", SignatureAlgorithm: "ecdsa-sha512"},
		},
		{
			name:      "unknown curve",
			keyAlg:    ecPublicKey,
			keyParams: oidDER(t, 1, 3, 36, 3, 3, 2, 8, 1, 1, 7),
			sigAlg:    oidDER(t, 1, 2, 840, 10045, 4, 3, 2),
			expected:  CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "oid-1.3.36.3.3.2.8.1.1.7", SignatureAlgorithm: "ecdsa-sha256"},
		},
		{
			name:     "ed25519",
			keyAlg:   oidDER(t, 1, 3, 101, 112),
			sigAlg:   oidDER(t, 1, 3, 101, 112),
			expected: CertAlgorithms{KeyAlgorithm: "ed25519", SignatureAlgorithm: "ed25519"},
		},
		{
			name:     "ed448",
			keyAlg:   oidDER(t, 1, 3, 101, 113),
			sigAlg:   oidDER(t, 1, 3, 101, 113),
			expected: CertAlgorithms{KeyAlgorithm: "ed448", SignatureAlgorithm: "ed448"},
		},
		{
			name:     "ml-dsa-44",
			keyAlg:   oidDER(t, 2, 16, 840, 1, 101, 3, 4, 3, 17),
			sigAlg:   oidDER(t, 2, 16, 840, 1, 101, 3, 4, 3, 17),
			expected: CertAlgorithms{KeyAlgorithm: "ml-dsa-44", SignatureAlgorithm: "ml-dsa-44"},
		},
		{
			name:     "ml-dsa-65",
			keyAlg:   mldsa65,
			sigAlg:   mldsa65,
			expected: CertAlgorithms{KeyAlgorithm: "ml-dsa-65", SignatureAlgorithm: "ml-dsa-65"},
		},
		{
			name:     "ml-dsa-87",
			keyAlg:   oidDER(t, 2, 16, 840, 1, 101, 3, 4, 3, 19),
			sigAlg:   oidDER(t, 2, 16, 840, 1, 101, 3, 4, 3, 19),
			expected: CertAlgorithms{KeyAlgorithm: "ml-dsa-87", SignatureAlgorithm: "ml-dsa-87"},
		},
		{
			name:     "slh-dsa",
			keyAlg:   oidDER(t, 2, 16, 840, 1, 101, 3, 4, 3, 20),
			sigAlg:   oidDER(t, 2, 16, 840, 1, 101, 3, 4, 3, 31),
			expected: CertAlgorithms{KeyAlgorithm: "slh-dsa-sha2-128s", SignatureAlgorithm: "slh-dsa-shake-256f"},
		},
		{
			name:     "ml-dsa key signed by an ecdsa CA",
			keyAlg:   mldsa65,
			sigAlg:   oidDER(t, 1, 2, 840, 10045, 4, 3, 3),
			expected: CertAlgorithms{KeyAlgorithm: "ml-dsa-65", SignatureAlgorithm: "ecdsa-sha384"},
		},
		{
			name:     "composite ml-dsa",
			keyAlg:   oidDER(t, 1, 3, 6, 1, 5, 5, 7, 6, 45),
			sigAlg:   oidDER(t, 1, 3, 6, 1, 5, 5, 7, 6, 54),
			expected: CertAlgorithms{KeyAlgorithm: "mldsa65-ecdsa-p256", SignatureAlgorithm: "mldsa87-ecdsa-p521"},
		},
		{
			name:     "unknown algorithms",
			keyAlg:   oidDER(t, 1, 2, 643, 7, 1, 1, 1, 1),
			sigAlg:   oidDER(t, 1, 2, 643, 7, 1, 1, 3, 2),
			keyBits:  2048,
			expected: CertAlgorithms{KeyAlgorithm: "oid-1.2.643.7.1.1.1.1", SignatureAlgorithm: "oid-1.2.643.7.1.1.3.2"},
		},
		{
			name:     "nothing captured",
			expected: CertAlgorithms{},
		},
		{
			name:      "key size and curve only apply to their key types",
			keyAlg:    oidDER(t, 1, 3, 101, 112),
			keyParams: oidDER(t, 1, 2, 840, 10045, 3, 1, 7),
			keyBits:   2048,
			expected:  CertAlgorithms{KeyAlgorithm: "ed25519"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, certAlgorithmsFromOIDs(tt.keyAlg, tt.keyParams, tt.sigAlg, tt.keyBits))
		})
	}
}

func TestCompositeMLDSANamesCoverRegisteredArcs(t *testing.T) {
	// RFC 10073 registers 1.3.6.1.5.5.7.6.37 through .54
	for arc := 37; arc <= 54; arc++ {
		name := oidName(oidDER(t, 1, 3, 6, 1, 5, 5, 7, 6, arc), compositeMLDSANames)
		assert.NotContains(t, name, unknownOIDPrefix, "arc %d", arc)
	}
	assert.Len(t, compositeMLDSANames, 18)
}

func TestCertInfoAlgorithmTags(t *testing.T) {
	ci := CertInfo{
		Algorithms:   CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
		CAAlgorithms: CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 4096, SignatureAlgorithm: "sha384-rsa"},
	}

	assert.Equal(t, map[string]struct{}{
		"tls_cert_key_algorithm:ecdsa":              {},
		"tls_cert_curve:p256":                       {},
		"tls_cert_signature_algorithm:ecdsa-sha384": {},
		"tls_ca_key_algorithm:rsa":                  {},
		"tls_ca_key_size:4096":                      {},
		"tls_ca_signature_algorithm:sha384-rsa":     {},
	}, ci.GetDynamicTags())

	// no CA sent: no tls_ca_ tags
	ci = CertInfo{Algorithms: CertAlgorithms{KeyAlgorithm: "ml-dsa-65", SignatureAlgorithm: "ml-dsa-65"}}
	assert.Equal(t, map[string]struct{}{
		"tls_cert_key_algorithm:ml-dsa-65":       {},
		"tls_cert_signature_algorithm:ml-dsa-65": {},
	}, ci.GetDynamicTags())
}
