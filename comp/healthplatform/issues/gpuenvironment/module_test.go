// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gpuenvironment

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSystemProbeDataModule(t *testing.T) {
	module := newModule().Module
	require.NotNil(t, module)
	assert.Equal(t, SystemProbeDataIssueName, module.IssueName())
	assert.Equal(t, SystemProbeDataIssueType, module.IssueType())
	assert.Nil(t, module.BuiltInStartupHealthCheck())
	assert.Nil(t, module.BuiltInPeriodicHealthCheck())

	issue, err := module.BuildIssue(map[string]string{SystemProbeSourcesKey: SystemProbeSourceEBPF})
	require.NoError(t, err)
	assert.Empty(t, issue.Id)
	assert.Equal(t, SystemProbeDataIssueName, issue.IssueName)
	assert.Equal(t, SystemProbeDataIssueType, issue.IssueType)
}
