// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package encryptioncontext

import (
	"context"
	"crypto/hpke"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
)

// runnerKeyLookupTimeout bounds a storage reload when a task names an unknown runner key.
const runnerKeyLookupTimeout = 10 * time.Second

const KeyTypeHPKE = "hpke-p256-hkdf-sha256-aes256gcm"

// hpkeInfo is the HPKE `info` used for domain separation. It must match the
// value used by the sealing side (wf-actions-server) byte-for-byte.
var hpkeInfo = []byte("dd-par-per-task-secret-input")

// EncryptionContext identifies the key pair an input was sealed with.
type EncryptionContext struct {
	KeyType             string `json:"keyType"`
	EncryptionContextID string `json:"encryptionContextId"`
}

// Decrypt opens the base64-encoded, HPKE-sealed encryptedInput. Inputs sealed
// to a one-time key use the private key evicted from store; inputs sealed to the
// runner key use the store's runner keyring.
func Decrypt(store *Store, encryptionContext EncryptionContext, encryptedInput string) (string, error) {
	if encryptionContext.EncryptionContextID == "" {
		return "", errors.New("encryptionContext.encryptionContextId is required")
	}
	if encryptionContext.KeyType != KeyTypeHPKE && encryptionContext.KeyType != runnerkey.KeyType {
		return "", fmt.Errorf("unsupported keyType %q (expected %q or %q)", encryptionContext.KeyType, KeyTypeHPKE, runnerkey.KeyType)
	}
	if encryptedInput == "" {
		return "", errors.New("encryptedInput is required")
	}

	privateKey, info, err := openingKey(store, encryptionContext)
	if err != nil {
		return "", err
	}

	ciphertext, err := base64.StdEncoding.DecodeString(encryptedInput)
	if err != nil {
		return "", fmt.Errorf("encryptedInput is not valid base64: %w", err)
	}

	plaintext, err := hpke.Open(privateKey, hpke.HKDFSHA256(), hpke.AES256GCM(), info, ciphertext)
	if err != nil {
		return "", fmt.Errorf("failed to open sealed input: %w", err)
	}
	return string(plaintext), nil
}

// openingKey returns the private key and HPKE info for encryptionContext.
func openingKey(store *Store, encryptionContext EncryptionContext) (hpke.PrivateKey, []byte, error) {
	if encryptionContext.KeyType == runnerkey.KeyType {
		keyring := store.RunnerKeyring()
		if keyring == nil {
			return nil, nil, errors.New("task was sealed to the runner encryption key, but this runner has no encryption key")
		}
		ctx, cancel := context.WithTimeout(context.Background(), runnerKeyLookupTimeout)
		defer cancel()
		key, err := keyring.Lookup(ctx, encryptionContext.EncryptionContextID)
		if err != nil {
			return nil, nil, err
		}
		return key.HPKEPrivateKey(), runnerkey.HPKEInfo, nil
	}

	privateKey, found := store.GetAndDelete(encryptionContext.EncryptionContextID)
	if !found {
		return nil, nil, fmt.Errorf("no private key found for encryptionContextId %q", encryptionContext.EncryptionContextID)
	}
	return privateKey, hpkeInfo, nil
}

// DecryptInto decrypts encryptedInput like Decrypt, then unmarshals the
// JSON plaintext into T.
func DecryptInto[T any](store *Store, encryptionContext EncryptionContext, encryptedInput string) (T, error) {
	var out T

	plaintext, err := Decrypt(store, encryptionContext, encryptedInput)
	if err != nil {
		return out, err
	}

	if err := json.Unmarshal([]byte(plaintext), &out); err != nil {
		return out, fmt.Errorf("failed to unmarshal decrypted input: %w", err)
	}
	return out, nil
}
