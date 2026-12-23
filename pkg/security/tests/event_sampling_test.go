// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	sprobe "github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/probe/erpc"
	"github.com/DataDog/datadog-agent/pkg/security/probe/managerhelper"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

const bindSampleLimiterKey = uint32(4)

type ringbufReaderBlocker struct {
	mu         sync.Mutex
	blocking   bool
	frozenOnce bool
	frozenCh   chan struct{}
	releaseCh  chan struct{}
}

func (b *ringbufReaderBlocker) onFillerEvent() {
	b.mu.Lock()
	if !b.blocking {
		b.mu.Unlock()
		return
	}
	if !b.frozenOnce {
		b.frozenOnce = true
		close(b.frozenCh)
	}
	rel := b.releaseCh
	b.mu.Unlock()
	<-rel
}

func (b *ringbufReaderBlocker) arm(tb testing.TB) <-chan struct{} {
	tb.Helper()
	b.mu.Lock()
	if b.blocking {
		close(b.releaseCh)
	}
	b.blocking = true
	b.frozenOnce = false
	b.frozenCh = make(chan struct{})
	rel := make(chan struct{})
	b.releaseCh = rel
	b.mu.Unlock()
	tb.Cleanup(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.blocking && b.releaseCh == rel {
			b.blocking = false
			close(rel)
		}
	})
	return b.frozenCh
}

func (b *ringbufReaderBlocker) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.blocking {
		return
	}
	b.blocking = false
	close(b.releaseCh)
}

func enterSampleContainerCGroup(t *testing.T) {
	t.Helper()
	if testEnvironment == DockerEnvironment {
		return
	}
	const sampleContainerID = "d4e5f6a7b8c90123456789abcdef0123456789abcdef0123456789abcdef0123"
	sampleCGroup, err := newCGroup("docker-"+sampleContainerID+".scope", "systemd")
	require.NoError(t, err)
	require.NoError(t, sampleCGroup.create())
	t.Cleanup(func() {
		sampleCGroup.leave(t)
		sampleCGroup.remove(t)
	})
	require.NoError(t, sampleCGroup.enter())
}

var _ = declareInlineConfig(TestDynamicEventSamplingPressureAndZones)

