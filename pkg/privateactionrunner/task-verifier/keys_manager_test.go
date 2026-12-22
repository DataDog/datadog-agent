// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package taskverifier

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	rcmock "github.com/DataDog/datadog-agent/pkg/config/remote/client/mock"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeysManagerReturnsDirectorProofForKeyTarget(t *testing.T) {
	const targetPath = "datadog/42/AP_RUNNER_KEYS/key-1/config"
	public, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(public)
	require.NoError(t, err)
	rawKey, err := json.Marshal(types.RawKey{
		KeyType: types.KeyTypeED25519,
		Key:     pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}),
	})
	require.NoError(t, err)

	wantProof := state.ConfigTUFProof{
		Roots:      [][]byte{[]byte("root-2")},
		Targets:    []byte("targets"),
		TargetPath: targetPath,
		TargetFile: rawKey,
	}
	rcClient := rcmock.New()
	rcClient.SetConfigTUFProof(wantProof)
	manager := NewKeyManager(rcClient).(*keysManager)
	manager.AgentConfigUpdateCallback(map[string]state.RawConfig{
		targetPath: {
			Config: rawKey,
			Metadata: state.Metadata{
				ID:      "key-1",
				Product: state.ProductActionPlatformRunnerKeys,
			},
		},
	}, func(string, state.ApplyStatus) {})

	key, proof := manager.GetKey("key-1")
	require.NotNil(t, key)
	require.NotNil(t, proof)
	assert.Equal(t, types.KeyTypeED25519, key.GetKeyType())
	assert.Equal(t, wantProof.Roots, proof.Roots)
	assert.Equal(t, wantProof.Targets, proof.Targets)
	assert.Equal(t, wantProof.TargetPath, proof.TargetPath)
	assert.Equal(t, wantProof.TargetFile, proof.TargetFile)
}

func TestEagerKeysManagerReturnsDirectorProofAfterProviderAttached(t *testing.T) {
	const targetPath = "datadog/42/AP_RUNNER_KEYS/key-1/config"
	public, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(public)
	require.NoError(t, err)
	rawKey, err := json.Marshal(types.RawKey{
		KeyType: types.KeyTypeED25519,
		Key:     pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}),
	})
	require.NoError(t, err)

	wantProof := state.ConfigTUFProof{
		Roots:      [][]byte{[]byte("root-2")},
		Targets:    []byte("targets"),
		TargetPath: targetPath,
		TargetFile: rawKey,
	}
	rcClient := rcmock.New()
	rcClient.SetConfigTUFProof(wantProof)
	manager, callback := NewKeyManagerWithCallback()
	callback(map[string]state.RawConfig{
		targetPath: {
			Config: rawKey,
			Metadata: state.Metadata{
				ID:      "key-1",
				Product: state.ProductActionPlatformRunnerKeys,
			},
		},
	}, func(string, state.ApplyStatus) {})

	SetProofProvider(manager, rcClient)

	key, proof := manager.GetKey("key-1")
	require.NotNil(t, key)
	require.NotNil(t, proof)
	assert.Equal(t, wantProof.TargetPath, proof.TargetPath)
}

func marshalPKIXRawKey(t *testing.T, keyType types.KeyType, publicKey any) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(publicKey)
	require.NoError(t, err)
	rawKey, err := json.Marshal(types.RawKey{
		KeyType: keyType,
		Key:     pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}),
	})
	require.NoError(t, err)
	return rawKey
}

func marshalSelfSignedRSARawKey(t *testing.T) []byte {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-par"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	rawKey, err := json.Marshal(types.RawKey{
		KeyType: types.KeyTypeX509RSA,
		Key:     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}),
	})
	require.NoError(t, err)
	return rawKey
}

