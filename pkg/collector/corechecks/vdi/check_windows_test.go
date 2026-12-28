// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package vdi

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/vdi/model"
)

func testCheck() *checkImpl {
	return &checkImpl{config: instanceConfig{
		Provider:      model.ProviderAWSWorkSpaces,
		AWSWorkSpaces: &awsWorkSpacesConfig{Product: "personal"},
	}}
}

func TestConnectionAndChannelTags(t *testing.T) {
	check := testCheck()

	connectionTags := check.tagsForInstance("DCV Server Connections", "console:1")
	require.Contains(t, connectionTags, "dcv_session_id:console")
	require.Contains(t, connectionTags, "dcv_connection_id:1")

	channelTags := check.tagsForInstance("DCV Server Channels", "console:1:wsp::wadapter")
	require.Contains(t, channelTags, "dcv_session_id:console")
	require.Contains(t, channelTags, "dcv_connection_id:1")
	require.Contains(t, channelTags, "dcv_channel:wsp::wadapter")
}

func TestSessionAndImagingTags(t *testing.T) {
	check := testCheck()

	sessionTags := check.tagsForInstance("DCV Server Sessions", "console")
	require.Contains(t, sessionTags, "dcv_session_id:console")

	imagingTags := check.tagsForInstance("DCV Server Imaging", "console:nvenc")
	require.Contains(t, imagingTags, "dcv_session_id:console")
	require.Contains(t, imagingTags, "dcv_encoder:nvenc")
}

func TestTotalHasNoIdentityTags(t *testing.T) {
	tags := testCheck().tagsForInstance("DCV Server Connections", "_Total")
	require.ElementsMatch(t, []string{
		"vdi_provider:aws_workspaces",
		"vdi_protocol:dcv",
		"workspaces_product:personal",
	}, tags)
}

func TestDCVEnrichmentUsesExactSessionAndConnection(t *testing.T) {
	check := testCheck()
	enrichment := &dcvEnrichment{
		session:     &model.Session{ID: "console:1", User: "desktop-user"},
		connections: map[string]model.DesktopConnection{"7": {ConnectionID: "7", AuthenticatedUser: "dcv-user", Transport: "quic"}},
		observed:    make(map[string]bool),
	}

	tags := func(object, instance string) []string {
		return check.dcvMetricTags(registeredCounter{object: objectDefinition{object: object}}, instance, enrichment)
	}
	connection := tags("DCV Server Connections", "console:1:7")
	require.Contains(t, connection, "vdi_user:dcv-user")
	require.Contains(t, connection, "dcv_transport:quic")
	channel := tags("DCV Server Channels", "console:1:7:client:8:video")
	require.Contains(t, channel, "dcv_connection_id:7")
	require.Contains(t, channel, "dcv_channel:client:8:video")
	require.Contains(t, channel, "vdi_user:dcv-user")
	require.NotContains(t, tags("DCV Server Connections", "other:1:7"), "vdi_user:dcv-user")
	require.NotContains(t, tags("DCV Server Connections", "_Total"), "vdi_user:dcv-user")
	require.Equal(t, map[string]bool{"console:1:7": true, "other:1:7": false}, enrichment.observed)

	imaging := tags("DCV Server Imaging", "console:1:nvenc")
	require.Contains(t, imaging, "dcv_session_id:console:1")
	require.Contains(t, imaging, "dcv_encoder:nvenc")
	require.Contains(t, imaging, "vdi_session_user:desktop-user")
	require.NotContains(t, imaging, "vdi_user:dcv-user")

	disabled := false
	check.config.CollectUserTags = &disabled
	require.NotContains(t, tags("DCV Server Connections", "console:1:7"), "vdi_user:dcv-user")
	require.NotContains(t, tags("DCV Server Sessions", "console:1"), "vdi_session_user:desktop-user")
}

