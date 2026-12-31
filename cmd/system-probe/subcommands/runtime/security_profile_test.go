// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package runtime

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/cmd/system-probe/command"
	secconfig "github.com/DataDog/datadog-agent/pkg/security/config"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestShowSecurityProfileCommand(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"runtime", "security-profile", "show"},
		showSecurityProfile,
		func() {})
}

func TestListSecurityProfilesCommand(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"runtime", "security-profile", "list"},
		listSecurityProfiles,
		func() {})
}

func TestSaveSecurityProfileCommand(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"runtime", "security-profile", "save", "--name", "name", "--tag", "tag"},
		saveSecurityProfile,
		func() {})
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"runtime", "security-profile", "save", "--name", "name"},
		saveSecurityProfile,
		func() {})
}

func TestGenerateEncodingFromSecurityProfileCommand(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"runtime", "security-profile", "generate", "encoding", "--input", "file"},
		generateEncodingFromSecurityProfile,
		func() {})
}

func TestGenerateEncodingFromSecurityProfileWritesToOutputDir(t *testing.T) {
	inputDir := t.TempDir()
	outputDir := t.TempDir()

	src := profile.New(profile.WithWorkloadSelector(cgroupModel.WorkloadSelector{Image: "nginx", Tag: "*"}))
	src.Metadata.Name = "test-profile-encode"
	rawProfile, err := src.Encode(secconfig.Profile)
	require.NoError(t, err)

	inputPath := filepath.Join(inputDir, "test-profile-encode.profile")
	require.NoError(t, os.WriteFile(inputPath, rawProfile.Bytes(), 0o600))

	t.Run("uncompressed json", func(t *testing.T) {
		args := &securityProfileCliParams{
			file:                    inputPath,
			localStorageDirectory:   outputDir,
			localStorageFormats:     []string{"json"},
			localStorageCompression: false,
		}
		require.NoError(t, generateEncodingFromSecurityProfile(nil, nil, nil, args))

		outPath := filepath.Join(outputDir, "test-profile-encode.json")
		data, err := os.ReadFile(outPath)
		require.NoError(t, err)
		assert.True(t, json.Valid(data), "encoded output should be valid JSON")
	})

	t.Run("compressed json", func(t *testing.T) {
		args := &securityProfileCliParams{
			file:                    inputPath,
			localStorageDirectory:   outputDir,
			localStorageFormats:     []string{"json"},
			localStorageCompression: true,
		}
		require.NoError(t, generateEncodingFromSecurityProfile(nil, nil, nil, args))

		outPath := filepath.Join(outputDir, "test-profile-encode.json.gz")
		compressed, err := os.ReadFile(outPath)
		require.NoError(t, err)

		zr, err := gzip.NewReader(bytes.NewReader(compressed))
		require.NoError(t, err)
		defer zr.Close()
		plain, err := io.ReadAll(zr)
		require.NoError(t, err)
		assert.True(t, json.Valid(plain), "decompressed output should be valid JSON")
	})
}
