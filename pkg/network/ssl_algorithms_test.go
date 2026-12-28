// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package network

import (
	"encoding/asn1"
	"strings"
	"testing"
	"time"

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
		sigHash   []byte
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
			sigHash:  oidDER(t, 2, 16, 840, 1, 101, 3, 4, 2, 1),
			expected: CertAlgorithms{KeyAlgorithm: "rsa-pss", KeySize: 4096, SignatureAlgorithm: "sha256-rsa-pss"},
		},
		{
			name:     "rsa-pss with the default sha1 hash",
			keyAlg:   rsa,
			sigAlg:   rsaPSS,
			sigHash:  oidDER(t, 1, 3, 14, 3, 2, 26),
			keyBits:  2048,
			expected: CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha1-rsa-pss"},
		},
		{
			name:     "rsa-pss with unknown parameters",
			keyAlg:   rsa,
			sigAlg:   rsaPSS,
			keyBits:  2048,
			expected: CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "rsa-pss"},
		},
		{
			name:     "rsa-pss with an unknown hash",
			keyAlg:   rsa,
			sigAlg:   rsaPSS,
			sigHash:  oidDER(t, 2, 16, 840, 1, 101, 3, 4, 2, 8),
			keyBits:  2048,
			expected: CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "rsa-pss"},
		},
		{
			name:     "a hash only applies to rsa-pss",
			keyAlg:   rsa,
			sigAlg:   oidDER(t, 1, 2, 840, 113549, 1, 1, 11),
			sigHash:  oidDER(t, 1, 3, 14, 3, 2, 26),
			keyBits:  2048,
			expected: CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
		},
		{
			name:     "sha1-rsa",
			keyAlg:   rsa,
			sigAlg:   oidDER(t, 1, 2, 840, 113549, 1, 1, 5),
			keyBits:  1024,
			expected: CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 1024, SignatureAlgorithm: "sha1-rsa"},
		},
		{
			name:     "md5-rsa",
			keyAlg:   rsa,
			sigAlg:   oidDER(t, 1, 2, 840, 113549, 1, 1, 4),
			keyBits:  1024,
			expected: CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 1024, SignatureAlgorithm: "md5-rsa"},
		},
		{
			name:      "ecdsa-sha1",
			keyAlg:    ecPublicKey,
			keyParams: oidDER(t, 1, 2, 840, 10045, 3, 1, 7),
			sigAlg:    oidDER(t, 1, 2, 840, 10045, 4, 1),
			expected:  CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha1"},
		},
		{
			name:     "dsa-sha1",
			keyAlg:   oidDER(t, 1, 2, 840, 10040, 4, 1),
			sigAlg:   oidDER(t, 1, 2, 840, 10040, 4, 3),
			keyBits:  1024,
			expected: CertAlgorithms{KeyAlgorithm: "dsa", SignatureAlgorithm: "dsa-sha1"},
		},
		{
			name:     "dsa-sha256",
			keyAlg:   oidDER(t, 1, 2, 840, 10040, 4, 1),
			sigAlg:   oidDER(t, 2, 16, 840, 1, 101, 3, 4, 3, 2),
			expected: CertAlgorithms{KeyAlgorithm: "dsa", SignatureAlgorithm: "dsa-sha256"},
		},
		{
			name:      "secp256k1",
			keyAlg:    ecPublicKey,
			keyParams: oidDER(t, 1, 3, 132, 0, 10),
			sigAlg:    oidDER(t, 1, 2, 840, 10045, 4, 3, 2),
			expected:  CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "secp256k1", SignatureAlgorithm: "ecdsa-sha256"},
		},
		{
			name:      "brainpoolp384r1",
			keyAlg:    ecPublicKey,
			keyParams: oidDER(t, 1, 3, 36, 3, 3, 2, 8, 1, 1, 11),
			sigAlg:    oidDER(t, 1, 2, 840, 10045, 4, 3, 3),
			expected:  CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "brainpoolp384r1", SignatureAlgorithm: "ecdsa-sha384"},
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
			keyParams: oidDER(t, 1, 3, 36, 3, 3, 2, 8, 1, 1, 14),
			sigAlg:    oidDER(t, 1, 2, 840, 10045, 4, 3, 2),
			expected:  CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "oid-1.3.36.3.3.2.8.1.1.14", SignatureAlgorithm: "ecdsa-sha256"},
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
			assert.Equal(t, tt.expected, certAlgorithmsFromOIDs(tt.keyAlg, tt.keyParams, tt.sigAlg, tt.sigHash, tt.keyBits))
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
		Algorithms: CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
		ChainDepth: 2,
		Chain: [MaxChainCAs]CertAlgorithms{
			{KeyAlgorithm: "rsa", KeySize: 4096, SignatureAlgorithm: "sha384-rsa"},
			{KeyAlgorithm: "rsa", KeySize: 4096, SignatureAlgorithm: "sha256-rsa"},
		},
		IssuerAKI:   "0a0b",
		ChainTopAKI: "0c0d",
	}

	// tls_ca_ tags come from the first certificate after the leaf; AKIs and chain tags are peer only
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

