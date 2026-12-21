// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package missedbytes

import (
	"encoding/json"
	"fmt"
	"strconv"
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

// The tracker is a singleton, so these tests must not run in parallel.
func newTestChecker(t *testing.T, hostname string) *checker {
	t.Helper()
	logsmetrics.ResetMissedBytesForTest()
	t.Cleanup(logsmetrics.ResetMissedBytesForTest)
	hn, _ := hostnamemock.NewMock(hostnamemock.MockHostname(hostname))
	return newChecker(hn)
}

func reportSources(t *testing.T, ctx map[string]string) []sourceLoss {
	t.Helper()
	var got []sourceLoss
	require.NoError(t, json.Unmarshal([]byte(ctx[contextKeySources]), &got))
	return got
}

// The tracker is empty for reasons unrelated to loss, and the scheduler reads zero
// issues as "everything resolved".
func TestCheck_LogsAgentNotRunningErrors(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.RecordMissedBytes("nginx", "web", 1024)

	reports, err := c.Run()
	require.ErrorIs(t, err, errLogsAgentNotRunning)
	assert.Empty(t, reports, "an unestablished state must not be reported as no-loss")
}

func TestCheck_NoLossReportsNothing(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()

	reports, err := c.Run()
	require.NoError(t, err)
	assert.Empty(t, reports)
}

// The backend keeps one row per issue type, so per-tuple reports would fight for it.
func TestCheck_LossProducesOneSummaryReport(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	logsmetrics.RecordMissedBytes("nginx", "web", 4000000)
	logsmetrics.RecordMissedBytes("nginx", "web", 200000)
	logsmetrics.RecordMissedBytes("redis", "cache", 512)

	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1, "every tuple on the host folds into one issue")

	report := reports[0]
	assert.Equal(t, IssueName, report.IssueName)
	assert.Equal(t, logshared.Source, report.Source)
	// Literal: the backend dedups on this ID, so its format must not drift.
	assert.Equal(t, "log-data-lost-after-rotation:66fb977456191da5", report.IssueID)

	assert.Equal(t, "4200512", report.Context[contextKeyBytes], "totals sum across every tuple")
	assert.Equal(t, "3", report.Context[contextKeyRotations])
	assert.Equal(t, "2", report.Context[contextKeySourceCount])
	assert.Equal(t, "0", report.Context[contextKeyPairsOmitted])
	assert.NotEmpty(t, report.Context[contextKeyLastLossAt])

	assert.Equal(t, []sourceLoss{
		{Source: "nginx", Service: "web", Bytes: 4200000, Rotations: 2},
		{Source: "redis", Service: "cache", Bytes: 512, Rotations: 1},
	}, reportSources(t, report.Context))
}

// One entry per service under a shared source is the norm for container file tailing.
func TestCheck_SourceCountIgnoresServices(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	logsmetrics.RecordMissedBytes("nginx", "web", 4000000)
	logsmetrics.RecordMissedBytes("nginx", "api", 200000)

	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1)
	ctx := reports[0].Context

	assert.Equal(t, "1", ctx[contextKeySourceCount], "two services of one source are one source")
	assert.Len(t, reportSources(t, ctx), 2, "the breakdown still lists both tuples")

	issue, err := MissedBytesIssue{}.BuildIssue(ctx)
	require.NoError(t, err)
	assert.Equal(t, "Lost 4.2 MB of logs from 1 source", issue.GetTitle())
}

