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
