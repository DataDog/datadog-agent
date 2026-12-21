// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package logsdropped

import (
	"fmt"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/internal/logshared"
	logsmetrics "github.com/DataDog/datadog-agent/comp/logs-library/metrics"
)

const intake = "agent-http-intake.Logs.datadoghq.com"

var (
	primary       = logsmetrics.DropTarget{Kind: logsmetrics.EndpointMain, Host: intake}
	additional    = logsmetrics.DropTarget{Kind: logsmetrics.EndpointAdditional, Index: 0, Host: "intake.eu"}
	beforeSending = logsmetrics.DropTarget{Kind: logsmetrics.EndpointBeforeSending}
)

// The tracker is a singleton, so these tests must not run in parallel.
func newTestChecker(t *testing.T, hostname string) *checker {
	t.Helper()
	logsmetrics.ResetDroppedLogsForTest()
	t.Cleanup(logsmetrics.ResetDroppedLogsForTest)
	hn, _ := hostnamemock.NewMock(hostnamemock.MockHostname(hostname))
	return newChecker(hn)
}

func record(reason logsmetrics.DropReason, target logsmetrics.DropTarget, source, service string, logs int64) {
	logsmetrics.RecordDroppedLogs(reason, target, map[logsmetrics.DropOrigin]logsmetrics.DropCount{
		{Source: source, Service: service}: {Logs: logs, Bytes: logs * 100},
	})
}

func runOnce(t *testing.T, c *checker) map[string]string {
	t.Helper()
	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1, "every drop on the host folds into one issue")
	return reports[0].Context
}

// The tracker is empty for reasons unrelated to loss, and the scheduler reads zero
// issues as "everything resolved".
func TestCheck_LogsAgentNotRunningErrors(t *testing.T) {
	c := newTestChecker(t, "host-a")
	record(logsmetrics.DropReasonAuth, primary, "nginx", "web", 1)

	reports, err := c.Run()
	require.ErrorIs(t, err, errLogsAgentNotRunning)
	assert.Empty(t, reports)
}

func TestCheck_NoDropsReportsNothing(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()

	reports, err := c.Run()
	require.NoError(t, err)
	assert.Empty(t, reports)
}

func TestCheck_DropsProduceOneSummaryReport(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	record(logsmetrics.DropReasonAuth, primary, "nginx", "web", 30)
	record(logsmetrics.DropReasonAuth, primary, "redis", "cache", 5)
	record(logsmetrics.DropReasonBufferFull, additional, "nginx", "web", 10)

	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1)
	r := reports[0]
	assert.Equal(t, IssueName, r.IssueName)
	assert.Equal(t, logshared.HostIssueID(IssueID, "host-a"), r.IssueID)

	ctx := r.Context
	f := parseFacts(ctx)
	assert.Equal(t, int64(35), f.MainLogs)
	assert.Equal(t, int64(3500), f.MainBytes)
	assert.Equal(t, int64(10), f.CopyLogs)
	assert.Equal(t, 2, f.SourceCount, "distinct sources, not rows")
	assert.Equal(t, []sourceLoss{{"nginx", "web", 30}, {"redis", "cache", 5}}, f.TopSources, "largest first, main endpoint only: the title counts the main endpoint, so the copy's 10 are not nginx's")
	assert.Equal(t, []logsmetrics.DropReason{logsmetrics.DropReasonAuth, logsmetrics.DropReasonBufferFull}, f.Reasons)
	assert.Equal(t, logsmetrics.DropReasonAuth, f.TopReason)
	assert.Equal(t, map[logsmetrics.DropReason]int64{logsmetrics.DropReasonAuth: 35}, f.MainByReason,
		"severity reads the main endpoint's loss per reason; the buffer_full copies are not main")
	assert.Equal(t, []string{intake}, f.Endpoints[logsmetrics.DropReasonAuth])
	assert.Equal(t, []string{"intake.eu"}, f.Endpoints[logsmetrics.DropReasonBufferFull])
	assert.False(t, f.LastDropAt.IsZero())

	// The context must build a valid issue: the runner calls BuildIssue next.
	issue, err := LogsDroppedIssue{}.BuildIssue(ctx)
	require.NoError(t, err)
	assert.Contains(t, issue.Title, "Dropped 35 logs", "the title counts the main endpoint, not the copy")
}

