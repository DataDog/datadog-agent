// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializer

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secretnooptypes "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl/types"
	defaultforwarder "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/def"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/endpoints"
	defaultforwarderimpl "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/resolver"
	metricscompressionimpl "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/utils"
	agentmetrics "github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/serializer/internal/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/compression"
	implzlib "github.com/DataDog/datadog-agent/pkg/util/compression/impl-zlib"
	"github.com/DataDog/datadog-agent/pkg/util/testutil"
)

func TestBuildPipelines(t *testing.T) {
	logger := logmock.New(t)
	config := configmock.New(t)

	config.SetInTest("dd_url", "http://example.test")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("use_v3_api.series.enabled", "true")

	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
	s := NewSerializer(f, nil, compressor, config, logger, "")

	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 1)

	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		dest := ctx.Destinations[0]
		assert.Equal(t, metrics.AllowAllFilter{}, conf.Filter)
		assert.Equal(t, "http://example.test", dest.Resolver.GetBaseDomain())
		assert.Equal(t, metrics.FormatV3, conf.Format)
		assert.Equal(t, endpoints.V3SeriesEndpoint, dest.Endpoint)
	}
}

func TestBuildPipelinesWithAdditionalEndpoints(t *testing.T) {
	logger := logmock.New(t)
	config := configmock.New(t)

	config.SetInTest("dd_url", "http://example.test")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("use_v3_api.series.enabled", "true")
	config.SetInTest("additional_endpoints", map[string][]string{
		"http://example.test": {"another_key"},
		"http://another.test": {"test_key"},
	})

	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
	s := NewSerializer(f, nil, compressor, config, logger, "")

	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 1)

	for conf, ctx := range pipelines {
		assert.Equal(t, metrics.AllowAllFilter{}, conf.Filter)
		require.Len(t, ctx.Destinations, 2)
		assert.Equal(t, metrics.FormatV3, conf.Format)
		urls := []string{}
		for _, dest := range ctx.Destinations {
			assert.Equal(t, endpoints.V3SeriesEndpoint, dest.Endpoint)
			urls = append(urls, dest.Resolver.GetBaseDomain())
		}
		assert.ElementsMatch(t, []string{"http://example.test", "http://another.test"}, urls)
	}
}

func TestBuildPipelinesWithAutoscalingFailover(t *testing.T) {
	logger := logmock.New(t)
	config := configmock.New(t)

	config.SetInTest("dd_url", "http://example.test")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("use_v3_api.series.enabled", "true")
	config.SetInTest("autoscaling.failover.enabled", true)
	config.SetInTest("cluster_agent.enabled", true)
	config.SetInTest("cluster_agent.url", "https://cluster.agent.svc")
	config.SetInTest("cluster_agent.auth_token", "01234567890123456789012345678901")

	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
	s := NewSerializer(f, nil, compressor, config, logger, "")

	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 2)

	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		dest := ctx.Destinations[0]

		switch dest.Resolver.GetBaseDomain() {
		case "http://example.test":
			assert.Equal(t, metrics.AllowAllFilter{}, conf.Filter)
			assert.Equal(t, metrics.FormatV3, conf.Format)
			assert.Equal(t, endpoints.V3SeriesEndpoint, dest.Endpoint)
		case "https://cluster.agent.svc":
			assert.ElementsMatch(t,
				config.GetStringSlice("autoscaling.failover.metrics"),
				conf.Filter.(metrics.MapFilter).ToList())
			assert.Equal(t, metrics.FormatV2, conf.Format)
			assert.Equal(t, endpoints.SeriesEndpoint, dest.Endpoint)
		default:
			t.Fatal("unexpected destination address")
		}
	}
}

