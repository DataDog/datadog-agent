// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	healthplatformdef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/api"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	schedulerName = "clusterchecks"
	logFrequency  = 100
)

type state int

const (
	unknown state = iota
	leader
	follower
)

// pluggableAutoConfig describes the AC methods we use and allows
// to mock it for tests (see mockedPluggableAutoConfig)
type pluggableAutoConfig interface {
	AddScheduler(string, scheduler.Scheduler, bool)
	RemoveScheduler(string)
}

// Handler is the glue holding all components for cluster-checks management
type Handler struct {
	autoconfig              pluggableAutoConfig
	dispatcher              *dispatcher
	leaderStatusFreq        time.Duration
	warmupDuration          time.Duration
	leaderStatusCallback    types.LeaderIPCallback
	leadershipChan          chan state
	leaderForwarder         *api.LeaderForwarder
	m                       sync.RWMutex // Below fields protected by the mutex
	state                   state
	schedulerWrapperFactory SchedulerWrapperFactory
	leaderIP                string
	errCount                int
}

// NewHandler returns a populated Handler
// It will hook on the specified AutoConfig instance at Start.
// healthPlatform may be nil when health platform reporting is unavailable.
func NewHandler(ac pluggableAutoConfig, tagger tagger.Component, healthPlatform healthplatformdef.Component) (*Handler, error) {
	if ac == nil {
		return nil, errors.New("empty autoconfig object")
	}
	h := &Handler{
		autoconfig:       ac,
		leaderStatusFreq: 1 * time.Second,
		warmupDuration:   pkgconfigsetup.Datadog().GetDuration("cluster_checks.warmup_duration") * time.Second,
		leadershipChan:   make(chan state, 1),
		dispatcher:       newDispatcher(tagger, healthPlatform),
	}

	if pkgconfigsetup.Datadog().GetBool("leader_election") {
		h.leaderForwarder = api.GetGlobalLeaderForwarder()
		callback, err := getLeaderIPCallback()
		if err != nil {
			return nil, err
		}
		h.leaderStatusCallback = callback
	}

	// Cache a pointer to the handler for the agent status command
	key := cache.BuildAgentKey(handlerCacheKey)
	cache.Cache.Set(key, h, cache.NoExpiration)

	return h, nil
}

// Run is the main goroutine for the handler. It has to
// be called in a goroutine with a cancellable context.
func (h *Handler) Run(ctx context.Context) {
	h.m.Lock()
	if h.leaderStatusCallback != nil {
		go h.leaderWatch(ctx)
	} else {
		// With no leader election enabled, we assume only one DCA is running
		h.state = leader
		h.leadershipChan <- leader
	}
	h.m.Unlock()

	for {
		// Follower / unknown
		select {
		case <-ctx.Done():
			return
		case newState := <-h.leadershipChan:
			if newState != leader {
				// Still follower, go back to select
				continue
			}
		}

		// Leading, start warmup
		log.Infof("Becoming leader, waiting %s for node-agents to report", h.warmupDuration)
		span := tracer.StartSpan("cluster_checks.handler.leader_warmup",
			tracer.ResourceName("leaderWarmup"),
			tracer.SpanType("worker"))
		finishWarmupSpan := func(interrupted string) {
			if interrupted != "" {
				span.SetTag("interrupted", interrupted)
			}
			span.Finish()
		}
		select {
		case <-ctx.Done():
			finishWarmupSpan("context_done")
			return
		case newState := <-h.leadershipChan:
			finishWarmupSpan("leadership_lost")
			if newState != leader {
				continue
			}
		case <-time.After(h.warmupDuration):
			finishWarmupSpan("")
			break
		}

		// Run discovery and dispatching
		log.Info("Warmup phase finished, starting to serve configurations")
		h.dispatcher.logWarmupSummary()

		// Initial mode determination after warmup
		h.dispatcher.updateAdvancedDispatchingMode()
		log.Infof("Warmup finished, advanced dispatching mode: %v", h.dispatcher.advancedDispatching.Load())

		dispatchCtx, dispatchCancel := context.WithCancel(ctx)
		dispatchDone := make(chan struct{})
		go func() {
			defer close(dispatchDone)
			h.runDispatch(ctx, dispatchCtx)
		}()

		// Wait until we lose leadership or exit, and join the finished dispatch
		// session before returning or starting a new leadership term so an old
		// reset cannot race with a new session.
		for {
			var newState state

			select {
			case <-ctx.Done():
				dispatchCancel()
				<-dispatchDone
				return
			case newState = <-h.leadershipChan:
				// Store leadership status
			}

			if newState != leader {
				log.Info("Lost leadership, reverting to follower")
				lostSpan := tracer.StartSpan("cluster_checks.handler.leadership_lost",
					tracer.ResourceName("leadershipLost"),
					tracer.SpanType("worker"))
				lostSpan.Finish()
				dispatchCancel()
				<-dispatchDone
				break // Return back to main loop start
			}
		}
	}
}

