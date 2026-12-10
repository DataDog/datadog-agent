// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"sync"
	"sync/atomic"
	"testing"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTelemetryBatcher_SimpleCounter(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	batch := &telemetryBatcher{}
	raw := telComp.NewCounter("observer", "test_batch_simple", nil, "test")
	var resolved int
	batched := newBatchedSimpleCounter(batch, func() telemetry.SimpleCounter {
		resolved++
		return raw.WithValues()
	})

	batch.FlushAll()
	assert.Equal(t, 0, resolved)

	batched.Add(3)
	batched.Add(4)
	assert.Equal(t, 0, resolved)

	batch.FlushAll()
	assert.Equal(t, 1, resolved)
	assert.Equal(t, 7.0, raw.WithValues().Get())

	batch.FlushAll()
	assert.Equal(t, 1, resolved)
	assert.Equal(t, 7.0, raw.WithValues().Get())
}

func TestTelemetryBatcher_TaggedCounterCachesSimpleHandle(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	batch := &telemetryBatcher{}
	raw := telComp.NewCounter("observer", "test_batch_tagged", []string{"source"}, "test")

	var tagCalls int
	batched := newBatchedTaggedCounter(batch, raw, func(source string) []string {
		tagCalls++
		return []string{source}
	})

	batched.Add("dogstatsd", 2)
	batched.Add("dogstatsd", 5)
	batched.Add("check", 1)
	assert.Equal(t, 0, tagCalls)

	batch.FlushAll()
	assert.Equal(t, 2, tagCalls)
	assert.Equal(t, 7.0, raw.WithValues("dogstatsd").Get())
	assert.Equal(t, 1.0, raw.WithValues("check").Get())

	batched.Add("dogstatsd", 3)
	batch.FlushAll()
	assert.Equal(t, 2, tagCalls)
	assert.Equal(t, 10.0, raw.WithValues("dogstatsd").Get())
}

func TestTelemetryBatcher_ShardedAtomicCounterLazyAndConcurrent(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	batch := &telemetryBatcher{}
	raw := telComp.NewCounter("observer", "test_batch_sharded", []string{"source"}, "test")

	var resolved atomic.Int32
	sharded := newShardedAtomicCounter(batch, func() telemetry.SimpleCounter {
		resolved.Add(1)
		return raw.WithValues("dogstatsd")
	})

	batch.FlushAll()
	assert.Equal(t, int32(0), resolved.Load())

	const workers = 8
	const perWorker = 500
	stopFlush := make(chan struct{})
	var flushWg sync.WaitGroup
	flushWg.Add(1)
	go func() {
		defer flushWg.Done()
		for {
			select {
			case <-stopFlush:
				return
			default:
				batch.FlushAll()
			}
		}
	}()

	var wg sync.WaitGroup
	wg.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func(id int) {
			defer wg.Done()
			for iter := 0; iter < perWorker; iter++ {
				sharded.Add(uint64(id*13+iter), 1)
			}
		}(worker)
	}
	wg.Wait()
	close(stopFlush)
	flushWg.Wait()
	batch.FlushAll()

	assert.Equal(t, int32(1), resolved.Load())
	require.Equal(t, float64(workers*perWorker), raw.WithValues("dogstatsd").Get())
}

func TestTelemetryBatcher_PullGauge(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	batch := &telemetryBatcher{}
	raw := telComp.NewSimpleGauge("observer", "test_batch_gauge", "test")

	var value atomic.Int64
	value.Store(12)
	newPullGauge(batch, raw, func() float64 {
		return float64(value.Load())
	})

	batch.FlushAll()
	assert.Equal(t, 12.0, raw.Get())

	value.Store(5)
	batch.FlushAll()
	assert.Equal(t, 5.0, raw.Get())
}
