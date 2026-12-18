// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test && python

package severityproviderimpl

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	anomalydetectionconfig "github.com/DataDog/datadog-agent/comp/anomalydetection/config"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	severityeventsimpl "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/impl"
	config "github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	severityprovider "github.com/DataDog/datadog-agent/comp/logs/severityprovider/def"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

type noopLogComponent struct{}

func (noopLogComponent) Trace(...interface{})                   {}
func (noopLogComponent) Tracef(string, ...interface{})          {}
func (noopLogComponent) Debug(...interface{})                   {}
func (noopLogComponent) Debugf(string, ...interface{})          {}
func (noopLogComponent) Info(...interface{})                    {}
func (noopLogComponent) Infof(string, ...interface{})           {}
func (noopLogComponent) Warn(...interface{}) error              { return nil }
func (noopLogComponent) Warnf(string, ...interface{}) error     { return nil }
func (noopLogComponent) Error(...interface{}) error             { return nil }
func (noopLogComponent) Errorf(string, ...interface{}) error    { return nil }
func (noopLogComponent) Critical(...interface{}) error          { return nil }
func (noopLogComponent) Criticalf(string, ...interface{}) error { return nil }
func (noopLogComponent) Flush()                                 {}

var _ log.Component = noopLogComponent{}

type fakeReader struct {
	level severityeventsdef.SeverityLevel
}

func (r *fakeReader) GetSeverity() severityeventsdef.SeverityLevel { return r.level }

type fakeObserverComponent struct {
	sub               severityeventsdef.SeverityEventsReaderSubscription
	err               error
	unsubscribeCalled bool
	config            severityeventsdef.SeverityEventsConfiguration
	dispatcher        *severityeventsimpl.Dispatcher
	scopedConfig      severityeventsdef.SeverityEventsConfiguration
	scopedListener    severityeventsdef.ScopedSeverityEventListener
	scopedInitial     []severityeventsdef.ScopedSeverityEvent
	watchCalls        []severityeventsdef.ScopeKey
	unwatchCalls      []severityeventsdef.ScopeKey
}

func (f *fakeObserverComponent) GetHandle(string) observerdef.Handle { return nil }
func (f *fakeObserverComponent) DumpMetrics(string) error            { return nil }
func (f *fakeObserverComponent) SubscribeSeverityEvents(cfg severityeventsdef.SeverityEventsConfiguration, listener severityeventsdef.SeverityEventListener) (severityeventsdef.SeverityEventsSubscription, error) {
	if f.err != nil {
		return severityeventsdef.SeverityEventsSubscription{}, f.err
	}
	f.dispatcher = severityeventsimpl.NewDispatcher(cfg, listener)
	return severityeventsdef.SeverityEventsSubscription{
		Dispatcher: f.dispatcher,
		Unsubscribe: func() {
			f.unsubscribeCalled = true
		},
	}, nil
}

func (f *fakeObserverComponent) SubscribeSeverityEventsReader(cfg severityeventsdef.SeverityEventsConfiguration) (severityeventsdef.SeverityEventsReaderSubscription, error) {
	f.config = cfg
	if f.err != nil {
		return severityeventsdef.SeverityEventsReaderSubscription{}, f.err
	}
	if f.sub.Reader == nil {
		return severityeventsimpl.NewSeverityReader(f, cfg)
	}
	return f.sub, nil
}

func (f *fakeObserverComponent) SubscribeScopedSeverityEvents(cfg severityeventsdef.SeverityEventsConfiguration, listener severityeventsdef.ScopedSeverityEventListener) (severityeventsdef.ScopedSeverityEventsSubscription, error) {
	f.scopedConfig = cfg
	if f.err != nil {
		return severityeventsdef.ScopedSeverityEventsSubscription{}, f.err
	}
	f.scopedListener = listener
	for _, evt := range f.scopedInitial {
		listener.OnScopedSeverityTransition(evt)
	}
	return severityeventsdef.ScopedSeverityEventsSubscription{
		Unsubscribe: func() {
			f.unsubscribeCalled = true
		},
	}, nil
}

