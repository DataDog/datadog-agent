// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package provisioner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteSnapshotFileRoundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")

	resources := RawResources{
		"remoteHost": []byte(`{"address":"example.com","port":22,"username":"ubuntu"}`),
		"fakeIntake": []byte(`{"host":"intake.internal","scheme":"http","port":80,"url":"http://intake.internal:80"}`),
	}
	meta := map[string]any{
		"source":  "unit-test",
		"_custom": "kept-as-is",
	}
	require.NoError(t, WriteSnapshotFile(path, resources, meta))

	// The snapshot is private: it can carry credentials. Windows has no POSIX
	// file modes (os.Stat reports the read-only bit only), so the permission
	// is asserted on unix alone.
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	}

	readResources, readMeta, err := ReadSnapshotFile(path)
	require.NoError(t, err)
	assert.Equal(t, canonical(t, resources), canonical(t, readResources), "the resources round-trip by value")
	assert.Equal(t, json.RawMessage(`"unit-test"`), readMeta["_source"])
	assert.Equal(t, json.RawMessage(`"kept-as-is"`), readMeta["_custom"])
	assert.NotContains(t, readMeta, "source") // the unprefixed key is not stored twice

	var host struct {
		Address  string `json:"address"`
		Port     int    `json:"port"`
		Username string `json:"username"`
	}
	require.NoError(t, ReadSnapshotResource(path, "remoteHost", &host))
	assert.Equal(t, "example.com", host.Address)
	assert.Equal(t, 22, host.Port)
	assert.Equal(t, "ubuntu", host.Username)

	err = ReadSnapshotResource(path, "missing", &host)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `no "missing" resource`)
}

func TestWriteSnapshotFileRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")

	err := WriteSnapshotFile(path, RawResources{"_meta": []byte(`{}`)}, nil)
	require.ErrorContains(t, err, `must not start with "_"`)

	err = WriteSnapshotFile(path, RawResources{"bad": []byte(`{not json`)}, nil)
	require.ErrorContains(t, err, "not valid JSON")

	// Nothing was written by the rejected calls.
	_, err = os.Stat(path)
	require.True(t, os.IsNotExist(err))
}

func TestWriteSnapshotFileReplacesPermissiveFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"old":{}}`), 0o644))

	require.NoError(t, WriteSnapshotFile(path, RawResources{"new": []byte(`{}`)}, nil))
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	}
}

// canonical compares resources by value: WriteSnapshotFile may re-indent the
// stored payloads (they are valid JSON either way), so byte equality is not
// the contract.
func canonical(t *testing.T, resources RawResources) map[string]any {
	t.Helper()
	out := make(map[string]any, len(resources))
	for k, v := range resources {
		var decoded any
		require.NoError(t, json.Unmarshal(v, &decoded))
		out[k] = decoded
	}
	return out
}

func TestReadSnapshotMeta(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")
	require.NoError(t, WriteSnapshotFile(path, RawResources{"x": []byte(`{}`)}, map[string]any{
		"sshPrivateKeyPath": "/home/user/.ssh/key",
	}))

	var keyPath string
	found, err := ReadSnapshotMeta(path, "_sshPrivateKeyPath", &keyPath)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "/home/user/.ssh/key", keyPath)

	found, err = ReadSnapshotMeta(path, "_absent", &keyPath)
	require.NoError(t, err)
	assert.False(t, found)
}
