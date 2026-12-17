// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package vdi

import (
	"testing"

	"github.com/stretchr/testify/require"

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
