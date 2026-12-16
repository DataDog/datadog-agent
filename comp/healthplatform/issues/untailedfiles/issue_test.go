// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package untailedfiles

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fullContext(t *testing.T) map[string]string {
	t.Helper()
	sources, err := json.Marshal([]sourceFiles{
		{Source: "nginx", Service: "web", Path: "/var/log/nginx/*.log", Matched: 320, Untailed: 300},
		{Source: "redis", Service: "cache", Path: "/var/log/redis/*.log", Matched: 60, Untailed: 40},
	})
	require.NoError(t, err)
	return map[string]string{
		contextKeyLimit:          "500",
		contextKeyTailed:         "500",
		contextKeyUntailed:       "340",
		contextKeySourceCount:    "2",
		contextKeySourcesOmitted: "0",
		contextKeyLastSeenAt:     "2026-11-12T10:00:00Z",
		contextKeySources:        string(sources),
	}
}

func assertCommon(t *testing.T, issue *healthplatform.Issue) {
	t.Helper()
	assert.Empty(t, issue.Id, "the runner sets Id, never the template")
	assert.Equal(t, IssueName, issue.IssueName)
	assert.Equal(t, IssueType, issue.IssueType)
	assert.Equal(t, "logs_pipeline", issue.Category)
	assert.Equal(t, "logs-agent", issue.Location)
	assert.Equal(t, "logs", issue.Source)
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, issue.Severity)
	assert.NotContains(t, issue.Description, "\n")
	require.NotNil(t, issue.Remediation)
	assert.Equal(t, remediationSummary, issue.Remediation.Summary)
	require.NotEmpty(t, issue.Remediation.Steps)
	for i, s := range issue.Remediation.Steps {
		assert.Equal(t, int32(i+1), s.Order)
	}
	assert.Contains(t, issue.Remediation.Steps[0].Text, "Agent `status` command (`sudo datadog-agent status` on Linux)")

	require.NotNil(t, issue.Extra)
	fields := issue.Extra.GetFields()
	for _, key := range []string{contextKeyLimit, contextKeyTailed, contextKeyUntailed, contextKeySourceCount,
		contextKeySourcesOmitted, contextKeyLastSeenAt, contextKeySources, "impact"} {
		assert.Contains(t, fields, key)
	}
}

func TestBuildIssue_FullContext(t *testing.T) {
	issue, err := UntailedFilesIssue{}.BuildIssue(fullContext(t))
	require.NoError(t, err)
	assertCommon(t, issue)

	assert.Equal(t, "Not tailing 340 of 840 matching log files: logs_config.open_files_limit (500) reached", issue.Title)
	require.Len(t, issue.Remediation.Steps, 5)
	assert.Contains(t, issue.Description, "at most 500 log files at once")
	assert.Contains(t, issue.Description, "340 files from 2 sources got no tailer")
	assert.Contains(t, issue.Description, "Most affected: nginx/web (/var/log/nginx/*.log) 300 of 320 files not tailed, redis/cache")
	assert.Contains(t, issue.Remediation.Steps[1].Text, "from 500 to at least 840", "840 is within overMatchFactor of the limit")
	assert.Equal(t, narrowStep, issue.Remediation.Steps[2].Text)
	assert.Equal(t, "Run the Agent `status` command again. In the Logs Agent section, confirm each wildcard source shows `N files tailed out of N files matching` with both numbers equal, and that the warning `The limit on the maximum number of files in use (N) has been reached` is gone. This issue clears within an hour after the limit was last reached.", issue.Remediation.Steps[4].Text)

	sources := issue.Extra.GetFields()[contextKeySources].GetListValue().GetValues()
	require.Len(t, sources, 2)
	assert.Equal(t, "nginx/web /var/log/nginx/*.log: 300 of 320 files untailed", sources[0].GetStringValue(),
		"a string, not an object: Fleet drops lists of objects")
	assert.Equal(t, "Not collecting logs from 340 of 840 matching files, mostly nginx/web (/var/log/nginx/*.log): logs_config.open_files_limit was reached.",
		issue.Extra.GetFields()["impact"].GetStringValue())
	assert.Equal(t, float64(500), issue.Extra.GetFields()[contextKeyLimit].GetNumberValue())
}

func TestBuildIssue_FarMoreMatchesThanLimitNarrowsFirst(t *testing.T) {
	ctx := fullContext(t)
	ctx[contextKeyLimit] = "100"
	ctx[contextKeyTailed] = "100"
	ctx[contextKeyUntailed] = "4900" // an archive directory: 5000 matches, 50x the limit

	issue, err := UntailedFilesIssue{}.BuildIssue(ctx)
	require.NoError(t, err)
	assertCommon(t, issue)
	assert.Equal(t, narrowStep, issue.Remediation.Steps[1].Text, "narrowing comes before raising the limit")
	assert.Contains(t, issue.Remediation.Steps[2].Text, "from 100 to the number of files you need to tail")
	for _, s := range issue.Remediation.Steps {
		assert.NotContains(t, s.Text, "5000", "no limit figure covering every match")
	}
}

