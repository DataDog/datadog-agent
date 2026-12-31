// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package dogstatsdclientdropdetectorimpl

import (
	"errors"
	"testing"
	"time"

	healthplatformpayload "github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/stretchr/testify/require"

	dogstatsdclientdropdetector "github.com/DataDog/datadog-agent/comp/aggregator/dogstatsdclientdropdetector/def"
	config "github.com/DataDog/datadog-agent/comp/core/config"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	dogstatsdclientdrops "github.com/DataDog/datadog-agent/comp/healthplatform/issues/dogstatsdclientdrops"
	healthplatformstore "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	healthplatformmock "github.com/DataDog/datadog-agent/comp/healthplatform/store/mock"
	hostuuid "github.com/DataDog/datadog-agent/pkg/util/uuid"
)

const testHostname = "test-node"

type testLifecycle struct {
	hooks []compdef.Hook
}

func (l *testLifecycle) Append(hook compdef.Hook) {
	l.hooks = append(l.hooks, hook)
}

func (l *testLifecycle) start(t testing.TB) {
	t.Helper()
	for _, hook := range l.hooks {
		if hook.OnStart != nil {
			require.NoError(t, hook.OnStart(t.Context()))
		}
	}
}

func newTestComponent(t testing.TB) (*component, *healthplatformmock.Mock) {
	t.Helper()
	healthPlatform := healthplatformmock.New(t)
	return newTestComponentWithHealthPlatform(t, healthPlatform, testHostname), healthPlatform
}

func newTestComponentWithHealthPlatform(t testing.TB, healthPlatform healthplatformstore.Component, hostnameValue string) *component {
	t.Helper()
	hostname, _ := hostnamemock.NewMock(hostnamemock.MockHostname(hostnameValue))
	lifecycle := &testLifecycle{}
	provides := NewComponent(Requires{
		Lifecycle: lifecycle, Config: config.NewMockWithOverrides(t, map[string]interface{}{enabledConfig: true}), Log: logmock.New(t),
		Hostname: hostname, HealthPlatform: healthPlatform,
	})
	lifecycle.start(t)
	return provides.Comp.(*component)
}

// persistedOnlyHealthPlatform models the real store immediately after restart:
// lifecycle metadata is available, but the full active issue payload is not.
type persistedOnlyHealthPlatform struct {
	*healthplatformmock.Mock
	activeByName map[string][]string
}

type reportErrorHealthPlatform struct {
	*healthplatformmock.Mock
	issueID   string
	reportErr error
}

func (p *reportErrorHealthPlatform) ReportIssue(issue *healthplatformpayload.Issue) error {
	if issue.Id == p.issueID && p.reportErr != nil {
		return p.reportErr
	}
	return p.Mock.ReportIssue(issue)
}

func (p *persistedOnlyHealthPlatform) GetActiveIssueIDsByIssueName(issueName string) []string {
	return append([]string(nil), p.activeByName[issueName]...)
}

func useTestClock(detector *component) func(time.Duration) {
	now := time.Unix(1_700_000_000, 0)
	detector.now = func() time.Time { return now }
	return func(elapsed time.Duration) { now = now.Add(elapsed) }
}

func completeWindow(detector *component, stats clientByteStats) {
	observeClientStats(detector, dogstatsdclientdrops.ClientLibraryGo, stats)
	detector.CompleteFinalDogStatsDSerieFlush()
}

func observeClientStats(detector *component, library dogstatsdclientdrops.ClientLibrary, stats clientByteStats) {
	observeClientTransportStats(detector, library, dogstatsdclientdrops.ClientTransportUDS, stats)
}

