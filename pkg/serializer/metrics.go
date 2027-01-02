// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/endpoints"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/resolver"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/serializer/internal/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/compression"
)

type metricsKind int

const (
	metricsKindSeries metricsKind = iota
	metricsKindSketches
)

func (k metricsKind) String() string {
	switch k {
	case metricsKindSeries:
		return "series"
	case metricsKindSketches:
		return "distributions"
	default:
		panic("invalid metricsKind value")
	}
}

// metricsUseV3 decides whether a given resolver should ship the given metrics kind via the v3 intake.
func metricsUseV3(r resolver.DomainResolver, config config.Component, logger log.Component, kind metricsKind) bool {
	if r.IsMetricToVector() {
		if kind == metricsKindSeries {
			return vectorSeriesUseV3(config)
		}
		return false
	}

	endpointsKey := fmt.Sprintf("use_v3_api.%s.endpoints", kind)
	endpoints := config.GetStringMapString(endpointsKey)
	if value, ok := endpoints[r.GetConfigName()]; ok {
		key := fmt.Sprintf("%s.%q", endpointsKey, r.GetConfigName())
		return evalSeriesV3(key, value, r, logger)
	}

	enabledKey := fmt.Sprintf("use_v3_api.%s.enabled", kind)
	return evalSeriesV3(enabledKey, config.GetString(enabledKey), r, logger)
}

// zlibForcesV2 reports whether the active metrics compressor is zlib, which is incompatible
// with the v3 metrics intake.
func (s *Serializer) zlibForcesV2() bool {
	return s.Strategy.ContentEncoding() == compression.ZlibEncoding
}

// warnZlibDisablesV3 logs, once per serializer, that zlib compression is forcing
// requested v3 pipelines back to v2.
func (s *Serializer) warnZlibDisablesV3() {
	s.zlibV3WarnOnce.Do(func() {
		s.logger.Info(
			"the active metrics compressor is zlib (deflate); disabling v3 metrics intake " +
				"(use_v3_api.* settings are ignored). " +
				"Switch to zstd to use the v3 endpoint.")
	})
}

// evalSeriesV3 maps a single use_v3_api.series.enabled / endpoints[url] value onto a
// v3-vs-v2 decision for r.
func evalSeriesV3(key, value string, r resolver.DomainResolver, logger log.Component) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "1", "t", "yes", "on": // yaml truth values
		return true
	case "false", "0", "f", "no", "off": // yaml false values
		return false
	case "datadog_only":
		return configutils.IsDatadogURL(r.GetConfigName())
	}
	logger.Warnf("%s value %q is invalid, using false", key, value)
	return false
}

func vectorSeriesUseV3(config config.Component) bool {
	if config.GetBool("observability_pipelines_worker.metrics.enabled") {
		return config.GetBool("observability_pipelines_worker.metrics.use_v3_api.series")
	}
	return config.GetBool("vector.metrics.use_v3_api.series")
}

// metricsFormat picks the payload format for a resolver. use_v2_api.series set to false
// selects v1 for series on every resolver.
func (s *Serializer) metricsFormat(r resolver.DomainResolver, kind metricsKind, zlib bool) metrics.PayloadFormat {
	if kind == metricsKindSeries && !s.config.GetBool("use_v2_api.series") {
		return metrics.FormatV1
	}
	if !metricsUseV3(r, s.config, s.logger, kind) {
		return metrics.FormatV2
	}
	if zlib {
		s.warnZlibDisablesV3()
		return metrics.FormatV2
	}
	return metrics.FormatV3
}

func metricsEndpointFor(kind metricsKind, format metrics.PayloadFormat) transaction.Endpoint {
	switch kind {
	case metricsKindSeries:
		switch format {
		case metrics.FormatV1:
			return endpoints.V1SeriesEndpoint
		case metrics.FormatV3:
			return endpoints.V3SeriesEndpoint
		}
		return endpoints.SeriesEndpoint
	case metricsKindSketches:
		if format == metrics.FormatV3 {
			return endpoints.V3SketchSeriesEndpoint
		}
		return endpoints.SketchSeriesEndpoint
	default:
		panic("invalid metricsKind value")
	}
}

func (s *Serializer) buildPipelines(kind metricsKind) metrics.PipelineSet {
	return s.buildPipelinesWithMRF(kind, s.getFailoverAllowlist())
}

// buildPipelinesWithMRF sends to the MRF domain through mrfFilter, or leaves the MRF
// domain out when mrfFilter is nil.
func (s *Serializer) buildPipelinesWithMRF(kind metricsKind, mrfFilter metrics.Filter) metrics.PipelineSet {
	pipelines := metrics.PipelineSet{}

	autoscalingFilter := s.getAutoscalingFailoverMetrics()
	zlib := s.zlibForcesV2()

	for _, resolver := range s.Forwarder.GetDomainResolvers() {
		format := s.metricsFormat(resolver, kind, zlib)
		dest := metrics.PipelineDestination{
			Resolver: resolver,
			Endpoint: metricsEndpointFor(kind, format),
		}

		switch {
		case resolver.IsLocal():
			// Cluster agent only speaks v2
			dest.Endpoint = metricsEndpointFor(kind, metrics.FormatV2)

			if autoscalingFilter != nil && kind == metricsKindSeries {
				conf := metrics.PipelineConfig{
					Filter: autoscalingFilter,
				}
				pipelines.Add(conf, dest)
			}

		case resolver.IsMRF():
			if mrfFilter != nil {
				conf := metrics.PipelineConfig{
					Filter: mrfFilter,
					Format: format,
				}
				pipelines.Add(conf, dest)
			}

		default:
			var filter metrics.Filter = metrics.AllowAllFilter{}
			if endpointFilter, exists := s.endpointMetricFilters[resolver.GetConfigName()]; exists {
				if endpointFilter.DropsAll() {
					continue
				}
				filter = endpointFilter
			}
			conf := metrics.PipelineConfig{
				Filter: filter,
				Format: format,
			}
			pipelines.Add(conf, dest)
		}
	}

	return pipelines
}

// SketchesV2Domains returns the configured domains that sketches are sent to over the v2
// intake, which cannot carry OpenTelemetry histograms. It uses the same routing as SendSketch,
// but counts the MRF domain even while failover is off, since failover can be turned on later.
// The names are the ones matched against use_v3_api.distributions.endpoints.
func (s *Serializer) SketchesV2Domains() []string {
	var domains []string
	for conf, ctx := range s.buildPipelinesWithMRF(metricsKindSketches, metrics.AllowAllFilter{}) {
		if conf.Format != metrics.FormatV2 {
			continue
		}
		for _, dest := range ctx.Destinations {
			domains = append(domains, dest.Resolver.GetConfigName())
		}
	}
	slices.Sort(domains)
	return slices.Compact(domains)
}
