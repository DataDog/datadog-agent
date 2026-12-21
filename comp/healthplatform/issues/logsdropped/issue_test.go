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
		CountsSince: lastDrop.Add(-2 * time.Hour),
		SourceCount: 2,
		TopSources:  []sourceLoss{{"nginx", "web", 12000}, {"redis", "cache", 400}},
		Reasons:     []logsmetrics.DropReason{logsmetrics.DropReasonAuth},
		TopReason:   logsmetrics.DropReasonAuth,
		Endpoints:   map[logsmetrics.DropReason][]string{logsmetrics.DropReasonAuth: {intake}},
		OPW:         map[logsmetrics.DropReason]bool{},
		NonOPW:      map[logsmetrics.DropReason]bool{},
		MainOPW:     map[logsmetrics.DropReason]bool{},
		OPWHosts:    map[logsmetrics.DropReason][]string{},
		CopyOPW:     map[logsmetrics.DropReason]bool{},
		CopyNonOPW:  map[logsmetrics.DropReason]bool{},
		LastDropAt:  lastDrop,

		MainByReason:     map[logsmetrics.DropReason]int64{logsmetrics.DropReasonAuth: 12400},
		MainSpanByReason: map[logsmetrics.DropReason]time.Duration{logsmetrics.DropReasonAuth: 2 * time.Hour},
		PreSendByReason:  map[logsmetrics.DropReason]int64{},
	}
}

// preSend makes every log authOutage's main endpoint lost a line too large for a
// batch, dropped before sending.
func preSend(f facts) facts {
	r := logsmetrics.DropReasonTooLarge
	f.Reasons, f.TopReason = []logsmetrics.DropReason{r}, r
	f.Endpoints = nil
	f.MainByReason = map[logsmetrics.DropReason]int64{r: f.MainLogs}
	f.MainSpanByReason = map[logsmetrics.DropReason]time.Duration{}
	f.PreSendByReason = map[logsmetrics.DropReason]int64{r: f.MainLogs}
	return f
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
	assert.Contains(t, issue.Description, "Since 2026-11-12 08:00 UTC, logs from 2 sources were read by the Agent but never delivered because Datadog rejected the API key")
	assert.Contains(t, issue.Description, "Most affected: nginx/web: 12,000 logs, redis/cache: 400 logs.")
	assert.NotContains(t, issue.Description, "%", "severity ignores the share lost, so the description doesn't state it")
	assert.NotContains(t, issue.Extra.GetFields(), "logs_processed", "nothing counts processed logs any more")
	assert.Equal(t, "Lost 12,400 logs from nginx/web and redis/cache: Datadog rejected the API key, or the Agent had none (HTTP 401/403).",
		issue.Extra.GetFields()["impact"].GetStringValue())
	assert.Contains(t, issue.Tags, "auth")

	steps := stepTexts(issue)
	require.Len(t, steps, 4, "status, log search, one per reason, recheck")
	assert.Contains(t, steps[2], "Datadog's logs endpoint ("+intake+") rejected the API key", "the step names the real endpoint")
	assert.Contains(t, steps[2], "`logs_config.api_key` (DD_LOGS_CONFIG_API_KEY)", "it overrides api_key for logs")
	assert.Contains(t, steps[2], "For the Multi-Region Failover endpoint, it is `multi_region_failover.api_key`.", "a failover endpoint has its own key")
	assert.Equal(t, lastStep, steps[3])
	// Pinned: the catalog mirrors these, and a real run showed status prints no
	// Errors list or API key status during refusals.
	assert.Equal(t, "Run the Agent `status` command (`sudo datadog-agent status` on Linux) and check the Logs Agent section for the endpoints in use. On Kubernetes, run the Agent commands in these steps inside the Agent pod, for example `kubectl exec <agent-pod> -- agent status`.", steps[0])
	assert.Equal(t, "Run the Agent `status` command twice, a minute apart, and confirm `LogsSent` in the Logs Agent section keeps growing, and that no new `failed to post http payload` lines appear in the Agent log. This issue clears within 30 minutes once the endpoint accepts logs again, or within an hour after the last dropped log.", steps[3])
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
		CopyHosts:   []string{"intake.eu"},
	}
	issue := build(t, f)

	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, issue.Severity)
	assert.Equal(t, `Dropped 10 logs bound for intake.eu (1.0 kB) from source "nginx" (service "web"): Endpoint fell behind (buffer full)`, issue.Title)
	assert.Contains(t, issue.Description, "only copies bound for other endpoints were lost")
	assert.True(t, strings.HasSuffix(issue.Extra.GetFields()["impact"].GetStringValue(), "No drops were recorded at the main endpoint."))

	f.CopyHosts = []string{"intake.eu", "mrf.example"}
	assert.Contains(t, build(t, f).Title, "Dropped 10 logs bound for intake.eu and 1 other endpoint (1.0 kB)")
	f.CopyHosts = nil
	assert.Contains(t, build(t, f).Title, "Dropped 10 logs bound for an endpoint other than the main one (1.0 kB)")
}