func TestKeysManagerDecodesECDSAP256AndAllKeyTypes(t *testing.T) {
	const (
		rsaTarget   = "datadog/42/AP_RUNNER_KEYS/rsa-1/config"
		edTarget    = "datadog/42/AP_RUNNER_KEYS/ed-1/config"
		ecdsaTarget = "datadog/42/AP_RUNNER_KEYS/ecdsa-1/config"
	)
	rsaRaw := marshalSelfSignedRSARawKey(t)

	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	edRaw := marshalPKIXRawKey(t, types.KeyTypeED25519, edPub)

	ecdsaPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecdsaRaw := marshalPKIXRawKey(t, types.KeyTypeECDSA_P256, &ecdsaPriv.PublicKey)

	ecdsaProof := state.ConfigTUFProof{
		Roots:      [][]byte{[]byte("root-ecdsa")},
		Targets:    []byte("targets-ecdsa"),
		TargetPath: ecdsaTarget,
		TargetFile: ecdsaRaw,
	}
	rcClient := rcmock.New()
	rcClient.SetConfigTUFProof(ecdsaProof)
	manager := NewKeyManager(rcClient).(*keysManager)

	statuses := make(map[string]state.ApplyStatus)
	manager.AgentConfigUpdateCallback(map[string]state.RawConfig{
		rsaTarget: {
			Config:   rsaRaw,
			Metadata: state.Metadata{ID: "rsa-1", Product: state.ProductActionPlatformRunnerKeys},
		},
		edTarget: {
			Config:   edRaw,
			Metadata: state.Metadata{ID: "ed-1", Product: state.ProductActionPlatformRunnerKeys},
		},
		ecdsaTarget: {
			Config:   ecdsaRaw,
			Metadata: state.Metadata{ID: "ecdsa-1", Product: state.ProductActionPlatformRunnerKeys},
		},
	}, func(path string, status state.ApplyStatus) {
		statuses[path] = status
	})

	for _, target := range []string{rsaTarget, edTarget, ecdsaTarget} {
		require.Contains(t, statuses, target)
		assert.Equal(t, state.ApplyStateAcknowledged, statuses[target].State)
	}

	rsaKey, _ := manager.GetKey("rsa-1")
	require.NotNil(t, rsaKey)
	assert.Equal(t, types.KeyTypeX509RSA, rsaKey.GetKeyType())

	edKey, _ := manager.GetKey("ed-1")
	require.NotNil(t, edKey)
	assert.Equal(t, types.KeyTypeED25519, edKey.GetKeyType())

	ecdsaKey, proof := manager.GetKey("ecdsa-1")
	require.NotNil(t, ecdsaKey)
	require.NotNil(t, proof)
	assert.Equal(t, types.KeyTypeECDSA_P256, ecdsaKey.GetKeyType())
	typedECDSA, ok := ecdsaKey.(*types.ECDSAP256Key)
	require.True(t, ok)
	assert.True(t, ecdsaPriv.PublicKey.Equal(typedECDSA.Key))
	assert.Equal(t, ecdsaProof.TargetPath, proof.TargetPath)
	assert.Equal(t, ecdsaProof.TargetFile, proof.TargetFile)
}

func TestKeysManagerDecodesStandaloneECDSAP256PublicKeyVector(t *testing.T) {
	// Public key test vector matching dd-source task-verifier/testing/ecdsa_p256_public.pem.
	const ddSourcePublicPEM = `-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE/BLStDaCOtC8zeVJWl/bGHx5Ifrx
1BzCzBAeHgXt4olqbPYNdUCVmqrKZN7c/FtAVVTotHfIpb0OTP3pKNi+MQ==
-----END PUBLIC KEY-----
`

	const targetPath = "datadog/42/AP_RUNNER_KEYS/ecdsa-vector/config"
	rawKey, err := json.Marshal(types.RawKey{
		KeyType: types.KeyTypeECDSA_P256,
		Key:     []byte(ddSourcePublicPEM),
	})
	require.NoError(t, err)

	manager := NewKeyManager(rcmock.New()).(*keysManager)
	var gotStatus state.ApplyStatus
	manager.AgentConfigUpdateCallback(map[string]state.RawConfig{
		targetPath: {
			Config:   rawKey,
			Metadata: state.Metadata{ID: "ecdsa-vector", Product: state.ProductActionPlatformRunnerKeys},
		},
	}, func(_ string, status state.ApplyStatus) {
		gotStatus = status
	})

	require.Equal(t, state.ApplyStateAcknowledged, gotStatus.State)
	key, _ := manager.GetKey("ecdsa-vector")
	require.NotNil(t, key)
	assert.Equal(t, types.KeyTypeECDSA_P256, key.GetKeyType())
	typed, ok := key.(*types.ECDSAP256Key)
	require.True(t, ok)
	assert.Equal(t, elliptic.P256(), typed.Key.Curve)
}