// Autoscaling failover with no metrics configured does not send anything to the failover endpoint.
func TestBuildPipelinesWithAutoscalingFailoverEmptyList(t *testing.T) {
	logger := logmock.New(t)
	config := configmock.New(t)

	config.SetInTest("dd_url", "http://example.test")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("use_v3_api.series.enabled", "true")
	config.SetInTest("autoscaling.failover.enabled", true)
	config.SetInTest("autoscaling.failover.metrics", []string{})
	config.SetInTest("cluster_agent.enabled", true)
	config.SetInTest("cluster_agent.url", "https://cluster.agent.svc")
	config.SetInTest("cluster_agent.auth_token", "01234567890123456789012345678901")

	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
	s := NewSerializer(f, nil, compressor, config, logger, "")

	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 1)

	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		dest := ctx.Destinations[0]
		assert.Equal(t, metrics.AllowAllFilter{}, conf.Filter)
		assert.Equal(t, "http://example.test", dest.Resolver.GetBaseDomain())
		assert.Equal(t, metrics.FormatV3, conf.Format)
		assert.Equal(t, endpoints.V3SeriesEndpoint, dest.Endpoint)
	}
}

func TestBuildPipelinesWithMRFInactive(t *testing.T) {
	logger := logmock.New(t)
	config := configmock.New(t)

	config.SetInTest("dd_url", "http://example.test")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("use_v3_api.series.enabled", "true")
	config.SetInTest("multi_region_failover.enabled", true)
	config.SetInTest("multi_region_failover.dd_url", "http://mrf.example.test")

	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
	s := NewSerializer(f, nil, compressor, config, logger, "")

	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 1)

	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		dest := ctx.Destinations[0]
		assert.Equal(t, metrics.FormatV3, conf.Format)
		assert.Equal(t, endpoints.V3SeriesEndpoint, dest.Endpoint)

		switch dest.Resolver.GetBaseDomain() {
		case "http://example.test":
			assert.Equal(t, metrics.AllowAllFilter{}, conf.Filter)
		default:
			t.Fatal("unexpected destination address")
		}
	}
}

func TestBuildPipelinesWithMRFActive(t *testing.T) {
	logger := logmock.New(t)
	config := configmock.New(t)

	config.SetInTest("dd_url", "http://example.test")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("use_v3_api.series.enabled", "true")
	config.SetInTest("multi_region_failover.enabled", true)
	config.SetInTest("multi_region_failover.failover_metrics", true)
	config.SetInTest("multi_region_failover.dd_url", "http://mrf.example.test")

	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
	s := NewSerializer(f, nil, compressor, config, logger, "")

	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 1)

	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 2)
		assert.Equal(t, metrics.FormatV3, conf.Format)
		for _, dest := range ctx.Destinations {
			assert.Equal(t, endpoints.V3SeriesEndpoint, dest.Endpoint)

			switch dest.Resolver.GetBaseDomain() {
			case "http://example.test":
				assert.Equal(t, metrics.AllowAllFilter{}, conf.Filter)
			case "http://mrf.example.test":
				assert.Equal(t, metrics.AllowAllFilter{}, conf.Filter)
			default:
				t.Fatal("unexpected destination address")
			}
		}
	}
}

func TestBuildPipelinesWithMRFActiveFilter(t *testing.T) {
	logger := logmock.New(t)
	config := configmock.New(t)

	config.SetInTest("dd_url", "http://example.test")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("use_v3_api.series.enabled", "true")
	config.SetInTest("multi_region_failover.enabled", true)
	config.SetInTest("multi_region_failover.failover_metrics", true)
	config.SetInTest("multi_region_failover.metric_allowlist", []string{"datadog.agent.running"})
	config.SetInTest("multi_region_failover.dd_url", "http://mrf.example.test")

	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
	s := NewSerializer(f, nil, compressor, config, logger, "")

	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 2)

	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		dest := ctx.Destinations[0]
		assert.Equal(t, metrics.FormatV3, conf.Format)
		assert.Equal(t, endpoints.V3SeriesEndpoint, dest.Endpoint)

		switch dest.Resolver.GetBaseDomain() {
		case "http://example.test":
			assert.Equal(t, metrics.AllowAllFilter{}, conf.Filter)
		case "http://mrf.example.test":
			assert.Equal(t,
				config.GetStringSlice("multi_region_failover.metric_allowlist"),
				conf.Filter.(metrics.MapFilter).ToList())
		default:
			t.Fatal("unexpected destination address")
		}
	}
}