// A step that sends the customer to support asks for everything support needs at
// once: a debug flare taken while drops happen, the start time and the endpoint.
func TestBuildIssue_FlareAskIsComplete(t *testing.T) {
	f := authOutage()
	f.Reasons, f.TopReason = []logsmetrics.DropReason{logsmetrics.DropReasonMalformed}, logsmetrics.DropReasonMalformed
	f.Endpoints = map[logsmetrics.DropReason][]string{logsmetrics.DropReasonMalformed: {intake}}
	step := stepTexts(build(t, f))[2]
	assert.Contains(t, step, "set `log_level: debug` in `datadog.yaml`, restart the Agent and wait for the next drop, then run the Agent `flare` command (`sudo datadog-agent flare <case ID>` on Linux) while the problem is happening.")
	assert.Contains(t, step, "Give support the time this issue started (2026-11-12 08:00 UTC) and the endpoint ("+intake+").")

	f.Reasons, f.TopReason = []logsmetrics.DropReason{logsmetrics.DropReasonEncodeFailed}, logsmetrics.DropReasonEncodeFailed
	f.Endpoints = nil
	step = stepTexts(build(t, f))[2]
	assert.Contains(t, step, "log_level: debug")
	assert.True(t, strings.HasSuffix(step, "Give support the time this issue started (2026-11-12 08:00 UTC)."), step)
}

// A send that was not retried logs its network error only at debug level, so the
// step says how to see it instead of sending the customer to a line that is not there.
func TestBuildIssue_SendFailedSaysErrorsAreDebugOnly(t *testing.T) {
	f := authOutage()
	f.Reasons, f.TopReason = []logsmetrics.DropReason{logsmetrics.DropReasonSendFailed}, logsmetrics.DropReasonSendFailed
	f.Endpoints = map[logsmetrics.DropReason][]string{logsmetrics.DropReasonSendFailed: {"copy"}}
	step := stepTexts(build(t, f))[2]
	assert.Contains(t, step, "network errors and timeouts on an endpoint that does not retry are logged only at debug level")
	assert.Contains(t, step, "set `log_level: debug` in `datadog.yaml` and restart the Agent")
}

func TestBuildIssue_DroppedBeforeSendingNamesNoEndpoint(t *testing.T) {
	f := preSend(authOutage())
	issue := build(t, f)

	assert.Contains(t, stepTexts(issue)[2], "Payloads were too large for Datadog's logs endpoint, or")
	assert.True(t, strings.HasSuffix(issue.Title, ": Log line larger than a batch"), "no request was sent, so no HTTP 413: %s", issue.Title)

	f.Endpoints = map[logsmetrics.DropReason][]string{logsmetrics.DropReasonTooLarge: {intake}}
	f.PreSendByReason = map[logsmetrics.DropReason]int64{}
	assert.True(t, strings.HasSuffix(build(t, f).Title, ": Payload too large (HTTP 413)"))
}