func TestCheck_AdditionalOnlyIsNotMain(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	record(logsmetrics.DropReasonBufferFull, additional, "nginx", "web", 10)
	record(logsmetrics.DropReasonSendFailed, logsmetrics.DropTarget{Kind: logsmetrics.EndpointAdditional, Host: "copy"}, "nginx", "web", 1)

	f := parseFacts(runOnce(t, c))
	assert.Zero(t, f.MainLogs)
	assert.Equal(t, int64(11), f.CopyLogs)
}

func TestCheck_DroppedBeforeSendingIsMainWithoutEndpoint(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	record(logsmetrics.DropReasonTooLarge, beforeSending, "java", "api", 1)

	f := parseFacts(runOnce(t, c))
	assert.Equal(t, int64(1), f.MainLogs)
	_, ok := f.Endpoints[logsmetrics.DropReasonTooLarge]
	assert.False(t, ok, "no host to name")
}

// The Agent's own encode failures are recorded apart from the intake's HTTP 400:
// they are a Warning, a bad request at the main endpoint is Broken.
func TestCheck_EncodeFailureIsAWarning(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	record(logsmetrics.DropReasonEncodeFailed, beforeSending, "java", "api", 4)

	ctx := runOnce(t, c)
	f := parseFacts(ctx)
	assert.Equal(t, map[logsmetrics.DropReason]int64{logsmetrics.DropReasonEncodeFailed: 4}, f.MainByReason)
	issue, err := LogsDroppedIssue{}.BuildIssue(ctx)
	require.NoError(t, err)
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, issue.Severity)

	record(logsmetrics.DropReasonMalformed, primary, "java", "api", 1)
	ctx = runOnce(t, c)
	assert.Equal(t, int64(1), parseFacts(ctx).MainByReason[logsmetrics.DropReasonMalformed], "recorded apart from encode failures")
	issue, err = LogsDroppedIssue{}.BuildIssue(ctx)
	require.NoError(t, err)
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, issue.Severity, "one HTTP 400 at the main endpoint is a one-off until it lasts")
}

// The facts keep, per reason, the main endpoint's longest incident from first to
// last drop, so a 400 that keeps coming reads Broken and a single one does not.
func TestSummarize_MainSpanByReason(t *testing.T) {
	t0 := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	malformed := logsmetrics.DropReasonMalformed
	drops := []logsmetrics.DroppedLogsSummary{
		{Reason: malformed, Target: primary, Source: "a", Logs: 1, StartedAt: t0, LastDropAt: t0.Add(2 * time.Minute)},
		{Reason: malformed, Target: primary, Source: "b", Logs: 1, StartedAt: t0, LastDropAt: t0.Add(6 * time.Minute)},
		{Reason: malformed, Target: additional, Source: "c", Logs: 1, StartedAt: t0, LastDropAt: t0.Add(time.Hour)},
		{Reason: logsmetrics.DropReasonTooLarge, Target: beforeSending, Source: "a", Logs: 1, StartedAt: t0, LastDropAt: t0},
	}
	f := summarize(drops)
	assert.Equal(t, map[logsmetrics.DropReason]time.Duration{malformed: 6 * time.Minute}, f.MainSpanByReason,
		"the longest main-endpoint incident; copies and one-off drops add nothing")
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, parseFacts(f.context()).severity())

	f = summarize(drops[:1])
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, parseFacts(f.context()).severity(), "2 minutes of 400s is not yet sustained")
}

// Main-endpoint loss picks the headline reason even when copies lost more.
func TestCheck_TopReasonPrefersMainEndpoint(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	record(logsmetrics.DropReasonBufferFull, additional, "nginx", "web", 5000)
	record(logsmetrics.DropReasonAuth, primary, "nginx", "web", 3)

	assert.Equal(t, logsmetrics.DropReasonAuth, parseFacts(runOnce(t, c)).TopReason)
}

