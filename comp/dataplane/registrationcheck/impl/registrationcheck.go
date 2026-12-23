// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package registrationcheckimpl implements the ADP registration check component.
package registrationcheckimpl

import (
	"context"
	"sync"
	"time"

	config "github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	registrationcheck "github.com/DataDog/datadog-agent/comp/dataplane/registrationcheck/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	dsdconfig "github.com/DataDog/datadog-agent/comp/dogstatsd/config"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/adpnotregistered"
	healthplatformstore "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
)

const (
	// gracePeriod is how long ADP may go without a registration before the
	// core Agent warns. ADP normally registers within seconds of the core
	// Agent's IPC server coming up: systemd starts it right after the core
	// Agent, and s6 and the process manager start it alongside. Supervisors
	// restart a crashed ADP within 2s, and the registry keeps a session for
	// remote_agent.registry.idle_timeout (30s) after its last refresh, so a
	// restart rarely shows as a gap at all. Five minutes leaves ample margin
	// for slow or loaded hosts and matches how long the health platform keeps
	// a remote agent's issues after it disappears from the registry.
	//
	// The period counts from the last check that still saw ADP registered, so
	// after ADP stops the warning comes 5 to 6 minutes later: up to the idle
	// timeout until the registry drops the session, then up to one
	// checkInterval until a check notices. The duration in the warning is the
	// time since ADP was last seen, not since it stopped.
	gracePeriod = 5 * time.Minute
	// checkInterval is how often the registry is checked. It matches
	// health_platform.remote_poll_interval's default.
	checkInterval = 30 * time.Second
	// rewarnInterval is how often the warning is repeated while ADP stays
	// missing, so it doesn't only appear once at the top of a long log.
	rewarnInterval = time.Hour

	warningMessage = "DogStatsD is handled by the Agent Data Plane (data_plane.enabled is true), but the Agent Data Plane " +
		"has not registered with the core Agent for %s. Nothing is listening for DogStatsD traffic. Start the " +
		"agent-data-plane process next to the core Agent, or set data_plane.enabled: false to temporarily keep " +
		"DogStatsD in the core Agent (the core Agent's DogStatsD pipeline will be removed in a future release)."
	registeredMessage = "The Agent Data Plane registered with the core Agent and now handles DogStatsD."
)

// Requires defines the dependencies of the ADP registration check.
type Requires struct {
	Lifecycle compdef.Lifecycle
	Config    config.Component
	Log       log.Component
	Hostname  hostnameinterface.Component
	// RemoteAgentRegistry is nil when remote_agent.registry.enabled is false.
	RemoteAgentRegistry remoteagentregistry.Component
	HealthPlatform      healthplatformstore.Component
}

// Provides defines the output of the ADP registration check.
type Provides struct {
	Comp registrationcheck.Component
}

type component struct{}

// NewComponent creates the ADP registration check.
//
// It checks for ADP only when the core Agent hands DogStatsD to ADP, decided
// by the same predicate the DogStatsD server uses not to listen. That
// predicate already accounts for data_plane.enabled being forced off on
// platforms where ADP can't run (see setup.SanitizeDataPlaneConfig). In every
// other case it only resolves an issue left over from a previous run.
func NewComponent(reqs Requires) Provides {
	store := reqs.HealthPlatform
	handedOff := dsdconfig.NewConfig(reqs.Config).EnabledDataPlane()

	if !handedOff || reqs.RemoteAgentRegistry == nil {
		if handedOff {
			reqs.Log.Debug("Not checking for the Agent Data Plane: the remote agent registry is disabled")
		}
		reqs.Lifecycle.Append(compdef.Hook{OnStart: func(context.Context) error {
			resolveActiveIssues(store)
			return nil
		}})
		return Provides{Comp: &component{}}
	}

	hostname := reqs.Hostname.GetSafe(context.Background())
	w := &watcher{
		registry: reqs.RemoteAgentRegistry,
		store:    store,
		hostname: hostname,
		issueID:  adpnotregistered.InstanceIssueID(hostname),
		warnf:    reqs.Log.Warnf,
		infof:    reqs.Log.Infof,
		debugf:   reqs.Log.Debugf,
	}

	var cancel context.CancelFunc
	var wg sync.WaitGroup
	reqs.Lifecycle.Append(compdef.Hook{
		OnStart: func(context.Context) error {
			var ctx context.Context
			ctx, cancel = context.WithCancel(context.Background())
			wg.Go(func() { w.run(ctx) })
			return nil
		},
		OnStop: func(context.Context) error {
			if cancel != nil {
				cancel()
			}
			wg.Wait()
			return nil
		},
	})
	return Provides{Comp: &component{}}
}