// No request was sent for a line larger than a whole batch, so no text calls it an
// HTTP 413: not the title, not the description, not the impact line.
func TestBuildIssue_DroppedBeforeSendingIsNotAnHTTPRejection(t *testing.T) {
	f := preSend(authOutage())
	issue := build(t, f)

	const cause = "single log lines were larger than a whole batch, so the Agent dropped them before sending"
	assert.Contains(t, issue.Description, "never delivered because "+cause+".")
	assert.Equal(t, "Lost 12,400 logs from nginx/web and redis/cache: "+cause+".", issue.Extra.GetFields()[keyImpact].GetStringValue())
	for _, text := range []string{issue.Title, issue.Description, issue.Extra.GetFields()[keyImpact].GetStringValue()} {
		assert.NotContains(t, text, "413", text)
	}

	f.Endpoints = map[logsmetrics.DropReason][]string{logsmetrics.DropReasonTooLarge: {intake}}
	f.PreSendByReason = map[logsmetrics.DropReason]int64{}
	assert.Contains(t, build(t, f).Description, "because payloads or single log lines were too large (HTTP 413).")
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
	f.CopyHosts = []string{"b.example"}
	f.Reasons = []logsmetrics.DropReason{logsmetrics.DropReasonAuth, logsmetrics.DropReasonBufferFull}
	f.Endpoints[logsmetrics.DropReasonBufferFull] = []string{"a.example", "b.example"}
	f.OPW[logsmetrics.DropReasonAuth] = true
	f.NonOPW[logsmetrics.DropReasonAuth] = true
	f.MainOPW[logsmetrics.DropReasonAuth] = true
	f.OPWHosts[logsmetrics.DropReasonAuth] = []string{"opw.internal"}
	f.PreSendByReason[logsmetrics.DropReasonAuth] = 10
	f.CopyOPW[logsmetrics.DropReasonBufferFull] = true
	f.CopyNonOPW[logsmetrics.DropReasonBufferFull] = true
	f.MainStartedAt = f.StartedAt.Add(time.Minute)
	f.Overflow = true
	f.CountsSince = f.StartedAt.Add(24 * time.Hour)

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

// Unreachable today: the check reports nothing when the tracker is empty, and the
// context is never stored or replayed (the store keeps lifecycle state only). If
// a future caller sends an empty or malformed context, the issue still renders
// instead of failing: an error would make the runner fall back to a bare issue
// with no severity or steps.
func TestBuildIssue_UnreachableEmptyOrMalformedContextStillRenders(t *testing.T) {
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

// An Observability Pipelines Worker that refuses logs needs a fix in the Worker,
// not a Datadog API key or intake limit.
func TestBuildIssue_OPWRefusalPointsAtTheWorker(t *testing.T) {
	for r, want := range map[logsmetrics.DropReason]string{
		logsmetrics.DropReasonAuth:      "The Observability Pipelines Worker (opw.internal) rejected the Agent's requests (HTTP 401/403).",
		logsmetrics.DropReasonTooLarge:  "The Observability Pipelines Worker (opw.internal) rejected payloads as too large (HTTP 413).",
		logsmetrics.DropReasonMalformed: "The Observability Pipelines Worker (opw.internal) rejected payloads as a bad request (HTTP 400).",
	} {
		t.Run(string(r), func(t *testing.T) {
			f := authOutage()
			f.Reasons, f.TopReason = []logsmetrics.DropReason{r}, r
			f.Endpoints = map[logsmetrics.DropReason][]string{r: {"opw.internal"}}
			f.OPW = map[logsmetrics.DropReason]bool{r: true}
			f.OPWHosts = map[logsmetrics.DropReason][]string{r: {"opw.internal"}}
			issue := build(t, f)
			step := stepTexts(issue)[2]
			assert.True(t, strings.HasPrefix(step, want), step)
			assert.NotContains(t, step, "api_key")
			impact := issue.Extra.GetFields()[keyImpact].GetStringValue()
			for _, text := range []string{issue.Title, issue.Description, impact} {
				assert.Contains(t, text, "Observability Pipelines Worker", text)
				assert.NotContains(t, text, "API key", text)
				assert.NotContains(t, text, "intake", text)
			}
			assert.True(t, issue.Extra.GetFields()[keyOPW].GetBoolValue(), "the catalog branches on opw")

			f.OPW = map[logsmetrics.DropReason]bool{}
			issue = build(t, f)
			assert.NotContains(t, stepTexts(issue)[2], "Observability Pipelines Worker", "a Datadog intake keeps its step")
			assert.NotContains(t, issue.Title, "Observability Pipelines Worker")
			assert.False(t, issue.Extra.GetFields()[keyOPW].GetBoolValue())
		})
	}
}

// summarize carries the endpoint's OPW flag, the 24-hour counts window and the
// overflow key into the facts.
func TestSummarize_OPWWindowAndOverflow(t *testing.T) {
	start := lastDrop.Add(-30 * time.Hour)
	f := summarize([]logsmetrics.DroppedLogsSummary{
		{Source: "nginx", Service: "web", Reason: logsmetrics.DropReasonAuth, Logs: 5,
			Target:    logsmetrics.DropTarget{Kind: logsmetrics.EndpointMain, Host: "opw.internal", OPW: true},
			StartedAt: start, CountsSince: start.Add(24 * time.Hour), LastDropAt: lastDrop},
		{Source: logsmetrics.OverflowLabel, Service: logsmetrics.OverflowLabel, Reason: logsmetrics.DropReasonBufferFull, Logs: 3,
			Target:    logsmetrics.DropTarget{Kind: logsmetrics.EndpointMain, Host: intake},
			StartedAt: lastDrop, CountsSince: lastDrop, LastDropAt: lastDrop},
	})
	assert.True(t, f.OPW[logsmetrics.DropReasonAuth])
	assert.False(t, f.OPW[logsmetrics.DropReasonBufferFull])
	assert.Empty(t, f.CopyHosts, "only endpoints other than main are copies")
	assert.Equal(t, start.Add(24*time.Hour), f.CountsSince, "the earliest time any counted drop can be from")
	assert.True(t, f.Overflow)
}

// Once an incident outlasted a day its totals restarted, so the counts say since
// when they count, as a lower bound, while "Since" keeps the real start. They never
// claim a trailing 24 hours: right after the restart they cover only minutes.
func TestBuildIssue_CountsWindowAfterADay(t *testing.T) {
	f := authOutage()
	f.CountsSince = f.StartedAt.Add(24 * time.Hour)
	since := f.CountsSince.UTC().Format("2006-01-02 15:04 UTC")
	issue := build(t, f)
	assert.Equal(t, f.CountsSince.UTC().Format(time.RFC3339), issue.Extra.GetFields()[keyCountsSince].GetStringValue())
	assert.Equal(t, "Dropped at least 12,400 logs (40 MB) since "+since+" from 2 sources: API key rejected or missing (HTTP 401/403)", issue.Title)
	assert.True(t, strings.HasPrefix(issue.Extra.GetFields()[keyImpact].GetStringValue(), "Lost at least 12,400 logs since "+since+" from "))
	assert.True(t, strings.HasPrefix(issue.Description, "Since "))
	assert.NotContains(t, issue.Title, "24 hours")
}

// Sources past the tracker's cap fold into one key, so the count is a lower bound,
// and the overflow key is never named as if it were a source.
func TestBuildIssue_OverflowIsALowerBound(t *testing.T) {
	f := authOutage()
	f.Overflow = true
	assert.Contains(t, build(t, f).Title, " from at least 2 sources: ")

	f.SourceCount = 1
	f.TopSources = []sourceLoss{{logsmetrics.OverflowLabel, logsmetrics.OverflowLabel, 12400}}
	title := build(t, f).Title
	assert.Contains(t, title, " from at least 1 source: ")
	assert.NotContains(t, title, `source "(other)"`)
}

// counts_since tells the catalog what the counts cover: the whole incident
// (equal to started_at) until it outlasts a day.
func TestBuildIssue_CountsSinceEqualsStartedAtWithinADay(t *testing.T) {
	f := authOutage()
	f.CountsSince = f.StartedAt
	fields := build(t, f).Extra.GetFields()
	assert.Equal(t, fields[keyStartedAt].GetStringValue(), fields[keyCountsSince].GetStringValue())
	title := build(t, f).Title
	assert.NotContains(t, title, " since ")
	assert.NotContains(t, title, "at least 12,400")
}

// lost builds one summary for summarize: a loss at the main endpoint or a copy,
// at a Datadog intake or a Worker.
func lost(source string, reason logsmetrics.DropReason, kind logsmetrics.EndpointKind, host string, opw bool, logs int64) logsmetrics.DroppedLogsSummary {
	return logsmetrics.DroppedLogsSummary{
		Source: source, Service: "svc", Reason: reason, Logs: logs, Bytes: logs * 100,
		Target:    logsmetrics.DropTarget{Kind: kind, Index: 0, Host: host, OPW: opw},
		StartedAt: lastDrop.Add(-time.Hour), CountsSince: lastDrop.Add(-time.Hour), LastDropAt: lastDrop,
	}
}

// A Worker that refuses logs next to a Datadog intake that does the same needs both
// fixes: the Worker's step alone would hide a rejected Datadog API key. The main
// endpoint decides which one the title and impact name.
func TestBuildIssue_WorkerAndDatadogBothRefuseTheSameReason(t *testing.T) {
	const worker, mainFirst = "The Observability Pipelines Worker (opw.internal) rejected the Agent's requests (HTTP 401/403).", "Datadog's logs endpoint (" + intake + ") rejected the API key"
	auth := logsmetrics.DropReasonAuth

	for name, tc := range map[string]struct {
		drops         []logsmetrics.DroppedLogsSummary
		firstIsWorker bool
		titleSuffix   string
	}{
		"main is Datadog, copy is the Worker": {
			drops: []logsmetrics.DroppedLogsSummary{
				lost("nginx", auth, logsmetrics.EndpointMain, intake, false, 10),
				lost("nginx", auth, logsmetrics.EndpointAdditional, "opw.internal", true, 5),
			},
			titleSuffix: ": API key rejected or missing (HTTP 401/403)",
		},
		"main is the Worker, copy is Datadog": {
			drops: []logsmetrics.DroppedLogsSummary{
				lost("nginx", auth, logsmetrics.EndpointMain, "opw.internal", true, 10),
				lost("nginx", auth, logsmetrics.EndpointAdditional, intake, false, 5),
			},
			firstIsWorker: true,
			titleSuffix:   ": Rejected by the Observability Pipelines Worker (HTTP 401/403)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := summarize(tc.drops)
			// The context is the trust boundary: go through it.
			issue := build(t, parseFacts(f.context()))

			assert.True(t, strings.HasSuffix(issue.Title, tc.titleSuffix), issue.Title)
			assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, issue.Severity)
			steps := stepTexts(issue)
			require.Len(t, steps, 5, "status, log search, both fixes, recheck")
			first, second := steps[2], steps[3]
			if tc.firstIsWorker {
				first, second = second, first
			}
			assert.Contains(t, first, mainFirst)
			assert.NotContains(t, first, "opw.internal", "each step names only its own endpoint")
			assert.True(t, strings.HasPrefix(second, worker), second)
			assert.NotContains(t, second, intake)

			// The description names both causes, the title's first.
			assert.Contains(t, issue.Description, "Datadog rejected the API key")
			assert.Contains(t, issue.Description, "the Observability Pipelines Worker rejected the Agent's requests")
			impact := issue.Extra.GetFields()[keyImpact].GetStringValue()
			assert.Equal(t, tc.firstIsWorker, strings.HasSuffix(impact, "the Observability Pipelines Worker rejected the Agent's requests (HTTP 401/403)."), impact)
		})
	}

	t.Run("two Worker losses stay Worker-only", func(t *testing.T) {
		f := summarize([]logsmetrics.DroppedLogsSummary{lost("nginx", auth, logsmetrics.EndpointMain, "opw.internal", true, 10)})
		assert.Len(t, stepTexts(build(t, f)), 4)
	})
}

