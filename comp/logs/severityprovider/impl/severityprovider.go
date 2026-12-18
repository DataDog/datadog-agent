// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build python

// Package severityproviderimpl implements the severity provider component.
package severityproviderimpl

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	anomalydetectionconfig "github.com/DataDog/datadog-agent/comp/anomalydetection/config"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	config "github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	severityprovider "github.com/DataDog/datadog-agent/comp/logs/severityprovider/def"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// Requires defines the severity provider component dependencies.
type Requires struct {
	Lifecycle compdef.Lifecycle
	Config    config.Component
	Observer  option.Option[observerdef.Component]
	Log       log.Component
}

// Provides defines the severity provider component output.
type Provides struct {
	Comp severityprovider.Component
}

type readerState struct {
	reader severityeventsdef.Reader
}

type scopedState struct {
	elevated   map[severityeventsdef.ScopeKey]severityeventsdef.SeverityLevel
	host       severityeventsdef.SeverityLevel
	hostEffect severityeventsdef.SeverityLevel
	workload   severityeventsdef.SeverityLevel
}

type component struct {
	reader          atomic.Pointer[readerState]
	scoped          atomic.Pointer[scopedState]
	watchMu         sync.Mutex
	mu              sync.Mutex
	active          bool
	hostMaxSeverity severityeventsdef.SeverityLevel
	staging         map[severityeventsdef.ScopeKey]severityeventsdef.SeverityLevel
	stagingHost     severityeventsdef.SeverityLevel
	stagingWorkload severityeventsdef.SeverityLevel
	observer        observerdef.Component
	watched         map[severityeventsdef.ScopeKey]int
}

const smartSeverityProfilesCooldownConfigKey = "logs_config.experimental_adaptive_sampling.smart_severity_profiles.cooldown"

// smartSeverityProfilesSubscriptionConfig returns the reader configuration for
// smart severity profiles. CooldownSecs has whole-second granularity, so
// sub-second values are rounded rather than truncated to zero.
func smartSeverityProfilesSubscriptionConfig(cfg config.Component) severityeventsdef.SeverityEventsConfiguration {
	cooldown := cfg.GetDuration(smartSeverityProfilesCooldownConfigKey)
	return severityeventsdef.SeverityEventsConfiguration{
		CooldownSecs: int64(cooldown.Round(time.Second) / time.Second),
	}
}

