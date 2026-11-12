// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package logsdropped

import (
	"strings"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logsmetrics "github.com/DataDog/datadog-agent/comp/logs-library/metrics"
)

var lastDrop = time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)

// authOutage is the common case: a rejected API key loses everything the main
// endpoint was sent.
func authOutage() facts {
	return facts{
		MainLogs:    12400,
		MainBytes:   38 << 20,
		Processed:   12400,
		StartedAt:   lastDrop.Add(-2 * time.Hour),
		SourceCount: 2,
		TopSources:  []sourceLoss{{"nginx", "web", 12000}, {"redis", "cache", 400}},
		Reasons:     []logsmetrics.DropReason{logsmetrics.DropReasonAuth},
		TopReason:   logsmetrics.DropReasonAuth,
		Endpoints:   map[logsmetrics.DropReason][]string{logsmetrics.DropReasonAuth: {intake}},
		LastDropAt:  lastDrop,

		MainByReason: map[logsmetrics.DropReason]int64{logsmetrics.DropReasonAuth: 12400},
	}
}

func build(t *testing.T, f facts) *healthplatform.Issue {
	t.Helper()
	issue, err := LogsDroppedIssue{}.BuildIssue(f.context())
	require.NoError(t, err)
	assertCommon(t, issue)
	return issue
}

func stepTexts(issue *healthplatform.Issue) []string {
	texts := make([]string, 0, len(issue.Remediation.Steps))
	for _, s := range issue.Remediation.Steps {
		texts = append(texts, s.Text)
	}
	return texts
}

func assertCommon(t *testing.T, issue *healthplatform.Issue) {
	t.Helper()
	assert.Empty(t, issue.Id, "the runner sets Id, never the template")
	assert.Equal(t, IssueName, issue.IssueName)
	assert.Equal(t, IssueType, issue.IssueType)
	assert.Equal(t, "logs_pipeline", issue.Category)
	assert.Equal(t, "logs-agent", issue.Location)
	assert.Equal(t, "logs", issue.Source)
	assert.NotContains(t, issue.Description, "\n", "agent diagnose prints Description verbatim on one line")
	require.NotNil(t, issue.Remediation)
	assert.Equal(t, remediationSummary, issue.Remediation.Summary)
	for i, s := range issue.Remediation.Steps {
		assert.Equal(t, int32(i+1), s.Order, "steps must stay contiguous and 1-indexed")
		if strings.Contains(s.Text, "sudo ") {
			assert.Contains(t, s.Text, "on Linux", "the issue fires on every OS: a sudo command is only the Linux example")
		}
	}
	assert.Equal(t, firstStep, issue.Remediation.Steps[0].Text)

	// Fleet drops lists of objects, so Extra holds only scalars and string lists.
	require.NotNil(t, issue.Extra)
	for key, v := range issue.Extra.GetFields() {
		if list := v.GetListValue(); list != nil {
			for _, item := range list.GetValues() {
				assert.NotNil(t, item.GetKind(), key)
				assert.Nil(t, item.GetStructValue(), "%s must be a list of strings", key)
			}
		}
	}
	assert.NotEmpty(t, issue.Extra.GetFields()["impact"].GetStringValue())
}

func TestBuildIssue_MainEndpointAuthRejection(t *testing.T) {
	issue := build(t, authOutage())

	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, issue.Severity)
	assert.Equal(t, "Dropped 12,400 logs (40 MB) from 2 sources", issue.Title)
	assert.Contains(t, issue.Description, "Since 2026-11-12 08:00 UTC, logs from 2 sources were read by the Agent but never delivered because the intake rejected the API key")
	assert.Contains(t, issue.Description, "Most affected: nginx/web: 12,000, redis/cache: 400.")
	assert.Contains(t, issue.Description, "lost 100% of the 12,400 logs the Agent processed since then")
	assert.Equal(t, "Lost 12,400 logs from nginx/web and redis/cache: the intake rejected the API key, or the Agent had none (HTTP 401/403).",
		issue.Extra.GetFields()["impact"].GetStringValue())
	assert.Contains(t, issue.Tags, "auth")

	steps := stepTexts(issue)
	require.Len(t, steps, 4, "status, log search, one per reason, recheck")
	assert.Contains(t, steps[2], "The intake ("+intake+") rejected the API key", "the step names the real endpoint")
	assert.Contains(t, steps[2], "`logs_config.api_key` (DD_LOGS_CONFIG_API_KEY)", "it overrides api_key for logs")
	assert.Equal(t, lastStep, steps[3])
}