// With use_v2_api.series disabled, series go out as v1 on every resolver except the
// cluster agent, with the same per-destination filters as v2 and v3.
func TestBuildPipelinesSeriesV1(t *testing.T) {
	for _, zlib := range []bool{false, true} {
		t.Run(map[bool]string{false: "zstd", true: "zlib"}[zlib], func(t *testing.T) {
			logger := logmock.New(t)
			config := configmock.New(t)
			config.SetInTest("dd_url", "http://example.test")
			config.SetInTest("api_key", "test_key")
			config.SetInTest("use_v2_api.series", false)
			config.SetInTest("use_v3_api.series.enabled", "true")
			config.SetInTest("use_v3_api.distributions.enabled", "true")
			config.SetInTest("additional_endpoints", map[string][]string{
				"http://another.test": {"test_key"},
			})
			config.SetInTest("multi_region_failover.enabled", true)
			config.SetInTest("multi_region_failover.failover_metrics", true)
			config.SetInTest("multi_region_failover.metric_allowlist", []string{"datadog.agent.running"})
			config.SetInTest("multi_region_failover.dd_url", "http://mrf.example.test")
			config.SetInTest("autoscaling.failover.enabled", true)
			config.SetInTest("cluster_agent.enabled", true)
			config.SetInTest("cluster_agent.url", "https://cluster.agent.svc")
			config.SetInTest("cluster_agent.auth_token", "01234567890123456789012345678901")

			f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
			require.NoError(t, err)
			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
			if zlib {
				compressor = implzlib.New()
			}
			s := NewSerializer(f, nil, compressor, config, logger, "")

			got := map[string]metrics.PipelineConfig{}
			for conf, ctx := range s.buildPipelines(metricsKindSeries) {
				for _, dest := range ctx.Destinations {
					domain := dest.Resolver.GetBaseDomain()
					got[domain] = conf
					if conf.Format == metrics.FormatV1 {
						assert.Equal(t, endpoints.V1SeriesEndpoint, dest.Endpoint, domain)
					} else {
						assert.Equal(t, endpoints.SeriesEndpoint, dest.Endpoint, domain)
					}
				}
			}
			require.Len(t, got, 4)

			assert.Equal(t, metrics.PipelineConfig{Filter: metrics.AllowAllFilter{}, Format: metrics.FormatV1}, got["http://example.test"])
			assert.Equal(t, metrics.PipelineConfig{Filter: metrics.AllowAllFilter{}, Format: metrics.FormatV1}, got["http://another.test"])
			assert.Equal(t, metrics.FormatV1, got["http://mrf.example.test"].Format)
			assert.Equal(t, []string{"datadog.agent.running"}, got["http://mrf.example.test"].Filter.(metrics.MapFilter).ToList())
			assert.Equal(t, metrics.FormatV2, got["https://cluster.agent.svc"].Format)
			assert.ElementsMatch(t,
				config.GetStringSlice("autoscaling.failover.metrics"),
				got["https://cluster.agent.svc"].Filter.(metrics.MapFilter).ToList())

			wantSketches := metrics.FormatV3
			if zlib {
				wantSketches = metrics.FormatV2
			}
			for conf := range s.buildPipelines(metricsKindSketches) {
				assert.Equal(t, wantSketches, conf.Format, "use_v2_api.series must not affect sketches")
			}
		})
	}
}