// NewComponent creates the severity provider component.
func NewComponent(reqs Requires) (Provides, error) {
	comp := &component{
		watched: make(map[severityeventsdef.ScopeKey]int),
	}
	var unsubscribe func()

	reqs.Lifecycle.Append(compdef.Hook{
		OnStart: func(_ context.Context) error {
			if !anomalydetectionconfig.SmartSeverityProfilesEnabled(reqs.Config) {
				return nil
			}

			observer, ok := reqs.Observer.Get()
			if !ok {
				reqs.Log.Warnf("[severityprovider] disabled: anomaly-detection observer is not running")
				return nil
			}

			useScoped := anomalydetectionconfig.AnomalyScorerScopedEnabled(reqs.Config) || anomalydetectionconfig.SmartSeverityProfilesOptInOnly(reqs.Config)
			if useScoped {
				hostMaxSeverity := severityeventsdef.SeverityHigh
				maxSevStr, validMaxSev := anomalydetectionconfig.AnomalyScorerScopedHostMaxSeverity(reqs.Config)
				if !validMaxSev {
					reqs.Log.Warnf("[severityprovider] invalid %s value; falling back to %q", anomalydetectionconfig.AnomalyScorerScopedHostMaxSeverityConfigKey, maxSevStr)
				}
				if maxSevStr == "medium" {
					hostMaxSeverity = severityeventsdef.SeverityMedium
				}

				comp.watchMu.Lock()
				comp.mu.Lock()
				comp.active = true
				comp.observer = observer
				comp.hostMaxSeverity = hostMaxSeverity
				comp.staging = make(map[severityeventsdef.ScopeKey]severityeventsdef.SeverityLevel)
				comp.stagingHost = severityeventsdef.SeverityLow
				comp.stagingWorkload = severityeventsdef.SeverityLow
				preWatched := make([]severityeventsdef.ScopeKey, 0, len(comp.watched))
				for key := range comp.watched {
					preWatched = append(preWatched, key)
				}
				comp.mu.Unlock()

				for _, key := range preWatched {
					observer.WatchScope(key)
				}
				comp.watchMu.Unlock()

				subscription, err := observer.SubscribeScopedSeverityEvents(smartSeverityProfilesSubscriptionConfig(reqs.Config), comp)
				if err != nil {
					comp.watchMu.Lock()
					comp.mu.Lock()
					comp.active = false
					comp.observer = nil
					comp.staging = nil
					comp.stagingHost = severityeventsdef.SeverityLow
					comp.stagingWorkload = severityeventsdef.SeverityLow
					comp.scoped.Store(nil)
					toUnwatch := make([]severityeventsdef.ScopeKey, 0, len(comp.watched))
					for key := range comp.watched {
						toUnwatch = append(toUnwatch, key)
					}
					comp.mu.Unlock()
					for _, key := range toUnwatch {
						observer.UnwatchScope(key)
					}
					comp.watchMu.Unlock()
					return err
				}

				comp.mu.Lock()
				if comp.active {
					var initial map[severityeventsdef.ScopeKey]severityeventsdef.SeverityLevel
					if len(comp.staging) > 0 {
						initial = comp.staging
					}
					hostLevel := comp.stagingHost
					workloadLevel := comp.stagingWorkload
					comp.staging = nil
					comp.stagingHost = severityeventsdef.SeverityLow
					comp.stagingWorkload = severityeventsdef.SeverityLow
					comp.scoped.Store(&scopedState{
						elevated:   initial,
						host:       hostLevel,
						hostEffect: min(hostLevel, comp.hostMaxSeverity),
						workload:   workloadLevel,
					})
				}
				comp.mu.Unlock()

				unsubscribe = subscription.Unsubscribe
				reqs.Log.Debugf("registered scoped smart adaptive-sampling severity listener")
				return nil
			}

			subscription, err := observer.SubscribeSeverityEventsReader(smartSeverityProfilesSubscriptionConfig(reqs.Config))
			if err != nil {
				return err
			}

			comp.reader.Store(&readerState{reader: subscription.Reader})
			unsubscribe = subscription.Unsubscribe
			reqs.Log.Debugf("registered smart adaptive-sampling severity reader")
			return nil
		},
		OnStop: func(_ context.Context) error {
			if unsubscribe != nil {
				unsubscribe()
				unsubscribe = nil
			}
			comp.watchMu.Lock()
			comp.mu.Lock()
			comp.active = false
			obs := comp.observer
			comp.observer = nil
			comp.staging = nil
			comp.stagingHost = severityeventsdef.SeverityLow
			comp.stagingWorkload = severityeventsdef.SeverityLow
			comp.scoped.Store(nil)
			toUnwatch := make([]severityeventsdef.ScopeKey, 0, len(comp.watched))
			for key := range comp.watched {
				toUnwatch = append(toUnwatch, key)
			}
			comp.mu.Unlock()
			if obs != nil {
				for _, key := range toUnwatch {
					obs.UnwatchScope(key)
				}
			}
			comp.watchMu.Unlock()
			comp.reader.Store(nil)
			return nil
		},
	})

	return Provides{Comp: comp}, nil
}

// AcquireScope increments the watch reference count for key and returns an idempotent release function.
func (c *component) AcquireScope(key severityeventsdef.ScopeKey) func() {
	if key == 0 {
		return func() {}
	}

	c.watchMu.Lock()
	c.mu.Lock()
	c.watched[key]++
	first := c.watched[key] == 1
	obs := c.observer
	c.mu.Unlock()

	if first && obs != nil {
		obs.WatchScope(key)
	}
	c.watchMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.watchMu.Lock()
			c.mu.Lock()
			c.watched[key]--
			last := c.watched[key] <= 0
			if last {
				delete(c.watched, key)
			}
			obs := c.observer
			c.mu.Unlock()

			if last && obs != nil {
				obs.UnwatchScope(key)
			}
			c.watchMu.Unlock()
		})
	}
}