// The title counts what the main endpoint lost, so the sources it counts and names
// are the ones that lost it: a source with only lost copies must not rank first.
func TestSummarize_SourcesFollowTheHeadline(t *testing.T) {
	full := logsmetrics.DropReasonBufferFull
	f := summarize([]logsmetrics.DroppedLogsSummary{
		lost("nginx", full, logsmetrics.EndpointMain, intake, false, 1),
		lost("redis", full, logsmetrics.EndpointAdditional, "copy.example", false, 1000),
	})
	assert.Equal(t, int64(1), f.MainLogs)
	assert.Equal(t, 1, f.SourceCount)
	assert.Equal(t, []sourceLoss{{"nginx", "svc", 1}}, f.TopSources)
	issue := build(t, f)
	assert.Contains(t, issue.Title, `Dropped 1 log (100 B) from source "nginx" (service "svc")`)
	assert.Equal(t, "Lost 1 log from nginx/svc: an endpoint fell behind and its buffer filled.", issue.Extra.GetFields()[keyImpact].GetStringValue())

	// Copies only: the headline counts copies, so they are the sources.
	f = summarize([]logsmetrics.DroppedLogsSummary{
		lost("redis", full, logsmetrics.EndpointAdditional, "copy.example", false, 1000),
		lost("nginx", full, logsmetrics.EndpointAdditional, "copy.example", false, 1),
	})
	assert.Equal(t, 2, f.SourceCount)
	assert.Equal(t, "redis", f.TopSources[0].Source)

	// Sources dropped before sending are main-endpoint losses too.
	f = summarize([]logsmetrics.DroppedLogsSummary{
		lost("nginx", logsmetrics.DropReasonTooLarge, logsmetrics.EndpointBeforeSending, "", false, 2),
		lost("redis", full, logsmetrics.EndpointAdditional, "copy.example", false, 1000),
	})
	assert.Equal(t, []sourceLoss{{"nginx", "svc", 2}}, f.TopSources)
}