func observeClientTransportStats(detector *component, library dogstatsdclientdrops.ClientLibrary, transport dogstatsdclientdrops.ClientTransport, stats clientByteStats) {
	for _, observation := range []struct {
		metric dogstatsdclientdropdetector.ClientByteMetric
		bytes  float64
	}{
		{metric: dogstatsdclientdropdetector.ClientByteMetricSent, bytes: stats.sent},
		{metric: dogstatsdclientdropdetector.ClientByteMetricDropped, bytes: stats.dropped},
		{metric: dogstatsdclientdropdetector.ClientByteMetricDroppedQueue, bytes: stats.droppedQueue},
		{metric: dogstatsdclientdropdetector.ClientByteMetricDroppedWriter, bytes: stats.droppedWriter},
	} {
		if observation.bytes > 0 {
			detector.ObserveClientBytes(string(library), string(transport), observation.metric, observation.bytes)
		}
	}
}

func goClientState(detector *component) *clientState {
	return detector.clientState(dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDS)
}

func TestDroppedRatioThreshold(t *testing.T) {
	ratio, violated := droppedRatio(clientByteStats{sent: 990, dropped: 10}, 0.01)
	require.Equal(t, 0.01, ratio)
	require.False(t, violated)

	ratio, violated = droppedRatio(clientByteStats{sent: 980, dropped: 20}, 0.01)
	require.Equal(t, 0.02, ratio)
	require.True(t, violated)

	ratio, violated = droppedRatio(clientByteStats{droppedQueue: 10, droppedWriter: 10}, 0.01)
	require.Zero(t, ratio)
	require.False(t, violated)
}

func TestComponentUsesConfiguredDropRatioThreshold(t *testing.T) {
	healthPlatform := healthplatformmock.New(t)
	hostname, _ := hostnamemock.NewMock(hostnamemock.MockHostname(testHostname))
	lifecycle := &testLifecycle{}
	detector := NewComponent(Requires{
		Lifecycle: lifecycle,
		Config: config.NewMockWithOverrides(t, map[string]interface{}{
			enabledConfig:               true,
			droppedRatioThresholdConfig: 0.05,
		}),
		Log:            logmock.New(t),
		Hostname:       hostname,
		HealthPlatform: healthPlatform,
	}).Comp.(*component)
	lifecycle.start(t)
	advance := useTestClock(detector)

	completeWindow(detector, clientByteStats{sent: 95, dropped: 5})
	advance(detector.unhealthyConfirmationDuration)
	completeWindow(detector, clientByteStats{sent: 95, dropped: 5})
	require.Nil(t, healthPlatform.GetIssue(goClientState(detector).issueID))

	completeWindow(detector, clientByteStats{sent: 94, dropped: 6})
	advance(detector.unhealthyConfirmationDuration)
	completeWindow(detector, clientByteStats{sent: 94, dropped: 6})
	issue := healthPlatform.GetIssue(goClientState(detector).issueID)
	require.NotNil(t, issue)
	require.Equal(t, 0.05, issue.Extra.GetFields()["dropped_ratio_threshold"].GetNumberValue())
}

func TestDropReasonBreakdown(t *testing.T) {
	unclassified, complete := (clientByteStats{dropped: 20, droppedQueue: 12, droppedWriter: 8}).dropReasonBreakdown()
	require.Zero(t, unclassified)
	require.True(t, complete)

	unclassified, complete = (clientByteStats{dropped: 20, droppedQueue: 12}).dropReasonBreakdown()
	require.Equal(t, 8.0, unclassified)
	require.False(t, complete)
}

func TestComponentIgnoresWindowBeforeStartupReconciliation(t *testing.T) {
	healthPlatform := healthplatformmock.New(t)
	hostname, _ := hostnamemock.NewMock(hostnamemock.MockHostname(testHostname))
	lifecycle := &testLifecycle{}
	detector := NewComponent(Requires{
		Lifecycle: lifecycle, Config: config.NewMockWithOverrides(t, map[string]interface{}{enabledConfig: true}), Log: logmock.New(t),
		Hostname: hostname, HealthPlatform: healthPlatform,
	}).Comp.(*component)

	completeWindow(detector, clientByteStats{sent: 98, dropped: 2})
	require.Empty(t, detector.clients)

	lifecycle.start(t)
	completeWindow(detector, clientByteStats{sent: 98, dropped: 2})
	state := goClientState(detector)
	require.True(t, state.confirmationPending)
}