func (f *fakeObserverComponent) WatchScope(key severityeventsdef.ScopeKey) {
	f.watchCalls = append(f.watchCalls, key)
}

func (f *fakeObserverComponent) UnwatchScope(key severityeventsdef.ScopeKey) {
	f.unwatchCalls = append(f.unwatchCalls, key)
}

func (f *fakeObserverComponent) advance(sec int64, level severityeventsdef.SeverityLevel) {
	f.dispatcher.Advance(sec, level)
}

var _ observerdef.Component = (*fakeObserverComponent)(nil)

func newComponent(t *testing.T, enabled bool, cooldown time.Duration, observer option.Option[observerdef.Component]) (*component, *compdef.TestLifecycle) {
	t.Helper()
	lifecycle := compdef.NewTestLifecycle(t)
	provides, err := NewComponent(Requires{
		Lifecycle: lifecycle,
		Config: config.NewMockWithOverrides(t, map[string]interface{}{
			anomalydetectionconfig.SmartSeverityProfilesEnabledConfigKey: enabled,
			smartSeverityProfilesCooldownConfigKey:                       cooldown,
		}),
		Observer: observer,
		Log:      noopLogComponent{},
	})
	require.NoError(t, err)
	return provides.Comp.(*component), lifecycle
}

func TestLifecycleDisabled(t *testing.T) {
	comp, lifecycle := newComponent(t, false, 0, option.New[observerdef.Component](&fakeObserverComponent{}))
	require.NoError(t, lifecycle.Start(t.Context()))

	level, ok := comp.Current()
	assert.False(t, ok)
	assert.Equal(t, severityeventsdef.SeverityLow, level)
}

func TestLifecycleNoObserverProvided(t *testing.T) {
	comp, lifecycle := newComponent(t, true, 0, option.None[observerdef.Component]())
	require.NoError(t, lifecycle.Start(t.Context()))

	level, ok := comp.Current()
	assert.False(t, ok)
	assert.Equal(t, severityeventsdef.SeverityLow, level)
}

func TestLifecyclePropagatesSubscriptionError(t *testing.T) {
	comp, lifecycle := newComponent(t, true, 0, option.New[observerdef.Component](&fakeObserverComponent{err: assert.AnError}))
	assert.ErrorIs(t, lifecycle.Start(t.Context()), assert.AnError)

	_, ok := comp.Current()
	assert.False(t, ok)
}

func TestLifecycleRegistersAndUnsubscribesReader(t *testing.T) {
	reader := &fakeReader{level: severityeventsdef.SeverityHigh}
	observer := &fakeObserverComponent{}
	observer.sub = severityeventsdef.SeverityEventsReaderSubscription{
		Reader:      reader,
		Unsubscribe: func() { observer.unsubscribeCalled = true },
	}
	comp, lifecycle := newComponent(t, true, 500*time.Millisecond, option.New[observerdef.Component](observer))

	require.NoError(t, lifecycle.Start(t.Context()))
	assert.Equal(t, int64(1), observer.config.CooldownSecs)
	level, ok := comp.Current()
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityHigh, level)

	require.NoError(t, lifecycle.Stop(t.Context()))
	assert.True(t, observer.unsubscribeCalled)
	_, ok = comp.Current()
	assert.False(t, ok)
}

func newScopedComponent(t *testing.T, enabled bool, cooldown time.Duration, observer option.Option[observerdef.Component]) (*component, *compdef.TestLifecycle) {
	t.Helper()
	lifecycle := compdef.NewTestLifecycle(t)
	provides, err := NewComponent(Requires{
		Lifecycle: lifecycle,
		Config: config.NewMockWithOverrides(t, map[string]interface{}{
			anomalydetectionconfig.SmartSeverityProfilesEnabledConfigKey: enabled,
			anomalydetectionconfig.AnomalyScorerScopedEnabledConfigKey:   true,
			smartSeverityProfilesCooldownConfigKey:                       cooldown,
		}),
		Observer: observer,
		Log:      noopLogComponent{},
	})
	require.NoError(t, err)
	return provides.Comp.(*component), lifecycle
}

