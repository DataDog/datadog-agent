// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"sync"
	"sync/atomic"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
)

type flushable interface {
	Flush()
}

// telemetryBatcher owns all periodic telemetry flush targets.
type telemetryBatcher struct {
	mu    sync.Mutex
	items []flushable
}

func (batch *telemetryBatcher) Register(item flushable) {
	batch.mu.Lock()
	batch.items = append(batch.items, item)
	batch.mu.Unlock()
}

// FlushAll publishes all registered items; callers must serialize FlushAll calls with each other and with single-goroutine writers.
func (batch *telemetryBatcher) FlushAll() {
	batch.mu.Lock()
	items := make([]flushable, len(batch.items))
	copy(items, batch.items)
	batch.mu.Unlock()
	for _, item := range items {
		item.Flush()
	}
}

// batchedSimpleCounter batches a tagless counter on a single goroutine.
type batchedSimpleCounter struct {
	resolve func() telemetry.SimpleCounter
	counter telemetry.SimpleCounter
	pending uint64
}

func newBatchedSimpleCounter(batch *telemetryBatcher, resolve func() telemetry.SimpleCounter) *batchedSimpleCounter {
	item := &batchedSimpleCounter{resolve: resolve}
	batch.Register(item)
	return item
}

func (item *batchedSimpleCounter) Add(delta uint64) {
	item.pending += delta
}

func (item *batchedSimpleCounter) Flush() {
	if item.pending == 0 {
		return
	}
	if item.counter == nil {
		item.counter = item.resolve()
	}
	item.counter.Add(float64(item.pending))
	item.pending = 0
}

// batchedTaggedCounter batches a bounded-tag counter on a single goroutine.
type batchedTaggedCounter[K comparable] struct {
	counter  telemetry.Counter
	toTags   func(K) []string
	pending  map[K]uint64
	resolved map[K]telemetry.SimpleCounter
}

func newBatchedTaggedCounter[K comparable](
	batch *telemetryBatcher,
	counter telemetry.Counter,
	toTags func(K) []string,
) *batchedTaggedCounter[K] {
	item := &batchedTaggedCounter[K]{
		counter:  counter,
		toTags:   toTags,
		pending:  make(map[K]uint64),
		resolved: make(map[K]telemetry.SimpleCounter),
	}
	batch.Register(item)
	return item
}

func (item *batchedTaggedCounter[K]) Add(key K, delta uint64) {
	item.pending[key] += delta
}

func (item *batchedTaggedCounter[K]) Flush() {
	for key, delta := range item.pending {
		if delta == 0 {
			continue
		}
		simple, ok := item.resolved[key]
		if !ok {
			simple = item.counter.WithValues(item.toTags(key)...)
			item.resolved[key] = simple
		}
		simple.Add(float64(delta))
		item.pending[key] = 0
	}
}

const counterShards = 16

type paddedUint64 struct {
	value atomic.Uint64
	_     [56]byte
}

// shardedAtomicCounter batches concurrent producer updates without locks or time checks.
type shardedAtomicCounter struct {
	resolve func() telemetry.SimpleCounter
	counter telemetry.SimpleCounter
	shards  [counterShards]paddedUint64
}

func newShardedAtomicCounter(batch *telemetryBatcher, resolve func() telemetry.SimpleCounter) *shardedAtomicCounter {
	item := &shardedAtomicCounter{resolve: resolve}
	batch.Register(item)
	return item
}

func (item *shardedAtomicCounter) Add(shardKey uint64, delta uint64) {
	item.shards[shardKey&(counterShards-1)].value.Add(delta)
}

func (item *shardedAtomicCounter) Flush() {
	var total uint64
	for idx := range item.shards {
		total += item.shards[idx].value.Swap(0)
	}
	if total == 0 {
		return
	}
	if item.counter == nil {
		item.counter = item.resolve()
	}
	item.counter.Add(float64(total))
}

// pullGauge publishes a gauge value on each flush tick.
type pullGauge struct {
	resolve func() telemetry.SimpleGauge
	gauge   telemetry.SimpleGauge
	read    func() float64
	enabled func() bool
}

func newPullGauge(batch *telemetryBatcher, gauge telemetry.SimpleGauge, read func() float64) *pullGauge {
	item := &pullGauge{gauge: gauge, read: read}
	batch.Register(item)
	return item
}

func newConditionalPullGauge(batch *telemetryBatcher, resolve func() telemetry.SimpleGauge, enabled func() bool, read func() float64) *pullGauge {
	item := &pullGauge{resolve: resolve, enabled: enabled, read: read}
	batch.Register(item)
	return item
}

func (item *pullGauge) Flush() {
	if item.enabled != nil && !item.enabled() {
		return
	}
	if item.gauge == nil {
		item.gauge = item.resolve()
	}
	item.gauge.Set(item.read())
}
