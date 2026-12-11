// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package runnerkey holds the runner's long-lived HPKE encryption key.
//
// The key is separate from the ES256 identity key: Datadog seals per-task
// secrets to its public key, and the identity key only signs. The sealing side
// (dd-source actionplatform/shared/libs/go/runnerkey) must match KeyType,
// HPKEInfo, the HPKE suite and the encodings byte-for-byte.
package runnerkey

import (
	"crypto/hpke"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

// KeyType identifies the suite: HPKE with the hybrid ML-KEM-768 + P-256 KEM,
// HKDF-SHA256 and AES-256-GCM. It is sent at registration and marks tasks
// sealed to the runner key, in a task's encryptionContext.
const KeyType = "hpke-mlkem768p256-hkdf-sha256-aes256gcm-runner-key"

// HPKEInfo separates runner-key sealing from the other HPKE uses in PAR.
// The sealing side (wf-actions-server) must use the same bytes.
var HPKEInfo = []byte("dd-par-runner-key-secret-input")

func kem() hpke.KEM { return hpke.MLKEM768P256() }

// Key is an HPKE ML-KEM-768 + P-256 key pair identified by the SHA-256 digest
// of its public key.
type Key struct {
	hpkeKey hpke.PrivateKey
	id      string
}

// Generate creates a new key.
func Generate() (*Key, error) {
	hpkeKey, err := kem().GenerateKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate encryption key: %w", err)
	}
	return newKey(hpkeKey), nil
}

// Decode parses a key produced by Encode.
func Decode(encoded string) (*Key, error) {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("failed to decode encryption key: %w", err)
	}
	hpkeKey, err := kem().NewPrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("failed to parse encryption key: %w", err)
	}
	return newKey(hpkeKey), nil
}

func newKey(hpkeKey hpke.PrivateKey) *Key {
	digest := sha256.Sum256(hpkeKey.PublicKey().Bytes())
	return &Key{
		hpkeKey: hpkeKey,
		id:      base64.RawURLEncoding.EncodeToString(digest[:]),
	}
}

// ID returns the SHA-256 digest of the serialized public key, base64url without padding.
func (k *Key) ID() string {
	return k.id
}

// Encode returns the private key, its RFC 9180 serialization, base64url without padding.
func (k *Key) Encode() (string, error) {
	raw, err := k.hpkeKey.Bytes()
	if err != nil {
		return "", fmt.Errorf("failed to encode encryption key: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// EncodedPublicKey returns the public key registered with Datadog: its RFC 9180
// serialization, base64url without padding.
func (k *Key) EncodedPublicKey() string {
	return base64.RawURLEncoding.EncodeToString(k.hpkeKey.PublicKey().Bytes())
}

// HPKEPrivateKey returns the key used to open sealed task inputs.
func (k *Key) HPKEPrivateKey() hpke.PrivateKey {
	return k.hpkeKey
}

// Open decrypts an HPKE single-shot ciphertext sealed to this key with
// HKDF-SHA256, AES-256-GCM and HPKEInfo.
func (k *Key) Open(ciphertext []byte) ([]byte, error) {
	plaintext, err := hpke.Open(k.hpkeKey, hpke.HKDFSHA256(), hpke.AES256GCM(), HPKEInfo, ciphertext)
	if err != nil {
		return nil, fmt.Errorf("failed to open secret sealed to runner encryption key %q: %w", k.id, err)
	}
	return plaintext, nil
}