func TestNewComponentUsesGlobalWhenScopedDisabled(t *testing.T) {
	obs := &fakeObserverComponent{}
	comp, lifecycle := newComponent(t, true, 0, option.New[observerdef.Component](obs))
	require.NoError(t, lifecycle.Start(t.Context()))
	assert.NotNil(t, obs.dispatcher)
	assert.Nil(t, obs.scopedListener)
	assert.Nil(t, comp.scoped.Load())
}

func TestLifecycleReaderHonorsSmartSeverityProfilesCooldown(t *testing.T) {
	observer := &fakeObserverComponent{}
	comp, lifecycle := newComponent(t, true, 10*time.Second, option.New[observerdef.Component](observer))

	require.NoError(t, lifecycle.Start(t.Context()))
	require.NotNil(t, observer.dispatcher)
	assert.Equal(t, int64(10), observer.config.CooldownSecs)

	observer.advance(100, severityeventsdef.SeverityHigh)
	level, ok := comp.Current()
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityHigh, level)

	observer.advance(101, severityeventsdef.SeverityLow)
	level, ok = comp.Current()
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityHigh, level, "cooldown must delay the reader's de-escalation")

	observer.advance(110, severityeventsdef.SeverityLow)
	level, ok = comp.Current()
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityLow, level)
}

func TestScopedDisabledFallsBackToGlobal(t *testing.T) {
	reader := &fakeReader{level: severityeventsdef.SeverityMedium}
	observer := &fakeObserverComponent{
		sub: severityeventsdef.SeverityEventsReaderSubscription{Reader: reader, Unsubscribe: func() {}},
	}
	comp, lifecycle := newComponent(t, true, 0, option.New[observerdef.Component](observer))
	require.NoError(t, lifecycle.Start(t.Context()))

	called := false
	level, ok := comp.CurrentForScope(func() severityeventsdef.ScopeKey {
		called = true
		return severityeventsdef.ScopeKeyForService("checkout")
	})
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityMedium, level)
	assert.False(t, called)
}

func TestScopedLifecycleBootstrapAndErrorCleanup(t *testing.T) {
	checkout := severityeventsdef.ScopeKeyForService("checkout")
	billing := severityeventsdef.ScopeKeyForService("billing")

	obs := &fakeObserverComponent{
		scopedInitial: []severityeventsdef.ScopedSeverityEvent{
			{ScopeKey: checkout, Event: severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityHigh}},
			{ScopeKey: billing, Event: severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityLevel(99)}},
		},
	}
	comp, lifecycle := newScopedComponent(t, true, 1500*time.Millisecond, option.New[observerdef.Component](obs))
	require.NoError(t, lifecycle.Start(t.Context()))
	assert.Equal(t, int64(2), obs.scopedConfig.CooldownSecs)

	level, ok := comp.CurrentForScope(func() severityeventsdef.ScopeKey { return checkout })
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityHigh, level)

	level, ok = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return billing })
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityHigh, level, "out-of-range level should clamp to SeverityHigh")

	disabledComp, disabledLifecycle := newScopedComponent(t, false, 0, option.New[observerdef.Component](&fakeObserverComponent{}))
	require.NoError(t, disabledLifecycle.Start(t.Context()))
	_, ok = disabledComp.CurrentForScope(func() severityeventsdef.ScopeKey { return checkout })
	assert.False(t, ok)

	noObsComp, noObsLifecycle := newScopedComponent(t, true, 0, option.None[observerdef.Component]())
	require.NoError(t, noObsLifecycle.Start(t.Context()))
	_, ok = noObsComp.CurrentForScope(func() severityeventsdef.ScopeKey { return checkout })
	assert.False(t, ok)

	// Bridge falls back to Current() when scopedProvider is nil.
	t.Cleanup(func() {
		severityprovider.SetSeverityProvider(nil)
		severityprovider.SetScopedSeverityProvider(nil)
	})
	severityprovider.SetSeverityProvider(func() (severityeventsdef.SeverityLevel, bool) {
		return severityeventsdef.SeverityMedium, true
	})
	severityprovider.SetScopedSeverityProvider(nil)
	level, ok = severityprovider.CurrentForScope(func() severityeventsdef.ScopeKey { return checkout })
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityMedium, level)

	errObs := &fakeObserverComponent{err: assert.AnError}
	errComp, errLifecycle := newScopedComponent(t, true, 0, option.New[observerdef.Component](errObs))
	assert.ErrorIs(t, errLifecycle.Start(t.Context()), assert.AnError)
	_, ok = errComp.CurrentForScope(func() severityeventsdef.ScopeKey { return checkout })
	assert.False(t, ok)
}

