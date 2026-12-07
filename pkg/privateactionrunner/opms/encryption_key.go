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
	app "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/constants"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
)

// registerEncryptionKeyPath is authenticated only by a WIF workload token: OPMS does
// not accept the identity-signed runner JWT for it.
const registerEncryptionKeyPath = "/api/unstable/on-prem-management-service/runner/encryption-key"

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

// RegisterEncryptionKeyAttributes names the runner and carries the public key, encoded by runnerkey.
type RegisterEncryptionKeyAttributes struct {
	RunnerID  string `json:"runner_id"`
	KeyType   string `json:"key_type"`
	PublicKey string `json:"public_key"`
}

// RegisterEncryptionKey registers the runner's encryption public key with OPMS. It is
// authenticated only by workloadToken, a WIF workload token bound to the runner's
// identity key, so only runners enrolled through WIF can register a key. It is
// idempotent: registering the same key again changes nothing.
func RegisterEncryptionKey(ctx context.Context, coreCfg model.Reader, cfg *config.Config, key *runnerkey.Key, workloadToken string) error {
	return NewClient(coreCfg, cfg).(*client).registerEncryptionKey(ctx, key, workloadToken)
}

func (c *client) registerEncryptionKey(ctx context.Context, key *runnerkey.Key, workloadToken string) error {
	if workloadToken == "" {
		return errors.New("workload token is required")
	}
	body, err := json.Marshal(RegisterEncryptionKeyRequest{Data: RegisterEncryptionKeyData{
		Type: "encryption_key",
		ID:   key.ID(),
		Attributes: RegisterEncryptionKeyAttributes{
			RunnerID:  c.config.RunnerId,
			KeyType:   runnerkey.KeyType,
			PublicKey: key.EncodedPublicKey(),
		},
	}})
	if err != nil {
		return fmt.Errorf("failed to marshal encryption key registration: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpointURL(registerEncryptionKeyPath), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("error creating HTTP request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(app.VersionHeaderName, c.config.Version)
	for k, v := range c.config.OpmsExtraHeaders {
		req.Header.Set(k, v)
	}
	// Set after the extra headers, which cannot replace the workload credential.
	req.Header.Set("Authorization", "Bearer "+workloadToken)
	// A workload token must only reach this URL: do not follow redirects.
	httpClient := *c.httpClient
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("error making HTTP request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent {
		// Do not echo the response body: it may reflect the request credentials.
		return &HTTPError{StatusCode: res.StatusCode}
	}
	return nil
}
