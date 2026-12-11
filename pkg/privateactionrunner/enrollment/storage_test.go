// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package enrollment

import (
	"context"
	"crypto/ecdsa"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
)

func TestPersistIdentityToFile_RoundTripsAPIKeyHash(t *testing.T) {
	cfg := coreconfig.NewMockWithOverrides(t, map[string]interface{}{
		"private_action_runner.identity_file_path": filepath.Join(t.TempDir(), "identity.json"),
	})

	privateJwk, _, err := util.GenerateKeys()
	require.NoError(t, err)
	privateKey := privateJwk.Key.(*ecdsa.PrivateKey)

	result := &Result{
		PrivateKey: privateKey,
		URN:        "urn:dd:runner:us1:123:test-runner",
		Hostname:   "my-host",
		APIKeyHash: HashAPIKey("my-api-key"),
	}

	require.NoError(t, persistIdentityToFile(cfg, result))

	identity, err := getIdentityFromFile(cfg)
	require.NoError(t, err)
	require.NotNil(t, identity)
	assert.Equal(t, HashAPIKey("my-api-key"), identity.APIKeyHash)
	assert.Equal(t, "my-host", identity.Hostname)
	assert.Equal(t, result.URN, identity.URN)
}

func TestPersistIdentityToFile_NoAPIKeyHash(t *testing.T) {
	cfg := coreconfig.NewMockWithOverrides(t, map[string]interface{}{
		"private_action_runner.identity_file_path": filepath.Join(t.TempDir(), "identity.json"),
	})

	privateJwk, _, err := util.GenerateKeys()
	require.NoError(t, err)
	privateKey := privateJwk.Key.(*ecdsa.PrivateKey)

	result := &Result{
		PrivateKey: privateKey,
		URN:        "urn:dd:runner:us1:123:test-runner",
		Hostname:   "my-host",
	}

	require.NoError(t, persistIdentityToFile(cfg, result))

	identity, err := getIdentityFromFile(cfg)
	require.NoError(t, err)
	require.NotNil(t, identity)
	assert.Empty(t, identity.APIKeyHash)
}

func TestNewIdentityStorage(t *testing.T) {
	tests := []struct {
		name      string
		flavor    string
		useK8s    bool
		wantStore IdentityStorage
	}{
		{"node agent uses file", flavor.DefaultAgent, false, &fileIdentityStorage{}},
		{"node agent ignores k8s secret setting", flavor.DefaultAgent, true, &fileIdentityStorage{}},
		{"cluster agent without k8s secret uses file", flavor.ClusterAgent, false, &fileIdentityStorage{}},
		{"cluster agent with k8s secret uses secret", flavor.ClusterAgent, true, &k8sIdentityStorage{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flavor.SetTestFlavor(t, tt.flavor)
			cfg := coreconfig.NewMockWithOverrides(t, map[string]interface{}{
				par.IdentityUseK8sSecret: tt.useK8s,
			})

			assert.IsType(t, tt.wantStore, NewIdentityStorage(cfg, nil))
		})
	}
}