func TestBuildPipelinesSketches(t *testing.T) {
	logger := logmock.New(t)
	config := configmock.New(t)

	config.SetInTest("dd_url", "http://example.test")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("autoscaling.failover.enabled", true)
	config.SetInTest("cluster_agent.enabled", true)
	config.SetInTest("cluster_agent.url", "https://cluster.agent.svc")
	config.SetInTest("cluster_agent.auth_token", "01234567890123456789012345678901")

	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
	s := NewSerializer(f, nil, compressor, config, logger, "")

	pipelines := s.buildPipelines(metricsKindSketches)
	require.Len(t, pipelines, 1)

	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		dest := ctx.Destinations[0]
		assert.Equal(t, metrics.AllowAllFilter{}, conf.Filter)
		assert.Equal(t, "http://example.test", dest.Resolver.GetBaseDomain())
		assert.Equal(t, endpoints.SketchSeriesEndpoint, dest.Endpoint)
	}
}

func TestEndpointMetricRoutingSitePrimaryWithMetricsOverride(t *testing.T) {
	for _, prefix := range []string{"vector", "observability_pipelines_worker"} {
		t.Run(prefix, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("site", "us5.datadoghq.com")
			cfg.SetInTest("api_key", "fake-key")
			cfg.SetInTest(prefix+".metrics.enabled", true)
			cfg.SetInTest(prefix+".metrics.url", "http://worker.example")
			cfg.SetInTest(utils.MetricsEndpointRoutingKey+".metric_allowlist", map[string][]string{utils.GetInfraEndpoint(cfg): {"keep"}})
			s := newV3Serializer(t, cfg)
			pipelines := s.buildPipelines(metricsKindSeries)
			require.Len(t, pipelines, 1)
			for conf, context := range pipelines {
				require.Len(t, context.Destinations, 1)
				destination := context.Destinations[0]
				require.Equal(t, utils.GetInfraEndpoint(cfg), destination.Resolver.GetConfigName())
				require.Equal(t, "http://worker.example", destination.Resolver.Resolve(destination.Endpoint))
				require.True(t, conf.Filter.Filter(&agentmetrics.Serie{Name: "keep"}))
				require.False(t, conf.Filter.Filter(&agentmetrics.Serie{Name: "drop"}))
			}
		})
	}
}

// newV3Serializer builds a serializer for the use_v3_api routing tests.
func newV3Serializer(t *testing.T, config model.BuildableConfig) *Serializer {
	t.Helper()
	logger := logmock.New(t)
	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
	routing, err := utils.ReadMetricsEndpointRouting(config)
	require.NoError(t, err)
	return NewSerializerWithEndpointRouting(f, nil, compressor, config, logger, "", routing)
}

// TestSeriesV3ModeFalse covers the "fully opt out" case: setting enabled=false forces v2
// for every resolver, including Datadog destinations.
func TestSeriesV3ModeFalse(t *testing.T) {
	config := configmock.New(t)
	config.SetInTest("dd_url", "https://app.datadoghq.com")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("use_v3_api.series.enabled", "false")

	s := newV3Serializer(t, config)
	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 1)
	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		assert.Equal(t, metrics.FormatV2, conf.Format)
		assert.Equal(t, endpoints.SeriesEndpoint, ctx.Destinations[0].Endpoint)
	}
}

// TestSeriesV3ModeDatadogOnly covers the safety-net mode: v3 for resolvers that resolve to
// a Datadog URL, v2 for everything else. The Datadog resolver tracks its config URL
// verbatim, so we must rely on Resolve(SeriesEndpoint) (and ddURLRegexp) rather than the
// raw configName here.
func TestSeriesV3ModeDatadogOnly(t *testing.T) {
	config := configmock.New(t)
	config.SetInTest("dd_url", "https://app.datadoghq.com")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("use_v3_api.series.enabled", "datadog_only")
	config.SetInTest("additional_endpoints", map[string][]string{
		"http://my-proxy.example.test": {"alt_key"},
	})

	s := newV3Serializer(t, config)
	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 2)

	testutil.ElementsMatchFn(t, maps.All(pipelines),
		// Datadog URL uses v3 under datadog_only
		func(t require.TestingT, conf metrics.PipelineConfig, ctx *metrics.PipelineContext) {
			require.Len(t, ctx.Destinations, 1)
			dest := ctx.Destinations[0]
			require.Equal(t, "https://app.datadoghq.com", dest.Resolver.GetConfigName())
			require.Equal(t, metrics.FormatV3, conf.Format, "Datadog URL must use v3 under datadog_only")
			require.Equal(t, endpoints.V3SeriesEndpoint, dest.Endpoint)
		},
		// third-party URL stays on v2 under datadog_only
		func(t require.TestingT, conf metrics.PipelineConfig, ctx *metrics.PipelineContext) {
			require.Len(t, ctx.Destinations, 1)
			dest := ctx.Destinations[0]
			require.Equal(t, "http://my-proxy.example.test", dest.Resolver.GetConfigName())
			require.Equal(t, metrics.FormatV2, conf.Format, "third-party URL must stay on v2 under datadog_only")
			require.Equal(t, endpoints.SeriesEndpoint, dest.Endpoint)
		},
	)
}

