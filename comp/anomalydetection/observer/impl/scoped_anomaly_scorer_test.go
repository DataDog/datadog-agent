// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type collectingScopedListener struct {
	mu     sync.Mutex
	events []severityeventsdef.ScopedSeverityEvent
}

func (listener *collectingScopedListener) OnScopedSeverityTransition(evt severityeventsdef.ScopedSeverityEvent) {
	listener.mu.Lock()
	defer listener.mu.Unlock()
	listener.events = append(listener.events, evt)
}

func (listener *collectingScopedListener) snapshot() []severityeventsdef.ScopedSeverityEvent {
	listener.mu.Lock()
	defer listener.mu.Unlock()
	out := make([]severityeventsdef.ScopedSeverityEvent, len(listener.events))
	copy(out, listener.events)
	return out
}

func (listener *collectingScopedListener) eventsForService(service string) []severityeventsdef.ScopedSeverityEvent {
	key := severityeventsdef.ScopeKeyForService(service)
	var matched []severityeventsdef.ScopedSeverityEvent
	for _, evt := range listener.snapshot() {
		if evt.ScopeKey == key {
			matched = append(matched, evt)
		}
	}
	return matched
}

func fastScopedScorerConfig() ScopedAnomalyScorerConfig {
	cfg := DefaultAnomalyScorerConfig()
	cfg.Alpha = 0.99
	cfg.SaturationK = 1.0
	cfg.WindowSecs = 5
	cfg.ReorderingWindowSecs = 0
	return ScopedAnomalyScorerConfig{Scorer: cfg}
}

func makeServiceMetricAnomaly(seriesName string, ts int64, tags ...string) observerdef.Anomaly {
	return observerdef.Anomaly{
		DetectorName: "bocpd",
		Timestamp:    ts,
		Source: observerdef.SeriesDescriptor{
			Namespace: "test",
			Name:      seriesName,
			Tags:      testCompositeTags(tags),
		},
	}
}

func makeServiceLogAnomaly(seriesName string, ts int64, ctxService string, tags ...string) observerdef.Anomaly {
	anomaly := makeServiceMetricAnomaly(seriesName, ts, tags...)
	anomaly.Type = observerdef.AnomalyTypeLog
	anomaly.Context = &observerdef.MetricContext{Service: ctxService}
	return anomaly
}

func TestScopedAnomalyScorerServiceIsolation(t *testing.T) {
	router := newScopedAnomalyScorer(fastScopedScorerConfig())
	assert.Equal(t, defaultScopedScorerMaxScopes, router.cfg.MaxScopes)
	assert.Equal(t, int64(defaultScopedScorerIdleEvictionSec), router.cfg.IdleEvictionSec)

	listener := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, listener)
	require.NoError(t, err)

	router.ProcessAnomaly(makeServiceMetricAnomaly("s1", 100, "service:checkout", "env:prod"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("s2", 100, "service:checkout", "env:prod"))
	router.Advance(100)

	checkoutEvents := listener.eventsForService("checkout")
	require.Len(t, checkoutEvents, 1)
	assert.Equal(t, severityeventsdef.SeverityHigh, checkoutEvents[0].Event.ToLevel)
	assert.Empty(t, listener.eventsForService("payments"))
	assert.Equal(t, 1, router.ActiveScopeCount())
	assert.Nil(t, router.ActiveCorrelations())
	assert.Nil(t, router.PendingEvents())
}

func TestScopedAnomalyScorerCombinesLogsAndMetricsAndPrecedence(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.Scorer.SaturationK = 5.0
	router := newScopedAnomalyScorer(cfg)

	listener := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, listener)
	require.NoError(t, err)

	// Context.Service takes precedence over service: tag; empty "service:" tag is skipped.
	router.ProcessAnomaly(makeServiceLogAnomaly("log-1", 100, "checkout", "service:wrong-svc"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("metric-1", 100, "service:", "service:checkout"))
	router.Advance(100)

	require.Equal(t, 1, router.ActiveScopeCount())
	checkoutEvents := listener.eventsForService("checkout")
	require.Len(t, checkoutEvents, 1)
	assert.Equal(t, severityeventsdef.SeverityMedium, checkoutEvents[0].Event.ToLevel)
	assert.Empty(t, listener.eventsForService("wrong-svc"))
}

func TestScopedAnomalyScorerIgnoresUnscopedAnomalies(t *testing.T) {
	router := newScopedAnomalyScorer(fastScopedScorerConfig())

	listener := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, listener)
	require.NoError(t, err)

	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 100, "host:h1"))
	router.ProcessAnomaly(makeServiceLogAnomaly("log-empty", 100, "", "service:"))
	router.Advance(100)

	assert.Zero(t, router.ActiveScopeCount())
	assert.Empty(t, listener.snapshot())
}

func TestScopedAnomalyScorerPerScopeCooldownAndMidStreamSubscribe(t *testing.T) {
	router := newScopedAnomalyScorer(fastScopedScorerConfig())
	slowListener := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: 20,
	}, slowListener)
	require.NoError(t, err)

	router.ProcessAnomaly(makeServiceMetricAnomaly("s1", 100, "service:checkout"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("s2", 100, "service:checkout"))
	router.Advance(100)
	require.Len(t, slowListener.eventsForService("checkout"), 1)

	// Mid-stream subscriber receives Low -> High bootstrap immediately.
	lateListener := &collectingScopedListener{}
	_, err = router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, lateListener)
	require.NoError(t, err)
	lateEvents := lateListener.eventsForService("checkout")
	require.Len(t, lateEvents, 1)
	assert.Equal(t, severityeventsdef.SeverityLow, lateEvents[0].Event.FromLevel)
	assert.Equal(t, severityeventsdef.SeverityHigh, lateEvents[0].Event.ToLevel)

	// Another service escalates independently while checkout cools down.
	router.ProcessAnomaly(makeServiceMetricAnomaly("b1", 102, "service:billing"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("b2", 102, "service:billing"))
	router.Advance(110)

	// Window expires at 105: fast listener de-escalates checkout; cooldown holds slowListener at High.
	assert.Equal(t, severityeventsdef.SeverityLow, lastScopedLevel(lateListener.eventsForService("checkout")))
	assert.Equal(t, severityeventsdef.SeverityHigh, lastScopedLevel(slowListener.eventsForService("checkout")))
	assert.Equal(t, severityeventsdef.SeverityHigh, lastScopedLevel(slowListener.eventsForService("billing")))

	router.Advance(125)
	assert.Equal(t, severityeventsdef.SeverityLow, lastScopedLevel(slowListener.eventsForService("checkout")))
	assert.Equal(t, severityeventsdef.SeverityLow, lastScopedLevel(slowListener.eventsForService("billing")))
}

