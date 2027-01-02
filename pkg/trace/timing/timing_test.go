// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package timing

import (
	"math/rand"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/trace/teststatsd"
)

func TestTiming(t *testing.T) {
	stats := &teststatsd.Client{}

	t.Run("report", func(t *testing.T) {
		assert := assert.New(t)
		set := newSet(stats)
		set.Since("counter1", time.Now().Add(-2*time.Second))
		set.Since("counter1", time.Now().Add(-3*time.Second))
		set.report()

		counts := stats.GetCountSummaries()
		assert.Equal(1, len(counts))
		assert.Contains(counts, "counter1.count")

		gauges := stats.GetGaugeSummaries()
		assert.Equal(2, len(gauges))
		assert.Contains(gauges, "counter1.avg")
		assert.Contains(gauges, "counter1.max")
	})

	t.Run("autoreport", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stats.Reset()
			set := newSet(stats)
			set.Since("counter1", time.Now().Add(-1*time.Second))
			set.autoreport(time.Millisecond)
			set.Stop()
			// the reporting goroutine is in the bubble: once it is durably
			// blocked the final report has been published
			synctest.Wait()
			assert.Contains(t, stats.GetCountSummaries(), "counter1.count")
		})
	})

	t.Run("panic", func(_ *testing.T) {
		set := New(stats)
		set.Stop()
		set.Stop()
	})

	t.Run("race", func(_ *testing.T) {
		stats.Reset()
		set := newSet(stats)
		var wg sync.WaitGroup
		for range 150 {
			wg.Go(func() {
				set.Since("counter1", time.Now().Add(-time.Second))
				set.Since(strconv.Itoa(rand.Int()), time.Now().Add(-time.Second))
			})
		}
		for range 150 {
			wg.Go(func() {
				set.report()
			})
		}
		wg.Wait()
	})
}
