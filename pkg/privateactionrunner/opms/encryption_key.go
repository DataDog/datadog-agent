// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package opms

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	app "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/constants"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/version"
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

// RegisterEncryptionKeyAttributes names the runner and carries the public key, encoded by
// runnerkey, and the proof that the runner holds its identity key.
type RegisterEncryptionKeyAttributes struct {
	RunnerID  string `json:"runner_id"`
	KeyType   string `json:"key_type"`
	PublicKey string `json:"public_key"`
	Proof     string `json:"proof"`
}

// RegistrationProofType is the JWS typ header of a registration proof, so it can't be
// mistaken for a runner JWT.
const RegistrationProofType = "par-encryption-key-proof+jwt"

// registrationProofLifetime bounds how long a registration proof is accepted.
const registrationProofLifetime = 5 * time.Minute

// RegistrationProof signs, with the runner's identity key, the runner ID, the encryption
// key ID and the digest of the workload token the request carries. The workload token
// alone does not prove the caller is this runner: any workload its WIF mapping trusts can
// get one. The signature does, and the digest ties it to that one token.
func RegistrationProof(identityKey *ecdsa.PrivateKey, runnerID string, keyID string, workloadToken string, now time.Time) (string, error) {
	digest := sha256.Sum256([]byte(workloadToken))
	token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"runner_id":           runnerID,
		"encryption_key_id":   keyID,
		"workload_token_hash": base64.RawURLEncoding.EncodeToString(digest[:]),
		"iat":                 now.Unix(),
		"exp":                 now.Add(registrationProofLifetime).Unix(),
	})
	token.Header["typ"] = RegistrationProofType
	signed, err := token.SignedString(identityKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign the encryption key registration proof: %w", err)
	}
	return signed, nil
}

// RegisterEncryptionKey registers the runner's encryption public key with OPMS. It is
// authenticated by workloadToken, a WIF workload token bound to the encryption key ID,
// so only runners enrolled through WIF can register a key, and by a proof signed with
// the identity key (see RegistrationProof). It is idempotent: registering the same key
// again changes nothing.
func RegisterEncryptionKey(ctx context.Context, coreCfg model.Reader, cfg config.Config, orgID int64, runnerID string, privateKey *ecdsa.PrivateKey, key *runnerkey.Key, workloadToken string) error {
	return NewClient(coreCfg, cfg, orgID, runnerID, privateKey).(*client).registerEncryptionKey(ctx, key, workloadToken)
}

func (c *client) registerEncryptionKey(ctx context.Context, key *runnerkey.Key, workloadToken string) error {
	if workloadToken == "" {
		return errors.New("workload token is required")
	}
	proof, err := RegistrationProof(c.privateKey, c.runnerID, key.ID(), workloadToken, time.Now())
	if err != nil {
		return err
	}
	body, err := json.Marshal(RegisterEncryptionKeyRequest{Data: RegisterEncryptionKeyData{
		Type: "encryption_key",
		ID:   key.ID(),
		Attributes: RegisterEncryptionKeyAttributes{
			RunnerID:  c.runnerID,
			KeyType:   runnerkey.KeyType,
			PublicKey: key.EncodedPublicKey(),
			Proof:     proof,
		},
	}})
	if err != nil {
		return fmt.Errorf("failed to marshal encryption key registration: %w", err)
	}

	endpoint, err := c.endpointURL(registerEncryptionKeyPath)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("error creating HTTP request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(app.VersionHeaderName, version.AgentVersion)
	for k, v := range c.config.OPMSExtraHeaders() {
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