func TestDCVSessionDurationOmitsWindowsUser(t *testing.T) {
	check := testCheck()
	enrichment := &dcvEnrichment{session: &model.Session{ID: "console", User: `CORP\desktop-user`}, observed: make(map[string]bool)}
	tags := func(counter string) []string {
		return check.dcvMetricTags(registeredCounter{object: objectDefinition{object: "DCV Server Sessions"}, def: gauge(counter, "")}, "console", enrichment)
	}

	require.NotContains(t, tags(dcvSessionDurationCounter), `vdi_session_user:CORP\desktop-user`)
	require.Contains(t, tags("Display Count"), `vdi_session_user:CORP\desktop-user`)
}

func TestDCVCounterTagsStayStableAcrossInventoryFailure(t *testing.T) {
	check := testCheck()
	counter := registeredCounter{object: objectDefinition{object: "DCV Server Connections"}, def: counterDefinition{kind: monotonicCountMetric}}
	enrichment := &dcvEnrichment{
		session:     &model.Session{ID: "console:1"},
		connections: map[string]model.DesktopConnection{"7": {AuthenticatedUser: "dcv-user", Transport: "quic"}},
		observed:    make(map[string]bool),
	}
	require.Equal(t, check.dcvMetricTags(counter, "console:1:7", nil), check.dcvMetricTags(counter, "console:1:7", enrichment))
	require.Equal(t, map[string]bool{"console:1:7": true}, enrichment.observed)
}

func TestDCVAmbiguousCounterInstanceTagsStayStable(t *testing.T) {
	check := testCheck()
	check.inventoryClient = &systemProbeInventoryClient{}
	enrichment := &dcvEnrichment{session: &model.Session{ID: "console:1"}}
	for object, instance := range map[string]string{
		"DCV Server Imaging":  "console:1:nvenc",
		"DCV Server Channels": "console:1:7:client:8:video",
	} {
		counter := registeredCounter{object: objectDefinition{object: object}, def: counterDefinition{kind: monotonicCountMetric}}
		tags := check.dcvMetricTags(counter, instance, nil)
		require.Equal(t, tags, check.dcvMetricTags(counter, instance, enrichment))
		require.ElementsMatch(t, append(check.baseTags(), "dcv_instance:"+instance), tags)
	}
}

func TestDCVUnusableInventorySuppressesEnrichment(t *testing.T) {
	const unavailable = "DCV inventory is unavailable, incomplete, or stale"
	session := model.Session{ID: "console:1", Connections: []model.DesktopConnection{{ConnectionID: "7", AuthenticatedUser: "dcv-user"}}}
	ok := model.SourceStatus{Status: model.StatusOK}
	for _, test := range []struct {
		name       string
		err        error
		age        time.Duration
		providers  map[string]model.ProviderInventory
		startedAgo time.Duration
		status     servicecheck.ServiceCheckStatus
		message    string
	}{
		{name: "transport failure", err: errors.New("named pipe unavailable"), status: servicecheck.ServiceCheckCritical, message: unavailable},
		{name: "stale snapshot", age: 20 * time.Second, status: servicecheck.ServiceCheckCritical, message: unavailable,
			providers: map[string]model.ProviderInventory{model.ProviderAWSWorkSpaces: {SourceStatus: ok, Sessions: []model.Session{session}}}},
		{name: "future snapshot", age: -10 * time.Second, status: servicecheck.ServiceCheckCritical, message: unavailable,
			providers: map[string]model.ProviderInventory{model.ProviderAWSWorkSpaces: {SourceStatus: ok, Sessions: []model.Session{session}}}},
		{name: "missing provider", status: servicecheck.ServiceCheckCritical, message: unavailable,
			providers: map[string]model.ProviderInventory{}},
		{name: "multiple sessions", status: servicecheck.ServiceCheckCritical, message: unavailable,
			providers: map[string]model.ProviderInventory{model.ProviderAWSWorkSpaces: {SourceStatus: ok, Sessions: []model.Session{session, {ID: "console:2"}}}}},
		{name: "partial snapshot", status: servicecheck.ServiceCheckCritical, message: "could not verify the Windows console user",
			providers: map[string]model.ProviderInventory{model.ProviderAWSWorkSpaces: {
				SourceStatus: model.SourceStatus{Status: model.StatusPartial, Error: "could not verify the Windows console user"},
				Sessions:     []model.Session{session},
			}}},
		{name: "within stale TTL", err: errors.New("named pipe unavailable"), startedAgo: time.Minute, status: servicecheck.ServiceCheckWarning, message: unavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			check := testCheck()
			now := time.Now().UTC()
			check.now = func() time.Time { return now }
			check.startedAt = now.Add(-10 * time.Minute)
			if test.startedAgo != 0 {
				check.startedAt = now.Add(-test.startedAgo)
			}
			check.inventoryClient = fakeAVDInventory{err: test.err, response: model.InventoryResponse{
				CollectedAt: now.Add(-test.age),
				Providers:   test.providers,
			}}
			s := mocksender.NewMockSender(t, "vdi-dcv-test")
			s.On("ServiceCheck", "vdi.session_enrichment.health", test.status, "", check.baseTags(), test.message).Return().Once()

			require.Nil(t, check.readDCVInventory(s))
			require.True(t, check.lastFreshAt.IsZero(), "unusable inventory must not refresh the stale TTL")
			s.AssertNumberOfCalls(t, "Gauge", 0)
			s.AssertExpectations(t)
		})
	}
}

