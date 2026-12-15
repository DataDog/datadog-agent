// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sysprobedata

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
)

func TestSystemProbeDataModule(t *testing.T) {
	module := newModule().Module
	require.NotNil(t, module)
	assert.Equal(t, gpuenvironment.SystemProbeDataIssueName, module.IssueName())
	assert.Equal(t, gpuenvironment.SystemProbeDataIssueType, module.IssueType())
	assert.Nil(t, module.BuiltInStartupHealthCheck())
	assert.Nil(t, module.BuiltInPeriodicHealthCheck())

	issue, err := module.BuildIssue(map[string]string{gpuenvironment.SystemProbeSourcesKey: gpuenvironment.SystemProbeSourceEBPF})
	require.NoError(t, err)
	assert.Empty(t, issue.Id)
	assert.Equal(t, gpuenvironment.SystemProbeDataIssueName, issue.IssueName)
	assert.Equal(t, gpuenvironment.SystemProbeDataIssueType, issue.IssueType)
}