// TestSeriesV3PerURLOverride covers `use_v3_api.series.endpoints`: a specific URL can
// be pinned back to v2 without affecting other resolvers.
func TestSeriesV3PerURLOverride(t *testing.T) {
	config := configmock.New(t)
	config.SetInTest("dd_url", "https://app.datadoghq.com")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("additional_endpoints", map[string][]string{
		"http://third-party.example.test": {"alt_key"},
	})
	config.SetInTest("use_v3_api.series.endpoints", map[string]string{
		"http://third-party.example.test": "false",
	})

	s := newV3Serializer(t, config)
	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 2)

	testutil.ElementsMatchFn(t, maps.All(pipelines),
		// default datadog_only enables v3 for the unlisted Datadog URL
		func(t require.TestingT, conf metrics.PipelineConfig, ctx *metrics.PipelineContext) {
			require.Len(t, ctx.Destinations, 1)
			dest := ctx.Destinations[0]
			require.Equal(t, "https://app.datadoghq.com", dest.Resolver.GetConfigName())
			require.Equal(t, metrics.FormatV3, conf.Format, "default datadog_only must enable v3 for Datadog URLs")
			require.Equal(t, endpoints.V3SeriesEndpoint, dest.Endpoint)
		},
		// per-URL override pins the third-party URL to v2
		func(t require.TestingT, conf metrics.PipelineConfig, ctx *metrics.PipelineContext) {
			require.Len(t, ctx.Destinations, 1)
			dest := ctx.Destinations[0]
			require.Equal(t, "http://third-party.example.test", dest.Resolver.GetConfigName())
			require.Equal(t, metrics.FormatV2, conf.Format, "per-URL override must pin this URL to v2")
			require.Equal(t, endpoints.SeriesEndpoint, dest.Endpoint)
		},
	)
}

// TestSeriesV3VectorDivertedDefaultsToV2 covers the vector/OPW short-circuit: even with
// the global default of v3, metrics diverted through vector.metrics.url must default to
// v2 unless the vector-specific opt-in is set.
func TestSeriesV3VectorDivertedDefaultsToV2(t *testing.T) {
	config := configmock.New(t)
	config.SetInTest("dd_url", "https://app.datadoghq.com")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("vector.metrics.enabled", true)
	config.SetInTest("vector.metrics.url", "http://vector.example.test:8080")

	s := newV3Serializer(t, config)
	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 1)
	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		assert.Equal(t, metrics.FormatV2, conf.Format)
		assert.Equal(t, endpoints.SeriesEndpoint, ctx.Destinations[0].Endpoint)
	}
}

// TestSeriesV3VectorOptIn covers the vector opt-in path: when the operator flips
// vector.metrics.use_v3_api.series=true, the vector destination starts receiving v3 payloads.
func TestSeriesV3VectorOptIn(t *testing.T) {
	config := configmock.New(t)
	config.SetInTest("dd_url", "https://app.datadoghq.com")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("vector.metrics.enabled", true)
	config.SetInTest("vector.metrics.url", "http://vector.example.test:8080")
	config.SetInTest("vector.metrics.use_v3_api.series", true)

	s := newV3Serializer(t, config)
	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 1)
	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		assert.Equal(t, metrics.FormatV3, conf.Format)
		assert.Equal(t, endpoints.V3SeriesEndpoint, ctx.Destinations[0].Endpoint)
	}
}