func TestScopedTransitionsIsolationAndStop(t *testing.T) {
	checkout := severityeventsdef.ScopeKeyForService("checkout")
	billing := severityeventsdef.ScopeKeyForService("billing")
	obs := &fakeObserverComponent{}
	comp, lifecycle := newScopedComponent(t, true, 0, option.New[observerdef.Component](obs))
	require.NoError(t, lifecycle.Start(t.Context()))

	// Steady state skips getScope completely.
	getScopeCalled := false
	level, ok := comp.CurrentForScope(func() severityeventsdef.ScopeKey {
		getScopeCalled = true
		return checkout
	})
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityLow, level)
	assert.False(t, getScopeCalled)

	// Escalate checkout; billing and unscoped (key=0) stay Low.
	obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKey: 0,
		Event:    severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityHigh},
	})
	obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKey: checkout,
		Event:    severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityMedium},
	})
	level, ok = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return checkout })
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityMedium, level)

	level, ok = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return billing })
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityLow, level)

	level, ok = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return 0 })
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityLow, level)

	// De-escalate checkout back to Low deletes the key and restores the fast path.
	obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKey: checkout,
		Event:    severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityLow},
	})
	getScopeCalled = false
	level, ok = comp.CurrentForScope(func() severityeventsdef.ScopeKey {
		getScopeCalled = true
		return checkout
	})
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityLow, level)
	assert.False(t, getScopeCalled)

	// Stop unsubscribes, resets availability, and ignores late callbacks.
	require.NoError(t, lifecycle.Stop(t.Context()))
	assert.True(t, obs.unsubscribeCalled)
	obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKey: checkout,
		Event:    severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityHigh},
	})
	level, ok = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return checkout })
	assert.False(t, ok)
	assert.Equal(t, severityeventsdef.SeverityLow, level)
}

func TestScopedConcurrentReadsAndWrites(t *testing.T) {
	obs := &fakeObserverComponent{}
	comp, lifecycle := newScopedComponent(t, true, 0, option.New[observerdef.Component](obs))
	require.NoError(t, lifecycle.Start(t.Context()))
	defer func() { require.NoError(t, lifecycle.Stop(t.Context())) }()

	keys := []severityeventsdef.ScopeKey{
		severityeventsdef.ScopeKeyForService("svc-a"),
		severityeventsdef.ScopeKeyForService("svc-b"),
		severityeventsdef.ScopeKeyForService("svc-c"),
	}

	var wg sync.WaitGroup
	for readerIdx := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			target := keys[idx%len(keys)]
			for range 500 {
				_, _ = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return target })
			}
		}(readerIdx)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for iter := range 200 {
			lvl := severityeventsdef.SeverityLevel(iter % int(severityeventsdef.NumSeverityLevels))
			obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
				ScopeKey: keys[iter%len(keys)],
				Event:    severityeventsdef.SeverityEvent{ToLevel: lvl},
			})
		}
	}()
	wg.Wait()
}

