// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"context"
	"fmt"
	"weak"

	otelmetric "go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

const deltaCacheEntriesMetricName = "datadog.otlp_translator.metrics.delta_cache.entries"

// newDeltaCache returns the cumulative-to-delta cache for cfg, reporting its entry count to mp.
func newDeltaCache(cfg translatorConfig, mp otelmetric.MeterProvider) (*ttlCache, error) {
	if mp == nil {
		// Callers may build TelemetrySettings with only a Logger.
		mp = noop.NewMeterProvider()
	}
	meter := mp.Meter("github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/metrics")
	// A sum, not a gauge: translators sharing a MeterProvider each observe it, and their entries add up.
	entries, err := meter.Int64ObservableUpDownCounter(
		deltaCacheEntriesMetricName,
		otelmetric.WithDescription("Entries in the cumulative-to-delta cache, including expired entries not removed yet"),
		otelmetric.WithUnit("{entry}"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to build delta cache entries counter: %w", err)
	}
	t := newTTLCache(cfg.sweepInterval, cfg.deltaTTL)
	// Never unregistered, as the translator has no shutdown hook. The cache is held weakly, so a dropped
	// translator's cache and janitor goroutine are still collected, after which the callback observes nothing.
	cache := weak.Make(t.cache.cache)
	_, err = meter.RegisterCallback(func(_ context.Context, o otelmetric.Observer) error {
		if c := cache.Value(); c != nil {
			o.ObserveInt64(entries, int64(c.ItemCount()))
		}
		return nil
	}, entries)
	if err != nil {
		return nil, fmt.Errorf("failed to register delta cache entries callback: %w", err)
	}
	return t, nil
}
