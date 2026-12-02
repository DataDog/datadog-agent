// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import "sync"

// leaderStatus is what the leader's last complete pass over a policy found,
// while it enforces the policy.
type leaderStatus struct {
	Control              Control
	ExceptionsGeneration int64
	Refused              string
	Paused               bool
	PauseReason          string
	LeftToHarden         int
	// NotMarking is why the pass marked no new Deployment, or "".
	NotMarking string
	// BatchSize is how many Deployments the next batch marks, and Members
	// how many of the current batch have not finished their rollout.
	BatchSize, Members         int
	ChangesLastHour, HourlyCap int
	// configs is the Store update the pass came from.
	configs uint64
}

// leaderView is what the status page shows of the leader's last pass. The
// pass replaces policies whole, so a reader may keep the map it got.
type leaderView struct {
	mu       sync.RWMutex
	leading  bool
	epoch    uint64
	policies map[string]leaderStatus
}

func (v *leaderView) get() (bool, uint64, map[string]leaderStatus) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.leading, v.epoch, v.policies
}

// leaderState is what the status page shows of this replica's leadership.
type leaderState struct {
	// leading is whether the replica leads now, synced whether its informers
	// synced, and passed whether it completed a pass since it leads.
	leading, synced, passed bool
	statuses                map[string]leaderStatus
}

func (c *Controller) leaderState() leaderState {
	leading, epoch := c.leadership()
	passed, lastEpoch, statuses := c.view.get()
	return leaderState{leading: leading, synced: c.synced.Load(), passed: leading && passed && lastEpoch == epoch, statuses: statuses}
}

// attach adds to pp what the leader found about p, the policy as the Store
// holds it at update configs: nothing once it stops being active, and that
// the leader has yet to complete a pass over configs that changed.
func (ls leaderState) attach(pp *policyPage, p *Policy, configs uint64) {
	if !ls.passed || !p.Active() {
		return
	}
	if st, ok := ls.statuses[p.ID]; ok && st.configs == configs {
		pp.Leader = &st
		pp.ExceptionsInUse, pp.Refused = st.ExceptionsGeneration, st.Refused
		return
	}
	pp.PendingPass = true
}

// leaderStatuses returns what the last complete pass over each policy the
// leader enforces found, as the status events hold it. A policy that no pass
// completed over since the configs changed, during the pass included, has
// none: what the last complete pass found may no longer hold.
func (c *Controller) leaderStatuses() map[string]leaderStatus {
	statuses := map[string]leaderStatus{}
	_, epoch, previous := c.view.get()
	configs := c.store.currentGeneration()
	for _, p := range c.events.policies {
		if !p.Active() {
			continue
		}
		pr, ok := c.events.progress[p.ID]
		if !ok || pr.configs != configs {
			if prior, exists := previous[p.ID]; exists && epoch == c.leadershipEpoch && prior.configs == configs {
				statuses[p.ID] = prior
			}
			continue
		}
		statuses[p.ID] = leaderStatus{
			Control: p.Control, ExceptionsGeneration: pr.generation, Refused: pr.refused,
			Paused: pr.pacing.paused, PauseReason: pr.pacing.pauseReason, LeftToHarden: pr.left, NotMarking: pr.notMarking,
			BatchSize: pr.pacing.batch, Members: pr.pacing.members, ChangesLastHour: pr.pacing.changesLastHour, HourlyCap: p.Limits.HourlyCap,
			configs: pr.configs,
		}
	}
	return statuses
}

// publish shows statuses, what the leader's last pass found or nil when this
// replica does not lead, on the status page and in the gauges. A replica that
// lost leadership during the pass shows none, as the new leader reports them.
func (c *Controller) publish(statuses map[string]leaderStatus) {
	if leader, epoch := c.leadership(); !leader || epoch != c.leadershipEpoch {
		statuses = nil
	}
	_, _, previous := c.view.get()
	c.metrics.setLeaderGauges(previous, statuses)
	c.view.mu.Lock()
	defer c.view.mu.Unlock()
	c.view.leading, c.view.epoch, c.view.policies = statuses != nil, c.leadershipEpoch, statuses
}