// Lines too large for a batch are dropped before sending: the main endpoint refused
// nothing, and no delivered payload ends them, so however far apart they are they
// stay a Warning. The same span of real 413s at the main endpoint is Broken.
func TestSummarize_DropsBeforeSendingAddNoSpan(t *testing.T) {
	tooLarge := logsmetrics.DropReasonTooLarge
	twoLines := lost("java", tooLarge, logsmetrics.EndpointBeforeSending, "", false, 2)
	twoLines.LastDropAt = twoLines.StartedAt.Add(6 * time.Minute)
	f := summarize([]logsmetrics.DroppedLogsSummary{twoLines})
	assert.Empty(t, f.MainSpanByReason)
	assert.Equal(t, int64(2), f.PreSendByReason[tooLarge])
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, build(t, parseFacts(f.context())).Severity)

	refused := twoLines
	refused.Target = logsmetrics.DropTarget{Kind: logsmetrics.EndpointMain, Host: intake}
	f = summarize([]logsmetrics.DroppedLogsSummary{refused})
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, build(t, parseFacts(f.context())).Severity)
}

// The description's first sentence names the sources the headline counts, so its
// causes and start time are theirs too. Copies lost elsewhere get their own
// sentence, so nginx is never blamed for the key an additional endpoint rejected.
func TestBuildIssue_DescriptionKeepsCopyCausesApart(t *testing.T) {
	nginx := lost("nginx", logsmetrics.DropReasonBufferFull, logsmetrics.EndpointMain, intake, false, 1)
	redis := lost("redis", logsmetrics.DropReasonAuth, logsmetrics.EndpointAdditional, "copy.example", false, 1000)
	redis.StartedAt = nginx.StartedAt.Add(-3 * time.Hour)
	issue := build(t, parseFacts(summarize([]logsmetrics.DroppedLogsSummary{nginx, redis}).context()))

	since := nginx.StartedAt.UTC().Format("2006-01-02 15:04 UTC")
	assert.Equal(t, "Since "+since+`, logs from source "nginx" (service "svc") were read by the Agent but never delivered because an endpoint fell behind and its buffer filled. `+
		"Copies bound for copy.example were also lost because Datadog rejected the API key, or the Agent had none (HTTP 401/403).", issue.Description)
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, issue.Severity, "the rejected key is on a copy")

	// A Worker copy keeps the Worker's wording.
	redis.Target = logsmetrics.DropTarget{Kind: logsmetrics.EndpointOPW, Host: "opw.internal", OPW: true}
	issue = build(t, parseFacts(summarize([]logsmetrics.DroppedLogsSummary{nginx, redis}).context()))
	assert.Contains(t, issue.Description, "Copies bound for opw.internal were also lost because the Observability Pipelines Worker rejected the Agent's requests (HTTP 401/403).")
}

