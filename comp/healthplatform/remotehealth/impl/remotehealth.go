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

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostname "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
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
	Registry      remoteagentregistry.Component `optional:"true"`
	HealthStore   healthstore.Component         `optional:"true"`
	IssueRegistry issueregistry.Component       `optional:"true"`
	Hostname      hostname.Component            `optional:"true"`
}

// Provides exposes the remote health component.
type Provides struct {
	Comp remotehealth.Component
}

type remoteHealth struct {
	conf           config.Component
	log            log.Component
	registry       remoteagentregistry.Component
	healthStore    healthstore.Component
	issueRegistry  issueregistry.Component
	hostname       hostname.Component
	healthReported map[string]map[string]struct{}
	lastRegistered map[string]time.Time
	interval       time.Duration
}

// NewComponent registers polling lifecycle hooks when all remote health dependencies are available.
func NewComponent(reqs Requires) Provides {
	r := &remoteHealth{
		conf: reqs.Config, log: reqs.Log, registry: reqs.Registry,
		healthStore: reqs.HealthStore, issueRegistry: reqs.IssueRegistry, hostname: reqs.Hostname,
		healthReported: make(map[string]map[string]struct{}),
		lastRegistered: make(map[string]time.Time),
		interval:       reqs.Config.GetDuration("health_platform.remote_poll_interval"),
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
	return r.registry != nil && r.healthStore != nil && r.issueRegistry != nil && r.hostname != nil &&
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
	results := r.registry.GetRegisteredAgentHealth(ctx)
	registeredFlavors := make(map[string]bool)
	registered := make(map[string]string)
	for _, agent := range r.registry.GetRegisteredAgents() {
		registered[agent.SessionID] = agent.Flavor
		registeredFlavors[agent.Flavor] = true
		r.lastRegistered[agent.Flavor] = now
	}
	reportedByFlavor := make(map[string]map[string]struct{})
	failedFlavors := make(map[string]bool)
	for _, result := range results {
		if ctx.Err() != nil {
			return
		}
		if registered[result.SessionID] != result.Flavor {
			continue
		}
		if result.FailureReason != "" {
			failedFlavors[result.Flavor] = true
			continue
		}
		if reportedByFlavor[result.Flavor] == nil {
			reportedByFlavor[result.Flavor] = make(map[string]struct{})
		}
		r.reportRemoteHealth(result, host, reportedByFlavor[result.Flavor])
	}
	for agentFlavor, reported := range reportedByFlavor {
		// A failed session of the same flavor may still report the owned issues, so keep them.
		if failedFlavors[agentFlavor] {
			for id := range r.healthReported[agentFlavor] {
				reported[id] = struct{}{}
			}
		}
		for id := range r.healthReported[agentFlavor] {
			if _, present := reported[id]; !present {
				_ = r.healthStore.ResolveIssue(id)
			}
		}
		r.healthReported[agentFlavor] = reported
	}
	staleAfter := 10 * r.interval
	for agentFlavor, owned := range r.healthReported {
		if !registeredFlavors[agentFlavor] && now.Sub(r.lastRegistered[agentFlavor]) > staleAfter {
			for id := range owned {
				_ = r.healthStore.ResolveIssue(id)
			}
			delete(r.healthReported, agentFlavor)
			delete(r.lastRegistered, agentFlavor)
		}
	}
}

func (r *remoteHealth) reportRemoteHealth(result remoteagentregistry.HealthData, host string, reported map[string]struct{}) {
	for _, report := range result.Reports {
		name := report.GetIssueName()
		template, found := r.issueRegistry.GetTemplate(name)
		if !found {
			r.log.Warnf("No template for remote health issue %q from %s", name, result.Flavor)
			continue
		}
		prefixer, ok := template.(issues.IDPrefixer)
		if !ok {
			r.log.Warnf("Remote health issue %q from %s has no ID prefix", name, result.Flavor)
			continue
		}
		id := issues.RemoteIssueID(prefixer.IDPrefix(), result.Flavor, host)
		if _, owned := r.healthReported[result.Flavor][id]; owned {
			// A report that cannot be built or stored is still a report, not a recovery.
			reported[id] = struct{}{}
		}
		issue, err := template.BuildIssue(report.GetContext())
		if err != nil {
			r.log.Warnf("Failed to build remote health issue %q: %v", name, err)
			continue
		}
		for _, tag := range report.GetTags() {
			if !slices.Contains(issue.Tags, tag) {
				issue.Tags = append(issue.Tags, tag)
			}
		}
		issue.Id = id
		if err := r.healthStore.ReportIssue(issue); err != nil {
			r.log.Warnf("Failed to report remote health issue %q: %v", name, err)
			continue
		}
		reported[id] = struct{}{}
	}
}
