// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package remotehealthimpl implements remote health polling and reconciliation.
package remotehealthimpl

import (
	"context"
	"slices"
	"time"

	healthplatformpayload "github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostname "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	issueregistry "github.com/DataDog/datadog-agent/comp/healthplatform/issueregistry/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
	remotehealth "github.com/DataDog/datadog-agent/comp/healthplatform/remotehealth/def"
	healthstore "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
)

const defaultPollInterval = 30 * time.Second

// Requires defines the dependencies for remote health reconciliation.
type Requires struct {
	Config        config.Component
	Log           log.Component
	Lifecycle     compdef.Lifecycle
	Providers     []remotehealth.Provider `group:"healthplatform_remote_provider"`
	HealthStore   healthstore.Component   `optional:"true"`
	IssueRegistry issueregistry.Component `optional:"true"`
	Hostname      hostname.Component      `optional:"true"`
}

// Provides exposes the remote health component.
type Provides struct {
	Comp remotehealth.Component
}

type remoteHealth struct {
	conf          config.Component
	log           log.Component
	providers     []remotehealth.Provider
	healthStore   healthstore.Component
	issueRegistry issueregistry.Component
	hostname      hostname.Component
	lastSeen      map[string]time.Time
	interval      time.Duration
}

// NewComponent registers polling lifecycle hooks when all remote health dependencies are available.
func NewComponent(reqs Requires) Provides {
	r := &remoteHealth{
		conf: reqs.Config, log: reqs.Log, providers: reqs.Providers,
		healthStore: reqs.HealthStore, issueRegistry: reqs.IssueRegistry, hostname: reqs.Hostname,
		lastSeen: make(map[string]time.Time),
		interval: reqs.Config.GetDuration("health_platform.remote_poll_interval"),
	}
	if r.interval <= 0 {
		r.interval = defaultPollInterval
	}
	if !r.enabled() {
		return Provides{Comp: r}
	}
	var cancel context.CancelFunc
	done := make(chan struct{})
	reqs.Lifecycle.Append(compdef.Hook{
		OnStart: func(context.Context) error {
			var ctx context.Context
			ctx, cancel = context.WithCancel(context.Background())
			ticker := time.NewTicker(r.interval)
			go func() {
				defer close(done)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						r.pollHealth(ctx)
					}
				}
			}()
			return nil
		},
		OnStop: func(context.Context) error {
			cancel()
			<-done
			return nil
		},
	})
	return Provides{Comp: r}
}

func (r *remoteHealth) enabled() bool {
	return slices.ContainsFunc(r.providers, func(provider remotehealth.Provider) bool { return provider.Collect != nil }) && r.healthStore != nil && r.issueRegistry != nil && r.hostname != nil &&
		r.conf.GetBool("remote_agent.registry.enabled") && r.conf.GetBool("health_platform.enabled")
}

func (r *remoteHealth) pollHealth(ctx context.Context) {
	if !r.enabled() || ctx.Err() != nil {
		return
	}
	host, err := r.hostname.Get(ctx)
	if err != nil {
		r.log.Warnf("Failed to get hostname for remote health issues: %v", err)
		return
	}
	now := time.Now()
	snapshots := make(map[string]remotehealth.Snapshot)
	for _, provider := range r.providers {
		if ctx.Err() != nil {
			return
		}
		if provider.Collect == nil {
			continue
		}
		for _, snapshot := range provider.Collect(ctx) {
			combined := snapshots[snapshot.Owner]
			combined.Owner = snapshot.Owner
			combined.Failed = combined.Failed || snapshot.Failed
			combined.Reports = append(combined.Reports, snapshot.Reports...)
			snapshots[snapshot.Owner] = combined
		}
	}
	if ctx.Err() != nil {
		return
	}
	for owner, snapshot := range snapshots {
		r.lastSeen[owner] = now
		built, failed := r.buildRemoteHealth(snapshot, host)
		if err := r.healthStore.ReconcileIssues("remotehealth:"+owner, built, !(snapshot.Failed || failed)); err != nil {
			r.log.Warnf("Failed to reconcile remote health issues from %s: %v", owner, err)
		}
	}
	staleAfter := 10 * r.interval
	for owner, lastSeen := range r.lastSeen {
		if _, seen := snapshots[owner]; !seen && now.Sub(lastSeen) > staleAfter {
			if err := r.healthStore.ReconcileIssues("remotehealth:"+owner, nil, true); err != nil {
				// Keep the owner so the next poll retries the resolution.
				r.log.Warnf("Failed to reconcile stale remote health issues from %s: %v", owner, err)
				continue
			}
			delete(r.lastSeen, owner)
		}
	}
}

func (r *remoteHealth) buildRemoteHealth(result remotehealth.Snapshot, host string) ([]*healthplatformpayload.Issue, bool) {
	var built []*healthplatformpayload.Issue
	failed := false
	for _, report := range result.Reports {
		name := report.GetIssueName()
		template, found := r.issueRegistry.GetTemplate(name)
		if !found {
			r.log.Warnf("No template for remote health issue %q from %s", name, result.Owner)
			continue
		}
		prefixer, ok := template.(issues.IDPrefixer)
		if !ok {
			r.log.Warnf("Remote health issue %q from %s has no ID prefix", name, result.Owner)
			continue
		}
		issue, err := template.BuildIssue(report.GetContext())
		if err != nil {
			r.log.Warnf("Failed to build remote health issue %q: %v", name, err)
			failed = true
			continue
		}
		for _, tag := range report.GetTags() {
			if !slices.Contains(issue.Tags, tag) {
				issue.Tags = append(issue.Tags, tag)
			}
		}
		issue.Id = issues.RemoteIssueID(prefixer.IDPrefix(), result.Owner, host)
		built = append(built, issue)
	}
	return built, failed
}
