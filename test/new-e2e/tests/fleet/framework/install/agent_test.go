// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package install

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStablePackageVersionPin(t *testing.T) {
	t.Setenv("E2E_PIPELINE_ID", "12345")
	params, err := resolveParams(WithStablePackageVersion("v7.86.3-2"))
	require.NoError(t, err)
	require.False(t, params.pipelinePackages(), "a pipeline ID must not override a historical stable source")
	require.Equal(t, map[string]string{
		"DD_AGENT_MAJOR_VERSION":                         "7",
		"DD_AGENT_MINOR_VERSION":                         "86.3-2",
		"DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT": "7.86.3-2",
	}, params.pinnedStableEnvironment())
	require.Equal(t, "https://s3.amazonaws.com/dd-agent/datadog-installer-7.86.3-2-x86_64.exe", params.stableInstallerURL())
}

func TestStablePackageVersionRejectsInvalid(t *testing.T) {
	_, err := resolveParams(WithStablePackageVersion("latest"))
	require.ErrorContains(t, err, "invalid stable package version")
}

func TestStablePackageVersionRejectsStagingConflict(t *testing.T) {
	for _, options := range [][]Option{
		{WithStablePackageVersion("7.86.3-1"), WithStagingPackages("7.87.0~rc.1")},
		{WithStagingPackages("7.87.0~rc.1"), WithStablePackageVersion("7.86.3-1")},
	} {
		_, err := resolveParams(options...)
		require.ErrorContains(t, err, "cannot be combined with staging packages")
	}
}

func TestStablePackageVersionDoesNotChangeDefaults(t *testing.T) {
	params, err := resolveParams(WithStablePackages())
	require.NoError(t, err)
	require.Nil(t, params.pinnedStableEnvironment())

	t.Setenv("E2E_PIPELINE_ID", "12345")
	params, err = resolveParams()
	require.NoError(t, err)
	require.True(t, params.pipelinePackages())
	require.Nil(t, params.pinnedStableEnvironment())
}