// The breakdown is capped, so it must spend its slots on the worst offenders.
// source-00 and source-01 are dropped yet still counted, so this also covers a
// source living only in a tuple BuildIssue never sees.
func TestCheck_BreakdownKeepsLargestSourcesAndCountsTheRest(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()

	// Named so snapshot order is the reverse of byte order: source-00 loses least.
	const total = maxBreakdownSources + 2
	for i := range total {
		logsmetrics.RecordMissedBytes(fmt.Sprintf("source-%02d", i), "svc", int64(i+1)*1000)
	}

	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1)
	ctx := reports[0].Context

	assert.Equal(t, strconv.Itoa(total), ctx[contextKeySourceCount], "the count covers every source, not just the listed ones")
	assert.Equal(t, "2", ctx[contextKeyPairsOmitted])

	got := reportSources(t, ctx)
	require.Len(t, got, maxBreakdownSources)
	assert.Equal(t, "source-11", got[0].Source, "largest loss first")
	assert.Equal(t, int64(12000), got[0].Bytes)
	assert.Equal(t, "source-02", got[len(got)-1].Source, "the two smallest losses are the ones dropped")

	var want int64
	for i := range total {
		want += int64(i+1) * 1000
	}
	assert.Equal(t, strconv.FormatInt(want, 10), ctx[contextKeyBytes])
}

// The report is re-sent every egress interval, so ties must not churn the payload.
func TestCheck_BreakdownOrderIsDeterministicOnTies(t *testing.T) {
	c := newTestChecker(t, "host-a")
	logsmetrics.MarkLogsAgentRunning()
	logsmetrics.RecordMissedBytes("beta", "two", 1000)
	logsmetrics.RecordMissedBytes("alpha", "two", 1000)
	logsmetrics.RecordMissedBytes("alpha", "one", 1000)

	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1)

	got := reportSources(t, reports[0].Context)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"alpha/one", "alpha/two", "beta/two"}, []string{
		got[0].Source + "/" + got[0].Service,
		got[1].Source + "/" + got[1].Service,
		got[2].Source + "/" + got[2].Service,
	}, "ties break on source then service")
}

// The issue resolves once the incident goes quiet: Run reports nothing and no
// error, which the scheduler reads as resolved, 90 minutes after the last loss.
func TestCheck_ResolvesAfterQuietPeriod(t *testing.T) {
	c := newTestChecker(t, "host-a")
	clk := withMockClock(t, time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC))
	logsmetrics.MarkLogsAgentRunning()
	logsmetrics.RecordMissedBytes("nginx", "web", 1024)

	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1)

	clk.Add(90*time.Minute - time.Second)
	reports, err = c.Run()
	require.NoError(t, err)
	assert.Len(t, reports, 1, "still open one second before the quiet period ends")

	clk.Add(time.Second)
	reports, err = c.Run()
	require.NoError(t, err)
	assert.Empty(t, reports, "resolved once the incident went quiet")
}

// The remediation text promises the issue clears "within two hours after the last
// loss". The check runs every 15 minutes and the egress sends every 15 minutes
// (the scheduler's and egress's default intervals), so whatever the check's phase,
// the first empty report comes 90 to 105 minutes after the last loss, and the
// resolution is sent at most 15 minutes later.
func TestCheck_ClearsWithinTwoHoursWithCheckAndSendLag(t *testing.T) {
	const checkInterval, egressInterval = 15 * time.Minute, 15 * time.Minute
	lastLoss := time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC)
	for phase := time.Duration(0); phase < checkInterval; phase += 30 * time.Second {
		c := newTestChecker(t, "host-a")
		clk := withMockClock(t, lastLoss)
		logsmetrics.MarkLogsAgentRunning()
		logsmetrics.RecordMissedBytes("nginx", "web", 1024)

		var cleared time.Duration
		for at := phase; cleared == 0; at += checkInterval {
			clk.Set(lastLoss.Add(at))
			reports, err := c.Run()
			require.NoError(t, err)
			if len(reports) == 0 {
				cleared = at
			}
		}
		assert.GreaterOrEqual(t, cleared, 90*time.Minute, "phase %v: cleared before the quiet period ended", phase)
		assert.Less(t, cleared, 90*time.Minute+checkInterval, "phase %v", phase)
		assert.LessOrEqual(t, cleared+egressInterval, 2*time.Hour, "phase %v: the resolution must be sent within two hours", phase)
	}
}