func TestDynamicEventSamplingPressureAndZones(t *testing.T) {
	SkipIfNotAvailable(t)

	if ebpfLessEnabled {
		t.Skip("Dynamic event sampling requires eBPF ring buffers")
	}

	const (
		fillerRuleID = "test_sampling_ringbuf_filler"
		bindRate     = 5
		bindThresh   = 50
		boostFactor  = 5
	)

	ringBufSize := max(32768, os.Getpagesize())
	blocker := &ringbufReaderBlocker{}

	ruleDefs := []*rules.RuleDefinition{
		{
			ID:         fillerRuleID,
			Expression: `open.file.path == "{{.Root}}/ringbuf-filler"`,
		},
		{
			ID:         "test_sampling_bind_af_unix",
			Expression: `bind.addr.family == AF_UNIX && process.file.name == "syscall_tester"`,
		},
	}

	test, err := newTestModule(t, nil, ruleDefs, withStaticOpts(testOpts{
		eventStreamBufferSize:           ringBufSize,
		eventSamplingBindRate:           bindRate,
		eventSamplingBindThreshold:      bindThresh,
		eventSamplingDynamicBoostFactor: boostFactor,
		ruleMatchHandler: func(_ *testModule, _ *model.Event, r *rules.Rule) {
			if r.ID == fillerRuleID {
				blocker.onFillerEvent()
			}
		},
	}))
	require.NoError(t, err)
	defer test.CloseTest()
	defer blocker.release()

	ebpfProbe, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
	if !ok || !ebpfProbe.GetUseRingBuffers() {
		t.Skip("Dynamic event sampling pressure requires eBPF ring buffers")
	}

	mgr := ebpfProbe.Manager.Get()
	eventsMap, err := managerhelper.Map(mgr, "events")
	require.NoError(t, err)
	ringbufCapacity := uint64(eventsMap.MaxEntries())
	require.Equal(t, uint64(ringBufSize), ringbufCapacity)

	ringbufStatsMap, err := managerhelper.Map(mgr, "events_ringbuf_stats")
	require.NoError(t, err)

	globalRateLimitersMap, err := managerhelper.Map(mgr, "global_rate_limiters")
	require.NoError(t, err)

	fillerPath := filepath.Join(test.Root(), "ringbuf-filler")
	require.NoError(t, os.WriteFile(fillerPath, []byte("x"), 0o600))
	defer os.Remove(fillerPath)

	tryFillerOpen := func() error {
		f, openErr := os.Open(fillerPath)
		if openErr != nil {
			return openErr
		}
		return f.Close()
	}

	triggerFillerOpen := func(tb testing.TB) {
		tb.Helper()
		require.NoError(tb, tryFillerOpen())
	}

	tryQueryLiveRingbufPct := func() (uint64, error) {
		req := erpc.NewERPCRequest(erpc.GetRingbufUsageOp)
		if reqErr := ebpfProbe.Erpc.Request(req); reqErr != nil {
			return 0, reqErr
		}
		var usage uint64
		if lookupErr := ringbufStatsMap.Lookup(uint32(0), &usage); lookupErr != nil {
			return 0, lookupErr
		}
		return min((usage*100+ringbufCapacity/2)/ringbufCapacity, 100), nil
	}

	queryLiveRingbufPct := func(tb testing.TB) uint64 {
		tb.Helper()
		pct, queryErr := tryQueryLiveRingbufPct()
		require.NoError(tb, queryErr)
		return pct
	}

	freezeAndFillToAtLeast := func(tb testing.TB, minPct uint64) uint64 {
		tb.Helper()
		frozenCh := blocker.arm(tb)
		require.Eventually(tb, func() bool {
			select {
			case <-frozenCh:
				return true
			default:
				_ = tryFillerOpen()
				return false
			}
		}, 5*time.Second, 5*time.Millisecond, "ring buffer reader did not block on filler event")

		for range 4000 {
			pct := queryLiveRingbufPct(tb)
			if pct >= minPct {
				return pct
			}
			triggerFillerOpen(tb)
		}
		tb.Fatalf("failed to fill ring buffer to %d%% (stuck at %d%%)", minPct, queryLiveRingbufPct(tb))
		return 0
	}

	unfreezeAndDrain := func(tb testing.TB) {
		tb.Helper()
		blocker.release()
		require.Eventually(tb, func() bool {
			pct, queryErr := tryQueryLiveRingbufPct()
			return queryErr == nil && pct < 10
		}, 5*time.Second, 5*time.Millisecond, "ring buffer did not drain below 10%%")
	}

	resetBindLimiter := func(tb testing.TB) {
		tb.Helper()
		require.NoError(tb, globalRateLimitersMap.Put(bindSampleLimiterKey, uint64(0)))
	}

	tryBindAddresses := func(addrs [][4]byte) error {
		for _, addr := range addrs {
			fd, sockErr := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, unix.IPPROTO_UDP)
			if sockErr != nil {
				return sockErr
			}
			bindErr := unix.Bind(fd, &unix.SockaddrInet4{Port: 0, Addr: addr})
			_ = unix.Close(fd)
			if bindErr != nil {
				return bindErr
			}
		}
		return nil
	}

	bindAddresses := func(tb testing.TB, addrs [][4]byte) {
		tb.Helper()
		require.NoError(tb, tryBindAddresses(addrs))
	}

	var nextSeq uint32
	nextUniqueBindAddrs := func(count int) [][4]byte {
		addrs := make([][4]byte, count)
		for i := range count {
			nextSeq++
			addrs[i] = [4]byte{127, 42, byte((nextSeq >> 7) & 0xff), byte(((nextSeq & 0x7f) << 1) | 1)}
		}
		return addrs
	}

	triggerUniqueBinds := func(tb testing.TB, count int) [][4]byte {
		tb.Helper()
		addrs := nextUniqueBindAddrs(count)
		bindAddresses(tb, addrs)
		return addrs
	}

	var (
		bindTotalKey         = metrics.MetricEventSampleTotal + ":event_type:bind"
		bindSampledKey       = metrics.MetricEventSampleSampled + ":event_type:bind"
		bindSentBelowKey     = metrics.MetricEventSampleSentBelowThreshold + ":event_type:bind"
		bindDroppedBelowKey  = metrics.MetricEventSampleDroppedBelowThreshold + ":event_type:bind"
		bindAllowedBetwKey   = metrics.MetricEventSampleAllowedBetween + ":event_type:bind"
		bindDroppedBetwKey   = metrics.MetricEventSampleDroppedBetween + ":event_type:bind"
		bindDroppedCritKey   = metrics.MetricEventSampleDroppedAboveCritical + ":event_type:bind"
		perfBufferEventsUsed = metrics.MetricPerfBufferBytesInUse + ":map:events"
	)

	t.Run("idle_sampler_reports_live_ringbuf_pressure", func(t *testing.T) {
		test.eventMonitor.SendStats()
		require.NoError(t, test.statsdClient.Flush())

		filledPct := freezeAndFillToAtLeast(t, 50)
		defer unfreezeAndDrain(t)

		test.eventMonitor.SendStats()

		assert.Zero(t, test.statsdClient.Get(bindTotalKey))
		perfInUse := test.statsdClient.Get(perfBufferEventsUsed)
		pressure := test.statsdClient.Get(metrics.MetricSamplingPressureLevel)
		assert.GreaterOrEqual(t, perfInUse, int64(filledPct))
		assert.GreaterOrEqual(t, pressure, int64(filledPct))
		assert.InDelta(t, perfInUse, pressure, 5)
	})

	if testEnvironment != DockerEnvironment {
		t.Run("host_cgroup_samples_skipped_in_kernel", func(t *testing.T) {
			resetBindLimiter(t)
			require.Eventually(t, func() bool {
				test.eventMonitor.SendStats()
				if test.statsdClient.Flush() != nil {
					return false
				}
				if tryBindAddresses(nextUniqueBindAddrs(1)) != nil {
					return false
				}
				test.eventMonitor.SendStats()
				return test.statsdClient.Get(bindTotalKey) == 0
			}, 5*time.Second, 20*time.Millisecond)

			require.NoError(t, test.statsdClient.Flush())
			resetBindLimiter(t)
			triggerUniqueBinds(t, 10)

			test.eventMonitor.SendStats()
			assert.Zero(t, test.statsdClient.Get(bindTotalKey))
			assert.Zero(t, test.statsdClient.Get(bindSampledKey))
		})

		enterSampleContainerCGroup(t)
	}

	t.Run("zone1_boost_cap_and_dedup", func(t *testing.T) {
		test.eventMonitor.SendStats()
		require.NoError(t, test.statsdClient.Flush())
		resetBindLimiter(t)

		addrs := triggerUniqueBinds(t, 30)

		test.eventMonitor.SendStats()
		assert.Equal(t, int64(30), test.statsdClient.Get(bindTotalKey))
		assert.Equal(t, int64(bindRate*boostFactor), test.statsdClient.Get(bindSampledKey))
		assert.Equal(t, int64(bindRate*boostFactor), test.statsdClient.Get(bindSentBelowKey))
		assert.Equal(t, int64(30-bindRate*boostFactor), test.statsdClient.Get(bindDroppedBelowKey))
		assert.Zero(t, test.statsdClient.Get(bindAllowedBetwKey))
		assert.Zero(t, test.statsdClient.Get(bindDroppedBetwKey))
		assert.Zero(t, test.statsdClient.Get(bindDroppedCritKey))

		require.NoError(t, test.statsdClient.Flush())
		resetBindLimiter(t)

		bindAddresses(t, addrs[:bindRate*boostFactor])
		test.eventMonitor.SendStats()
		assert.Equal(t, int64(bindRate*boostFactor), test.statsdClient.Get(bindTotalKey))
		assert.Zero(t, test.statsdClient.Get(bindSampledKey))
		assert.Zero(t, test.statsdClient.Get(bindSentBelowKey))
		assert.Zero(t, test.statsdClient.Get(bindDroppedBelowKey))
	})

	t.Run("zone2_rate_cap_and_peak_pressure_retained_after_drain", func(t *testing.T) {
		test.eventMonitor.SendStats()
		require.NoError(t, test.statsdClient.Flush())
		resetBindLimiter(t)

		filledPct := freezeAndFillToAtLeast(t, 55)
		triggerUniqueBinds(t, 15)
		unfreezeAndDrain(t)

		test.eventMonitor.SendStats()
		assert.Less(t, test.statsdClient.Get(perfBufferEventsUsed), int64(bindThresh))

		pressure := test.statsdClient.Get(metrics.MetricSamplingPressureLevel)
		assert.GreaterOrEqual(t, pressure, int64(filledPct))
		assert.Less(t, pressure, int64(90))

		assert.Equal(t, int64(15), test.statsdClient.Get(bindTotalKey))
		assert.Equal(t, int64(bindRate), test.statsdClient.Get(bindSampledKey))
		assert.Equal(t, int64(bindRate), test.statsdClient.Get(bindAllowedBetwKey))
		assert.Equal(t, int64(15-bindRate), test.statsdClient.Get(bindDroppedBetwKey))
		assert.Zero(t, test.statsdClient.Get(bindSentBelowKey))
		assert.Zero(t, test.statsdClient.Get(bindDroppedBelowKey))
		assert.Zero(t, test.statsdClient.Get(bindDroppedCritKey))
	})

	t.Run("zone3_critical_pressure_drops_all", func(t *testing.T) {
		test.eventMonitor.SendStats()
		require.NoError(t, test.statsdClient.Flush())
		resetBindLimiter(t)

		filledPct := freezeAndFillToAtLeast(t, 92)
		defer unfreezeAndDrain(t)

		triggerUniqueBinds(t, 10)

		test.eventMonitor.SendStats()
		pressure := test.statsdClient.Get(metrics.MetricSamplingPressureLevel)
		assert.GreaterOrEqual(t, pressure, int64(filledPct))
		assert.LessOrEqual(t, pressure, int64(100))

		assert.Equal(t, int64(10), test.statsdClient.Get(bindTotalKey))
		assert.Zero(t, test.statsdClient.Get(bindSampledKey))
		assert.Equal(t, int64(10), test.statsdClient.Get(bindDroppedCritKey))
		assert.Zero(t, test.statsdClient.Get(bindSentBelowKey))
		assert.Zero(t, test.statsdClient.Get(bindDroppedBelowKey))
		assert.Zero(t, test.statsdClient.Get(bindAllowedBetwKey))
		assert.Zero(t, test.statsdClient.Get(bindDroppedBetwKey))
	})
}
