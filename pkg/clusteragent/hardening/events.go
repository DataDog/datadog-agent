// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"encoding/json"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Reporting is where the leader sends its status events, and the cluster they describe.
type Reporting struct {
	// Forwarder sends the events to Event Platform. Without one, the leader only logs its statuses.
	Forwarder   eventplatform.Forwarder
	ClusterName string
	Env         string
}

// The event_type of each status event, which cws-api reads back from Event Platform.
const (
	eventTypeDeployment = "hardening_deployment_status"
	eventTypeCluster    = "hardening_cluster_status"
	eventTypeReadiness  = "hardening_readiness"
)

// eventHeader identifies the cluster that sent an event, and when.
type eventHeader struct {
	EventType   string    `json:"event_type"`
	Date        time.Time `json:"date"`
	ClusterID   string    `json:"cluster_id"`
	ClusterName string    `json:"cluster_name"`
	Env         string    `json:"env"`
}

// policyRef identifies the policy config an event is about.
type policyRef struct {
	PolicyID string `json:"policy_id"`
	// PolicyVersion is the Remote Config version of the policy config, 0 from the configs file.
	PolicyVersion uint64  `json:"policy_version"`
	Control       Control `json:"control"`
}

// deploymentEvent is a Deployment's status for one policy.
type deploymentEvent struct {
	eventHeader
	policyRef
	Namespace     string    `json:"namespace"`
	Deployment    string    `json:"deployment"`
	DeploymentUID types.UID `json:"deployment_uid"`
	Containers    []string  `json:"containers"`
	Status        string    `json:"status"`
	Reason        string    `json:"reason"`
	// Since is when the status was recorded. Date is when the event was sent.
	Since time.Time `json:"since"`
	// restored is set for a status read back from the excluded annotation,
	// and source holds the Exclusions it was read from.
	restored bool
	source   string
}

// clusterEvent is a policy's progress in the cluster.
type clusterEvent struct {
	eventHeader
	policyRef
	State State `json:"state"`
	// Statuses counts the Deployments in each status.
	Statuses     map[string]int `json:"statuses"`
	LeftToHarden int            `json:"left_to_harden"`
	Paused       bool           `json:"paused"`
	PauseReason  string         `json:"pause_reason"`
	// ExceptionsGeneration is the exceptions generation in use, 0 while none is complete.
	ExceptionsGeneration int64 `json:"exceptions_generation"`
	// Refused is why this Cluster Agent refuses the policy or its exceptions
	// generation, so that it marks no new Deployment.
	Refused string `json:"refused"`
}

// readinessEvent tells whether the cluster can be added to a policy.
type readinessEvent struct {
	eventHeader
	HardeningEnabled bool         `json:"hardening_enabled"`
	AgentVersion     string       `json:"agent_version"`
	Permissions      []permission `json:"permissions"`
}

// progress is what the leader's last complete pass over a policy found.
type progress struct {
	completedAt time.Time
	configs     uint64
	left        int
	generation  int64
	refused     string
	// notMarking is why the pass marked no new Deployment, or "".
	notMarking string
	// pacing is the policy's pause and pacing at the end of the pass.
	pacing pacingProgress
}

// pacingProgress is a policy's pause and pacing at the end of a pass.
type pacingProgress struct {
	paused                          bool
	pauseReason                     string
	batch, members, changesLastHour int
}

// statusEvents sends the leader's status events, and holds what it sends again every hour.
type statusEvents struct {
	Reporting
	// policies is the snapshot of the policies the current pass reconciles,
	// and configs the Store update it comes from.
	policies []*Policy
	configs  uint64
	// deployments holds the last event of each Deployment status.
	deployments map[statusKey]*deploymentEvent
	// history holds the older Exclusions of a restored status, sent with it.
	history map[statusKey][]*deploymentEvent
	// fresh holds the Deployment statuses sent during the current pass.
	fresh map[statusKey]bool
	// unsent holds the events of each Deployment status that the forwarder
	// refused, to send again.
	unsent map[statusKey][]*deploymentEvent
	// pauses maps each paused policy to the pause's reason.
	pauses   map[string]string
	progress map[string]progress
	// completed and sent hold the latest completed and forwarded cluster snapshots.
	completed map[string]*clusterEvent
	sent      map[string]*clusterEvent

	// mu guards the drop count, which the readiness loop updates too.
	mu      sync.Mutex
	dropped int
	lastErr error
}

func newStatusEvents(r Reporting) *statusEvents {
	e := &statusEvents{Reporting: r}
	e.reset()
	return e
}