func TestBuildIssue_CopiesOnlyIsMedium(t *testing.T) {
	f := facts{
		CopyLogs:    10,
		CopyBytes:   1000,
		Processed:   1000,
		SourceCount: 1,
		TopSources:  []sourceLoss{{"nginx", "web", 10}},
		Reasons:     []logsmetrics.DropReason{logsmetrics.DropReasonBufferFull},
		TopReason:   logsmetrics.DropReasonBufferFull,
		Endpoints:   map[logsmetrics.DropReason][]string{logsmetrics.DropReasonBufferFull: {"intake.eu"}},
	}
	issue := build(t, f)

	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, issue.Severity)
	assert.Equal(t, `Dropped 10 log copies (1.0 kB) from source "nginx" (service "web")`, issue.Title)
	assert.Contains(t, issue.Description, "only copies bound for other endpoints were lost")
	assert.True(t, strings.HasSuffix(issue.Extra.GetFields()["impact"].GetStringValue(), "The main endpoint was not affected."))
}

func TestBuildIssue_DroppedBeforeSendingNamesNoEndpoint(t *testing.T) {
	f := authOutage()
	f.Reasons = []logsmetrics.DropReason{logsmetrics.DropReasonTooLarge}
	f.TopReason = logsmetrics.DropReasonTooLarge
	f.Endpoints = nil
	issue := build(t, f)

	assert.Contains(t, stepTexts(issue)[2], "Payloads were too large for the intake, or")
}

// Every reason has a phrase and its own step, and a step per reason seen.
func TestBuildIssue_EveryReasonHasPhraseAndStep(t *testing.T) {
	f := authOutage()
	f.Reasons = reasonOrder
	issue := build(t, f)

	steps := stepTexts(issue)
	require.Len(t, steps, len(reasonOrder)+3)
	seen := map[string]bool{}
	for i, r := range reasonOrder {
		assert.NotEmpty(t, reasonPhrases[r], r)
		assert.False(t, seen[steps[i+2]], "%s duplicates another reason's step", r)
		seen[steps[i+2]] = true
		assert.Contains(t, issue.Tags, string(r))
	}
}

// drop is one reason's loss at the main endpoint or at an additional one.
type drop struct {
	reason logsmetrics.DropReason
	main   bool
	logs   int64
}

// lossFacts builds the facts the check would hand over for these drops.
func lossFacts(processed int64, drops ...drop) facts {
	f := facts{Processed: processed, SourceCount: 1, MainByReason: map[logsmetrics.DropReason]int64{}}
	for _, d := range drops {
		if d.main {
			f.MainLogs += d.logs
			f.MainByReason[d.reason] += d.logs
		} else {
			f.CopyLogs += d.logs
		}
		f.Reasons = append(f.Reasons, d.reason)
	}
	f.TopSources = []sourceLoss{{"nginx", "web", f.MainLogs + f.CopyLogs}}
	f.TopReason = drops[0].reason
	return f
}

func TestBuildIssue_SeverityByReason(t *testing.T) {
	const (
		high   = healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH
		medium = healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM
	)
	// Broken at the main endpoint, from one log in a million; Warning anywhere else.
	want := map[logsmetrics.DropReason]healthplatform.IssueSeverity{
		logsmetrics.DropReasonAuth:         high,
		logsmetrics.DropReasonTooLarge:     high,
		logsmetrics.DropReasonMalformed:    high,
		logsmetrics.DropReasonBufferFull:   medium,
		logsmetrics.DropReasonSendFailed:   medium,
		logsmetrics.DropReasonEncodeFailed: medium,
	}
	require.Len(t, want, len(reasonOrder), "every reason has a severity case")
	for _, r := range reasonOrder {
		t.Run(string(r)+" main", func(t *testing.T) {
			assert.Equal(t, want[r], build(t, lossFacts(1_000_000, drop{r, true, 1})).Severity)
		})
		t.Run(string(r)+" main, all logs", func(t *testing.T) {
			assert.Equal(t, want[r], build(t, lossFacts(1000, drop{r, true, 1000})).Severity, "volume never changes severity")
		})
		t.Run(string(r)+" main, processed unknown", func(t *testing.T) {
			assert.Equal(t, want[r], build(t, lossFacts(0, drop{r, true, 1})).Severity)
		})
		t.Run(string(r)+" additional", func(t *testing.T) {
			assert.Equal(t, medium, build(t, lossFacts(1000, drop{r, false, 1000})).Severity)
		})
	}

	for name, tc := range map[string]struct {
		drops []drop
		want  healthplatform.IssueSeverity
	}{
		"auth wins over congestion":    {[]drop{{logsmetrics.DropReasonBufferFull, true, 990}, {logsmetrics.DropReasonAuth, true, 1}}, high},
		"one bad request wins":         {[]drop{{logsmetrics.DropReasonEncodeFailed, true, 500}, {logsmetrics.DropReasonMalformed, true, 1}}, high},
		"warnings only stay a warning": {[]drop{{logsmetrics.DropReasonBufferFull, true, 500}, {logsmetrics.DropReasonSendFailed, true, 400}, {logsmetrics.DropReasonEncodeFailed, true, 100}}, medium},
		"broken reason on a copy only": {[]drop{{logsmetrics.DropReasonBufferFull, true, 500}, {logsmetrics.DropReasonAuth, false, 500}}, medium},
	} {
		t.Run("mixed: "+name, func(t *testing.T) {
			assert.Equal(t, tc.want, build(t, lossFacts(1000, tc.drops...)).Severity)
		})
	}
}

