// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package runnerkey holds the runner's long-lived HPKE encryption key.
//
// The key is separate from the ES256 identity key: Datadog seals per-task
// secrets to its public key, and the identity key only signs.
package runnerkey

import (
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/go-jose/go-jose/v4"
)

// KeyType identifies tasks sealed to the runner key, in a task's encryptionContext.
const KeyType = "hpke-p256-hkdf-sha256-aes256gcm-runner-key"

// HPKEInfo separates runner-key sealing from the other HPKE uses in PAR.
// The sealing side (wf-actions-server) must use the same bytes.
var HPKEInfo = []byte("dd-par-runner-key-secret-input")

// Key is an HPKE DHKEM(P-256) key pair identified by its JWK thumbprint.
type Key struct {
	ecdsaKey *ecdsa.PrivateKey
	hpkeKey  hpke.PrivateKey
	id       string
}

// Generate creates a new key.
func Generate() (*Key, error) {
	ecdhKey, err := ecdh.P256().GenerateKey(nil)
	if err != nil {
		return nil, fmt.Errorf("failed to generate encryption key: %w", err)
	}
	ecdsaKey, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), ecdhKey.Bytes())
	if err != nil {
		return nil, fmt.Errorf("failed to convert encryption key: %w", err)
	}
	return newKey(ecdsaKey)
}

// Decode parses a key produced by Encode.
func Decode(encoded string) (*Key, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("failed to decode encryption key: %w", err)
	}
	var jwk jose.JSONWebKey
	if err := json.Unmarshal(raw, &jwk); err != nil {
		return nil, fmt.Errorf("failed to parse encryption key: %w", err)
	}
	ecdsaKey, ok := jwk.Key.(*ecdsa.PrivateKey)
	if !ok || ecdsaKey.Curve != elliptic.P256() {
		return nil, errors.New("encryption key is not a P-256 private key")
	}
	return newKey(ecdsaKey)
}

func newKey(ecdsaKey *ecdsa.PrivateKey) (*Key, error) {
	ecdhKey, err := ecdsaKey.ECDH()
	if err != nil {
		return nil, fmt.Errorf("failed to convert encryption key: %w", err)
	}
	hpkeKey, err := hpke.NewDHKEMPrivateKey(ecdhKey)
	if err != nil {
		return nil, fmt.Errorf("failed to create HPKE key: %w", err)
	}
	thumbprint, err := (&jose.JSONWebKey{Key: &ecdsaKey.PublicKey}).Thumbprint(crypto.SHA256)
	if err != nil {
		return nil, fmt.Errorf("failed to compute encryption key ID: %w", err)
	}
	return &Key{
		ecdsaKey: ecdsaKey,
		hpkeKey:  hpkeKey,
		id:       base64.RawURLEncoding.EncodeToString(thumbprint),
	}, nil
}

// ID returns the RFC 7638 SHA-256 thumbprint of the public key, base64url-encoded.
func (k *Key) ID() string {
	return k.id
}

// Encode returns the private key as a base64url-encoded JWK, the format used
// for the identity key.
func (k *Key) Encode() (string, error) {
	raw, err := json.Marshal(k.jwk(k.ecdsaKey))
	if err != nil {
		return "", fmt.Errorf("failed to encode encryption key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// PublicJWK returns the public key as the JWK registered with Datadog.
func (k *Key) PublicJWK() jose.JSONWebKey {
	return k.jwk(&k.ecdsaKey.PublicKey)
}

// HPKEPrivateKey returns the key used to open sealed task inputs.
func (k *Key) HPKEPrivateKey() hpke.PrivateKey {
	return k.hpkeKey
}

func (k *Key) jwk(key any) jose.JSONWebKey {
	return jose.JSONWebKey{
		Key:       key,
		KeyID:     k.id,
		Algorithm: "HPKE-P256-SHA256-A256GCM",
		Use:       "enc",
	}
}