func TestComponentCanBeDisabled(t *testing.T) {
	healthPlatform := healthplatformmock.New(t)
	issue, err := dogstatsdclientdrops.BuildUDSIssue(dogstatsdclientdrops.UDSDetectionContext{
		ClientLibrary:   dogstatsdclientdrops.ClientLibraryGo,
		ClientTransport: dogstatsdclientdrops.ClientTransportUDS,
		AgentHostname:   testHostname,
		DroppedRatio:    0.02,
	})
	require.NoError(t, err)
	issue.Id = dogstatsdclientdrops.UDSIssueIDForHost(dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDS, "test-uuid", testHostname)
	require.NoError(t, healthPlatform.ReportIssue(issue))

	hostname, _ := hostnamemock.NewMock(hostnamemock.MockHostname(testHostname))
	lifecycle := &testLifecycle{}
	detector := NewComponent(Requires{
		Lifecycle: lifecycle, Config: config.NewMockWithOverrides(t, map[string]interface{}{enabledConfig: false, unhealthyConfirmationWindowConfig: "0s"}), Log: logmock.New(t),
		Hostname: hostname, HealthPlatform: healthPlatform,
	}).Comp
	lifecycle.start(t)

	for range 2 {
		detector.ObserveClientBytes("go", "uds", dogstatsdclientdropdetector.ClientByteMetricSent, 98)
		detector.ObserveClientBytes("go", "uds", dogstatsdclientdropdetector.ClientByteMetricDropped, 2)
		detector.CompleteFinalDogStatsDSerieFlush()
	}
	require.Nil(t, healthPlatform.GetIssue(issue.Id))
	require.Equal(t, []string{issue.Id}, healthPlatform.ResolvedIDs())
	require.Empty(t, healthPlatform.GetActiveIssueIDsByIssueName(issue.IssueName))
}

