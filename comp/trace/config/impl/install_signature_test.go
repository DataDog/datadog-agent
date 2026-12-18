// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package configimpl

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	traceconfig "github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/util/installinfo"
)

func TestInferInstallTypeFromEnvironment(t *testing.T) {
	t.Run("Non-dockerized agent", func(t *testing.T) {
		assert.Equal(t, defaultInstallType, inferInstallTypeFromEnvironment())
	})

	t.Run("Dockerized manual instrumentation", func(t *testing.T) {
		t.Setenv("DOCKER_DD_AGENT", "true")
		assert.Equal(t, defaultDockerInstallType, inferInstallTypeFromEnvironment())
	})

	t.Run("Dockerized single-step instrumentation", func(t *testing.T) {
		t.Setenv("DOCKER_DD_AGENT", "true")
		t.Setenv("DD_APM_ENABLED", "true")
		assert.Equal(t, dockerSingleStepInstallType, inferInstallTypeFromEnvironment())
	})

	t.Run("Non-standard environment variable values", func(t *testing.T) {
		t.Setenv("DOCKER_DD_AGENT", "yes")
		t.Setenv("DD_APM_ENABLED", "sure")
		assert.Equal(t, dockerSingleStepInstallType, inferInstallTypeFromEnvironment())
	})
}

func TestApplyOrCreateInstallSignature(t *testing.T) {
	t.Run("creates the file", func(t *testing.T) {
		dir := t.TempDir()
		c := &traceconfig.AgentConfig{ConfigPath: filepath.Join(dir, "datadog.yaml")}

		applyOrCreateInstallSignature(c)

		require.True(t, c.InstallSignature.Found)
		assert.Len(t, c.InstallSignature.InstallID, 36)
		assert.Equal(t, defaultInstallType, c.InstallSignature.InstallType)
		// The core Agent reads the same signature.
		sig, err := installinfo.ReadOrCreateInstallSignature(dir, "other")
		require.NoError(t, err)
		assert.Equal(t, c.InstallSignature.InstallID, sig.InstallID)
		assert.Equal(t, c.InstallSignature.InstallTime, sig.InstallTime)
	})

	t.Run("reads an installer file without replacing it", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, installinfo.InstallSignatureFileName)
		// The installers write install_time as a string.
		content := `{"install_id":"0b6c2a1e-6f3c-4c55-9d7e-8a3f8f2f0c11","install_type":"manual_update_via_apt","install_time":"1700000000"}`
		require.NoError(t, os.WriteFile(path, []byte(content), 0644))
		c := &traceconfig.AgentConfig{ConfigPath: filepath.Join(dir, "datadog.yaml")}

		applyOrCreateInstallSignature(c)

		assert.Equal(t, traceconfig.InstallSignatureConfig{
			Found:       true,
			InstallID:   "0b6c2a1e-6f3c-4c55-9d7e-8a3f8f2f0c11",
			InstallType: "manual_update_via_apt",
			InstallTime: 1700000000,
		}, c.InstallSignature)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, content, string(data))
	})

	t.Run("keeps a configured signature", func(t *testing.T) {
		dir := t.TempDir()
		c := &traceconfig.AgentConfig{ConfigPath: filepath.Join(dir, "datadog.yaml")}
		c.InstallSignature = traceconfig.InstallSignatureConfig{Found: true, InstallID: "configured"}

		applyOrCreateInstallSignature(c)

		assert.Equal(t, "configured", c.InstallSignature.InstallID)
		assert.NoFileExists(t, filepath.Join(dir, installinfo.InstallSignatureFileName))
	})
}
