// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package obfuscate

import (
	"fmt"
	"time"

	"github.com/outcaste-io/ristretto"
)

// measuredCache is a wrapper on top of *ristretto.Cache which additionally
// sends metrics (hits and misses) every 10 seconds.
type measuredCache struct {
	*ristretto.Cache

	// close allows sending shutdown notification.
	close  chan struct{}
	statsd StatsClient
}

// Close gracefully closes the cache when active.
func (c *measuredCache) Close() {
	if c.Cache == nil {
		return
	}
	c.close <- struct{}{}
	<-c.close
}

func (c *measuredCache) statsLoop() {
	defer func() {
		c.close <- struct{}{}
	}()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	mx := c.Cache.Metrics
	for {
		select {
		case <-tick.C:
			_ = c.statsd.Gauge("datadog.trace_agent.obfuscation.sql_cache.hits", float64(mx.Hits()), nil, 1)     //nolint:errcheck
			_ = c.statsd.Gauge("datadog.trace_agent.obfuscation.sql_cache.misses", float64(mx.Misses()), nil, 1) //nolint:errcheck
		case <-c.close:
			c.Cache.Close()
			return
		}
	}
}

type cacheOptions struct {
	On      bool
	Statsd  StatsClient
	MaxSize int64
	Log     FullLogger
}

// newMeasuredCache returns a new measuredCache.
func newMeasuredCache(opts cacheOptions) *measuredCache {
	if opts.Log == nil {
		opts.Log = noopLogger{}
	}
	if !opts.On {
		// a nil *ristretto.Cache is a no-op cache
		return &measuredCache{}
	}
	if opts.MaxSize <= 0 {
		opts.Log.Warnf("obfuscation query cache disabled: apm_config.obfuscation.cache.max_size must be positive, got %d", opts.MaxSize)
		return &measuredCache{}
	}
	// Assuming the minimum query size is 10 bytes , the maximum number of queries
	// that can be stored is calculated as opts.MaxSize / (10 + 320).
	// The 320 bytes is the fixed size of the ObfuscatedQuery struct which is stored in the cache.
	// Multiplying this maximum number by 10 (opts.MaxSize / 330 * 10) as per the ristretto documentation.
	numCounters := opts.MaxSize / 330 * 10
	if numCounters < 1 {
		opts.Log.Warnf("apm_config.obfuscation.cache.max_size %d is below the 330 bytes needed to hold one query; using the minimum cache size", opts.MaxSize)
		numCounters = 1
	}
	cfg := &ristretto.Config{
		MaxCost:     opts.MaxSize,
		NumCounters: numCounters,
		BufferItems: 64,   // default recommended value
		Metrics:     true, // enable hit/miss counters
	}
	cache, err := ristretto.NewCache(cfg)
	if err != nil {
		panic(fmt.Errorf("Error starting obfuscator query cache: %v", err))
	}
	c := measuredCache{
		close:  make(chan struct{}),
		statsd: opts.Statsd,
		Cache:  cache,
	}
	go c.statsLoop()
	return &c
}
