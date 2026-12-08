// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"golang.org/x/crypto/nacl/box"
)

// FileOperationType is the type of operation to perform on the config.
type FileOperationType string

const (
	// FileOperationPatch patches the config at the given path with the given JSON patch (RFC 6902).
	FileOperationPatch FileOperationType = "patch"
	// FileOperationMergePatch merges the config at the given path with the given JSON merge patch (RFC 7396).
	FileOperationMergePatch FileOperationType = "merge-patch"
	// FileOperationJQ transforms the config at the given path by running a jq transform over it.
	FileOperationJQ FileOperationType = "jq"
	// FileOperationDelete deletes the config at the given path.
	FileOperationDelete FileOperationType = "delete"
)

// ConfigOperations is the list of operations to perform on the config.
type ConfigOperations struct {
	DeploymentID   string          `json:"deployment_id"`
	FileOperations []FileOperation `json:"file_operations"`
}

// FileOperation is the operation to perform on a config.
type FileOperation struct {
	FileOperationType FileOperationType `json:"file_op"`
	FilePath          string            `json:"file_path"`
	Patch             json.RawMessage   `json:"patch,omitempty"`
	Transform         string            `json:"transform,omitempty"`
	Arguments         json.RawMessage   `json:"arguments,omitempty"`
}

// StartConfigExperiment starts a config experiment for pkg. Each secret is encrypted with the
// daemon's rc-status public key before it leaves the test runner.
func (c *Client) StartConfigExperiment(pkg string, operations ConfigOperations, secrets map[string]string, opts ...Option) (string, error) {
	rawOperations, err := json.Marshal(operations)
	if err != nil {
		return "", err
	}
	args := []string{pkg, string(rawOperations)}
	if len(secrets) > 0 {
		publicKey, err := c.secretsPublicKey()
		if err != nil {
			return "", err
		}
		for key, secret := range secrets {
			encryptedSecret, err := box.SealAnonymous(nil, []byte(secret), publicKey, rand.Reader)
			if err != nil {
				return "", fmt.Errorf("error encrypting secret: %w", err)
			}
			args = append(args, fmt.Sprintf("--secret=%s=%s", key, base64.StdEncoding.EncodeToString(encryptedSecret)))
		}
	}
	return c.Run("start-config-experiment", args, opts...)
}

// PromoteConfigExperiment promotes the config experiment of pkg.
func (c *Client) PromoteConfigExperiment(pkg string, opts ...Option) (string, error) {
	return c.Run("promote-config-experiment", []string{pkg}, opts...)
}

// StopConfigExperiment stops the config experiment of pkg.
func (c *Client) StopConfigExperiment(pkg string, opts ...Option) (string, error) {
	return c.Run("stop-config-experiment", []string{pkg}, opts...)
}

func (c *Client) secretsPublicKey() (*[32]byte, error) {
	rcStatus, err := c.RemoteConfigStatus()
	if err != nil {
		return nil, fmt.Errorf("error getting remote config status: %w", err)
	}
	publicKey, err := base64.StdEncoding.DecodeString(rcStatus.SecretsPubKey)
	if err != nil {
		return nil, fmt.Errorf("error decoding secrets public key: %w", err)
	}
	if len(publicKey) != 32 {
		return nil, fmt.Errorf("unexpected public key length: got %d, want 32", len(publicKey))
	}
	var pk [32]byte
	copy(pk[:], publicKey)
	return &pk, nil
}