func TestCertInfoLocalTagsUnchanged(t *testing.T) {
	ci := CertInfo{
		SerialNumber: "5eed",
		Domain:       "example.com",
		Validity: CertValidity{
			NotBefore: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
			NotAfter:  time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC),
		},
		Algorithms: CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
	}
	assert.Equal(t, map[string]struct{}{
		"tls_cert_serial:5eed":                     {},
		"tls_cert_domain:example.com":              {},
		"tls_cert_not_before:2026-01-01T00:00:00Z": {},
		"tls_cert_not_after:2027-01-01T00:00:00Z":  {},
		"tls_cert_key_algorithm:rsa":               {},
		"tls_cert_key_size:2048":                   {},
		"tls_cert_signature_algorithm:sha256-rsa":  {},
	}, ci.GetDynamicTags())
}

func TestCertInfoPeerTags(t *testing.T) {
	leaf := CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"}
	intermediate := CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p384", SignatureAlgorithm: "sha256-rsa"}
	root := CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 4096, SignatureAlgorithm: "sha256-rsa"}

	t.Run("chain", func(t *testing.T) {
		ci := CertInfo{
			SerialNumber: "5eed",
			Domain:       "peer.example.com",
			Validity:     CertValidity{NotBefore: time.Now(), NotAfter: time.Now()},
			Algorithms:   leaf,
			IssuerAKI:    "748580c066c7df37decfbd2937aa031dbeedcd17",
			ChainTopAKI:  "4e2254201895e6e36ee60ffafab912ed06178f39",
			ChainDepth:   2,
			Chain:        [MaxChainCAs]CertAlgorithms{intermediate, root},
		}

		// no serial, domain or validity, and no tls_cert_ or tls_ca_ tags that would mix with
		// the local certificate's
		assert.Equal(t, map[string]struct{}{
			"tls_peer_cert_key_algorithm:ecdsa":                                                     {},
			"tls_peer_cert_curve:p256":                                                              {},
			"tls_peer_cert_signature_algorithm:ecdsa-sha384":                                        {},
			"tls_peer_cert_issuer_aki:748580c066c7df37decfbd2937aa031dbeedcd17":                     {},
			"tls_peer_chain_top_aki:4e2254201895e6e36ee60ffafab912ed06178f39":                       {},
			"tls_peer_chain_algs:ecdsa-p256_ecdsa-sha384/ecdsa-p384_sha256-rsa/rsa-4096_sha256-rsa": {},
		}, ci.GetPeerDynamicTags())
	})

	t.Run("leaf only", func(t *testing.T) {
		ci := CertInfo{Algorithms: CertAlgorithms{KeyAlgorithm: "ed25519", SignatureAlgorithm: "ed25519"}}
		assert.Equal(t, map[string]struct{}{
			"tls_peer_cert_key_algorithm:ed25519":       {},
			"tls_peer_cert_signature_algorithm:ed25519": {},
			"tls_peer_chain_algs:ed25519_ed25519":       {},
		}, ci.GetPeerDynamicTags())
	})

	t.Run("unparseable and truncated chain", func(t *testing.T) {
		ci := CertInfo{
			Algorithms: leaf,
			ChainDepth: 5,
			Chain:      [MaxChainCAs]CertAlgorithms{intermediate, {}, root},
		}
		tags := ci.GetPeerDynamicTags()
		assert.Contains(t, tags, "tls_peer_chain_algs:ecdsa-p256_ecdsa-sha384/ecdsa-p384_sha256-rsa/unknown/rsa-4096_sha256-rsa/more")
	})

	t.Run("nothing captured", func(t *testing.T) {
		ci := CertInfo{}
		assert.Empty(t, ci.GetPeerDynamicTags())
	})
}

func TestChainAlgsTagIsValid(t *testing.T) {
	ci := CertInfo{
		Algorithms: CertAlgorithms{KeyAlgorithm: "oid-1.2.643.7.1.1.1.1", SignatureAlgorithm: "mldsa65-ecdsa-brainpoolp256r1"},
		ChainDepth: 1,
		Chain:      [MaxChainCAs]CertAlgorithms{{KeyAlgorithm: "rsa-pss", KeySize: 3072, SignatureAlgorithm: "sha384-rsa-pss"}},
	}
	// tag values keep alphanumerics, underscores, minuses, colons, periods and slashes
	assert.Regexp(t, `^[a-z0-9_\-:./]+$`, ci.chainAlgs())
}

func TestChainAlgsTagFitsTagLimit(t *testing.T) {
	composite := CertAlgorithms{KeyAlgorithm: "mldsa65-ecdsa-brainpoolp256r1", SignatureAlgorithm: "mldsa65-ecdsa-brainpoolp256r1"}
	token := composite.chainToken()
	for _, depth := range []uint8{MaxChainCAs, MaxChainCAs + 1} {
		ci := CertInfo{
			Algorithms: composite,
			ChainDepth: depth,
			Chain:      [MaxChainCAs]CertAlgorithms{composite, composite, composite},
		}
		value := ci.chainAlgs()
		assert.LessOrEqual(t, len(peerChainAlgsTag+value), maxTagLength)
		// the certificates that fit are kept whole, in order, before the marker
		assert.Equal(t, token+"/"+token+"/"+chainAlgsTruncated, value)
		assert.Contains(t, ci.GetPeerDynamicTags(), peerChainAlgsTag+value)
	}

	t.Run("leaf longer than the limit", func(t *testing.T) {
		ci := CertInfo{Algorithms: CertAlgorithms{KeyAlgorithm: "oid-" + strings.Repeat("1.", 100) + "1", SignatureAlgorithm: "sha256-rsa"}}
		assert.Equal(t, chainAlgsTruncated, ci.chainAlgs())
	})
}