func TestScopedSeverityProvider_OnStartErrorUnwatchesAndClearsObserver(t *testing.T) {
	cfg := config.NewMockFromYAML(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
      opt_in_only: true
`)
	obs := &fakeObserverComponent{err: assert.AnError}
	lc := compdef.NewTestLifecycle(t)
	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Config:    cfg,
		Observer:  option.New[observerdef.Component](obs),
		Log:       noopLogComponent{},
	})
	require.NoError(t, err)
	comp := provides.Comp.(*component)

	billingKey := severityeventsdef.ScopeKeyForService("billing")
	checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
	releaseBilling := comp.AcquireScope(billingKey)
	releaseCheckout := comp.AcquireScope(checkoutKey)
	assert.Empty(t, obs.watchCalls)
	assert.Empty(t, obs.unwatchCalls)

	err = lc.Start(t.Context())
	require.ErrorIs(t, err, assert.AnError)
	assert.ElementsMatch(t, []severityeventsdef.ScopeKey{billingKey, checkoutKey}, obs.watchCalls)
	assert.ElementsMatch(t, []severityeventsdef.ScopeKey{billingKey, checkoutKey}, obs.unwatchCalls)

	comp.watchMu.Lock()
	comp.mu.Lock()
	assert.False(t, comp.active)
	assert.Nil(t, comp.observer)
	comp.mu.Unlock()
	comp.watchMu.Unlock()

	// Releasing pre-acquired scopes after a failed start must not double-unwatch.
	releaseBilling()
	releaseCheckout()
	assert.Len(t, obs.unwatchCalls, 2)
}

type blockingErrorObserver struct {
	fakeObserverComponent
	mu         sync.Mutex
	watched    map[severityeventsdef.ScopeKey]bool
	subEntered chan struct{}
	subRelease chan struct{}
	unwatchLog []severityeventsdef.ScopeKey
}

func (o *blockingErrorObserver) WatchScope(key severityeventsdef.ScopeKey) {
	o.mu.Lock()
	o.watched[key] = true
	o.mu.Unlock()
}

func (o *blockingErrorObserver) UnwatchScope(key severityeventsdef.ScopeKey) {
	o.mu.Lock()
	delete(o.watched, key)
	o.unwatchLog = append(o.unwatchLog, key)
	o.mu.Unlock()
}

func (o *blockingErrorObserver) SubscribeScopedSeverityEvents(_ severityeventsdef.SeverityEventsConfiguration, _ severityeventsdef.ScopedSeverityEventListener) (severityeventsdef.ScopedSeverityEventsSubscription, error) {
	close(o.subEntered)
	<-o.subRelease
	return severityeventsdef.ScopedSeverityEventsSubscription{}, assert.AnError
}

func TestScopedSeverityProvider_OnStopUnwatchesRemainingScopes(t *testing.T) {
	cfg := config.NewMockFromYAML(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
      opt_in_only: true
`)
	obs := &fakeObserverComponent{}
	lc := compdef.NewTestLifecycle(t)
	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Config:    cfg,
		Observer:  option.New[observerdef.Component](obs),
		Log:       noopLogComponent{},
	})
	require.NoError(t, err)
	require.NoError(t, lc.Start(t.Context()))

	checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
	release := provides.Comp.AcquireScope(checkoutKey)
	assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, obs.watchCalls)
	assert.Empty(t, obs.unwatchCalls)

	require.NoError(t, lc.Stop(t.Context()))
	assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, obs.unwatchCalls)

	// Releasing after OnStop must not double-unwatch.
	release()
	assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, obs.unwatchCalls)
}