// A 413 seen only on a copy does not turn the main endpoint's lines dropped before
// sending into an HTTP 413: the title and impact keep the pre-send wording, and only
// the copies' sentence names the 413.
func TestBuildIssue_DroppedBeforeSendingStaysSoNextToACopy413(t *testing.T) {
	tooLarge := logsmetrics.DropReasonTooLarge
	f := summarize([]logsmetrics.DroppedLogsSummary{
		lost("java", tooLarge, logsmetrics.EndpointBeforeSending, "", false, 5),
		lost("java", tooLarge, logsmetrics.EndpointAdditional, "copy.example", false, 1),
	})
	issue := build(t, parseFacts(f.context()))
	impact := issue.Extra.GetFields()[keyImpact].GetStringValue()

	assert.True(t, strings.HasSuffix(issue.Title, ": Log line larger than a batch"), issue.Title)
	assert.NotContains(t, issue.Title, "413")
	assert.Equal(t, "Lost 5 logs from java/svc: single log lines were larger than a whole batch, so the Agent dropped them before sending.", impact)
	assert.Contains(t, issue.Description, "never delivered because single log lines were larger than a whole batch, so the Agent dropped them before sending.")
	assert.Contains(t, issue.Description, "Copies bound for copy.example were also lost because payloads or single log lines were too large (HTTP 413).")

	// Lines dropped before sending next to real 413s at the main endpoint: both causes.
	f = summarize([]logsmetrics.DroppedLogsSummary{
		lost("java", tooLarge, logsmetrics.EndpointBeforeSending, "", false, 5),
		lost("java", tooLarge, logsmetrics.EndpointMain, intake, false, 1),
	})
	issue = build(t, parseFacts(f.context()))
	assert.True(t, strings.HasSuffix(issue.Title, ": Payload too large (HTTP 413)"), issue.Title)
	assert.Contains(t, issue.Description, "because payloads or single log lines were too large (HTTP 413); single log lines were larger than a whole batch")
}

