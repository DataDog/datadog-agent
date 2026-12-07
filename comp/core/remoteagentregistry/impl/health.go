// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package remoteagentregistryimpl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	healthplatform "github.com/DataDog/agent-payload/v5/healthplatform"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
)

const defaultHealthPollInterval = 30 * time.Second

type remoteHealthOwner struct {
	status            remoteagentregistry.HealthStatus
	sessionID         string
	registrationOrder uint64
	discriminator     string
	discriminatorSet  bool
	owned             map[string]*remoteHealthIssue
}

type remoteHealthIssue struct {
	resolutionQueued bool
}

func newRemoteHealthOwner(owner string) *remoteHealthOwner {
	return &remoteHealthOwner{
		status: remoteagentregistry.HealthStatus{Owner: owner, Stale: true, FailureReason: "Awaiting a complete health snapshot"},
		owned:  make(map[string]*remoteHealthIssue),
	}
}

func (ra *remoteAgentRegistry) healthEnabled() bool {
	return ra.healthStore != nil && ra.hostname != nil && ra.conf.GetBool("remote_agent.registry.enabled") && ra.conf.GetBool("health_platform.enabled")
}

// registerHealthOwner retains the newest session's authority even after that session is reaped.
func (ra *remoteAgentRegistry) registerHealthOwner(client *remoteAgentClient) {
	if !ra.healthEnabled() || !slices.Contains(client.services, HealthProviderServiceName) {
		return
	}
	owner := ra.healthOwners[client.Flavor]
	if owner == nil {
		owner = newRemoteHealthOwner(client.Flavor)
		ra.healthOwners[client.Flavor] = owner
	}
	owner.sessionID = client.SessionID
	owner.registrationOrder = client.registrationOrder
	owner.status.Stale = true
	owner.status.FailureReason = "Awaiting a complete health snapshot from the newest registration"
}

func (ra *remoteAgentRegistry) markHealthOwnerUnavailable(client *remoteAgentClient) {
	if owner := ra.healthOwners[client.Flavor]; owner != nil && owner.sessionID == client.SessionID {
		owner.status.Stale = true
		owner.status.FailureReason = "Remote health provider is no longer registered"
	}
}

// seedHealthOwners runs in OnStart, after the injected store has restored persisted lifecycle state.
func (ra *remoteAgentRegistry) seedHealthOwners() {
	if !ra.healthEnabled() {
		return
	}
	ids := ra.healthStore.GetActiveIssueIDsByPrefix(issues.RemoteHealthIdentityPrefix)
	sort.Strings(ids)
	ra.agentMapMu.Lock()
	defer ra.agentMapMu.Unlock()
	for _, id := range ids {
		_, component, discriminator, ok := issues.ParseRemoteHealthIssueID(id)
		if !ok {
			continue
		}
		owner := ra.healthOwners[component]
		if owner == nil {
			owner = newRemoteHealthOwner(component)
			ra.healthOwners[component] = owner
		}
		if !owner.discriminatorSet {
			owner.discriminator = discriminator
			owner.discriminatorSet = true
		}
		owner.owned[id] = &remoteHealthIssue{}
	}
}

