// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package nvidia

import (
	"fmt"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
)

// SubsystemBuilder creates a collector for a device. It is exposed only in test builds.
type SubsystemBuilder = subsystemBuilder

// WithCollectorFactoryForTest temporarily replaces the collector factory. The replacement
// must be installed before creating the check (or any other CollectorBuilder), as builders
// are captured when the CollectorBuilder is created.
func WithCollectorFactoryForTest(t testing.TB, testFactory map[CollectorName]SubsystemBuilder) {
	t.Helper()
	previousFactory := factory
	factory = testFactory
	t.Cleanup(func() {
		factory = previousFactory
	})
}

// BuildCollectors builds all the collectors for the given devices, without retrying the ones that fail.
func BuildCollectors(devices []ddnvml.Device, deps *CollectorDependencies) []Collector {
	return NewCollectorBuilder().Build(devices, deps)
}

// SetClockForTest replaces the clock used to schedule the retries of collectors that failed to be created.
func (b *CollectorBuilder) SetClockForTest(now func() time.Time) {
	b.now = now
}

// SetStatsForTest replaces the cached stats. Intended for testing only.
func (c *SystemProbeCache) SetStatsForTest(stats *model.GPUStats) {
	c.stats = stats
}

// SetCountersForTest replaces the cached PRM counters. Intended for testing only.
func (c *PRMCache) SetCountersForTest(deviceUUID string, port int, counters map[string]uint64) {
	if c.responses == nil {
		c.responses = map[prmCacheKey]prmCacheEntry{}
	}
	c.responses[prmCacheKey{deviceUUID: deviceUUID, port: port}] = prmCacheEntry{counters: counters}
}

// WithDeviceEventsSetWaitTimeoutForTest temporarily overrides the event wait
// timeout used by the async gatherer worker, restoring the previous value on cleanup.
func WithDeviceEventsSetWaitTimeoutForTest(t testing.TB, timeout time.Duration) {
	t.Helper()
	prev := eventSetWaitTimeout
	eventSetWaitTimeout = timeout
	t.Cleanup(func() {
		eventSetWaitTimeout = prev
	})
}

// InjectEventsForTest pushes events directly into the pending queue for a registered device.
// It is intended for deterministic tests that should not depend on async EventSetWait timing.
func (c *DeviceEventsGatherer) InjectEventsForTest(deviceUUID string, events []ddnvml.DeviceEventData) error {
	cache := c.getDeviceCache(deviceUUID)
	if cache == nil {
		return fmt.Errorf("device %s is not registered for events", deviceUUID)
	}

	for _, event := range events {
		select {
		case cache.pendingEvents <- observedDeviceEvent{DeviceEventData: event, ObservedAt: time.Now()}:
		default:
			return fmt.Errorf("pending event queue is full for device %s", deviceUUID)
		}
	}

	return nil
}

// NumCollectors returns the number of collectors that are present. Useful only in testing
// for asserting that the collector creation process is correct.
func NumCollectors() int {
	return len(factory)
}

// NewStateChangesPollForTest returns a function that runs one read of the watched values of
// every GPU of the device cache, as the state changes gatherer worker does every second,
// without starting it.
func NewStateChangesPollForTest(deviceCache ddnvml.DeviceCache, deps *CollectorDependencies) func() {
	g := NewStateChangesGatherer(deviceCache, deps)
	return func() { g.pollAll(time.Now()) }
}

// SetTypedCountersForTest replaces the cached typed PRM counters. Intended for testing only.
func (c *PRMCache) SetTypedCountersForTest(deviceUUID string, port int, counterIDs []int, counters map[string]uint64) {
	if c.responses == nil {
		c.responses = map[prmCacheKey]prmCacheEntry{}
	}
	c.responses[prmCacheKey{deviceUUID: deviceUUID, port: port, counterIDs: counterIDsKey(counterIDs)}] = prmCacheEntry{counters: counters}
}