func TestKeysManagerECDSAP256DecodeErrors(t *testing.T) {
	p384Priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	invalidPEMRaw, err := json.Marshal(types.RawKey{
		KeyType: types.KeyTypeECDSA_P256,
		Key:     []byte("not a valid PEM block"),
	})
	require.NoError(t, err)

	malformedDERRaw, err := json.Marshal(types.RawKey{
		KeyType: types.KeyTypeECDSA_P256,
		Key:     pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("corrupted-der")}),
	})
	require.NoError(t, err)

	tests := []struct {
		name    string
		rawKey  []byte
		wantErr string
	}{
		{
			name:    "wrong curve P-384",
			rawKey:  marshalPKIXRawKey(t, types.KeyTypeECDSA_P256, &p384Priv.PublicKey),
			wantErr: "expected P-256 curve",
		},
		{
			name:    "key type mismatch ED25519 key labeled ECDSA_P256",
			rawKey:  marshalPKIXRawKey(t, types.KeyTypeECDSA_P256, edPub),
			wantErr: "failed to cast to *ecdsa.PublicKey",
		},
		{
			name:    "key type mismatch RSA key labeled ECDSA_P256",
			rawKey:  marshalPKIXRawKey(t, types.KeyTypeECDSA_P256, &rsaPriv.PublicKey),
			wantErr: "failed to cast to *ecdsa.PublicKey",
		},
		{
			name:    "invalid PEM",
			rawKey:  invalidPEMRaw,
			wantErr: "failed to decode PEM block",
		},
		{
			name:    "malformed PKIX DER",
			rawKey:  malformedDERRaw,
			wantErr: "failed to parse ECDSA P256 public key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const targetPath = "datadog/42/AP_RUNNER_KEYS/bad-key/config"
			manager := NewKeyManager(rcmock.New()).(*keysManager)
			var gotStatus state.ApplyStatus
			manager.AgentConfigUpdateCallback(map[string]state.RawConfig{
				targetPath: {
					Config:   tt.rawKey,
					Metadata: state.Metadata{ID: "bad-key", Product: state.ProductActionPlatformRunnerKeys},
				},
			}, func(_ string, status state.ApplyStatus) {
				gotStatus = status
			})

			assert.Equal(t, state.ApplyStateError, gotStatus.State)
			assert.Contains(t, gotStatus.Error, tt.wantErr)
			key, _ := manager.GetKey("bad-key")
			assert.Nil(t, key)
		})
	}
}

// A certificate carrying a non-RSA public key must be rejected, not panic the
// Remote Config update callback.
func TestKeysManagerX509RSARejectsNonRSACertificate(t *testing.T) {
	const targetPath = "datadog/42/AP_RUNNER_KEYS/bad-rsa/config"
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-par-ecdsa"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)
	rawKey, err := json.Marshal(types.RawKey{
		KeyType: types.KeyTypeX509RSA,
		Key:     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}),
	})
	require.NoError(t, err)

	manager := NewKeyManager(rcmock.New()).(*keysManager)
	var gotStatus state.ApplyStatus
	require.NotPanics(t, func() {
		manager.AgentConfigUpdateCallback(map[string]state.RawConfig{
			targetPath: {
				Config:   rawKey,
				Metadata: state.Metadata{ID: "bad-rsa", Product: state.ProductActionPlatformRunnerKeys},
			},
		}, func(_ string, status state.ApplyStatus) {
			gotStatus = status
		})
	})

	assert.Equal(t, state.ApplyStateError, gotStatus.State)
	assert.Contains(t, gotStatus.Error, "failed to cast to *rsa.PublicKey")
	key, _ := manager.GetKey("bad-rsa")
	assert.Nil(t, key)
}