// withMockClock points the rotation-loss tracker at a mock clock set to start.
func withMockClock(t *testing.T, start time.Time) *clock.Mock {
	t.Helper()
	clk := clock.NewMock()
	clk.Set(start)
	t.Cleanup(logsmetrics.SetMissedBytesClockForTest(clk))
	return clk
}

func severityOf(t *testing.T, c *checker) healthplatform.IssueSeverity {
	t.Helper()
	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1)
	issue, err := MissedBytesIssue{}.BuildIssue(reports[0].Context)
	require.NoError(t, err)
	return issue.GetSeverity()
}

// Broken needs three losses in one incident (one source and service). nginx and
// redis losing twice each are four losses on the host, but neither incident has
// three.
func TestCheck_SeverityIsPerIncident(t *testing.T) {
	c := newTestChecker(t, "host-a")
	clk := withMockClock(t, time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC))
	logsmetrics.MarkLogsAgentRunning()

	for range 2 {
		logsmetrics.RecordMissedBytes("nginx", "web", 1024)
		logsmetrics.RecordMissedBytes("redis", "cache", 512)
		clk.Add(10 * time.Minute)
	}
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, severityOf(t, c))

	logsmetrics.RecordMissedBytes("nginx", "web", 1024) // nginx's third loss
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, severityOf(t, c))
}

// A file that loses data at every hourly rotation: the losses land 60 minutes
// apart, give or take a couple of seconds. They stay one incident, so the issue
// reads Warning at the first and second loss and Broken at the third, and stays
// open in between.
func TestCheck_HourlyLossesTurnBrokenAtThird(t *testing.T) {
	c := newTestChecker(t, "host-a")
	start := time.Date(2026, 11, 16, 10, 1, 1, 0, time.UTC)
	clk := withMockClock(t, start)
	logsmetrics.MarkLogsAgentRunning()

	want := []healthplatform.IssueSeverity{
		healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM,
		healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM,
		healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH,
		healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH,
	}
	gaps := []time.Duration{0, time.Hour + 2*time.Second, time.Hour - 2*time.Second, time.Hour + 2*time.Second}
	for i, gap := range gaps {
		if i > 0 {
			// Halfway to the next loss, the issue is still open at the same severity.
			clk.Add(gap / 2)
			assert.Equal(t, want[i-1], severityOf(t, c), "between loss %d and %d", i, i+1)
			clk.Add(gap - gap/2)
		}
		logsmetrics.RecordMissedBytes("nginx", "web", 1024)
		assert.Equal(t, want[i], severityOf(t, c), "at loss %d", i+1)
	}
}

// Losses two hours apart are each their own incident: the issue reads Warning at
// every loss and clears 90 minutes after each one. This is the trade-off of a fixed
// gap: rotations 90 minutes or more apart never reach Broken.
func TestCheck_TwoHourlyLossesStayWarning(t *testing.T) {
	c := newTestChecker(t, "host-a")
	clk := withMockClock(t, time.Date(2026, 11, 16, 10, 1, 1, 0, time.UTC))
	logsmetrics.MarkLogsAgentRunning()

	for i := range 4 {
		logsmetrics.RecordMissedBytes("nginx", "web", 1024)
		assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, severityOf(t, c), "at loss %d", i+1)

		clk.Add(90 * time.Minute)
		reports, err := c.Run()
		require.NoError(t, err)
		assert.Empty(t, reports, "cleared 90 minutes after loss %d", i+1)
		clk.Add(30 * time.Minute)
	}
}

// recordBurst records one rotation loss for source and service at each offset from
// the clock's current time, then leaves the clock at the last one.
func recordBurst(clk *clock.Mock, source, service string, offsets ...time.Duration) {
	start := clk.Now()
	for _, offset := range offsets {
		clk.Set(start.Add(offset))
		logsmetrics.RecordMissedBytes(source, service, 1024)
	}
}