func TestComponentReportsAndResolvesUDSDropIssue(t *testing.T) {
	detector, healthPlatform := newTestComponent(t)
	require.Equal(t, time.Minute, detector.unhealthyConfirmationDuration)
	require.Equal(t, 30*time.Minute, detector.recoveryConfirmationDuration)
	advance := useTestClock(detector)
	unhealthy := clientByteStats{sent: 980, dropped: 20, droppedQueue: 12, droppedWriter: 8}
	advance(123 * time.Millisecond)
	startedAt := detector.now().UTC().Format(time.RFC3339Nano)
	completeWindow(detector, unhealthy)

	issueID := goClientState(detector).issueID
	require.Nil(t, healthPlatform.GetIssue(issueID))

	advance(detector.unhealthyConfirmationDuration)
	completeWindow(detector, unhealthy)

	issue := healthPlatform.GetIssue(issueID)
	require.NotNil(t, issue)
	require.Equal(t, healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_LOW, issue.Severity)
	require.Equal(t, dogstatsdclientdrops.UDSIssueName(dogstatsdclientdrops.ClientLibraryGo), issue.IssueName)
	require.Contains(t, issue.Title, testHostname)
	require.Contains(t, issue.Title, "UDS")
	require.Equal(t, "uds", issue.Extra.GetFields()["client_transport"].GetStringValue())
	require.True(t, issue.Extra.GetFields()["detection_evidence_available"].GetBoolValue())
	require.Equal(t, 0.02, issue.Extra.GetFields()["dropped_ratio"].GetNumberValue())
	require.Equal(t, 24.0, issue.Extra.GetFields()["bytes_dropped_queue"].GetNumberValue())
	require.Equal(t, 16.0, issue.Extra.GetFields()["bytes_dropped_writer"].GetNumberValue())
	require.True(t, issue.Extra.GetFields()["drop_reason_breakdown_complete"].GetBoolValue())
	require.Zero(t, issue.Extra.GetFields()["bytes_dropped_unclassified"].GetNumberValue())
	require.Equal(t, 40.0, issue.Extra.GetFields()["bytes_dropped_total"].GetNumberValue())
	require.Equal(t, startedAt, issue.Extra.GetFields()["loss_started_at"].GetStringValue())
	firstDescription := issue.Description

	completeWindow(detector, clientByteStats{sent: 970, dropped: 30})
	require.Equal(t, firstDescription, healthPlatform.GetIssue(issueID).Description)
	completeWindow(detector, clientByteStats{sent: 999, dropped: 1})
	advance(activeIssueRefreshInterval)
	completeWindow(detector, clientByteStats{sent: 960, dropped: 40})
	issue = healthPlatform.GetIssue(issueID)
	require.Equal(t, 0.04, issue.Extra.GetFields()["dropped_ratio"].GetNumberValue())
	require.Equal(t, 40.0, issue.Extra.GetFields()["bytes_dropped"].GetNumberValue())
	require.Equal(t, 111.0, issue.Extra.GetFields()["bytes_dropped_total"].GetNumberValue())
	require.Equal(t, startedAt, issue.Extra.GetFields()["loss_started_at"].GetStringValue())

	completeWindow(detector, clientByteStats{sent: 700, dropped: 300})
	require.Equal(t, healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_HIGH, healthPlatform.GetIssue(issueID).Severity)
	require.Equal(t, 411.0, healthPlatform.GetIssue(issueID).Extra.GetFields()["bytes_dropped_total"].GetNumberValue())

	// Drop-reason telemetry alone is not proof that the primary ratio recovered.
	completeWindow(detector, clientByteStats{droppedQueue: 1})
	require.NotNil(t, healthPlatform.GetIssue(issueID))
	require.Empty(t, healthPlatform.ResolvedIDs())

	completeWindow(detector, clientByteStats{sent: 1000})
	advance(detector.recoveryConfirmationDuration)
	completeWindow(detector, clientByteStats{sent: 1000})

	require.Nil(t, healthPlatform.GetIssue(issueID))
	require.Equal(t, []string{issueID}, healthPlatform.ResolvedIDs())
}

func TestComponentMaintainsIndependentIssuesPerClientLibrary(t *testing.T) {
	detector, healthPlatform := newTestComponent(t)
	advance := useTestClock(detector)
	goState := detector.clientState(dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDS)
	pythonState := detector.clientState(dogstatsdclientdrops.ClientLibraryPython, dogstatsdclientdrops.ClientTransportUDS)

	for range 2 {
		observeClientStats(detector, dogstatsdclientdrops.ClientLibraryGo, clientByteStats{sent: 98, dropped: 2})
		observeClientStats(detector, dogstatsdclientdrops.ClientLibraryPython, clientByteStats{sent: 100})
		detector.CompleteFinalDogStatsDSerieFlush()
		advance(detector.unhealthyConfirmationDuration)
	}

	goIssue := healthPlatform.GetIssue(goState.issueID)
	require.NotNil(t, goIssue)
	require.Equal(t, dogstatsdclientdrops.UDSIssueName(dogstatsdclientdrops.ClientLibraryGo), goIssue.IssueName)
	require.Nil(t, healthPlatform.GetIssue(pythonState.issueID))
}

func TestComponentMaintainsIndependentIssuesPerClientTransport(t *testing.T) {
	detector, healthPlatform := newTestComponent(t)
	advance := useTestClock(detector)
	udsState := detector.clientState(dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDS)
	streamState := detector.clientState(dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDSStream)

	for range 2 {
		observeClientTransportStats(detector, dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDS, clientByteStats{sent: 98, dropped: 2})
		observeClientTransportStats(detector, dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDSStream, clientByteStats{sent: 100})
		detector.CompleteFinalDogStatsDSerieFlush()
		advance(detector.unhealthyConfirmationDuration)
	}

	require.NotNil(t, healthPlatform.GetIssue(udsState.issueID))
	require.Nil(t, healthPlatform.GetIssue(streamState.issueID))
	require.NotEqual(t, udsState.issueID, streamState.issueID)
}

