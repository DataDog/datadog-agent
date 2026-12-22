// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package encryptioncontext

import (
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/base64"
	"errors"
	"fmt"
)

// responseHPKEInfo separates sealed responses from sealed task inputs. It must
// match the value used by the opening side (partransport) byte-for-byte.
var responseHPKEInfo = []byte("dd-par-http-request-raw-response")

// oauth2TokenResponseHPKEInfo separates sealed OAuth2 token responses from other
// sealed responses. It must match the opening side (wf-actions-server) byte-for-byte.
var oauth2TokenResponseHPKEInfo = []byte("dd-par-oauth2-token-response")

// ResponseKey is a caller-held public key a response is sealed to.
type ResponseKey struct {
	KeyType   string `json:"keyType"`
	PublicKey string `json:"publicKey"`
}

// ParseResponseKey validates key and returns its HPKE public key.
func ParseResponseKey(key ResponseKey) (hpke.PublicKey, error) {
	if key.KeyType != KeyTypeHPKE {
		return nil, fmt.Errorf("unsupported keyType %q (expected %q)", key.KeyType, KeyTypeHPKE)
	}
	raw, err := base64.StdEncoding.DecodeString(key.PublicKey)
	if err != nil {
		return nil, errors.New("publicKey is not valid base64")
	}
	publicKey, err := hpke.DHKEM(ecdh.P256()).NewPublicKey(raw)
	if err != nil {
		return nil, errors.New("publicKey is not a valid P-256 public key")
	}
	return publicKey, nil
}

// SealResponse seals plaintext to publicKey and returns it base64-encoded.
func SealResponse(publicKey hpke.PublicKey, plaintext []byte) (string, error) {
	sealed, err := seal(publicKey, responseHPKEInfo, plaintext)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// SealOAuth2TokenResponse seals an OAuth2 token endpoint response to publicKey.
func SealOAuth2TokenResponse(publicKey hpke.PublicKey, plaintext []byte) ([]byte, error) {
	return seal(publicKey, oauth2TokenResponseHPKEInfo, plaintext)
}

func seal(publicKey hpke.PublicKey, info []byte, plaintext []byte) ([]byte, error) {
	sealed, err := hpke.Seal(publicKey, hpke.HKDFSHA256(), hpke.AES256GCM(), info, plaintext)
	if err != nil {
		return nil, fmt.Errorf("failed to seal response: %w", err)
	}
	return sealed, nil
}

// OAuth2TokenResponseVersion is the version of OAuth2TokenResponse.
const OAuth2TokenResponseVersion = 1

// OAuth2TokenResponse is the plaintext of a sealed OAuth2 token endpoint response.
// TaskID binds it to the task that refreshed the token.
type OAuth2TokenResponse struct {
	Version int    `json:"v"`
	TaskID  string `json:"task_id"`
	Status  int    `json:"status"`
	Body    string `json:"body"`
}