// Current returns the current severity level, if available.
func (c *component) Current() (severityeventsdef.SeverityLevel, bool) {
	if state := c.reader.Load(); state != nil {
		return state.reader.GetSeverity(), true
	}
	return severityeventsdef.SeverityLow, false
}

// OnScopedSeverityTransition updates the elevated COW snapshot for evt.ScopeKey.
func (c *component) OnScopedSeverityTransition(evt severityeventsdef.ScopedSeverityEvent) {
	level := evt.Event.ToLevel
	if level < severityeventsdef.SeverityLow {
		level = severityeventsdef.SeverityLow
	} else if level > severityeventsdef.SeverityHigh {
		level = severityeventsdef.SeverityHigh
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.active {
		return
	}

	old := c.scoped.Load()
	switch evt.ScopeKind {
	case severityeventsdef.ScopeKindHost:
		if old == nil {
			c.stagingHost = level
			return
		}
		effect := min(level, c.hostMaxSeverity)
		if old.host == level && old.hostEffect == effect {
			return
		}
		c.scoped.Store(&scopedState{
			elevated:   old.elevated,
			host:       level,
			hostEffect: effect,
			workload:   old.workload,
		})
		return
	case severityeventsdef.ScopeKindWorkload:
		if old == nil {
			c.stagingWorkload = level
			return
		}
		if old.workload == level {
			return
		}
		c.scoped.Store(&scopedState{
			elevated:   old.elevated,
			host:       old.host,
			hostEffect: old.hostEffect,
			workload:   level,
		})
		return
	case severityeventsdef.ScopeKindService:
		if evt.ScopeKey == 0 {
			return
		}
	default:
		return
	}

	if old == nil {
		if c.staging != nil {
			if level <= severityeventsdef.SeverityLow {
				delete(c.staging, evt.ScopeKey)
			} else {
				c.staging[evt.ScopeKey] = level
			}
		}
		return
	}

	prevLevel, exists := old.elevated[evt.ScopeKey]
	if level <= severityeventsdef.SeverityLow {
		if !exists {
			return
		}
		if len(old.elevated) == 1 {
			c.scoped.Store(&scopedState{
				host:       old.host,
				hostEffect: old.hostEffect,
				workload:   old.workload,
			})
			return
		}
		next := make(map[severityeventsdef.ScopeKey]severityeventsdef.SeverityLevel, len(old.elevated)-1)
		for key, val := range old.elevated {
			if key != evt.ScopeKey {
				next[key] = val
			}
		}
		c.scoped.Store(&scopedState{
			elevated:   next,
			host:       old.host,
			hostEffect: old.hostEffect,
			workload:   old.workload,
		})
		return
	} else if exists && prevLevel == level {
		return
	}

	next := make(map[severityeventsdef.ScopeKey]severityeventsdef.SeverityLevel, len(old.elevated)+1)
	for key, val := range old.elevated {
		next[key] = val
	}
	next[evt.ScopeKey] = level
	c.scoped.Store(&scopedState{
		elevated:   next,
		host:       old.host,
		hostEffect: old.hostEffect,
		workload:   old.workload,
	})
}

// CurrentForScope returns the severity level for getScope, falling back to Current when scoped mode is inactive.
func (c *component) CurrentForScope(getScope func() severityeventsdef.ScopeKey) (severityeventsdef.SeverityLevel, bool) {
	state := c.scoped.Load()
	if state == nil {
		return c.Current()
	}
	if state.host == severityeventsdef.SeverityLow && state.workload == severityeventsdef.SeverityLow && len(state.elevated) == 0 {
		return severityeventsdef.SeverityLow, true
	}
	if getScope == nil {
		return max(state.workload, state.host), true
	}
	key := getScope()
	if key == 0 {
		return max(state.workload, state.host), true
	}
	return max(state.elevated[key], state.hostEffect), true
}

var (
	_ severityprovider.Component                    = (*component)(nil)
	_ severityeventsdef.ScopedSeverityEventListener = (*component)(nil)
)