func TestDCVSignedOutConsoleReportsZeroSessions(t *testing.T) {
	now := time.Now().UTC()
	check := testCheck()
	check.now = func() time.Time { return now }
	// The DCV console session has no Windows logon and no connection.
	check.inventoryClient = fakeAVDInventory{response: model.InventoryResponse{
		CollectedAt: now.Add(-time.Second),
		Providers: map[string]model.ProviderInventory{model.ProviderAWSWorkSpaces: {
			SourceStatus: model.SourceStatus{Status: model.StatusOK},
			Sessions:     []model.Session{{ID: "console"}},
		}},
	}}
	s := mocksender.NewMockSender(t, "vdi-dcv-test")

	enrichment := check.readDCVInventory(s)
	require.NotNil(t, enrichment)
	base := check.baseTags()
	s.On("ServiceCheck", "vdi.session_enrichment.health", servicecheck.ServiceCheckOK, "", base, "").Return().Once()
	s.On("Gauge", "vdi.session.count", 0.0, "", base).Return().Once()
	check.submitDCVCoverage(s, enrichment)
	s.AssertExpectations(t)
}

func TestDCVConnectionAtSignInScreenReportsZeroSessions(t *testing.T) {
	now := time.Now().UTC()
	check := testCheck()
	check.now = func() time.Time { return now }
	// The DCV session has a connection but no Windows logon.
	check.inventoryClient = fakeAVDInventory{response: model.InventoryResponse{
		CollectedAt: now.Add(-time.Second),
		Providers: map[string]model.ProviderInventory{model.ProviderAWSWorkSpaces: {
			SourceStatus: model.SourceStatus{Status: model.StatusOK},
			Sessions: []model.Session{{ID: "console", Connections: []model.DesktopConnection{
				{ConnectionID: "7", AuthenticatedUser: "dcv-user", Transport: "quic"},
			}}},
		}},
	}}
	s := mocksender.NewMockSender(t, "vdi-dcv-test")

	enrichment := check.readDCVInventory(s)
	require.NotNil(t, enrichment)
	connectionGauge := registeredCounter{object: objectDefinition{object: "DCV Server Connections"}, def: gauge("Latency", "")}
	connectionTags := check.dcvMetricTags(connectionGauge, "console:7", enrichment)
	require.Contains(t, connectionTags, "vdi_user:dcv-user")
	sessionTags := check.dcvMetricTags(registeredCounter{object: objectDefinition{object: "DCV Server Sessions"}, def: gauge("Display Count", "")}, "console", enrichment)
	require.False(t, slices.ContainsFunc(sessionTags, func(tag string) bool { return strings.HasPrefix(tag, "vdi_session_user:") }))

	base := check.baseTags()
	connected := append(slices.Clone(base), "dcv_session_id:console", "dcv_connection_id:7", "vdi_user:dcv-user", "dcv_transport:quic")
	s.On("Gauge", "vdi.connection.discovered", 1.0, "", base).Return().Once()
	s.On("Gauge", "vdi.connection.enriched", 1.0, "", base).Return().Once()
	s.On("Gauge", "vdi.connection.enrichment_coverage", 100.0, "", base).Return().Once()
	s.On("ServiceCheck", "vdi.session_enrichment.health", servicecheck.ServiceCheckOK, "", base, "").Return().Once()
	s.On("Gauge", "vdi.connection.connected", 1.0, "", connected).Return().Once()
	s.On("Gauge", "vdi.session.count", 0.0, "", base).Return().Once()
	check.submitDCVCoverage(s, enrichment)
	s.AssertExpectations(t)
}