func TestScopedAnomalyScorerUnsubscribeAndReset(t *testing.T) {
	router := newScopedAnomalyScorer(fastScopedScorerConfig())
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, nil)
	require.Error(t, err)

	listener := &collectingScopedListener{}
	sub, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, listener)
	require.NoError(t, err)

	router.ProcessAnomaly(makeServiceMetricAnomaly("s1", 100, "service:checkout"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("s2", 100, "service:checkout"))
	router.Advance(100)
	require.Len(t, listener.eventsForService("checkout"), 1)

	sub.Unsubscribe()
	sub.Unsubscribe() // idempotent

	router.Advance(110)
	assert.Len(t, listener.eventsForService("checkout"), 1)

	router.Reset()
	assert.Zero(t, router.ActiveScopeCount())
}

func TestScopedAnomalyScorerIdleEviction(t *testing.T) {
	var reasons []string
	cfg := fastScopedScorerConfig()
	cfg.IdleEvictionSec = 10
	cfg.OnScopeEvicted = func(reason string) { reasons = append(reasons, reason) }
	router := newScopedAnomalyScorer(cfg)

	listener := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: 25,
	}, listener)
	require.NoError(t, err)

	// Escalation-only subscriber must not block idle eviction.
	escOnly := &collectingScopedListener{}
	_, err = router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
		Filter: severityeventsdef.SeverityEventFilter{
			Direction: severityeventsdef.SeverityEventEscalation,
		},
	}, escOnly)
	require.NoError(t, err)

	router.ProcessAnomaly(makeServiceMetricAnomaly("s1", 100, "service:checkout"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("s2", 100, "service:checkout"))
	router.Advance(100)
	require.Equal(t, 1, router.ActiveScopeCount())

	// Raw score decays after window (105), but cooldown holds listener at High until 125.
	router.Advance(120)
	assert.Equal(t, 1, router.ActiveScopeCount())
	assert.Empty(t, reasons)

	// Cooldown clears at 125; idle TTL (10s) elapses at 135.
	router.Advance(125)
	assert.Equal(t, severityeventsdef.SeverityLow, lastScopedLevel(listener.eventsForService("checkout")))
	router.Advance(134)
	assert.Equal(t, 1, router.ActiveScopeCount())
	router.Advance(135)
	assert.Zero(t, router.ActiveScopeCount())
	assert.Equal(t, []string{scopedEvictionReasonIdle}, reasons)

	// Recreates cleanly on a later anomaly.
	router.ProcessAnomaly(makeServiceMetricAnomaly("s1", 200, "service:checkout"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("s2", 200, "service:checkout"))
	router.Advance(200)
	assert.Equal(t, 1, router.ActiveScopeCount())
	assert.Equal(t, severityeventsdef.SeverityHigh, lastScopedLevel(listener.eventsForService("checkout")))
}

func TestScopedAnomalyScorerLRUCapacityEvictionPrefersLowThenDeescalates(t *testing.T) {
	var reasons []string
	cfg := fastScopedScorerConfig()
	cfg.Scorer.SaturationK = 10.0
	cfg.MaxScopes = 2
	cfg.IdleEvictionSec = 1000
	cfg.OnScopeEvicted = func(reason string) { reasons = append(reasons, reason) }
	router := newScopedAnomalyScorer(cfg)

	listener := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: 30,
	}, listener)
	require.NoError(t, err)

	// Escalation-only subscriber must not receive synthetic Low de-escalation on eviction.
	escOnly := &collectingScopedListener{}
	_, err = router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
		Filter: severityeventsdef.SeverityEventFilter{
			Direction: severityeventsdef.SeverityEventEscalation,
		},
	}, escOnly)
	require.NoError(t, err)

	// Escalate svc-elevated at t=100 (older in LRU), then keep svc-low at Low at t=101 (newer in LRU).
	for idx := range 6 {
		router.ProcessAnomaly(makeServiceMetricAnomaly(fmt.Sprintf("e%d", idx), 100, "service:svc-elevated"))
	}
	router.Advance(100)
	require.Equal(t, severityeventsdef.SeverityHigh, lastScopedLevel(listener.eventsForService("svc-elevated")))

	router.ProcessAnomaly(makeServiceMetricAnomaly("l1", 101, "service:svc-low"))
	router.Advance(106) // svc-low window is empty (Low); svc-elevated stays High due to 30s cooldown.

	// Adding svc-new at MaxScopes=2 must evict svc-low (Pass 1) instead of older svc-elevated.
	for idx := range 6 {
		router.ProcessAnomaly(makeServiceMetricAnomaly(fmt.Sprintf("n%d", idx), 107, "service:svc-new"))
	}
	router.Advance(107)
	assert.Equal(t, 2, router.ActiveScopeCount())
	assert.Equal(t, []string{scopedEvictionReasonCapacity}, reasons)
	assert.Equal(t, severityeventsdef.SeverityHigh, lastScopedLevel(listener.eventsForService("svc-elevated")))
	assert.Equal(t, severityeventsdef.SeverityHigh, lastScopedLevel(listener.eventsForService("svc-new")))

	// Now both scopes are elevated; adding svc-fourth forces Pass 2 eviction of svc-elevated with synthetic Low.
	router.ProcessAnomaly(makeServiceMetricAnomaly("f1", 108, "service:svc-fourth"))
	assert.Equal(t, 2, router.ActiveScopeCount())
	assert.Equal(t, []string{scopedEvictionReasonCapacity, scopedEvictionReasonCapacity}, reasons)

	elevatedEvents := listener.eventsForService("svc-elevated")
	require.Len(t, elevatedEvents, 2)
	assert.Equal(t, severityeventsdef.SeverityHigh, elevatedEvents[1].Event.FromLevel)
	assert.Equal(t, severityeventsdef.SeverityLow, elevatedEvents[1].Event.ToLevel)
	assert.Equal(t, severityeventsdef.SeverityEventDeescalation, elevatedEvents[1].Event.Direction)

	escEvents := escOnly.eventsForService("svc-elevated")
	require.Len(t, escEvents, 1)
	assert.Equal(t, severityeventsdef.SeverityHigh, escEvents[0].Event.ToLevel)
}

