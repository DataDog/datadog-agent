// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package adpnotregistered provides the Agent Health issue reported when the
// core Agent hands DogStatsD to the Agent Data Plane (ADP) but ADP never
// registers with it, so nothing listens for DogStatsD traffic.
//
// The issue is detected and reported directly (Path B) by
// comp/dataplane/registrationcheck, so this package has no issue module.
package adpnotregistered

import (
	"fmt"
	"hash/fnv"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	// IssueName is the template registry key and the proto IssueName field.
	IssueName = "Agent Data Plane Not Registered"
	// IssueType is IssueName lowercased with spaces replaced by underscores.
	IssueType = "agent_data_plane_not_registered"
	// IssueID is the base of the per-host instance id; see InstanceIssueID.
	IssueID = "agent-data-plane-not-registered"

	// ContextKeyHostname is the hostname of the core Agent that is missing ADP.
	ContextKeyHostname = "hostname"
	// ContextKeyGracePeriod is how long ADP has been missing before the issue
	// was reported, as a Go duration string.
	ContextKeyGracePeriod = "grace_period"

	issueName = IssueName
	issueType = IssueType
	category  = "availability"
	location  = "agent-data-plane"
	severity  = healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH
	source    = "agent"
)

// InstanceIssueID returns the issue id for the core Agent running on hostname.
//
// A missing ADP is a host-local failure (one host's ADP can crash or be left
// out while others run), so the id hashes the bare hostname rather than using
// the DaemonSet discriminator: otherwise the first node whose ADP registers
// would resolve the issue for nodes that are still missing it.
func InstanceIssueID(hostname string) string {
	h := fnv.New64a()
	h.Write([]byte(hostname)) // never returns an error for hash.Hash
	return fmt.Sprintf("%s:%016x", IssueID, h.Sum64())
}

// BuildIssue builds the issue from context. It leaves Id empty; the reporter
// sets it with InstanceIssueID.
func BuildIssue(context map[string]string) (*healthplatform.Issue, error) {
	hostname := context[ContextKeyHostname]
	if hostname == "" {
		hostname = "unknown"
	}
	gracePeriod := context[ContextKeyGracePeriod]
	if gracePeriod == "" {
		gracePeriod = "unknown"
	}

	extra, err := structpb.NewStruct(map[string]any{
		ContextKeyHostname:    hostname,
		ContextKeyGracePeriod: gracePeriod,
		"impact":              "DogStatsD metrics, events and service checks sent to this host are dropped: data_plane.enabled hands DogStatsD to the Agent Data Plane, so the core Agent does not listen for it.",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create extra: %v", err)
	}

	return &healthplatform.Issue{
		IssueName: issueName,
		IssueType: issueType,
		Title:     "Agent Data Plane is not running next to the Agent on " + hostname,
		Description: "DogStatsD is handled by the Agent Data Plane (data_plane.enabled is true), but the Agent Data Plane " +
			"has not registered with the core Agent for " + gracePeriod + ". Nothing is listening for DogStatsD traffic on this host.",
		Category: category,
		Location: location,
		Severity: severity,
		Source:   source,
		Extra:    extra,
		Remediation: &healthplatform.Remediation{
			Summary: "Start the agent-data-plane process next to the core Agent, or set data_plane.enabled: false to temporarily keep DogStatsD in the core Agent",
			Steps: []*healthplatform.RemediationStep{
				{Order: 1, Text: "Run `datadog-agent status` and check the Remote Agents section for an Agent Data Plane entry"},
				{Order: 2, Text: "On a host, check that the Agent Data Plane service is running, e.g. `systemctl status datadog-agent-data-plane` on Linux"},
				{Order: 3, Text: "In a container, use an entrypoint that starts every Agent process (the default image entrypoint does), or run the agent-data-plane process in its own container next to the Agent"},
				{Order: 4, Text: "Check the Agent Data Plane logs for errors that stop it from starting or from reaching the core Agent"},
				{Order: 5, Text: "To keep DogStatsD in the core Agent in the meantime, set data_plane.enabled: false (DD_DATA_PLANE_ENABLED=false) and restart the Agent. This is temporary: the core Agent's DogStatsD pipeline will be removed in a future release"},
			},
		},
		Tags: []string{"agent-data-plane", "dogstatsd"},
	}, nil
}
