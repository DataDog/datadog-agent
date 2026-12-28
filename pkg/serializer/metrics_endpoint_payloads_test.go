// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test && zlib

package serializer

import (
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	forwarder "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/resolver"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	metricscompressionimpl "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	metricsserializer "github.com/DataDog/datadog-agent/pkg/serializer/internal/metrics"
)

const (
	routingPrimary   = "https://primary.example"
	routingSecondary = "https://secondary.example"
	routingEmpty     = "https://empty.example"
	routingNoMatch   = "https://no-match.example"
)

type routedMetric struct {
	name   string
	source metrics.MetricSource
}

// sendRoutedMetrics sends metrics through a serializer whose endpoints have
// routing policies, and returns the decompressed payloads per endpoint.
func sendRoutedMetrics(t *testing.T, version string, sketch bool, dogstatsdOnly bool, sent []routedMetric) map[string][]byte {
	t.Helper()
	cfg := configmock.New(t)
	cfg.SetInTest("dd_url", routingPrimary)
	cfg.SetInTest("api_key", "fake-key")
	cfg.SetInTest("additional_endpoints", map[string][]string{routingSecondary: {"fake-key"}, routingEmpty: {"fake-key"}, routingNoMatch: {"fake-key"}})
	cfg.SetInTest("use_v2_api.series", version != "v1")
	cfg.SetInTest("use_v3_api.series.enabled", strconv.FormatBool(version == "v3"))
	cfg.SetInTest("use_v3_api.distributions.enabled", strconv.FormatBool(version == "v3"))
	cfg.SetInTest("serializer_compressor_kind", "zstd")
	cfg.SetInTest(configutils.MetricsEndpointRoutingKey+".metric_allowlist", map[string][]string{routingSecondary: {"critical.slo", "normalized_metric", "literal-name"}, routingEmpty: {}, routingNoMatch: {"never.sent"}})
	cfg.SetInTest(configutils.MetricsEndpointRoutingKey+".metric_prefix_allowlist", map[string][]string{routingSecondary: {"billing."}})
	cfg.SetInTest(configutils.MetricsEndpointRoutingKey+".dogstatsd_only", dogstatsdOnly)
	descriptors, err := configutils.GetMultipleEndpoints(cfg)
	require.NoError(t, err)
	resolvers, err := resolver.NewSingleDomainResolvers2(descriptors)
	require.NoError(t, err)
	var rs []resolver.DomainResolver
	for _, r := range resolvers {
		rs = append(rs, r)
	}
	f := &forwarder.MockedForwarder{}
	f.On("GetDomainResolvers").Return(rs)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: cfg}).Comp
	routing, err := configutils.ReadMetricsEndpointRouting(cfg)
	require.NoError(t, err)
	s := NewSerializerWithEndpointRouting(f, nil, compressor, cfg, logmock.New(t), "host", routing)
	// Config changes must not affect an existing serializer.
	cfg.SetInTest(configutils.MetricsEndpointRoutingKey+".metric_allowlist", map[string][]string{})
	cfg.SetInTest(configutils.MetricsEndpointRoutingKey+".metric_prefix_allowlist", map[string][]string{})
	cfg.SetInTest(configutils.MetricsEndpointRoutingKey+".dogstatsd_only", !dogstatsdOnly)
	received := map[string][]byte{}
	f.On("SubmitTransaction", mock.Anything).Run(func(args mock.Arguments) {
		tx := args.Get(0).(*transaction.HTTPTransaction)
		payload, err := s.Strategy.Decompress(tx.Payload.GetContent())
		require.NoError(t, err)
		name := tx.Resolver.(resolver.DomainResolver).GetConfigName()
		received[name] = append(received[name], payload...)
		kind := metricsKindSeries
		if sketch {
			kind = metricsKindSketches
		}
		format, contentType := metricsserializer.FormatV2, "application/x-protobuf"
		switch version {
		case "v1":
			format, contentType = metricsserializer.FormatV1, "application/json"
		case "v3":
			format = metricsserializer.FormatV3
		}
		require.Equal(t, metricsEndpointFor(kind, format), tx.Endpoint)
		require.Equal(t, contentType, tx.Headers.Get("Content-Type"))
	}).Return(nil)
	if sketch {
		source := metrics.NewSketchesSourceTest()
		for i, m := range sent {
			ss := metricsserializer.Makeseries(i)
			ss.Name = m.name
			ss.Source = m.source
			source.Append(ss)
		}
		err = s.SendSketch(source)
	} else {
		var series metrics.Series
		for _, m := range sent {
			series = append(series, &metrics.Serie{Name: m.name, Source: m.source, MType: metrics.APIGaugeType, Points: []metrics.Point{{Ts: 1759241515, Value: 2}}, Host: "host"})
		}
		err = s.SendIterableSeries(metricsserializer.CreateSerieSource(series))
	}
	require.NoError(t, err)
	f.AssertExpectations(t)
	return received
}

