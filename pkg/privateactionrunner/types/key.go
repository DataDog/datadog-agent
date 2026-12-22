// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package types

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"

	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
)

const (
	KeyTypeX509RSA    KeyType = "X509_RSA"
	KeyTypeED25519    KeyType = "ED25519"
	KeyTypeECDSA_P256 KeyType = "ECDSA_P256"
)

type (
	KeyType string
)

// raw key type used only for initial json unmarshalling
type RawKey struct {
	KeyType KeyType `json:"keyType"`
	Key     []byte  `json:"key"`
}

// we support X509_RSA, ED25519, and ECDSA_P256 keys
type X509RSAKey struct {
	KeyType KeyType
	Key     *rsa.PublicKey
}

type ED25519Key struct {
	KeyType KeyType
	Key     ed25519.PublicKey
}

type ECDSAP256Key struct {
	KeyType KeyType
	Key     *ecdsa.PublicKey
}

type DecodedKey interface {
	GetKeyType() KeyType
	Verify(data, signature []byte) error
}

// TaskVerificationKey is the public key that successfully authenticated a
// signed task. It is attached to the in-memory task only after verification.
type TaskVerificationKey struct {
	ID            string
	KeyType       KeyType
	PEM           string
	DirectorProof *DirectorKeyProof
}

// DirectorKeyProof contains the signed Remote Config metadata needed by the
// privileged helper to independently authenticate an AP_RUNNER_KEYS target.
type DirectorKeyProof struct {
	Roots      [][]byte `json:"roots,omitempty"`
	Targets    []byte   `json:"targets"`
	TargetPath string   `json:"targetPath"`
	TargetFile []byte   `json:"targetFile"`
}

func (key X509RSAKey) GetKeyType() KeyType   { return key.KeyType }
func (key ED25519Key) GetKeyType() KeyType   { return key.KeyType }
func (key ECDSAP256Key) GetKeyType() KeyType { return key.KeyType }

func (key X509RSAKey) Verify(data, signature []byte) error {
	if key.Key == nil {
		return errors.New("invalid signature")
	}
	err := rsa.VerifyPSS(key.Key, crypto.SHA256, data, signature, nil)
	if err != nil {
		return errors.New("invalid signature")
	}
	return nil
}

func (key ED25519Key) Verify(data, signature []byte) error {
	// ed25519.Verify panics on a key of the wrong size.
	if len(key.Key) != ed25519.PublicKeySize {
		return errors.New("invalid signature")
	}
	valid := ed25519.Verify(key.Key, data, signature)
	if !valid {
		return errors.New("invalid signature")
	}
	return nil
}

func (key ECDSAP256Key) Verify(data, signature []byte) error {
	if key.Key == nil {
		return errors.New("invalid signature")
	}
	// data is SHA256(envelope.Data). Remote Config's ECDSA signer hashes its
	// input again before signing, so the signed digest is
	// SHA256(SHA256(envelope.Data)). Hash once more to match.
	hash := sha256.Sum256(data)
	if !ecdsa.VerifyASN1(key.Key, hash[:], signature) {
		return errors.New("invalid signature")
	}
	return nil
}

func NewTaskVerificationKey(id string, key DecodedKey, proof *DirectorKeyProof) (*TaskVerificationKey, error) {
	if id == "" {
		return nil, errors.New("verification key id is required")
	}
	var publicKey any
	switch decoded := key.(type) {
	case *X509RSAKey:
		if decoded == nil || decoded.Key == nil {
			return nil, errors.New("verification public key is nil")
		}
		publicKey = decoded.Key
	case X509RSAKey:
		if decoded.Key == nil {
			return nil, errors.New("verification public key is nil")
		}
		publicKey = decoded.Key
	case *ED25519Key:
		if decoded == nil || len(decoded.Key) != ed25519.PublicKeySize {
			return nil, errors.New("verification public key is nil or malformed")
		}
		publicKey = decoded.Key
	case ED25519Key:
		if len(decoded.Key) != ed25519.PublicKeySize {
			return nil, errors.New("verification public key is nil or malformed")
		}
		publicKey = decoded.Key
	case *ECDSAP256Key:
		if decoded == nil || decoded.Key == nil {
			return nil, errors.New("verification public key is nil")
		}
		publicKey = decoded.Key
	case ECDSAP256Key:
		if decoded.Key == nil {
			return nil, errors.New("verification public key is nil")
		}
		publicKey = decoded.Key
	default:
		return nil, fmt.Errorf("unsupported verification key type %T", key)
	}
	der, err := x509.MarshalPKIXPublicKey(publicKey)
	if err != nil {
		return nil, fmt.Errorf("encode verification public key: %w", err)
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	if block == nil {
		return nil, errors.New("encode verification public key PEM")
	}
	return &TaskVerificationKey{ID: id, KeyType: key.GetKeyType(), PEM: string(block), DirectorProof: proof}, nil
}

func (k KeyType) ToPbKeyType() privateactionspb.KeyType {
	if k == KeyTypeX509RSA {
		return privateactionspb.KeyType_X509_RSA
	}
	if k == KeyTypeED25519 {
		return privateactionspb.KeyType_ED25519
	}
	if k == KeyTypeECDSA_P256 {
		return privateactionspb.KeyType_ECDSA_P256
	}
	return privateactionspb.KeyType_KEY_TYPE_UNKNOWN
}
