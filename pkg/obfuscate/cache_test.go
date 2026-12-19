// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package obfuscate

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMeasuredCacheNoPanic(t *testing.T) {
	// this test mostly ensures that a nil cache creates no panic
	c := measuredCache{Cache: nil}
	ok := c.Set("a", 1, 1)
	assert.False(t, ok)
	_, ok = c.Get("a")
	assert.False(t, ok)
}

func TestNewObfuscatorCacheDefaultsStatsd(t *testing.T) {
	o := NewObfuscator(Config{Cache: CacheConfig{Enabled: true, MaxSize: 1024 * 1024}})
	defer o.Stop()
	assert.NotNil(t, o.queryCache.statsd)
}

func TestNewObfuscatorCacheSmallMaxSize(t *testing.T) {
	for _, size := range []int64{0, 1, 100, 329, 330} {
		assert.NotPanics(t, func() {
			o := NewObfuscator(Config{Cache: CacheConfig{Enabled: true, MaxSize: size}})
			o.Stop()
		}, "max_size %d", size)
	}
}

type warnRecorder struct {
	noopLogger
	warnings []string
}

func (w *warnRecorder) Warnf(format string, params ...interface{}) {
	w.warnings = append(w.warnings, format)
}

func TestNewObfuscatorCacheSmallMaxSizeWarns(t *testing.T) {
	for size, want := range map[int64]int{0: 1, -1: 1, 100: 1, 329: 1, 330: 0} {
		log := &warnRecorder{}
		o := NewObfuscator(Config{Cache: CacheConfig{Enabled: true, MaxSize: size}, FullLogger: log})
		o.Stop()
		assert.Len(t, log.warnings, want, "max_size %d", size)
	}
	log := &warnRecorder{}
	NewObfuscator(Config{Cache: CacheConfig{Enabled: false}, FullLogger: log}).Stop()
	assert.Empty(t, log.warnings, "disabled cache should not warn")
}

func TestNewMeasuredCacheNilLogger(t *testing.T) {
	assert.NotPanics(t, func() {
		c := newMeasuredCache(cacheOptions{On: true, MaxSize: 0})
		if c != nil {
			c.Close()
		}
	})
}
