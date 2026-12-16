// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package network

import (
	"strings"
	"time"
)

// CertValidity describes the time range that a certificate is valid for
type CertValidity struct {
	NotBefore time.Time
	NotAfter  time.Time
}

// MaxChainCAs is the number of certificates after the leaf whose algorithms are kept
const MaxChainCAs = 3

// CertInfo describes a TLS certificate flight: the leaf and the chain sent with it.
// It doesn't say which side of the connection sent it; the connection field holding it does.
type CertInfo struct {
	SerialNumber string
	Domain       string

	Validity CertValidity

	// Algorithms of the leaf
	Algorithms CertAlgorithms

	// IssuerAKI is the leaf's authority key identifier, hex encoded
	IssuerAKI string
	// ChainTopAKI is the authority key identifier of the last certificate sent that has one, hex
	// encoded: a root sent without one keeps the AKI of the certificate it signed.
	// It is the leaf's when no chain was sent.
	ChainTopAKI string
	// ChainDepth is the number of certificates sent after the leaf, which can exceed MaxChainCAs
	ChainDepth uint8
	// Chain holds the algorithms of the first certificates sent after the leaf, in wire order
	Chain [MaxChainCAs]CertAlgorithms
}

// chainLen is the number of entries of Chain in use
func (ci *CertInfo) chainLen() int {
	return min(int(ci.ChainDepth), MaxChainCAs)
}

// GetDynamicTags converts the CertInfo of a certificate this host sent into tags for the backend
func (ci *CertInfo) GetDynamicTags() map[string]struct{} {
	tags := make(map[string]struct{})

	if ci.SerialNumber != "" {
		tags["tls_cert_serial:"+ci.SerialNumber] = struct{}{}
	}
	if ci.Domain != "" {
		tags["tls_cert_domain:"+ci.Domain] = struct{}{}
	}

	if !ci.Validity.NotBefore.IsZero() {
		timestamp := ci.Validity.NotBefore.UTC().Format(time.RFC3339)
		tags["tls_cert_not_before:"+timestamp] = struct{}{}
	}
	if !ci.Validity.NotAfter.IsZero() {
		timestamp := ci.Validity.NotAfter.UTC().Format(time.RFC3339)
		tags["tls_cert_not_after:"+timestamp] = struct{}{}
	}

	ci.Algorithms.addTags(tags, "tls_cert_")
	if ci.chainLen() > 0 {
		ci.Chain[0].addTags(tags, "tls_ca_")
	}

	return tags
}

// GetPeerDynamicTags converts the CertInfo of a certificate this host received into tags for the
// backend. Serial, domain and validity identify the peer and are left out.
func (ci *CertInfo) GetPeerDynamicTags() map[string]struct{} {
	tags := make(map[string]struct{})

	ci.Algorithms.addTags(tags, "tls_peer_cert_")
	if ci.IssuerAKI != "" {
		tags["tls_peer_cert_issuer_aki:"+ci.IssuerAKI] = struct{}{}
	}
	if ci.ChainTopAKI != "" {
		tags["tls_peer_chain_top_aki:"+ci.ChainTopAKI] = struct{}{}
	}
	if ci.Algorithms.KeyAlgorithm != "" {
		tags[peerChainAlgsTag+ci.chainAlgs()] = struct{}{}
	}

	return tags
}

// peerChainAlgsTag names the tag holding chainAlgs
const peerChainAlgsTag = "tls_peer_chain_algs:"

// maxTagLength is the longest tag the backend keeps
const maxTagLength = 200

// chainAlgs describes the algorithms of the flight in one value, leaf first, with certificates
// separated by slashes, such as ecdsa-p256_ecdsa-sha384/ecdsa-p384_sha256-rsa/rsa-2048_sha256-rsa.
// A flight with more certificates than were kept, or than fit in one tag, ends with "more".
func (ci *CertInfo) chainAlgs() string {
	tokens := make([]string, 0, 1+MaxChainCAs)
	tokens = append(tokens, ci.Algorithms.chainToken())
	for i := 0; i < ci.chainLen(); i++ {
		tokens = append(tokens, ci.Chain[i].chainToken())
	}
	truncated := int(ci.ChainDepth) > MaxChainCAs

	limit := maxTagLength - len(peerChainAlgsTag)
	length := len(tokens) - 1
	for _, token := range tokens {
		length += len(token)
	}
	if truncated {
		length += len("/" + chainAlgsTruncated)
	}
	if length > limit {
		// keep the first certificates that fit along with the marker
		truncated = true
		length = len(chainAlgsTruncated)
		n := 0
		for _, token := range tokens {
			if length+len(token)+1 > limit {
				break
			}
			length += len(token) + 1
			n++
		}
		tokens = tokens[:n]
	}
	if truncated {
		tokens = append(tokens, chainAlgsTruncated)
	}
	return strings.Join(tokens, "/")
}
