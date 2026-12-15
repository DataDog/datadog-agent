// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package remoteagentregistryimpl

import (
	"context"
	"slices"
	"time"

	"google.golang.org/grpc"

	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/remoteownership"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/healthprovider"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

type remoteHealth struct {
	remoteagentregistry.RegisteredAgent
	reports []*healthprovider.HealthIssueReport
	err     error
}

func (ra *remoteAgentRegistry) healthEnabled() bool {
	return ra.healthStore != nil && ra.issueRegistry != nil && ra.hostname != nil &&
		ra.conf.GetBool("remote_agent.registry.enabled") && ra.conf.GetBool("health_platform.enabled")
}

func (ra *remoteAgentRegistry) getRegisteredAgentHealth(ctx context.Context) []remoteHealth {
	filter := func(agent remoteagentregistry.RegisteredAgent) bool {
		return remoteownership.HasIssues(agent.Flavor)
	}
	client := func(ctx context.Context, agent *remoteAgentClient, opts ...grpc.CallOption) (*healthprovider.GetHealthIssuesResponse, error) {
		return agent.GetHealthIssues(ctx, &healthprovider.GetHealthIssuesRequest{}, opts...)
	}
	processor := func(agent remoteagentregistry.RegisteredAgent, response *healthprovider.GetHealthIssuesResponse, err error) remoteHealth {
		return remoteHealth{agent, response.GetReports(), err}
	}
	return callAgentsForServiceFiltered(ctx, ra, HealthProviderServiceName, filter, ra.conf.GetDuration("remote_agent.registry.query_timeout"), client, processor)
}

func (ra *remoteAgentRegistry) pollHealthIfDue(now time.Time) {
	if !ra.healthEnabled() || !ra.healthPollMu.TryLock() {
		return
	}
	if ra.ctx.Err() != nil || (!ra.lastHealthPoll.IsZero() && now.Sub(ra.lastHealthPoll) < ra.healthPollInterval) {
		ra.healthPollMu.Unlock()
		return
	}
	ra.lastHealthPoll = now
	go func() {
		defer ra.healthPollMu.Unlock()
		ra.pollHealth(ra.ctx)
	}()
}

func (ra *remoteAgentRegistry) pollHealth(ctx context.Context) {
	if !ra.healthEnabled() || ctx.Err() != nil {
		return
	}
	host, err := ra.hostname.Get(ctx)
	if err != nil {
		log.Warnf("Failed to get hostname for remote health issues: %v", err)
		return
	}
	results := ra.getRegisteredAgentHealth(ctx)
	registered := make(map[string]string)
	flavors := make(map[string]bool)
	for _, agent := range ra.GetRegisteredAgents() {
		registered[agent.SessionID] = agent.Flavor
		flavors[agent.Flavor] = true
	}
	for agentFlavor := range ra.healthReported {
		if !flavors[agentFlavor] {
			delete(ra.healthReported, agentFlavor)
		}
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
		if result.err != nil {
			failedFlavors[result.Flavor] = true
			continue
		}
		if reportedByFlavor[result.Flavor] == nil {
			reportedByFlavor[result.Flavor] = make(map[string]struct{})
		}
		ra.reportRemoteHealth(result, host, reportedByFlavor[result.Flavor])
	}
	for agentFlavor, reported := range reportedByFlavor {
		// A failed session of the same flavor may still report the owned issues, so keep them.
		if failedFlavors[agentFlavor] {
			for id := range ra.healthReported[agentFlavor] {
				reported[id] = struct{}{}
			}
		}
		for id := range ra.healthReported[agentFlavor] {
			if _, present := reported[id]; !present {
				_ = ra.healthStore.ResolveIssue(id)
			}
		}
		ra.healthReported[agentFlavor] = reported
	}
}

func (ra *remoteAgentRegistry) reportRemoteHealth(result remoteHealth, host string, reported map[string]struct{}) {
	for _, report := range result.reports {
		policy, allowed := remoteownership.Lookup(result.Flavor, report.GetIssueName())
		if !allowed {
			log.Warnf("Ignoring remote health issue %q from %s", report.GetIssueName(), result.Flavor)
			continue
		}
		id := remoteownership.HostScopedIssueID(policy.IDPrefix, host)
		if _, owned := ra.healthReported[result.Flavor][id]; owned {
			// A report that cannot be built or stored is still a report, not a recovery.
			reported[id] = struct{}{}
		}
		template, found := ra.issueRegistry.GetTemplate(policy.IssueName)
		if !found {
			log.Warnf("No template for remote health issue %q", policy.IssueName)
			continue
		}
		issue, err := template.BuildIssue(report.GetContext())
		if err != nil {
			log.Warnf("Failed to build remote health issue %q: %v", policy.IssueName, err)
			continue
		}
		for _, tag := range report.GetTags() {
			if !slices.Contains(issue.Tags, tag) {
				issue.Tags = append(issue.Tags, tag)
			}
		}
		issue.Id = id
		if err := ra.healthStore.ReportIssue(issue); err != nil {
			log.Warnf("Failed to report remote health issue %q: %v", policy.IssueName, err)
			continue
		}
		reported[id] = struct{}{}
	}
}
