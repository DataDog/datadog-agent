// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package remoteownership

import (
	"testing"

	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/stretchr/testify/require"
)

func TestLookup(t *testing.T) {
	issue, ok := Lookup(flavor.SystemProbe, gpuenvironment.SystemProbeDataIssueName)
	require.True(t, ok)
	require.Equal(t, RemoteIssue{gpuenvironment.SystemProbeDataIssueName, gpuenvironment.SystemProbeDataIssueID}, issue)
	for _, input := range [][2]string{{flavor.ProcessAgent, issue.IssueName}, {flavor.SystemProbe, "unknown"}, {flavor.SystemProbe, ""}} {
		_, ok := Lookup(input[0], input[1])
		require.False(t, ok)
	}
}

func TestHasIssues(t *testing.T) {
	require.True(t, HasIssues(flavor.SystemProbe))
	require.False(t, HasIssues(flavor.TraceAgent))
}

func TestHostScopedIssueID(t *testing.T) {
	require.Equal(t, "prefix:66fb977456191da5", HostScopedIssueID("prefix", "host-a"))
	require.Equal(t, "prefix:cbf29ce484222325", HostScopedIssueID("prefix", ""))
	require.NotEqual(t, HostScopedIssueID("prefix", "host-a"), HostScopedIssueID("prefix", "host-b"))
}
