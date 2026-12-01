// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package eventplatformimpl

import (
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/DataDog/datadog-agent/comp/core/config"
	secretsnoopimpl "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	eventplatformreceiver "github.com/DataDog/datadog-agent/comp/forwarder/eventplatformreceiver/def"
	eventplatformreceivermock "github.com/DataDog/datadog-agent/comp/forwarder/eventplatformreceiver/mock"
	logshttp "github.com/DataDog/datadog-agent/comp/logs-library/client/http"
	laconfig "github.com/DataDog/datadog-agent/comp/logs/agent/config"
	logscompression "github.com/DataDog/datadog-agent/comp/serializer/logscompression/def"
	logscompressionfxmock "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx-mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

const (
	defaultUseCompression       = true
	zstdCompressionKind         = "zstd"
	defaultZstdCompressionLevel = 1
	gzipCompressionKind         = "gzip"
	defaultGzipCompressionLevel = 6
)

type EventPlatformForwarderTestSuite struct {
	suite.Suite
	config      config.Component
	receiver    eventplatformreceiver.Component
	compression logscompression.Component
}

func (suite *EventPlatformForwarderTestSuite) SetupTest() {
	suite.config = config.NewMock(suite.T())

	suite.receiver = fxutil.Test[eventplatformreceiver.Component](suite.T(), eventplatformreceivermock.MockModule())
	suite.compression = fxutil.Test[logscompression.Component](suite.T(), logscompressionfxmock.MockModule())
}

func TestEventPlatformForwarderTestSuite(t *testing.T) {
	suite.Run(t, new(EventPlatformForwarderTestSuite))
}

func (suite *EventPlatformForwarderTestSuite) TestGetPassthroughPipelinesIncludesGenresources() {
	var genresourcesDesc passthroughPipelineDesc
	found := false
	for _, desc := range getPassthroughPipelines() {
		if desc.eventType == eventplatform.EventTypeGenResources {
			genresourcesDesc = desc
			found = true
			break
		}
	}

	suite.Require().True(found)
	suite.Equal("Generic Resources", genresourcesDesc.category)
	suite.Equal(logshttp.ProtobufContentType, genresourcesDesc.contentType)
	suite.Equal("genresources.", genresourcesDesc.endpointsConfigPrefix)
	suite.Equal("resources-intake.", genresourcesDesc.hostnameEndpointPrefix)
	suite.Equal(laconfig.IntakeTrackType("genresources"), genresourcesDesc.intakeTrackType)
	suite.Equal(10, genresourcesDesc.defaultBatchMaxConcurrentSend)
	suite.Equal(5000000, genresourcesDesc.defaultBatchMaxContentSize)
	suite.Equal(1000, genresourcesDesc.defaultBatchMaxSize)
	suite.Equal(100, genresourcesDesc.defaultInputChanSize)
}

func (suite *EventPlatformForwarderTestSuite) TestGetPassthroughPipelinesIncludesAgentDiscovery() {
	var agentDiscoveryDesc passthroughPipelineDesc
	found := false
	for _, desc := range getPassthroughPipelines() {
		if desc.eventType == eventplatform.EventTypeAgentDiscovery {
			agentDiscoveryDesc = desc
			found = true
			break
		}
	}

	suite.Require().True(found)
	suite.Equal("Agent Discovery", agentDiscoveryDesc.category)
	suite.Equal(logshttp.ProtobufContentType, agentDiscoveryDesc.contentType)
	suite.Equal("config_files_discovery.forwarder.", agentDiscoveryDesc.endpointsConfigPrefix)
	suite.Equal("instrumentation-telemetry-intake.", agentDiscoveryDesc.hostnameEndpointPrefix)
	suite.Equal(laconfig.IntakeTrackType("agentdiscovery"), agentDiscoveryDesc.intakeTrackType)
	suite.Equal(0, agentDiscoveryDesc.defaultBatchMaxConcurrentSend)
	suite.Equal(5000000, agentDiscoveryDesc.defaultBatchMaxContentSize)
	suite.Equal(1000, agentDiscoveryDesc.defaultBatchMaxSize)
	suite.Equal(100, agentDiscoveryDesc.defaultInputChanSize)
	suite.False(agentDiscoveryDesc.useStreamStrategy)
}

func (suite *EventPlatformForwarderTestSuite) TestWorkloadHardeningPipelineFollowsTheHardeningFlag() {
	find := func() (passthroughPipelineDesc, bool) {
		for _, desc := range getPassthroughPipelines() {
			if desc.eventType == eventplatform.EventTypeWorkloadHardening {
				return desc, true
			}
		}
		return passthroughPipelineDesc{}, false
	}
	_, found := find()
	suite.False(found)

	suite.config.SetInTest("admission_controller.hardening.enabled", true)
	desc, found := find()
	suite.Require().True(found)
	suite.Equal(logshttp.JSONContentType, desc.contentType)
	suite.Equal("admission_controller.hardening.forwarder.", desc.endpointsConfigPrefix)
	suite.Equal("runtime-security-http-intake.logs.", desc.hostnameEndpointPrefix)
	suite.Equal(laconfig.IntakeTrackType("secinfo"), desc.intakeTrackType)
	suite.Equal(20000, desc.defaultInputChanSize)
	suite.True(pkgconfigmodel.IsDelaListEndpointsKey(desc.endpointsConfigPrefix + "additional_endpoints"))
}

func (suite *EventPlatformForwarderTestSuite) TestGetPassthroughPipelinesIncludesDataStreams() {
	var dataStreamsDesc passthroughPipelineDesc
	found := false
	for _, desc := range getPassthroughPipelines() {
		if desc.eventType == eventTypeDataStreamsMessage {
			dataStreamsDesc = desc
			found = true
			break
		}
	}

	suite.Require().True(found)
	suite.Equal("data_streams.forwarder.", dataStreamsDesc.endpointsConfigPrefix)
	suite.Equal(10, dataStreamsDesc.defaultBatchMaxConcurrentSend)
	suite.Equal(500, dataStreamsDesc.defaultInputChanSize)
	suite.Equal(500, dataStreamsDesc.effectiveInputChanSize(100))
	suite.Equal(1000, dataStreamsDesc.effectiveInputChanSize(1000))
}

func (suite *EventPlatformForwarderTestSuite) TestNewHTTPPassthroughPipelineCompression() {

	tests := []struct {
		name           string
		configSetup    func(config.Component)
		expectedKind   string
		expectedLevel  int
		useCompression bool
	}{
		{
			name: "additional endpoints",
			configSetup: func(c config.Component) {
				c.SetInTest("database_monitoring.metrics.additional_endpoints", `[{"api_key":"foo","host":"bar"}]`)
			},
			expectedKind:   gzipCompressionKind,
			expectedLevel:  defaultGzipCompressionLevel,
			useCompression: defaultUseCompression,
		},
		{
			name: "no compression",
			configSetup: func(c config.Component) {
				c.SetInTest("database_monitoring.metrics.use_compression", false)
			},
			expectedKind:   "none",
			expectedLevel:  0,
			useCompression: !defaultUseCompression,
		},
		{
			name:           "default compression",
			configSetup:    func(_ config.Component) {},
			expectedKind:   zstdCompressionKind,
			expectedLevel:  defaultZstdCompressionLevel,
			useCompression: defaultUseCompression,
		},
		{
			name: "zstd custom compression level",
			configSetup: func(c config.Component) {
				c.SetInTest("database_monitoring.metrics.compression_kind", "zstd")
				c.SetInTest("database_monitoring.metrics.zstd_compression_level", 3)
			},
			expectedKind:   zstdCompressionKind,
			expectedLevel:  3,
			useCompression: defaultUseCompression,
		},
		{
			name: "gzip compression",
			configSetup: func(c config.Component) {
				c.SetInTest("database_monitoring.metrics.compression_kind", "gzip")
			},
			expectedKind:   gzipCompressionKind,
			expectedLevel:  defaultGzipCompressionLevel,
			useCompression: defaultUseCompression,
		},
		{
			name: "gzip custom compression level",
			configSetup: func(c config.Component) {
				c.SetInTest("database_monitoring.metrics.compression_kind", "gzip")
				c.SetInTest("database_monitoring.metrics.compression_level", 8)
			},
			expectedKind:   gzipCompressionKind,
			expectedLevel:  8,
			useCompression: defaultUseCompression,
		},
		{
			name: "invalid compression",
			configSetup: func(c config.Component) {
				c.SetInTest("database_monitoring.metrics.use_compression", true)
				c.SetInTest("database_monitoring.metrics.compression_kind", "gipz")
			},
			expectedKind:   zstdCompressionKind,
			expectedLevel:  defaultZstdCompressionLevel,
			useCompression: defaultUseCompression,
		},
	}

	for _, t := range tests {
		suite.Run(t.name, func() {

			t.configSetup(suite.config)

			desc := passthroughPipelineDesc{
				// Only registered config prefixes trigger correct parsing and defaults.
				endpointsConfigPrefix: "database_monitoring.metrics.",
			}

			pipeline, err := newHTTPPassthroughPipeline(
				suite.config,
				nil,
				suite.compression,
				desc,
				nil,
				0,
				"test-hostname",
				secretsnoopimpl.NewComponent().Comp,
			)
			suite.Require().NoError(err)
			suite.Require().NotNil(pipeline)

			configKeys := laconfig.NewLogsConfigKeys(desc.endpointsConfigPrefix, suite.config)
			endpoints, err := laconfig.BuildHTTPEndpointsWithConfig(
				suite.config,
				configKeys,
				"", // hostnameEndpointPrefix not needed
				"", // intakeTrackType not needed
				"", // protocol not needed
				"", // origin not needed
			)
			suite.Require().NoError(err)

			// Check compression settings on endpoint
			suite.Equal(t.useCompression, endpoints.Main.UseCompression, "UseCompression mismatch")
			if t.useCompression {
				suite.Equal(t.expectedKind, endpoints.Main.CompressionKind, "CompressionKind mismatch")
				suite.Equal(t.expectedLevel, endpoints.Main.CompressionLevel, "CompressionLevel mismatch")
			}
		})
		suite.resetCompression()
	}
}

func (suite *EventPlatformForwarderTestSuite) TestGetECSFargateTaskARN() {
	suite.Run("returns empty when not on fargate", func() {
		// ECS_FARGATE is not set in test environment
		suite.Equal("", getECSFargateTaskARN())
	})

	suite.Run("returns empty when on fargate but metadata unavailable", func() {
		suite.T().Setenv("ECS_FARGATE", "true")
		// No ECS metadata endpoint available in test, should degrade gracefully
		suite.Equal("", getECSFargateTaskARN())
	})
}

func (suite *EventPlatformForwarderTestSuite) resetCompression() {
	// Reset compression settings to default state
	suite.config.SetInTest("database_monitoring.metrics.use_compression", true)
	suite.config.SetInTest("database_monitoring.metrics.compression_kind", "zstd")
	suite.config.SetInTest("database_monitoring.metrics.compression_level", 6)
	suite.config.SetInTest("database_monitoring.metrics.zstd_compression_level", defaultZstdCompressionLevel)
	suite.config.SetInTest("database_monitoring.metrics.additional_endpoints", "{}")

}
