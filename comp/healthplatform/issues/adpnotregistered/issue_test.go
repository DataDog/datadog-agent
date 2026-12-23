// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package adpnotregistered

import (
	"strings"
	"testing"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssueTypeMatchesName(t *testing.T) {
	assert.Equal(t, strings.ReplaceAll(strings.ToLower(IssueName), " ", "_"), IssueType)
}

func TestInstanceIssueID_StablePerHost(t *testing.T) {
	assert.Equal(t, InstanceIssueID("host-a"), InstanceIssueID("host-a"))
	assert.NotEqual(t, InstanceIssueID("host-a"), InstanceIssueID("host-b"))
	assert.True(t, strings.HasPrefix(InstanceIssueID("host-a"), IssueID+":"))
}

func TestBuildIssue(t *testing.T) {
	tests := []struct {
		name          string
		context       map[string]string
		expectedHost  string
		expectedGrace string
	}{
		{
			name:          "full context",
			context:       map[string]string{ContextKeyHostname: "my-host", ContextKeyGracePeriod: "5m0s"},
			expectedHost:  "my-host",
			expectedGrace: "5m0s",
		},
		{
			name:          "empty context",
			context:       map[string]string{},
			expectedHost:  "unknown",
			expectedGrace: "unknown",
		},
		{
			name:          "nil context",
			context:       nil,
			expectedHost:  "unknown",
			expectedGrace: "unknown",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issue, err := BuildIssue(tt.context)
			require.NoError(t, err)

			assert.Empty(t, issue.Id)
			assert.Equal(t, IssueName, issue.IssueName)
			assert.Equal(t, IssueType, issue.IssueType)
			assert.Equal(t, "Agent Data Plane is not running next to the Agent on "+tt.expectedHost, issue.Title)
			assert.Contains(t, issue.Description, "has not registered with the core Agent for "+tt.expectedGrace)
			assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, issue.Severity)
			assert.NotEmpty(t, issue.Category)
			assert.NotEmpty(t, issue.Location)
			assert.NotEmpty(t, issue.Source)
			assert.Contains(t, issue.Tags, "agent-data-plane")
			assert.Contains(t, issue.Tags, "dogstatsd")

			require.NotNil(t, issue.Remediation)
			assert.Contains(t, issue.Remediation.Summary, "data_plane.enabled: false")
			require.Len(t, issue.Remediation.Steps, 5)
			for i, step := range issue.Remediation.Steps {
				assert.Equal(t, int32(i+1), step.Order)
			}
			assert.Contains(t, issue.Remediation.Steps[4].Text, "temporary")

			require.NotNil(t, issue.Extra)
			fields := issue.Extra.GetFields()
			assert.Equal(t, tt.expectedHost, fields[ContextKeyHostname].GetStringValue())
			assert.Equal(t, tt.expectedGrace, fields[ContextKeyGracePeriod].GetStringValue())
			assert.NotEmpty(t, fields["impact"].GetStringValue())
		})
	}
}
