// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package network

import (
	"encoding/asn1"
	"strconv"
	"strings"
)

// CertAlgorithms describes the key and signature algorithms of a TLS certificate
type CertAlgorithms struct {
	// KeyAlgorithm is the public key algorithm, such as rsa, ecdsa or ml-dsa-65
	KeyAlgorithm string
	// KeySize is the RSA modulus size in bits, 0 for other key types
	KeySize uint16
	// Curve is the named curve of an EC key, such as p256
	Curve string
	// SignatureAlgorithm is the algorithm the issuer signed the certificate with
	SignatureAlgorithm string
}

const unknownOIDPrefix = "oid-"

// Composite ML-DSA (RFC 10073) OIDs name both the key and the signature algorithm
var compositeMLDSANames = map[string]string{
	"1.3.6.1.5.5.7.6.37": "mldsa44-rsa2048-pss",
	"1.3.6.1.5.5.7.6.38": "mldsa44-rsa2048-pkcs15",
	"1.3.6.1.5.5.7.6.39": "mldsa44-ed25519",
	"1.3.6.1.5.5.7.6.40": "mldsa44-ecdsa-p256",
	"1.3.6.1.5.5.7.6.41": "mldsa65-rsa3072-pss",
	"1.3.6.1.5.5.7.6.42": "mldsa65-rsa3072-pkcs15",
	"1.3.6.1.5.5.7.6.43": "mldsa65-rsa4096-pss",
	"1.3.6.1.5.5.7.6.44": "mldsa65-rsa4096-pkcs15",
	"1.3.6.1.5.5.7.6.45": "mldsa65-ecdsa-p256",
	"1.3.6.1.5.5.7.6.46": "mldsa65-ecdsa-p384",
	"1.3.6.1.5.5.7.6.47": "mldsa65-ecdsa-brainpoolp256r1",
	"1.3.6.1.5.5.7.6.48": "mldsa65-ed25519",
	"1.3.6.1.5.5.7.6.49": "mldsa87-ecdsa-p384",
	"1.3.6.1.5.5.7.6.50": "mldsa87-ecdsa-brainpoolp384r1",
	"1.3.6.1.5.5.7.6.51": "mldsa87-ed448",
	"1.3.6.1.5.5.7.6.52": "mldsa87-rsa3072-pss",
	"1.3.6.1.5.5.7.6.53": "mldsa87-rsa4096-pss",
	"1.3.6.1.5.5.7.6.54": "mldsa87-ecdsa-p521",
}

// Pure ML-DSA (FIPS 204) and SLH-DSA (FIPS 205) OIDs, from the NIST CSOR, name both
// the key and the signature algorithm
var nistPQNames = map[string]string{
	"2.16.840.1.101.3.4.3.17": "ml-dsa-44",
	"2.16.840.1.101.3.4.3.18": "ml-dsa-65",
	"2.16.840.1.101.3.4.3.19": "ml-dsa-87",
	"2.16.840.1.101.3.4.3.20": "slh-dsa-sha2-128s",
	"2.16.840.1.101.3.4.3.21": "slh-dsa-sha2-128f",
	"2.16.840.1.101.3.4.3.22": "slh-dsa-sha2-192s",
	"2.16.840.1.101.3.4.3.23": "slh-dsa-sha2-192f",
	"2.16.840.1.101.3.4.3.24": "slh-dsa-sha2-256s",
	"2.16.840.1.101.3.4.3.25": "slh-dsa-sha2-256f",
	"2.16.840.1.101.3.4.3.26": "slh-dsa-shake-128s",
	"2.16.840.1.101.3.4.3.27": "slh-dsa-shake-128f",
	"2.16.840.1.101.3.4.3.28": "slh-dsa-shake-192s",
	"2.16.840.1.101.3.4.3.29": "slh-dsa-shake-192f",
	"2.16.840.1.101.3.4.3.30": "slh-dsa-shake-256s",
	"2.16.840.1.101.3.4.3.31": "slh-dsa-shake-256f",
}

const (
	keyAlgorithmRSA    = "rsa"
	keyAlgorithmRSAPSS = "rsa-pss"
	keyAlgorithmECDSA  = "ecdsa"

	signatureAlgorithmRSAPSS = "rsa-pss"
)

var keyAlgorithmNames = map[string]string{
	"1.2.840.113549.1.1.1":  keyAlgorithmRSA,
	"1.2.840.113549.1.1.10": keyAlgorithmRSAPSS,
	"1.2.840.10045.2.1":     keyAlgorithmECDSA,
	"1.2.840.10040.4.1":     "dsa",
	"1.3.101.112":           "ed25519",
	"1.3.101.113":           "ed448",
}

var curveNames = map[string]string{
	"1.3.132.0.33":          "p224",
	"1.2.840.10045.3.1.7":   "p256",
	"1.3.132.0.34":          "p384",
	"1.3.132.0.35":          "p521",
	"1.3.132.0.10":          "secp256k1",
	"1.3.36.3.3.2.8.1.1.5":  "brainpoolp224r1",
	"1.3.36.3.3.2.8.1.1.7":  "brainpoolp256r1",
	"1.3.36.3.3.2.8.1.1.9":  "brainpoolp320r1",
	"1.3.36.3.3.2.8.1.1.11": "brainpoolp384r1",
	"1.3.36.3.3.2.8.1.1.13": "brainpoolp512r1",
}