// TestSeriesV3ForcedToV2WhenCompressorImplIsZlib covers a mismatch the old config-string
// check missed: serializer_compressor_kind="zstd" while the injected compressor is zlib.
// The guard inspects the actual compressor's ContentEncoding, so series must drop to v2 even
// though the config string says zstd.
func TestSeriesV3ForcedToV2WhenCompressorImplIsZlib(t *testing.T) {
	logger := logmock.New(t)
	config := configmock.New(t)
	config.SetInTest("dd_url", "https://app.datadoghq.com")
	config.SetInTest("api_key", "test_key")
	// Config says zstd, but the injected compressor is zlib, as a zlib-only build would resolve.
	config.SetInTest("serializer_compressor_kind", "zstd")

	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	s := NewSerializer(f, nil, implzlib.New(), config, logger, "")
	require.Equal(t, compression.ZlibEncoding, s.Strategy.ContentEncoding(), "test precondition: compressor must be zlib")

	pipelines := s.buildPipelines(metricsKindSeries)
	require.Len(t, pipelines, 1)
	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		assert.Equal(t, metrics.FormatV2, conf.Format, "a zlib compressor must force series to v2 regardless of the config string")
		assert.Equal(t, endpoints.SeriesEndpoint, ctx.Destinations[0].Endpoint)
	}
}

// TestSketchesV3Mode covers use_v3_api.distributions.enabled / endpoints routing.
func TestSketchesV3Mode(t *testing.T) {
	const ddURL = "https://app.datadoghq.com"
	const proxyURL = "http://my-proxy.example.test"

	tests := []struct {
		name   string
		config map[string]any
		wantV3 map[string]bool
	}{
		{
			name:   "default is datadog_only",
			wantV3: map[string]bool{ddURL: true, proxyURL: false},
		},
		{
			name:   "false",
			config: map[string]any{"use_v3_api.distributions.enabled": "false"},
			wantV3: map[string]bool{ddURL: false, proxyURL: false},
		},
		{
			name:   "true",
			config: map[string]any{"use_v3_api.distributions.enabled": "true"},
			wantV3: map[string]bool{ddURL: true, proxyURL: true},
		},
		{
			name:   "datadog_only",
			config: map[string]any{"use_v3_api.distributions.enabled": "datadog_only"},
			wantV3: map[string]bool{ddURL: true, proxyURL: false},
		},
		{
			name: "per-URL opt-in",
			config: map[string]any{
				"use_v3_api.distributions.enabled":   "false",
				"use_v3_api.distributions.endpoints": map[string]string{proxyURL: "true"},
			},
			wantV3: map[string]bool{ddURL: false, proxyURL: true},
		},
		{
			name: "per-URL datadog_only",
			config: map[string]any{"use_v3_api.distributions.endpoints": map[string]string{
				ddURL:    "datadog_only",
				proxyURL: "datadog_only",
			}},
			wantV3: map[string]bool{ddURL: true, proxyURL: false},
		},
		{
			name: "per-URL opt-out",
			config: map[string]any{
				"use_v3_api.distributions.enabled":   "true",
				"use_v3_api.distributions.endpoints": map[string]string{proxyURL: "false"},
			},
			wantV3: map[string]bool{ddURL: true, proxyURL: false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := configmock.New(t)
			config.SetInTest("dd_url", ddURL)
			config.SetInTest("api_key", "test_key")
			config.SetInTest("additional_endpoints", map[string][]string{proxyURL: {"alt_key"}})
			for k, v := range tt.config {
				config.SetInTest(k, v)
			}

			s := newV3Serializer(t, config)
			got := map[string]bool{}
			for conf, ctx := range s.buildPipelines(metricsKindSketches) {
				for _, dest := range ctx.Destinations {
					got[dest.Resolver.GetConfigName()] = conf.Format == metrics.FormatV3
					if conf.Format == metrics.FormatV3 {
						assert.Equal(t, endpoints.V3SketchSeriesEndpoint, dest.Endpoint)
					} else {
						assert.Equal(t, endpoints.SketchSeriesEndpoint, dest.Endpoint)
					}
				}
			}
			assert.Equal(t, tt.wantV3, got)
		})
	}
}