func TestBuildIssue_OmittedSources(t *testing.T) {
	ctx := fullContext(t)
	ctx[contextKeySourceCount] = "14"
	ctx[contextKeySourcesOmitted] = "12"

	issue, err := UntailedFilesIssue{}.BuildIssue(ctx)
	require.NoError(t, err)
	assert.Contains(t, issue.Description, "and 12 other sources.")
	assert.Contains(t, issue.Description, "from 14 sources")
}

func TestBuildIssue_SanitizesNames(t *testing.T) {
	ctx := fullContext(t)
	sources, _ := json.Marshal([]sourceFiles{{Source: "ngi\nnx", Service: "web", Path: "/var/log/\r" + strings.Repeat("a", 400), Matched: 2, Untailed: 1}})
	ctx[contextKeySources] = string(sources)

	issue, err := UntailedFilesIssue{}.BuildIssue(ctx)
	require.NoError(t, err)
	assert.NotContains(t, issue.Description, "\n")
	assert.NotContains(t, issue.Description, "\r")
	assert.Contains(t, issue.Description, "nginx/web")
	assert.Contains(t, issue.Description, "...")
}

// Unreachable today: the check reports nothing without a recorded hit, and the
// context is never stored or replayed. A future empty or malformed context still
// renders rather than failing.
func TestBuildIssue_UnreachableEmptyOrMalformedContextStillRenders(t *testing.T) {
	for name, ctx := range map[string]map[string]string{
		"nil":       nil,
		"empty":     {},
		"malformed": {contextKeySources: "{not json", contextKeyLimit: "x"},
	} {
		t.Run(name, func(t *testing.T) {
			issue, err := UntailedFilesIssue{}.BuildIssue(ctx)
			require.NoError(t, err)
			assertCommon(t, issue)
			assert.Equal(t, "Not tailing any of 0 matching log files: logs_config.open_files_limit is 0", issue.Title)
			assert.NotContains(t, issue.Description, "Most affected")
			assert.Contains(t, issue.Remediation.Steps[1].Text, "the number of files you need to tail")
			assert.Equal(t, "unknown", issue.Extra.GetFields()[contextKeyLastSeenAt].GetStringValue())
		})
	}
}

// open_files_limit: 0 tails nothing (it does not mean unlimited). The issue says
// so, asks for a real limit, and drops the steps that cannot help when nothing
// is tailed. It stays a Warning.
func TestBuildIssue_ZeroLimitTailsNothing(t *testing.T) {
	ctx := fullContext(t)
	ctx[contextKeyLimit] = "0"
	ctx[contextKeyTailed] = "0"
	ctx[contextKeyUntailed] = "40"

	issue, err := UntailedFilesIssue{}.BuildIssue(ctx)
	require.NoError(t, err)
	assertCommon(t, issue)
	assert.Equal(t, "Not tailing any of 40 matching log files: logs_config.open_files_limit is 0", issue.Title)
	assert.True(t, strings.HasPrefix(issue.Description, "logs_config.open_files_limit is 0, so the Agent tails no log files: 40 files from 2 sources match"), issue.Description)
	assert.Contains(t, issue.Description, "A limit of 0 does not mean unlimited.")
	assert.NotContains(t, issue.Description, "slot frees up")
	assert.Equal(t, "logs_config.open_files_limit is 0, so no log files are tailed: not collecting logs from any of 40 matching files.",
		issue.Extra.GetFields()["impact"].GetStringValue())
	assert.Equal(t, float64(0), issue.Extra.GetFields()[contextKeyLimit].GetNumberValue(), "the catalog branches on open_files_limit <= 0")
	require.Len(t, issue.Remediation.Steps, 3)
	assert.Equal(t, "Run the Agent `status` command again. In the Logs Agent section, confirm each wildcard source shows `N files tailed out of N files matching` with both numbers equal, and that the warning `The limit on the maximum number of files in use (N) has been reached` is gone. This issue clears within an hour after the Agent last found files it could not tail.", issue.Remediation.Steps[2].Text)
	assert.True(t, strings.HasPrefix(issue.Remediation.Steps[1].Text, "Set `logs_config.open_files_limit` (DD_LOGS_CONFIG_OPEN_FILES_LIMIT) to at least 40, or remove it to use the default (500, or 200 on macOS)."))
	for _, s := range issue.Remediation.Steps {
		assert.NotContains(t, s.Text, "by_modification_time")
	}
}