// The tracker's overflow key is not a source: one source with more services than
// the cap is "at least 1 source", and "(other)" is never ranked as most affected.
func TestSummarize_OverflowKeyIsNotASource(t *testing.T) {
	auth := logsmetrics.DropReasonAuth
	drops := []logsmetrics.DroppedLogsSummary{
		lost("nginx", auth, logsmetrics.EndpointMain, intake, false, 1),
		lost(logsmetrics.OverflowLabel, auth, logsmetrics.EndpointMain, intake, false, 500),
	}
	drops[1].Service = logsmetrics.OverflowLabel
	f := summarize(drops)
	assert.Equal(t, 1, f.SourceCount)
	assert.True(t, f.Overflow)
	assert.Equal(t, []sourceLoss{{"nginx", "svc", 1}}, f.TopSources)
	issue := build(t, parseFacts(f.context()))
	assert.Contains(t, issue.Title, " from at least 1 source: ")
	assert.NotContains(t, issue.Description, logsmetrics.OverflowLabel)

	f = summarize(drops[1:])
	assert.Equal(t, 1, f.SourceCount, "the overflow key alone still holds a source")
	assert.Empty(t, f.TopSources)
	assert.Contains(t, build(t, parseFacts(f.context())).Title, " from at least 1 source: ")
}