type callbackScopedListener struct {
	fn func(evt severityeventsdef.ScopedSeverityEvent)
}

func (listener *callbackScopedListener) OnScopedSeverityTransition(evt severityeventsdef.ScopedSeverityEvent) {
	listener.fn(evt)
}

func TestScopedAnomalyScorerFilteredSubscribersIdleEviction(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.IdleEvictionSec = 5
	router := newScopedAnomalyScorer(cfg)

	deescOnly := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: 20,
		Filter: severityeventsdef.SeverityEventFilter{
			Direction: severityeventsdef.SeverityEventDeescalation,
		},
	}, deescOnly)
	require.NoError(t, err)

	// Matches Low->High only, missing High->Medium and Medium->Low transitions.
	skipMedium := &collectingScopedListener{}
	_, err = router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{
		Filter: severityeventsdef.SeverityEventFilter{
			FromLevels: []severityeventsdef.SeverityLevel{severityeventsdef.SeverityLow, severityeventsdef.SeverityHigh},
			ToLevels:   []severityeventsdef.SeverityLevel{severityeventsdef.SeverityHigh, severityeventsdef.SeverityLow},
		},
	}, skipMedium)
	require.NoError(t, err)

	router.ProcessAnomaly(makeServiceMetricAnomaly("s1", 100, "service:checkout"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("s2", 100, "service:checkout"))
	router.Advance(100)

	// Cooldown holds deescOnly's dispatcher at High even though its filter dropped Low->High.
	router.Advance(115)
	assert.Equal(t, 1, router.ActiveScopeCount())
	assert.Empty(t, deescOnly.eventsForService("checkout"))

	// At 120 cooldown expires and deescOnly receives High->Low; skipMedium reaches Low internally too.
	router.Advance(120)
	deescEvents := deescOnly.eventsForService("checkout")
	require.Len(t, deescEvents, 1)
	assert.Equal(t, severityeventsdef.SeverityLow, deescEvents[0].Event.ToLevel)

	router.Advance(125)
	assert.Zero(t, router.ActiveScopeCount())
}

func TestScopedAnomalyScorerIgnoredLateAnomalyDoesNotEvictOrTouchLRU(t *testing.T) {
	var evicted int
	cfg := fastScopedScorerConfig()
	cfg.MaxScopes = 1
	cfg.IdleEvictionSec = 5
	cfg.Scorer.LateAnomalyBehavior = lateAnomalyIgnore
	cfg.OnScopeEvicted = func(string) { evicted++ }
	router := newScopedAnomalyScorer(cfg)

	router.ProcessAnomaly(makeServiceMetricAnomaly("s1", 100, "service:svc-a"))
	router.Advance(100)
	router.Advance(106) // svc-a becomes idle at 106 (lastAdvancedSec=106)

	// Ignored late anomaly for svc-b must not evict svc-a.
	router.ProcessAnomaly(makeServiceMetricAnomaly("late-b", 105, "service:svc-b"))
	assert.Equal(t, 1, router.ActiveScopeCount())
	assert.Zero(t, evicted)

	// Ignored late anomaly for svc-a must not reset idleSince.
	router.ProcessAnomaly(makeServiceMetricAnomaly("late-a", 105, "service:svc-a"))
	router.Advance(111)
	assert.Zero(t, router.ActiveScopeCount())
	assert.Equal(t, 1, evicted)
}

func TestScopedAnomalyScorerReorderingWindowReplay(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.Scorer.ReorderingWindowSecs = 5
	cfg.Scorer.LateAnomalyBehavior = lateAnomalyIgnore
	router := newScopedAnomalyScorer(cfg)

	listener := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, listener)
	require.NoError(t, err)

	router.Advance(100)
	router.Advance(103)
	router.ProcessAnomaly(makeServiceMetricAnomaly("s1", 101, "service:checkout"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("s2", 101, "service:checkout"))
	router.Advance(104)

	events := listener.eventsForService("checkout")
	require.Len(t, events, 1)
	assert.Equal(t, severityeventsdef.SeverityHigh, events[0].Event.ToLevel)
	assert.Equal(t, int64(101), events[0].Event.HistoricalTimestamp)
}

func TestScopedAnomalyScorerReentrantUnsubscribe(t *testing.T) {
	router := newScopedAnomalyScorer(fastScopedScorerConfig())

	var sub severityeventsdef.ScopedSeverityEventsSubscription
	var calls int
	var err error
	sub, err = router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, &callbackScopedListener{
		fn: func(severityeventsdef.ScopedSeverityEvent) {
			calls++
			sub.Unsubscribe()
		},
	})
	require.NoError(t, err)

	router.ProcessAnomaly(makeServiceMetricAnomaly("s1", 100, "service:checkout"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("s2", 100, "service:checkout"))
	router.Advance(100)
	router.Advance(110)

	assert.Equal(t, 1, calls)
}

func TestScopedAnomalyScorerInvalidConfigClampsToDefaults(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.MaxScopes = -5
	cfg.IdleEvictionSec = -10
	router := newScopedAnomalyScorer(cfg)

	assert.Equal(t, defaultScopedScorerMaxScopes, router.cfg.MaxScopes)
	assert.Equal(t, int64(defaultScopedScorerIdleEvictionSec), router.cfg.IdleEvictionSec)
}

func TestScopedAnomalyScorerConcurrentSubscribeRace(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.MaxScopes = 4
	cfg.IdleEvictionSec = 3
	router := newScopedAnomalyScorer(cfg)

	var activeCallbacks atomic.Int32
	var concurrentViolation atomic.Bool
	sharedListener := &callbackScopedListener{
		fn: func(severityeventsdef.ScopedSeverityEvent) {
			if activeCallbacks.Add(1) > 1 {
				concurrentViolation.Store(true)
			}
			activeCallbacks.Add(-1)
		},
	}

	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stopCh:
				return
			default:
				sub, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, sharedListener)
				assert.NoError(t, err)
				sub.Unsubscribe()
				runtime.Gosched()
			}
		}
	})

	for ts := int64(100); ts < 160; ts++ {
		svc := fmt.Sprintf("svc-%d", ts%8)
		router.ProcessAnomaly(makeServiceMetricAnomaly("a1", ts, "service:"+svc))
		router.ProcessAnomaly(makeServiceMetricAnomaly("a2", ts, "service:"+svc))
		router.Advance(ts)
		require.LessOrEqual(t, router.ActiveScopeCount(), cfg.MaxScopes)
	}

	close(stopCh)
	wg.Wait()
	assert.False(t, concurrentViolation.Load(), "listener invoked concurrently")
}