func (ra *remoteAgentRegistry) pollHealthIfDue(now time.Time) {
	if !ra.healthEnabled() || !ra.healthPollMu.TryLock() {
		return
	}
	if callerDone(ra.ctx) || (!ra.lastHealthPoll.IsZero() && now.Sub(ra.lastHealthPoll) < ra.healthPollInterval) {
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
	if !ra.healthEnabled() {
		return
	}
	attempt := time.Now()
	selected := make(map[string]uint64)
	needsDiscriminator := false
	ra.agentMapMu.Lock()
	for _, owner := range ra.healthOwners {
		if client, ok := ra.agentMap[owner.sessionID]; ok && client.registrationOrder == owner.registrationOrder {
			selected[owner.sessionID] = owner.registrationOrder
			owner.status.LastAttempt = attempt
			needsDiscriminator = needsDiscriminator || !owner.discriminatorSet
		}
	}
	ra.agentMapMu.Unlock()
	if len(selected) == 0 {
		return
	}

	var discriminator string
	if needsDiscriminator {
		discriminator = ra.healthStore.IssueDiscriminator(ra.hostname.GetSafe(ctx))
	}
	if ctx.Err() != nil {
		return
	}
	results := ra.getRegisteredAgentHealth(ctx, func(agent remoteagentregistry.RegisteredAgent) bool {
		_, ok := selected[agent.SessionID]
		return ok
	})
	for _, result := range results {
		if ctx.Err() != nil {
			return
		}
		ra.reconcileHealth(result, selected[result.SessionID], discriminator, time.Now())
	}
}

func (ra *remoteAgentRegistry) reconcileHealth(result remoteagentregistry.HealthData, order uint64, discriminator string, confirmed time.Time) {
	ra.agentMapMu.Lock()
	defer ra.agentMapMu.Unlock()
	owner := ra.healthOwners[result.Flavor]
	if owner == nil || owner.sessionID != result.SessionID || owner.registrationOrder != order || ra.agentMap[result.SessionID] == nil {
		return
	}
	if result.FailureReason != "" {
		owner.status.Stale = true
		owner.status.FailureReason = result.FailureReason
		return
	}
	if !owner.discriminatorSet {
		// Never latch an empty discriminator: it would pin the owner permanently stale. Retry next cycle.
		if discriminator == "" {
			owner.status.Stale = true
			owner.status.FailureReason = "Awaiting a usable issue discriminator"
			return
		}
		owner.discriminator = discriminator
		owner.discriminatorSet = true
	}
	snapshot, err := canonicalHealthSnapshot(result, owner.discriminator, confirmed)
	if err != nil {
		owner.status.Stale = true
		owner.status.FailureReason = err.Error()
		return
	}
	owner.status.LastSuccess = confirmed
	owner.status.Stale = false
	owner.status.FailureReason = ""
	active := make(map[string]bool)
	for _, id := range ra.healthStore.GetActiveIssueIDsByPrefix(issues.RemoteHealthOwnerPrefix(result.Flavor)) {
		active[id] = true
	}
	for id, issue := range snapshot {
		owner.owned[id] = &remoteHealthIssue{}
		if err := ra.healthStore.ReportIssue(issue); err != nil {
			owner.status.Stale = true
			owner.status.FailureReason = fmt.Sprintf("Failed to store remote health snapshot: %v", err)
		}
	}
	for id, pending := range owner.owned {
		if _, present := snapshot[id]; present {
			continue
		}
		if pending.resolutionQueued && !active[id] {
			delete(owner.owned, id)
			continue
		}
		// Even an invisible accepted report needs a queued resolution ordered after it.
		if err := ra.healthStore.ResolveIssue(id); err != nil {
			owner.status.Stale = true
			owner.status.FailureReason = fmt.Sprintf("Failed to resolve remote health issue: %v", err)
		} else {
			pending.resolutionQueued = true
		}
	}
}

func canonicalHealthSnapshot(result remoteagentregistry.HealthData, discriminator string, confirmed time.Time) (map[string]*healthplatform.Issue, error) {
	if strings.TrimSpace(result.Flavor) == "" || discriminator == "" {
		return nil, errors.New("remote health owner and discriminator must be nonempty")
	}
	snapshot := make(map[string]*healthplatform.Issue, len(result.Issues))
	for _, issue := range result.Issues {
		if issue == nil || strings.TrimSpace(issue.GetIssueName()) == "" {
			return nil, errors.New("remote health snapshot contains a nil issue or empty issue name")
		}
		canonical := proto.Clone(issue).(*healthplatform.Issue)
		canonical.Id = issues.RemoteHealthIssueID(issue.IssueName, result.Flavor, discriminator)
		canonical.Source = result.Flavor
		canonical.PersistedIssue = nil
		canonical.DetectedAt = ""
		if canonical.Extra == nil {
			canonical.Extra = &structpb.Struct{}
		}
		if canonical.Extra.Fields == nil {
			canonical.Extra.Fields = make(map[string]*structpb.Value)
		}
		canonical.Extra.Fields["remote_agent_flavor"] = structpb.NewStringValue(result.Flavor)
		canonical.Extra.Fields["remote_agent_display_name"] = structpb.NewStringValue(result.DisplayName)
		canonical.Extra.Fields["remote_agent_session_id"] = structpb.NewStringValue(result.SessionID)
		delete(canonical.Extra.Fields, "last_confirmed")
		if _, err := canonical.Extra.MarshalJSON(); err != nil {
			return nil, fmt.Errorf("remote health snapshot contains invalid structured metadata: %w", err)
		}
		if previous, duplicate := snapshot[canonical.Id]; duplicate && !proto.Equal(previous, canonical) {
			return nil, fmt.Errorf("remote health snapshot contains conflicting issues named %q", canonical.IssueName)
		}
		snapshot[canonical.Id] = canonical
	}
	for _, issue := range snapshot {
		issue.Extra.Fields["last_confirmed"] = structpb.NewStringValue(confirmed.UTC().Format(time.RFC3339Nano))
	}
	return snapshot, nil
}

// GetHealthStatuses returns cache copies without pulling or mutating store state.
func (ra *remoteAgentRegistry) GetHealthStatuses() []remoteagentregistry.HealthStatus {
	ra.agentMapMu.Lock()
	defer ra.agentMapMu.Unlock()
	statuses := make([]remoteagentregistry.HealthStatus, 0, len(ra.healthOwners))
	for _, owner := range ra.healthOwners {
		statuses = append(statuses, owner.status)
	}
	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Owner < statuses[j].Owner })
	return statuses
}
