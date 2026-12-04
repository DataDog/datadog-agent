// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package opms

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
)

const (
	registerEncryptionKeyPath = "/api/unstable/on-prem-management-service/runner/encryption-key"

	// EncryptionKeyIDClaim binds the registered key to the identity-signed runner JWT.
	EncryptionKeyIDClaim = "encryption_key_id"
)

// RegisterEncryptionKeyRequest is the JSON:API body of the encryption key registration call.
type RegisterEncryptionKeyRequest struct {
	Data RegisterEncryptionKeyData `json:"data"`
}

// RegisterEncryptionKeyData identifies the key by its ID, the JWK thumbprint.
type RegisterEncryptionKeyData struct {
	Type       string                          `json:"type"`
	ID         string                          `json:"id"`
	Attributes RegisterEncryptionKeyAttributes `json:"attributes"`
}

// RegisterEncryptionKeyAttributes carries the public key as a JWK string.
type RegisterEncryptionKeyAttributes struct {
	KeyType   string `json:"key_type"`
	PublicKey string `json:"public_key"`
}

// RegisterEncryptionKey registers the runner's encryption public key with OPMS.
// The call is authenticated by the runner JWT, signed with the identity key, and is
// idempotent: registering the same key again changes nothing.
func RegisterEncryptionKey(ctx context.Context, coreCfg model.Reader, cfg *config.Config, key *runnerkey.Key) error {
	return NewClient(coreCfg, cfg).(*client).registerEncryptionKey(ctx, key)
}

func (c *client) registerEncryptionKey(ctx context.Context, key *runnerkey.Key) error {
	publicJWK, err := json.Marshal(key.PublicJWK())
	if err != nil {
		return fmt.Errorf("failed to marshal encryption public key: %w", err)
	}
	body, err := json.Marshal(RegisterEncryptionKeyRequest{Data: RegisterEncryptionKeyData{
		Type: "encryption_key",
		ID:   key.ID(),
		Attributes: RegisterEncryptionKeyAttributes{
			KeyType:   runnerkey.KeyType,
			PublicKey: string(publicJWK),
		},
	}})
	if err != nil {
		return fmt.Errorf("failed to marshal encryption key registration: %w", err)
	}

	_, _, err = c.makeRequest(
		ctx,
		http.MethodPost,
		c.endpointURL(registerEncryptionKeyPath),
		bytes.NewReader(body),
		map[string]any{EncryptionKeyIDClaim: key.ID()},
		http.StatusOK, http.StatusNoContent,
	)
	return err
}