// A wildcard path (/var/log/app/*.log, source app) with three files that logrotate
// rotates in one run: each file's tailer records a loss within the same minute.
// That is one rotation of the source, not a source losing data at every rotation,
// so it stays a Warning. The counts still list every file.
func TestCheck_FilesRotatingTogetherAreOneLoss(t *testing.T) {
	c := newTestChecker(t, "host-a")
	clk := withMockClock(t, time.Date(2026, 11, 16, 0, 0, 1, 0, time.UTC))
	logsmetrics.MarkLogsAgentRunning()

	recordBurst(clk, "app", "app", 0, 20*time.Second, 45*time.Second)

	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1)
	assert.Equal(t, "3", reports[0].Context[contextKeyRotations], "every file still counts as a rotation")
	assert.Equal(t, "1", reports[0].Context[contextKeyMaxIncidentRotations])
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, severityOf(t, c))
}

// Three replicas of one service on a node share its source and service, and lose
// data within seconds of each other when their logs rotate: one loss, a Warning.
func TestCheck_ReplicasLosingTogetherAreOneLoss(t *testing.T) {
	c := newTestChecker(t, "host-a")
	clk := withMockClock(t, time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC))
	logsmetrics.MarkLogsAgentRunning()

	recordBurst(clk, "checkout", "checkout-api", 0, 2*time.Second, 5*time.Second)
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, severityOf(t, c))
}

// Configs with no source, service or integration all report under unknown, so
// their losses group the same way: three of them rotating together are one loss.
func TestCheck_SourcelessLossesGroupTheSame(t *testing.T) {
	c := newTestChecker(t, "host-a")
	clk := withMockClock(t, time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC))
	logsmetrics.MarkLogsAgentRunning()

	recordBurst(clk, "unknown", "unknown", 0, time.Second, 3*time.Second)
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, severityOf(t, c))

	clk.Add(time.Hour)
	recordBurst(clk, "unknown", "unknown", 0, time.Second, 3*time.Second)
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, severityOf(t, c))

	clk.Add(time.Hour)
	recordBurst(clk, "unknown", "unknown", 0, time.Second, 3*time.Second)
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, severityOf(t, c), "the third hourly rotation")
}

// The wildcard source from above losing data at every hourly rotation: each
// rotation is a burst of three file losses. The bursts are an hour apart, so each
// counts once, and the issue turns Broken at the third rotation.
func TestCheck_HourlyBurstsTurnBrokenAtThird(t *testing.T) {
	c := newTestChecker(t, "host-a")
	clk := withMockClock(t, time.Date(2026, 11, 16, 10, 0, 1, 0, time.UTC))
	logsmetrics.MarkLogsAgentRunning()

	want := []healthplatform.IssueSeverity{
		healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM,
		healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM,
		healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH,
	}
	for i, severity := range want {
		if i > 0 {
			clk.Add(time.Hour - 30*time.Second)
		}
		recordBurst(clk, "app", "app", 0, 10*time.Second, 30*time.Second)
		assert.Equal(t, severity, severityOf(t, c), "at rotation %d", i+1)
	}
}

// A group runs from its first loss, so a source that never stops losing data
// still counts a loss every RotationMergeWindow and turns Broken.
func TestCheck_ContinuousLossTurnsBroken(t *testing.T) {
	c := newTestChecker(t, "host-a")
	clk := withMockClock(t, time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC))
	logsmetrics.MarkLogsAgentRunning()

	for minute := 0; minute < 10; minute++ {
		logsmetrics.RecordMissedBytes("nginx", "web", 1024)
		assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, severityOf(t, c), "minute %d", minute)
		clk.Add(time.Minute)
	}
	logsmetrics.RecordMissedBytes("nginx", "web", 1024)
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, severityOf(t, c), "third group, at minute 10")
}

