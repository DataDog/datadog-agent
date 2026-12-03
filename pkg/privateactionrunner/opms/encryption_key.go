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

	"github.com/go-jose/go-jose/v4"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
)

const (
	registerEncryptionKeyPath = "/api/v2/on-prem-management-service/runner/encryption-key"

	// EncryptionKeyIDClaim binds the registered key to the identity-signed runner JWT.
	EncryptionKeyIDClaim = "encryption_key_id"
)

// RegisterEncryptionKeyRequest is the body of the encryption key registration call.
type RegisterEncryptionKeyRequest struct {
	KeyID     string          `json:"keyId"`
	KeyType   string          `json:"keyType"`
	PublicKey jose.JSONWebKey `json:"publicKey"`
}

// RegisterEncryptionKey registers the runner's encryption public key with OPMS.
// The call is authenticated by the runner JWT, signed with the identity key, and is
// idempotent: registering the same key again changes nothing.
func RegisterEncryptionKey(ctx context.Context, coreCfg model.Reader, cfg *config.Config, key *runnerkey.Key) error {
	return NewClient(coreCfg, cfg).(*client).registerEncryptionKey(ctx, key)
}

func (c *client) registerEncryptionKey(ctx context.Context, key *runnerkey.Key) error {
	body, err := json.Marshal(RegisterEncryptionKeyRequest{
		KeyID:     key.ID(),
		KeyType:   runnerkey.KeyType,
		PublicKey: key.PublicJWK(),
	})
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