func resolveActiveIssues(store healthplatformstore.Component) {
	for _, id := range store.GetActiveIssueIDsByIssueName(adpnotregistered.IssueName) {
		_ = store.ResolveIssue(id)
	}
}

// watcher tracks whether ADP is registered. Its state is only touched by the
// goroutine running run.
type watcher struct {
	registry remoteagentregistry.Component
	store    healthplatformstore.Component
	hostname string
	issueID  string
	// warnf is log.Component.Warnf itself, not a wrapper, so the log line
	// reports check as its caller.
	warnf  func(format string, args ...interface{}) error
	infof  func(format string, args ...interface{})
	debugf func(format string, args ...interface{})

	// lastSeen is when ADP was last seen registered, or when the check started.
	lastSeen time.Time
	// lastWarned is when the warning was last logged; zero when not warning.
	lastWarned time.Time
	// issueReported is true once this run reported the issue to the store.
	issueReported bool
}

func (w *watcher) run(ctx context.Context) {
	w.lastSeen = time.Now()

	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()
	w.check(w.lastSeen)
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			w.check(now)
		}
	}
}

func (w *watcher) check(now time.Time) {
	if w.adpRegistered() {
		w.lastSeen = now
		if !w.lastWarned.IsZero() {
			w.infof(registeredMessage)
			w.lastWarned = time.Time{}
		}
		// Checking the store rather than issueReported also resolves an issue
		// restored from a previous run.
		resolveActiveIssues(w.store)
		if w.issueReported {
			// The report may still be pending in the store, invisible to
			// GetActiveIssueIDsByIssueName; resolving it cancels it.
			_ = w.store.ResolveIssue(w.issueID)
			w.issueReported = false
		}
		return
	}

	missingFor := now.Sub(w.lastSeen)
	if missingFor < gracePeriod {
		return
	}
	if w.lastWarned.IsZero() || now.Sub(w.lastWarned) >= rewarnInterval {
		_ = w.warnf(warningMessage, missingFor.Round(time.Second))
		w.lastWarned = now
		// Refresh the issue too, in case the store dropped it.
		w.issueReported = false
	}
	if !w.issueReported {
		w.reportIssue()
	}
}

func (w *watcher) adpRegistered() bool {
	for _, agent := range w.registry.GetRegisteredAgents() {
		if agent.Flavor == remoteagentregistry.AgentDataPlaneFlavor {
			return true
		}
	}
	return false
}

func (w *watcher) reportIssue() {
	issue, err := adpnotregistered.BuildIssue(map[string]string{
		adpnotregistered.ContextKeyHostname:    w.hostname,
		adpnotregistered.ContextKeyGracePeriod: gracePeriod.String(),
	})
	if err != nil {
		w.debugf("Failed to build the Agent Data Plane health issue: %v", err)
		return
	}
	issue.Id = w.issueID
	if err := w.store.ReportIssue(issue); err != nil {
		w.debugf("Failed to report the Agent Data Plane health issue: %v", err)
		return
	}
	w.issueReported = true
	// Resolve issues left by a previous run under another hostname.
	for _, id := range w.store.GetActiveIssueIDsByIssueName(adpnotregistered.IssueName) {
		if id != w.issueID {
			_ = w.store.ResolveIssue(id)
		}
	}
}