func TestComponentPendingTransitionsRequireConsistentEvidence(t *testing.T) {
	detector, healthPlatform := newTestComponent(t)
	advance := useTestClock(detector)
	issueID := goClientState(detector).issueID
	observe := func(sent, dropped float64) {
		completeWindow(detector, clientByteStats{sent: sent, dropped: dropped})
	}

	observe(98, 2)
	advance(detector.unhealthyConfirmationDuration)
	observe(100, 0)
	require.Nil(t, healthPlatform.GetIssue(issueID), "a healthy window must cancel a pending open")

	startedAt := detector.now().UTC().Format(time.RFC3339Nano)
	observe(98, 2)
	advance(detector.unhealthyConfirmationDuration)
	observe(98, 2)
	require.Equal(t, 4.0, healthPlatform.GetIssue(issueID).Extra.GetFields()["bytes_dropped_total"].GetNumberValue())
	require.Equal(t, startedAt, healthPlatform.GetIssue(issueID).Extra.GetFields()["loss_started_at"].GetStringValue())

	observe(100, 0)
	advance(detector.recoveryConfirmationDuration)
	observe(98, 2)
	require.NotNil(t, healthPlatform.GetIssue(issueID), "an unhealthy window must cancel a pending resolution")

	observe(100, 0)
	advance(detector.recoveryConfirmationDuration)
	observe(100, 0)
	require.Nil(t, healthPlatform.GetIssue(issueID))

	startedAt = detector.now().UTC().Format(time.RFC3339Nano)
	observe(97, 3)
	advance(detector.unhealthyConfirmationDuration)
	observe(97, 3)
	require.Equal(t, 6.0, healthPlatform.GetIssue(issueID).Extra.GetFields()["bytes_dropped_total"].GetNumberValue())
	require.Equal(t, startedAt, healthPlatform.GetIssue(issueID).Extra.GetFields()["loss_started_at"].GetStringValue())
}

func TestComponentSparseTelemetryConfirmsTransitions(t *testing.T) {
	detector, healthPlatform := newTestComponent(t)
	advance := useTestClock(detector)
	state := goClientState(detector)

	completeWindow(detector, clientByteStats{sent: 98, dropped: 2})
	advance(detector.unhealthyConfirmationDuration)
	detector.CompleteFinalDogStatsDSerieFlush()
	require.Nil(t, healthPlatform.GetIssue(state.issueID))
	require.True(t, state.confirmationPending)

	completeWindow(detector, clientByteStats{sent: 98, dropped: 2})
	require.NotNil(t, healthPlatform.GetIssue(state.issueID))

	completeWindow(detector, clientByteStats{sent: 100})
	advance(detector.recoveryConfirmationDuration)
	detector.CompleteFinalDogStatsDSerieFlush()
	require.NotNil(t, healthPlatform.GetIssue(state.issueID))
	require.True(t, state.confirmationPending)

	completeWindow(detector, clientByteStats{sent: 100})
	require.Nil(t, healthPlatform.GetIssue(state.issueID))
}

