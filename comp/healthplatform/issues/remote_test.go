// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package issues

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHostScopedIssueID(t *testing.T) {
	require.Equal(t, "prefix:66fb977456191da5", HostScopedIssueID("prefix", "host-a"))
	require.Equal(t, "prefix:cbf29ce484222325", HostScopedIssueID("prefix", ""))
	require.NotEqual(t, HostScopedIssueID("prefix", "host-a"), HostScopedIssueID("prefix", "host-b"))
}

func TestRemoteIssueID(t *testing.T) {
	require.Equal(t, "prefix:remote-system-probe:66fb977456191da5", RemoteIssueID("prefix", "system-probe", "host-a"))
	require.Equal(t, "prefix:remote-system-probe:cbf29ce484222325", RemoteIssueID("prefix", "system-probe", ""))
	require.NotEqual(t, RemoteIssueID("prefix", "system-probe", "host-a"), RemoteIssueID("prefix", "system-probe", "host-b"))
	require.NotEqual(t, RemoteIssueID("prefix", "system-probe", "host-a"), RemoteIssueID("prefix", "process-agent", "host-a"))
	for _, flavor := range []string{"system-probe", "process-agent"} {
		parsed, ok := ParseRemoteIssueID(RemoteIssueID("prefix:scope", flavor, "host-a"))
		require.True(t, ok)
		require.Equal(t, flavor, parsed)
	}
}

func TestParseRemoteIssueID(t *testing.T) {
	for _, tc := range []struct {
		name, id, flavor string
		ok               bool
	}{
		{"valid", "prefix:remote-system-probe:66fb977456191da5", "system-probe", true},
		{"uppercase hex", "prefix:remote-system-probe:66FB977456191DA5", "system-probe", true},
		{"local ID", HostScopedIssueID("prefix", "host-a"), "", false},
		{"empty", "", "", false},
		{"empty flavor", RemoteIssueID("prefix", "", "host-a"), "", false},
		{"short hash", "prefix:remote-system-probe:66fb977456191da", "", false},
		{"long hash", "prefix:remote-system-probe:66fb977456191da50", "", false},
		{"non hex hash", "prefix:remote-system-probe:66fb977456191daz", "", false},
		{"missing hash", "prefix:remote-system-probe:", "", false},
		{"missing separator", "remote-system-probe:66fb977456191da5", "", false},
		{"wrong marker", "prefix:local-system-probe:66fb977456191da5", "", false},
		{"trailing suffix", "prefix:remote-system-probe:66fb977456191da5:extra", "", false},
		{"extra segment", "prefix:remote-system-probe:extra:66fb977456191da5", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flavor, ok := ParseRemoteIssueID(tc.id)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.flavor, flavor)
		})
	}
}