func BenchmarkScopedAnomalyScorerProcessAnomaly(b *testing.B) {
	router := newScopedAnomalyScorer(fastScopedScorerConfig())
	_, _ = router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, &callbackScopedListener{
		fn: func(severityeventsdef.ScopedSeverityEvent) {},
	})
	anomalies := make([]observerdef.Anomaly, 128)
	for idx := range anomalies {
		anomalies[idx] = makeServiceMetricAnomaly("m", 100, fmt.Sprintf("service:svc-%d", idx))
	}

	b.ResetTimer()
	for idx := 0; idx < b.N; idx++ {
		router.ProcessAnomaly(anomalies[idx%len(anomalies)])
	}
}

func BenchmarkScopedAnomalyScorerAdvance128Scopes(b *testing.B) {
	cfg := fastScopedScorerConfig()
	cfg.IdleEvictionSec = 1 << 30
	router := newScopedAnomalyScorer(cfg)
	_, _ = router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, &callbackScopedListener{
		fn: func(severityeventsdef.ScopedSeverityEvent) {},
	})
	for idx := range 128 {
		router.ProcessAnomaly(makeServiceMetricAnomaly("m", 100, fmt.Sprintf("service:svc-%d", idx)))
	}

	b.ResetTimer()
	for idx := 0; idx < b.N; idx++ {
		router.Advance(int64(100 + idx))
	}
}

func lastScopedLevel(events []severityeventsdef.ScopedSeverityEvent) severityeventsdef.SeverityLevel {
	if len(events) == 0 {
		return severityeventsdef.SeverityLow
	}
	return events[len(events)-1].Event.ToLevel
}

func TestObserverImplSubscribeScopedSeverityEventsThroughEngine(t *testing.T) {
	storage := newTimeSeriesStorage()
	svcCheckout := storage.Add("check", "cpu", 1, 1, []string{"service:checkout"})
	svcBilling := storage.Add("check", "cpu", 1, 1, []string{"service:billing"})

	detector := &anomalyDetector{
		name: "test",
		anomalies: []observerdef.Anomaly{
			{
				Source: observerdef.SeriesDescriptor{
					Namespace: "check",
					Name:      "cpu",
					Tags:      testCompositeTags([]string{"service:checkout"}),
					Aggregate: observerdef.AggregateAverage,
				},
				SourceRef:    &observerdef.QueryHandle{Ref: svcCheckout.Ref, Aggregate: observerdef.AggregateAverage},
				DetectorName: "test",
				Timestamp:    100,
			},
		},
	}

	router := newScopedAnomalyScorer(fastScopedScorerConfig())
	eng := mustNewEngine(engineConfig{
		storage:      storage,
		detectors:    []detectorRegistration{{detector: detector}},
		scopedScorer: router,
	})
	obs := &observerImpl{engine: eng}

	listener := &collectingScopedListener{}
	sub, err := obs.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, listener)
	require.NoError(t, err)
	t.Cleanup(sub.Unsubscribe)

	eng.Advance(100)

	require.Greater(t, lastScopedLevel(listener.eventsForService("checkout")), severityeventsdef.SeverityLow)
	require.Empty(t, listener.eventsForService("billing"))
	require.NotEqual(t, svcCheckout.Ref, svcBilling.Ref)

	require.NoError(t, eng.ResetForReplay(nil, nil, nil, nil, StorageConfig{}, BaselineConfig{}))
	_, err = obs.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, listener)
	require.EqualError(t, err, "no active scoped anomaly scorer")
}

func TestScopedAnomalyScorerDrainAnomalyCounts(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.Scorer.LateAnomalyBehavior = lateAnomalyIgnore
	cfg.Scorer.ReorderingWindowSecs = 0
	router := newScopedAnomalyScorer(cfg)
	router.Advance(100)

	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 101, "service:checkout"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 101, "service:billing"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 101))
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 99, "service:checkout")) // dropped by lateAnomalyIgnore

	scoped, host, workload, ignored, unscoped := router.drainDetailedAnomalyCounts()
	require.EqualValues(t, 2, scoped)
	require.Zero(t, host)
	require.Zero(t, workload)
	require.Zero(t, ignored)
	require.EqualValues(t, 1, unscoped)

	scoped, host, workload, ignored, unscoped = router.drainDetailedAnomalyCounts()
	require.Zero(t, scoped)
	require.Zero(t, host)
	require.Zero(t, workload)
	require.Zero(t, ignored)
	require.Zero(t, unscoped)
}

func hasServiceSeries(t *testing.T, telComp telemetry.Component, metricName, service string) bool {
	t.Helper()
	families, err := telComp.Gather(telemetry.NoFilter)
	require.NoError(t, err)
	fullMetricName := "observer__" + metricName
	for _, family := range families {
		if family.GetName() != fullMetricName {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "service" && lp.GetValue() == service {
					return true
				}
			}
		}
	}
	return false
}

func TestScopedAnomalyScorerPerServiceGaugesLifecycle(t *testing.T) {
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)

	cfg := fastScopedScorerConfig()
	cfg.MaxScopes = 2
	cfg.IdleEvictionSec = 2
	cfg.Scorer.WindowSecs = 1
	cfg.Scorer.ReorderingWindowSecs = 2
	cfg.Gauges = tel.scopedScorerGauges

	router := newScopedAnomalyScorer(cfg)
	router.Advance(100)
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "checkout"))

	// Creating checkout after Advance(100) runs catch-up before attaching gauges, so no spurious 0 series yet.
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 101, "service:checkout"))
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "checkout"))

	router.Advance(101)
	require.True(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "checkout"))
	require.True(t, hasServiceSeries(t, telComp, telemetryScopedScorerSeverity, "checkout"))
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMAFinalized, "checkout"))

	router.Advance(102)
	require.True(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMAFinalized, "checkout"))

	// Capacity LRU eviction deletes victim gauges.
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 102, "service:billing"))
	router.Advance(103)
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 103, "service:payments"))
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "checkout"))
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMAFinalized, "checkout"))
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerSeverity, "checkout"))
	require.True(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "billing"))

	// Idle eviction deletes remaining gauges once settled back to Low.
	for sec := int64(104); sec <= 130; sec++ {
		router.Advance(sec)
	}
	require.Zero(t, router.ActiveScopeCount())
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "billing"))
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerSeverity, "payments"))

	// Reset deletes gauges for active scopes.
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 131, "service:auth"))
	router.Advance(131)
	require.True(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "auth"))
	router.Reset()
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "auth"))
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerSeverity, "auth"))
}

