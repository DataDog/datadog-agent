// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package storeimpl

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	healthplatformpayload "github.com/DataDog/agent-payload/v5/healthplatform"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
)

func TestGetActiveIssueIDsByPrefix(t *testing.T) {
	h := newTestStore(t)
	for _, id := range []string{"remote:owner:2", "remote:owner:1", "remote:other:1", "local:1"} {
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: id, IssueName: "Test Issue"}))
	}
	flush(t, h)

	ids := h.GetActiveIssueIDsByPrefix("remote:owner:")
	require.Equal(t, []string{"remote:owner:1", "remote:owner:2"}, ids)
	ids[0] = "modified"
	assert.Equal(t, []string{"remote:owner:1", "remote:owner:2"}, h.GetActiveIssueIDsByPrefix("remote:owner:"))
	assert.Empty(t, h.GetActiveIssueIDsByPrefix("unknown:"))
	assert.Equal(t, []string{"local:1", "remote:other:1", "remote:owner:1", "remote:owner:2"}, h.GetActiveIssueIDsByPrefix(""))

	require.NoError(t, h.ResolveIssue("remote:owner:1"))
	flush(t, h)
	assert.Equal(t, []string{"remote:owner:2"}, h.GetActiveIssueIDsByPrefix("remote:owner:"))
	h.ResolveAllIssues()
	flush(t, h)
	assert.Empty(t, h.GetActiveIssueIDsByPrefix("remote:"))
}

func TestGetActiveIssueIDsByPrefixAfterRestart(t *testing.T) {
	const firstSeen = "2020-01-01T00:00:00Z"
	const issueName = "Remote Unhealthy"
	const component = "process-agent"
	id := issues.RemoteHealthIssueID(issueName, component, "host-a")
	prefix := issues.RemoteHealthOwnerPrefix(component)
	otherID := issues.RemoteHealthIssueID(issueName, "trace-agent", "host-a")
	resolvedID := issues.RemoteHealthIssueID("Previously Unhealthy", component, "host-a")
	missingNameID := issues.RemoteHealthIssueID("Missing Name", component, "host-a")
	nilID := issues.RemoteHealthIssueID("Nil Record", component, "host-a")
	persistence := newDiskPersistence(filepath.Join(t.TempDir(), "issues.json"), logmock.New(t))
	require.NoError(t, persistence.save(&PersistedState{
		Version: persistedStateVersion,
		Issues: map[string]*PersistedIssue{
			id:            {IssueType: issueName, State: IssueStateActive, FirstSeen: firstSeen, LastSeen: firstSeen},
			otherID:       {IssueType: issueName, State: IssueStateActive, FirstSeen: firstSeen, LastSeen: firstSeen},
			resolvedID:    {IssueType: "Previously Unhealthy", State: IssueStateResolved},
			missingNameID: {State: IssueStateActive},
			nilID:         nil,
			"local:1":     {IssueType: "Local Issue", State: IssueStateActive},
		},
	}))

	h := newUnstartedTestStore(t)
	h.persistence = persistence
	startTestStore(t, h)
	count, payloads := h.GetAllIssues()
	assert.Zero(t, count)
	assert.Empty(t, payloads)
	assert.Equal(t, []string{id}, h.GetActiveIssueIDsByPrefix(prefix))
	assert.ElementsMatch(t, []string{id, otherID, "local:1"}, h.GetActiveIssueIDsByPrefix(""))
	assert.Empty(t, h.GetActiveIssueIDsByIssueName(issueName))
	assert.ElementsMatch(t, []string{id, otherID}, h.GetActiveIssueIDsByPrefix("remote-health:v1:"))

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: id, IssueName: issueName}))
	flush(t, h)
	issue := h.GetIssue(id)
	require.NotNil(t, issue)
	require.NotNil(t, issue.PersistedIssue)
	assert.Equal(t, firstSeen, issue.PersistedIssue.FirstSeen)
	assert.Equal(t, IssueStateActive, issue.PersistedIssue.State)
	assert.Equal(t, []string{id}, h.GetActiveIssueIDsByPrefix(prefix))

	require.NoError(t, h.ResolveIssue(otherID))
	flush(t, h)
	assert.Empty(t, h.GetActiveIssueIDsByPrefix(issues.RemoteHealthOwnerPrefix("trace-agent")))
}

func TestGetActiveIssueIDsByIssueNameExcludesRemoteHealthOwners(t *testing.T) {
	const issueName = "Invalid Config"
	const firstSeen = "2020-01-01T00:00:00Z"
	localIDs := []string{"invalid-config:host-a", "remote-health-local:host-a"}
	remoteIDs := []string{
		issues.RemoteHealthIssueID(issueName, "process-agent", "host-a"),
		issues.RemoteHealthIssueID(issueName, "trace-agent", "host-a"),
		"remote-health:v2:future-format",
		"remote-health:malformed",
	}
	allIDs := append(append([]string(nil), localIDs...), remoteIDs...)
	state := &PersistedState{Version: persistedStateVersion, Issues: make(map[string]*PersistedIssue)}
	for _, id := range allIDs {
		state.Issues[id] = &PersistedIssue{
			IssueType: issueName, State: IssueStateActive, FirstSeen: firstSeen, LastSeen: firstSeen,
		}
	}
	persistence := newDiskPersistence(filepath.Join(t.TempDir(), "issues.json"), logmock.New(t))
	require.NoError(t, persistence.save(state))
	h := newUnstartedTestStore(t)
	h.persistence = persistence
	startTestStore(t, h)

	count, payloads := h.GetAllIssues()
	assert.Zero(t, count)
	assert.Empty(t, payloads)
	assert.ElementsMatch(t, allIDs, h.GetActiveIssueIDsByPrefix(""))
	assert.ElementsMatch(t, localIDs, h.GetActiveIssueIDsByIssueName(issueName))

	for _, id := range h.GetActiveIssueIDsByIssueName(issueName) {
		require.NoError(t, h.ResolveIssue(id))
	}
	flush(t, h)
	assert.Empty(t, h.GetActiveIssueIDsByIssueName(issueName))
	assert.ElementsMatch(t, remoteIDs, h.GetActiveIssueIDsByPrefix(""))

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: remoteIDs[0], IssueName: issueName}))
	flush(t, h)
	issue := h.GetIssue(remoteIDs[0])
	require.NotNil(t, issue)
	require.NotNil(t, issue.PersistedIssue)
	assert.Equal(t, firstSeen, issue.PersistedIssue.FirstSeen)
	assert.Equal(t, IssueStateActive, issue.PersistedIssue.State)
	assert.Empty(t, h.GetActiveIssueIDsByIssueName(issueName))
}
