// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package agenthealth

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/fakeintake/api"
)

const matcherIssueID = "invalid-config:0123456789abcdef"

func matcherReport(t *testing.T, collected time.Time) *aggregator.AgentHealthPayload {
	t.Helper()
	const body = `{
		"host":{"hostname":"test-host","resource_type":"host","resource_id":"test-host"},
		"emitted_at":"2099-01-01T00:00:00Z",
		"issues":{"invalid-config:0123456789abcdef":{
			"id":"invalid-config:0123456789abcdef","issue_name":"Invalid Config","issue_type":"invalid_config",
			"category":"configuration","location":"agent","source":"config","severity":2,"tags":["config","schema"],
			"persisted_issue":{"state":4,"first_seen":"1970-01-01T00:01:40Z","last_seen":"1970-01-01T00:01:40Z"},
			"extra":{"config_path":"/etc/datadog-agent/datadog.yaml","violations":[
				{"path":"/check_runners","actual_type":"string","expected_types":["integer"]}
			]},
			"remediation":{"summary":"Repair the setting","steps":[{"text":"Set a valid check runner count"}]}
		}}
	}`
	reports, err := aggregator.ParseAgentHealthPayload(api.Payload{Data: []byte(body), Timestamp: collected})
	require.NoError(t, err)
	require.Len(t, reports, 1)
	return reports[0]
}

