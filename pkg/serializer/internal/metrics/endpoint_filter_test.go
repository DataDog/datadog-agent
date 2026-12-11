// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"testing"

	"github.com/stretchr/testify/require"

	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/metrics"
)

func TestEndpointMetricFilterGrouping(t *testing.T) {
	filters := CompileEndpointMetricFilters(configutils.MetricsEndpointRouting{
		MetricAllowlist:       map[string][]string{"a": {"critical.slo", "billing.latency", "critical.slo"}, "b": {"critical.slo"}},
		MetricPrefixAllowlist: map[string][]string{"a": {"billing.latency", "billing.", "billing."}, "b": {"billing."}, "all": {""}},
	})
	require.Same(t, filters["a"], filters["b"])
	require.True(t, filters["all"].Filter(&metrics.Serie{Name: "any.metric"}))
}

func TestEndpointMetricFilterDogstatsdOnly(t *testing.T) {
	for _, dogstatsdOnly := range []bool{false, true} {
		filters := CompileEndpointMetricFilters(configutils.MetricsEndpointRouting{
			MetricAllowlist: map[string][]string{"listed": {"kept"}, "empty": {}},
			DogstatsdOnly:   dogstatsdOnly,
		})
		listed, empty := filters["listed"], filters["empty"]
		require.Equal(t, !dogstatsdOnly, empty.DropsAll())
		require.False(t, listed.DropsAll())

		for _, source := range []metrics.MetricSource{metrics.MetricSourceDogstatsd, metrics.MetricSourceJmxCustom} {
			for _, m := range []Filterable{
				&metrics.Serie{Name: "kept", Source: source},
				&metrics.SketchSeries{DistributionMetadata: metrics.DistributionMetadata{Name: "kept", Source: source}},
			} {
				require.True(t, listed.Filter(m))
				require.False(t, empty.Filter(m))
			}
			for _, m := range []Filterable{
				&metrics.Serie{Name: "other", Source: source},
				&metrics.SketchSeries{DistributionMetadata: metrics.DistributionMetadata{Name: "other", Source: source}},
			} {
				require.False(t, listed.Filter(m))
			}
		}

		// Metrics from other sources bypass the policy only in Dogstatsd-only mode.
		for _, source := range []metrics.MetricSource{metrics.MetricSourceUnknown, metrics.MetricSourceDocker} {
			for _, m := range []Filterable{
				&metrics.Serie{Name: "other", Source: source},
				&metrics.SketchSeries{DistributionMetadata: metrics.DistributionMetadata{Name: "other", Source: source}},
			} {
				require.Equal(t, dogstatsdOnly, listed.Filter(m))
				require.Equal(t, dogstatsdOnly, empty.Filter(m))
			}
		}
	}
}