var signatureAlgorithmNames = map[string]string{
	"1.2.840.113549.1.1.4":   "md5-rsa",
	"1.2.840.113549.1.1.5":   "sha1-rsa",
	"1.2.840.113549.1.1.14":  "sha224-rsa",
	"1.2.840.113549.1.1.11":  "sha256-rsa",
	"1.2.840.113549.1.1.12":  "sha384-rsa",
	"1.2.840.113549.1.1.13":  "sha512-rsa",
	"1.2.840.113549.1.1.10":  signatureAlgorithmRSAPSS,
	"1.2.840.10045.4.1":      "ecdsa-sha1",
	"1.2.840.10045.4.3.1":    "ecdsa-sha224",
	"1.2.840.10045.4.3.2":    "ecdsa-sha256",
	"1.2.840.10045.4.3.3":    "ecdsa-sha384",
	"1.2.840.10045.4.3.4":    "ecdsa-sha512",
	"1.2.840.10040.4.3":      "dsa-sha1",
	"2.16.840.1.101.3.4.3.1": "dsa-sha224",
	"2.16.840.1.101.3.4.3.2": "dsa-sha256",
	"1.3.101.112":            "ed25519",
	"1.3.101.113":            "ed448",
}

// hash algorithms of RSASSA-PSS signatures
var hashAlgorithmNames = map[string]string{
	"1.3.14.3.2.26":          "sha1",
	"2.16.840.1.101.3.4.2.4": "sha224",
	"2.16.840.1.101.3.4.2.1": "sha256",
	"2.16.840.1.101.3.4.2.2": "sha384",
	"2.16.840.1.101.3.4.2.3": "sha512",
}

// oidToDotted decodes the contents of a DER OBJECT IDENTIFIER (without tag and length)
func oidToDotted(der []byte) (string, bool) {
	if len(der) == 0 || len(der) > 127 {
		return "", false
	}
	tlv := make([]byte, 0, len(der)+2)
	tlv = append(tlv, 0x06, byte(len(der)))
	tlv = append(tlv, der...)

	var oid asn1.ObjectIdentifier
	rest, err := asn1.Unmarshal(tlv, &oid)
	if err != nil || len(rest) != 0 {
		return "", false
	}
	return oid.String(), true
}

// oidName maps a DER OID to a name from the given tables, or "oid-<dotted>" when unrecognized.
// It returns "" for an empty or malformed OID.
func oidName(der []byte, tables ...map[string]string) string {
	dotted, ok := oidToDotted(der)
	if !ok {
		return ""
	}
	for _, table := range tables {
		if name, ok := table[dotted]; ok {
			return name
		}
	}
	return unknownOIDPrefix + dotted
}

// certAlgorithmsFromOIDs builds CertAlgorithms from the raw OIDs captured in eBPF.
// signatureHash is the hash of an RSASSA-PSS signature, empty when unknown.
func certAlgorithmsFromOIDs(keyAlgorithm, keyParams, signatureAlgorithm, signatureHash []byte, keyBits uint16) CertAlgorithms {
	algs := CertAlgorithms{
		KeyAlgorithm:       oidName(keyAlgorithm, keyAlgorithmNames, nistPQNames, compositeMLDSANames),
		SignatureAlgorithm: oidName(signatureAlgorithm, signatureAlgorithmNames, nistPQNames, compositeMLDSANames),
	}

	// an unknown hash keeps the plain name rather than adding an oid- name
	if algs.SignatureAlgorithm == signatureAlgorithmRSAPSS {
		if dotted, ok := oidToDotted(signatureHash); ok {
			if hash, ok := hashAlgorithmNames[dotted]; ok {
				algs.SignatureAlgorithm = hash + "-" + signatureAlgorithmRSAPSS
			}
		}
	}

	switch algs.KeyAlgorithm {
	case keyAlgorithmRSA, keyAlgorithmRSAPSS:
		algs.KeySize = keyBits
	case keyAlgorithmECDSA:
		algs.Curve = oidName(keyParams, curveNames)
	}

	return algs
}

// addTags adds the algorithm tags, each prefixed by prefix
func (a *CertAlgorithms) addTags(tags map[string]struct{}, prefix string) {
	if a.KeyAlgorithm != "" {
		tags[prefix+"key_algorithm:"+a.KeyAlgorithm] = struct{}{}
	}
	if a.KeySize != 0 {
		tags[prefix+"key_size:"+strconv.Itoa(int(a.KeySize))] = struct{}{}
	}
	if a.Curve != "" {
		tags[prefix+"curve:"+a.Curve] = struct{}{}
	}
	if a.SignatureAlgorithm != "" {
		tags[prefix+"signature_algorithm:"+a.SignatureAlgorithm] = struct{}{}
	}
}

// chainAlgsUnknown stands for a certificate whose algorithms couldn't be read
const chainAlgsUnknown = "unknown"

// chainAlgsTruncated ends a chain with more certificates than were kept
const chainAlgsTruncated = "more"

// chainToken describes a certificate's algorithms in one token, such as rsa-2048_sha256-rsa
// or ecdsa-p256_ecdsa-sha384
func (a *CertAlgorithms) chainToken() string {
	if a.KeyAlgorithm == "" {
		return chainAlgsUnknown
	}
	var b strings.Builder
	b.WriteString(a.KeyAlgorithm)
	if a.KeySize != 0 {
		b.WriteString("-")
		b.WriteString(strconv.Itoa(int(a.KeySize)))
	}
	if a.Curve != "" {
		b.WriteString("-")
		b.WriteString(a.Curve)
	}
	b.WriteString("_")
	if a.SignatureAlgorithm == "" {
		b.WriteString(chainAlgsUnknown)
	} else {
		b.WriteString(a.SignatureAlgorithm)
	}
	return b.String()
}