func TestIssueMatcher(t *testing.T) {
	boundary := time.Unix(100, 0)
	fresh := boundary.Add(time.Second)
	want := invalidConfigIssue("test-host")
	active := healthplatform.IssueState_ISSUE_STATE_ACTIVE
	resolved := healthplatform.IssueState_ISSUE_STATE_RESOLVED

	t.Run("fresh active issue", func(t *testing.T) {
		report := matcherReport(t, fresh)
		require.Same(t, report.Issues[matcherIssueID], want.match(t, report, boundary, active))
	})
	for _, tc := range []struct {
		name   string
		change func(*healthplatform.Issue)
	}{
		{"different type", func(i *healthplatform.Issue) { i.IssueType = "invalid_sysprobe_config" }},
		{"different name", func(i *healthplatform.Issue) { i.IssueName = "Another Issue" }},
		{"different category", func(i *healthplatform.Issue) { i.Category = "availability" }},
		{"different source", func(i *healthplatform.Issue) { i.Source = "agent" }},
		{"different location", func(i *healthplatform.Issue) { i.Location = "system-probe" }},
		{"different severity", func(i *healthplatform.Issue) { i.Severity = healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH }},
		{"missing tag", func(i *healthplatform.Issue) { i.Tags = []string{"config"} }},
		{"missing lifecycle", func(i *healthplatform.Issue) { i.PersistedIssue = nil }},
		{"missing first seen", func(i *healthplatform.Issue) { i.PersistedIssue.FirstSeen = "" }},
		{"malformed last seen", func(i *healthplatform.Issue) { i.PersistedIssue.LastSeen = "yesterday" }},
		{"last seen before first seen", func(i *healthplatform.Issue) { i.PersistedIssue.LastSeen = time.Unix(99, 0).Format(time.RFC3339) }},
		{"active with resolution timestamp", func(i *healthplatform.Issue) {
			resolvedAt := fresh.Format(time.RFC3339)
			i.PersistedIssue.ResolvedAt = &resolvedAt
		}},
		{"wrong state", func(i *healthplatform.Issue) { i.PersistedIssue.State = resolved }},
		{"map key disagrees with issue ID", func(i *healthplatform.Issue) { i.Id = "invalid-config:bbbbbbbbbbbbbbbb" }},
		{"missing context", func(i *healthplatform.Issue) { i.Extra = nil }},
		{"different file", func(i *healthplatform.Issue) { i.Extra.Fields["config_path"] = structpb.NewStringValue("/other.yaml") }},
		{"different setting", func(i *healthplatform.Issue) {
			v := i.Extra.Fields["violations"].GetListValue().Values[0].GetStructValue()
			v.Fields["path"] = structpb.NewStringValue("/other_setting")
		}},
		{"missing remediation", func(i *healthplatform.Issue) { i.Remediation = nil }},
		{"missing remediation summary", func(i *healthplatform.Issue) { i.Remediation.Summary = "" }},
		{"missing remediation steps", func(i *healthplatform.Issue) { i.Remediation.Steps = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := matcherReport(t, fresh)
			tc.change(report.Issues[matcherIssueID])
			require.Nil(t, want.match(t, report, boundary, active))
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*aggregator.AgentHealthPayload)
	}{
		{"wrong resource type", func(p *aggregator.AgentHealthPayload) { p.Host.ResourceType = "cluster" }},
		{"wrong resource ID", func(p *aggregator.AgentHealthPayload) { p.Host.ResourceId = "other-host" }},
		{"wrong reporting hostname", func(p *aggregator.AgentHealthPayload) { p.Host.Hostname = "other-host" }},
		{"missing host", func(p *aggregator.AgentHealthPayload) { p.Host = nil }},
		{"detector produced nothing", func(p *aggregator.AgentHealthPayload) { p.Issues = nil }},
		{"nil map entry", func(p *aggregator.AgentHealthPayload) { p.Issues[matcherIssueID] = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := matcherReport(t, fresh)
			tc.change(report)
			require.Nil(t, want.match(t, report, boundary, active))
		})
	}
	for _, id := range []string{"invalid-configuration:0123456789abcdef", "invalid-config", "invalid-config:", "invalid-config:bad-digest"} {
		t.Run(id, func(t *testing.T) {
			report := matcherReport(t, fresh)
			issue := report.Issues[matcherIssueID]
			issue.Id = id
			report.Issues = map[string]*healthplatform.Issue{id: issue}
			require.Nil(t, want.match(t, report, boundary, active))
		})
	}
	t.Run("collection must follow the phase boundary", func(t *testing.T) {
		for _, collected := range []time.Time{boundary.Add(-time.Second), boundary} {
			require.Nil(t, want.match(t, matcherReport(t, collected), boundary, active))
		}
	})
	t.Run("resolution of the detected instance", func(t *testing.T) {
		instance := want
		issue := want.match(t, matcherReport(t, fresh), boundary, active)
		require.NotNil(t, issue)
		instance.captureActive(issue, fresh)
		require.Equal(t, matcherIssueID, instance.id)
		fixedAt := fresh.Add(time.Second)
		report := matcherReport(t, fixedAt.Add(time.Second))
		resolvedAt := fixedAt.Format(time.RFC3339)
		tombstone := &healthplatform.Issue{
			Id: matcherIssueID, IssueName: "Invalid Config", IssueType: "invalid_config", Category: "configuration",
			PersistedIssue: &healthplatform.PersistedIssue{State: resolved, FirstSeen: instance.firstSeen, LastSeen: instance.lastSeen, ResolvedAt: &resolvedAt},
		}
		report.Issues[matcherIssueID] = tombstone
		require.Nil(t, want.match(t, report, fixedAt, resolved), "resolution requires a full ID")
		require.Same(t, tombstone, instance.match(t, report, fixedAt, resolved))
		require.Nil(t, instance.match(t, report, report.GetCollectedTime(), resolved), "stale tombstone")
		tombstone.Id = "invalid-config:aaaaaaaaaaaaaaaa"
		require.Nil(t, instance.match(t, report, fixedAt, resolved), "map key disagrees with tombstone ID")
		report.Issues = map[string]*healthplatform.Issue{tombstone.Id: tombstone}
		require.Nil(t, instance.match(t, report, fixedAt, resolved), "another instance resolved")
	})
}

func TestIssueAbsence(t *testing.T) {
	boundary := time.Unix(100, 0)
	want := invalidConfigIssue("test-host")
	intakeErr := errors.New("intake unavailable")
	require.ErrorIs(t, want.checkAbsent(func() ([]*aggregator.AgentHealthPayload, error) {
		return nil, intakeErr
	}, boundary), intakeErr)

	report := matcherReport(t, boundary.Add(time.Second))
	getHealth := func() ([]*aggregator.AgentHealthPayload, error) {
		return []*aggregator.AgentHealthPayload{report}, nil
	}
	require.NoError(t, want.checkAbsent(getHealth, report.GetCollectedTime()))
	report.Issues[matcherIssueID].PersistedIssue = nil
	require.Error(t, want.checkAbsent(getHealth, boundary), "malformed issue still invalidates a clean startup")
	report.Issues = nil
	require.NoError(t, want.checkAbsent(getHealth, boundary))
}

func TestCleanStartupAfterResolution(t *testing.T) {
	boundary := time.Unix(100, 0)
	want := invalidConfigIssue("test-host")
	for _, tc := range []struct {
		name   string
		mapKey string
		change func(*healthplatform.Issue)
		absent bool
	}{
		{name: "replayed resolved tombstone", absent: true},
		{name: "active issue", change: func(i *healthplatform.Issue) {
			i.PersistedIssue.State = healthplatform.IssueState_ISSUE_STATE_ACTIVE
		}},
		{name: "missing lifecycle", change: func(i *healthplatform.Issue) { i.PersistedIssue = nil }},
		{name: "unknown state", change: func(i *healthplatform.Issue) { i.PersistedIssue.State = healthplatform.IssueState(999) }},
		{name: "inconsistent map key", change: func(i *healthplatform.Issue) { i.Id = "invalid-config:ffffffffffffffff" }},
		{name: "malformed scope", mapKey: "invalid-config:bad-digest", change: func(i *healthplatform.Issue) { i.Id = "invalid-config:bad-digest" }},
		{name: "missing name", change: func(i *healthplatform.Issue) { i.IssueName = "" }},
		{name: "wrong category", change: func(i *healthplatform.Issue) { i.Category = "availability" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := matcherReport(t, boundary.Add(time.Second))
			tombstone := &healthplatform.Issue{
				Id: matcherIssueID, IssueName: "Invalid Config", IssueType: "invalid_config", Category: "configuration",
				PersistedIssue: &healthplatform.PersistedIssue{State: healthplatform.IssueState_ISSUE_STATE_RESOLVED},
			}
			if tc.change != nil {
				tc.change(tombstone)
			}
			id := tc.mapKey
			if id == "" {
				id = matcherIssueID
			}
			report.Issues = map[string]*healthplatform.Issue{id: tombstone}
			err := want.checkAbsent(func() ([]*aggregator.AgentHealthPayload, error) {
				return []*aggregator.AgentHealthPayload{report}, nil
			}, boundary)
			if tc.absent {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func capturedMatcher(t *testing.T) issueExpectation {
	t.Helper()
	want := invalidConfigIssue("test-host")
	collected := time.Unix(101, 0)
	issue := want.match(t, matcherReport(t, collected), time.Unix(100, 0), healthplatform.IssueState_ISSUE_STATE_ACTIVE)
	require.NotNil(t, issue)
	want.captureActive(issue, collected)
	return want
}

func matcherResolution(t *testing.T, collected, resolvedAt time.Time) *aggregator.AgentHealthPayload {
	t.Helper()
	report := matcherReport(t, collected)
	lifecycle := report.Issues[matcherIssueID].PersistedIssue
	lifecycle.State = healthplatform.IssueState_ISSUE_STATE_RESOLVED
	timestamp := resolvedAt.Format(time.RFC3339)
	lifecycle.ResolvedAt = &timestamp
	report.Issues[matcherIssueID] = &healthplatform.Issue{
		Id: matcherIssueID, IssueName: "Invalid Config", IssueType: "invalid_config", Category: "configuration",
		PersistedIssue: lifecycle,
	}
	return report
}

func TestIssueResolutionFreshness(t *testing.T) {
	want := capturedMatcher(t)
	fixedAt := time.Unix(105, 500000000)
	resolved := healthplatform.IssueState_ISSUE_STATE_RESOLVED
	for _, tc := range []struct {
		name   string
		change func(*healthplatform.PersistedIssue)
		match  bool
	}{
		{name: "fresh lightweight tombstone", match: true},
		{name: "replayed resolution in remediation second", change: func(p *healthplatform.PersistedIssue) {
			timestamp := fixedAt.Truncate(time.Second).Format(time.RFC3339)
			p.ResolvedAt = &timestamp
		}},
		{name: "missing resolution time", change: func(p *healthplatform.PersistedIssue) { p.ResolvedAt = nil }},
		{name: "malformed resolution time", change: func(p *healthplatform.PersistedIssue) {
			timestamp := "yesterday"
			p.ResolvedAt = &timestamp
		}},
		{name: "old resolution replayed after remediation", change: func(p *healthplatform.PersistedIssue) {
			timestamp := fixedAt.Add(-time.Second).Format(time.RFC3339)
			p.ResolvedAt = &timestamp
		}},
		{name: "resolution of recreated lifecycle", change: func(p *healthplatform.PersistedIssue) {
			p.FirstSeen = time.Unix(102, 0).Format(time.RFC3339)
			p.LastSeen = p.FirstSeen
		}},
		{name: "last seen regressed", change: func(p *healthplatform.PersistedIssue) {
			p.LastSeen = time.Unix(99, 0).Format(time.RFC3339)
		}},
		{name: "resolution before last seen", change: func(p *healthplatform.PersistedIssue) {
			p.LastSeen = time.Unix(108, 0).Format(time.RFC3339)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := matcherResolution(t, time.Unix(109, 0), time.Unix(106, 0))
			if tc.change != nil {
				tc.change(report.Issues[matcherIssueID].PersistedIssue)
			}
			matched := want.match(t, report, fixedAt, resolved)
			if tc.match {
				require.Same(t, report.Issues[matcherIssueID], matched)
			} else {
				require.Nil(t, matched)
			}
		})
	}
	t.Run("exact ID without captured ACTIVE is insufficient", func(t *testing.T) {
		uncaptured := invalidConfigIssue("test-host")
		uncaptured.id = matcherIssueID
		require.Nil(t, uncaptured.match(t, matcherResolution(t, time.Unix(109, 0), time.Unix(106, 0)), fixedAt, resolved))
	})
	t.Run("resolution cannot equal captured last seen", func(t *testing.T) {
		boundary := time.Unix(100, 500000000)
		report := matcherResolution(t, time.Unix(102, 0), time.Unix(100, 0))
		require.Nil(t, want.match(t, report, boundary, resolved))
	})
}

func TestIssueActiveUniqueness(t *testing.T) {
	active := healthplatform.IssueState_ISSUE_STATE_ACTIVE
	for _, captured := range []bool{false, true} {
		name := "prefix discovery"
		want := invalidConfigIssue("test-host")
		if captured {
			name = "captured exact ID"
			want = capturedMatcher(t)
		}
		t.Run(name, func(t *testing.T) {
			for _, malformed := range []bool{false, true} {
				report := matcherReport(t, time.Unix(103, 0))
				duplicate := matcherReport(t, time.Unix(103, 0)).Issues[matcherIssueID]
				duplicate.Id = "invalid-config:fedcba9876543210"
				if malformed {
					duplicate.Remediation = nil
				}
				report.Issues[duplicate.Id] = duplicate
				require.Nil(t, want.match(t, report, time.Unix(102, 0), active))
				for _, reports := range [][]*aggregator.AgentHealthPayload{
					{report, matcherReport(t, time.Unix(104, 0))},
					{matcherReport(t, time.Unix(104, 0)), report},
				} {
					_, _, err := want.matchReports(t, reports, time.Unix(102, 0), active)
					require.ErrorContains(t, err, "2 ACTIVE", "a later valid report must not hide duplicate issues")
				}
			}
		})
	}
	t.Run("repeated reports of one issue are allowed", func(t *testing.T) {
		want := invalidConfigIssue("test-host")
		first := matcherReport(t, time.Unix(103, 0))
		last := matcherReport(t, time.Unix(104, 0))
		found, collected, err := want.matchReports(t, []*aggregator.AgentHealthPayload{nil, last, first, first}, time.Unix(102, 0), active)
		require.NoError(t, err)
		require.Same(t, last.Issues[matcherIssueID], found)
		require.Equal(t, last.GetCollectedTime(), collected)
	})
	t.Run("ACTIVE peer remains beside resolution", func(t *testing.T) {
		want := capturedMatcher(t)
		boundary := time.Unix(102, 0)
		report := matcherResolution(t, time.Unix(104, 0), time.Unix(103, 0))
		duplicate := matcherReport(t, time.Unix(104, 0)).Issues[matcherIssueID]
		duplicate.Id = "invalid-config:fedcba9876543210"
		report.Issues[duplicate.Id] = duplicate
		_, _, err := want.matchReports(t, []*aggregator.AgentHealthPayload{report, matcherResolution(t, time.Unix(105, 0), time.Unix(103, 0))}, boundary, healthplatform.IssueState_ISSUE_STATE_RESOLVED)
		require.ErrorContains(t, err, "another ACTIVE")
	})
}

func TestIssueActiveAfterConsumedTombstone(t *testing.T) {
	want := capturedMatcher(t)
	boundary := time.Unix(104, 500000000)
	resolved := matcherResolution(t, time.Unix(106, 0), time.Unix(105, 0))
	recreated := matcherReport(t, time.Unix(107, 0))
	peer := recreated.Issues[matcherIssueID]
	peer.Id = "invalid-config:fedcba9876543210"
	peer.PersistedIssue.FirstSeen = time.Unix(106, 0).Format(time.RFC3339)
	peer.PersistedIssue.LastSeen = peer.PersistedIssue.FirstSeen
	recreated.Issues = map[string]*healthplatform.Issue{peer.Id: peer}
	for _, reports := range [][]*aggregator.AgentHealthPayload{{resolved, recreated}, {recreated, resolved}} {
		_, _, err := want.matchReports(t, reports, boundary, healthplatform.IssueState_ISSUE_STATE_RESOLVED)
		require.ErrorContains(t, err, "another ACTIVE", "a consumed tombstone must not hide a new ACTIVE instance")
	}
}

func TestIssueLifecycleContinuity(t *testing.T) {
	want := capturedMatcher(t)
	boundary := time.Unix(104, 500000000)
	for _, state := range []healthplatform.IssueState{healthplatform.IssueState_ISSUE_STATE_ACTIVE, healthplatform.IssueState_ISSUE_STATE_RESOLVED} {
		t.Run(state.String(), func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				change func(*aggregator.AgentHealthPayload)
			}{
				{"disappeared before recreation", func(p *aggregator.AgentHealthPayload) { p.Issues = nil }},
				{"recreated lifecycle", func(p *aggregator.AgentHealthPayload) {
					lifecycle := p.Issues[matcherIssueID].PersistedIssue
					lifecycle.FirstSeen = time.Unix(102, 0).Format(time.RFC3339)
					lifecycle.LastSeen = lifecycle.FirstSeen
				}},
				{"missing lifecycle", func(p *aggregator.AgentHealthPayload) { p.Issues[matcherIssueID].PersistedIssue = nil }},
				{"unknown state with plausible resolution", func(p *aggregator.AgentHealthPayload) {
					p.Issues[matcherIssueID].PersistedIssue.State = healthplatform.IssueState(999)
					timestamp := time.Unix(105, 0).Format(time.RFC3339)
					p.Issues[matcherIssueID].PersistedIssue.ResolvedAt = &timestamp
				}},
				{"resolved before remediation in same second", func(p *aggregator.AgentHealthPayload) {
					p.Issues = matcherResolution(t, time.Unix(104, 0), time.Unix(104, 0)).Issues
				}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					invalid := matcherReport(t, time.Unix(104, 0))
					tc.change(invalid)
					later := matcherReport(t, time.Unix(106, 0))
					if state == healthplatform.IssueState_ISSUE_STATE_RESOLVED {
						later = matcherResolution(t, time.Unix(106, 0), time.Unix(105, 0))
					}
					for _, reports := range [][]*aggregator.AgentHealthPayload{{invalid, later}, {later, invalid}} {
						_, _, err := want.matchReports(t, reports, boundary, state)
						require.Error(t, err, "a later matching report must not hide a broken lifecycle")
					}
				})
			}
		})
	}
	t.Run("continuous ACTIVE survives restart", func(t *testing.T) {
		before := matcherReport(t, time.Unix(103, 0))
		after := matcherReport(t, time.Unix(106, 0))
		after.Issues[matcherIssueID].PersistedIssue.LastSeen = time.Unix(105, 0).Format(time.RFC3339)
		found, _, err := want.matchReports(t, []*aggregator.AgentHealthPayload{after, before}, boundary, healthplatform.IssueState_ISSUE_STATE_ACTIVE)
		require.NoError(t, err)
		require.Same(t, after.Issues[matcherIssueID], found)
	})
	t.Run("tombstone may disappear after successful resolution", func(t *testing.T) {
		before := matcherReport(t, time.Unix(103, 0))
		resolved := matcherResolution(t, time.Unix(106, 0), time.Unix(105, 0))
		empty := matcherReport(t, time.Unix(107, 0))
		empty.Issues = nil
		found, _, err := want.matchReports(t, []*aggregator.AgentHealthPayload{empty, resolved, before}, boundary, healthplatform.IssueState_ISSUE_STATE_RESOLVED)
		require.NoError(t, err)
		require.Same(t, resolved.Issues[matcherIssueID], found)
	})
}

func TestIssueWaitForCapturesLifecycle(t *testing.T) {
	want := invalidConfigIssue("test-host")
	report := matcherReport(t, time.Unix(101, 0))
	getHealth := func() ([]*aggregator.AgentHealthPayload, error) {
		return []*aggregator.AgentHealthPayload{report}, nil
	}
	want.waitFor(t, getHealth, time.Unix(100, 0), healthplatform.IssueState_ISSUE_STATE_ACTIVE)
	require.Equal(t, matcherIssueID, want.id)
	require.Equal(t, report.Issues[matcherIssueID].PersistedIssue.FirstSeen, want.firstSeen)
	require.Equal(t, report.Issues[matcherIssueID].PersistedIssue.LastSeen, want.lastSeen)
	require.Equal(t, report.GetCollectedTime(), want.activeAt)
	report = matcherResolution(t, time.Unix(107, 0), time.Unix(106, 0))
	want.waitFor(t, getHealth, time.Unix(105, 0), healthplatform.IssueState_ISSUE_STATE_RESOLVED)
}