func TestComponentReportsLossBelowThresholdWhileRecovering(t *testing.T) {
	detector, healthPlatform := newTestComponent(t)
	advance := useTestClock(detector)
	issueID := goClientState(detector).issueID
	unhealthy := clientByteStats{sent: 980, dropped: 20}
	completeWindow(detector, unhealthy)
	advance(detector.unhealthyConfirmationDuration)
	completeWindow(detector, unhealthy)
	opened := healthPlatform.GetIssue(issueID)
	require.Equal(t, 40.0, opened.Extra.GetFields()["bytes_dropped_total"].GetNumberValue())

	belowThreshold := clientByteStats{sent: 9990, dropped: 10}
	completeWindow(detector, belowThreshold)
	require.Equal(t, 40.0, healthPlatform.GetIssue(issueID).Extra.GetFields()["bytes_dropped_total"].GetNumberValue())
	advance(activeIssueRefreshInterval)
	completeWindow(detector, belowThreshold)

	refreshed := healthPlatform.GetIssue(issueID)
	require.Equal(t, 60.0, refreshed.Extra.GetFields()["bytes_dropped_total"].GetNumberValue())
	require.Equal(t, opened.Extra.GetFields()["loss_started_at"].GetStringValue(), refreshed.Extra.GetFields()["loss_started_at"].GetStringValue())
	openedExtra, refreshedExtra := opened.Extra.AsMap(), refreshed.Extra.AsMap()
	delete(openedExtra, "bytes_dropped_total")
	delete(refreshedExtra, "bytes_dropped_total")
	require.Equal(t, openedExtra, refreshedExtra)
	require.Equal(t, opened.Severity, refreshed.Severity)

	advance(detector.recoveryConfirmationDuration - activeIssueRefreshInterval)
	completeWindow(detector, clientByteStats{sent: 1000})
	require.Nil(t, healthPlatform.GetIssue(issueID), "a loss refresh must not delay recovery")
}

func TestComponentRetriesFailedIssueReport(t *testing.T) {
	issueID := dogstatsdclientdrops.UDSIssueIDForHost(dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDS, hostuuid.GetUUID(), testHostname)
	healthPlatform := &reportErrorHealthPlatform{
		Mock:      healthplatformmock.New(t),
		issueID:   issueID,
		reportErr: errors.New("report failed"),
	}
	detector := newTestComponentWithHealthPlatform(t, healthPlatform, testHostname)
	advance := useTestClock(detector)
	unhealthy := clientByteStats{sent: 98, dropped: 2}

	completeWindow(detector, unhealthy)
	advance(detector.unhealthyConfirmationDuration)
	completeWindow(detector, unhealthy)
	state := goClientState(detector)
	require.False(t, state.issueActive)
	require.True(t, state.confirmationPending)

	healthPlatform.reportErr = nil
	completeWindow(detector, unhealthy)
	require.True(t, state.issueActive)
	require.False(t, state.confirmationPending)
	require.Equal(t, 6.0, healthPlatform.GetIssue(issueID).Extra.GetFields()["bytes_dropped_total"].GetNumberValue())

	advance(activeIssueRefreshInterval)
	healthPlatform.reportErr = errors.New("refresh failed")
	completeWindow(detector, unhealthy)
	healthPlatform.reportErr = nil
	completeWindow(detector, unhealthy)
	require.Equal(t, 10.0, healthPlatform.GetIssue(issueID).Extra.GetFields()["bytes_dropped_total"].GetNumberValue())
}