func TestScopedSeverityProvider_OnStartErrorConcurrentAcquireRelease(t *testing.T) {
	cfg := config.NewMockFromYAML(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
      opt_in_only: true
`)
	obs := &blockingErrorObserver{
		watched:    make(map[severityeventsdef.ScopeKey]bool),
		subEntered: make(chan struct{}),
		subRelease: make(chan struct{}),
	}
	lc := compdef.NewTestLifecycle(t)
	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Config:    cfg,
		Observer:  option.New[observerdef.Component](obs),
		Log:       noopLogComponent{},
	})
	require.NoError(t, err)
	comp := provides.Comp.(*component)

	preKey := severityeventsdef.ScopeKeyForService("pre")
	releasePre := comp.AcquireScope(preKey)
	defer releasePre()

	startErr := make(chan error, 1)
	go func() {
		startErr <- lc.Start(t.Context())
	}()
	<-obs.subEntered

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 50 {
			r := comp.AcquireScope(severityeventsdef.ScopeKeyForService("churn"))
			r()
		}
	}()
	keepKey := severityeventsdef.ScopeKeyForService("kept-until-fail")
	releaseKeep := comp.AcquireScope(keepKey)
	defer releaseKeep()

	close(obs.subRelease)
	require.ErrorIs(t, <-startErr, assert.AnError)
	wg.Wait()

	obs.mu.Lock()
	assert.Empty(t, obs.watched)
	obs.mu.Unlock()

	comp.watchMu.Lock()
	comp.mu.Lock()
	assert.False(t, comp.active)
	assert.Nil(t, comp.observer)
	comp.mu.Unlock()
	comp.watchMu.Unlock()
}

func BenchmarkCurrentForScopeSteadyState(b *testing.B) {
	comp := &component{}
	comp.scoped.Store(&scopedState{})
	key := severityeventsdef.ScopeKeyForService("checkout")
	getScope := func() severityeventsdef.ScopeKey { return key }

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = comp.CurrentForScope(getScope)
	}
}

func BenchmarkCurrentForScopeActive(b *testing.B) {
	comp := &component{}
	comp.scoped.Store(&scopedState{
		elevated: map[severityeventsdef.ScopeKey]severityeventsdef.SeverityLevel{
			severityeventsdef.ScopeKeyForService("svc-a"): severityeventsdef.SeverityMedium,
			severityeventsdef.ScopeKeyForService("svc-b"): severityeventsdef.SeverityHigh,
			severityeventsdef.ScopeKeyForService("svc-c"): severityeventsdef.SeverityHigh,
		},
	})
	key := severityeventsdef.ScopeKeyForService("svc-b")
	getScope := func() severityeventsdef.ScopeKey { return key }

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = comp.CurrentForScope(getScope)
	}
}

func TestAcquireScopeRefCountingAndPreStartReplay(t *testing.T) {
	lc := compdef.NewTestLifecycle(t)
	obs := &fakeObserverComponent{}
	cfg := config.NewMockWithOverrides(t, map[string]interface{}{
		anomalydetectionconfig.SmartSeverityProfilesEnabledConfigKey:   true,
		anomalydetectionconfig.SmartSeverityProfilesOptInOnlyConfigKey: true,
	})
	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Config:    cfg,
		Observer:  option.New[observerdef.Component](obs),
		Log:       noopLogComponent{},
	})
	require.NoError(t, err)

	checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
	billingKey := severityeventsdef.ScopeKeyForService("billing")

	// Key 0 is a no-op.
	provides.Comp.AcquireScope(0)()
	assert.Empty(t, obs.watchCalls)
	assert.Empty(t, obs.unwatchCalls)

	// Acquire before OnStart is replayed when OnStart runs.
	releasePre := provides.Comp.AcquireScope(billingKey)
	assert.Empty(t, obs.watchCalls)

	require.NoError(t, lc.Start(t.Context()))
	assert.Equal(t, []severityeventsdef.ScopeKey{billingKey}, obs.watchCalls)
	assert.NotNil(t, obs.scopedListener, "opt_in_only should auto-enable scoped listener")

	// Multiple containers for the same service share one WatchScope/UnwatchScope pair.
	release1 := provides.Comp.AcquireScope(checkoutKey)
	release2 := provides.Comp.AcquireScope(checkoutKey)
	assert.Equal(t, []severityeventsdef.ScopeKey{billingKey, checkoutKey}, obs.watchCalls)

	release1()
	assert.Empty(t, obs.unwatchCalls)

	// Double-release is idempotent and does not unwatch early or twice.
	release1()
	assert.Empty(t, obs.unwatchCalls)

	release2()
	assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, obs.unwatchCalls)
	release2()
	assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, obs.unwatchCalls)

	releasePre()
	assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey, billingKey}, obs.unwatchCalls)

	require.NoError(t, lc.Stop(t.Context()))
}

type concurrentWatchObserver struct {
	fakeObserverComponent
	mu      sync.Mutex
	watched map[severityeventsdef.ScopeKey]bool
}

func (o *concurrentWatchObserver) WatchScope(key severityeventsdef.ScopeKey) {
	o.mu.Lock()
	o.watched[key] = true
	o.mu.Unlock()
}

func (o *concurrentWatchObserver) UnwatchScope(key severityeventsdef.ScopeKey) {
	o.mu.Lock()
	delete(o.watched, key)
	listener := o.scopedListener
	o.mu.Unlock()

	if listener != nil {
		listener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
			ScopeKey: key,
			Event: severityeventsdef.SeverityEvent{
				FromLevel: severityeventsdef.SeverityHigh,
				ToLevel:   severityeventsdef.SeverityLow,
			},
		})
	}
}

func TestAcquireScopeConcurrentWatchUnwatch(t *testing.T) {
	obs := &concurrentWatchObserver{watched: make(map[severityeventsdef.ScopeKey]bool)}
	lc := compdef.NewTestLifecycle(t)
	cfg := config.NewMockFromYAML(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
      opt_in_only: true
`)
	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Config:    cfg,
		Observer:  option.New[observerdef.Component](obs),
		Log:       noopLogComponent{},
	})
	require.NoError(t, err)
	require.NoError(t, lc.Start(t.Context()))
	defer func() { require.NoError(t, lc.Stop(t.Context())) }()

	key := severityeventsdef.ScopeKeyForService("checkout")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				release := provides.Comp.AcquireScope(key)
				release()
			}
		}()
	}
	wg.Wait()

	assert.False(t, obs.watched[key])

	// Re-acquiring after concurrent churn leaves the observer watching the key.
	release := provides.Comp.AcquireScope(key)
	assert.True(t, obs.watched[key])
	release()
	assert.False(t, obs.watched[key])
}

