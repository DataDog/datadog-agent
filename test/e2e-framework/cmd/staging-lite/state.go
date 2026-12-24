// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource/config"
)

const stateFormat = "staging-lite-encrypted-state"
const stateVersion = 1
const stateSaltBytes = 16

type encryptedState struct {
	Format     string `json:"format"`
	Version    int    `json:"version"`
	Salt       []byte `json:"salt"`
	Ciphertext string `json:"ciphertext"`
}

// statePassphrase checks explicit Pulumi settings before the runner secret store.
// An empty passphrase is rejected rather than silently writing unprotected state.
func statePassphrase() (string, error) {
	passphrase, set := os.LookupEnv("PULUMI_CONFIG_PASSPHRASE")
	if !set {
		if path, fromFile := os.LookupEnv("PULUMI_CONFIG_PASSPHRASE_FILE"); fromFile && path != "" {
			data, err := os.ReadFile(path)
			if err != nil {
				return "", fmt.Errorf("reading the Pulumi passphrase file: %w", err)
			}
			passphrase = strings.TrimSpace(string(data))
		} else {
			var err error
			passphrase, err = runner.GetProfile().SecretStore().GetWithDefault(parameters.PulumiPassword, "")
			if err != nil {
				return "", fmt.Errorf("resolving the E2E Pulumi passphrase: %w", err)
			}
		}
	}
	if passphrase == "" {
		return "", errors.New("a non-empty Pulumi passphrase is required: set PULUMI_CONFIG_PASSPHRASE (for example, from your OS credential store), PULUMI_CONFIG_PASSPHRASE_FILE, or E2E_PULUMI_PASSWORD")
	}
	return passphrase, nil
}

// writeState uses Pulumi's passphrase crypter and a fresh salt for each snapshot.
// Only ciphertext is written, including during replacement of a legacy snapshot.
func (c commonFlags) writeState(data []byte) error {
	passphrase, err := statePassphrase()
	if err != nil {
		return err
	}
	salt := make([]byte, stateSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return fmt.Errorf("creating the state salt: %w", err)
	}
	crypter := config.NewSymmetricCrypterFromPassphrase(passphrase, salt)
	ciphertext, err := crypter.EncryptValue(context.Background(), string(data))
	if err != nil {
		return fmt.Errorf("encrypting environment state: %w", err)
	}
	b, err := json.MarshalIndent(encryptedState{Format: stateFormat, Version: stateVersion, Salt: salt, Ciphertext: ciphertext}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.stateDir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(c.stateDir, ".staging-lite-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), c.statePath())
}

// readState decrypts only in memory. Existing plaintext snapshots are atomically
// replaced with encrypted state before they can be used by another command.
func (c commonFlags) readState() ([]byte, error) {
	b, err := os.ReadFile(c.statePath())
	if err != nil {
		return nil, err
	}
	var state encryptedState
	if err := json.Unmarshal(b, &state); err != nil {
		return nil, errors.New("invalid environment state JSON")
	}
	if state.Format == "" && state.Version == 0 && state.Salt == nil && state.Ciphertext == "" {
		var legacy map[string]json.RawMessage
		if err := json.Unmarshal(b, &legacy); err != nil || len(legacy) == 0 {
			return nil, errors.New("invalid legacy environment state")
		}
		_, cluster := legacy["kubernetesCluster"]
		_, fakeintake := legacy["fakeIntake"]
		_, host := legacy["remoteHost"]
		_, profile := legacy["_profile"]
		if !cluster && !fakeintake && !host && !profile {
			return nil, errors.New("invalid legacy environment state")
		}
		if err := c.writeState(b); err != nil {
			return nil, fmt.Errorf("encrypting legacy environment state: %w", err)
		}
		return b, nil
	}
	if state.Format != stateFormat || state.Version != stateVersion || len(state.Salt) != stateSaltBytes || state.Ciphertext == "" {
		return nil, errors.New("invalid or unsupported encrypted environment state")
	}
	passphrase, err := statePassphrase()
	if err != nil {
		return nil, err
	}
	crypter := config.NewSymmetricCrypterFromPassphrase(passphrase, state.Salt)
	plaintext, err := crypter.DecryptValue(context.Background(), state.Ciphertext)
	if err != nil {
		return nil, errors.New("cannot decrypt environment state: check the E2E Pulumi passphrase and state file integrity")
	}
	if !json.Valid([]byte(plaintext)) {
		return nil, errors.New("invalid decrypted environment state JSON")
	}
	return []byte(plaintext), nil
}

// stateMetadata returns saved metadata, treating only a missing file as a new environment.
func (c commonFlags) stateMetadata() (map[string]json.RawMessage, error) {
	data, err := c.readState()
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var state map[string]json.RawMessage
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, errors.New("invalid environment state metadata")
	}
	return state, nil
}
