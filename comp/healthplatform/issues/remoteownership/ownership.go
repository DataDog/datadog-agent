// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package remoteownership defines which health issues remote agent flavors may report.
package remoteownership

import (
	"fmt"
	"hash/fnv"

	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
)

// RemoteIssue identifies an allowed remote issue and its host-scoped ID prefix.
type RemoteIssue struct{ IssueName, IDPrefix string }

var remoteIssues = map[string][]RemoteIssue{
	flavor.SystemProbe: {{gpuenvironment.SystemProbeDataIssueName, gpuenvironment.SystemProbeDataIssueID}},
}

// Lookup returns the issue policy for the reporting flavor and issue name.
func Lookup(agentFlavor, issueName string) (RemoteIssue, bool) {
	for _, issue := range remoteIssues[agentFlavor] {
		if issue.IssueName == issueName {
			return issue, true
		}
	}
	return RemoteIssue{}, false
}

// HasIssues reports whether the flavor may report any remote health issue.
func HasIssues(agentFlavor string) bool {
	return len(remoteIssues[agentFlavor]) > 0
}

// HostScopedIssueID preserves the GPU check's host-scoped issue identity.
func HostScopedIssueID(prefix, host string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(host))
	return fmt.Sprintf("%s:%016x", prefix, h.Sum64())
}
