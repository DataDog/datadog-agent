// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package opms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
)

const (
	registerEncryptionKeyPath = "/api/unstable/on-prem-management-service/runner/encryption-key"
	// registerEncryptionKeyWorkloadPath also requires a WIF workload token, so the
	// registration proves the runner still holds its cloud identity.
	registerEncryptionKeyWorkloadPath = registerEncryptionKeyPath + "/workload_token"

	// EncryptionKeyIDClaim binds the registered key to the identity-signed runner JWT.
	EncryptionKeyIDClaim = "encryption_key_id"
)

// RegisterEncryptionKeyRequest is the JSON:API body of the encryption key registration call.
type RegisterEncryptionKeyRequest struct {
	Data RegisterEncryptionKeyData `json:"data"`
}

// RegisterEncryptionKeyData identifies the key by its ID, the SHA-256 digest of the public key.
type RegisterEncryptionKeyData struct {
	Type       string                          `json:"type"`
	ID         string                          `json:"id"`
	Attributes RegisterEncryptionKeyAttributes `json:"attributes"`
}

// RegisterEncryptionKeyAttributes carries the public key, encoded by runnerkey.
type RegisterEncryptionKeyAttributes struct {
	KeyType   string `json:"key_type"`
	PublicKey string `json:"public_key"`
}

// RegisterEncryptionKey registers the runner's encryption public key with OPMS.
// The call is authenticated by the runner JWT, signed with the identity key, and is
// idempotent: registering the same key again changes nothing.
func RegisterEncryptionKey(ctx context.Context, coreCfg model.Reader, cfg *config.Config, key *runnerkey.Key) error {
	return NewClient(coreCfg, cfg).(*client).registerEncryptionKey(ctx, key, "")
}

// RegisterEncryptionKeyWithWorkloadToken registers the key like RegisterEncryptionKey,
// and also sends workloadToken, a WIF workload token bound to the identity key.
// OPMS requires it for runners enrolled through WIF.
func RegisterEncryptionKeyWithWorkloadToken(ctx context.Context, coreCfg model.Reader, cfg *config.Config, key *runnerkey.Key, workloadToken string) error {
	if workloadToken == "" {
		return errors.New("workload token is required")
	}
	return NewClient(coreCfg, cfg).(*client).registerEncryptionKey(ctx, key, workloadToken)
}

func (c *client) registerEncryptionKey(ctx context.Context, key *runnerkey.Key, workloadToken string) error {
	body, err := json.Marshal(RegisterEncryptionKeyRequest{Data: RegisterEncryptionKeyData{
		Type: "encryption_key",
		ID:   key.ID(),
		Attributes: RegisterEncryptionKeyAttributes{
			KeyType:   runnerkey.KeyType,
			PublicKey: key.EncodedPublicKey(),
		},
	}})
	if err != nil {
		return fmt.Errorf("failed to marshal encryption key registration: %w", err)
	}

	claims := map[string]any{EncryptionKeyIDClaim: key.ID()}
	if workloadToken == "" {
		_, _, err = c.makeRequest(ctx, http.MethodPost, c.endpointURL(registerEncryptionKeyPath), bytes.NewReader(body), claims, http.StatusOK, http.StatusNoContent)
		return err
	}
	_, _, err = c.makeRequestWithWorkloadToken(ctx, http.MethodPost, c.endpointURL(registerEncryptionKeyWorkloadPath), bytes.NewReader(body), claims, workloadToken, http.StatusOK, http.StatusNoContent)
	return err
}