func TestScopedAnomalyScorerFilterWatchedScopes(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.FilterWatchedScopes = true
	router := newScopedAnomalyScorer(cfg)

	listener := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, listener)
	require.NoError(t, err)

	// Unwatched services are dropped before creating a child scorer.
	router.Advance(100)
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 101, "service:ignored"))
	router.Advance(101)
	require.Zero(t, router.ActiveScopeCount())
	require.Empty(t, listener.snapshot())

	// Watched services are scored and emit transitions normally.
	checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
	router.WatchScope(checkoutKey)
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 102, "service:checkout"))
	router.Advance(102)
	require.Equal(t, 1, router.ActiveScopeCount())
	events := listener.eventsForService("checkout")
	require.NotEmpty(t, events)
	require.Greater(t, lastScopedLevel(events), severityeventsdef.SeverityLow)

	// UnwatchScope evicts the active child scorer immediately and emits Low de-escalation.
	router.UnwatchScope(checkoutKey)
	require.Zero(t, router.ActiveScopeCount())
	events = listener.eventsForService("checkout")
	require.Equal(t, severityeventsdef.SeverityLow, lastScopedLevel(events))

	// Subsequent anomalies for the unwatched service are ignored again.
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 103, "service:checkout"))
	router.Advance(103)
	require.Zero(t, router.ActiveScopeCount())
}

func TestScopedAnomalyScorerUnwatchDuringPausedAdvance(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.FilterWatchedScopes = true
	router := newScopedAnomalyScorer(cfg)

	listener := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, listener)
	require.NoError(t, err)

	checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
	router.WatchScope(checkoutKey)
	router.Advance(100)
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 101, "service:checkout"))

	// Pause Advance after snapshotting dispatchers (still Low) and before feeding them.
	paused := make(chan struct{})
	resume := make(chan struct{})
	var once sync.Once
	router.testHooks.beforeAdvanceDeliver = func() {
		once.Do(func() {
			close(paused)
			<-resume
		})
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		router.Advance(101)
	}()

	<-paused
	router.UnwatchScope(checkoutKey)
	close(resume)
	<-done

	require.Zero(t, router.ActiveScopeCount())
	require.Empty(t, listener.eventsForService("checkout"))
}

func TestReadScopedAnomalyScorerConfig(t *testing.T) {
	base := DefaultAnomalyScorerConfig()

	// Schema defaults match Go fallback constants.
	defaultCfg := configmock.New(t)
	parsed, perServiceTelemetry := readScopedAnomalyScorerConfig(defaultCfg, scopedScorerConfigPrefix, base)
	require.Equal(t, defaultScopedScorerMaxScopes, parsed.MaxScopes)
	require.Equal(t, int64(defaultScopedScorerIdleEvictionSec), parsed.IdleEvictionSec)
	require.True(t, parsed.HostScoringEnabled)
	require.True(t, parsed.WorkloadScoringEnabled)
	require.False(t, perServiceTelemetry)
	require.Equal(t, defaultScopedScorerMaxScopes, defaultCfg.GetInt(scopedScorerConfigPrefix+"max_scopes"))
	require.Equal(t, time.Duration(defaultScopedScorerIdleEvictionSec)*time.Second, defaultCfg.GetDuration(scopedScorerConfigPrefix+"idle_eviction_ttl"))

	// Valid custom values are respected.
	customCfg := configmock.NewFromYAML(t, `
anomaly_detection:
  anomaly_scorer:
    scoped:
      enabled: true
      host_scoring:
        enabled: false
      workload_scoring:
        enabled: true
      max_scopes: 42
      idle_eviction_ttl: 15m
      per_service_telemetry: true
`)
	parsed, perServiceTelemetry = readScopedAnomalyScorerConfig(customCfg, scopedScorerConfigPrefix, base)
	require.Equal(t, 42, parsed.MaxScopes)
	require.Equal(t, int64(900), parsed.IdleEvictionSec)
	require.False(t, parsed.HostScoringEnabled)
	require.True(t, parsed.WorkloadScoringEnabled)
	require.True(t, perServiceTelemetry)
	require.Equal(t, base.LowThreshold, parsed.HostScorer.LowThreshold)
	require.Equal(t, base.HighThreshold, parsed.HostScorer.HighThreshold)
	require.Equal(t, base.SaturationK, parsed.HostScorer.SaturationK)
	require.Equal(t, base.MarginPct, parsed.HostScorer.MarginPct)
	require.Equal(t, base.LowThreshold, parsed.WorkloadScorer.LowThreshold)

	// Per-scorer overrides replace only configured fields; invalid saturation_k falls back.
	overrideCfg := configmock.NewFromYAML(t, `
anomaly_detection:
  anomaly_scorer:
    scoped:
      enabled: true
      host_scoring:
        low_threshold: 0.25
        saturation_k: 0
      workload_scoring:
        high_threshold: 0.55
        margin_pct: 0.1
`)
	parsed, _ = readScopedAnomalyScorerConfig(overrideCfg, scopedScorerConfigPrefix, base)
	require.True(t, parsed.HostScoringEnabled)
	require.True(t, parsed.WorkloadScoringEnabled)
	require.Equal(t, 0.25, parsed.HostScorer.LowThreshold)
	require.Equal(t, base.HighThreshold, parsed.HostScorer.HighThreshold)
	require.Equal(t, base.SaturationK, parsed.HostScorer.SaturationK)
	require.Equal(t, base.MarginPct, parsed.HostScorer.MarginPct)
	require.Equal(t, base.LowThreshold, parsed.WorkloadScorer.LowThreshold)
	require.Equal(t, 0.55, parsed.WorkloadScorer.HighThreshold)
	require.Equal(t, base.SaturationK, parsed.WorkloadScorer.SaturationK)
	require.Equal(t, 0.1, parsed.WorkloadScorer.MarginPct)

	// Invalid values clamp back to safe defaults.
	invalidCfg := configmock.NewFromYAML(t, `
anomaly_detection:
  anomaly_scorer:
    scoped:
      max_scopes: 0
      idle_eviction_ttl: 500ms
`)
	parsed, perServiceTelemetry = readScopedAnomalyScorerConfig(invalidCfg, scopedScorerConfigPrefix, base)
	require.Equal(t, defaultScopedScorerMaxScopes, parsed.MaxScopes)
	require.Equal(t, int64(defaultScopedScorerIdleEvictionSec), parsed.IdleEvictionSec)
	require.False(t, perServiceTelemetry)
}