// runDispatch hooks in the Autodiscovery and runs the dispatch's run method.
// parentCtx is the handler's lifetime context (cancelled only on agent
// shutdown); ctx is the per-leadership-term context (also cancelled on
// leadership loss).
func (h *Handler) runDispatch(parentCtx, ctx context.Context) {
	var target scheduler.Scheduler = h.dispatcher
	h.m.RLock()
	factory := h.schedulerWrapperFactory
	h.m.RUnlock()

	var wrapped scheduler.Scheduler
	if factory != nil {
		wrapped = factory(ctx, h.dispatcher)
		if wrapped != nil {
			target = wrapped
		}
	}

	// Register our scheduler and ask for a config replay
	h.autoconfig.AddScheduler(schedulerName, target, true)

	// Run dispatcher loop - blocking until context is cancelled
	h.dispatcher.run(ctx)

	// RemoveScheduler must be called before stopping the wrapper and reset() to close a race
	// window: if autodiscovery fires a Schedule call after reset(), state gets repopulated.
	h.autoconfig.RemoveScheduler(schedulerName)

	// Autodiscovery RemoveScheduler does not call Stop; explicitly stop and join any wrapper
	// after deregistration and before resetting dispatcher state.
	if wrapped != nil {
		wrapped.Stop()
	}

	// On leadership loss (ctx cancelled but the handler is still alive), stop
	// asserting the leader-gated missing-CLC-runners issue: egress is not
	// leader-gated, so otherwise this former leader would keep re-sending the
	// issue forever. The new leader re-reports it after warmup if the condition
	// persists. Skip this on agent shutdown (parentCtx also cancelled), where
	// emitting a resolution would be a false "recovered" signal. run() has
	// already returned here, so no health tick can re-report after we resolve.
	if parentCtx.Err() == nil {
		h.dispatcher.resolveMissingCLCRunnersIssue()
	}

	// Reset the dispatcher
	h.dispatcher.reset()
}

func (h *Handler) leaderWatch(ctx context.Context) {
	err := h.updateLeaderIP()
	if err != nil {
		log.Warnf("Could not refresh leadership status: %s", err)
	}

	healthProbe := health.RegisterLiveness("clusterchecks-leadership")
	defer health.Deregister(healthProbe) //nolint:errcheck

	watchTicker := time.NewTicker(h.leaderStatusFreq)
	defer watchTicker.Stop()

	for {
		select {
		case <-healthProbe.C:
			// This goroutine might hang if the leader election engine blocks
		case <-watchTicker.C:
			err := h.updateLeaderIP()
			h.m.Lock()
			if err != nil {
				h.errCount++
				if h.errCount == 1 {
					log.Warnf("Could not refresh leadership status: %s, will only log every %d errors", err, logFrequency)
				} else if h.errCount%logFrequency == 0 {
					log.Warnf("Could not refresh leadership status after %d tries: %s", logFrequency, err)
				}
			} else {
				if h.errCount > 0 {
					log.Infof("Found leadership status after %d tries", h.errCount)
					h.errCount = 0
				}
			}
			h.m.Unlock()
		case <-ctx.Done():
			return
		}
	}
}

// updateLeaderIP queries the leader election engine and updates
// the leader IP accordlingly. In case of leadership statuschange,
// a state type is sent on leadershipChan.
func (h *Handler) updateLeaderIP() error {
	newIP, err := h.leaderStatusCallback()
	if err != nil {
		return err
	}

	// Lock after the leader engine call returns
	h.m.Lock()
	defer h.m.Unlock()

	var newState state
	if h.leaderForwarder != nil && newIP != h.leaderIP {
		// Update LeaderForwarder with new IP
		h.leaderForwarder.SetLeaderIP(newIP)
	}

	h.leaderIP = newIP

	switch h.state {
	case leader:
		if newIP != "" {
			newState = follower
		}
	case follower:
		if newIP == "" {
			newState = leader
		}
	case unknown:
		if newIP == "" {
			newState = leader
		} else {
			newState = follower
		}
	}

	if newState != unknown {
		h.state = newState
		h.leadershipChan <- newState
	}

	return nil
}