// reset forgets every status, as a new leader starts without any.
func (e *statusEvents) reset() {
	e.policies = nil
	e.deployments = map[statusKey]*deploymentEvent{}
	e.history = map[statusKey][]*deploymentEvent{}
	e.fresh = map[statusKey]bool{}
	e.unsent = map[statusKey][]*deploymentEvent{}
	e.pauses = map[string]string{}
	e.progress = map[string]progress{}
	e.completed = map[string]*clusterEvent{}
	e.sent = map[string]*clusterEvent{}
}

// send queues an event without blocking, and reports whether the forwarder
// took it: a slow intake must not hold up reconcile.
func (e *statusEvents) send(event any) bool {
	if e.Forwarder == nil {
		return true
	}
	// Event Platform keeps an event's attributes under custom.
	payload, err := json.Marshal(map[string]any{"custom": event})
	if err != nil {
		log.Warnf("hardening: cannot encode a status event: %v", err)
		return true
	}
	err = e.Forwarder.SendEventPlatformEvent(message.NewMessage(payload, nil, "", 0), eventplatform.EventTypeWorkloadHardening)
	if err != nil {
		e.mu.Lock()
		e.dropped++
		e.lastErr = err
		e.mu.Unlock()
	}
	return err == nil
}

// put records k's new status and sends it. Its events still unsent are
// superseded, so they are not sent again.
func (e *statusEvents) put(k statusKey, status *deploymentEvent, now time.Time) {
	e.hold(k, status, nil)
	e.fresh[k] = true
	e.sendKey(k, now)
}

// hold records k's status, with the older Exclusions of a restored one, for
// the hourly resend to send.
func (e *statusEvents) hold(k statusKey, status *deploymentEvent, history []*deploymentEvent) {
	e.deployments[k] = status
	if len(history) > 0 {
		e.history[k] = history
	} else {
		delete(e.history, k)
	}
	delete(e.unsent, k)
}

// update gives k's unchanged live status the policy and containers the pass
// sees, and sends it at once when its containers changed.
func (e *statusEvents) update(k statusKey, ref policyRef, containers []string, now time.Time) bool {
	status, ok := e.deployments[k]
	if !ok || status.restored {
		return false
	}
	status.policyRef = ref
	if containers == nil {
		containers = []string{}
	}
	if slices.Equal(status.Containers, containers) {
		return false
	}
	status.Containers = containers
	e.fresh[k] = true
	e.sendKey(k, now)
	return true
}

// refresh points k's held events at ref, the policy as the pass reads it.
func (e *statusEvents) refresh(k statusKey, ref policyRef) {
	for _, event := range append(slices.Clone(e.history[k]), e.deployments[k]) {
		event.policyRef = ref
	}
}

// sendKey sends every event of k. They are dated in order, the oldest
// Exclusion first and k's status last, so that the status stays k's latest
// event. The dates are a millisecond apart, the precision at which Event
// Platform sorts dates. The status is queued first, to go through when the
// queue is nearly full.
func (e *statusEvents) sendKey(k statusKey, now time.Time) {
	history := e.history[k]
	events := make([]*deploymentEvent, len(history)+1)
	for i, event := range history {
		events[i+1] = datedDeploymentEvent(event, now.Add(time.Duration(i)*time.Millisecond))
	}
	events[0] = datedDeploymentEvent(e.deployments[k], now.Add(time.Duration(len(history))*time.Millisecond))
	e.sendEvents(k, events)
}

func datedDeploymentEvent(event *deploymentEvent, date time.Time) *deploymentEvent {
	snapshot := *event
	snapshot.Date = date
	snapshot.Containers = slices.Clone(event.Containers)
	return &snapshot
}

// sendEvents sends events of k as they are dated, and keeps those the
// forwarder refused to send again with the same date, so that a retry never
// dates an older Exclusion after k's status.
func (e *statusEvents) sendEvents(k statusKey, events []*deploymentEvent) {
	var refused []*deploymentEvent
	for _, event := range events {
		if !e.send(event) {
			refused = append(refused, event)
		}
	}
	if len(refused) > 0 {
		e.unsent[k] = refused
	} else {
		delete(e.unsent, k)
	}
}

func (e *statusEvents) forget(k statusKey) {
	delete(e.deployments, k)
	delete(e.history, k)
	delete(e.unsent, k)
	if k.deployment == "" {
		delete(e.pauses, k.policy)
	}
}

// endPass logs the events the forwarder refused during the pass.
func (e *statusEvents) endPass() {
	clear(e.fresh)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dropped == 0 {
		return
	}
	log.Warnf("hardening: the forwarder refused %d status events, which will be sent again: %v", e.dropped, e.lastErr)
	e.dropped, e.lastErr = 0, nil
}

func (e *statusEvents) setPause(policy, reason string) {
	if reason == "" {
		delete(e.pauses, policy)
	} else {
		e.pauses[policy] = reason
	}
}