// TestSketchesV3VectorDivertedStaysV2 covers the vector/OPW short-circuit: sketches
// diverted through vector.metrics.url never use v3, whatever the v3 settings say.
func TestSketchesV3VectorDivertedStaysV2(t *testing.T) {
	config := configmock.New(t)
	config.SetInTest("dd_url", "https://app.datadoghq.com")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("vector.metrics.enabled", true)
	config.SetInTest("vector.metrics.url", "http://vector.example.test:8080")
	config.SetInTest("use_v3_api.distributions.enabled", "true")
	config.SetInTest("use_v3_api.distributions.endpoints", map[string]string{"https://app.datadoghq.com": "true"})

	s := newV3Serializer(t, config)
	pipelines := s.buildPipelines(metricsKindSketches)
	require.Len(t, pipelines, 1)
	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		assert.Equal(t, metrics.FormatV2, conf.Format)
		assert.Equal(t, endpoints.SketchSeriesEndpoint, ctx.Destinations[0].Endpoint)
	}
}

// TestSketchesV3ForcedToV2WhenCompressorImplIsZlib is the sketches analogue of
// TestSeriesV3ForcedToV2WhenCompressorImplIsZlib.
func TestSketchesV3ForcedToV2WhenCompressorImplIsZlib(t *testing.T) {
	logger := logmock.New(t)
	config := configmock.New(t)
	config.SetInTest("dd_url", "https://app.datadoghq.com")
	config.SetInTest("api_key", "test_key")
	config.SetInTest("use_v3_api.distributions.enabled", "true")
	config.SetInTest("serializer_compressor_kind", "zstd")

	f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
	require.NoError(t, err)
	s := NewSerializer(f, nil, implzlib.New(), config, logger, "")
	require.Equal(t, compression.ZlibEncoding, s.Strategy.ContentEncoding(), "test precondition: compressor must be zlib")

	pipelines := s.buildPipelines(metricsKindSketches)
	require.Len(t, pipelines, 1)
	for conf, ctx := range pipelines {
		require.Len(t, ctx.Destinations, 1)
		assert.Equal(t, metrics.FormatV2, conf.Format, "a zlib compressor must force sketches to v2")
		assert.Equal(t, endpoints.SketchSeriesEndpoint, ctx.Destinations[0].Endpoint)
	}
}

// TestEvalSeriesV3 exercises the full string-acceptance surface of
// use_v3_api.series.enabled / endpoints[url] in one place. The Datadog and
// non-Datadog resolvers exist so the "datadog_only" branch is observable from
// both sides. Empty/unrecognised inputs fall back to v2 (false) and emit a
// warning.
func TestEvalSeriesV3(t *testing.T) {
	logger := logmock.New(t)
	dd, err := resolver.NewSingleDomainResolver2(utils.EndpointDescriptor{
		BaseURL:   "https://app.datadoghq.com",
		APIKeySet: []utils.APIKeys{utils.NewAPIKeys("api_key", "k")},
	})
	require.NoError(t, err)
	other, err := resolver.NewSingleDomainResolver2(utils.EndpointDescriptor{
		BaseURL:   "http://proxy.example.test",
		APIKeySet: []utils.APIKeys{utils.NewAPIKeys("api_key", "k")},
	})
	require.NoError(t, err)

	cases := []struct {
		in        string
		wantDD    bool
		wantOther bool
	}{
		{"true", true, true},
		{"TRUE", true, true},
		{"yes", true, true},
		{"on", true, true},
		{"1", true, true},
		{"t", true, true},
		{"false", false, false},
		{"off", false, false},
		{"0", false, false},
		{"f", false, false},
		{"no", false, false},
		{"datadog_only", true, false},
		{"Datadog_Only", true, false},
		{"  true  ", true, true},
		// Empty and unrecognised values fall back to v2.
		{"", false, false},
		{"bogus", false, false},
	}
	for _, tc := range cases {
		gotDD := evalSeriesV3("use_v3_api.series.enabled", tc.in, dd, logger)
		assert.Equal(t, tc.wantDD, gotDD, "dd value=%q", tc.in)

		gotOther := evalSeriesV3("use_v3_api.series.enabled", tc.in, other, logger)
		assert.Equal(t, tc.wantOther, gotOther, "other value=%q", tc.in)
	}
}