func TestEndpointMetricRoutingPayloads(t *testing.T) {
	for _, version := range []string{"v1", "v2", "v3"} {
		for _, sketch := range []bool{false, true} {
			if version == "v1" && sketch {
				continue // sketches have no v1 format
			}
			t.Run(fmt.Sprintf("%s/sketch=%t", version, sketch), func(t *testing.T) {
				allNames := []string{"critical.slo", "billing.latency", "normalized-metric", "other.metric", "literal-name"}
				var sent []routedMetric
				for _, name := range allNames {
					sent = append(sent, routedMetric{name: name, source: metrics.MetricSourceDocker})
				}
				received := sendRoutedMetrics(t, version, sketch, false, sent)
				// Fixture names occur only in metric-name fields.
				for i, name := range allNames {
					require.Contains(t, string(received[routingPrimary]), name)
					require.NotContains(t, string(received[routingNoMatch]), name)
					if i < 3 {
						require.Contains(t, string(received[routingSecondary]), name)
					} else {
						require.NotContains(t, string(received[routingSecondary]), name)
					}
				}
				require.NotContains(t, received, routingEmpty)
			})
		}
	}
}

func TestEndpointMetricRoutingPayloadsDogstatsdOnly(t *testing.T) {
	for _, version := range []string{"v1", "v2", "v3"} {
		for _, sketch := range []bool{false, true} {
			if version == "v1" && sketch {
				continue // sketches have no v1 format
			}
			t.Run(fmt.Sprintf("%s/sketch=%t", version, sketch), func(t *testing.T) {
				received := sendRoutedMetrics(t, version, sketch, true, []routedMetric{
					{"critical.slo", metrics.MetricSourceDogstatsd},
					{"dogstatsd.unlisted", metrics.MetricSourceDogstatsd},
					{"jmx.unlisted", metrics.MetricSourceJmxCustom},
					{"check.unlisted", metrics.MetricSourceDocker},
					{"unknown.unlisted", metrics.MetricSourceUnknown},
				})
				// Fixture names occur only in metric-name fields.
				expected := map[string][]string{
					routingPrimary:   {"critical.slo", "dogstatsd.unlisted", "jmx.unlisted", "check.unlisted", "unknown.unlisted"},
					routingSecondary: {"critical.slo", "check.unlisted", "unknown.unlisted"},
					routingNoMatch:   {"check.unlisted", "unknown.unlisted"},
					routingEmpty:     {"check.unlisted", "unknown.unlisted"},
				}
				for endpoint, names := range expected {
					for _, name := range []string{"critical.slo", "dogstatsd.unlisted", "jmx.unlisted", "check.unlisted", "unknown.unlisted"} {
						if slices.Contains(names, name) {
							require.Contains(t, string(received[endpoint]), name, endpoint)
						} else {
							require.NotContains(t, string(received[endpoint]), name, endpoint)
						}
					}
				}
			})
		}
	}
}
