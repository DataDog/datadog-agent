// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"context"
	"fmt"
	"sync"
	"weak"

	gocache "github.com/patrickmn/go-cache"
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.uber.org/zap"
)

const (
	deltaCacheEntriesMetricName  = "datadog.otlp_translator.metrics.delta_cache.entries"
	deltaCacheRejectedMetricName = "datadog.otlp_translator.metrics.delta_cache.rejected"
)

// entryLimit caps the entries of a keyHashCache by refusing new keys,
// so a series already in the cache keeps getting correct deltas.
// Concurrent writers can each add one entry past the cap.
type entryLimit struct {
	maxEntries int
	rejected   otelmetric.Int64Counter
	logger     *zap.Logger
	warnOnce   sync.Once
}

// admit reports whether k may be stored in c.
func (l *entryLimit) admit(c *gocache.Cache, k string) bool {
	// ItemCount includes expired entries the janitor has not removed yet: they still hold memory.
	if c.ItemCount() < l.maxEntries {
		return true
	}
	// Get misses expired entries, so a series whose entry expired also waits for the janitor.
	if _, found := c.Get(k); found {
		return true
	}
	l.rejected.Add(context.Background(), 1)
	l.warnOnce.Do(func() {
		l.logger.Warn("Cumulative-to-delta cache is full: points of series it does not track produce no values until entries expire",
			zap.Int("max_entries", l.maxEntries))
	})
	return false
}

// full reports whether the cache refuses new keys.
func (t *ttlCache) full() bool {
	return t.cache.limit != nil && t.cache.cache.ItemCount() >= t.cache.limit.maxEntries
}

// newLimitedTTLCache returns a ttlCache holding at most cfg.deltaCacheMaxEntries entries when that is positive.
func newLimitedTTLCache(cfg translatorConfig, rejected otelmetric.Int64Counter, logger *zap.Logger) *ttlCache {
	t := newTTLCache(cfg.sweepInterval, cfg.deltaTTL)
	if cfg.deltaCacheMaxEntries > 0 {
		t.cache.limit = &entryLimit{maxEntries: cfg.deltaCacheMaxEntries, rejected: rejected, logger: logger}
	}
	return t
}

// newDeltaCache returns the cumulative-to-delta cache for cfg, reporting its telemetry to mp.
func newDeltaCache(cfg translatorConfig, mp otelmetric.MeterProvider, logger *zap.Logger) (*ttlCache, error) {
	if mp == nil {
		// Callers may build TelemetrySettings with only a Logger.
		mp = noop.NewMeterProvider()
	}
	meter := mp.Meter("github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/metrics")
	rejected, err := meter.Int64Counter(
		deltaCacheRejectedMetricName,
		otelmetric.WithDescription("New entries the cumulative-to-delta cache refused because it held its maximum number of entries"),
		otelmetric.WithUnit("{entry}"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to build delta cache rejected counter: %w", err)
	}
	// A sum, not a gauge: translators sharing a MeterProvider each observe it, and their entries add up.
	entries, err := meter.Int64ObservableUpDownCounter(
		deltaCacheEntriesMetricName,
		otelmetric.WithDescription("Entries in the cumulative-to-delta cache, including expired entries not removed yet"),
		otelmetric.WithUnit("{entry}"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to build delta cache entries counter: %w", err)
	}
	t := newLimitedTTLCache(cfg, rejected, logger)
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