func TestDCVCoverageAndConnectionMetrics(t *testing.T) {
	now := time.Now().UTC()
	collectedAt := now.Add(-2 * time.Second)
	connectedAt := collectedAt.Add(-time.Minute)
	at := func(value time.Time) *time.Time { return &value }
	windowsSessionID := uint32(2)
	inventory := model.InventoryResponse{
		CollectedAt: collectedAt,
		Providers: map[string]model.ProviderInventory{model.ProviderAWSWorkSpaces: {
			SourceStatus: model.SourceStatus{Status: model.StatusOK},
			Sessions: []model.Session{{ID: "console:1", WindowsSessionID: &windowsSessionID, Connections: []model.DesktopConnection{
				{
					ConnectionID: "7", AuthenticatedUser: "dcv-user", Transport: "quic",
					ConnectedAt: at(connectedAt), FirstFrameAt: at(connectedAt.Add(1500 * time.Millisecond)),
					LastInteractionAt: at(collectedAt.Add(-30 * time.Second)),
				},
				{
					// Out-of-range timestamps must not produce negative durations.
					ConnectionID: "9", Transport: "tcp",
					ConnectedAt: at(connectedAt), FirstFrameAt: at(connectedAt.Add(-time.Second)),
					LastInteractionAt: at(collectedAt.Add(time.Minute)),
				},
			}}},
		}},
	}

	for _, collectSessionTags := range []bool{true, false} {
		t.Run("collect_session_tags="+strconv.FormatBool(collectSessionTags), func(t *testing.T) {
			check := testCheck()
			check.now = func() time.Time { return now }
			check.config.CollectSessionTags = &collectSessionTags
			check.inventoryClient = fakeAVDInventory{response: inventory}
			s := mocksender.NewMockSender(t, "vdi-dcv-test")

			enrichment := check.readDCVInventory(s)
			require.NotNil(t, enrichment)
			require.True(t, now.Equal(check.lastFreshAt), "usable inventory must refresh the stale TTL")
			for _, instance := range []string{"console:1:7", "console:1:9"} {
				check.dcvMetricTags(registeredCounter{object: objectDefinition{object: "DCV Server Connections"}}, instance, enrichment)
			}

			base := check.baseTags()
			s.On("Gauge", "vdi.connection.discovered", 2.0, "", base).Return().Once()
			s.On("Gauge", "vdi.connection.enriched", 1.0, "", base).Return().Once()
			s.On("Gauge", "vdi.connection.enrichment_coverage", 50.0, "", base).Return().Once()
			s.On("ServiceCheck", "vdi.session_enrichment.health", servicecheck.ServiceCheckWarning, "", base,
				"Some DCV counter instances could not be matched to an authenticated connection").Return().Once()
			s.On("Gauge", "vdi.session.count", 1.0, "", base).Return().Once()
			if collectSessionTags {
				matched := append(slices.Clone(base), "dcv_session_id:console:1", "dcv_connection_id:7", "vdi_user:dcv-user", "dcv_transport:quic")
				unmatched := append(slices.Clone(base), "dcv_session_id:console:1", "dcv_connection_id:9", "dcv_transport:tcp")
				s.On("Gauge", "vdi.connection.connected", 1.0, "", matched).Return().Once()
				s.On("Gauge", "vdi.connection.connected", 1.0, "", unmatched).Return().Once()
				s.On("Gauge", "vdi.connection.idle_time", 30.0, "", matched).Return().Once()
				s.On("Gauge", "vdi.connection.time_to_first_frame", 1.5, "", matched).Return().Once()
			}

			check.submitDCVCoverage(s, enrichment)
			s.AssertExpectations(t)
		})
	}
}
