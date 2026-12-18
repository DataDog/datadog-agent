// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package installinfo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testInstallID = "0b6c2a1e-6f3c-4c55-9d7e-8a3f8f2f0c11"

func TestReadOrCreateInstallSignatureCreates(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1700000000, 0)

	sig, err := readOrCreateInstallSignature(dir, "manual", now, "0B6C2A1E-6F3C-4C55-9D7E-8A3F8F2F0C11")
	require.NoError(t, err)
	assert.Equal(t, InstallSignature{InstallID: testInstallID, InstallType: "manual", InstallTime: 1700000000}, sig)

	// The file uses the format that the trace-agent reads: install_time is a number.
	data, err := os.ReadFile(filepath.Join(dir, InstallSignatureFileName))
	require.NoError(t, err)
	var file map[string]any
	require.NoError(t, json.Unmarshal(data, &file))
	assert.Equal(t, map[string]any{"install_id": testInstallID, "install_type": "manual", "install_time": float64(1700000000)}, file)

	// A later call reads the same signature, and doesn't create a new one.
	again, err := readOrCreateInstallSignature(dir, "other", time.Unix(1800000000, 0), "11111111-1111-1111-1111-111111111111")
	require.NoError(t, err)
	assert.Equal(t, sig, again)

	// No temporary file stays in the directory.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestReadOrCreateInstallSignatureReadsExisting(t *testing.T) {
	tests := map[string]string{
		// The trace-agent writes install_time as a number.
		"number": `{"install_id":"` + testInstallID + `","install_type":"docker_manual","install_time":1700000000}`,
		// The installers write install_time as a string.
		"string": `{"install_id":"` + testInstallID + `","install_type":"docker_manual","install_time":"1700000000"}`,
	}
	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, InstallSignatureFileName)
			require.NoError(t, os.WriteFile(path, []byte(content), 0644))

			sig, err := ReadOrCreateInstallSignature(dir, "manual")
			require.NoError(t, err)
			assert.Equal(t, InstallSignature{InstallID: testInstallID, InstallType: "docker_manual", InstallTime: 1700000000}, sig)

			// The file is unchanged.
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, content, string(data))
		})
	}
}

func TestReadOrCreateInstallSignatureInvalidFile(t *testing.T) {
	tests := map[string]string{
		"not json":        `not json`,
		"no install_id":   `{"install_type":"manual","install_time":1700000000}`,
		"no install_time": `{"install_id":"` + testInstallID + `","install_type":"manual"}`,
		"bad time":        `{"install_id":"` + testInstallID + `","install_type":"manual","install_time":"yesterday"}`,
	}
	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, InstallSignatureFileName)
			require.NoError(t, os.WriteFile(path, []byte(content), 0644))

			_, err := ReadOrCreateInstallSignature(dir, "manual")
			assert.Error(t, err)

			// The invalid file isn't replaced.
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, content, string(data))
		})
	}
}

func TestReadOrCreateInstallSignatureNoDir(t *testing.T) {
	_, err := ReadOrCreateInstallSignature("", "manual")
	assert.Error(t, err)

	_, err = ReadOrCreateInstallSignature(filepath.Join(t.TempDir(), "missing"), "manual")
	assert.Error(t, err)
}

func TestCreateInstallSignatureExclusive(t *testing.T) {
	// Without hard-link support, the file is created exclusively.
	dir := t.TempDir()
	path := filepath.Join(dir, InstallSignatureFileName)

	created, err := createInstallSignatureExclusive(path, []byte(`{"install_id":"a"}`))
	require.NoError(t, err)
	assert.True(t, created)

	// It never replaces an existing file.
	created, err = createInstallSignatureExclusive(path, []byte(`{"install_id":"b"}`))
	require.NoError(t, err)
	assert.False(t, created)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, `{"install_id":"a"}`, string(data))
}

func TestCreateInstallSignatureDoesNotReplace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, InstallSignatureFileName)
	existing := `{"install_id":"` + testInstallID + `","install_type":"manual","install_time":1700000000}`
	require.NoError(t, os.WriteFile(path, []byte(existing), 0644))

	created, err := createInstallSignature(path, InstallSignature{InstallID: "other", InstallType: "manual", InstallTime: 1})
	require.NoError(t, err)
	assert.False(t, created)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, existing, string(data))
}