func TestFormatRatio(t *testing.T) {
	assert.Equal(t, "0%", formatRatio(0))
	assert.Equal(t, "less than 0.01%", formatRatio(0.00001))
	assert.Equal(t, "0.25%", formatRatio(0.0025))
	assert.Equal(t, "2.5%", formatRatio(0.025))
	assert.Equal(t, "25%", formatRatio(0.25))
}

func TestFacts_ContextRoundTrip(t *testing.T) {
	f := authOutage()
	f.CopyLogs, f.CopyBytes = 7, 700
	f.Reasons = []logsmetrics.DropReason{logsmetrics.DropReasonAuth, logsmetrics.DropReasonBufferFull}
	f.Endpoints[logsmetrics.DropReasonBufferFull] = []string{"a.example", "b.example"}

	assert.Equal(t, f, parseFacts(f.context()))
}

// The context is the trust boundary: names are bounded and stripped of control
// characters, and unknown reasons never reach remediation.
func TestBuildIssue_SanitizesContext(t *testing.T) {
	raw := authOutage()
	raw.TopSources = []sourceLoss{{strings.Repeat("x", 300), "svc\x1b[31m", 5}}
	raw.Reasons = []logsmetrics.DropReason{logsmetrics.DropReasonAuth, "made_up"}
	raw.TopReason = "made_up"
	raw.MainLogs = -5
	raw.MainByReason = map[logsmetrics.DropReason]int64{logsmetrics.DropReasonAuth: -1, "made_up": 9, logsmetrics.DropReasonMalformed: 9}
	ctx := raw.context()

	f := parseFacts(ctx)
	require.Len(t, f.TopSources, 1)
	assert.Len(t, []rune(f.TopSources[0].Source), 64)
	assert.NotContains(t, f.TopSources[0].Service, "\x1b")
	assert.Equal(t, []logsmetrics.DropReason{logsmetrics.DropReasonAuth}, f.Reasons)
	assert.Equal(t, logsmetrics.DropReasonAuth, f.TopReason)
	assert.Zero(t, f.MainLogs, "negative counts read as zero")
	assert.Empty(t, f.MainByReason, "only positive counts for reasons the context lists survive")

	issue, err := LogsDroppedIssue{}.BuildIssue(ctx)
	require.NoError(t, err)
	assertCommon(t, issue)
}

func TestBuildIssue_EmptyAndMalformedContext(t *testing.T) {
	for _, ctx := range []map[string]string{
		{},
		{keyFacts: "{not json"},
		{keyFacts: `{"MainLogs":"nope","TopSources":"garbage","Reasons":{}}`},
	} {
		issue, err := LogsDroppedIssue{}.BuildIssue(ctx)
		require.NoError(t, err)
		assertCommon(t, issue)
		assert.Equal(t, "unknown", issue.Extra.GetFields()[keyLastDropAt].GetStringValue())
		assert.Equal(t, "unknown", issue.Extra.GetFields()[keyStartedAt].GetStringValue())
		assert.True(t, strings.HasPrefix(issue.Description, "Logs from "), "no start time, no 'Since'")
	}
}