func TestObserverNewComponentScopedScorerConfigGate(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  anomaly_scorer:
    dry_run:
      enabled: true
`)
		provides, err := NewComponent(Requires{
			Lifecycle: &testLifecycle{},
			Config:    cfg,
			Telemetry: telemetryimpl.NewMock(t),
		})
		require.NoError(t, err)
		obs := provides.Comp.(*observerImpl)
		require.Nil(t, obs.engine.scopedScorer)
	})

	t.Run("enabled wires scoped scorer and telemetry", func(t *testing.T) {
		cfg := configmock.NewFromYAML(t, `
anomaly_detection:
  anomaly_scorer:
    dry_run:
      enabled: true
    scoped:
      enabled: true
      max_scopes: 32
      idle_eviction_ttl: 5m
      per_service_telemetry: true
`)
		provides, err := NewComponent(Requires{
			Lifecycle: &testLifecycle{},
			Config:    cfg,
			Telemetry: telemetryimpl.NewMock(t),
		})
		require.NoError(t, err)
		obs := provides.Comp.(*observerImpl)
		require.NotNil(t, obs.engine.scopedScorer)
		require.True(t, obs.engine.scopedScorer.cfg.HostScoringEnabled)
		require.True(t, obs.engine.scopedScorer.cfg.WorkloadScoringEnabled)
		require.Equal(t, 32, obs.engine.scopedScorer.cfg.MaxScopes)
		require.Equal(t, int64(300), obs.engine.scopedScorer.cfg.IdleEvictionSec)
		require.True(t, obs.engine.scopedScorer.cfg.Gauges.enabled())
	})
}

func TestScopedAnomalyScorer_ClassifyAnomalyScope(t *testing.T) {
	kind, svc, ignored := classifyAnomalyScope(makeServiceMetricAnomaly("cpu", 10, "service:web"), true)
	require.False(t, ignored)
	require.Equal(t, severityeventsdef.ScopeKindService, kind)
	require.Equal(t, "web", svc)

	// datadog.* self-metrics are always ignored, even with a service tag.
	_, _, ignored = classifyAnomalyScope(makeServiceMetricAnomaly("datadog.agent.cpu", 10), true)
	require.True(t, ignored)
	_, _, ignored = classifyAnomalyScope(makeServiceMetricAnomaly("datadog.agent.cpu", 10, "service:datadog-agent"), true)
	require.True(t, ignored)

	// Log-derived anomalies (Context != nil) without a service route to workload.
	logAnomaly := observerdef.Anomaly{
		Timestamp: 10,
		Source: observerdef.SeriesDescriptor{
			Namespace: "log_error_count",
			Name:      "error_count",
		},
		Context: &observerdef.MetricContext{Example: "connection refused"},
	}
	kind, svc, ignored = classifyAnomalyScope(logAnomaly, true)
	require.False(t, ignored)
	require.Equal(t, severityeventsdef.ScopeKindWorkload, kind)
	require.Empty(t, svc)

	// Workload-tagged anomalies route to workload when HostAndWorkloadEnabled is true.
	kind, svc, ignored = classifyAnomalyScope(makeServiceMetricAnomaly("container.memory.working_set", 10, "kube_namespace:default"), true)
	require.False(t, ignored)
	require.Equal(t, severityeventsdef.ScopeKindWorkload, kind)
	require.Empty(t, svc)

	kind, svc, ignored = classifyAnomalyScope(makeServiceMetricAnomaly("kubernetes.memory.usage", 10, "pod_name:web-1"), true)
	require.False(t, ignored)
	require.Equal(t, severityeventsdef.ScopeKindWorkload, kind)
	require.Empty(t, svc)

	// When HostAndWorkloadEnabled is false, workload tag scan is skipped (returns host, dropped by ProcessAnomaly).
	kind, svc, ignored = classifyAnomalyScope(makeServiceMetricAnomaly("container.memory.working_set", 10, "kube_namespace:default"), false)
	require.False(t, ignored)
	require.Equal(t, severityeventsdef.ScopeKindHost, kind)
	require.Empty(t, svc)

	// Unscoped metric without workload tags routes to host.
	kind, svc, ignored = classifyAnomalyScope(makeServiceMetricAnomaly("system.cpu.user", 10, "host:web-1"), true)
	require.False(t, ignored)
	require.Equal(t, severityeventsdef.ScopeKindHost, kind)
	require.Empty(t, svc)
}

func TestScopedAnomalyScorer_HostAndWorkloadRoutingAndLifecycle(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.HostScoringEnabled = true
	cfg.WorkloadScoringEnabled = true
	cfg.IdleEvictionSec = 5
	cfg.Scorer.ReorderingWindowSecs = 2
	cfg.Scorer.LateAnomalyBehavior = lateAnomalyClamp
	telComp := telemetryimpl.NewMock(t)
	tel := newObserverTelemetry(telComp)
	cfg.Gauges = tel.scopedScorerGauges

	router := newScopedAnomalyScorer(cfg)
	subCfg := severityeventsdef.SeverityEventsConfiguration{}
	collector := &collectingScopedListener{}
	sub, err := router.SubscribeScopedSeverityEvents(subCfg, collector)
	require.NoError(t, err)

	// Host anomalies across 2 CPU cores deduplicate to 1 series (remains Medium, not High),
	// while a distinct host metric contributes a second series.
	router.ProcessAnomaly(makeServiceMetricAnomaly("system.cpu.user", 100, "core:0"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("system.cpu.user", 100, "core:1"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("container.memory.working_set", 100, "container_id:abc"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("datadog.agent.running", 100, "service:agent"))
	router.Advance(100)

	scoped, host, workload, ignored, unscoped := router.drainDetailedAnomalyCounts()
	require.Zero(t, scoped)
	require.EqualValues(t, 2, host)
	require.EqualValues(t, 1, workload)
	require.EqualValues(t, 1, ignored)
	require.Zero(t, unscoped)

	require.True(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "_host"))
	require.True(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "_workload"))

	// Late replay with deduplicateByMetricName=true still collapses cores.
	router.Advance(101)
	router.ProcessAnomaly(makeServiceMetricAnomaly("system.cpu.user", 101, "core:2"))
	router.Advance(102)

	// Advance past IdleEvictionSec; host and workload de-escalate to Low and are never evicted.
	for sec := int64(103); sec <= 130; sec++ {
		router.Advance(sec)
	}
	events := collector.snapshot()
	var sawHostLow, sawWorkloadLow bool
	for _, evt := range events {
		if evt.ScopeKind == severityeventsdef.ScopeKindHost && evt.Event.ToLevel == severityeventsdef.SeverityLow {
			sawHostLow = true
		}
		if evt.ScopeKind == severityeventsdef.ScopeKindWorkload && evt.Event.ToLevel == severityeventsdef.SeverityLow {
			sawWorkloadLow = true
		}
	}
	require.True(t, sawHostLow)
	require.True(t, sawWorkloadLow)
	require.NotNil(t, router.hostEntry)
	require.NotNil(t, router.workloadEntry)

	// Unsubscribe removes dispatchers from hostEntry and workloadEntry.
	sub.Unsubscribe()
	router.mu.Lock()
	require.Empty(t, router.hostEntry.dispatchers)
	require.Empty(t, router.workloadEntry.dispatchers)
	router.mu.Unlock()

	// Reset clears hostEntry, workloadEntry, and their gauges.
	router.Reset()
	require.Nil(t, router.hostEntry)
	require.Nil(t, router.workloadEntry)
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "_host"))
	require.False(t, hasServiceSeries(t, telComp, telemetryScopedScorerEWMA, "_workload"))
}

func TestScopedAnomalyScorer_HostAndWorkloadThresholdOverrides(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.HostScoringEnabled = true
	cfg.WorkloadScoringEnabled = true
	cfg.HostScorer = cfg.Scorer
	cfg.HostScorer.HighThreshold = 0.99
	cfg.WorkloadScorer = cfg.Scorer
	cfg.WorkloadScorer.HighThreshold = 0.20

	router := newScopedAnomalyScorer(cfg)
	collector := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, collector)
	require.NoError(t, err)

	// Send 1 anomaly to host and 1 to workload; workload reaches High while host stays below 0.99.
	router.ProcessAnomaly(makeServiceMetricAnomaly("system.cpu.user", 100, "host:web-1"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("container.memory.working_set", 100, "container_id:abc"))
	router.Advance(100)

	var hostMax, workloadMax severityeventsdef.SeverityLevel
	for _, evt := range collector.snapshot() {
		switch evt.ScopeKind {
		case severityeventsdef.ScopeKindHost:
			if evt.Event.ToLevel > hostMax {
				hostMax = evt.Event.ToLevel
			}
		case severityeventsdef.ScopeKindWorkload:
			if evt.Event.ToLevel > workloadMax {
				workloadMax = evt.Event.ToLevel
			}
		}
	}
	require.Less(t, hostMax, severityeventsdef.SeverityHigh)
	require.Equal(t, severityeventsdef.SeverityHigh, workloadMax)
}

func TestScopedAnomalyScorer_IndependentHostAndWorkloadGating(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.HostScoringEnabled = true
	cfg.WorkloadScoringEnabled = false

	router := newScopedAnomalyScorer(cfg)
	router.ProcessAnomaly(makeServiceMetricAnomaly("system.cpu.user", 100, "host:web-1"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("container.memory.working_set", 100, "container_id:abc"))

	scoped, host, workload, ignored, unscoped := router.drainDetailedAnomalyCounts()
	require.Zero(t, scoped)
	require.EqualValues(t, 1, host)
	require.Zero(t, workload)
	require.Zero(t, ignored)
	require.EqualValues(t, 1, unscoped)
}

func TestScopedAnomalyScorer_FilterWatchedScopesAllowsHostAndWorkload(t *testing.T) {
	cfg := fastScopedScorerConfig()
	cfg.FilterWatchedScopes = true
	cfg.HostScoringEnabled = true
	cfg.WorkloadScoringEnabled = true

	router := newScopedAnomalyScorer(cfg)
	collector := &collectingScopedListener{}
	_, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, collector)
	require.NoError(t, err)

	router.Advance(100)
	router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 101, "service:ignored"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("system.cpu.user", 101, "host:web-1"))
	router.ProcessAnomaly(makeServiceMetricAnomaly("container.memory.working_set", 101, "container_id:abc"))
	router.Advance(101)

	scoped, host, workload, ignored, unscoped := router.drainDetailedAnomalyCounts()
	require.Zero(t, scoped)
	require.EqualValues(t, 1, host)
	require.EqualValues(t, 1, workload)
	require.Zero(t, ignored)
	require.Zero(t, unscoped)
	require.Zero(t, router.ActiveScopeCount())

	var sawHost, sawWorkload, sawService bool
	for _, evt := range collector.snapshot() {
		switch evt.ScopeKind {
		case severityeventsdef.ScopeKindHost:
			if evt.Event.ToLevel > severityeventsdef.SeverityLow {
				sawHost = true
			}
		case severityeventsdef.ScopeKindWorkload:
			if evt.Event.ToLevel > severityeventsdef.SeverityLow {
				sawWorkload = true
			}
		case severityeventsdef.ScopeKindService:
			sawService = true
		}
	}
	require.True(t, sawHost)
	require.True(t, sawWorkload)
	require.False(t, sawService)
}

type blockingInitialListener struct {
	onInitial func()
}

func (b *blockingInitialListener) OnScopedSeverityTransition(evt severityeventsdef.ScopedSeverityEvent) {
	if evt.Event.FromLevel == severityeventsdef.SeverityLow && evt.Event.ToLevel > severityeventsdef.SeverityLow && b.onInitial != nil {
		b.onInitial()
	}
}

type evictionSignalingGauge struct {
	telemetry.Gauge
	onDelete func(tagsValue ...string)
}

func (g *evictionSignalingGauge) Delete(tagsValue ...string) {
	g.Gauge.Delete(tagsValue...)
	if g.onDelete != nil {
		g.onDelete(tagsValue...)
	}
}

type subResult struct {
	sub severityeventsdef.ScopedSeverityEventsSubscription
	err error
}

func TestScopedAnomalyScorerSubscribeAdvanceUnwatchConcurrent(t *testing.T) {
	t.Run("subscribe during paused Advance does not deadlock with UnwatchScope", func(t *testing.T) {
		cfg := fastScopedScorerConfig()
		cfg.Scorer.SaturationK = 10.0
		cfg.FilterWatchedScopes = true
		router := newScopedAnomalyScorer(cfg)

		existingListener := &collectingScopedListener{}
		existingSub, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, existingListener)
		require.NoError(t, err)
		t.Cleanup(existingSub.Unsubscribe)

		billingKey := severityeventsdef.ScopeKeyForService("billing")
		checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
		router.WatchScope(billingKey)
		router.WatchScope(checkoutKey)
		router.Advance(100)
		// Elevate billing to High (6 distinct series with SaturationK=10) while checkout stays Low (1 series).
		for idx := range 6 {
			router.ProcessAnomaly(makeServiceMetricAnomaly(fmt.Sprintf("b%d", idx), 101, "service:billing"))
		}
		router.Advance(101)
		require.Equal(t, severityeventsdef.SeverityHigh, lastScopedLevel(existingListener.eventsForService("billing")))

		// Trigger a Low-scoring checkout state update and pause Advance before dispatcher delivery.
		router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 102, "service:checkout"))
		advPaused := make(chan struct{})
		advResume := make(chan struct{})
		var advOnce sync.Once
		router.testHooks.beforeAdvanceDeliver = func() {
			advOnce.Do(func() {
				close(advPaused)
				<-advResume
			})
		}

		advDone := make(chan struct{})
		go func() {
			defer close(advDone)
			router.Advance(102)
		}()
		<-advPaused

		// Start SubscribeScopedSeverityEvents and hold sub.mu inside DeliverInitial for billing.
		// Regardless of map iteration order over router.entries, checkout remains Low so its
		// DeliverInitial does not block and UnwatchScope(checkoutKey) produces no de-escalation.
		subEntered := make(chan struct{})
		subRelease := make(chan struct{})
		var subOnce sync.Once
		subDone := make(chan subResult, 1)
		go func() {
			sub, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, &blockingInitialListener{
				onInitial: func() {
					subOnce.Do(func() {
						close(subEntered)
						<-subRelease
					})
				},
			})
			subDone <- subResult{sub: sub, err: err}
		}()
		select {
		case <-subEntered:
		case res := <-subDone:
			require.NoError(t, res.err)
			require.FailNow(t, "SubscribeScopedSeverityEvents returned before delivering initial event")
		}

		// Resume Advance (which locks child.sub.mu before child.mu), then unwatch checkout while Subscribe holds sub.mu.
		close(advResume)
		unwatchDone := make(chan struct{})
		go func() {
			defer close(unwatchDone)
			router.UnwatchScope(checkoutKey)
		}()

		<-unwatchDone
		close(subRelease)
		res := <-subDone
		require.NoError(t, res.err)
		res.sub.Unsubscribe()
		<-advDone

		require.Equal(t, 1, router.ActiveScopeCount())
		require.Empty(t, existingListener.eventsForService("checkout"))
	})

	t.Run("unwatching elevated scope while Subscribe holds sub.mu preserves ordering without deadlock", func(t *testing.T) {
		evicted := make(chan struct{})
		var evictOnce sync.Once
		cfg := fastScopedScorerConfig()
		cfg.FilterWatchedScopes = true
		cfg.Gauges = scorerGauges{
			ewma: &evictionSignalingGauge{
				Gauge: telemetryimpl.NewMock(t).NewGauge("observer", "test_unwatch_ewma", []string{"service"}, "test"),
				onDelete: func(tagsValue ...string) {
					if len(tagsValue) == 1 && tagsValue[0] == "billing" {
						evictOnce.Do(func() { close(evicted) })
					}
				},
			},
		}
		router := newScopedAnomalyScorer(cfg)

		billingKey := severityeventsdef.ScopeKeyForService("billing")
		router.WatchScope(billingKey)
		router.Advance(100)
		router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", 101, "service:billing"))
		router.Advance(101)
		require.Equal(t, 1, router.ActiveScopeCount())

		collector := &collectingScopedListener{}
		subEntered := make(chan struct{})
		subRelease := make(chan struct{})
		var subOnce sync.Once
		subDone := make(chan subResult, 1)
		go func() {
			sub, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, &callbackScopedListener{
				fn: func(evt severityeventsdef.ScopedSeverityEvent) {
					collector.OnScopedSeverityTransition(evt)
					if evt.Event.FromLevel == severityeventsdef.SeverityLow && evt.Event.ToLevel > severityeventsdef.SeverityLow {
						subOnce.Do(func() {
							close(subEntered)
							<-subRelease
						})
					}
				},
			})
			subDone <- subResult{sub: sub, err: err}
		}()
		select {
		case <-subEntered:
		case res := <-subDone:
			require.NoError(t, res.err)
			require.FailNow(t, "SubscribeScopedSeverityEvents returned before delivering initial event")
		}

		unwatchDone := make(chan struct{})
		go func() {
			defer close(unwatchDone)
			router.UnwatchScope(billingKey)
		}()

		<-evicted
		close(subRelease)
		<-unwatchDone
		res := <-subDone
		require.NoError(t, res.err)
		res.sub.Unsubscribe()

		events := collector.eventsForService("billing")
		require.Len(t, events, 2)
		assert.Equal(t, severityeventsdef.SeverityLow, events[0].Event.FromLevel)
		assert.Equal(t, severityeventsdef.SeverityHigh, events[0].Event.ToLevel)
		assert.Equal(t, severityeventsdef.SeverityHigh, events[1].Event.FromLevel)
		assert.Equal(t, severityeventsdef.SeverityLow, events[1].Event.ToLevel)
	})

	t.Run("concurrent Subscribe, Advance, and Watch/Unwatch", func(t *testing.T) {
		cfg := fastScopedScorerConfig()
		cfg.FilterWatchedScopes = true
		router := newScopedAnomalyScorer(cfg)
		key := severityeventsdef.ScopeKeyForService("checkout")

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			for sec := int64(100); sec < 200; sec++ {
				router.ProcessAnomaly(makeServiceMetricAnomaly("cpu", sec, "service:checkout"))
				router.Advance(sec)
			}
		}()
		go func() {
			defer wg.Done()
			for range 100 {
				router.WatchScope(key)
				router.UnwatchScope(key)
			}
		}()
		go func() {
			defer wg.Done()
			for range 100 {
				sub, err := router.SubscribeScopedSeverityEvents(severityeventsdef.SeverityEventsConfiguration{}, &collectingScopedListener{})
				require.NoError(t, err)
				sub.Unsubscribe()
			}
		}()
		wg.Wait()
	})
}