func TestSketchesV2Domains(t *testing.T) {
	tests := []struct {
		name     string
		config   map[string]any
		zlib     bool
		expected []string
	}{
		{
			name: "Datadog URL on v3 by default",
		},
		{
			name:     "sketches on v2 when disabled",
			config:   map[string]any{"use_v3_api.distributions.enabled": "false"},
			expected: []string{"https://app.datadoghq.com"},
		},
		{
			name:   "sketches on v3",
			config: map[string]any{"use_v3_api.distributions.endpoints": map[string]string{"https://app.datadoghq.com": "true"}},
		},
		{
			name: "additional endpoint on v2",
			config: map[string]any{
				"use_v3_api.distributions.endpoints": map[string]string{"https://app.datadoghq.com": "true"},
				"additional_endpoints":               map[string][]string{"http://my-proxy.example.test": {"alt_key"}},
			},
			expected: []string{"http://my-proxy.example.test"},
		},
		{
			name: "MRF on v2",
			config: map[string]any{
				"use_v3_api.distributions.endpoints":     map[string]string{"https://app.datadoghq.com": "true"},
				"multi_region_failover.enabled":          true,
				"multi_region_failover.failover_metrics": true,
				"multi_region_failover.dd_url":           "http://mrf.example.test",
			},
			expected: []string{"http://mrf.example.test"},
		},
		{
			name: "MRF on v2 while failover is off",
			config: map[string]any{
				"use_v3_api.distributions.endpoints": map[string]string{"https://app.datadoghq.com": "true"},
				"multi_region_failover.enabled":      true,
				"multi_region_failover.dd_url":       "http://mrf.example.test",
			},
			expected: []string{"http://mrf.example.test"},
		},
		{
			name: "MRF on v3",
			config: map[string]any{
				"use_v3_api.distributions.endpoints": map[string]string{"https://app.datadoghq.com": "true", "http://mrf.example.test": "true"},
				"multi_region_failover.enabled":      true,
				"multi_region_failover.dd_url":       "http://mrf.example.test",
			},
		},
		{
			name:   "sketches on v3 via use_v3_api",
			config: map[string]any{"use_v3_api.distributions.enabled": "true"},
		},
		{
			name:     "zlib forces v2",
			config:   map[string]any{"use_v3_api.distributions.endpoints": map[string]string{"https://app.datadoghq.com": "true"}},
			zlib:     true,
			expected: []string{"https://app.datadoghq.com"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := logmock.New(t)
			config := configmock.New(t)
			config.SetInTest("dd_url", "https://app.datadoghq.com")
			config.SetInTest("api_key", "test_key")
			for k, v := range tt.config {
				config.SetInTest(k, v)
			}
			f, err := defaultforwarderimpl.NewTestForwarder(defaultforwarder.Params{}, config, logger, &secretnooptypes.SecretNoop{})
			require.NoError(t, err)
			var compressor compression.Compressor = metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: config}).Comp
			if tt.zlib {
				compressor = implzlib.New()
			}
			s := NewSerializer(f, nil, compressor, config, logger, "")
			assert.Equal(t, tt.expected, s.SketchesV2Domains())
		})
	}
}
