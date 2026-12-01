// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"encoding/json"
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
	Env         string    `json:"env,omitempty"`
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
	Containers    []string  `json:"containers,omitempty"`
	Status        string    `json:"status"`
	Reason        string    `json:"reason,omitempty"`
	// Since is when the status was recorded. Date is when the event was sent.
	Since time.Time `json:"since"`
	// restored is set for a status read back from the excluded annotation.
	restored bool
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
	PauseReason  string         `json:"pause_reason,omitempty"`
	// ExceptionsGeneration is the exceptions generation in use, 0 while none is complete.
	ExceptionsGeneration int64 `json:"exceptions_generation"`
}

// readinessEvent tells whether the cluster can be added to a policy.
type readinessEvent struct {
	eventHeader
	HardeningEnabled bool         `json:"hardening_enabled"`
	AgentVersion     string       `json:"agent_version"`
	Permissions      []permission `json:"permissions"`
}

// statusEvents sends the leader's status events, and holds what it sends again every hour.
type statusEvents struct {
	Reporting
	// deployments holds the last event of each Deployment status.
	deployments map[statusKey]*deploymentEvent
	// fresh holds the Deployment statuses sent during the current pass.
	fresh map[statusKey]bool
	// pauses maps each paused policy to the pause's reason.
	pauses map[string]string
	// left maps a policy to its Deployments left to harden, as of its last pass.
	left map[string]int
	// sent maps a policy to the version its last cluster event carried.
	sent map[string]uint64
	// pending holds the policies whose pause changed since their last cluster event.
	pending map[string]bool
	// dropped counts the events the forwarder refused since they were last logged.
	dropped int
	lastErr error
}

func newStatusEvents(r Reporting) *statusEvents {
	return &statusEvents{
		Reporting:   r,
		deployments: map[statusKey]*deploymentEvent{},
		fresh:       map[statusKey]bool{},
		pauses:      map[string]string{},
		left:        map[string]int{},
		sent:        map[string]uint64{},
		pending:     map[string]bool{},
	}
}

// send queues an event without blocking: a slow intake must not hold up
// reconcile, and the leader sends every status again within the hour.
func (e *statusEvents) send(event any) {
	if e.Forwarder == nil {
		return
	}
	// Event Platform keeps an event's attributes under custom.
	payload, err := json.Marshal(map[string]any{"custom": event})
	if err != nil {
		log.Warnf("hardening: cannot encode a status event: %v", err)
		return
	}
	if err := e.Forwarder.SendEventPlatformEvent(message.NewMessage(payload, nil, "", 0), eventplatform.EventTypeWorkloadHardening); err != nil {
		e.dropped++
		e.lastErr = err
	}
}

// setDeployment records and sends k's new status.
func (e *statusEvents) setDeployment(k statusKey, event *deploymentEvent) {
	e.deployments[k] = event
	e.fresh[k] = true
	e.send(event)
}

func (e *statusEvents) logDrops() {
	if e.dropped == 0 {
		return
	}
	log.Warnf("hardening: dropped %d status events: %v", e.dropped, e.lastErr)
	e.dropped, e.lastErr = 0, nil
}

func (e *statusEvents) setPause(policy, reason string) {
	if reason == "" {
		delete(e.pauses, policy)
	} else {
		e.pauses[policy] = reason
	}
	e.pending[policy] = true
}