func TestFileIdentityStorage_EncryptionKey(t *testing.T) {
	newIdentity := func(t *testing.T) (*fileIdentityStorage, *Result) {
		cfg := coreconfig.NewMockWithOverrides(t, map[string]interface{}{
			"private_action_runner.identity_file_path": filepath.Join(t.TempDir(), "identity.json"),
		})
		privateJwk, _, err := util.GenerateKeys()
		require.NoError(t, err)
		return &fileIdentityStorage{cfg: cfg}, &Result{
			PrivateKey: privateJwk.Key.(*ecdsa.PrivateKey),
			URN:        "urn:dd:runner:us1:123:test-runner",
		}
	}
	ctx := context.Background()

	t.Run("persisting an identity generates a key", func(t *testing.T) {
		storage, result := newIdentity(t)
		require.NoError(t, storage.Persist(ctx, result))
		require.NotNil(t, result.EncryptionKey)

		loaded, err := storage.LoadEncryptionKey(ctx, result.URN)
		require.NoError(t, err)
		require.NotNil(t, loaded)
		assert.Equal(t, result.EncryptionKey.ID(), loaded.ID())
	})

	t.Run("backfill keeps the identity", func(t *testing.T) {
		storage, result := newIdentity(t)
		require.NoError(t, storage.Persist(ctx, result))
		identity, err := storage.Load(ctx)
		require.NoError(t, err)
		identity.EncryptionPrivateKey = ""
		require.NoError(t, writeIdentityFile(GetIdentityFilePath(storage.cfg), identity))

		loaded, err := storage.LoadEncryptionKey(ctx, result.URN)
		require.NoError(t, err)
		assert.Nil(t, loaded, "an identity persisted before the key existed has none")

		key, err := runnerkey.Generate()
		require.NoError(t, err)
		written, err := storage.PersistEncryptionKey(ctx, result.URN, key)
		require.NoError(t, err)
		assert.True(t, written)

		reloaded, err := storage.Load(ctx)
		require.NoError(t, err)
		assert.Equal(t, identity.PrivateKey, reloaded.PrivateKey)
		assert.Equal(t, identity.URN, reloaded.URN)
		loaded, err = storage.LoadEncryptionKey(ctx, result.URN)
		require.NoError(t, err)
		assert.Equal(t, key.ID(), loaded.ID())
	})

	t.Run("a failed backfill keeps the identity", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a directory the test cannot write to")
		}
		storage, result := newIdentity(t)
		require.NoError(t, storage.Persist(ctx, result))
		filePath := GetIdentityFilePath(storage.cfg)
		identity, err := storage.Load(ctx)
		require.NoError(t, err)
		identity.EncryptionPrivateKey = ""
		require.NoError(t, writeIdentityFile(filePath, identity))
		before, err := os.ReadFile(filePath)
		require.NoError(t, err)

		// The lock file exists already, so the failure is the identity write.
		require.NoError(t, os.WriteFile(filePath+".lock", nil, 0o600))
		dir := filepath.Dir(filePath)
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { os.Chmod(dir, 0o700) })
		key, err := runnerkey.Generate()
		require.NoError(t, err)
		_, err = storage.PersistEncryptionKey(ctx, result.URN, key)
		require.Error(t, err)

		after, err := os.ReadFile(filePath)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})

	t.Run("writing the identity leaves no temporary file", func(t *testing.T) {
		storage, result := newIdentity(t)
		require.NoError(t, storage.Persist(ctx, result))
		filePath := GetIdentityFilePath(storage.cfg)
		entries, err := os.ReadDir(filepath.Dir(filePath))
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, filepath.Base(filePath), entries[0].Name())
		if runtime.GOOS != "windows" {
			info, err := os.Stat(filePath)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		}
	})

	t.Run("backfill keeps a key another process added", func(t *testing.T) {
		storage, result := newIdentity(t)
		require.NoError(t, storage.Persist(ctx, result))
		key, err := runnerkey.Generate()
		require.NoError(t, err)
		written, err := storage.PersistEncryptionKey(ctx, result.URN, key)
		require.NoError(t, err)
		assert.False(t, written)

		loaded, err := storage.LoadEncryptionKey(ctx, result.URN)
		require.NoError(t, err)
		assert.Equal(t, result.EncryptionKey.ID(), loaded.ID())
	})

	t.Run("backfill writes through a symlinked identity file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks need extra privileges on Windows")
		}
		_, result := newIdentity(t)
		target := filepath.Join(t.TempDir(), "identity.json")
		link := filepath.Join(t.TempDir(), "identity-link.json")
		require.NoError(t, os.Symlink(target, link))
		cfg := coreconfig.NewMockWithOverrides(t, map[string]interface{}{
			"private_action_runner.identity_file_path": link,
		})
		storage := &fileIdentityStorage{cfg: cfg}
		require.NoError(t, storage.Persist(ctx, result))
		identity, err := storage.Load(ctx)
		require.NoError(t, err)
		identity.EncryptionPrivateKey = ""
		require.NoError(t, writeIdentityFile(link, identity))

		key, err := runnerkey.Generate()
		require.NoError(t, err)
		written, err := storage.PersistEncryptionKey(ctx, result.URN, key)
		require.NoError(t, err)
		assert.True(t, written)

		info, err := os.Lstat(link)
		require.NoError(t, err)
		assert.NotZero(t, info.Mode()&os.ModeSymlink, "the link is kept")
		loaded, err := storage.LoadEncryptionKey(ctx, result.URN)
		require.NoError(t, err)
		assert.Equal(t, key.ID(), loaded.ID())
	})

	t.Run("backfill refuses another identity", func(t *testing.T) {
		storage, result := newIdentity(t)
		require.NoError(t, storage.Persist(ctx, result))
		key, err := runnerkey.Generate()
		require.NoError(t, err)
		_, err = storage.PersistEncryptionKey(ctx, "urn:other", key)
		assert.Error(t, err)
	})
}