// Past the tracker's 200-key cap, every new source and service folds into one
// overflow entry. Three unrelated sources losing once each there are three losses
// in that entry, but no source lost data three times: the overflow counts in the
// totals and never rates severity.
func TestCheck_OverflowDoesNotRateSeverity(t *testing.T) {
	c := newTestChecker(t, "host-a")
	clk := withMockClock(t, time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC))
	logsmetrics.MarkLogsAgentRunning()

	const sources = 250 // well past the cap
	for i := range sources {
		logsmetrics.RecordMissedBytes(fmt.Sprintf("source-%03d", i), "svc", 1024)
	}
	// Two more new sources, far enough apart that each is its own loss.
	for i := range 2 {
		clk.Add(10 * time.Minute)
		logsmetrics.RecordMissedBytes(fmt.Sprintf("late-%d", i), "svc", 1024)
	}

	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1)
	assert.Equal(t, strconv.Itoa((sources+2)*1024), reports[0].Context[contextKeyBytes], "the overflow still counts in the totals")
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, severityOf(t, c))
}

// Files that rotate faster than the tailer all day: the tracker restarts the
// totals at 24 hours, so the incident's count drops to 2, below brokenAfterLosses.
// The incident goes on, so the issue stays Broken.
func TestCheck_SeveritySurvivesRollover(t *testing.T) {
	c := newTestChecker(t, "host-a")
	start := time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC)
	clk := withMockClock(t, start)
	logsmetrics.MarkLogsAgentRunning()

	for clk.Now().Sub(start) <= 24*time.Hour+time.Minute {
		logsmetrics.RecordMissedBytes("nginx", "web", 1024)
		clk.Add(time.Minute)
	}

	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1)
	assert.Equal(t, start.Format(time.RFC3339), reports[0].Context[contextKeyStartedAt], "the incident keeps its start")
	assert.Equal(t, "2", reports[0].Context[contextKeyRotations], "totals restarted at 24 hours")
	assert.Equal(t, start.Add(24*time.Hour).Format(time.RFC3339), reports[0].Context[contextKeyCountsSince], "the totals restarted at 24 hours")
	assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, severityOf(t, c))

	// "Since" names the real start, and the counts say since when they count.
	issue, err := MissedBytesIssue{}.BuildIssue(reports[0].Context)
	require.NoError(t, err)
	assert.Equal(t, "Lost at least 2.0 kB of logs from source nginx since 2026-11-17 08:00 UTC", issue.Title)
	assert.Contains(t, issue.Description, "Since 2026-11-16 08:00 UTC, ")
	assert.Contains(t, issue.Description, "at least 2 log rotations since 2026-11-17 08:00 UTC closed the file")
	assert.NotContains(t, issue.Title+issue.Description, "24 hours", "right after the restart the counts cover minutes, not a day")
	assert.Equal(t, start.Add(24*time.Hour).Format(time.RFC3339), issue.Extra.GetFields()[contextKeyCountsSince].GetStringValue())
}

// Before a day has passed, the counts cover the whole incident and say nothing
// about a window.
func TestCheck_NoWindowWithinADay(t *testing.T) {
	c := newTestChecker(t, "host-a")
	withMockClock(t, time.Date(2026, 11, 16, 8, 0, 0, 0, time.UTC))
	logsmetrics.MarkLogsAgentRunning()
	logsmetrics.RecordMissedBytes("nginx", "web", 1024)

	reports, err := c.Run()
	require.NoError(t, err)
	require.Len(t, reports, 1)
	assert.Equal(t, reports[0].Context[contextKeyStartedAt], reports[0].Context[contextKeyCountsSince], "the counts cover the whole incident")
	issue, err := MissedBytesIssue{}.BuildIssue(reports[0].Context)
	require.NoError(t, err)
	assert.NotContains(t, issue.Title, " since ")
	assert.NotContains(t, issue.Title, "at least")
	assert.Equal(t, reports[0].Context[contextKeyStartedAt], issue.Extra.GetFields()[contextKeyCountsSince].GetStringValue())
}