func TestScopedSeverityProvider_HostAndWorkloadCombination(t *testing.T) {
	cfg := config.NewMockFromYAML(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
anomaly_detection:
  anomaly_scorer:
    scoped:
      enabled: true
      host_scoring:
        max_severity: medium
`)
	obs := &fakeObserverComponent{
		scopedInitial: []severityeventsdef.ScopedSeverityEvent{
			{
				ScopeKind: severityeventsdef.ScopeKindHost,
				Event:     severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityHigh},
			},
		},
	}
	lc := compdef.NewTestLifecycle(t)
	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Config:    cfg,
		Observer:  option.New[observerdef.Component](obs),
		Log:       noopLogComponent{},
	})
	require.NoError(t, err)
	comp := provides.Comp.(*component)
	require.NoError(t, lc.Start(t.Context()))

	// Untagged logs (getScope == nil or key == 0) see uncapped host High.
	sev, ok := comp.CurrentForScope(nil)
	assert.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityHigh, sev)
	sev, ok = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return 0 })
	assert.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityHigh, sev)

	// Tagged service is capped at host_max_severity=medium.
	checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
	sev, ok = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return checkoutKey })
	assert.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityMedium, sev)

	// Service High overrides host cap.
	obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKind: severityeventsdef.ScopeKindService,
		ScopeKey:  checkoutKey,
		Event:     severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityHigh},
	})
	sev, _ = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return checkoutKey })
	assert.Equal(t, severityeventsdef.SeverityHigh, sev)

	// Host drops to Low, workload rises to Medium: untagged logs see Medium, service stays High.
	obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKind: severityeventsdef.ScopeKindHost,
		Event:     severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityLow},
	})
	obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKind: severityeventsdef.ScopeKindWorkload,
		Event:     severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityMedium},
	})
	sev, _ = comp.CurrentForScope(nil)
	assert.Equal(t, severityeventsdef.SeverityMedium, sev)
	sev, _ = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return checkoutKey })
	assert.Equal(t, severityeventsdef.SeverityHigh, sev)

	// Unknown ScopeKind and out-of-range severity clamping do not corrupt state.
	obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKind: severityeventsdef.ScopeKind(99),
		ScopeKey:  0,
		Event:     severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityHigh},
	})
	obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKind: severityeventsdef.ScopeKindWorkload,
		Event:     severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityLevel(-1)},
	})
	sev, _ = comp.CurrentForScope(nil)
	assert.Equal(t, severityeventsdef.SeverityLow, sev)
}

func TestScopedSeverityProvider_InvalidHostMaxSeverityFallback(t *testing.T) {
	cfg := config.NewMockFromYAML(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
anomaly_detection:
  anomaly_scorer:
    scoped:
      enabled: true
      host_scoring:
        max_severity: invalid
`)
	obs := &fakeObserverComponent{}
	lc := compdef.NewTestLifecycle(t)
	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Config:    cfg,
		Observer:  option.New[observerdef.Component](obs),
		Log:       noopLogComponent{},
	})
	require.NoError(t, err)
	comp := provides.Comp.(*component)
	require.NoError(t, lc.Start(t.Context()))

	obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
		ScopeKind: severityeventsdef.ScopeKindHost,
		Event:     severityeventsdef.SeverityEvent{ToLevel: severityeventsdef.SeverityHigh},
	})
	checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
	sev, ok := comp.CurrentForScope(func() severityeventsdef.ScopeKey { return checkoutKey })
	assert.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityHigh, sev)
}

