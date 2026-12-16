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
		StartedAt:   lastDrop.Add(-2 * time.Hour),
		SourceCount: 2,
		TopSources:  []sourceLoss{{"nginx", "web", 12000}, {"redis", "cache", 400}},
		Reasons:     []logsmetrics.DropReason{logsmetrics.DropReasonAuth},
		TopReason:   logsmetrics.DropReasonAuth,
		Endpoints:   map[logsmetrics.DropReason][]string{logsmetrics.DropReasonAuth: {intake}},
		LastDropAt:  lastDrop,

		MainByReason:     map[logsmetrics.DropReason]int64{logsmetrics.DropReasonAuth: 12400},
		MainSpanByReason: map[logsmetrics.DropReason]time.Duration{logsmetrics.DropReasonAuth: 2 * time.Hour},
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
	assert.Equal(t, "Dropped 12,400 logs (40 MB) from 2 sources: API key rejected or missing (HTTP 401/403)", issue.Title)
	assert.Contains(t, issue.Description, "Since 2026-11-12 08:00 UTC, logs from 2 sources were read by the Agent but never delivered because the intake rejected the API key")
	assert.Contains(t, issue.Description, "Most affected: nginx/web: 12,000, redis/cache: 400.")
	assert.NotContains(t, issue.Description, "%", "severity ignores the share lost, so the description doesn't state it")
	assert.NotContains(t, issue.Extra.GetFields(), "logs_processed", "nothing counts processed logs any more")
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
		SourceCount: 1,
		TopSources:  []sourceLoss{{"nginx", "web", 10}},
		Reasons:     []logsmetrics.DropReason{logsmetrics.DropReasonBufferFull},
		TopReason:   logsmetrics.DropReasonBufferFull,
		Endpoints:   map[logsmetrics.DropReason][]string{logsmetrics.DropReasonBufferFull: {"intake.eu"}},
	}
	issue := build(t, f)

	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, issue.Severity)
	assert.Equal(t, `Dropped 10 logs bound for an additional endpoint (1.0 kB) from source "nginx" (service "web"): Endpoint fell behind (buffer full)`, issue.Title)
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
		assert.NotEmpty(t, reasonLabels[r], r)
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
func lossFacts(drops ...drop) facts {
	f := facts{SourceCount: 1, MainByReason: map[logsmetrics.DropReason]int64{}}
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

// lasting marks every reason the main endpoint lost logs to as refused for span.
func lasting(f facts, span time.Duration) facts {
	f.MainSpanByReason = map[logsmetrics.DropReason]time.Duration{}
	for r := range f.MainByReason {
		f.MainSpanByReason[r] = span
	}
	return f
}

func TestBuildIssue_SeverityByReason(t *testing.T) {
	const (
		high   = healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH
		medium = healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM
	)
	// At the main endpoint: a rejected key is Broken from the first drop, a 400 or
	// 413 only once the refusal has lasted sustainedRefusal. Warning anywhere else.
	want := map[logsmetrics.DropReason]struct{ oneOff, sustained healthplatform.IssueSeverity }{
		logsmetrics.DropReasonAuth:         {high, high},
		logsmetrics.DropReasonTooLarge:     {medium, high},
		logsmetrics.DropReasonMalformed:    {medium, high},
		logsmetrics.DropReasonBufferFull:   {medium, medium},
		logsmetrics.DropReasonSendFailed:   {medium, medium},
		logsmetrics.DropReasonEncodeFailed: {medium, medium},
	}
	require.Len(t, want, len(reasonOrder), "every reason has a severity case")
	for _, r := range reasonOrder {
		t.Run(string(r)+" main, one-off", func(t *testing.T) {
			assert.Equal(t, want[r].oneOff, build(t, lossFacts(drop{r, true, 1})).Severity)
		})
		t.Run(string(r)+" main, just short of sustained", func(t *testing.T) {
			assert.Equal(t, want[r].oneOff, build(t, lasting(lossFacts(drop{r, true, 1000}), sustainedRefusal-time.Second)).Severity,
				"volume never changes severity")
		})
		t.Run(string(r)+" main, sustained", func(t *testing.T) {
			assert.Equal(t, want[r].sustained, build(t, lasting(lossFacts(drop{r, true, 1}), sustainedRefusal)).Severity)
		})
		t.Run(string(r)+" additional, sustained", func(t *testing.T) {
			assert.Equal(t, medium, build(t, lasting(lossFacts(drop{r, false, 1000}), time.Hour)).Severity)
		})
	}

	for name, tc := range map[string]struct {
		drops []drop
		span  time.Duration
		want  healthplatform.IssueSeverity
	}{
		"auth wins over congestion":           {[]drop{{logsmetrics.DropReasonBufferFull, true, 990}, {logsmetrics.DropReasonAuth, true, 1}}, 0, high},
		"one-off bad request stays a warning": {[]drop{{logsmetrics.DropReasonEncodeFailed, true, 500}, {logsmetrics.DropReasonMalformed, true, 1}}, 0, medium},
		"sustained bad request wins":          {[]drop{{logsmetrics.DropReasonEncodeFailed, true, 500}, {logsmetrics.DropReasonMalformed, true, 1}}, 10 * time.Minute, high},
		"warnings only stay a warning":        {[]drop{{logsmetrics.DropReasonBufferFull, true, 500}, {logsmetrics.DropReasonSendFailed, true, 400}, {logsmetrics.DropReasonEncodeFailed, true, 100}}, time.Hour, medium},
		"broken reason on a copy only":        {[]drop{{logsmetrics.DropReasonBufferFull, true, 500}, {logsmetrics.DropReasonAuth, false, 500}}, time.Hour, medium},
	} {
		t.Run("mixed: "+name, func(t *testing.T) {
			assert.Equal(t, tc.want, build(t, lasting(lossFacts(tc.drops...), tc.span)).Severity)
		})
	}
}

// A 413 that lasts only on a copy, or lasted on another reason, does not make the
// main endpoint's one-off 413 Broken: the span is per reason.
func TestBuildIssue_SustainedIsPerReason(t *testing.T) {
	f := lossFacts(drop{logsmetrics.DropReasonTooLarge, true, 1}, drop{logsmetrics.DropReasonBufferFull, true, 500})
	f.MainSpanByReason = map[logsmetrics.DropReason]time.Duration{logsmetrics.DropReasonBufferFull: time.Hour}
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, build(t, f).Severity)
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
	raw.MainSpanByReason = map[logsmetrics.DropReason]time.Duration{logsmetrics.DropReasonAuth: -time.Hour, "made_up": time.Hour, logsmetrics.DropReasonMalformed: time.Hour}
	ctx := raw.context()

	f := parseFacts(ctx)
	require.Len(t, f.TopSources, 1)
	assert.Len(t, []rune(f.TopSources[0].Source), 64)
	assert.NotContains(t, f.TopSources[0].Service, "\x1b")
	assert.Equal(t, []logsmetrics.DropReason{logsmetrics.DropReasonAuth}, f.Reasons)
	assert.Equal(t, logsmetrics.DropReasonAuth, f.TopReason)
	assert.Zero(t, f.MainLogs, "negative counts read as zero")
	assert.Empty(t, f.MainByReason, "only positive counts for reasons the context lists survive")
	assert.Empty(t, f.MainSpanByReason, "only spans for reasons the main endpoint lost logs to survive")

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
