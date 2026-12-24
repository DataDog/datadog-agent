// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const stateTestPassphrase = "test-only-passphrase"
const stateTestJSON = `{"kubernetesCluster":{"kubeConfig":"test-only-private-key"},"fakeIntake":{"url":"http://test-intake:8080"}}`

func TestEncryptedStateRoundTrip(t *testing.T) {
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", stateTestPassphrase)
	c := commonFlags{name: "test", stateDir: filepath.Join(t.TempDir(), "state")}
	require.NoError(t, c.writeState([]byte(stateTestJSON)))
	stored, err := os.ReadFile(c.statePath())
	require.NoError(t, err)
	assert.NotContains(t, string(stored), "test-only-private-key")
	assert.NotContains(t, string(stored), "kubeConfig")
	assert.NotContains(t, string(stored), stateTestPassphrase)
	var envelope encryptedState
	require.NoError(t, json.Unmarshal(stored, &envelope))
	assert.Equal(t, stateFormat, envelope.Format)
	assert.Equal(t, stateVersion, envelope.Version)
	assert.Len(t, envelope.Salt, stateSaltBytes)
	require.NotEmpty(t, envelope.Ciphertext)
	info, err := os.Stat(c.statePath())
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, err = os.Stat(c.stateDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	loaded, err := c.readState()
	require.NoError(t, err)
	assert.JSONEq(t, stateTestJSON, string(loaded))
	url, err := savedFakeintakeURL(c)
	require.NoError(t, err)
	assert.Equal(t, "http://test-intake:8080", url)
	files, err := os.ReadDir(c.stateDir)
	require.NoError(t, err)
	require.Len(t, files, 1, "no decrypted temporary file may remain")
}

func TestPlaintextStateMigratesBeforeUse(t *testing.T) {
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", stateTestPassphrase)
	c := commonFlags{name: "legacy", stateDir: t.TempDir()}
	require.NoError(t, os.WriteFile(c.statePath(), []byte(stateTestJSON), 0o644))
	loaded, err := c.readState()
	require.NoError(t, err)
	assert.JSONEq(t, stateTestJSON, string(loaded))
	stored, err := os.ReadFile(c.statePath())
	require.NoError(t, err)
	assert.NotContains(t, string(stored), "test-only-private-key")
	info, err := os.Stat(c.statePath())
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	loaded, err = c.readState()
	require.NoError(t, err)
	assert.JSONEq(t, stateTestJSON, string(loaded))
}

func TestEncryptedStateRejectsWrongPassphrase(t *testing.T) {
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", stateTestPassphrase)
	c := commonFlags{name: "test", stateDir: t.TempDir()}
	require.NoError(t, c.writeState([]byte(stateTestJSON)))
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", "wrong-test-only-passphrase")
	loaded, err := c.readState()
	require.Error(t, err)
	assert.Nil(t, loaded)
	assert.Contains(t, err.Error(), "cannot decrypt")
	assert.NotContains(t, err.Error(), stateTestPassphrase)
	assert.NotContains(t, err.Error(), "test-only-private-key")
	_, err = savedFakeintakeURL(c)
	assert.Error(t, err, "metadata must not silently disappear after a decryption failure")
}

func TestEncryptedStateRejectsCorruption(t *testing.T) {
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", stateTestPassphrase)
	c := commonFlags{name: "test", stateDir: t.TempDir()}
	require.NoError(t, c.writeState([]byte(stateTestJSON)))
	stored, err := os.ReadFile(c.statePath())
	require.NoError(t, err)
	var envelope encryptedState
	require.NoError(t, json.Unmarshal(stored, &envelope))
	envelope.Ciphertext = "v1:invalid:invalid"
	broken, err := json.Marshal(envelope)
	require.NoError(t, err)
	for _, data := range [][]byte{nil, []byte(`{`), []byte(`{}`), []byte(`null`), []byte(`{"version":2}`), []byte(`{"ciphertext":""}`), broken} {
		require.NoError(t, os.WriteFile(c.statePath(), data, 0o600))
		loaded, err := c.readState()
		assert.Error(t, err)
		assert.Nil(t, loaded)
	}
}

func TestStateNeedsPassphraseBeforeWritingOrMigration(t *testing.T) {
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", "")
	c := commonFlags{name: "test", stateDir: t.TempDir()}
	require.Error(t, c.writeState([]byte(stateTestJSON)))
	_, err := os.Stat(c.statePath())
	assert.True(t, os.IsNotExist(err))
	require.NoError(t, os.WriteFile(c.statePath(), []byte(stateTestJSON), 0o600))
	loaded, err := c.readState()
	require.Error(t, err)
	assert.Nil(t, loaded, "a legacy snapshot cannot be used until encrypted")
	stored, err := os.ReadFile(c.statePath())
	require.NoError(t, err)
	assert.Equal(t, stateTestJSON, string(stored), "a failed migration preserves the original file")
}

func TestStatePassphraseSources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "passphrase")
	require.NoError(t, os.WriteFile(path, []byte("file-test-passphrase\n"), 0o600))
	t.Setenv("PULUMI_CONFIG_PASSPHRASE_FILE", path)
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", "environment-test-passphrase")
	got, err := statePassphrase()
	require.NoError(t, err)
	assert.Equal(t, "environment-test-passphrase", got)
	require.NoError(t, os.Unsetenv("PULUMI_CONFIG_PASSPHRASE"))
	got, err = statePassphrase()
	require.NoError(t, err)
	assert.Equal(t, "file-test-passphrase", got)
	t.Setenv("PULUMI_CONFIG_PASSPHRASE_FILE", filepath.Join(t.TempDir(), "missing"))
	_, err = statePassphrase()
	assert.Error(t, err)
}

func TestMissingStateMetadata(t *testing.T) {
	c := commonFlags{name: "new", stateDir: t.TempDir()}
	url, err := savedFakeintakeURL(c)
	require.NoError(t, err)
	assert.Empty(t, url)
}