func TestScopedSeverityProvider_ConcurrentHostWorkloadAndServiceUpdates(t *testing.T) {
	cfg := config.NewMockFromYAML(t, `
logs_config:
  experimental_adaptive_sampling:
    smart_severity_profiles:
      enabled: true
anomaly_detection:
  anomaly_scorer:
    scoped:
      enabled: true
`)
	obs := &fakeObserverComponent{}
	lc := compdef.NewTestLifecycle(t)
	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Config:    cfg,
		Observer:  option.New[observerdef.Component](obs),
		Log:       noopLogComponent{},
	})
	require.NoError(t, err)
	comp := provides.Comp.(*component)
	require.NoError(t, lc.Start(t.Context()))

	serviceKey := severityeventsdef.ScopeKeyForService("checkout")
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 300 {
				_, _ = comp.CurrentForScope(nil)
				_, _ = comp.CurrentForScope(func() severityeventsdef.ScopeKey { return serviceKey })
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		kinds := []severityeventsdef.ScopeKind{
			severityeventsdef.ScopeKindService,
			severityeventsdef.ScopeKindHost,
			severityeventsdef.ScopeKindWorkload,
		}
		for iter := range 200 {
			lvl := severityeventsdef.SeverityLevel(iter % int(severityeventsdef.NumSeverityLevels))
			obs.scopedListener.OnScopedSeverityTransition(severityeventsdef.ScopedSeverityEvent{
				ScopeKind: kinds[iter%len(kinds)],
				ScopeKey:  serviceKey,
				Event:     severityeventsdef.SeverityEvent{ToLevel: lvl},
			})
		}
	}()
	wg.Wait()
}
