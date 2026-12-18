// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package mock offers a mock for the secrets Component allowing testing of secrets resolution.
package mock

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	"github.com/DataDog/datadog-agent/comp/core/secrets/utils"
	"github.com/DataDog/datadog-agent/pkg/util/secret"
)

// Mock is a mock of the secret Component useful for testing
type Mock struct {
	secretsCache          map[string]string
	callbacks             []secrets.SecretChangeCallback
	refreshHook           func() bool
	refreshNowHook        func() (string, error)
	isValueFromSecretHook func(string) bool
	isValueFromSecretSet  map[string]struct{}
	paths                 []string
	handles               []string
}

var _ secrets.Component = (*Mock)(nil)

// New returns a MockResolver
func New(_ testing.TB) *Mock {
	return &Mock{}
}

// SetSecrets set the map of handle to secrets value for the mock
func (m *Mock) SetSecrets(secrets map[string]string) {
	m.secretsCache = secrets
}

// Configure is a noop for the mock
func (m *Mock) Configure(_ secrets.ConfigParams) {}

// Resolve resolves the secrets in the given yaml data by replacing secrets handles by their corresponding secret value
// from the data receive by `SetSecrets` method
func (m *Mock) Resolve(data []byte, origin string, _ string, _ string, notify bool) ([]byte, error) {
	var config interface{}
	err := yaml.Unmarshal(data, &config)
	if err != nil {
		return nil, fmt.Errorf("could not Unmarshal config: %s", err)
	}

	unknownSecrets := []string{}
	w := &utils.Walker{
		Resolver: func(path []string, value string) (string, error) {
			if ok, handle := secret.ParseEnc(value); ok {
				if secretValue, ok := m.secretsCache[handle]; ok {
					// notify subscriptions
					if notify {
						for _, sub := range m.callbacks {
							sub(handle, origin, path, secretValue, secretValue)
						}
					}
					return secretValue, nil
				}
				unknownSecrets = append(unknownSecrets, handle)
			}
			return value, nil
		},
	}

	if err := w.Walk(&config); err != nil {
		return nil, err
	}

	if len(unknownSecrets) > 0 {
		return nil, fmt.Errorf("unknown secrets found: %s", strings.Join(unknownSecrets, ", "))
	}

	finalConfig, err := yaml.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("could not Marshal config after replacing encrypted secrets: %s", err)
	}
	return finalConfig, nil

}

// SubscribeToChanges registers a callback to be invoked whenever secrets are resolved or refreshed
func (m *Mock) SubscribeToChanges(callback secrets.SecretChangeCallback) {
	m.callbacks = append(m.callbacks, callback)
}

// SetRefreshHook sets a hook function that will be called when Refresh is invoked
func (m *Mock) SetRefreshHook(hook func() bool) {
	m.refreshHook = hook
}

// SetRefreshNowHook sets a hook function that will be called when RefreshNow is invoked
func (m *Mock) SetRefreshNowHook(hook func() (string, error)) {
	m.refreshNowHook = hook
}

// Refresh schedules an asynchronous secret refresh
func (m *Mock) Refresh() bool {
	if m.refreshHook != nil {
		return m.refreshHook()
	}
	return false
}

// RefreshNow performs an immediate blocking secret refresh
func (m *Mock) RefreshNow() (string, error) {
	if m.refreshNowHook != nil {
		return m.refreshNowHook()
	}
	return "", nil
}

// SetIsValueFromSecretHook sets a hook function that will be called when IsValueFromSecret is invoked
func (m *Mock) SetIsValueFromSecretHook(hook func(string) bool) {
	m.isValueFromSecretHook = hook
}

// SetSecretOriginatedValues sets a predefined set of values that IsValueFromSecret will recognize
func (m *Mock) SetSecretOriginatedValues(values []string) {
	m.isValueFromSecretSet = make(map[string]struct{}, len(values))
	for _, v := range values {
		m.isValueFromSecretSet[v] = struct{}{}
	}
}

// IsValueFromSecret returns true if the given value was ever resolved from a secret handle
func (m *Mock) IsValueFromSecret(value string) bool {
	if m.isValueFromSecretHook != nil {
		return m.isValueFromSecretHook(value)
	}
	if m.isValueFromSecretSet != nil {
		_, ok := m.isValueFromSecretSet[value]
		return ok
	}
	return false
}

// RemoveOrigin is a no-op
func (m *Mock) RemoveOrigin(_ string) {}

// SetOriginName is a no-op
func (m *Mock) SetOriginName(_ string, _ string) {}

// SetPathsAndHandles sets the values returned by GetPathsAndHandles
func (m *Mock) SetPathsAndHandles(paths []string, handles []string) {
	m.paths = paths
	m.handles = handles
}

// GetPathsAndHandles returns the values set by SetPathsAndHandles
func (m *Mock) GetPathsAndHandles() ([]string, []string) {
	return m.paths, m.handles
}

// GetHashValues returns the SHA-256 hash of the values set by SetSecrets for the given handles
func (m *Mock) GetHashValues(handles []string) map[string]string {
	hashes := make(map[string]string, len(handles))
	for _, handle := range handles {
		if value, ok := m.secretsCache[handle]; ok {
			sum := sha256.Sum256([]byte(value))
			hashes[handle] = hex.EncodeToString(sum[:])
		}
	}
	return hashes
}
