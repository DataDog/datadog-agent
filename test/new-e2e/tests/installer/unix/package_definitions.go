// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package installer contains tests for the datadog installer
package installer

import (
	"encoding/json"
	"maps"
	"os"
	"testing"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/stretchr/testify/require"
)

func pinnedApmInjectVersion() string {
	if version, ok := os.LookupEnv("E2E_APM_INJECT_PACKAGE_VERSION"); ok && version != "" {
		return version
	}
	return "0.75.0-1"
}

func previousApmInjectVersion() string {
	if version, ok := os.LookupEnv("E2E_APM_INJECT_PREVIOUS_PACKAGE_VERSION"); ok && version != "" {
		return version
	}
	return "0.58.0-1"
}

func pinnedApmLibraryPythonVersion() string {
	if version, ok := os.LookupEnv("E2E_APM_LIBRARY_PYTHON_PACKAGE_VERSION"); ok && version != "" {
		return version
	}
	return "4.17.3"
}

func previousApmLibraryPythonVersion() string {
	if version, ok := os.LookupEnv("E2E_APM_LIBRARY_PYTHON_PREVIOUS_PACKAGE_VERSION"); ok && version != "" {
		return version
	}
	return "2.8.5"
}

// InstallerScriptBaseURL returns the host+path prefix (no scheme, no trailing suffix) where
// pipeline-specific install scripts are hosted. Pipeline builds write scripts to
// s3://installtesting.datad0g.com/pipeline-{CI_PIPELINE_ID}/scripts/, commit builds to
// s3://installtesting.datad0g.com/{CI_COMMIT_SHA}/scripts/. Falls back to production when
// neither variable is set.
func InstallerScriptBaseURL() string {
	if pipelineID, ok := os.LookupEnv("E2E_PIPELINE_ID"); ok {
		return "s3.amazonaws.com/installtesting.datad0g.com/pipeline-" + pipelineID
	}
	if commitHash, ok := os.LookupEnv("CI_COMMIT_SHA"); ok {
		return "s3.amazonaws.com/installtesting.datad0g.com/" + commitHash
	}
	return "install.datadoghq.com"
}

// InstallScriptEnv returns the environment variables for the install script
func InstallScriptEnv(arch e2eos.Architecture) map[string]string {
	env := packages.Env()
	maps.Copy(env, packages.PipelineEnv(packages.PipelineID(), arch))
	env["DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_APM_INJECT"] = pinnedApmInjectVersion()
	return env
}

// PipelineAgentVersion returns the version of the pipeline agent
func PipelineAgentVersion(t *testing.T) string {
	ref := "installtesting.datad0g.com/agent-package:pipeline-" + packages.PipelineID()
	p := v1.Platform{
		OS:           "linux",
		Architecture: "amd64",
	}
	raw, err := crane.Manifest(ref, crane.WithPlatform(&p))
	require.NoError(t, err)

	var m v1.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		require.NoError(t, err)
	}
	version, ok := m.Annotations["com.datadoghq.package.version"]
	require.True(t, ok, "com.datadoghq.package.version annotation not found in manifest")
	return version
}