func TestCheck_CapsSourcesAndEndpoints(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	for i := 0; i < maxTopSources+3; i++ {
		record(logsmetrics.DropReasonAuth, primary, fmt.Sprintf("source-%02d", i), "svc", int64(i+1))
	}
	for i := 0; i < maxEndpoints+2; i++ {
		record(logsmetrics.DropReasonSendFailed, logsmetrics.DropTarget{Kind: logsmetrics.EndpointAdditional, Index: i, Host: fmt.Sprintf("copy-%d", i)}, "source-00", "svc", 1)
	}

	f := parseFacts(runOnce(t, c))
	assert.Len(t, f.TopSources, maxTopSources)
	assert.Equal(t, "source-07", f.TopSources[0].Source, "ranked by main-endpoint logs: source-00's 7 copies do not count")
	assert.Equal(t, maxTopSources+3, f.SourceCount)
	assert.Len(t, f.Endpoints[logsmetrics.DropReasonSendFailed], maxEndpoints)
}

// Consecutive ticks must render the same issue, or the backend sees churn.
func TestCheck_StableAcrossTicks(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	for i := 0; i < 20; i++ {
		record(logsmetrics.DropReasonAuth, primary, fmt.Sprintf("source-%02d", i), "svc", 7)
		record(logsmetrics.DropReasonSendFailed, logsmetrics.DropTarget{Kind: logsmetrics.EndpointAdditional, Index: i, Host: fmt.Sprintf("copy-%02d", i)}, "a", "b", 7)
	}

	assert.Equal(t, runOnce(t, c), runOnce(t, c))
}

// What a customer sees when the main endpoint refuses logs, with the endpoint's
// delivered payloads ending a refusal (option C). The tracker reads a fake clock.
func TestCheck_RefusalLifecycle(t *testing.T) {
	const (
		high   = healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH
		medium = healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM
	)
	secondCopy := logsmetrics.DropTarget{Kind: logsmetrics.EndpointAdditional, Index: 1, Host: "intake.eu"}
	tooLarge := func() { record(logsmetrics.DropReasonTooLarge, primary, "nginx", "web", 1) }

	for name, tc := range map[string]struct {
		run  func(clk *clock.Mock)
		want healthplatform.IssueSeverity
	}{
		// Two odd batches, good sends in between: not a refusal that lasts.
		"two one-off 413s 6 min apart, a 2xx between": {func(clk *clock.Mock) {
			tooLarge()
			clk.Add(3 * time.Minute)
			logsmetrics.EndDroppedLogsRefusals(primary)
			clk.Add(3 * time.Minute)
			tooLarge()
		}, medium},
		// Without the good send in between, they would read as one 6-minute refusal.
		"two 413s 6 min apart, nothing delivered between": {func(clk *clock.Mock) {
			tooLarge()
			clk.Add(6 * time.Minute)
			tooLarge()
		}, high},
		"413s every minute for 5 min": {func(clk *clock.Mock) {
			for i := 0; i < 5; i++ {
				tooLarge()
				clk.Add(time.Minute)
			}
			tooLarge()
		}, high},
		"a 2xx at additional endpoint 1 doesn't end the main endpoint's refusal": {func(clk *clock.Mock) {
			for i := 0; i < 5; i++ {
				tooLarge()
				clk.Add(time.Minute)
				logsmetrics.EndDroppedLogsRefusals(secondCopy)
			}
			tooLarge()
		}, high},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestChecker(t, "host-a")
			clk := clock.NewMock()
			clk.Set(time.Date(2026, 12, 16, 9, 41, 0, 0, time.UTC))
			t.Cleanup(logsmetrics.SetDroppedLogsClockForTest(clk))
			logsmetrics.MarkLogsAgentRunning()

			tc.run(clk)
			issue, err := LogsDroppedIssue{}.BuildIssue(runOnce(t, c))
			require.NoError(t, err)
			assert.Equal(t, tc.want, issue.Severity)
		})
	}
}

// A refusal clears as soon as its endpoint accepts logs again, without waiting
// for the quiet period.
func TestCheck_DeliveredResolvesRefusal(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	record(logsmetrics.DropReasonAuth, primary, "nginx", "web", 3)
	record(logsmetrics.DropReasonBufferFull, additional, "nginx", "web", 2)

	logsmetrics.EndDroppedLogsRefusals(primary)
	f := parseFacts(runOnce(t, c))
	assert.Equal(t, []logsmetrics.DropReason{logsmetrics.DropReasonBufferFull}, f.Reasons, "buffer_full waits for its quiet period")

	logsmetrics.EndDroppedLogsRefusals(additional)
	reports, err := c.Run()
	require.NoError(t, err)
	assert.Len(t, reports, 1, "a good send doesn't end a buffer_full incident")
}