func TestComponentReconcilesPersistedIssueState(t *testing.T) {
	t.Run("replaces an active issue from a stale host identity", func(t *testing.T) {
		healthPlatform := healthplatformmock.New(t)
		previousID := dogstatsdclientdrops.UDSIssueIDForHost(dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDS, "previous-host-uuid", "previous-node")
		previousIssue, err := dogstatsdclientdrops.BuildUDSIssue(dogstatsdclientdrops.UDSDetectionContext{
			ClientLibrary:   dogstatsdclientdrops.ClientLibraryGo,
			ClientTransport: dogstatsdclientdrops.ClientTransportUDS,
			AgentHostname:   testHostname,
			DroppedRatio:    0.02,
		})
		require.NoError(t, err)
		previousIssue.Id = previousID
		require.NoError(t, healthPlatform.ReportIssue(previousIssue))

		detector := newTestComponentWithHealthPlatform(t, healthPlatform, testHostname)
		state := goClientState(detector)
		require.NotEqual(t, previousID, state.issueID)
		require.NotNil(t, healthPlatform.GetIssue(state.issueID))
		require.Nil(t, healthPlatform.GetIssue(previousID))
		require.Equal(t, []string{previousID}, healthPlatform.ResolvedIDs())
		require.Empty(t, state.staleIssueIDs)
	})

	t.Run("rehydrates persisted-only issue before receiving telemetry", func(t *testing.T) {
		issueID := dogstatsdclientdrops.UDSIssueIDForHost(dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDSStream, hostuuid.GetUUID(), testHostname)
		baseStore := healthplatformmock.New(t)
		healthPlatform := &persistedOnlyHealthPlatform{
			Mock:         baseStore,
			activeByName: map[string][]string{dogstatsdclientdrops.UDSIssueName(dogstatsdclientdrops.ClientLibraryGo): {issueID}},
		}

		detector := newTestComponentWithHealthPlatform(t, healthPlatform, testHostname)
		restoredIssue := baseStore.GetIssue(issueID)
		require.NotNil(t, restoredIssue)
		require.NotContains(t, restoredIssue.Extra.GetFields(), "bytes_dropped_total")
		require.Contains(t, restoredIssue.Description, "awaiting current client telemetry")
		require.Equal(t, "uds-stream", restoredIssue.Extra.GetFields()["client_transport"].GetStringValue())
		require.False(t, restoredIssue.Extra.GetFields()["detection_evidence_available"].GetBoolValue())
		state := detector.clientState(dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDSStream)
		require.True(t, state.issueActive)
		require.True(t, state.issueNeedsRefresh)

		advance := useTestClock(detector)
		observeClientTransportStats(detector, dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDSStream, clientByteStats{sent: 100})
		detector.CompleteFinalDogStatsDSerieFlush()
		require.NotNil(t, baseStore.GetIssue(issueID), "one healthy window must not resolve a restored issue")
		advance(detector.recoveryConfirmationDuration)
		observeClientTransportStats(detector, dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDSStream, clientByteStats{sent: 100})
		detector.CompleteFinalDogStatsDSerieFlush()

		require.Nil(t, baseStore.GetIssue(issueID))
		require.Equal(t, []string{issueID}, baseStore.ResolvedIDs())
	})

	t.Run("restored total starts at the first new loss even below threshold", func(t *testing.T) {
		issueID := dogstatsdclientdrops.UDSIssueIDForHost(dogstatsdclientdrops.ClientLibraryGo, dogstatsdclientdrops.ClientTransportUDS, hostuuid.GetUUID(), testHostname)
		store := &persistedOnlyHealthPlatform{
			Mock:         healthplatformmock.New(t),
			activeByName: map[string][]string{dogstatsdclientdrops.GoUDSIssueName: {issueID}},
		}
		detector := newTestComponentWithHealthPlatform(t, store, testHostname)
		advance := useTestClock(detector)
		completeWindow(detector, clientByteStats{sent: 1000})
		require.NotContains(t, store.GetIssue(issueID).Extra.GetFields(), "bytes_dropped_total")
		advance(time.Minute)
		startedAt := detector.now().UTC().Format(time.RFC3339Nano)
		completeWindow(detector, clientByteStats{sent: 999, dropped: 1})
		advance(time.Minute)
		completeWindow(detector, clientByteStats{sent: 980, dropped: 20})
		loss := store.GetIssue(issueID).Extra.GetFields()
		require.Equal(t, 21.0, loss["bytes_dropped_total"].GetNumberValue())
		require.Equal(t, startedAt, loss["loss_started_at"].GetStringValue())
	})

	t.Run("does not resolve absent issue after restart", func(t *testing.T) {
		detector, healthPlatform := newTestComponent(t)
		advance := useTestClock(detector)

		completeWindow(detector, clientByteStats{sent: 100})
		advance(detector.recoveryConfirmationDuration)
		completeWindow(detector, clientByteStats{sent: 100})

		require.Empty(t, healthPlatform.ResolvedIDs())
	})
}
